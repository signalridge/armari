package searcheval

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/app/eval/evalpaths"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/modelstore"
)

// Options configures a retrieval quality and/or performance evaluation run.
type Options struct {
	Mode        string // "all", "quality", "perf"
	Papers      int
	Fulltext    int
	ChunksPaper int
	Dim         int
	Iters       int
	DBPath      string
	ReuseDB     bool
	DatasetPath string
	// Distractors adds a pool of unlabeled papers to the corpus (see DistractorSpec).
	Distractors      DistractorSpec
	BuiltinProfile   string // "fast", "quality", "max"
	VaultRoot        string
	DownloadModels   bool
	Rerank           bool
	RerankModel      string
	RerankTopK       int
	Reranker         search.Reranker
	CompareProfiles  []string // e.g. ["fast", "quality", "max", "fast+rerank"]
	QueryIDs         []string // optional subset of query IDs to evaluate
	QueryLimit       int      // optional cap on number of queries (round-robin across languages if > 0)
	OllamaURL        string
	OllamaModel      string
	EmbedURL         string
	EmbedModel       string
	EmbedAPIKey      string
	AllowNonLoopback bool
	Embedder         embed.Embedder
}

// ProfileComparison captures quality and indexing-time metrics for one profile configuration.
type ProfileComparison struct {
	Profile     string         `json:"profile"`
	Embedder    string         `json:"embedder"`
	Reranker    string         `json:"reranker,omitempty"`
	Dim         int            `json:"dim"`
	Chunks      int            `json:"chunks"`
	Papers      int            `json:"papers,omitempty"`
	DBBytes     int64          `json:"db_bytes,omitempty"`
	EmbedMS     float64        `json:"embed_ms"`
	IndexingMS  float64        `json:"indexing_ms"`
	QueryEvalMS float64        `json:"query_eval_ms"`
	Quality     *QualityReport `json:"quality"`
}

// FullReport combines corpus seeding time, §9.5 quality metrics, and §9.6 latency stats.
type FullReport struct {
	SeedMS      float64             `json:"seed_ms"`
	EmbedMS     float64             `json:"embed_ms,omitempty"`
	IndexingMS  float64             `json:"indexing_ms,omitempty"`
	Papers      int                 `json:"papers,omitempty"`
	DBBytes     int64               `json:"db_bytes,omitempty"`
	Embedder    string              `json:"embedder,omitempty"`
	Reranker    string              `json:"reranker,omitempty"`
	Synthetic   bool                `json:"synthetic"`
	Quality     *QualityReport      `json:"quality,omitempty"`
	Perf        *PerfReport         `json:"perf,omitempty"`
	Comparisons []ProfileComparison `json:"comparisons,omitempty"`
}

// Run executes retrieval quality and/or performance evaluation according to opts.
func Run(ctx context.Context, opts Options) (*FullReport, error) {
	if len(opts.CompareProfiles) > 0 {
		return RunCompareProfiles(ctx, opts)
	}
	if opts.Mode == "" {
		opts.Mode = "all"
	}
	switch opts.Mode {
	case "all", "quality", "perf":
	default:
		return nil, fmt.Errorf("invalid mode %q (want all, quality, or perf)", opts.Mode)
	}
	if opts.Papers <= 0 {
		opts.Papers = 10_000
	}
	if opts.Fulltext <= 0 {
		opts.Fulltext = 5_000
	}
	if opts.ChunksPaper <= 0 {
		opts.ChunksPaper = 80
	}
	synthDim := opts.Dim
	if synthDim <= 0 {
		synthDim = 256
	}
	if opts.Iters <= 0 {
		opts.Iters = 40
	}

	liveEmb, closeEmb, err := resolveLiveEmbedder(opts)
	if err != nil {
		return nil, err
	}
	if closeEmb != nil {
		defer func() { _ = closeEmb() }()
	}

	reranker, rerankerName, closeReranker, err := resolveReranker(opts)
	if err != nil {
		return nil, err
	}
	if closeReranker != nil {
		defer func() { _ = closeReranker() }()
	}

	if opts.ReuseDB {
		if opts.DBPath == "" {
			return nil, errors.New("--reuse-db requires --db")
		}
		if opts.DatasetPath != "" {
			return nil, errors.New("--reuse-db cannot be combined with --dataset")
		}
		info, err := os.Stat(opts.DBPath)
		if err != nil {
			return nil, fmt.Errorf("reuse --db %s: %w", opts.DBPath, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("reuse --db %s: path is a directory", opts.DBPath)
		}
	} else if opts.DBPath != "" {
		if _, err := os.Stat(opts.DBPath); err == nil {
			return nil, fmt.Errorf("database %s already exists; pass --reuse-db to reuse it or choose a new --db path", opts.DBPath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("stat --db %s: %w", opts.DBPath, err)
		}
	}

	actualDB := opts.DBPath
	if actualDB == "" {
		tmpDir, err := os.MkdirTemp("", "armari-eval-search-*")
		if err != nil {
			return nil, fmt.Errorf("create temp dir: %w", err)
		}
		defer os.RemoveAll(tmpDir)
		actualDB = filepath.Join(tmpDir, "eval.db")
	} else {
		if err := os.MkdirAll(filepath.Dir(actualDB), 0o755); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}

	var (
		queries   []EvalQuery
		emb       embed.Embedder
		seedDur   time.Duration
		seedStats SeedStats
	)
	if opts.DatasetPath != "" {
		t0 := time.Now()
		var err error
		queries, emb, seedStats, err = SeedExternalDatasetWithDistractors(ctx, actualDB, opts.DatasetPath, opts.Distractors, synthDim, liveEmb)
		if err != nil {
			return nil, fmt.Errorf("seed external dataset: %w", err)
		}
		seedDur = time.Since(t0)
	} else if !opts.ReuseDB {
		t0 := time.Now()
		var err error
		queries, emb, err = SeedSyntheticCorpus(ctx, actualDB, CorpusConfig{
			NumPapers:      opts.Papers,
			NumFulltext:    opts.Fulltext,
			ChunksPerPaper: opts.ChunksPaper,
			Dim:            synthDim,
		})
		if err != nil {
			return nil, fmt.Errorf("seed corpus: %w", err)
		}
		seedDur = time.Since(t0)
	}

	db, err := openEvalDB(actualDB)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	defer db.Close()

	if opts.ReuseDB {
		emb, err = resolveReusedDBEmbedder(ctx, db, opts, liveEmb)
		if err != nil {
			return nil, err
		}
	}

	_, isSynth := emb.(*SynthEmbedder)
	indexingMS := seedStats.TotalMS
	if indexingMS <= 0 {
		indexingMS = float64(seedDur.Microseconds()) / 1000.0
	}
	rep := &FullReport{
		SeedMS:     float64(seedDur.Microseconds()) / 1000.0,
		EmbedMS:    seedStats.EmbedMS,
		IndexingMS: indexingMS,
		Papers:     seedStats.Papers,
		DBBytes:    seedStats.DBBytes,
		Embedder:   emb.ModelID(),
		Reranker:   rerankerName,
		Synthetic:  isSynth,
	}

	if opts.Mode == "all" || opts.Mode == "quality" {
		if len(queries) == 0 {
			return nil, errors.New("no evaluation queries available (avoid --reuse-db with --mode=quality)")
		}
		queries = filterEvalQueries(queries, opts.QueryIDs, opts.QueryLimit)
		if len(queries) == 0 {
			return nil, errors.New("no evaluation queries matched --query-ids/--query-limit")
		}
		searcher, err := search.New(db, search.Options{
			Embedder:   NewCachedEmbedder(emb),
			Reranker:   newCachedReranker(reranker),
			RerankTopK: opts.RerankTopK,
			LibraryDir: filepath.Dir(actualDB),
		})
		if err != nil {
			return nil, fmt.Errorf("create searcher: %w", err)
		}
		qStart := time.Now()
		qrep, err := RunQualityEval(ctx, searcher, queries)
		if err != nil {
			return nil, fmt.Errorf("run quality eval: %w", err)
		}
		qrep.QueryEvalMS = float64(time.Since(qStart).Microseconds()) / 1000.0
		qrep.Embedder = emb.ModelID()
		qrep.Reranker = rerankerName
		qrep.Synthetic = isSynth
		rep.Quality = qrep
	}

	if opts.Mode == "all" || opts.Mode == "perf" {
		prep, err := RunPerfBench(ctx, db, emb, opts.Iters, liveEmb)
		if err != nil {
			return nil, fmt.Errorf("run perf bench: %w", err)
		}
		rep.Perf = prep
	}

	return rep, nil
}

func resolveReusedDBEmbedder(ctx context.Context, db *sql.DB, opts Options, liveEmb embed.Embedder) (embed.Embedder, error) {
	var activeID, activeProvider string
	var activeDim int
	err := db.QueryRowContext(ctx, `SELECT id, provider, dim FROM embedding_models WHERE active = 1 LIMIT 1`).
		Scan(&activeID, &activeProvider, &activeDim)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("reuse-db: no active embedding_models row in database")
	}
	if err != nil {
		return nil, fmt.Errorf("reuse-db: read active embedding model: %w", err)
	}

	if liveEmb != nil {
		if vr, ok := liveEmb.(interface {
			ResolveVersion(context.Context) (embed.ModelSpec, error)
		}); ok {
			if _, err := vr.ResolveVersion(ctx); err != nil {
				return nil, fmt.Errorf("resolve embedder model version: %w", err)
			}
		}
		if liveEmb.ModelID() != activeID || (activeDim > 0 && liveEmb.Dim() != activeDim) {
			return nil, fmt.Errorf(
				"reuse-db model mismatch: database has active model %q (dim=%d), embedder has %q (dim=%d)",
				activeID, activeDim, liveEmb.ModelID(), liveEmb.Dim(),
			)
		}
		return liveEmb, nil
	}

	useDim := opts.Dim
	if useDim <= 0 {
		useDim = activeDim
	}
	synth := NewSynthEmbedder(useDim)
	if activeProvider != "synth" || activeID != synth.ModelID() || (activeDim > 0 && useDim != activeDim) {
		return nil, fmt.Errorf(
			"reuse-db model mismatch: database has active model %q (provider=%s, dim=%d); pass matching --ollama-url/--embed-url or --dim=%d",
			activeID, activeProvider, activeDim, activeDim,
		)
	}
	return synth, nil
}

func resolveDefaultVaultRoot(explicit string) (string, error) {
	if v := strings.TrimSpace(explicit); v != "" {
		return filepath.Clean(v), nil
	}
	if v := strings.TrimSpace(os.Getenv("ARMARI_MODELS_DIR")); v != "" {
		return filepath.Clean(v), nil
	}
	return evalpaths.ModelsDir(), nil
}

func newEvalDownloadClient(allowNonLoopback bool) (*http.Client, error) {
	if !allowNonLoopback {
		return nil, fmt.Errorf("%w: --download-models fetches model weights over non-loopback HTTPS and requires --allow-non-loopback", privacy.ErrNonLoopbackUnconfirmed)
	}
	pol := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
	if err := pol.ConfirmNonLoopback(privacy.KindModelDownload, "https://huggingface.co"); err != nil {
		return nil, err
	}
	mgr := privacy.NewManager(pol)
	wrapped := privacy.WrapClient(&http.Client{Timeout: 5 * time.Minute}, mgr)
	return modelstore.NewDownloadHTTPClient(wrapped, false), nil
}

func newRemoteEmbedPrivacyChecker(rawURL string, allowNonLoopback bool) privacy.Checker {
	pol := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
	if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil && u.Scheme != "" && u.Host != "" && !privacy.IsLoopbackHost(u.Hostname()) && allowNonLoopback {
		_ = pol.ConfirmNonLoopback(privacy.KindEmbed, u.Scheme+"://"+u.Host)
	}
	return privacy.NewManager(pol)
}

func resolveLiveEmbedder(opts Options) (embed.Embedder, func() error, error) {
	if opts.Embedder != nil {
		return opts.Embedder, nil, nil
	}
	builtinProf := strings.TrimSpace(opts.BuiltinProfile)
	ollamaURL := strings.TrimSpace(opts.OllamaURL)
	embedURL := strings.TrimSpace(opts.EmbedURL)
	setCount := 0
	if builtinProf != "" {
		setCount++
	}
	if ollamaURL != "" {
		setCount++
	}
	if embedURL != "" {
		setCount++
	}
	if setCount > 1 {
		return nil, nil, errors.New("--builtin-profile, --ollama-url, and --embed-url are mutually exclusive")
	}
	if builtinProf != "" {
		vaultRoot, err := resolveDefaultVaultRoot(opts.VaultRoot)
		if err != nil {
			return nil, nil, err
		}
		var dlClient *http.Client
		if opts.DownloadModels {
			var err error
			dlClient, err = newEvalDownloadClient(opts.AllowNonLoopback)
			if err != nil {
				return nil, nil, err
			}
		}
		be, err := embed.NewBuiltinEmbedder(embed.BuiltinConfig{
			VaultRoot:          vaultRoot,
			Profile:            builtinProf,
			Dim:                opts.Dim,
			DownloadHTTPClient: dlClient,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("configure builtin embedder (%s): %w", builtinProf, err)
		}
		return be, be.Close, nil
	}
	if ollamaURL != "" {
		modelName := strings.TrimSpace(opts.OllamaModel)
		if modelName == "" {
			modelName = embed.DefaultModelName
		}
		modelCfg := embed.ModelConfig{Name: modelName}
		if opts.Dim > 0 {
			modelCfg.Dim = opts.Dim
		}
		oe, err := embed.NewRemote(embed.RemoteConfig{
			Provider:         "ollama",
			BaseURL:          ollamaURL,
			AllowNonLoopback: opts.AllowNonLoopback,
			Privacy:          newRemoteEmbedPrivacyChecker(ollamaURL, opts.AllowNonLoopback),
			Model:            modelCfg,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("configure ollama embedder: %w", err)
		}
		return oe, nil, nil
	}
	if embedURL != "" {
		modelName := strings.TrimSpace(opts.EmbedModel)
		if modelName == "" {
			modelName = embed.DefaultModelName
		}
		modelCfg := embed.ModelConfig{Name: modelName}
		if opts.Dim > 0 {
			modelCfg.Dim = opts.Dim
		}
		apiKey := strings.TrimSpace(opts.EmbedAPIKey)
		var keyProvider func(context.Context) (string, error)
		if apiKey != "" {
			keyProvider = func(context.Context) (string, error) { return apiKey, nil }
		}
		oai, err := embed.NewRemote(embed.RemoteConfig{
			Provider:         "openai-compatible",
			BaseURL:          embedURL,
			APIKeyProvider:   keyProvider,
			AllowNonLoopback: opts.AllowNonLoopback,
			Privacy:          newRemoteEmbedPrivacyChecker(embedURL, opts.AllowNonLoopback),
			Model:            modelCfg,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("configure openai-compatible embedder: %w", err)
		}
		return oai, nil, nil
	}
	return nil, nil, nil
}

func resolveReranker(opts Options) (search.Reranker, string, func() error, error) {
	if opts.Reranker != nil {
		if nr, ok := opts.Reranker.(interface{ ModelID() string }); ok {
			return opts.Reranker, nr.ModelID(), nil, nil
		}
		return opts.Reranker, "custom", nil, nil
	}
	if !opts.Rerank {
		return nil, "", nil, nil
	}
	vaultRoot, err := resolveDefaultVaultRoot(opts.VaultRoot)
	if err != nil {
		return nil, "", nil, err
	}
	var dlClient *http.Client
	if opts.DownloadModels {
		var err error
		dlClient, err = newEvalDownloadClient(opts.AllowNonLoopback)
		if err != nil {
			return nil, "", nil, err
		}
	}
	rr, err := embed.NewHugotReranker(embed.RerankerConfig{
		VaultRoot:          vaultRoot,
		Model:              strings.TrimSpace(opts.RerankModel),
		DownloadHTTPClient: dlClient,
	})
	if err != nil {
		return nil, "", nil, fmt.Errorf("configure builtin reranker: %w", err)
	}
	return rr, rr.ModelID(), rr.Close, nil
}

// RunCompareProfiles evaluates each profile token (e.g., "fast", "quality", "max",
// "fast+rerank", "quality+rerank", "max+rerank") on the same dataset and returns a unified report.
func RunCompareProfiles(ctx context.Context, opts Options) (*FullReport, error) {
	if opts.DatasetPath == "" {
		return nil, errors.New("--compare requires --dataset")
	}
	tmpDir, err := os.MkdirTemp("", "armari-eval-compare-*")
	if err != nil {
		return nil, fmt.Errorf("create compare temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	type seededProfile struct {
		dbPath  string
		queries []EvalQuery
		emb     embed.Embedder
		closeFn func() error
		stats   SeedStats
	}
	seeded := make(map[string]*seededProfile)
	defer func() {
		for _, sp := range seeded {
			if sp.closeFn != nil {
				_ = sp.closeFn()
			}
		}
	}()

	var sharedReranker search.Reranker
	var sharedRerankerName string
	var closeSharedReranker func() error
	needsReranker := false
	for _, rawSpec := range opts.CompareProfiles {
		if strings.Contains(strings.ToLower(rawSpec), "+rerank") {
			needsReranker = true
			break
		}
	}
	if needsReranker {
		rrOpts := opts
		rrOpts.Rerank = true
		var rErr error
		sharedReranker, sharedRerankerName, closeSharedReranker, rErr = resolveReranker(rrOpts)
		if rErr != nil {
			return nil, rErr
		}
		if closeSharedReranker != nil {
			defer func() { _ = closeSharedReranker() }()
		}
	}

	synthDim := opts.Dim
	if synthDim <= 0 {
		synthDim = 256
	}

	comparisons := make([]ProfileComparison, 0, len(opts.CompareProfiles))
	for idx, rawSpec := range opts.CompareProfiles {
		spec := strings.TrimSpace(rawSpec)
		if spec == "" {
			continue
		}
		withRerank := false
		baseProf := spec
		if strings.HasSuffix(strings.ToLower(spec), "+rerank") {
			withRerank = true
			baseProf = strings.TrimSpace(spec[:len(spec)-len("+rerank")])
		}

		sp, ok := seeded[baseProf]
		if !ok {
			profOpts := opts
			profOpts.CompareProfiles = nil
			profOpts.Rerank = false
			profOpts.Reranker = nil
			if strings.EqualFold(baseProf, "synth") || strings.EqualFold(baseProf, "synthetic") {
				profOpts.BuiltinProfile = ""
			} else {
				profOpts.BuiltinProfile = baseProf
			}
			liveEmb, closeFn, err := resolveLiveEmbedder(profOpts)
			if err != nil {
				return nil, fmt.Errorf("profile %q: %w", spec, err)
			}
			dbPath := filepath.Join(tmpDir, fmt.Sprintf("prof-%d-%s.db", idx, strings.ReplaceAll(baseProf, "/", "_")))
			queries, usedEmb, stats, err := SeedExternalDatasetWithDistractors(ctx, dbPath, opts.DatasetPath, opts.Distractors, synthDim, liveEmb)
			if err != nil {
				if closeFn != nil {
					_ = closeFn()
				}
				return nil, fmt.Errorf("profile %q seed: %w", spec, err)
			}
			sp = &seededProfile{
				dbPath:  dbPath,
				queries: queries,
				emb:     usedEmb,
				closeFn: closeFn,
				stats:   stats,
			}
			seeded[baseProf] = sp
			fmt.Fprintf(os.Stderr, "[compare] seeded %s: %d papers, %d chunks in %.1f ms (embed %.1f ms), db %.1f MiB, distractors %d loaded / %d skipped\n",
				baseProf, sp.stats.Papers, sp.stats.ChunkCount, sp.stats.TotalMS, sp.stats.EmbedMS,
				float64(sp.stats.DBBytes)/(1<<20), sp.stats.DistractorsLoaded, sp.stats.DistractorsSkipped)
		}

		evalQueries := filterEvalQueries(sp.queries, opts.QueryIDs, opts.QueryLimit)
		if len(evalQueries) == 0 {
			return nil, fmt.Errorf("profile %q: no evaluation queries matched --query-ids/--query-limit", spec)
		}

		db, err := openEvalDB(sp.dbPath)
		if err != nil {
			return nil, fmt.Errorf("profile %q open db: %w", spec, err)
		}
		var rr search.Reranker
		var rrName string
		if withRerank {
			rr = sharedReranker
			rrName = sharedRerankerName
		}
		searcher, err := search.New(db, search.Options{
			Embedder:   NewCachedEmbedder(sp.emb),
			Reranker:   rr,
			RerankTopK: opts.RerankTopK,
			LibraryDir: tmpDir,
		})
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("profile %q searcher: %w", spec, err)
		}
		qStart := time.Now()
		qrep, err := RunQualityEval(ctx, searcher, evalQueries)
		qMS := float64(time.Since(qStart).Microseconds()) / 1000.0
		_ = db.Close()
		fmt.Fprintf(os.Stderr, "[compare] evaluated %s (%d queries): %.1f ms\n", spec, len(evalQueries), qMS)
		if err != nil {
			return nil, fmt.Errorf("profile %q quality eval: %w", spec, err)
		}
		_, isSynth := sp.emb.(*SynthEmbedder)
		qrep.Embedder = sp.emb.ModelID()
		qrep.Reranker = rrName
		qrep.Synthetic = isSynth
		qrep.QueryEvalMS = qMS

		comparisons = append(comparisons, ProfileComparison{
			Profile:     spec,
			Embedder:    sp.emb.ModelID(),
			Reranker:    rrName,
			Dim:         sp.emb.Dim(),
			Chunks:      sp.stats.ChunkCount,
			Papers:      sp.stats.Papers,
			DBBytes:     sp.stats.DBBytes,
			EmbedMS:     sp.stats.EmbedMS,
			IndexingMS:  sp.stats.TotalMS,
			QueryEvalMS: qMS,
			Quality:     qrep,
		})
	}

	return &FullReport{
		Comparisons: comparisons,
	}, nil
}

// PrintReport renders rep in human-readable form to w.
func PrintReport(w io.Writer, rep *FullReport) {
	if rep == nil {
		return
	}
	if len(rep.Comparisons) > 0 {
		fmt.Fprintln(w, "=== Embedding Profile Comparison ===")
		fmt.Fprintf(w, "%-18s %-6s %-10s %-10s %-10s %-10s %-10s %-10s %-10s %-10s\n",
			"Profile", "Dim", "EmbedMS", "IndexMS", "PaperR@1", "PaperR@5", "PaperR@10", "PaperMRR", "PassR@10", "PassMRR")
		for _, c := range rep.Comparisons {
			var hyb ModeMetrics
			if c.Quality != nil {
				for _, m := range c.Quality.Modes {
					if m.Mode == "hybrid" {
						hyb = m
						break
					}
				}
			}
			fmt.Fprintf(w, "%-18s %-6d %-10.1f %-10.1f %-10.4f %-10.4f %-10.4f %-10.4f %-10.4f %-10.4f\n",
				c.Profile, c.Dim, c.EmbedMS, c.IndexingMS,
				hyb.PaperRecall1, hyb.PaperRecall5, hyb.PaperRecall10, hyb.PaperMRR,
				hyb.PassageRecall10, hyb.PassageMRR)
		}
		fmt.Fprintln(w)
		return
	}
	if rep.Synthetic {
		fmt.Fprintf(w, "WARNING: SYNTHETIC embedder (%s) — offline hash-projected vectors; do not compare against real model recall.\n\n", rep.Embedder)
	} else if rep.Embedder != "" {
		fmt.Fprintf(w, "Embedder: %s\n", rep.Embedder)
		if rep.Reranker != "" {
			fmt.Fprintf(w, "Reranker: %s\n", rep.Reranker)
		}
		fmt.Fprintln(w)
	}
	if rep.IndexingMS > 0 || rep.SeedMS > 0 {
		fmt.Fprintf(w, "Corpus seed/index time: %.1f ms (embed: %.1f ms)\n\n", max(rep.IndexingMS, rep.SeedMS), rep.EmbedMS)
	}
	if rep.Quality != nil {
		fmt.Fprintln(w, "=== Retrieval Quality ===")
		fmt.Fprintf(w, "%-24s %-8s %-10s %-10s %-12s %-10s %-10s %-10s %-12s %-10s %-10s\n",
			"Mode", "Queries", "PaperR@1", "PaperR@5", "PaperR@10", "PaperMRR", "PassR@1", "PassR@5", "PassR@10", "PassMRR", "ElapsedMS")
		for _, m := range rep.Quality.Modes {
			fmt.Fprintf(w, "%-24s %-8d %-10.4f %-10.4f %-12.4f %-10.4f %-10.4f %-10.4f %-12.4f %-10.4f %-10.1f\n",
				m.Mode, m.Queries,
				m.PaperRecall1, m.PaperRecall5, m.PaperRecall10, m.PaperMRR,
				m.PassageRecall1, m.PassageRecall5, m.PassageRecall10, m.PassageMRR, m.ElapsedMS)
		}
		if len(rep.Quality.ByLanguage) > 0 {
			langs := make([]string, 0, len(rep.Quality.ByLanguage))
			for l := range rep.Quality.ByLanguage {
				langs = append(langs, l)
			}
			sort.Strings(langs)
			fmt.Fprintln(w, "\nBy Language:")
			for _, lang := range langs {
				fmt.Fprintf(w, "  [%s]\n", lang)
				for _, m := range rep.Quality.ByLanguage[lang] {
					fmt.Fprintf(w, "    %-24s PaperR@1=%.4f PaperR@5=%.4f PaperR@10=%.4f PaperMRR=%.4f PassR@10=%.4f PassMRR=%.4f\n",
						m.Mode, m.PaperRecall1, m.PaperRecall5, m.PaperRecall10, m.PaperMRR, m.PassageRecall10, m.PassageMRR)
				}
			}
		}
		if len(rep.Quality.ByCategory) > 0 {
			cats := make([]string, 0, len(rep.Quality.ByCategory))
			for c := range rep.Quality.ByCategory {
				cats = append(cats, c)
			}
			sort.Strings(cats)
			fmt.Fprintln(w, "\nBy Category:")
			for _, cat := range cats {
				fmt.Fprintf(w, "  [%s]\n", cat)
				for _, m := range rep.Quality.ByCategory[cat] {
					fmt.Fprintf(w, "    %-24s PaperR@10=%.4f PaperMRR=%.4f PassageR@10=%.4f PassageMRR=%.4f\n",
						m.Mode, m.PaperRecall10, m.PaperMRR, m.PassageRecall10, m.PassageMRR)
				}
			}
		}
		fmt.Fprintln(w)
	}

	if rep.Perf != nil {
		p := rep.Perf
		fmt.Fprintf(w, "=== Performance: %d papers (%d fulltext), %d chunks ===\n",
			p.Papers, p.FulltextPapers, p.Chunks)
		fmt.Fprintf(w, "Vector index cold load: %.2f ms (target < 2000 ms)\n", p.VectorLoadMS)
		printLatencyLine(w, "Metadata filter (< 50 ms p95)", p.MetadataFilter)
		printLatencyLine(w, "Metadata has:pdf (unindexed)", p.MetadataHasPDF)
		printLatencyLine(w, "Hybrid unfiltered (< 200 ms p95)", p.HybridUnfiltered)
		printLatencyLine(w, "Hybrid filtered (< 200 ms p95)", p.HybridFiltered)
		printLatencyLine(w, "Passage hybrid (max_tokens=2000)", p.PassageHybrid)
		if p.OllamaEndToEnd != nil {
			printLatencyLine(w, "Ollama end-to-end (recorded)", *p.OllamaEndToEnd)
		}
	}
}

func printLatencyLine(w io.Writer, label string, s LatencyStats) {
	fmt.Fprintf(w, "%-34s n=%-3d p50=%6.2f ms  p95=%6.2f ms  p99=%6.2f ms  mean=%6.2f ms  max=%6.2f ms\n",
		label, s.Count, s.P50MS, s.P95MS, s.P99MS, s.MeanMS, s.MaxMS)
}

// ModeMetrics holds Recall@1/5/10 and MRR for paper-level and passage-level retrieval.
type ModeMetrics struct {
	Mode            string  `json:"mode"` // "keyword", "semantic", "hybrid"
	Queries         int     `json:"queries"`
	PaperRecall1    float64 `json:"paper_recall_1"`
	PaperRecall5    float64 `json:"paper_recall_5"`
	PaperRecall10   float64 `json:"paper_recall_10"`
	PaperMRR        float64 `json:"paper_mrr"`
	PassageRecall1  float64 `json:"passage_recall_1"`
	PassageRecall5  float64 `json:"passage_recall_5"`
	PassageRecall10 float64 `json:"passage_recall_10"`
	PassageMRR      float64 `json:"passage_mrr"`
	// ElapsedMS is the wall time of the whole mode (all paper and passage queries); total row only.
	ElapsedMS float64 `json:"elapsed_ms,omitempty"`
}

// QualityReport summarizes §9.5 evaluation across keyword, semantic, and hybrid modes.
type QualityReport struct {
	Embedder    string                   `json:"embedder,omitempty"`
	Reranker    string                   `json:"reranker,omitempty"`
	Synthetic   bool                     `json:"synthetic"`
	QueryEvalMS float64                  `json:"query_eval_ms,omitempty"`
	Modes       []ModeMetrics            `json:"modes"`
	ByCategory  map[string][]ModeMetrics `json:"by_category,omitempty"`
	ByLanguage  map[string][]ModeMetrics `json:"by_language,omitempty"`
	// PerQuery lists the paper-level result of every query in every mode, for
	// paired comparisons (bootstrap, win/loss) between runs.
	PerQuery []QueryMetrics `json:"per_query,omitempty"`
}

// QueryMetrics is the paper-level result of one query in one mode.
type QueryMetrics struct {
	Mode          string  `json:"mode"`
	ID            string  `json:"id"`
	Language      string  `json:"language,omitempty"`
	PaperRecall10 float64 `json:"paper_recall_10"`
	PaperMRR      float64 `json:"paper_mrr"`
	// Top10 lists the retrieved paper ids (best first), so callers can compute
	// precision and hit rates against a gold set of their own.
	Top10 []string `json:"top10,omitempty"`
}

// PerfReport summarizes §9.6 performance measurements.
type PerfReport struct {
	Papers           int           `json:"papers"`
	FulltextPapers   int           `json:"fulltext_papers"`
	Chunks           int           `json:"chunks"`
	VectorLoadMS     float64       `json:"vector_load_ms"`
	MetadataFilter   LatencyStats  `json:"metadata_filter"`
	MetadataHasPDF   LatencyStats  `json:"metadata_has_pdf"`
	HybridUnfiltered LatencyStats  `json:"hybrid_unfiltered"`
	HybridFiltered   LatencyStats  `json:"hybrid_filtered"`
	PassageHybrid    LatencyStats  `json:"passage_hybrid"`
	OllamaEndToEnd   *LatencyStats `json:"ollama_end_to_end,omitempty"`
}

// cachedEmbedder wraps an Embedder with precomputed query vectors so the
// retrieval-only benchmark excludes query-embedding compute time (§9.6).
type cachedEmbedder struct {
	inner embed.Embedder
	mu    sync.RWMutex
	cache map[string][]float32
}

// NewCachedEmbedder wraps inner with an in-memory query vector cache.
func NewCachedEmbedder(inner embed.Embedder) embed.Embedder {
	return newCachedEmbedder(inner)
}

func newCachedEmbedder(inner embed.Embedder) *cachedEmbedder {
	return &cachedEmbedder{
		inner: inner,
		cache: make(map[string][]float32),
	}
}

func (c *cachedEmbedder) ModelID() string { return c.inner.ModelID() }
func (c *cachedEmbedder) Dim() int        { return c.inner.Dim() }

func (c *cachedEmbedder) EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error) {
	return c.inner.EmbedDocuments(ctx, texts)
}

func (c *cachedEmbedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	c.mu.RLock()
	v, ok := c.cache[text]
	c.mu.RUnlock()
	if ok {
		return v, nil
	}
	if _, ok := privacy.RequestMetaFromContext(ctx); !ok {
		ctx = privacy.WithRequestMeta(ctx, privacy.RequestMeta{
			Kind:    privacy.KindEmbed,
			Private: false,
			Source:  "searcheval-query",
		})
	}
	v, err := c.inner.EmbedQuery(ctx, text)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.cache[text] = v
	c.mu.Unlock()
	return v, nil
}

// RunQualityEval runs Pure Keyword, Pure Semantic, and Hybrid RRF on queries
// and computes Paper Recall@10, Paper MRR, Passage Recall@10, and Passage MRR (§9.5).
func RunQualityEval(ctx context.Context, searcher *search.Searcher, queries []EvalQuery) (*QualityReport, error) {
	modes := []evalMode{
		{name: "keyword", disableSemantic: true},
		{name: "semantic", disableKeyword: true},
		{name: "hybrid"},
		// Keyword search that reruns as "match any word" when a plain multi-word query finds nothing
		// (the opt-in the UI offers); the plain keyword row above stays the default behaviour.
		{name: "keyword+any", disableSemantic: true, matchAny: true},
	}
	report := &QualityReport{
		Modes:      make([]ModeMetrics, 0, len(modes)),
		ByCategory: make(map[string][]ModeMetrics),
		ByLanguage: make(map[string][]ModeMetrics),
	}

	for _, m := range modes {
		start := time.Now()
		mm, catStats, langStats, perQuery, err := evalOneMode(ctx, searcher, queries, m)
		mm.ElapsedMS = float64(time.Since(start).Microseconds()) / 1000.0
		if err != nil {
			return nil, err
		}
		report.Modes = append(report.Modes, mm)
		report.PerQuery = append(report.PerQuery, perQuery...)
		for cat, cm := range catStats {
			report.ByCategory[cat] = append(report.ByCategory[cat], cm)
		}
		for lang, lm := range langStats {
			report.ByLanguage[lang] = append(report.ByLanguage[lang], lm)
		}
	}

	return report, nil
}

// evalMode is one row of the quality table.
type evalMode struct {
	name            string
	disableKeyword  bool
	disableSemantic bool
	matchAny        bool // fall back to the rewrite only when the first page is empty
}

func evalOneMode(
	ctx context.Context,
	searcher *search.Searcher,
	queries []EvalQuery,
	m evalMode,
) (ModeMetrics, map[string]ModeMetrics, map[string]ModeMetrics, []QueryMetrics, error) {
	modeName, disableKeyword, disableSemantic, matchAny := m.name, m.disableKeyword, m.disableSemantic, m.matchAny
	type accum struct {
		paperCount   int
		paperRec1Sum float64
		paperRec5Sum float64
		paperRecSum  float64
		paperMRRSum  float64
		passCount    int
		passRec1Sum  float64
		passRec5Sum  float64
		passRecSum   float64
		passMRRSum   float64
	}

	var total accum
	var perQuery []QueryMetrics
	byCat := make(map[string]*accum)
	byLang := make(map[string]*accum)

	for _, q := range queries {
		catAcc := byCat[q.Category]
		if catAcc == nil && q.Category != "" {
			catAcc = &accum{}
			byCat[q.Category] = catAcc
		}
		langKey := strings.ToLower(strings.TrimSpace(q.Language))
		langAcc := byLang[langKey]
		if langAcc == nil && langKey != "" {
			langAcc = &accum{}
			byLang[langKey] = langAcc
		}

		if len(q.RelevantPapers) > 0 {
			res, err := searcher.SearchPapers(ctx, search.PaperSearchRequest{
				Query:           q.Query,
				Limit:           10,
				DisableKeyword:  disableKeyword,
				DisableSemantic: disableSemantic,
			})
			if err == nil && matchAny && len(res.Hits) == 0 {
				if relaxed, _, ok := search.MatchAnyQuery(q.Query); ok {
					res, err = searcher.SearchPapers(ctx, search.PaperSearchRequest{Query: relaxed, Limit: 10, DisableKeyword: disableKeyword, DisableSemantic: disableSemantic})
				}
			}
			if err != nil {
				return ModeMetrics{}, nil, nil, nil, fmt.Errorf("eval %s paper query %s: %w", modeName, q.ID, err)
			}
			if !disableSemantic && !res.SemanticAvailable {
				return ModeMetrics{}, nil, nil, nil, fmt.Errorf("eval %s paper query %s semantic search degraded: %s", modeName, q.ID, res.DegradedReason)
			}
			if !disableSemantic && strings.Contains(res.DegradedReason, "rerank") {
				return ModeMetrics{}, nil, nil, nil, fmt.Errorf("eval %s paper query %s reranker degraded: %s", modeName, q.ID, res.DegradedReason)
			}
			retrieved := make([]string, len(res.Hits))
			for i, h := range res.Hits {
				retrieved[i] = h.PaperID
			}
			relSet := make(map[string]struct{}, len(q.RelevantPapers))
			for _, id := range q.RelevantPapers {
				relSet[id] = struct{}{}
			}
			rec1 := PaperRecallAtK(retrieved, relSet, 1)
			rec5 := PaperRecallAtK(retrieved, relSet, 5)
			rec10 := PaperRecallAtK(retrieved, relSet, 10)
			mrr := PaperMRR(retrieved, relSet, 10)
			perQuery = append(perQuery, QueryMetrics{Mode: modeName, ID: q.ID, Language: langKey, PaperRecall10: rec10, PaperMRR: mrr, Top10: retrieved})
			for _, target := range []*accum{&total, catAcc, langAcc} {
				if target == nil {
					continue
				}
				target.paperCount++
				target.paperRec1Sum += rec1
				target.paperRec5Sum += rec5
				target.paperRecSum += rec10
				target.paperMRRSum += mrr
			}
		}

		if len(q.ExpectedQuotes) > 0 {
			pres, err := searcher.SearchPapers(ctx, search.PaperSearchRequest{
				Query:           q.Query,
				Limit:           10,
				DisableKeyword:  disableKeyword,
				DisableSemantic: disableSemantic,
			})
			if err == nil && matchAny && len(pres.Hits) == 0 {
				if relaxed, _, ok := search.MatchAnyQuery(q.Query); ok {
					pres, err = searcher.SearchPapers(ctx, search.PaperSearchRequest{
						Query:           relaxed,
						Limit:           10,
						DisableKeyword:  disableKeyword,
						DisableSemantic: disableSemantic,
					})
				}
			}
			if err != nil {
				return ModeMetrics{}, nil, nil, nil, fmt.Errorf("eval %s excerpt query %s: %w", modeName, q.ID, err)
			}
			if !disableSemantic && !pres.SemanticAvailable {
				return ModeMetrics{}, nil, nil, nil, fmt.Errorf("eval %s excerpt query %s semantic search degraded: %s", modeName, q.ID, pres.DegradedReason)
			}
			if !disableSemantic && strings.Contains(pres.DegradedReason, "rerank") {
				return ModeMetrics{}, nil, nil, nil, fmt.Errorf("eval %s excerpt query %s reranker degraded: %s", modeName, q.ID, pres.DegradedReason)
			}
			var passTexts []string
			for _, h := range pres.Hits {
				for _, sn := range h.Snippets {
					passTexts = append(passTexts, sn.Text)
				}
			}
			rec1, _ := PassageRecallAndMRR(passTexts, q.ExpectedQuotes, 1)
			rec5, _ := PassageRecallAndMRR(passTexts, q.ExpectedQuotes, 5)
			rec10, mrr := PassageRecallAndMRR(passTexts, q.ExpectedQuotes, 10)
			for _, target := range []*accum{&total, catAcc, langAcc} {
				if target == nil {
					continue
				}
				target.passCount++
				target.passRec1Sum += rec1
				target.passRec5Sum += rec5
				target.passRecSum += rec10
				target.passMRRSum += mrr
			}
		}
	}

	toMetrics := func(a accum) ModeMetrics {
		out := ModeMetrics{
			Mode:    modeName,
			Queries: max(a.paperCount, a.passCount),
		}
		if a.paperCount > 0 {
			n := float64(a.paperCount)
			out.PaperRecall1 = a.paperRec1Sum / n
			out.PaperRecall5 = a.paperRec5Sum / n
			out.PaperRecall10 = a.paperRecSum / n
			out.PaperMRR = a.paperMRRSum / n
		}
		if a.passCount > 0 {
			n := float64(a.passCount)
			out.PassageRecall1 = a.passRec1Sum / n
			out.PassageRecall5 = a.passRec5Sum / n
			out.PassageRecall10 = a.passRecSum / n
			out.PassageMRR = a.passMRRSum / n
		}
		return out
	}

	catOut := make(map[string]ModeMetrics, len(byCat))
	for cat, a := range byCat {
		catOut[cat] = toMetrics(*a)
	}
	langOut := make(map[string]ModeMetrics, len(byLang))
	for lang, a := range byLang {
		langOut[lang] = toMetrics(*a)
	}
	return toMetrics(total), catOut, langOut, perQuery, nil
}

// RunPerfBench measures §9.6 latency and load targets on db.
func RunPerfBench(
	ctx context.Context,
	db *sql.DB,
	emb embed.Embedder,
	iterations int,
	ollamaEmb embed.Embedder,
) (*PerfReport, error) {
	if iterations <= 0 {
		iterations = 40
	}

	var papers, fulltext, docCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE deleted_at IS NULL`).Scan(&papers); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT paper_id) FROM attachments`).Scan(&fulltext); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_docs WHERE status = 'ok'`).Scan(&docCount); err != nil {
		return nil, err
	}

	// 1. Measure vector index cold load time (< 2 s target).
	idx := vindex.NewFlat(0)
	src := vindex.NewSQLSource(db)
	loadStart := time.Now()
	if err := idx.Load(ctx, src, emb.ModelID()); err != nil {
		return nil, fmt.Errorf("load vector index: %w", err)
	}
	loadDur := time.Since(loadStart)
	if docCount > 0 && idx.Len() == 0 {
		return nil, fmt.Errorf("vector index loaded 0 vectors for model %q (paper_docs=%d)", emb.ModelID(), docCount)
	}

	cachedEmb := newCachedEmbedder(emb)
	searcher, err := search.New(db, search.Options{
		Embedder:     cachedEmb,
		VectorIndex:  idx,
		VectorSource: src,
		LibraryDir:   "/tmp/armari-eval",
	})
	if err != nil {
		return nil, err
	}

	// Warm SQLite page cache & query-vector cache + chunk-paper index before timing.
	metaQueries := []string{
		"year:>=2022 tag:tabular",
		"venue:ICLR rating:>=3",
		"year:>=2021 -tag:crypto",
		"tag:rag year:<=2024",
		"author:Scholar0 rating:>=2",
	}
	hasPDFQueries := []string{
		"rating:>=4 has:pdf",
	}
	unfilteredQueries := []string{
		"contrastive tabular corruption",
		"kv-cache quantization eviction",
		"speculative draft verification",
		"retrieval grounding citation",
		"向量索引",
	}
	filteredQueries := []string{
		"year:>=2022 tag:tabular contrastive learning",
		"venue:NeurIPS kv-cache quantization",
		"year:>=2021 tag:rag retrieval grounding",
		"rating:>=2 speculative decoding",
		"tag:database sqlite quantized",
	}

	allWarm := append(append(append(append([]string{}, metaQueries...), hasPDFQueries...), unfilteredQueries...), filteredQueries...)
	for _, q := range allWarm {
		if _, err := searcher.SearchPapers(ctx, search.PaperSearchRequest{Query: q, Limit: 20}); err != nil {
			return nil, fmt.Errorf("warmup query %q: %w", q, err)
		}
	}

	// 2. Metadata filter queries (< 50 ms p95 target).
	metaDurs := make([]time.Duration, 0, iterations)
	for i := 0; i < iterations; i++ {
		q := metaQueries[i%len(metaQueries)]
		t0 := time.Now()
		if _, err := searcher.SearchPapers(ctx, search.PaperSearchRequest{Query: q, Limit: 20}); err != nil {
			return nil, err
		}
		metaDurs = append(metaDurs, time.Since(t0))
	}

	// 2b. Unindexed attachment predicate query (diagnostic for schema index gap).
	hasPDFDurs := make([]time.Duration, 0, 5)
	for i := 0; i < 5; i++ {
		t0 := time.Now()
		if _, err := searcher.SearchPapers(ctx, search.PaperSearchRequest{Query: hasPDFQueries[0], Limit: 20}); err != nil {
			return nil, err
		}
		hasPDFDurs = append(hasPDFDurs, time.Since(t0))
	}

	// 3. Unfiltered hybrid paper search (< 200 ms p95 target).
	unfiltDurs := make([]time.Duration, 0, iterations)
	for i := 0; i < iterations; i++ {
		q := unfilteredQueries[i%len(unfilteredQueries)]
		t0 := time.Now()
		if _, err := searcher.SearchPapers(ctx, search.PaperSearchRequest{Query: q, Limit: 20}); err != nil {
			return nil, err
		}
		unfiltDurs = append(unfiltDurs, time.Since(t0))
	}

	// 4. Filtered hybrid paper search (< 200 ms p95 target).
	filtDurs := make([]time.Duration, 0, iterations)
	for i := 0; i < iterations; i++ {
		q := filteredQueries[i%len(filteredQueries)]
		t0 := time.Now()
		if _, err := searcher.SearchPapers(ctx, search.PaperSearchRequest{Query: q, Limit: 20}); err != nil {
			return nil, err
		}
		filtDurs = append(filtDurs, time.Since(t0))
	}

	// 5. Forest + excerpt hybrid search.
	passDurs := make([]time.Duration, 0, iterations)
	for i := 0; i < iterations; i++ {
		q := unfilteredQueries[i%len(unfilteredQueries)]
		t0 := time.Now()
		if _, err := searcher.SearchPapers(ctx, search.PaperSearchRequest{Query: q, Mode: search.SearchModeForest, Limit: 10}); err != nil {
			return nil, err
		}
		passDurs = append(passDurs, time.Since(t0))
	}

	rep := &PerfReport{
		Papers:           papers,
		FulltextPapers:   fulltext,
		Chunks:           docCount,
		VectorLoadMS:     float64(loadDur.Microseconds()) / 1000.0,
		MetadataFilter:   SummarizeLatencies(metaDurs),
		MetadataHasPDF:   SummarizeLatencies(hasPDFDurs),
		HybridUnfiltered: SummarizeLatencies(unfiltDurs),
		HybridFiltered:   SummarizeLatencies(filtDurs),
		PassageHybrid:    SummarizeLatencies(passDurs),
	}

	// 6. Optional Ollama end-to-end measurement (only recorded, no target).
	if ollamaEmb != nil {
		if docCount > 0 && idx.Dim() > 0 && ollamaEmb.Dim() != idx.Dim() {
			return nil, fmt.Errorf("ollama end-to-end dimension mismatch: embedder dim=%d, vector index dim=%d", ollamaEmb.Dim(), idx.Dim())
		}
		e2eIdx := vindex.VectorIndex(idx)
		if ollamaEmb.ModelID() != emb.ModelID() {
			e2eIdx = preloadedVectorIndex{inner: idx}
		}
		e2eSearcher, err := search.New(db, search.Options{
			Embedder:     ollamaEmb,
			VectorIndex:  e2eIdx,
			VectorSource: src,
			LibraryDir:   "/tmp/armari-eval",
		})
		if err != nil {
			return nil, err
		}
		// Warm up Ollama once; fail fast if embedding fails.
		if _, err := ollamaEmb.EmbedQuery(ctx, unfilteredQueries[0]); err != nil {
			return nil, fmt.Errorf("ollama end-to-end warmup embed: %w", err)
		}
		e2eDurs := make([]time.Duration, 0, 5)
		for i := 0; i < 5; i++ {
			q := unfilteredQueries[i%len(unfilteredQueries)]
			t0 := time.Now()
			res, err := e2eSearcher.SearchPapers(ctx, search.PaperSearchRequest{Query: q, Limit: 20})
			if err != nil {
				return nil, err
			}
			if docCount > 0 && !res.SemanticAvailable {
				return nil, fmt.Errorf("ollama end-to-end search degraded: %s", res.DegradedReason)
			}
			e2eDurs = append(e2eDurs, time.Since(t0))
		}
		stats := SummarizeLatencies(e2eDurs)
		rep.OllamaEndToEnd = &stats
	}

	return rep, nil
}

// preloadedVectorIndex implements vindex.VectorIndex without search.LoadableVectorIndex
// so Searcher does not reload or wipe preloaded vectors when benchmarking a live
// query embedder whose ModelID differs from the seeded corpus embeddings.
type preloadedVectorIndex struct {
	inner vindex.VectorIndex
}

func (p preloadedVectorIndex) Upsert(id int64, vec []int8) error {
	return p.inner.Upsert(id, vec)
}

func (p preloadedVectorIndex) Delete(id int64) error {
	return p.inner.Delete(id)
}

func (p preloadedVectorIndex) Search(query []int8, k int, allow *vindex.Bitmap) ([]vindex.Hit, error) {
	return p.inner.Search(query, k, allow)
}

func filterEvalQueries(queries []EvalQuery, ids []string, limit int) []EvalQuery {
	out := queries
	if len(ids) > 0 {
		want := make(map[string]bool, len(ids))
		for _, id := range ids {
			if t := strings.TrimSpace(id); t != "" {
				want[t] = true
			}
		}
		filtered := make([]EvalQuery, 0, len(want))
		for _, q := range queries {
			if want[q.ID] {
				filtered = append(filtered, q)
			}
		}
		out = filtered
	}
	if limit > 0 && limit < len(out) {
		// Group by language and pick round-robin so multilingual subsets stay balanced.
		byLang := make(map[string][]EvalQuery)
		var langOrder []string
		for _, q := range out {
			lang := strings.ToLower(strings.TrimSpace(q.Language))
			if _, ok := byLang[lang]; !ok {
				langOrder = append(langOrder, lang)
			}
			byLang[lang] = append(byLang[lang], q)
		}
		sort.Strings(langOrder)
		balanced := make([]EvalQuery, 0, limit)
		for idx := 0; len(balanced) < limit; idx++ {
			added := false
			for _, lang := range langOrder {
				list := byLang[lang]
				if idx < len(list) {
					balanced = append(balanced, list[idx])
					added = true
					if len(balanced) == limit {
						break
					}
				}
			}
			if !added {
				break
			}
		}
		out = balanced
	}
	return out
}

// cachedReranker memoises reranker scores by (query, candidate window): paper and passage
// searches of one query, and the pure-reorder and blend rows, rerank identical windows.
type cachedReranker struct {
	inner search.Reranker
	mu    sync.Mutex
	cache map[string][]float64
}

func newCachedReranker(inner search.Reranker) search.Reranker {
	if inner == nil {
		return nil
	}
	return &cachedReranker{inner: inner, cache: make(map[string][]float64)}
}

func (c *cachedReranker) Rerank(ctx context.Context, query string, docs []string) ([]float64, error) {
	key := query + "\x00" + strings.Join(docs, "\x01")
	c.mu.Lock()
	v, ok := c.cache[key]
	c.mu.Unlock()
	if ok {
		return v, nil
	}
	v, err := c.inner.Rerank(ctx, query, docs)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.cache[key] = v
	c.mu.Unlock()
	return v, nil
}

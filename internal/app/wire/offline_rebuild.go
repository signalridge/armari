package wire

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/pdftext"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"github.com/signalridge/armari/internal/platform/store"
)

const (
	defaultOfflineBatchSize = 50
	offlineEmbedBatchSize   = 32
	offlineFTSMergePages    = 500
	offlineFTSMergeMaxLoops = 200
)

// OfflineRebuildOptions configures an offline parallel paper-level index rebuild.
// Callers (such as `armari index rebuild --offline`) must ensure no resident
// daemon is holding this library open before invoking RunOfflineRebuild.
type OfflineRebuildOptions struct {
	// DBDir is the directory containing armari.db.
	DBDir string
	// LibraryDir is the base directory for managed PDF attachments.
	LibraryDir string
	// DataDir is the application data directory used to locate the builtin model vault.
	DataDir string
	// ConfigPath is an optional path to config.toml for resolving embedding configuration.
	ConfigPath string
	// Workers controls PDFium parser concurrency. Defaults to max(1, NumCPU/4).
	Workers int
	// BatchSize is the number of parsed attachments committed per SQLite transaction (default 50).
	BatchSize int
	// ExcludeVenues lists venue tokens (case-insensitive substring match against
	// papers.venue / papers.venue_short) skipped during parsing and embedding.
	ExcludeVenues []string
	// DropDerived clears builtin derived index rows (preserving paid cloud parses
	// and cloud_parse_jobs), clears paper_embeddings & pending parse/chunk jobs,
	// and runs VACUUM before rebuilding. Interrupted --drop-derived runs resume
	// safely without wiping progress a second time.
	DropDerived bool
	// RetryFailed re-attempts attachments whose existing paper_docs row has status='failed'.
	RetryFailed bool
	// Semantic overrides per-library settings['indexing.semantic_enabled'] when non-nil.
	// When nil, the existing DB setting is honored.
	Semantic *bool
	// Embedder overrides the embedding backend (intended for tests or callers with
	// a prebuilt embedder). When nil, built-in local models are used if installed.
	Embedder embed.Embedder
	// Progress receives periodic progress updates when non-nil.
	Progress func(OfflineRebuildProgress)
}

// OfflineRebuildProgress reports incremental progress during RunOfflineRebuild.
type OfflineRebuildProgress struct {
	Stage      string
	Done       int
	Total      int
	ParsedOK   int
	Failed     int
	Embedded   int
	ElapsedSec float64
}

// OfflineRebuildReport summarizes the outcome of RunOfflineRebuild.
type OfflineRebuildReport struct {
	DBPath           string `json:"dbPath"`
	Workers          int    `json:"workers"`
	DroppedDerived   bool   `json:"droppedDerived"`
	SemanticEnabled  bool   `json:"semanticEnabled"`
	TotalAttachments int    `json:"totalAttachments"`
	ParsedOK         int    `json:"parsedOk"`
	ParseFailed      int    `json:"parseFailed"`
	SkippedFresh     int    `json:"skippedFresh"`
	SkippedExcluded  int    `json:"skippedExcluded"`
	SkippedMissing   int    `json:"skippedMissing"`
	Embedded         int    `json:"embedded"`
	EmbedSkipped     int    `json:"embedSkipped"`
	EmbedFailed      int    `json:"embedFailed"`
	ElapsedMS        int64  `json:"elapsedMs"`
}

type offlineCandidate struct {
	attachmentID string
	paperID      string
	linkMode     string
	path         string
	sha256       string
	venue        string
	venueShort   string
	hasDoc       bool
	docStatus    string
	docSHA       string
	docParser    string
	docVersion   string
}

type offlineParseJob struct {
	cand    offlineCandidate
	absPath string
}

type offlineParseOutcome struct {
	prep   paperdoc.PreparedDoc
	failed bool
}

// DefaultOfflineRebuildWorkers returns the conservative default worker count
// max(1, NumCPU/4) per Spec §5.2.
func DefaultOfflineRebuildWorkers() int {
	n := runtime.NumCPU() / 4
	if n < 1 {
		return 1
	}
	return n
}

// RunOfflineRebuild parses PDF attachments in parallel across a bounded PDFium
// worker pool and commits paper_docs + paper_body_fts via a single batched
// SQLite writer (50 attachments per transaction, zero writes to derived/).
func RunOfflineRebuild(ctx context.Context, opts OfflineRebuildOptions) (OfflineRebuildReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	start := time.Now()
	dbDir := strings.TrimSpace(opts.DBDir)
	if dbDir == "" {
		return OfflineRebuildReport{}, errs.New(errs.CodeInvalidArgument, "offline rebuild: DBDir is required")
	}
	workers := opts.Workers
	if workers <= 0 {
		workers = DefaultOfflineRebuildWorkers()
	}
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = defaultOfflineBatchSize
	}

	db, err := store.Open(ctx, dbDir, store.Options{Exclusive: true})
	if err != nil {
		if errors.Is(err, store.ErrLockBusy) {
			return OfflineRebuildReport{}, errs.Wrap(errs.CodeConflict, "library database is locked by another running Armari process", err)
		}
		return OfflineRebuildReport{}, errs.Wrap(errs.CodeUnavailable, "open library database", err)
	}
	defer func() { _ = db.Close() }()

	rep := OfflineRebuildReport{
		DBPath:         db.DBPath(),
		Workers:        workers,
		DroppedDerived: opts.DropDerived,
	}

	// 1. Apply explicit --semantic setting override if supplied.
	if opts.Semantic != nil {
		val := "false"
		if *opts.Semantic {
			val = "true"
		}
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			_, txErr := tx.ExecContext(ctx, `
				INSERT INTO settings(key, value) VALUES ('indexing.semantic_enabled', ?)
				ON CONFLICT(key) DO UPDATE SET value = excluded.value
			`, val)
			return txErr
		}); err != nil {
			return rep, fmt.Errorf("offline rebuild: persist indexing.semantic_enabled: %w", err)
		}
	}
	rep.SemanticEnabled = pipeline.IsSemanticEnabled(ctx, db.Reader())

	// 1b. One-shot import of any v1 external parsed_docs pointers captured by 0002
	// so offline rebuild preserves paid cloud/external DocJSON results (MF-4).
	_, _, _ = ImportLegacyExternalParses(ctx, db, opts.LibraryDir, nil)

	// 2. Optional --drop-derived: clear builtin derived rows and reclaim freed pages
	// (guarded by settings['offline_rebuild.drop_in_progress'] so crash-resumed
	// runs with --drop-derived do not wipe progress a second time, P2-3 + P2-4).
	droppedNow := false
	if opts.DropDerived {
		dropped, err := dropDerivedForOfflineRebuild(ctx, db)
		if err != nil {
			return rep, err
		}
		droppedNow = dropped
		rep.DroppedDerived = dropped
	}

	// 2b. Persist/read venue exclusions so resumed offline runs and online
	// reconciliation share the exact same exclusion list (P2-4).
	// Only clear persisted exclusions on a FRESH --drop-derived wipe (droppedNow),
	// never on a crash-resumed run where drop_in_progress=1 skipped re-wiping.
	excludes := normalizeVenueExcludes(opts.ExcludeVenues)
	if len(excludes) > 0 {
		rawEx, mErr := json.Marshal(excludes)
		if mErr != nil {
			return rep, fmt.Errorf("offline rebuild: marshal excluded venues: %w", mErr)
		}
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			_, txErr := tx.ExecContext(ctx, `
				INSERT INTO settings(key, value) VALUES (?, ?)
				ON CONFLICT(key) DO UPDATE SET value = excluded.value
			`, pipeline.SettingExcludedVenues, string(rawEx))
			return txErr
		}); err != nil {
			return rep, fmt.Errorf("offline rebuild: persist excluded venues: %w", err)
		}
	} else if droppedNow {
		_ = db.WithTx(ctx, func(tx *sql.Tx) error {
			_, txErr := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, pipeline.SettingExcludedVenues)
			return txErr
		})
	} else {
		excludes = pipeline.ReadExcludedVenues(ctx, db.Reader())
	}

	// 3. Collect candidate PDF attachments and filter excluded venues / already-fresh docs.
	cands, err := loadOfflineCandidates(ctx, db.Reader())
	if err != nil {
		return rep, err
	}
	rep.TotalAttachments = len(cands)

	hasManaged := false
	for _, c := range cands {
		if c.linkMode != "linked" {
			hasManaged = true
			break
		}
	}

	// P2-6: open os.Root(LibraryDir) ONCE instead of per-attachment (avoids 116k NFS roundtrips).
	// Fail explicitly when managed attachments exist and LibraryDir cannot be opened
	// so typos or unmounted volumes never silently produce SkippedMissing=all, ParsedOK=0.
	var libRoot *os.Root
	if libDir := strings.TrimSpace(opts.LibraryDir); libDir != "" {
		r, rErr := os.OpenRoot(libDir)
		if rErr != nil {
			if hasManaged {
				return rep, errs.Wrap(errs.CodeUnavailable, fmt.Sprintf("open library attachment directory %q", libDir), rErr)
			}
		} else {
			libRoot = r
			defer func() { _ = libRoot.Close() }()
		}
	} else if hasManaged {
		return rep, errs.New(errs.CodeInvalidArgument, "offline rebuild: LibraryDir is required for managed attachments")
	}

	work := make([]offlineParseJob, 0, len(cands))
	for i, c := range cands {
		if opts.Progress != nil && i > 0 && i%5000 == 0 {
			opts.Progress(OfflineRebuildProgress{
				Stage:      "scan",
				Done:       i,
				Total:      len(cands),
				ElapsedSec: time.Since(start).Seconds(),
			})
		}
		if matchesExcludedVenue(c.venue, c.venueShort, excludes) {
			rep.SkippedExcluded++
			continue
		}
		if isFreshPaperDoc(c, opts.RetryFailed) {
			rep.SkippedFresh++
			continue
		}
		absPath, ok := resolveOfflineAttachmentPath(c.linkMode, c.path, opts.LibraryDir, libRoot)
		if !ok {
			rep.SkippedMissing++
			continue
		}
		if c.linkMode == "linked" {
			if info, statErr := os.Stat(absPath); statErr != nil || info.IsDir() {
				rep.SkippedMissing++
				continue
			}
		}
		work = append(work, offlineParseJob{cand: c, absPath: absPath})
	}

	// 4. Parallel PDFium 2.0 parse + zstd compression -> single batched SQLite writer.
	if len(work) > 0 {
		if _, err := db.Writer().ExecContext(ctx, `INSERT INTO paper_body_fts(paper_body_fts, rank) VALUES('automerge', 8)`); err != nil {
			return rep, fmt.Errorf("offline rebuild: configure fts5 automerge: %w", err)
		}
		parsedOK, parseFailed, err := runParallelOfflineParse(ctx, db, work, workers, batchSize, start, opts.Progress)
		rep.ParsedOK = parsedOK
		rep.ParseFailed = parseFailed
		if err != nil {
			return rep, err
		}
		if err := incrementalMergePaperBodyFTS(ctx, db); err != nil {
			return rep, err
		}
		_, _ = db.Writer().ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	}

	// 5. Optional paper-level embedding pass (1 vector per paper in paper_embeddings).
	if rep.SemanticEnabled {
		explicitSemantic := opts.Semantic != nil && *opts.Semantic
		emb, closeEmb, embErr := resolveOfflineEmbedder(opts, explicitSemantic)
		if embErr != nil {
			return rep, embErr
		}
		if closeEmb != nil {
			defer closeEmb()
		}
		if emb != nil {
			embedded, skipped, failed, err := runOfflinePaperEmbedding(ctx, db, emb, excludes, start, opts.Progress)
			rep.Embedded = embedded
			rep.EmbedSkipped = skipped
			rep.EmbedFailed = failed
			if err != nil {
				return rep, err
			}
		}
	}

	// Clear crash-resume drop marker once the rebuild finishes completely.
	if opts.DropDerived {
		_ = db.WithTx(ctx, func(tx *sql.Tx) error {
			_, txErr := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, settingOfflineDropInProgress)
			return txErr
		})
	}

	rep.ElapsedMS = time.Since(start).Milliseconds()
	return rep, nil
}

const settingOfflineDropInProgress = "offline_rebuild.drop_in_progress"

func dropDerivedForOfflineRebuild(ctx context.Context, db *store.DB) (bool, error) {
	// P2-4: if an earlier --drop-derived run was interrupted mid-rebuild, skip
	// re-wiping so re-running the same command resumes cleanly.
	var inProg string
	if err := db.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, settingOfflineDropInProgress).Scan(&inProg); err == nil && inProg == "1" {
		return false, nil
	}

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO settings(key, value) VALUES (?, '1')
			ON CONFLICT(key) DO UPDATE SET value = '1'
		`, settingOfflineDropInProgress); err != nil {
			return fmt.Errorf("mark drop in progress: %w", err)
		}

		// P2-3: preserve paid cloud/external parser results (mineru, grobid, docling,
		// paddleocr) and NEVER clear cloud_parse_jobs or in-flight parse.layout jobs.
		var cloudCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_docs WHERE lower(parser) <> ?`, parse.BuiltinName).Scan(&cloudCount); err != nil {
			return fmt.Errorf("count external paper_docs: %w", err)
		}
		if cloudCount == 0 {
			if err := ftsindex.ClearPaperBodies(ctx, tx); err != nil {
				return fmt.Errorf("clear paper_body_fts: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM paper_docs WHERE lower(parser) = ?`, parse.BuiltinName); err != nil {
			return fmt.Errorf("clear builtin paper_docs: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM paper_embeddings`); err != nil {
			return fmt.Errorf("clear paper_embeddings: %w", err)
		}
		if err := pipeline.BumpMetaGenTx(ctx, tx, "paper_body_fts_gen"); err != nil {
			return fmt.Errorf("bump paper_body_fts_gen: %w", err)
		}
		// Clean retired/builtin parse & embed jobs from BOTH sched_jobs and river_job,
		// preserving in-flight parse.layout cloud jobs and cloud_parse_jobs.
		for _, q := range []string{
			`DELETE FROM sched_jobs WHERE kind IN ('parse.builtin', 'chunk', 'embed', 'reconcile_embed')`,
			`DELETE FROM river_job WHERE kind IN ('parse.builtin', 'chunk', 'embed', 'reconcile_embed')`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil && !strings.Contains(err.Error(), "no such table") {
				return fmt.Errorf("clean jobs (%s): %w", q, err)
			}
		}
		return nil
	}); err != nil {
		return false, fmt.Errorf("offline rebuild: drop derived tables: %w", err)
	}
	if _, err := db.Writer().ExecContext(ctx, `VACUUM`); err != nil {
		return false, fmt.Errorf("offline rebuild: vacuum after drop derived: %w", err)
	}
	return true, nil
}

func loadOfflineCandidates(ctx context.Context, r *sql.DB) ([]offlineCandidate, error) {
	rows, err := r.QueryContext(ctx, `
		SELECT
			a.id,
			a.paper_id,
			a.link_mode,
			a.path,
			COALESCE(a.sha256, ''),
			COALESCE(p.venue, ''),
			COALESCE(p.venue_short, ''),
			pd.attachment_id IS NOT NULL,
			COALESCE(pd.status, ''),
			COALESCE(pd.attachment_sha256, ''),
			COALESCE(pd.parser, ''),
			COALESCE(pd.parser_version, '')
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		LEFT JOIN paper_docs pd ON pd.attachment_id = a.id
		WHERE p.deleted_at IS NULL
		  AND a.state IN ('ok', 'changed')
		  AND a.content_type = 'application/pdf'
		ORDER BY p.seq ASC, CASE a.role WHEN 'main' THEN 0 WHEN 'supplement' THEN 1 ELSE 2 END, a.id ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("offline rebuild: query candidate attachments: %w", err)
	}
	defer rows.Close()

	var out []offlineCandidate
	for rows.Next() {
		var c offlineCandidate
		if err := rows.Scan(
			&c.attachmentID, &c.paperID, &c.linkMode, &c.path, &c.sha256,
			&c.venue, &c.venueShort,
			&c.hasDoc, &c.docStatus, &c.docSHA, &c.docParser, &c.docVersion,
		); err != nil {
			return nil, fmt.Errorf("offline rebuild: scan candidate attachment: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("offline rebuild: iterate candidate attachments: %w", err)
	}
	return out, nil
}

func isFreshPaperDoc(c offlineCandidate, retryFailed bool) bool {
	if !c.hasDoc {
		return false
	}
	switch c.docStatus {
	case paperdoc.StatusOK, paperdoc.StatusEmpty:
		// Both ok and empty (scanned) docs are fresh for the same SHA & version.
	case paperdoc.StatusFailed:
		if retryFailed {
			return false
		}
	default:
		return false
	}
	if c.sha256 != "" && c.docSHA != c.sha256 {
		return false
	}
	if c.docParser != parse.BuiltinName {
		// Preserve higher-priority cloud/external parser results for the same SHA.
		return true
	}
	return compareSemver(c.docVersion, parse.BuiltinVersion) >= 0
}

func compareSemver(a, b string) int {
	pa := strings.Split(strings.TrimSpace(a), ".")
	pb := strings.Split(strings.TrimSpace(b), ".")
	n := max(len(pa), len(pb))
	for i := 0; i < n; i++ {
		var va, vb int
		if i < len(pa) {
			_, _ = fmt.Sscanf(pa[i], "%d", &va)
		}
		if i < len(pb) {
			_, _ = fmt.Sscanf(pb[i], "%d", &vb)
		}
		if va != vb {
			if va < vb {
				return -1
			}
			return 1
		}
	}
	return 0
}

func normalizeVenueExcludes(raw []string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, entry := range raw {
		for _, part := range strings.Split(entry, ",") {
			tok := strings.ToLower(strings.TrimSpace(part))
			if tok == "" {
				continue
			}
			if _, dup := seen[tok]; dup {
				continue
			}
			seen[tok] = struct{}{}
			out = append(out, tok)
		}
	}
	return out
}

func matchesExcludedVenue(venue, venueShort string, excludes []string) bool {
	if len(excludes) == 0 {
		return false
	}
	v := strings.ToLower(venue)
	vs := strings.ToLower(venueShort)
	for _, ex := range excludes {
		if strings.Contains(v, ex) || strings.Contains(vs, ex) {
			return true
		}
	}
	return false
}

func resolveOfflineAttachmentPath(linkMode, relOrAbs, libraryDir string, libRoot *os.Root) (string, bool) {
	p := strings.TrimSpace(relOrAbs)
	if p == "" {
		return "", false
	}
	if linkMode == "linked" {
		if filepath.IsAbs(p) {
			return filepath.Clean(p), true
		}
		return "", false
	}
	// Managed attachments MUST be relative paths confined inside libraryDir
	// (rejecting absolute paths, '..' traversal, and symlinks escaping libraryDir).
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return "", false
	}
	libDir := strings.TrimSpace(libraryDir)
	if libDir == "" {
		return "", false
	}
	rel := filepath.Clean(filepath.FromSlash(p))
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	if libRoot == nil {
		return "", false
	}
	info, err := libRoot.Stat(rel)
	if err != nil || info.IsDir() {
		return "", false
	}
	return filepath.Join(libDir, rel), true
}

func runParallelOfflineParse(
	ctx context.Context,
	db *store.DB,
	work []offlineParseJob,
	workers int,
	batchSize int,
	start time.Time,
	progress func(OfflineRebuildProgress),
) (parsedOK int, parseFailed int, err error) {
	ext, err := pdftext.NewPDFiumExtractorWithOptions(ctx, pdftext.WithMaxWorkers(workers))
	if err != nil {
		return 0, 0, fmt.Errorf("offline rebuild: start PDFium pool: %w", err)
	}
	defer func() { _ = ext.Close() }()

	builtin := parse.NewBuiltin(ext)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobCh := make(chan offlineParseJob, workers*2)
	outCh := make(chan offlineParseOutcome, workers*4)

	var workerWG sync.WaitGroup
	for i := 0; i < workers; i++ {
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			for job := range jobCh {
				if runCtx.Err() != nil {
					return
				}
				nowMS := time.Now().UnixMilli()
				res, pErr := builtin.Parse(runCtx, job.absPath)
				var outcome offlineParseOutcome
				if pErr != nil {
					if runCtx.Err() != nil {
						return
					}
					outcome = offlineParseOutcome{
						prep: paperdoc.PrepareFailure(
							job.cand.paperID,
							job.cand.attachmentID,
							job.cand.sha256,
							parse.BuiltinName,
							parse.BuiltinVersion,
							builtin.ConfigHash(),
							paperdoc.StatusFailed,
							pErr.Error(),
							0,
							nowMS,
						),
						failed: true,
					}
				} else {
					// MF-3: always bind actual parsed file SHA when present so an
					// unconfirmed changed file is never published under an old DB SHA.
					sha := ""
					if res.Doc != nil && strings.TrimSpace(res.Doc.AttachmentSHA256) != "" {
						sha = strings.TrimSpace(res.Doc.AttachmentSHA256)
					} else {
						sha = job.cand.sha256
					}
					prep, prepErr := paperdoc.PrepareFromDoc(job.cand.paperID, job.cand.attachmentID, sha, res.Doc, nowMS)
					if prepErr != nil {
						outcome = offlineParseOutcome{
							prep: paperdoc.PrepareFailure(
								job.cand.paperID,
								job.cand.attachmentID,
								sha,
								parse.BuiltinName,
								parse.BuiltinVersion,
								builtin.ConfigHash(),
								paperdoc.StatusFailed,
								prepErr.Error(),
								0,
								nowMS,
							),
							failed: true,
						}
					} else {
						outcome = offlineParseOutcome{prep: prep, failed: false}
					}
				}
				select {
				case outCh <- outcome:
				case <-runCtx.Done():
					return
				}
			}
		}()
	}

	// Feed jobs on a dedicated goroutine so workers never deadlock on cancel.
	go func() {
		defer close(jobCh)
		for _, job := range work {
			select {
			case jobCh <- job:
			case <-runCtx.Done():
				return
			}
		}
	}()

	// Close outCh once all parser workers finish.
	go func() {
		workerWG.Wait()
		close(outCh)
	}()

	// Single batched SQLite writer committing every batchSize attachments.
	batch := make([]offlineParseOutcome, 0, batchSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		writtenOK := 0
		writtenFailed := 0
		if err := db.WithTx(runCtx, func(tx *sql.Tx) error {
			for _, item := range batch {
				_, replaced, uErr := paperdoc.UpsertTx(runCtx, tx, item.prep)
				if uErr != nil {
					return uErr
				}
				if !replaced {
					continue
				}
				if item.failed {
					writtenFailed++
				} else {
					writtenOK++
				}
				if item.prep.Record.Status == paperdoc.StatusOK {
					_, _ = tx.ExecContext(runCtx, `
						UPDATE attachments
						SET page_count = CASE WHEN ? > 0 THEN ? ELSE page_count END,
						    has_text_layer = CASE WHEN ? > 0 THEN 1 ELSE 0 END
						WHERE id = ?
					`, item.prep.Record.PageCount, item.prep.Record.PageCount, item.prep.Record.TextChars, item.prep.Record.AttachmentID)
				} else if item.prep.Record.Status == paperdoc.StatusEmpty {
					// Minor 8: record page_count and has_text_layer=0 for scanned/empty PDFs
					// so OCR eligibility matches the online pipeline.
					_, _ = tx.ExecContext(runCtx, `
						UPDATE attachments
						SET page_count = CASE WHEN ? > 0 THEN ? ELSE page_count END,
						    has_text_layer = 0
						WHERE id = ?
					`, item.prep.Record.PageCount, item.prep.Record.PageCount, item.prep.Record.AttachmentID)
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("offline rebuild: commit batch (%d docs): %w", len(batch), err)
		}
		parsedOK += writtenOK
		parseFailed += writtenFailed
		batch = batch[:0]
		if progress != nil {
			progress(OfflineRebuildProgress{
				Stage:      "parse",
				Done:       parsedOK + parseFailed,
				Total:      len(work),
				ParsedOK:   parsedOK,
				Failed:     parseFailed,
				ElapsedSec: time.Since(start).Seconds(),
			})
		}
		return nil
	}

	var writeErr error
	for item := range outCh {
		if writeErr != nil {
			continue
		}
		batch = append(batch, item)
		if len(batch) >= batchSize {
			if fErr := flush(); fErr != nil {
				writeErr = fErr
				cancel()
			}
		}
	}
	if writeErr == nil {
		writeErr = flush()
	}
	if writeErr != nil {
		return parsedOK, parseFailed, writeErr
	}
	if ctx.Err() != nil {
		return parsedOK, parseFailed, ctx.Err()
	}
	return parsedOK, parseFailed, nil
}

func incrementalMergePaperBodyFTS(ctx context.Context, db *store.DB) error {
	for i := 0; i < offlineFTSMergeMaxLoops; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var before int64
		_ = db.Writer().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_body_fts_idx`).Scan(&before)
		if _, err := db.Writer().ExecContext(ctx, `INSERT INTO paper_body_fts(paper_body_fts, rank) VALUES('merge', ?)`, offlineFTSMergePages); err != nil {
			return fmt.Errorf("offline rebuild: incremental fts5 merge: %w", err)
		}
		var after int64
		_ = db.Writer().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_body_fts_idx`).Scan(&after)
		if after >= before {
			break
		}
	}
	return nil
}

func resolveOfflineEmbedder(opts OfflineRebuildOptions, required bool) (embed.Embedder, func(), error) {
	if opts.Embedder != nil {
		return opts.Embedder, nil, nil
	}
	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir == "" {
		dataDir = opts.DBDir
	}
	vaultRoot := modelstore.VaultRootFromDataDir(dataDir)

	embCfg := config.DefaultConfig().Services.Embedding
	if cfgPath, explicit, err := config.ResolveConfigPath(opts.ConfigPath); err == nil {
		if mgr, openErr := config.Open(config.Options{ConfigPath: cfgPath, MustExist: explicit, ReadOnly: true}); openErr == nil {
			embCfg = mgr.Snapshot().Config.Services.Embedding
			_ = mgr.Close()
		}
	}

	provider := strings.ToLower(strings.TrimSpace(embCfg.Provider))
	if provider == "" {
		provider = "builtin"
	}
	if provider != "builtin" {
		if required {
			return nil, nil, errs.New(errs.CodeUnsupported, fmt.Sprintf("offline rebuild --semantic=true currently supports builtin local models (configured provider is %q)", provider))
		}
		return nil, nil, nil
	}

	modelName := strings.TrimSpace(embCfg.Model)
	if modelName == "" {
		profile := strings.TrimSpace(embCfg.Profile)
		if profile == "" {
			profile = "fast"
		}
		if spec, ok := modelstore.ResolveProfile(profile); ok {
			modelName = spec.Model
		} else {
			modelName = modelstore.DefaultFastModel
		}
	}
	b, err := embed.NewBuiltinEmbedder(embed.BuiltinConfig{
		VaultRoot:          vaultRoot,
		Model:              modelName,
		Dim:                embCfg.Dim,
		DownloadHTTPClient: nil,
		OfflineQueryOnly:   true,
	})
	if err != nil {
		if required {
			return nil, nil, errs.Wrap(errs.CodeUnavailable, fmt.Sprintf("builtin embedding model %q is not installed; run `armari embed fetch` first", modelName), err)
		}
		return nil, nil, nil
	}
	return b, func() { _ = b.Close() }, nil
}

func runOfflinePaperEmbedding(
	ctx context.Context,
	db *store.DB,
	emb embed.Embedder,
	excludes []string,
	start time.Time,
	progress func(OfflineRebuildProgress),
) (embedded, skipped, failed int, err error) {
	var spec embed.ModelSpec
	if sp, ok := emb.(interface{ Spec() embed.ModelSpec }); ok {
		spec = sp.Spec()
		if spec.Quantization == "" {
			spec.Quantization = "int8"
		}
	} else {
		spec = embed.ModelSpec{
			ID:           emb.ModelID(),
			Provider:     "builtin",
			Name:         emb.ModelID(),
			NativeDim:    emb.Dim(),
			Dim:          emb.Dim(),
			Quantization: "int8",
		}
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		return ensureEmbeddingModelRowTx(ctx, tx, spec)
	}); err != nil {
		return 0, 0, 0, fmt.Errorf("offline rebuild: register embedding model: %w", err)
	}

	rows, err := db.Reader().QueryContext(ctx, `
		SELECT p.id, COALESCE(p.venue, ''), COALESCE(p.venue_short, ''), COALESCE(pe.input_hash, '')
		FROM papers p
		LEFT JOIN paper_embeddings pe ON pe.paper_id = p.id AND pe.model_id = ?
		WHERE p.deleted_at IS NULL
		ORDER BY p.seq ASC
	`, spec.ID)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("offline rebuild: query papers for embedding: %w", err)
	}
	type embWork struct {
		paperID      string
		existingHash string
	}
	var todo []embWork
	for rows.Next() {
		var pid, venue, venueShort, existingHash string
		if err := rows.Scan(&pid, &venue, &venueShort, &existingHash); err != nil {
			_ = rows.Close()
			return 0, 0, 0, err
		}
		if matchesExcludedVenue(venue, venueShort, excludes) {
			skipped++
			continue
		}
		todo = append(todo, embWork{paperID: pid, existingHash: existingHash})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, 0, 0, err
	}
	_ = rows.Close()

	type readyItem struct {
		paperID string
		text    string
		hash    string
	}
	batch := make([]readyItem, 0, offlineEmbedBatchSize)
	flushEmbed := func() error {
		if len(batch) == 0 {
			return nil
		}
		texts := make([]string, len(batch))
		for i, it := range batch {
			texts[i] = it.text
		}
		vecs, eErr := emb.EmbedDocuments(ctx, texts)
		if eErr != nil {
			if errors.Is(eErr, context.Canceled) || errors.Is(eErr, context.DeadlineExceeded) {
				return eErr
			}
			failed += len(batch)
			batch = batch[:0]
			return nil
		}
		nowMS := time.Now().UnixMilli()
		batchInserted := 0
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			for i, it := range batch {
				if i >= len(vecs) || len(vecs[i]) == 0 {
					continue
				}
				enc := vindex.EncodeInt8(embed.QuantizeInt8(vecs[i]))
				if _, txErr := tx.ExecContext(ctx, `
					INSERT INTO paper_embeddings (paper_id, model_id, input_hash, vec, updated_at)
					VALUES (?, ?, ?, ?, ?)
					ON CONFLICT(paper_id, model_id) DO UPDATE SET
						input_hash = excluded.input_hash,
						vec        = excluded.vec,
						updated_at = excluded.updated_at
				`, it.paperID, spec.ID, it.hash, enc, nowMS); txErr != nil {
					return txErr
				}
				batchInserted++
			}
			return nil
		}); err != nil {
			return fmt.Errorf("offline rebuild: upsert paper_embeddings: %w", err)
		}
		embedded += batchInserted
		skipped += len(batch) - batchInserted
		batch = batch[:0]
		if progress != nil {
			progress(OfflineRebuildProgress{
				Stage:      "embed",
				Done:       embedded + skipped + failed,
				Total:      len(todo),
				Embedded:   embedded,
				Failed:     failed,
				ElapsedSec: time.Since(start).Seconds(),
			})
		}
		return nil
	}

	for _, w := range todo {
		if ctx.Err() != nil {
			return embedded, skipped, failed, ctx.Err()
		}
		in, inErr := BuildPaperEmbeddingInput(ctx, db.Reader(), w.paperID)
		if inErr != nil {
			return embedded, skipped, failed, inErr
		}
		if !in.HasContent {
			skipped++
			continue
		}
		// Use spec.DocumentInputHash so offline rebuild and online embed_sched
		// compute identical paper_embeddings.input_hash values.
		inputHash := spec.DocumentInputHash(in.Text)
		if w.existingHash != "" && w.existingHash == inputHash {
			skipped++
			continue
		}
		batch = append(batch, readyItem{
			paperID: w.paperID,
			text:    in.Text,
			hash:    inputHash,
		})
		if len(batch) >= offlineEmbedBatchSize {
			if err := flushEmbed(); err != nil {
				return embedded, skipped, failed, err
			}
		}
	}
	if err := flushEmbed(); err != nil {
		return embedded, skipped, failed, err
	}
	return embedded, skipped, failed, nil
}

package embed

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	"github.com/knights-analytics/hugot"
	"github.com/knights-analytics/hugot/pipelines"
	"github.com/signalridge/armari/internal/platform/modelstore"
)

// RerankerConfig configures a local in-process Hugot cross-encoder reranker.
type RerankerConfig struct {
	VaultRoot          string
	DataDir            string
	Model              string // defaults to modelstore.DefaultRerankerModel
	DownloadHTTPClient *http.Client
	DownloadBaseURL    string
	AllowLocalhost     bool
	OnProgress         func(modelstore.EnsureProgress)
}

// HugotReranker scores query-document pairs in-process using BAAI/bge-reranker-base
// via hugot's pure-Go GoMLX backend.
type HugotReranker struct {
	cfg       RerankerConfig
	vaultRoot string
	storeSpec modelstore.ModelSpec
	maxTokens int

	// mu serializes pipeline execution as well as lazy init/Close because
	// hugot's CrossEncoderPipeline updates internal statistics without a lock.
	mu       sync.Mutex
	closed   bool
	session  *hugot.Session
	pipeline *pipelines.CrossEncoderPipeline
}

// NewHugotReranker validates cfg and returns a lazy-loaded cross-encoder reranker.
func NewHugotReranker(cfg RerankerConfig) (*HugotReranker, error) {
	modelID := strings.TrimSpace(cfg.Model)
	if modelID == "" {
		modelID = modelstore.DefaultRerankerModel
	}
	spec, ok := modelstore.LookupSpec(modelID)
	if !ok || spec.Kind != modelstore.KindReranker || !spec.Loadable {
		return nil, fmt.Errorf("%w: unknown builtin reranker model %q", ErrInvalidModelConfig, modelID)
	}

	vaultRoot := strings.TrimSpace(cfg.VaultRoot)
	if vaultRoot == "" && strings.TrimSpace(cfg.DataDir) != "" {
		vaultRoot = modelstore.VaultRootFromDataDir(cfg.DataDir)
	}
	if vaultRoot == "" {
		return nil, fmt.Errorf("%w: reranker requires DataDir or VaultRoot", ErrInvalidModelConfig)
	}

	return &HugotReranker{
		cfg:       cfg,
		vaultRoot: filepath.Clean(vaultRoot),
		storeSpec: spec,
		maxTokens: defaultMaxSeqTokens,
	}, nil
}

// ModelID returns the canonical reranker model ID.
func (r *HugotReranker) ModelID() string {
	return r.storeSpec.CanonicalID
}

// Warmup verifies/downloads the reranker model and loads the GoMLX cross-encoder pipeline.
func (r *HugotReranker) Warmup(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ensureLoadedLocked(ctx)
}

// Close destroys the underlying hugot session and releases model weights.
func (r *HugotReranker) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.session != nil {
		err := r.session.Destroy()
		r.session = nil
		r.pipeline = nil
		return err
	}
	return nil
}

func (r *HugotReranker) ensureLoadedLocked(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.closed {
		return ErrEmbedderClosed
	}
	if r.pipeline != nil {
		return nil
	}

	dlCtx := withModelDownloadPrivacyMeta(ctx)
	paths, err := modelstore.EnsurePrepared(dlCtx, r.vaultRoot, r.storeSpec.CanonicalID, modelstore.EnsureOptions{
		HTTPClient:     r.cfg.DownloadHTTPClient,
		BaseURL:        r.cfg.DownloadBaseURL,
		AllowLocalhost: r.cfg.AllowLocalhost,
		Progress:       r.cfg.OnProgress,
	})
	if err != nil {
		return err
	}

	modelPath, onnxFile, stageCleanup, err := prepareFlatHugotModelDir(paths.CacheDir, r.storeSpec)
	if err != nil {
		return fmt.Errorf("prepare hugot model files for %s: %w", r.storeSpec.CanonicalID, err)
	}
	defer stageCleanup()

	sess, err := hugot.NewGoSession(ctx)
	if err != nil {
		return fmt.Errorf("create hugot go session for reranker: %w", err)
	}
	pipe, err := hugot.NewPipeline(sess, hugot.CrossEncoderConfig{
		ModelPath:    modelPath,
		Name:         "rerank-" + modelstore.SafeModelDir(r.storeSpec.CanonicalID),
		OnnxFilename: onnxFile,
		Options: []hugot.CrossEncoderOption{
			pipelines.WithBatchSize(4),
		},
	})
	if err != nil {
		_ = sess.Destroy()
		return fmt.Errorf("create hugot cross-encoder pipeline for %s: %w", r.storeSpec.CanonicalID, err)
	}
	if pipe.Model != nil && pipe.Model.Tokenizer != nil && pipe.Model.MaxPositionEmbeddings > 2 &&
		pipe.Model.Tokenizer.MaxAllowedTokens >= pipe.Model.MaxPositionEmbeddings {
		pipe.Model.Tokenizer.MaxAllowedTokens = pipe.Model.MaxPositionEmbeddings - 1
	}
	r.session = sess
	r.pipeline = pipe
	return nil
}

// Rerank scores each candidate document against query, returning relevance scores
// aligned by input index and truncating pairs safely to the model's context length.
func (r *HugotReranker) Rerank(ctx context.Context, query string, documents []string) ([]float64, error) {
	if len(documents) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if err := r.ensureLoadedLocked(ctx); err != nil {
		return nil, err
	}
	if r.pipeline == nil || r.closed {
		return nil, ErrEmbedderClosed
	}

	safeQuery := strings.ToValidUTF8(query, "\uFFFD")
	limit := effectiveModelMaxTokens(r.pipeline.Model, r.maxTokens)
	if goTK := modelGoTokenizer(r.pipeline.Model); goTK != nil {
		safeQuery = truncateStringToMaxTokens(goTK, safeQuery, limit/2)
	}
	safeDocs := make([]string, len(documents))
	for i, doc := range documents {
		safeDocs[i] = truncatePairDocToMaxTokens(r.pipeline.Model, safeQuery, doc, limit)
	}

	out, err := r.pipeline.RunPipeline(ctx, safeQuery, safeDocs)
	if err != nil {
		return nil, err
	}
	scores := make([]float64, len(documents))
	for _, res := range out.Results {
		if res.Index >= 0 && res.Index < len(scores) {
			scores[res.Index] = float64(res.Score)
		}
	}
	return scores, nil
}

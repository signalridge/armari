package embed

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/gomlx/go-huggingface/tokenizers/api"
	"github.com/knights-analytics/hugot"
	"github.com/knights-analytics/hugot/backends"
	"github.com/knights-analytics/hugot/pipelines"
	"github.com/signalridge/armari/internal/domain/embed/potion"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/modelstore"
)

const (
	defaultPotionBatchSize = 32
	defaultHugotBatchSize  = 16
	defaultMaxSeqTokens    = 512
	bgeM3MaxSeqTokens      = 8192
)

// ErrEmbedderClosed is returned when encoding is attempted after Close().
var ErrEmbedderClosed = errors.New("embed: builtin embedder is closed")

// BuiltinConfig configures an offline/local in-process BuiltinEmbedder.
type BuiltinConfig struct {
	// VaultRoot overrides the model vault root directory directly. When empty,
	// DataDir is converted via modelstore.VaultRootFromDataDir.
	VaultRoot string
	DataDir   string

	// Profile selects one of "fast", "quality", or "max". Empty defaults to "fast"
	// when Model is also empty.
	Profile string
	// Model overrides Profile when non-empty (canonical HF ID or alias).
	Model string
	// Dim optionally constrains target vector dimension (0 uses profile default).
	Dim int
	// Quantization defaults to "int8".
	Quantization string

	// DownloadHTTPClient supplies the consent-gated HTTP client used to fetch
	// missing model files on first use. Leaving it nil enforces strict offline
	// mode (returns modelstore.ErrNotInstalled when not cached locally).
	DownloadHTTPClient *http.Client
	DownloadBaseURL    string
	AllowLocalhost     bool
	// OfflineQueryOnly prevents interactive EmbedQuery calls from triggering
	// synchronous network downloads (background EmbedDocuments/Warmup still may).
	OfflineQueryOnly bool
	OnProgress       func(modelstore.EnsureProgress)
}

// ResolveBuiltinSpec resolves profile + model into a pinned modelstore.ModelSpec
// and the corresponding canonical embed.ModelSpec.
func ResolveBuiltinSpec(profile, modelName string, dim int, quantization string) (modelstore.ModelSpec, ModelSpec, error) {
	lookup := strings.TrimSpace(modelName)
	if lookup == "" {
		lookup = strings.TrimSpace(profile)
	}
	if lookup == "" {
		lookup = DefaultBuiltinProfile
	}

	storeSpec, ok := modelstore.LookupSpec(lookup)
	if !ok || storeSpec.Kind != modelstore.KindEmbedding || storeSpec.Profile == nil || !storeSpec.Loadable {
		return modelstore.ModelSpec{}, ModelSpec{}, fmt.Errorf("%w: unknown builtin embedding model or profile %q", ErrInvalidModelConfig, lookup)
	}

	p := storeSpec.Profile
	qPref := p.QueryPrefix
	dPref := p.DocumentPrefix
	qInst := p.QueryInstruction
	suppTrunc := p.SupportsTruncation

	embedSpec, err := ResolveModel(ModelConfig{
		Provider:           "builtin",
		Name:               storeSpec.CanonicalID,
		Version:            storeSpec.ModelRevision,
		NativeDim:          p.Dimension,
		Dim:                dim,
		SupportsTruncation: &suppTrunc,
		QueryInstruction:   &qInst,
		QueryPrefix:        &qPref,
		DocumentPrefix:     &dPref,
		Quantization:       quantization,
	})
	if err != nil {
		return modelstore.ModelSpec{}, ModelSpec{}, err
	}
	if langOffsetsFor(storeSpec.CanonicalID, embedSpec.Dim) != nil {
		embedSpec.Version += langCenterVersionTag
		embedSpec.ID = FormatModelID(embedSpec)
	}
	return storeSpec, embedSpec, nil
}

// BuiltinEmbedder runs local in-process embeddings for armari's pinned built-in
// profiles (`fast` via go-potion, `quality` and `max` via hugot pure Go backend).
type BuiltinEmbedder struct {
	cfg       BuiltinConfig
	vaultRoot string
	storeSpec modelstore.ModelSpec
	spec      ModelSpec
	batchSize int
	maxTokens int
	// langOffsets centers CJK vectors towards the Latin cluster (nil: no centering).
	langOffsets langOffsets

	mu       sync.RWMutex
	closed   bool
	potion   *potion.Potion
	session  *hugot.Session
	pipeline *pipelines.FeatureExtractionPipeline
}

// NewBuiltinEmbedder validates cfg and returns a lazy-loaded BuiltinEmbedder.
// No model weights are loaded or downloaded until Warmup, EmbedDocuments, or EmbedQuery.
func NewBuiltinEmbedder(cfg BuiltinConfig) (*BuiltinEmbedder, error) {
	storeSpec, spec, err := ResolveBuiltinSpec(cfg.Profile, cfg.Model, cfg.Dim, cfg.Quantization)
	if err != nil {
		return nil, err
	}
	vaultRoot := strings.TrimSpace(cfg.VaultRoot)
	if vaultRoot == "" && strings.TrimSpace(cfg.DataDir) != "" {
		vaultRoot = modelstore.VaultRootFromDataDir(cfg.DataDir)
	}
	if vaultRoot == "" {
		return nil, fmt.Errorf("%w: builtin embedder requires DataDir or VaultRoot", ErrInvalidModelConfig)
	}

	batchSize := storeSpec.Profile.BatchSize
	if batchSize <= 0 {
		if storeSpec.Pooling == modelstore.PoolingNone {
			batchSize = defaultPotionBatchSize
		} else {
			batchSize = defaultHugotBatchSize
		}
	}

	maxTokens := defaultMaxSeqTokens
	if storeSpec.CanonicalID == modelstore.DefaultMaxModel {
		maxTokens = bgeM3MaxSeqTokens
	}

	return &BuiltinEmbedder{
		cfg:       cfg,
		vaultRoot: filepath.Clean(vaultRoot),
		storeSpec: storeSpec,
		spec:      spec,
		batchSize: batchSize,
		maxTokens: maxTokens,

		langOffsets: langOffsetsFor(storeSpec.CanonicalID, spec.Dim),
	}, nil
}

// ModelID returns the canonical identifier of this built-in embedding model.
func (b *BuiltinEmbedder) ModelID() string {
	return b.spec.ID
}

// Dim returns the output embedding vector dimension.
func (b *BuiltinEmbedder) Dim() int {
	return b.spec.Dim
}

// Spec returns the resolved ModelSpec.
func (b *BuiltinEmbedder) Spec() ModelSpec {
	return b.spec
}

// Profile returns the underlying built-in profile metadata.
func (b *BuiltinEmbedder) Profile() modelstore.ModelProfileSpec {
	return *b.storeSpec.Profile
}

// Warmup ensures the model files are verified/downloaded via modelstore and loads
// the in-process runtime. Respects ctx cancellation.
func (b *BuiltinEmbedder) Warmup(ctx context.Context) error {
	return b.ensureLoadedWithDownload(ctx, true)
}

// Close releases loaded model weights (e.g. mmap or GoMLX session), waiting for
// any concurrent in-flight encoding calls to finish before unmapping memory.
func (b *BuiltinEmbedder) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	var firstErr error
	if b.potion != nil {
		if err := b.potion.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		b.potion = nil
	}
	if b.session != nil {
		if err := b.session.Destroy(); err != nil && firstErr == nil {
			firstErr = err
		}
		b.session = nil
		b.pipeline = nil
	}
	return firstErr
}

func (b *BuiltinEmbedder) ensureLoadedWithDownload(ctx context.Context, allowDownload bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	b.mu.RLock()
	if b.closed {
		b.mu.RUnlock()
		return ErrEmbedderClosed
	}
	if b.potion != nil || b.pipeline != nil {
		b.mu.RUnlock()
		return nil
	}
	b.mu.RUnlock()

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return ErrEmbedderClosed
	}
	if b.potion != nil || b.pipeline != nil {
		return nil
	}

	dlClient := b.cfg.DownloadHTTPClient
	if !allowDownload {
		dlClient = nil
	}
	dlCtx := withModelDownloadPrivacyMeta(ctx)
	paths, err := modelstore.EnsurePrepared(dlCtx, b.vaultRoot, b.storeSpec.CanonicalID, modelstore.EnsureOptions{
		HTTPClient:     dlClient,
		BaseURL:        b.cfg.DownloadBaseURL,
		AllowLocalhost: b.cfg.AllowLocalhost,
		Progress:       b.cfg.OnProgress,
	})
	if err != nil {
		return err
	}

	if b.storeSpec.Pooling == modelstore.PoolingNone {
		p, err := potion.NewFromFiles(paths.SafetensorsPath, paths.TokenizerPath)
		if err != nil {
			return fmt.Errorf("load potion model %s: %w", b.storeSpec.CanonicalID, err)
		}
		b.potion = p
		return nil
	}

	modelDir, onnxName, cleanup, err := prepareFlatHugotModelDir(paths.CacheDir, b.storeSpec)
	if err != nil {
		return fmt.Errorf("prepare hugot model dir for %s: %w", b.storeSpec.CanonicalID, err)
	}
	defer cleanup()

	sess, err := hugot.NewGoSession(ctx)
	if err != nil {
		return fmt.Errorf("create hugot go session: %w", err)
	}
	pipe, err := hugot.NewPipeline(sess, hugot.FeatureExtractionConfig{
		ModelPath:    modelDir,
		Name:         "embed-" + modelstore.SafeModelDir(b.storeSpec.CanonicalID),
		OnnxFilename: onnxName,
	})
	if err != nil {
		_ = sess.Destroy()
		return fmt.Errorf("create hugot pipeline for %s: %w", b.storeSpec.CanonicalID, err)
	}
	b.session = sess
	b.pipeline = pipe
	return nil
}

// prepareFlatHugotModelDir works around hugot/onnx-gomlx resolving ONNX external
// data files (e.g. model.onnx_data) relative to ModelPath rather than the
// directory containing OnnxFilename. When external data files sit beside a
// nested OnnxFilename (such as BAAI/bge-m3's onnx/), it builds an ephemeral
// flat symlink directory without copying weights or mutating the verified cache.
func prepareFlatHugotModelDir(cacheDir string, spec modelstore.ModelSpec) (modelDir, onnxName string, cleanup func(), err error) {
	noop := func() {}
	onnxSlash := filepath.ToSlash(strings.TrimSpace(spec.ONNXFile))
	onnxDir := filepath.Dir(onnxSlash)
	needsFlat := false
	if onnxDir != "." && onnxDir != "" {
		for _, rel := range spec.RequiredFiles {
			relSlash := filepath.ToSlash(rel)
			if relSlash != onnxSlash && filepath.Dir(relSlash) == onnxDir {
				needsFlat = true
				break
			}
		}
	}
	if !needsFlat {
		return cacheDir, spec.ONNXFile, noop, nil
	}

	// Prefer a sibling staging directory beside cacheDir so os.Link (hardlink) is O(1)
	// and satisfies onnx-gomlx's os.Root confinement. If cacheDir's parent is read-only
	// (e.g. a 0555 / :ro vault mount), fall back to os.TempDir() and copy if cross-device.
	stageDir, err := os.MkdirTemp(filepath.Dir(filepath.Clean(cacheDir)), ".armari-hugot-*")
	if err != nil {
		stageDir, err = os.MkdirTemp("", "armari-hugot-*")
		if err != nil {
			return "", "", noop, err
		}
	}
	cleanupFn := func() { _ = os.RemoveAll(stageDir) }

	for _, rel := range spec.RequiredFiles {
		src := filepath.Join(cacheDir, filepath.FromSlash(rel))
		dst := filepath.Join(stageDir, filepath.Base(filepath.FromSlash(rel)))
		if lErr := os.Link(src, dst); lErr != nil {
			if cErr := copyFileContents(src, dst); cErr != nil {
				cleanupFn()
				return "", "", noop, fmt.Errorf("stage %s: link=%v copy=%v", rel, lErr, cErr)
			}
		}
	}
	return stageDir, filepath.Base(filepath.FromSlash(spec.ONNXFile)), cleanupFn, nil
}

func copyFileContents(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// EmbedDocuments computes normalized embeddings for document texts, applying model
// prefixes, truncating long sequences cleanly to model context length, and
// respecting ctx cancellation between batches.
func (b *BuiltinEmbedder) EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := b.ensureLoadedWithDownload(ctx, true); err != nil {
		return nil, err
	}

	formatted := make([]string, len(texts))
	for i, text := range texts {
		formatted[i] = b.spec.FormatDocument(strings.ToValidUTF8(text, "\uFFFD"))
	}

	out := make([][]float32, len(formatted))
	for start := 0; start < len(formatted); start += b.batchSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := min(start+b.batchSize, len(formatted))
		vecs, err := b.encodeBatch(ctx, formatted[start:end], false)
		if err != nil {
			return nil, err
		}
		copy(out[start:end], vecs)
	}
	return out, nil
}

// EmbedQuery computes a normalized embedding for a single search query, applying
// any model query instruction or prefix and truncating cleanly if over max tokens.
func (b *BuiltinEmbedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := b.ensureLoadedWithDownload(ctx, !b.cfg.OfflineQueryOnly); err != nil {
		return nil, err
	}
	q := b.spec.FormatQuery(strings.ToValidUTF8(text, "\uFFFD"))
	vecs, err := b.encodeBatch(ctx, []string{q}, true)
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, fmt.Errorf("%w: expected 1 query vector, got %d", ErrVectorDim, len(vecs))
	}
	return vecs[0], nil
}

func (b *BuiltinEmbedder) encodeBatch(ctx context.Context, inputs []string, query bool) ([][]float32, error) {
	// Hold RLock across the entire read/inference path so Close() cannot Munmap
	// or Destroy GoMLX sessions while any worker reads weight memory.
	b.mu.RLock()
	defer b.mu.RUnlock()

	if b.closed {
		return nil, ErrEmbedderClosed
	}

	var rawVecs [][]float32
	switch {
	case b.potion != nil:
		var err error
		rawVecs, err = b.potion.EncodeMany(ctx, inputs)
		if err != nil {
			return nil, err
		}
	case b.pipeline != nil:
		safeInputs := truncateInputsForModel(b.pipeline.Model, inputs, b.maxTokens)
		if b.storeSpec.Pooling == modelstore.PoolingCls {
			rawOut, err := b.pipeline.RunRaw(ctx, safeInputs)
			if err != nil {
				return nil, err
			}
			rawVecs = make([][]float32, len(safeInputs))
			if len(rawOut.HiddenStates) > 0 {
				if len(rawOut.HiddenStates) != len(safeInputs) {
					return nil, fmt.Errorf("%w: expected %d hidden states, got %d", ErrVectorDim, len(safeInputs), len(rawOut.HiddenStates))
				}
				for i, seq := range rawOut.HiddenStates {
					if len(seq) == 0 {
						return nil, fmt.Errorf("%w: empty token sequence at batch item %d", ErrVectorDim, i)
					}
					rawVecs[i] = seq[0]
				}
			} else if len(rawOut.Embeddings) == len(safeInputs) {
				rawVecs = rawOut.Embeddings
			} else {
				return nil, fmt.Errorf("%w: unexpected raw output shape for CLS pooling", ErrVectorDim)
			}
		} else {
			res, err := b.pipeline.RunPipeline(ctx, safeInputs)
			if err != nil {
				return nil, err
			}
			rawVecs = res.Embeddings
		}
	default:
		return nil, fmt.Errorf("%w: builtin model not initialized", ErrInvalidModelConfig)
	}

	if len(rawVecs) != len(inputs) {
		return nil, fmt.Errorf("%w: expected %d vectors, got %d", ErrVectorDim, len(inputs), len(rawVecs))
	}
	processed := make([][]float32, len(rawVecs))
	for i, v := range rawVecs {
		pv, err := ProcessVector(v, b.spec.Dim, b.spec.SupportsTruncation)
		if err != nil {
			return nil, err
		}
		if b.potion != nil {
			if pv, err = centerLang(pv, inputs[i], query, b.langOffsets); err != nil {
				return nil, err
			}
		}
		processed[i] = pv
	}
	return processed, nil
}

func effectiveModelMaxTokens(m *backends.Model, configuredMax int) int {
	maxTok := configuredMax
	if maxTok <= 0 {
		maxTok = defaultMaxSeqTokens
	}
	if m != nil && m.MaxPositionEmbeddings > 2 {
		// Guard against RoBERTa/XLM-R architectures where position_ids start at pad_id+1 (2)
		// and MaxPositionEmbeddings=514 permits at most 512 tokens safely.
		capTok := m.MaxPositionEmbeddings
		if capTok == 514 || capTok == 8194 {
			capTok -= 2
		}
		if capTok < maxTok {
			maxTok = capTok
		}
	}
	return maxTok
}

func modelGoTokenizer(m *backends.Model) api.Tokenizer {
	if m == nil || m.Tokenizer == nil || m.Tokenizer.GoTokenizer == nil {
		return nil
	}
	return m.Tokenizer.GoTokenizer.Tokenizer
}

func truncateInputsForModel(m *backends.Model, inputs []string, configuredMax int) []string {
	goTK := modelGoTokenizer(m)
	if goTK == nil {
		return inputs
	}
	limit := effectiveModelMaxTokens(m, configuredMax)
	out := make([]string, len(inputs))
	for i, s := range inputs {
		out[i] = truncateStringToMaxTokens(goTK, s, limit)
	}
	return out
}

func truncatePairDocToMaxTokens(m *backends.Model, query, doc string, configuredMax int) string {
	doc = strings.ToValidUTF8(doc, "\uFFFD")
	goTK := modelGoTokenizer(m)
	if goTK == nil || doc == "" {
		return doc
	}
	limit := effectiveModelMaxTokens(m, configuredMax)
	sep := "[SEP]"
	if m.SeparatorToken != "" {
		sep = m.SeparatorToken
	}
	if sep == "</s>" {
		sep = "</s></s>"
	}

	if len(goTK.Encode(query+sep+doc)) <= limit {
		return doc
	}

	return binarySearchPrefixByRune(doc, func(prefix string) bool {
		return len(goTK.Encode(query+sep+prefix)) <= limit
	})
}

func withModelDownloadPrivacyMeta(ctx context.Context) context.Context {
	meta, _ := privacy.RequestMetaFromContext(ctx)
	meta.Kind = privacy.KindModelDownload
	meta.Source = "huggingface"
	return privacy.WithRequestMeta(ctx, meta)
}

// truncateStringToMaxTokens truncates s on valid UTF-8 rune boundaries so
// goTK.Encode(s) produces at most maxTokens IDs (including special tokens).
func truncateStringToMaxTokens(goTK api.Tokenizer, s string, maxTokens int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if goTK == nil || maxTokens <= 0 || s == "" {
		return s
	}
	if len(goTK.Encode(s)) <= maxTokens {
		return s
	}

	return binarySearchPrefixByRune(s, func(prefix string) bool {
		return len(goTK.Encode(prefix)) <= maxTokens
	})
}

func binarySearchPrefixByRune(s string, fits func(prefix string) bool) string {
	boundaries := make([]int, 0, len(s)+1)
	for i := range s {
		boundaries = append(boundaries, i)
	}
	boundaries = append(boundaries, len(s))

	lo, hi := 0, len(boundaries)-1
	best := 0
	for lo <= hi {
		mid := lo + (hi-lo)/2
		if fits(s[:boundaries[mid]]) {
			best = boundaries[mid]
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return s[:best]
}

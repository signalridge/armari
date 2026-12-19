package wire

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/app/actions"
	"github.com/signalridge/armari/internal/app/embedlife"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"github.com/signalridge/armari/internal/platform/sched"
)

func resolveEffectiveEmbeddingConfig(embCfg config.EmbeddingServiceSettings) (provider, rawURL, modelName string, dim int) {
	provider = strings.ToLower(strings.TrimSpace(embCfg.Provider))
	rawURL = strings.TrimSpace(embCfg.URL)
	modelName = strings.TrimSpace(embCfg.Model)
	dim = embCfg.Dim

	if provider == "builtin" {
		if storeSpec, spec, err := embed.ResolveBuiltinSpec(embCfg.Profile, modelName, dim, ""); err == nil {
			modelName = storeSpec.CanonicalID
			if dim <= 0 {
				dim = spec.Dim
			}
		} else if modelName == "" {
			modelName = strings.TrimSpace(embCfg.Profile)
			if modelName == "" {
				modelName = embed.DefaultBuiltinModelName
			}
		}
	}
	return provider, rawURL, modelName, dim
}

func (c *Container) resolveModelsVaultRoot() string {
	if c != nil {
		if c.dataDirOverride != "" {
			return modelstore.VaultRootFromDataDir(c.dataDirOverride)
		}
		if c.DB != nil && strings.TrimSpace(c.DB.DataDir()) != "" {
			return modelstore.VaultRootFromDataDir(c.DB.DataDir())
		}
		if c.Config != nil && strings.TrimSpace(c.Config.Path()) != "" {
			return modelstore.VaultRootFromDataDir(filepath.Dir(c.Config.Path()))
		}
	}
	if dd, err := config.DataDir(); err == nil && strings.TrimSpace(dd) != "" {
		return modelstore.VaultRootFromDataDir(dd)
	}
	return "models"
}

func (c *Container) backgroundEmbedPriority() int {
	if c == nil || c.Config == nil {
		return sched.PriorityBackground
	}
	embCfg := c.Config.Snapshot().Config.Services.Embedding
	provider, _, modelName, _ := resolveEffectiveEmbeddingConfig(embCfg)
	if provider == "builtin" {
		if storeSpec, _, err := embed.ResolveBuiltinSpec(embCfg.Profile, modelName, embCfg.Dim, ""); err == nil &&
			storeSpec.Profile != nil && storeSpec.Profile.LowPriority {
			return sched.PriorityLow
		}
	}
	return sched.PriorityBackground
}

func resolveRiverEmbedPriority(priority, defaultPrio int) int {
	if defaultPrio <= 0 {
		defaultPrio = sched.PriorityBackground
	}
	switch {
	case priority >= 5 || priority == sched.PriorityInteractive:
		return sched.PriorityInteractive
	case priority == sched.PriorityLow:
		return sched.PriorityLow
	case priority == sched.PriorityBackground:
		return sched.PriorityBackground
	default:
		return defaultPrio
	}
}

func newPrivacyDownloadHTTPClient(baseTransport http.RoundTripper, priv *privacy.Manager) *http.Client {
	tr := baseTransport
	switch ht := baseTransport.(type) {
	case nil:
		tr = modelstore.NewHardenedTransport(nil, false)
	case *http.Transport:
		tr = modelstore.NewHardenedTransport(ht, false)
	}
	// Do not impose a short total-body http.Client.Timeout; rely on
	// ResponseHeaderTimeout (30s) plus modelstore's per-read stall timer.
	return privacy.WrapClient(&http.Client{Transport: tr}, priv)
}

var downloadProgressState struct {
	mu       sync.Mutex
	lastEmit map[*Container]struct {
		stage string
		at    time.Time
	}
}

func (c *Container) emitModelDownloadProgress(p modelstore.EnsureProgress) {
	if c == nil {
		return
	}
	if c.modelDl != nil {
		c.modelDl.RecordProgress(p)
	}
	if c.callbacks.OnJobsProgress == nil {
		return
	}
	now := time.Now()
	const minInterval = 200 * time.Millisecond

	downloadProgressState.mu.Lock()
	if downloadProgressState.lastEmit == nil {
		downloadProgressState.lastEmit = make(map[*Container]struct {
			stage string
			at    time.Time
		})
	}
	prev := downloadProgressState.lastEmit[c]
	doneAll := p.FilesTotal > 0 && p.FilesDone >= p.FilesTotal
	if p.Stage == prev.stage && !doneAll && now.Sub(prev.at) < minInterval {
		downloadProgressState.mu.Unlock()
		return
	}
	downloadProgressState.lastEmit[c] = struct {
		stage string
		at    time.Time
	}{stage: p.Stage, at: now}
	downloadProgressState.mu.Unlock()

	c.callbacks.OnJobsProgress(JobsProgressEvent{
		Type:      "model_download",
		Message:   fmt.Sprintf("%s: %s (%d/%d)", p.ModelID, p.Stage, p.BytesDone, p.BytesTotal),
		Timestamp: now.UnixMilli(),
	})
}

// ErrEmbedderDrainTimeout is returned by Container.Close when an in-flight
// embedder or reranker fails to drain within the shutdown timeout.
var ErrEmbedderDrainTimeout = embedlife.ErrDrainTimeout

// embedLookup lets embedlife-managed resources find the replacement serving
// embedder/reranker on the owning Container.
type embedLookup struct{ c *Container }

func (l embedLookup) ServingEmbedderForModel(modelID string) embed.Embedder {
	return l.c.currentServingEmbedderForModel(modelID)
}

func (l embedLookup) RerankerForModel(modelID string) search.Reranker {
	return l.c.currentRerankerForModel(modelID)
}

func (c *Container) currentServingEmbedderForModel(modelID string) embed.Embedder {
	if c == nil {
		return nil
	}
	return c.embedState.servingEmbedderForModel(modelID)
}

func (c *Container) currentRerankerForModel(modelID string) search.Reranker {
	if c == nil {
		return nil
	}
	return c.embedState.rerankerForModel(modelID)
}

func (c *Container) waitRetiredClosers(ctx context.Context) error {
	if c == nil {
		return nil
	}
	return c.retired.Wait(ctx)
}

func (c *Container) wrapManagedEmbedder(emb embed.Embedder) embed.Embedder {
	if c == nil {
		return embedlife.WrapEmbedder(nil, nil, emb)
	}
	return embedlife.WrapEmbedder(embedLookup{c}, &c.retired, emb)
}

func (c *Container) wrapManagedReranker(rr *embed.HugotReranker) search.Reranker {
	if c == nil {
		return embedlife.WrapReranker(nil, nil, rr)
	}
	return embedlife.WrapReranker(embedLookup{c}, &c.retired, rr)
}

func (c *Container) closeEmbeddingResources(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.reconfigMu.Lock()
	c.mu.Lock()
	emb, serv, rr := c.embedState.closeAndDetachLocked()
	c.mu.Unlock()
	c.reconfigMu.Unlock()

	downloadProgressState.mu.Lock()
	delete(downloadProgressState.lastEmit, c)
	downloadProgressState.mu.Unlock()

	embedlife.CloseUnique(emb, serv, rr)
	return c.waitRetiredClosers(ctx)
}

func (c *Container) rebuildSearcher(ctx context.Context) error {
	libDir, err := c.LibraryDir(ctx)
	if err != nil {
		return err
	}

	c.mu.RLock()
	emb := c.servingEmbedder
	spec := c.servingSpec
	if emb == nil && c.targetModelID == "" {
		emb = c.embedder
		if spec == nil {
			spec = c.embedSpec
		}
	}
	vecIdx := c.vecIndex
	var rr search.Reranker
	if c.reranker != nil {
		rr = c.reranker
	}
	rrTopK := c.rerankTopK
	vaultRoot := c.resolveModelsVaultRoot()
	bodyReadDB := c.bodyReadDB
	c.mu.RUnlock()

	var modelID string
	var provider string
	var specName string
	if spec != nil {
		modelID = spec.ID
		provider = spec.Provider
		specName = spec.Name
	}

	semanticStatusFn := func(qctx context.Context, queryFailed bool) (bool, string) {
		c.mu.RLock()
		curTarget := c.targetModelID
		hasServing := c.servingEmbedder != nil
		c.mu.RUnlock()
		if curTarget == "" {
			if queryFailed && provider == "builtin" && specName != "" {
				if _, lErr := modelstore.CheckPreparedLocal(vaultRoot, specName, false); lErr != nil {
					if errors.Is(lErr, modelstore.ErrVerification) {
						return false, fmt.Sprintf("built-in model %s failed integrity verification", specName)
					}
					return false, fmt.Sprintf("built-in model %s is not installed locally", specName)
				}
			}
			return true, ""
		}
		if !hasServing || queryFailed {
			pct := c.embeddingProgressPercent(qctx, curTarget)
			return false, fmt.Sprintf("正在为新模型建立索引，已完成 %d%%", pct)
		}
		return true, ""
	}

	s, err := search.New(c.DB.Reader(), search.Options{
		BodyReadDB:         bodyReadDB,
		Embedder:           emb,
		Reranker:           rr,
		RerankTopK:         rrTopK,
		ModelID:            modelID,
		VectorIndex:        vecIdx,
		VectorSource:       vindex.NewSQLSource(c.DB.Reader()),
		LibraryDir:         libDir,
		SemanticStatusFunc: semanticStatusFn,
	})
	if err != nil {
		return err
	}

	c.mu.Lock()
	if !c.closed {
		c.searcher = s
	}
	c.mu.Unlock()
	return nil
}

// BuildModelDownloadClient builds a fail-closed consent-enforcing HTTP client for explicit
// CLI model fetches (`armari embed fetch`). Unreadable device.db or unknown `-L` libraries fail closed.
func BuildModelDownloadClient(ctx context.Context, cfgPathArg, dataDirArg, libraryIDArg, appVersion string) (context.Context, *http.Client, error) {
	cfgPath, explicitCfg, err := config.ResolveConfigPath(cfgPathArg)
	if err != nil {
		return ctx, nil, err
	}
	cfgMgr, err := config.Open(config.Options{
		ConfigPath: cfgPath,
		MustExist:  explicitCfg,
		ReadOnly:   true,
		Validator:  actions.ValidateConfig,
	})
	if err != nil {
		return ctx, nil, err
	}
	defer func() { _ = cfgMgr.Close() }()

	dataDir := strings.TrimSpace(dataDirArg)
	if dataDir == "" {
		dataDir = strings.TrimSpace(os.Getenv(config.EnvDataDir))
	}
	if dataDir == "" {
		if dd, dErr := config.DataDir(); dErr == nil {
			dataDir = dd
		}
	}

	var devStore *device.Store
	if dataDir != "" {
		devDBPath := filepath.Join(dataDir, "device.db")
		_, stErr := os.Stat(devDBPath)
		switch {
		case stErr == nil:
			ds, dErr := device.Open(ctx, dataDir, device.Options{AppVersion: appVersion})
			if dErr != nil {
				return ctx, nil, fmt.Errorf("open device store fail-closed: %w", dErr)
			}
			devStore = ds
			defer func() { _ = ds.Close() }()
		case errors.Is(stErr, os.ErrNotExist):
			if strings.TrimSpace(libraryIDArg) != "" {
				return ctx, nil, fmt.Errorf("library %q requested but device.db does not exist", libraryIDArg)
			}
		default:
			return ctx, nil, fmt.Errorf("stat device store fail-closed: %w", stErr)
		}
	}

	if devStore != nil {
		if strings.TrimSpace(libraryIDArg) != "" {
			b, bErr := devStore.GetLibrary(ctx, libraryIDArg)
			if bErr != nil {
				return ctx, nil, fmt.Errorf("resolve library %q fail-closed: %w", libraryIDArg, bErr)
			}
			libraryIDArg = b.ID
		} else {
			libs, lErr := devStore.ListLibraries(ctx)
			if lErr != nil {
				return ctx, nil, fmt.Errorf("list libraries fail-closed: %w", lErr)
			}
			if len(libs) == 1 {
				libraryIDArg = libs[0].ID
			} else if len(libs) > 1 {
				// Pick the strictest network-mode library on the device when -L is omitted.
				strictest := libs[0]
				for _, cand := range libs[1:] {
					if networkModeStrictnessRank(cand.NetworkMode) < networkModeStrictnessRank(strictest.NetworkMode) {
						strictest = cand
					}
				}
				libraryIDArg = strictest.ID
			}
		}
	}

	policy, _, err := BuildPrivacyPolicySnapshot(ctx, cfgMgr, devStore, libraryIDArg)
	if err != nil {
		return ctx, nil, err
	}
	privMgr := privacy.NewManager(policy)
	httpClient := newPrivacyDownloadHTTPClient(nil, privMgr)
	reqCtx := privacy.WithRequestMeta(ctx, privacy.RequestMeta{
		Kind:   privacy.KindModelDownload,
		Source: "huggingface",
	})
	return reqCtx, httpClient, nil
}

func networkModeStrictnessRank(m device.NetworkMode) int {
	switch m {
	case device.NetworkOffline:
		return 0
	case device.NetworkNoUpstream:
		return 1
	case device.NetworkIdentifiersOnly:
		return 2
	case device.NetworkIdentifiersAndTitle:
		return 3
	default:
		return 0
	}
}

// builtinEmbedModelMissing reports whether the configured embedding provider is
// the built-in local model and that model is not installed. An embed job would
// then certainly end as "skipped (model not installed)", so callers that enqueue
// on edits (annotations, key changes, tag renames, pipeline stages) skip
// enqueueing instead of filling the Jobs list. It reads a flag cached by
// configureEmbedderLocked (no file I/O, safe inside write transactions).
// Installing the model reconfigures the embedder and backfills every paper whose
// chunks lack current vectors (enqueueMissingEmbedJobs), so nothing is lost; an
// edit transaction that races the install can be missed until the next
// reconfigure or restart.
func (c *Container) builtinEmbedModelMissing() bool {
	if c == nil || c.Config == nil {
		return false
	}
	// In-memory config snapshot: switching provider/model takes effect here at
	// once, before any (asynchronous) reconfigure refreshes the cached state.
	svc := c.Config.Snapshot().Config.Services
	target := config.ResolveEmbeddingTarget(svc)
	if !target.Enabled || target.Provider != "builtin" {
		return false
	}
	_, _, modelName, _ := resolveEffectiveEmbeddingConfig(svc.Embedding)
	if modelName == "" {
		return false
	}
	return c.embedState.builtinModelMissing(modelName)
}

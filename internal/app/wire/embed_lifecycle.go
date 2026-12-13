package wire

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/embedlife"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

// EmbedQuery computes a query vector through the active serving embedder and
// shared outbound ProviderPool.
func (c *Container) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	if c == nil {
		return nil, errors.New("wire: container is nil")
	}
	for attempt := 0; attempt < 2; attempt++ {
		c.mu.RLock()
		emb := c.servingEmbedder
		if emb == nil && c.targetModelID == "" {
			emb = c.embedder
		}
		c.mu.RUnlock()
		if emb == nil {
			return nil, errors.New("wire: embedding service not configured")
		}
		vec, err := emb.EmbedQuery(ctx, text)
		if err == nil || (!errors.Is(err, embedlife.ErrRetired) && !errors.Is(err, embed.ErrEmbedderClosed)) {
			return vec, err
		}
	}
	return nil, embedlife.ErrRetired
}

func (c *Container) buildSingleEmbedder(ctx context.Context, rawURL, provider, modelName string, dim int, apiKeyRef config.SecretRef) (embed.Embedder, embed.ModelSpec, error) {
	return c.buildSingleEmbedderWithPreset(ctx, rawURL, provider, "", modelName, dim, apiKeyRef, "")
}

func (c *Container) buildSingleEmbedderWithPreset(ctx context.Context, rawURL, provider, preset, modelName string, dim int, apiKeyRef config.SecretRef, fallbackSlot string) (embed.Embedder, embed.ModelSpec, error) {
	if provider == "builtin" {
		// Keep automatic pipeline/query embedding strictly offline (DownloadHTTPClient == nil):
		// all huggingface.co downloads MUST be explicitly initiated with consent via StartModelDownload.
		b, err := embed.NewBuiltinEmbedder(embed.BuiltinConfig{
			VaultRoot:          c.resolveModelsVaultRoot(),
			Model:              modelName,
			Dim:                dim,
			DownloadHTTPClient: nil,
			OfflineQueryOnly:   true,
			OnProgress:         c.emitModelDownloadProgress,
		})
		if err != nil {
			return nil, embed.ModelSpec{}, err
		}
		return c.wrapManagedEmbedder(b), b.Spec(), nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return nil, embed.ModelSpec{}, fmt.Errorf("wire: invalid embedding URL %q", rawURL)
	}
	allowNonLoopback := c.isOutboundApproved(ctx, device.PurposeEmbed, rawURL) || privacy.IsLoopbackHost(u.Hostname())

	var apiKeyProvider func(context.Context) (string, error)
	if provider != "ollama" {
		apiKeyProvider = func(reqCtx context.Context) (string, error) {
			val, sErr := c.resolveServiceSecretWithFallback(reqCtx, apiKeyRef, secret.SlotEmbeddingAPIKey, fallbackSlot)
			if errors.Is(sErr, secret.ErrNotFound) {
				return "", nil
			}
			return val, sErr
		}
	}

	remote, err := embed.NewRemote(embed.RemoteConfig{
		Provider:         provider,
		Preset:           preset,
		BaseURL:          rawURL,
		AppVersion:       c.appVersion,
		APIKeyProvider:   apiKeyProvider,
		AllowNonLoopback: allowNonLoopback,
		Privacy:          c.Privacy,
		RateLimiter:      c.aiRateLimiter(),
		Logger:           c.logger(),
		Transport:        c.httpTransport,
		Model: embed.ModelConfig{
			Provider: provider,
			Name:     modelName,
			Dim:      dim,
		},
	})
	if err != nil {
		return nil, embed.ModelSpec{}, err
	}
	return c.wrapManagedEmbedder(embedlife.NewPrivacyEmbedder(remote, provider, c.Privacy, u)), remote.Spec(), nil
}

func (c *Container) configureEmbedder(ctx context.Context) error {
	c.reconfigMu.Lock()
	retired, err := c.configureEmbedderLocked(ctx)
	c.mu.RLock()
	keepEmb, keepServ := c.embedder, c.servingEmbedder
	c.mu.RUnlock()
	c.reconfigMu.Unlock()
	embedlife.CloseRetired(keepEmb, keepServ, retired...)
	return err
}

func (c *Container) configureEmbedderLocked(ctx context.Context) ([]any, error) {
	if c.isClosed() || c.Config == nil {
		return nil, nil
	}
	svc := c.Config.Snapshot().Config.Services
	target := config.ResolveEmbeddingTarget(svc)

	provider := target.Provider
	rawURL := target.URL
	modelName := target.Model
	resolvedDim := target.Dim
	if provider == "builtin" {
		_, _, modelName, resolvedDim = resolveEffectiveEmbeddingConfig(svc.Embedding)
	}
	if !target.Enabled || modelName == "" || (provider != "builtin" && rawURL == "") {
		oldEmb, oldServing, closedNow := c.resetEmbedder(true)
		if !closedNow && !c.readOnly {
			_ = dbSettingDelete(ctx, c.DB.Writer(), KeyTargetEmbeddingModel)
		}
		return []any{oldEmb, oldServing}, nil
	}

	builtinInstalled := true
	var desiredSig string
	if provider == "builtin" {
		if _, checkErr := modelstore.CheckPreparedLocal(c.resolveModelsVaultRoot(), modelName, false); checkErr != nil {
			builtinInstalled = false
		}
		if _, bSpec, bErr := embed.ResolveBuiltinSpec("", modelName, resolvedDim, ""); bErr == nil {
			desiredSig = fmt.Sprintf("builtin|%s|%d|%s|%t", bSpec.Name, bSpec.Dim, bSpec.ID, builtinInstalled)
		}
	} else if provider != "ollama" {
		if rSpec, rErr := embed.ResolveModel(embed.ModelConfig{Provider: provider, Name: modelName, Dim: resolvedDim}); rErr == nil {
			approved := c.isOutboundApproved(ctx, device.PurposeEmbed, rawURL)
			desiredSig = fmt.Sprintf("%s|%s|%s|%t|%s|%s|%s", provider, target.Preset, rawURL, approved, target.APIKey.Store+":"+target.APIKey.Env+":"+target.APIKey.File, target.FallbackSlot, rSpec.ID)
		}
	}

	c.mu.Lock()
	c.builtinModelMissingName = ""
	if provider == "builtin" && !builtinInstalled {
		c.builtinModelMissingName = modelName
	}
	c.mu.Unlock()

	activeSpec, hasActiveModel, hasActiveVectors, err := c.loadActiveEmbeddingModel(ctx)
	if err != nil {
		return nil, err
	}

	if desiredSig != "" {
		c.mu.RLock()
		curEmb := c.embedder
		curSigEmb := c.embedSigEmb
		curSpec := c.embedSpec
		curServ := c.servingEmbedder
		curSig := c.embedConfigSig
		curTargetID := c.targetModelID
		c.mu.RUnlock()
		if curEmb != nil && curEmb == curSigEmb && curSpec != nil && curSig == desiredSig && curTargetID == "" {
			if (!hasActiveModel && !builtinInstalled) ||
				(hasActiveModel && activeSpec.ID == curSpec.ID && curServ == curEmb) {
				return nil, nil
			}
		}
	}

	emb, spec, err := c.buildSingleEmbedderWithPreset(ctx, rawURL, provider, target.Preset, modelName, resolvedDim, target.APIKey, target.FallbackSlot)
	if err != nil {
		oldEmb, oldServing, _ := c.resetEmbedder(false)
		if errors.Is(err, embed.ErrNonLoopbackEndpoint) {
			c.logger().Debug("wire: remote embedding endpoint inactive until approved", "provider", provider, "error", err)
			return []any{oldEmb, oldServing}, nil
		}
		return []any{oldEmb, oldServing}, err
	}
	if desiredSig == "" {
		desiredSig = fmt.Sprintf("%s|%s|%s|%s|%s", provider, target.Preset, rawURL, modelName, spec.ID)
	}

	// Resolve Ollama manifest digest before recording or activating the model ID (I7).
	specResolved := provider != "ollama"
	if provider == "ollama" {
		if vr, ok := emb.(interface {
			ResolveVersion(context.Context) (embed.ModelSpec, error)
		}); ok {
			resolveCtx := ctx
			var cancel context.CancelFunc
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				resolveCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
			}
			resolved, verErr := vr.ResolveVersion(resolveCtx)
			if cancel != nil {
				cancel()
			}
			if verErr == nil {
				spec = resolved
				specResolved = true
			} else {
				c.logger().Debug("wire: ollama version resolution deferred", "model", modelName, "error", verErr)
			}
		}
	}

	if !specResolved {
		servingEmb := c.resolveServingEmbedder(ctx, activeSpec, hasActiveModel, spec, rawURL, target.APIKey)
		var servingSpecPtr *embed.ModelSpec
		if hasActiveModel {
			ac := activeSpec
			servingSpecPtr = &ac
		}
		oldEmb, oldServ, ok := c.publishEmbedder(emb, spec, rawURL, desiredSig, servingEmb, servingSpecPtr, "")
		if !ok {
			return []any{emb, servingEmb}, nil
		}
		return []any{oldEmb, oldServ}, nil
	}

	if !hasActiveModel || activeSpec.ID == spec.ID || !hasActiveVectors {
		if !c.readOnly {
			if err := c.activateEmbeddingModel(ctx, spec); err != nil {
				return []any{emb}, err
			}
			_ = dbSettingSet(ctx, c.DB.Writer(), KeyServingEmbeddingConfig, servingEmbeddingConfig{
				URL:      rawURL,
				Provider: provider,
				Preset:   target.Preset,
				Model:    modelName,
				Dim:      resolvedDim,
				ModelID:  spec.ID,
			})
			_ = dbSettingDelete(ctx, c.DB.Writer(), KeyTargetEmbeddingModel)
		}
		oldEmb, oldServ, ok := c.publishEmbedder(emb, spec, rawURL, desiredSig, emb, &spec, "")
		if !ok {
			return []any{emb}, nil
		}

		if !c.readOnly && builtinInstalled {
			if err := c.enqueueMissingEmbedJobs(ctx, spec, 0); err != nil {
				return []any{oldEmb, oldServ}, err
			}
		}
		return []any{oldEmb, oldServ}, nil
	}

	// Model switch while activeSpec still has served vectors (I8, spec.md §9.4).
	missingPapers, err := c.papersMissingEmbeddingsWithURL(ctx, spec, rawURL)
	if err != nil {
		return []any{emb}, err
	}
	if len(missingPapers) == 0 {
		if !c.readOnly {
			if err := c.activateEmbeddingModel(ctx, spec); err != nil {
				return []any{emb}, err
			}
			_ = dbSettingSet(ctx, c.DB.Writer(), KeyServingEmbeddingConfig, servingEmbeddingConfig{
				URL:      rawURL,
				Provider: provider,
				Preset:   target.Preset,
				Model:    modelName,
				Dim:      resolvedDim,
				ModelID:  spec.ID,
			})
			_ = dbSettingDelete(ctx, c.DB.Writer(), KeyTargetEmbeddingModel)
		}
		oldEmb, oldServ, ok := c.publishEmbedder(emb, spec, rawURL, desiredSig, emb, &spec, "")
		if !ok {
			return []any{emb}, nil
		}
		return []any{oldEmb, oldServ}, nil
	}

	// Publish new target state BEFORE enqueueing migration jobs so woken workers
	// never race and misclassify targetModelID as already superseded.
	servingEmb := c.resolveServingEmbedder(ctx, activeSpec, hasActiveModel, spec, rawURL, target.APIKey)
	activeCopy := activeSpec
	oldEmb, oldServ, ok := c.publishEmbedder(emb, spec, rawURL, desiredSig, servingEmb, &activeCopy, spec.ID)
	if !ok {
		return []any{emb, servingEmb}, nil
	}

	if !c.readOnly {
		if err := c.ensureEmbeddingModelRow(ctx, spec); err != nil {
			return []any{oldEmb, oldServ}, err
		}
		if err := dbSettingSet(ctx, c.DB.Writer(), KeyTargetEmbeddingModel, spec.ID); err != nil {
			return []any{oldEmb, oldServ}, fmt.Errorf("wire: save target embedding model: %w", err)
		}
		if err := c.enqueueEmbedJobsForPapers(ctx, missingPapers, spec.ID, sched.PriorityLow); err != nil {
			return []any{oldEmb, oldServ}, err
		}
	}
	return []any{oldEmb, oldServ}, nil
}

func (c *Container) resolveServingEmbedder(
	ctx context.Context,
	activeSpec embed.ModelSpec,
	hasActive bool,
	newSpec embed.ModelSpec,
	newURL string,
	apiKeyRef config.SecretRef,
) embed.Embedder {
	if !hasActive {
		return nil
	}
	// If Ollama upgraded the same model tag in place to a different digest, the old
	// digest is no longer served at that model name so we must not query it.
	if activeSpec.Provider == "ollama" && newSpec.Provider == "ollama" &&
		strings.EqualFold(activeSpec.Name, newSpec.Name) && activeSpec.ID != newSpec.ID {
		return nil
	}

	c.mu.RLock()
	prevEmb := c.servingEmbedder
	prevSpec := c.servingSpec
	c.mu.RUnlock()
	if prevEmb != nil && prevSpec != nil && prevSpec.ID == activeSpec.ID {
		return prevEmb
	}

	// Reconstruct across restart from saved non-secret serving endpoint config if it matches.
	savedCfg, ok, err := dbSettingGet[servingEmbeddingConfig](ctx, c.DB.Reader(), KeyServingEmbeddingConfig)
	if err == nil && ok && savedCfg.ModelID == activeSpec.ID && (savedCfg.URL != "" || savedCfg.Provider == "builtin") {
		savedTarget := config.ResolveEmbeddingTarget(config.ServicesSettings{
			Embedding: config.EmbeddingServiceSettings{
				Provider: savedCfg.Provider,
				Preset:   savedCfg.Preset,
				URL:      savedCfg.URL,
				Model:    savedCfg.Model,
				Dim:      savedCfg.Dim,
			},
		})
		var servingKeyRef config.SecretRef
		if strings.EqualFold(savedCfg.Provider, newSpec.Provider) {
			servingKeyRef = apiKeyRef
		}
		emb, _, buildErr := c.buildSingleEmbedderWithPreset(ctx, savedCfg.URL, savedCfg.Provider, savedCfg.Preset, savedCfg.Model, savedCfg.Dim, servingKeyRef, savedTarget.FallbackSlot)
		if buildErr == nil {
			if savedCfg.Provider == "ollama" {
				if vr, ok := emb.(interface {
					ResolveVersion(context.Context) (embed.ModelSpec, error)
				}); ok {
					rCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
					resolved, rErr := vr.ResolveVersion(rCtx)
					cancel()
					if rErr != nil || resolved.ID != activeSpec.ID {
						embedlife.CloseRetired(nil, nil, emb)
						return nil
					}
					return emb
				}
			}
			if emb.ModelID() != activeSpec.ID {
				// The rebuilt embedder resolves to a different model than the one whose
				// vectors are active (e.g. a builtin ID bump); do not serve a partial index.
				embedlife.CloseRetired(nil, nil, emb)
				return nil
			}
			return emb
		}
	}
	_ = newURL
	return nil
}

func (c *Container) syncEmbedStateFromDB(ctx context.Context, expectedModel embed.ModelSpec, expectedURL string) error {
	c.reconfigMu.Lock()
	defer c.reconfigMu.Unlock()

	if c.isClosed() || c.Config == nil {
		return nil
	}
	svc := c.Config.Snapshot().Config.Services
	target := config.ResolveEmbeddingTarget(svc)

	curProvider := target.Provider
	curURL := target.URL
	curModel := target.Model
	if curProvider == "builtin" {
		_, _, curModel, _ = resolveEffectiveEmbeddingConfig(svc.Embedding)
	}

	// Never publish or reconstruct an old endpoint if embedding was disabled or reconfigured
	// while the worker was in flight.
	if !target.Enabled || curModel == "" || (curProvider != "builtin" && curURL == "") {
		oldEmb, oldServ, _ := c.resetEmbedder(false)
		rebuildErr := c.rebuildSearcher(ctx)
		embedlife.CloseRetired(nil, nil, oldEmb, oldServ)
		return rebuildErr
	}
	if expectedModel.ID != "" && (curProvider != expectedModel.Provider || !strings.EqualFold(curModel, expectedModel.Name) || (expectedURL != "" && curURL != strings.TrimSpace(expectedURL))) {
		return c.rebuildSearcher(ctx)
	}

	activeSpec, hasActiveModel, _, err := c.loadActiveEmbeddingModel(ctx)
	if err != nil {
		return err
	}
	targetID, hasTarget, err := dbSettingGet[string](ctx, c.DB.Reader(), KeyTargetEmbeddingModel)
	if err != nil {
		return fmt.Errorf("wire: read target embedding model: %w", err)
	}

	var (
		oldServ         embed.Embedder
		curEmb, curServ embed.Embedder
	)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	emb := c.embedder
	curSpec := c.embedSpec
	rawURL := c.embedURL
	vecIdx := c.vecIndex
	oldServ = c.servingEmbedder
	if expectedModel.ID != "" {
		specCopy := expectedModel
		c.embedSpec = &specCopy
		curSpec = c.embedSpec
	}
	if hasTarget && strings.TrimSpace(targetID) != "" {
		c.targetModelID = strings.TrimSpace(targetID)
		if c.servingSpec != nil && c.servingSpec.Provider == "ollama" && curSpec != nil &&
			curSpec.Provider == "ollama" && strings.EqualFold(c.servingSpec.Name, curSpec.Name) &&
			c.servingSpec.ID != c.targetModelID {
			c.servingEmbedder = nil
		}
	} else if hasActiveModel {
		acCopy := activeSpec
		c.servingSpec = &acCopy
		c.targetModelID = ""
		if curSpec != nil && curSpec.ID == activeSpec.ID && emb != nil {
			c.servingEmbedder = emb
		} else {
			c.mu.Unlock()
			resolvedServ := c.resolveServingEmbedder(ctx, activeSpec, true, expectedModel, rawURL, target.APIKey)
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				embedlife.CloseRetired(nil, nil, resolvedServ)
				return nil
			}
			oldServ = c.servingEmbedder
			c.servingEmbedder = resolvedServ
		}
	}
	curEmb = c.embedder
	curServ = c.servingEmbedder
	activeServingID := ""
	if c.servingSpec != nil && c.targetModelID == "" {
		activeServingID = c.servingSpec.ID
	}
	c.mu.Unlock()

	var loadErr error
	if vecIdx != nil && activeServingID != "" {
		loadErr = vecIdx.EnsureLoaded(ctx, vindex.NewSQLSource(c.DB.Reader()), activeServingID)
	}
	// Always rebuild Searcher before retiring oldServ so c.searcher is never left
	// holding a retired embedder even if EnsureLoaded fails.
	rebuildErr := c.rebuildSearcher(ctx)
	embedlife.CloseRetired(curEmb, curServ, oldServ)
	if loadErr != nil {
		return loadErr
	}
	return rebuildErr
}

// completeModelSwitch atomically promotes spec to the active serving embedding
// model, syncs the vector index, and rebuilds the Searcher (isolated for B9).
func (c *Container) completeModelSwitch(ctx context.Context, spec embed.ModelSpec) error {
	c.reconfigMu.Lock()
	defer c.reconfigMu.Unlock()

	if c.isClosed() {
		return nil
	}

	c.mu.RLock()
	curTarget := c.targetModelID
	rawURL := c.embedURL
	emb := c.embedder
	vecIdx := c.vecIndex
	c.mu.RUnlock()
	if curTarget != spec.ID {
		return nil
	}

	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		return promoteEmbeddingModelTx(ctx, tx, rawURL, c.currentEmbedPreset(), spec)
	}); err != nil {
		return err
	}

	oldServ, ok := c.promoteServing(emb, spec)
	if !ok {
		return nil
	}

	var loadErr error
	if vecIdx != nil {
		loadErr = vecIdx.Load(ctx, vindex.NewSQLSource(c.DB.Reader()), spec.ID)
	}
	rebuildErr := c.rebuildSearcher(ctx)
	embedlife.CloseRetired(emb, emb, oldServ)
	if loadErr != nil {
		return loadErr
	}
	return rebuildErr
}

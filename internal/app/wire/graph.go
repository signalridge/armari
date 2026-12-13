package wire

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/graph"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
)

const (
	// SecretOpenAlexAPIKey is the secret store slot for the optional OpenAlex API key.
	SecretOpenAlexAPIKey = "openalex_api_key"
	// SecretSemanticScholarAPIKey is the secret store slot for the optional Semantic Scholar API key.
	SecretSemanticScholarAPIKey = "semanticscholar_api_key"

	graphOpenAlexMinInterval = 150 * time.Millisecond
	graphS2MinInterval       = 1100 * time.Millisecond
)

type graphExpandWorker struct {
	river.WorkerDefaults[pipeline.GraphExpandJobArgs]
	c *Container
}

func (w *graphExpandWorker) Work(ctx context.Context, job *river.Job[pipeline.GraphExpandJobArgs]) error {
	return w.c.runGraphExpandStage(ctx, job)
}

func (c *Container) initGraph(opts ContainerOptions) *graph.Service {
	authorizer := &graphOutboundAuthorizer{c: c}
	limiter := &graphProviderLimiter{c: c}

	var providers map[string]graph.Provider
	if len(opts.GraphProviders) > 0 {
		providers = make(map[string]graph.Provider, len(opts.GraphProviders))
		for k, v := range opts.GraphProviders {
			providers[k] = v
		}
	} else {
		httpClient := &http.Client{Timeout: 20 * time.Second}
		if opts.HTTPTransport != nil {
			httpClient.Transport = opts.HTTPTransport
		}
		lookupSecret := func(slot string) func(context.Context) string {
			return func(ctx context.Context) string {
				if c.Secrets == nil || !c.hasSecretSlot(ctx, slot) {
					return ""
				}
				val, err := c.Secrets.Get(ctx, slot)
				if err != nil {
					return ""
				}
				return strings.TrimSpace(val)
			}
		}
		lookupMailto := func(_ context.Context) string {
			if c.Config == nil {
				return ""
			}
			return strings.TrimSpace(c.Config.Snapshot().Config.Privacy.CrossrefMailto)
		}

		oaCfg := graph.ProviderConfig{
			HTTPClient: httpClient,
			Privacy:    c.Privacy,
			Authorizer: authorizer,
			Limiter:    limiter,
			APIKeyFunc: lookupSecret(SecretOpenAlexAPIKey),
			MailtoFunc: lookupMailto,
		}
		s2Cfg := graph.ProviderConfig{
			HTTPClient: httpClient,
			Privacy:    c.Privacy,
			Authorizer: authorizer,
			Limiter:    limiter,
			APIKeyFunc: lookupSecret(SecretSemanticScholarAPIKey),
		}
		providers = map[string]graph.Provider{
			graph.ProviderOpenAlex:        graph.NewOpenAlexProvider(oaCfg),
			graph.ProviderSemanticScholar: graph.NewSemanticScholarProvider(s2Cfg),
		}
	}

	return graph.NewService(c.DB, graph.ServiceOptions{
		Privacy:    c.Privacy,
		Authorizer: authorizer,
		Limiter:    limiter,
		Providers:  providers,
	})
}

type graphOutboundAuthorizer struct {
	c *Container
}

func (a *graphOutboundAuthorizer) Authorize(ctx context.Context, req graph.AuthRequest) error {
	if req.Private {
		return graph.ErrPrivatePaper
	}
	// Re-check live paper privacy in SQLite so a paper marked private mid-flight
	// never sends an external request (M-P-27, M-R-09).
	if pid := strings.TrimSpace(req.PaperID); pid != "" && a.c.DB != nil && a.c.DB.Reader() != nil {
		var privInt int
		err := a.c.DB.Reader().QueryRowContext(ctx, `SELECT private FROM papers WHERE id = ? AND deleted_at IS NULL`, pid).Scan(&privInt)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: paper %s", graph.ErrNotFound, pid)
			}
			return fmt.Errorf("%w: verify paper privacy: %v", graph.ErrOutboundDenied, err)
		}
		if privInt != 0 {
			return fmt.Errorf("%w: paper %s", graph.ErrPrivatePaper, pid)
		}
	}

	u, err := url.Parse(strings.TrimSpace(req.TargetURL))
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return fmt.Errorf("%w: invalid target URL %q", graph.ErrOutboundDenied, redactGraphTargetURL(req.TargetURL))
	}
	cleanTarget := redactGraphTargetURL(req.TargetURL)

	if a.c.Privacy == nil {
		return fmt.Errorf("%w: privacy manager not configured", graph.ErrOutboundDenied)
	}
	if err := a.c.Privacy.CheckContext(ctx, privacy.RequestMeta{
		Kind:    privacy.KindScrapeIdentifier,
		PaperID: req.PaperID,
		Private: false,
		Source:  req.Provider,
		Purpose: privacy.PurposeGraph,
	}, u); err != nil {
		return fmt.Errorf("%w: %v", graph.ErrOutboundDenied, err)
	}

	if a.c.Device == nil {
		return fmt.Errorf("%w: device store unavailable for graph approval check", graph.ErrApprovalRequired)
	}
	libID := strings.TrimSpace(req.LibraryID)
	if libID == "" {
		libID = strings.TrimSpace(a.c.LibraryID)
	}
	if libID == "" {
		return fmt.Errorf("%w: libraryId required for graph outbound approval", graph.ErrApprovalRequired)
	}

	lb, err := a.c.Device.GetLibrary(ctx, libID)
	if err != nil {
		return fmt.Errorf("%w: load library binding %q: %v", graph.ErrApprovalRequired, libID, err)
	}
	if lb.NetworkMode == device.NetworkOffline || lb.NetworkMode == device.NetworkNoUpstream {
		return fmt.Errorf("%w: library network mode is %s", graph.ErrOutboundDenied, lb.NetworkMode)
	}

	approved, err := a.c.Device.IsOutboundApproved(ctx, lb.ID, device.PurposeGraph, cleanTarget)
	if err != nil {
		return fmt.Errorf("%w: check graph outbound approval: %v", graph.ErrApprovalRequired, err)
	}
	if !approved {
		return fmt.Errorf("%w: approve %s for purpose=%s in library %s", graph.ErrApprovalRequired, cleanTarget, device.PurposeGraph, lb.ID)
	}
	return nil
}

func redactGraphTargetURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" && u.Host != "" {
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		return u.String()
	}
	if idx := strings.IndexByte(trimmed, '?'); idx >= 0 {
		return trimmed[:idx]
	}
	return trimmed
}

type graphProviderLimiter struct {
	c *Container
}

func providerMinInterval(provider string) time.Duration {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case graph.ProviderSemanticScholar:
		return graphS2MinInterval
	default:
		return graphOpenAlexMinInterval
	}
}

func (l *graphProviderLimiter) Acquire(ctx context.Context, provider string, priority int) (func(), error) {
	if l.c.Sched == nil {
		return func() {}, nil
	}
	if priority <= 0 {
		priority = sched.PriorityBackground
	}
	release, err := l.c.Sched.Pool().Acquire(ctx, provider, priority)
	if err != nil {
		var paused *sched.PoolPausedError
		if errors.As(err, &paused) {
			return nil, &graph.RateLimitError{
				Provider:   provider,
				StatusCode: http.StatusTooManyRequests,
				RetryAfter: paused.RetryAfter,
				Message:    paused.Error(),
			}
		}
		return nil, err
	}
	return release, nil
}

func (l *graphProviderLimiter) Pause(provider string, retryAfter time.Duration) {
	if l.c.Sched == nil {
		return
	}
	l.c.Sched.Pool().Pause(provider, retryAfter)
}

func (l *graphProviderLimiter) ReserveQuota(ctx context.Context, provider string) error {
	if l.c.Quota == nil {
		return nil
	}
	opts := device.ReserveOptions{
		MinInterval: providerMinInterval(provider),
	}
	for {
		err := l.c.Quota.Reserve(provider, "", opts)
		if err == nil {
			return nil
		}
		if errors.Is(err, device.ErrQuotaExceeded) {
			return &graph.QuotaExceededError{
				Provider: provider,
				Message:  err.Error(),
			}
		}
		if errors.Is(err, device.ErrCooldownActive) {
			snap, ok := l.c.Quota.Snapshot(provider, "")
			nowMs := time.Now().UnixMilli()
			if ok && snap.CooldownUntil > nowMs {
				return &graph.RateLimitError{
					Provider:   provider,
					StatusCode: http.StatusTooManyRequests,
					RetryAfter: time.Duration(snap.CooldownUntil-nowMs) * time.Millisecond,
					Message:    err.Error(),
				}
			}
			// Polite per-provider spacing between consecutive requests.
			wait := opts.MinInterval
			if ok && snap.LastRequestAt > 0 {
				elapsed := time.Duration(nowMs-snap.LastRequestAt) * time.Millisecond
				if rem := opts.MinInterval - elapsed; rem > 0 {
					wait = rem
				} else {
					wait = 10 * time.Millisecond
				}
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}
		return err
	}
}

func (l *graphProviderLimiter) RecordRetryAfter(provider string, retryAfter time.Duration) {
	if l.c.Quota == nil {
		return
	}
	_ = l.c.Quota.RecordRetryAfter(provider, "", retryAfter)
}

func (c *Container) runGraphExpandStage(ctx context.Context, job *river.Job[pipeline.GraphExpandJobArgs]) error {
	if c.Graph == nil {
		return sched.PermanentError(errors.New("graph_expand: graph service is not initialized"))
	}
	args := job.Args
	paperID := strings.TrimSpace(args.PaperID)
	if paperID == "" {
		return sched.PermanentError(errors.New("graph_expand: paperId is required"))
	}
	libID := strings.TrimSpace(args.LibraryID)
	if libID == "" {
		libID = strings.TrimSpace(c.LibraryID)
	}

	prep, err := c.Graph.PrepareExpansion(ctx, graph.ExpandRequest{
		LibraryID: libID,
		SeedIDs:   []string{paperID},
		Providers: args.Providers,
		Direction: args.Direction,
		Budget: graph.ExpandBudget{
			MaxRequests: args.MaxRequests,
			MaxNodes:    args.MaxNodes,
			MaxEdges:    args.MaxEdges,
		},
		Force:    args.Force,
		Priority: job.Priority,
	})

	// If partial data was fetched before a rate limit or mid-flight revocation,
	// commit the valid cached nodes/edges in a fenced tx before classifying the error.
	if err != nil || prep.PartialErr != nil {
		finalErr := err
		if finalErr == nil {
			finalErr = prep.PartialErr
		}
		if len(prep.Nodes) > 0 || len(prep.Edges) > 0 || len(prep.Records) > 0 {
			if txErr := runFencedPaperTx(ctx, c, paperID, func(tx *sql.Tx) error {
				_, _, aErr := graph.ApplyExpansionTx(ctx, tx, prep)
				return aErr
			}); txErr != nil {
				return wrapStageWriteErr(txErr)
			}
		}
		return classifyGraphExpandErr(finalErr)
	}

	if txErr := completeTx(ctx, c, job, paperID, func(tx *sql.Tx) error {
		_, _, aErr := graph.ApplyExpansionTx(ctx, tx, prep)
		return aErr
	}); txErr != nil {
		return wrapStageWriteErr(txErr)
	}
	return nil
}

const (
	graphQuotaMinDefer = 5 * time.Second
	graphQuotaMaxDefer = time.Hour
)

func classifyGraphExpandErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	var qErr *graph.QuotaExceededError
	if errors.As(err, &qErr) {
		if qErr.RetryAfter > 0 {
			// The provider named its reset: wait it out as a deferred job
			// (spec.md §8.2) instead of failing. The delay is capped so a job
			// re-checks within the hour; adding an API key then lets it
			// continue without waiting for midnight, and the re-check costs no
			// request while the in-memory budget state still says exhausted.
			return sched.DeferError(min(max(qErr.RetryAfter, graphQuotaMinDefer), graphQuotaMaxDefer), qErr)
		}
		return sched.NeedsUserError(qErr)
	}
	var rlErr *graph.RateLimitError
	if errors.As(err, &rlErr) {
		delay := rlErr.RetryAfter
		if delay <= 0 {
			delay = sched.DefaultProviderPause
		}
		return sched.DeferError(delay, rlErr)
	}
	if errors.Is(err, graph.ErrPrivatePaper) || errors.Is(err, graph.ErrApprovalRequired) || errors.Is(err, graph.ErrOutboundDenied) {
		return sched.SkipError(err.Error())
	}
	if errors.Is(err, graph.ErrNotFound) || errors.Is(err, graph.ErrInvalidInput) || errors.Is(err, graph.ErrNoIdentifier) {
		return sched.PermanentError(err)
	}
	return sched.TransientError(err)
}

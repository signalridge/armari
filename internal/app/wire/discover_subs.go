package wire

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/discover"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/domain/subscription"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/oauthclient"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

func (c *Container) resolveDiscoverSecret(ctx context.Context, slot string) string {
	if c == nil || c.Secrets == nil {
		return ""
	}
	val, err := c.Secrets.Get(ctx, slot)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(val)
}

func (c *Container) discoverAllSourcesConfig(ctx context.Context) (discover.AllSourcesConfig, map[string]bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	var priv privacy.Checker
	if c != nil {
		priv = c.Privacy
	}
	cfg := discover.DefaultAllSourcesConfig(priv)

	var prefs map[string]bool
	if c != nil && c.Config != nil {
		snap := c.Config.Snapshot()
		prefs = snap.Config.Discover.Sources
		if mailto := strings.TrimSpace(snap.Config.Privacy.CrossrefMailto); mailto != "" {
			cfg.Crossref.CrossrefMailto = mailto
		}
	}
	if c != nil {
		cfg.SemanticScholar.SemanticScholarAPIKey = c.resolveDiscoverSecret(ctx, secret.SlotSemanticScholarAPIKey)
		cfg.OpenAlex.OpenAlexAPIKey = c.resolveDiscoverSecret(ctx, secret.SlotOpenAlexAPIKey)
		cfg.PubMed.PubMedAPIKey = c.resolveDiscoverSecret(ctx, secret.SlotPubMedAPIKey)
		cfg.AlphaXiv.MCPBearer = c.alphaXivBearerForDiscover
		cfg.AlphaXiv.OnAuthRejected = c.alphaXivTokenRejected
		if u := strings.TrimSpace(c.AlphaXivResourceURL); u != "" {
			cfg.AlphaXiv.BaseURL = u
		}
		hc := &http.Client{
			Transport:     c.httpTransport,
			Timeout:       cfg.ProviderTimeout,
			CheckRedirect: scrubDiscoverCrossOriginRedirect,
		}
		discover.ForEachSourceConfig(&cfg, func(_ string, sc *discover.SourceConfig) {
			sc.HTTPClient = hc
		})
		if c.DiscoverBaseURLOverride != nil {
			c.DiscoverBaseURLOverride(&cfg)
		}
	}
	return cfg, prefs
}

// scrubDiscoverCrossOriginRedirect strips credentials and sensitive query
// parameters if a discover provider redirects across origins while preserving
// legitimate HTTPS redirects and privacy.CheckRedirect enforcement.
func scrubDiscoverCrossOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 || via[0] == nil || req == nil || req.URL == nil {
		return nil
	}
	if privacy.SameOrigin(via[0].URL, req.URL) {
		return nil
	}
	req.Header.Del("Authorization")
	req.Header.Del("Proxy-Authorization")
	req.Header.Del("Cookie")
	req.Header.Del("Referer")
	req.Header.Del("x-api-key")
	req.Header.Del("x-goog-api-key")
	if req.URL.RawQuery != "" {
		q := req.URL.Query()
		changed := false
		for k := range q {
			switch strings.ToLower(k) {
			case "api_key", "apikey", "key", "token", "access_token", "mailto":
				q.Del(k)
				changed = true
			}
		}
		if changed {
			req.URL.RawQuery = q.Encode()
		}
	}
	return nil
}

// alphaXivBearerForDiscover is the alphaXiv source's bearer provider. A missing
// or expired sign-in and a denied approval are reported as discover.ErrNeedsUser
// so the source shows a reconnect prompt instead of a transient error.
func (c *Container) alphaXivBearerForDiscover(ctx context.Context) (string, error) {
	tok, err := c.AlphaXivBearer(ctx)
	if err == nil {
		return tok, nil
	}
	if ee, ok := errs.As(err); errors.Is(err, oauthclient.ErrNeedsReconnect) || (ok && ee.Code == errs.CodePolicyDenied) {
		return "", fmt.Errorf("%w: %w", discover.ErrNeedsUser, err)
	}
	return "", err
}

// alphaXivTokenRejected is called when alphaXiv answers 401 to the token. An
// OAuth credential is marked unusable so the status turns to "reconnect"; a
// pasted API key stays, since the user manages it.
func (c *Container) alphaXivTokenRejected(ctx context.Context) {
	if c.resolveDiscoverSecret(ctx, secret.SlotAlphaXivAPIKey) != "" {
		return
	}
	c.alphaXiv().src.Reject(ctx)
}

func discoverConfigFingerprint(cfg discover.AllSourcesConfig) string {
	h := sha256.New()
	write := func(parts ...string) {
		for _, p := range parts {
			_, _ = h.Write([]byte(p))
			_, _ = h.Write([]byte{0})
		}
	}
	if pm, ok := cfg.Privacy.(*privacy.Manager); ok && pm != nil {
		pol := pm.Policy()
		write(
			fmt.Sprintf("%p", pm),
			string(pol.Mode),
			fmt.Sprintf("%t:%t", pol.DisabledKinds[privacy.KindScrapeIdentifier], pol.DisabledKinds[privacy.KindScrapeTitle]),
		)
	} else if cfg.Privacy != nil {
		write(fmt.Sprintf("%p", cfg.Privacy))
	}
	write(
		cfg.Crossref.CrossrefMailto,
		cfg.OpenAlex.OpenAlexAPIKey,
		cfg.SemanticScholar.SemanticScholarAPIKey,
		cfg.PubMed.PubMedAPIKey,
		strconv.FormatInt(int64(cfg.ProviderTimeout), 10),
	)
	discover.ForEachSourceConfig(&cfg, func(name string, sc *discover.SourceConfig) {
		write(name, sc.BaseURL)
	})
	return hex.EncodeToString(h.Sum(nil))
}

func (c *Container) discoverService(_ context.Context, cfg discover.AllSourcesConfig) *discover.Service {
	if c == nil {
		return discover.NewService(cfg)
	}
	fp := discoverConfigFingerprint(cfg)
	c.discoverMu.Lock()
	defer c.discoverMu.Unlock()
	if c.discoverSvc != nil && c.discoverCfgHash == fp {
		return c.discoverSvc
	}
	svc := discover.NewService(cfg)
	c.discoverSvc = svc
	c.discoverCfgHash = fp
	return svc
}

// authorizeDiscoverSources enforces per-library PurposeDiscover outbound approvals
// fail-closed across enabled discover sources (used by both discover.search and query subscriptions).
func (c *Container) authorizeDiscoverSources(ctx context.Context, cfg discover.AllSourcesConfig, enabledMap map[string]bool) error {
	if c == nil || c.Device == nil || strings.TrimSpace(c.LibraryID) == "" {
		return fmt.Errorf("%w: device approval store or library ID is not configured", subscription.ErrOutboundDenied)
	}
	var deniedOrigins []string
	activeAfterApproval := 0
	for _, src := range discover.CanonicalSources() {
		if !enabledMap[src] {
			continue
		}
		origin := discover.SourceEndpointURL(cfg, src)
		approved, err := c.Device.IsOutboundApproved(ctx, c.LibraryID, device.PurposeDiscover, origin)
		if err != nil {
			return fmt.Errorf("%w: check discover outbound approval: %v", subscription.ErrOutboundDenied, err)
		}
		if !approved {
			enabledMap[src] = false
			deniedOrigins = append(deniedOrigins, origin)
			continue
		}
		activeAfterApproval++
	}
	if activeAfterApproval == 0 && len(deniedOrigins) > 0 {
		sort.Strings(deniedOrigins)
		return fmt.Errorf("%w: outbound approval required (%s) for %s", subscription.ErrOutboundDenied, device.PurposeDiscover, strings.Join(deniedOrigins, ", "))
	}
	return nil
}

// NewDiscoverBackend builds an ops.DiscoverBackend backed by Container's live
// configuration, secrets, shared discover.Service rate limiters, PurposeDiscover
// outbound approvals, and scheduler ProviderPool (M-P-24, M-C-20).
func (c *Container) NewDiscoverBackend() ops.DiscoverBackend {
	return &ops.DiscoverServiceAdapter{
		ConfigFunc:  c.discoverAllSourcesConfig,
		ServiceFunc: c.discoverService,
		Authorize:   c.authorizeDiscoverSources,
		AcquirePool: func(ctx context.Context, key string) (func(), error) {
			return c.acquirePool(ctx, key, sched.PriorityInteractive)
		},
		OnRateLimit: func(_ context.Context, key string, retryAfter time.Duration) {
			if c != nil && c.Sched != nil {
				if retryAfter <= 0 {
					retryAfter = sched.DefaultProviderPause
				}
				c.Sched.Pool().Pause(key, retryAfter)
			}
		},
	}
}

// NewFeedPaperAdder returns a subscription.PaperAdder backed by Container.Library
// so feed.add uses canonical paper creation, citation-key generation, OA evidence,
// and FTS indexing inside ops' transaction.
func (c *Container) NewFeedPaperAdder() subscription.PaperAdder {
	var lib *library.Store
	if c != nil {
		lib = c.Library
	}
	return &feedPaperAdder{lib: lib}
}

type feedPaperAdder struct {
	lib *library.Store
}

func (a *feedPaperAdder) AddFromFeedEntryTx(ctx context.Context, tx *sql.Tx, entry subscription.FeedEntry) (string, bool, error) {
	if a == nil || a.lib == nil {
		return "", false, errors.New("wire: library store is not configured")
	}

	normDOI, hasDOI := ident.NormalizeDOI(entry.DOI)
	if hasDOI && normDOI != "" {
		var existing string
		err := tx.QueryRowContext(ctx, `SELECT id FROM papers WHERE deleted_at IS NULL AND doi = ? LIMIT 1`, normDOI).Scan(&existing)
		if err == nil && existing != "" {
			return existing, false, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, fmt.Errorf("lookup feed paper by doi: %w", err)
		}
	}
	normArXiv, _, hasArXiv := ident.NormalizeArXiv(entry.ArXivID)
	if hasArXiv && normArXiv != "" {
		var existing string
		err := tx.QueryRowContext(ctx, `SELECT id FROM papers WHERE deleted_at IS NULL AND arxiv_id = ? LIMIT 1`, normArXiv).Scan(&existing)
		if err == nil && existing != "" {
			return existing, false, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, fmt.Errorf("lookup feed paper by arxiv: %w", err)
		}
	}

	paper := feedEntryToPaper(entry, normDOI, normArXiv)
	if err := a.lib.CreatePaperTx(ctx, tx, &paper); err != nil {
		return "", false, fmt.Errorf("create feed paper: %w", err)
	}
	return paper.ID, true, nil
}

func feedEntryToPaper(entry subscription.FeedEntry, normDOI, normArXiv string) model.Paper {
	venue := strings.TrimSpace(entry.Venue)
	isPreprint := (normArXiv != "" || ident.IsPreprintDOI(normDOI)) && (venue == "" || ident.IsPreprintVenue(venue))
	paperType := "article"
	if isPreprint {
		paperType = "preprint"
	}
	status := model.StatusDraft
	if strings.TrimSpace(entry.Title) != "" {
		status = model.StatusOK
	}

	var dateStr string
	if entry.PublishedAt != nil && *entry.PublishedAt > 0 {
		dateStr = time.UnixMilli(*entry.PublishedAt).UTC().Format(time.DateOnly)
	}

	creators := make([]model.Creator, 0, len(entry.Authors))
	for _, author := range entry.Authors {
		family, given := splitFeedEntryAuthor(author)
		if family == "" && given == "" {
			continue
		}
		creators = append(creators, model.Creator{
			Family: family,
			Given:  given,
			Role:   "author",
		})
	}

	var extra map[string]any
	if normArXiv != "" {
		arxivPDF := strings.TrimSpace(entry.PDFURL)
		if !ident.IsArXivHTTPSURL(arxivPDF) {
			arxivPDF = "https://arxiv.org/pdf/" + normArXiv
		}
		extra = map[string]any{
			model.ExtraKeyOpenAccessPDFURL: arxivPDF,
			model.ExtraKeyOpenAccessEvidence: model.OpenAccessEvidence{
				URL:       arxivPDF,
				Source:    model.DiscoverSourceArXiv,
				Criterion: model.OAEvidenceArXiv,
			},
		}
	}

	return model.Paper{
		Status:   status,
		Type:     paperType,
		Title:    entry.Title,
		Abstract: entry.Abstract,
		Year:     entry.Year,
		Date:     dateStr,
		Venue:    entry.Venue,
		DOI:      normDOI,
		ArXivID:  normArXiv,
		URL:      entry.URL,
		Creators: creators,
		Extra:    extra,
	}
}

func splitFeedEntryAuthor(full string) (family, given string) {
	full = strings.TrimSpace(full)
	if idx := strings.Index(full, ","); idx >= 0 {
		return strings.TrimSpace(full[:idx]), strings.TrimSpace(full[idx+1:])
	}
	parts := strings.Fields(full)
	switch len(parts) {
	case 0:
		return "", ""
	case 1:
		return parts[0], ""
	default:
		return parts[len(parts)-1], strings.Join(parts[:len(parts)-1], " ")
	}
}

type privacySubscriptionGate struct {
	c       *Container
	privacy *privacy.Manager
}

func (g *privacySubscriptionGate) Authorize(ctx context.Context, sub subscription.Subscription, targetURL string) error {
	if g == nil || g.privacy == nil {
		return fmt.Errorf("%w: privacy manager is nil", subscription.ErrOutboundDenied)
	}
	var parsedURL *url.URL
	raw := strings.TrimSpace(targetURL)
	if raw != "" {
		u, err := url.Parse(raw)
		if err != nil {
			return fmt.Errorf("%w: invalid target url: %v", subscription.ErrOutboundDenied, err)
		}
		scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("%w: unsupported scheme %q", subscription.ErrOutboundDenied, u.Scheme)
		}
		if strings.TrimSpace(u.Hostname()) == "" {
			return fmt.Errorf("%w: missing host in target url", subscription.ErrOutboundDenied)
		}
		if u.User != nil {
			return fmt.Errorf("%w: url must not embed credentials", subscription.ErrOutboundDenied)
		}
		parsedURL = u
	} else if sub.Kind == subscription.KindRSS {
		return fmt.Errorf("%w: rss feed url is required", subscription.ErrOutboundDenied)
	}

	if err := g.privacy.CheckContext(ctx, privacy.RequestMeta{
		Kind:    privacy.KindScrapeTitle,
		Source:  string(sub.Kind),
		Purpose: subscriptionPurpose(sub.Kind),
	}, parsedURL); err != nil {
		return fmt.Errorf("%w: %v", subscription.ErrOutboundDenied, err)
	}

	// Fail closed whenever outbound approval configuration or library binding is missing (M-C-20).
	if g.c == nil || g.c.Device == nil || strings.TrimSpace(g.c.LibraryID) == "" {
		return fmt.Errorf("%w: device approval store or library ID is not configured", subscription.ErrOutboundDenied)
	}

	if raw != "" {
		purpose := device.PurposeFeed
		if sub.Kind == subscription.KindQuery {
			purpose = device.PurposeDiscover
		}
		approved, err := g.c.Device.IsOutboundApproved(ctx, g.c.LibraryID, purpose, raw)
		if err != nil {
			return fmt.Errorf("%w: check outbound approval: %v", subscription.ErrOutboundDenied, err)
		}
		if !approved {
			return fmt.Errorf("%w: outbound approval required (%s) for %s", subscription.ErrOutboundDenied, purpose, raw)
		}
	}
	return nil
}

type containerSubscriptionQueryRunner struct {
	c *Container
}

func (r *containerSubscriptionQueryRunner) RunQuery(ctx context.Context, sub subscription.Subscription) ([]subscription.FeedEntryDraft, string, error) {
	if r == nil || r.c == nil {
		return nil, "", errors.New("subscription: container not initialized")
	}
	baseCfg, prefs := r.c.discoverAllSourcesConfig(ctx)
	effCfg, err := discover.ResolveEffectiveConfig(baseCfg, prefs, sub.Sources)
	if err != nil {
		return nil, sub.LastCursor, fmt.Errorf("%w: %v", subscription.ErrInvalidInput, err)
	}

	enabledMap := discover.EnabledMap(effCfg)
	// Background refreshes must not spend the user's alphaXiv quota.
	enabledMap[model.DiscoverSourceAlphaXiv] = false
	if err := r.c.authorizeDiscoverSources(ctx, effCfg, enabledMap); err != nil {
		return nil, sub.LastCursor, err
	}

	svc := r.c.discoverService(ctx, effCfg)
	q := discover.Query{
		Keywords: sub.Query,
		Limit:    discover.DefaultLimit,
	}
	resp, err := svc.SearchSources(ctx, q, enabledMap)
	if err != nil {
		return nil, sub.LastCursor, err
	}

	okCount := 0
	rateLimitedCount := 0
	errorCount := 0
	var firstErr string
	for _, st := range resp.Providers {
		switch st.Status {
		case model.ProviderStatusOK:
			okCount++
		case model.ProviderStatusRateLimited:
			rateLimitedCount++
		case model.ProviderStatusError:
			errorCount++
			if firstErr == "" {
				firstErr = st.Error
			}
		}
	}
	if okCount == 0 {
		if rateLimitedCount > 0 {
			return nil, sub.LastCursor, &subscription.HTTPStatusError{
				StatusCode: http.StatusTooManyRequests,
				RetryAfter: sched.DefaultProviderPause,
			}
		}
		if errorCount > 0 && len(resp.Results) == 0 {
			return nil, sub.LastCursor, fmt.Errorf("subscription query providers failed: %s", firstErr)
		}
	}

	drafts := make([]subscription.FeedEntryDraft, 0, len(resp.Results))
	for _, item := range resp.Results {
		extID := ""
		switch {
		case item.DOI != "":
			extID = "doi:" + strings.ToLower(item.DOI)
		case item.ArXivID != "":
			extID = "arxiv:" + item.ArXivID
		case item.PMID != "":
			extID = "pmid:" + item.PMID
		case item.URL != "":
			extID = item.URL
		default:
			extID = scrape.NormalizeTitle(item.Title)
		}
		if extID == "" {
			continue
		}
		authors := make([]string, 0, len(item.Creators))
		for _, cr := range item.Creators {
			if name := model.FormatCreatorName(cr.Family, cr.Given, cr.Literal); name != "" {
				authors = append(authors, name)
			}
		}
		var source string
		if len(item.Sources) > 0 {
			source = item.Sources[0]
		}
		rawBytes, _ := json.Marshal(item)
		var pubAt *int64
		if pd := strings.TrimSpace(item.Date); pd != "" {
			for _, layout := range []string{time.RFC3339, time.DateOnly} {
				if parsed, err := time.Parse(layout, pd); err == nil {
					ms := parsed.UTC().UnixMilli()
					pubAt = &ms
					break
				}
			}
		}
		drafts = append(drafts, subscription.FeedEntryDraft{
			ExternalID:  extID,
			Title:       item.Title,
			Abstract:    item.Abstract,
			Authors:     authors,
			Year:        item.Year,
			PublishedAt: pubAt,
			Venue:       item.Venue,
			DOI:         item.DOI,
			ArXivID:     item.ArXivID,
			URL:         item.URL,
			PDFURL:      item.OpenAccessPDFURL,
			Source:      source,
			RawJSON:     string(rawBytes),
		})
	}
	return drafts, strconv.FormatInt(time.Now().UnixMilli(), 10), nil
}

// LastPreprintRecheckAt returns the timestamp (Unix ms) recorded in preprint_rechecks
// for paperID without reading or modifying papers.updated_at/revision.
func (c *Container) LastPreprintRecheckAt(ctx context.Context, paperID string) (int64, bool, error) {
	if c == nil {
		return 0, false, nil
	}
	return pipeline.LastPreprintRecheckAt(ctx, c.DB, paperID)
}

// subscriptionPurpose maps a subscription kind to its approval purpose:
// RSS feeds use "feed", query subscriptions use "discover" (M-C-20).
func subscriptionPurpose(k subscription.Kind) string {
	if k == subscription.KindRSS {
		return privacy.PurposeFeed
	}
	return privacy.PurposeDiscover
}

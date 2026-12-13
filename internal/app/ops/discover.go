package ops

import (
	"container/list"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/discover"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

const (
	// DefaultDiscoverCacheMaxBytes is the bounded in-memory LRU cache capacity (M-I-15).
	DefaultDiscoverCacheMaxBytes = 32 << 20 // 32 MiB
	// DefaultDiscoverCacheTTL is the expiry window for paginated discover cursors (M-I-15).
	DefaultDiscoverCacheTTL = 15 * time.Minute
)

// DiscoverSourceInfo describes one configured online discovery source.
type DiscoverSourceInfo struct {
	Name           string `json:"name"`
	Enabled        bool   `json:"enabled"`
	DefaultEnabled bool   `json:"defaultEnabled"`
	HasAPIKey      bool   `json:"hasApiKey,omitzero"`
	// HasOAuth is true when an OAuth credential is stored (alphaXiv).
	HasOAuth       bool   `json:"hasOauth,omitzero"`
	DisabledReason string `json:"disabledReason,omitzero"`
	Description    string `json:"description,omitzero"`
	EndpointOrigin string `json:"endpointOrigin,omitzero"`
	// Auth is "none", "connected", "not_connected" or "expired"; set for sources that need an account.
	Auth string `json:"auth,omitzero"`
	// AuthMethod is "oauth" or "api_key" when Auth is connected.
	AuthMethod string `json:"authMethod,omitzero"`
	// CanConnect is true when the OAuth connect flow works on this host.
	CanConnect bool `json:"canConnect,omitzero"`
	// QuotaNote is the locale key of a note about the quota a search uses.
	QuotaNote string `json:"quotaNote,omitzero"`
}

// DiscoverBackend abstracts discover search and configured source listing.
type DiscoverBackend interface {
	ListSources() []DiscoverSourceInfo
	Search(ctx context.Context, q discover.Query, sources []string) (discover.Response, error)
}

// DiscoverDeps holds dependencies for discover.* operations.
type DiscoverDeps struct {
	Discover DiscoverBackend
	DB       *store.DB
	Cache    *DiscoverCache
	// AlphaXiv connects the alphaXiv account; nil disables the discover-auth ops.
	AlphaXiv AlphaXivAuth
	// Shell opens the browser for discover-auth.begin; may be nil.
	Shell HostShell
}

// DiscoverListIn is the input for discover.list.
type DiscoverListIn struct{}

// DiscoverListOut is the output for discover.list.
type DiscoverListOut struct {
	Items []DiscoverSourceInfo `json:"items"`
}

// DiscoverSearchIn is the input for discover.search.
type DiscoverSearchIn struct {
	Keywords string    `json:"keywords,omitzero" jsonschema:"Search keywords or title"`
	Author   string    `json:"author,omitzero" jsonschema:"Optional author name filter"`
	YearFrom *int      `json:"yearFrom,omitzero" jsonschema:"Inclusive start publication year"`
	YearTo   *int      `json:"yearTo,omitzero" jsonschema:"Inclusive end publication year"`
	Sources  []string  `json:"sources,omitzero" jsonschema:"Optional subset of provider names to query"`
	Limit    int       `json:"limit,omitzero" jsonschema:"Maximum results requested per provider (default 10)"`
	Page     op.Page   `json:"page,omitzero" jsonschema:"Pagination cursor and page size"`
	Budget   op.Budget `json:"budget,omitzero" jsonschema:"Optional response byte budget"`
}

// DiscoverResultView is the op-layer projection of a discovery hit.
type DiscoverResultView struct {
	Type             string            `json:"type"`
	Title            string            `json:"title"`
	Abstract         string            `json:"abstract,omitzero"`
	Year             *int              `json:"year,omitzero"`
	Date             string            `json:"date,omitzero"`
	Venue            string            `json:"venue,omitzero"`
	VenueShort       string            `json:"venueShort,omitzero"`
	Volume           string            `json:"volume,omitzero"`
	Issue            string            `json:"issue,omitzero"`
	Pages            string            `json:"pages,omitzero"`
	Publisher        string            `json:"publisher,omitzero"`
	DOI              string            `json:"doi,omitzero"`
	ArXivID          string            `json:"arxivId,omitzero"`
	PMID             string            `json:"pmid,omitzero"`
	PMCID            string            `json:"pmcid,omitzero"`
	URL              string            `json:"url,omitzero"`
	Language         string            `json:"language,omitzero"`
	Creators         []CreatorView     `json:"creators,omitzero"`
	OpenAccessPDFURL string            `json:"openAccessPdfUrl,omitzero"`
	CanDownloadPDF   bool              `json:"canDownloadPdf"`
	Sources          []string          `json:"sources"`
	SourceURLs       map[string]string `json:"sourceUrls,omitzero"`
	CitationCount    *int              `json:"citationCount,omitzero"`
	IsPreprint       bool              `json:"isPreprint,omitzero"`
	InLibrary        bool              `json:"inLibrary"`
	LibraryPaperID   string            `json:"libraryPaperId,omitzero"`
	MatchReason      string            `json:"matchReason,omitzero"`
}

// DiscoverSearchOut is the output for discover.search.
type DiscoverSearchOut struct {
	Data       []DiscoverResultView           `json:"data"`
	Providers  []model.DiscoverProviderStatus `json:"providers"`
	Total      int                            `json:"total"`
	NextCursor string                         `json:"nextCursor,omitzero"`
	// Warnings carries partialResults (per-source detail when a source failed) and truncatedByBudget.
	Warnings []errs.Warning `json:"warnings,omitzero"`
}

// RegisterDiscover registers discover.list, discover.search and the
// discover-auth.* account connection ops on r.
func RegisterDiscover(r *op.Registry, deps DiscoverDeps) error {
	if err := op.Register(r, op.Spec{
		Name:           "discover.list",
		Description:    "List configured online academic discovery providers and their availability.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "list_discover_sources",
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, _ op.Caller, _ DiscoverListIn) (DiscoverListOut, error) {
		if deps.Discover == nil {
			return DiscoverListOut{}, errs.New(errs.CodeUnavailable, "discover service is not configured")
		}
		items := deps.Discover.ListSources()
		if items == nil {
			items = []DiscoverSourceInfo{}
		}
		if deps.AlphaXiv != nil {
			items = overlayAlphaXivSource(items, deps.AlphaXiv.Status(ctx))
		}
		return DiscoverListOut{Items: items}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "discover.search",
		Description:    "Search online academic databases with deduplication, visibility-checked library matching, and bounded cursor cache.",
		Surfaces:       op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.On(), HTTP: op.On()},
		MCPTool:        "search_discover",
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeRead, op.ScopeOnline},
	}, func(ctx context.Context, caller op.Caller, in DiscoverSearchIn) (DiscoverSearchOut, error) {
		return handleDiscoverSearch(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return registerDiscoverAuth(r, deps)
}

func handleDiscoverSearch(ctx context.Context, deps DiscoverDeps, caller op.Caller, in DiscoverSearchIn) (DiscoverSearchOut, error) {
	if deps.Discover == nil {
		return DiscoverSearchOut{}, errs.New(errs.CodeUnavailable, "discover service is not configured")
	}
	if deps.Cache == nil {
		return DiscoverSearchOut{}, errs.New(errs.CodeUnavailable, "discover cache is not configured")
	}
	if deps.DB == nil || deps.DB.Reader() == nil {
		return DiscoverSearchOut{}, errs.New(errs.CodeUnavailable, "database backend is not configured")
	}
	if in.Budget.MaxBytes < 0 {
		return DiscoverSearchOut{}, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
	}
	limit, err := in.Page.Normalize()
	if err != nil {
		return DiscoverSearchOut{}, err
	}

	fp, err := hashOpInput(struct {
		LibraryID      string
		Keywords       string
		Author         string
		YearFrom       *int
		YearTo         *int
		Sources        []string
		Limit          int
		CanPriv        bool
		PolicyRevision uint64
	}{
		caller.LibraryID,
		strings.TrimSpace(in.Keywords),
		strings.TrimSpace(in.Author),
		in.YearFrom,
		in.YearTo,
		in.Sources,
		in.Limit,
		caller.CanSeePrivate(),
		caller.PolicyRevision,
	})
	if err != nil {
		return DiscoverSearchOut{}, err
	}

	var cached *discoverSnapshot
	offset := 0
	if in.Page.Cursor != "" {
		cur, err := op.DecodeCursor(in.Page.Cursor, "discover.search", fp, "relevance")
		if err != nil {
			return DiscoverSearchOut{}, err
		}
		if len(cur.Values) != 2 {
			return DiscoverSearchOut{}, errs.New(errs.CodeInvalidArgument, "invalid discover cursor")
		}
		tok, ok1 := cur.Values[0].(string)
		off64, ok2 := asInt64(cur.Values[1])
		if !ok1 || !ok2 || off64 < 0 {
			return DiscoverSearchOut{}, errs.New(errs.CodeInvalidArgument, "invalid discover cursor payload")
		}
		var found bool
		cached, found = deps.Cache.Get(tok)
		if !found {
			return DiscoverSearchOut{}, errs.New(errs.CodeCursorExpired, "discover cursor expired or evicted from cache; run discover.search again")
		}
		offset = int(off64)
	} else {
		if strings.TrimSpace(in.Keywords) == "" && strings.TrimSpace(in.Author) == "" {
			return DiscoverSearchOut{}, errs.New(errs.CodeInvalidArgument, "keywords or author is required")
		}
		reqLimit := in.Limit
		if reqLimit <= 0 {
			reqLimit = discover.DefaultLimit
		}
		resp, err := deps.Discover.Search(ctx, discover.Query{
			Keywords: strings.TrimSpace(in.Keywords),
			Author:   strings.TrimSpace(in.Author),
			YearFrom: in.YearFrom,
			YearTo:   in.YearTo,
			Limit:    reqLimit,
		}, in.Sources)
		if err != nil {
			var ee *errs.Error
			if errors.As(err, &ee) {
				return DiscoverSearchOut{}, err
			}
			if errorsIsPrivacyDenied(err) {
				return DiscoverSearchOut{}, errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
			}
			return DiscoverSearchOut{}, errs.Wrap(errs.CodeUnavailable, "discover search failed", err)
		}
		providers := resp.Providers
		if providers == nil {
			providers = []model.DiscoverProviderStatus{}
		}
		cached = deps.Cache.Put(discoverSnapshot{
			Raw:       resp.Results,
			Providers: providers,
		})
	}

	total := len(cached.Raw)
	var windowRaw []discover.Result
	if offset < total {
		windowRaw = cached.Raw[offset:]
	}
	hasMore := len(windowRaw) > limit
	if hasMore {
		windowRaw = windowRaw[:limit]
	}

	// Re-project library membership on every page (initial & cursor) so privacy changes take effect immediately.
	window := projectDiscoverResults(ctx, deps.DB, caller, windowRaw)

	encodeDiscCursor := func(n int) (string, error) {
		if cached.Token == "" {
			return "", nil
		}
		return op.EncodeCursor(op.Cursor{
			Op:          "discover.search",
			Fingerprint: fp,
			Sort:        "relevance",
			Values:      []any{cached.Token, offset + n},
		})
	}

	var packed []DiscoverResultView
	var truncated bool
	if in.Budget.MaxBytes > 0 {
		packed, _, truncated, err = op.PackWithinBudget(window, in.Budget.MaxBytes, func(prefix []DiscoverResultView, trunc bool) (any, error) {
			hm := hasMore || trunc
			var cur string
			if hm {
				var cErr error
				cur, cErr = encodeDiscCursor(len(prefix))
				if cErr != nil {
					return nil, cErr
				}
			}
			return DiscoverSearchOut{
				Data:       prefix,
				Providers:  cached.Providers,
				Total:      total,
				NextCursor: cur,
				Warnings:   discoverWarnings(cached.Providers, trunc),
			}, nil
		})
		if err != nil {
			return DiscoverSearchOut{}, err
		}
		if truncated && len(packed) < len(window) {
			hasMore = true
		}
	} else {
		packed = window
	}
	if packed == nil {
		packed = []DiscoverResultView{}
	}

	var nextCursor string
	if hasMore && cached.Token != "" {
		nextCursor, err = encodeDiscCursor(len(packed))
		if err != nil {
			return DiscoverSearchOut{}, err
		}
	}

	return DiscoverSearchOut{
		Data:       packed,
		Providers:  cached.Providers,
		Total:      total,
		NextCursor: nextCursor,
		Warnings:   discoverWarnings(cached.Providers, truncated),
	}, nil
}

// discoverWarnings reports sources that failed or were rate limited (partialResults, with per-source
// detail) and a budget-truncated page (truncatedByBudget). Disabled sources are not failures.
func discoverWarnings(providers []model.DiscoverProviderStatus, truncated bool) []errs.Warning {
	var failed []map[string]any
	for _, p := range providers {
		if p.Status == model.ProviderStatusOK || p.Status == model.ProviderStatusDisabled {
			continue
		}
		d := map[string]any{"source": p.Source, "status": p.Status}
		if p.ErrorClass != "" {
			d["errorClass"] = p.ErrorClass
		}
		if p.Error != "" {
			d["error"] = p.Error
		}
		failed = append(failed, d)
	}
	var out []errs.Warning
	if len(failed) > 0 {
		out = append(out, errs.Warning{Code: errs.CodePartialResults, Details: map[string]any{"sources": failed}})
	}
	return appendTruncated(out, truncated)
}

func errorsIsPrivacyDenied(err error) bool {
	return errors.Is(err, privacy.ErrDenied)
}

func loadVisibleMatcher(ctx context.Context, db *store.DB, caller op.Caller) discover.LibraryMatcher {
	if db == nil || db.Reader() == nil {
		return nil
	}
	q := `SELECT id, title, year, doi, arxiv_id, deleted_at FROM papers WHERE deleted_at IS NULL`
	if !caller.CanSeePrivate() {
		q += ` AND private = 0`
	}
	rows, err := db.Reader().QueryContext(ctx, q)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var papers []model.Paper
	for rows.Next() {
		var p model.Paper
		var year, deletedAt sql.NullInt64
		var doi, arxiv sql.NullString
		if rows.Scan(&p.ID, &p.Title, &year, &doi, &arxiv, &deletedAt) == nil {
			if year.Valid {
				y := int(year.Int64)
				p.Year = &y
			}
			p.DOI = doi.String
			p.ArXivID = arxiv.String
			papers = append(papers, p)
		}
	}
	return discover.NewSliceLibraryMatcher(papers)
}

func projectDiscoverResults(ctx context.Context, db *store.DB, caller op.Caller, results []discover.Result) []DiscoverResultView {
	matcher := loadVisibleMatcher(ctx, db, caller)
	out := make([]DiscoverResultView, 0, len(results))
	for _, r := range results {
		creators := make([]CreatorView, 0, len(r.Creators))
		for _, c := range r.Creators {
			creators = append(creators, CreatorView{
				Family:  c.Family,
				Given:   c.Given,
				Literal: c.Literal,
				ORCID:   c.ORCID,
				Role:    c.Role,
			})
		}
		sources := r.Sources
		if sources == nil {
			sources = []string{}
		}
		v := DiscoverResultView{
			Type:             r.Type,
			Title:            r.Title,
			Abstract:         r.Abstract,
			Year:             r.Year,
			Date:             r.Date,
			Venue:            r.Venue,
			VenueShort:       r.VenueShort,
			Volume:           r.Volume,
			Issue:            r.Issue,
			Pages:            r.Pages,
			Publisher:        r.Publisher,
			DOI:              r.DOI,
			ArXivID:          r.ArXivID,
			PMID:             r.PMID,
			PMCID:            r.PMCID,
			URL:              r.URL,
			Language:         r.Language,
			Creators:         creators,
			OpenAccessPDFURL: r.OpenAccessPDFURL,
			CanDownloadPDF:   r.CanDownloadPDF,
			Sources:          sources,
			SourceURLs:       r.SourceURLs,
			CitationCount:    r.CitationCount,
			IsPreprint:       r.IsPreprint,
		}
		if matcher != nil {
			if m, ok, err := matcher.MatchPaper(ctx, discover.LibraryMatchQuery{
				DOI:     r.DOI,
				ArXivID: r.ArXivID,
				Title:   r.Title,
				Year:    r.Year,
			}); err == nil && ok {
				v.InLibrary = m.Reason != "title"
				v.LibraryPaperID = m.PaperID
				v.MatchReason = m.Reason
			}
		}
		out = append(out, v)
	}
	return out
}

// DiscoverServiceAdapter adapts *discover.Service to DiscoverBackend.
type DiscoverServiceAdapter struct {
	ConfigFunc  func(ctx context.Context) (discover.AllSourcesConfig, map[string]bool)
	ServiceFunc func(ctx context.Context, cfg discover.AllSourcesConfig) *discover.Service
	Matcher     discover.LibraryMatcher
	// AcquirePool takes a slot of the pool named key (see discoverPoolKey).
	AcquirePool func(ctx context.Context, key string) (func(), error)
	Authorize   func(ctx context.Context, cfg discover.AllSourcesConfig, enabledMap map[string]bool) error
	// OnRateLimit pauses the pool named key after every attempted source was rate limited.
	OnRateLimit func(ctx context.Context, key string, retryAfter time.Duration)

	mu      sync.Mutex
	svc     *discover.Service
	svcHash string
}

func (a *DiscoverServiceAdapter) currentConfig(ctx context.Context) (discover.AllSourcesConfig, map[string]bool, bool) {
	if a == nil || a.ConfigFunc == nil {
		return discover.AllSourcesConfig{}, nil, false
	}
	cfg, prefs := a.ConfigFunc(ctx)
	return cfg, prefs, true
}

type privacyPolicyReader interface {
	Policy() privacy.Policy
}

func asPrivacyPolicyReader(checker privacy.Checker) (privacyPolicyReader, bool) {
	pr, ok := checker.(privacyPolicyReader)
	if !ok || pr == nil {
		return nil, false
	}
	rv := reflect.ValueOf(pr)
	if rv.Kind() == reflect.Pointer && rv.IsNil() {
		return nil, false
	}
	return pr, true
}

func discoverAdapterFingerprint(cfg discover.AllSourcesConfig) string {
	h := sha256.New()
	write := func(parts ...string) {
		for _, p := range parts {
			_, _ = h.Write([]byte(p))
			_, _ = h.Write([]byte{0})
		}
	}
	if pr, ok := asPrivacyPolicyReader(cfg.Privacy); ok {
		pol := pr.Policy()
		write(
			fmt.Sprintf("%p", pr),
			string(pol.Mode),
			fmt.Sprintf("%t:%t", pol.DisabledKinds[privacy.KindScrapeIdentifier], pol.DisabledKinds[privacy.KindScrapeTitle]),
		)
	} else if cfg.Privacy != nil {
		write(fmt.Sprintf("%p", cfg.Privacy))
	} else {
		write("nil-privacy")
	}
	write(
		cfg.Crossref.CrossrefMailto,
		cfg.OpenAlex.OpenAlexAPIKey,
		cfg.SemanticScholar.SemanticScholarAPIKey,
		cfg.PubMed.PubMedAPIKey,
		strconv.FormatInt(int64(cfg.ProviderTimeout), 10),
		strconv.FormatBool(cfg.ArXiv.DisableRateLimit),
		strconv.FormatBool(cfg.SemanticScholar.DisableRateLimit),
	)
	discover.ForEachSourceConfig(&cfg, func(name string, sc *discover.SourceConfig) {
		write(name, sc.BaseURL)
	})
	return hex.EncodeToString(h.Sum(nil))
}

func (a *DiscoverServiceAdapter) resolveService(ctx context.Context, cfg discover.AllSourcesConfig) *discover.Service {
	if a.ServiceFunc != nil {
		return a.ServiceFunc(ctx, cfg)
	}
	fp := discoverAdapterFingerprint(cfg)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.svc != nil && a.svcHash == fp {
		return a.svc
	}
	var opts []discover.ServiceOption
	if a.Matcher != nil {
		opts = append(opts, discover.WithLibraryMatcher(a.Matcher))
	}
	a.svc = discover.NewService(cfg, opts...)
	a.svcHash = fp
	return a.svc
}

// ListSources reports the status of all built-in discovery sources.
func (a *DiscoverServiceAdapter) ListSources() []DiscoverSourceInfo {
	cfg, prefs, ok := a.currentConfig(context.Background())
	if !ok {
		return []DiscoverSourceInfo{}
	}
	descs := discover.ListSourceDescriptors(cfg, prefs)
	out := make([]DiscoverSourceInfo, 0, len(descs))
	for _, d := range descs {
		out = append(out, DiscoverSourceInfo{
			Name:           d.Name,
			Enabled:        d.Enabled,
			DefaultEnabled: d.DefaultEnabled,
			HasAPIKey:      d.HasAPIKey,
			DisabledReason: d.DisabledReason,
			Description:    d.Description,
			EndpointOrigin: d.EndpointOrigin,
		})
	}
	return out
}

// discoverPoolKey names the rate-limit pool for a search. A search that targets
// exactly one source (the per-source calls the Discover page makes) gets its own
// key, so one source's 429 never pauses another source or the "scrape" pool used
// by background enrichment.
func discoverPoolKey(enabled map[string]bool) string {
	name := ""
	for n, on := range enabled {
		if !on {
			continue
		}
		if name != "" {
			return "discover"
		}
		name = n
	}
	if name == "" {
		return "discover"
	}
	return "discover:" + name
}

// Search queries the configured discovery providers, optionally restricted to sources.
func (a *DiscoverServiceAdapter) Search(ctx context.Context, q discover.Query, sources []string) (discover.Response, error) {
	baseCfg, prefs, ok := a.currentConfig(ctx)
	if !ok {
		return discover.Response{}, errs.New(errs.CodeUnavailable, "discover config provider is not configured")
	}
	effCfg, err := discover.ResolveEffectiveConfig(baseCfg, prefs, sources)
	if err != nil {
		return discover.Response{}, errs.New(errs.CodeInvalidArgument, err.Error())
	}
	if err := discover.CheckQueryPrivacy(effCfg.Privacy, q); err != nil {
		return discover.Response{}, errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
	}

	enabledMap := discover.EnabledMap(effCfg)

	if a.Authorize != nil {
		if err := a.Authorize(ctx, effCfg, enabledMap); err != nil {
			var ee *errs.Error
			if errors.As(err, &ee) {
				return discover.Response{}, err
			}
			return discover.Response{}, errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
		}
	}

	poolKey := discoverPoolKey(enabledMap)
	if a.AcquirePool != nil {
		release, err := a.AcquirePool(ctx, poolKey)
		if err != nil {
			return discover.Response{}, errs.Wrap(errs.CodeUnavailable, "discover rate-limit pool unavailable", err)
		}
		defer release()
	}

	resp, err := a.resolveService(ctx, effCfg).SearchSources(ctx, q, enabledMap)
	if err != nil {
		return discover.Response{}, err
	}

	if a.OnRateLimit != nil {
		attempted, rateLimited := 0, 0
		for _, st := range resp.Providers {
			if st.Status == model.ProviderStatusDisabled {
				continue
			}
			attempted++
			if st.Status == model.ProviderStatusRateLimited {
				rateLimited++
			}
		}
		if attempted > 0 && rateLimited == attempted {
			a.OnRateLimit(ctx, poolKey, 0)
		}
	}
	return resp, nil
}

type discoverSnapshot struct {
	Token     string
	Raw       []discover.Result
	Providers []model.DiscoverProviderStatus
	Bytes     int64
	ExpiresAt time.Time
}

// DiscoverCache is a bounded LRU + TTL cache for discover.search cursor pagination (M-I-15).
type DiscoverCache struct {
	mu       sync.Mutex
	maxBytes int64
	curBytes int64
	ttl      time.Duration
	now      func() time.Time
	ll       *list.List
	byToken  map[string]*list.Element
}

// NewDiscoverCache constructs a DiscoverCache with byte budget maxBytes and expiry ttl.
func NewDiscoverCache(maxBytes int64, ttl time.Duration, nowFn ...func() time.Time) *DiscoverCache {
	if maxBytes <= 0 {
		maxBytes = DefaultDiscoverCacheMaxBytes
	}
	if ttl <= 0 {
		ttl = DefaultDiscoverCacheTTL
	}
	now := time.Now
	if len(nowFn) > 0 && nowFn[0] != nil {
		now = nowFn[0]
	}
	return &DiscoverCache{
		maxBytes: maxBytes,
		ttl:      ttl,
		now:      now,
		ll:       list.New(),
		byToken:  make(map[string]*list.Element),
	}
}

func estimateSnapshotBytes(s discoverSnapshot) int64 {
	var total int64 = 256
	for _, it := range s.Raw {
		total += 192 + int64(len(it.Title)+len(it.Abstract)+len(it.Venue)+len(it.DOI)+len(it.ArXivID))
		for _, c := range it.Creators {
			total += int64(len(c.Family) + len(c.Given) + len(c.Literal) + 16)
		}
	}
	return total
}

func randomCacheToken() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Put stores snap in the cache, evicting oldest entries when exceeding maxBytes.
func (c *DiscoverCache) Put(snap discoverSnapshot) *discoverSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.purgeExpiredLocked()
	snap.Token = randomCacheToken()
	snap.Bytes = estimateSnapshotBytes(snap)
	snap.ExpiresAt = c.now().Add(c.ttl)

	if snap.Bytes > c.maxBytes {
		return &snap
	}
	for c.curBytes+snap.Bytes > c.maxBytes && c.ll.Len() > 0 {
		c.removeElementLocked(c.ll.Back())
	}
	elem := c.ll.PushFront(&snap)
	c.byToken[snap.Token] = elem
	c.curBytes += snap.Bytes
	return &snap
}

// Get retrieves an unexpired cached snapshot and bumps its LRU recency.
func (c *DiscoverCache) Get(token string) (*discoverSnapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.purgeExpiredLocked()
	elem, ok := c.byToken[token]
	if !ok {
		return nil, false
	}
	snap := elem.Value.(*discoverSnapshot)
	if !c.now().Before(snap.ExpiresAt) {
		c.removeElementLocked(elem)
		return nil, false
	}
	c.ll.MoveToFront(elem)
	return snap, true
}

func (c *DiscoverCache) purgeExpiredLocked() {
	now := c.now()
	for el := c.ll.Back(); el != nil; {
		prev := el.Prev()
		snap := el.Value.(*discoverSnapshot)
		if !now.Before(snap.ExpiresAt) {
			c.removeElementLocked(el)
		}
		el = prev
	}
}

func (c *DiscoverCache) removeElementLocked(el *list.Element) {
	if el == nil {
		return
	}
	c.ll.Remove(el)
	snap := el.Value.(*discoverSnapshot)
	delete(c.byToken, snap.Token)
	c.curBytes -= snap.Bytes
	if c.curBytes < 0 {
		c.curBytes = 0
	}
}

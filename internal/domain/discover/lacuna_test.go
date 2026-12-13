package discover

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
)

// fakeLacuna is an in-process MCP server standing in for Lacuna. It serves the
// recorded search_lacuna responses from testdata and records every tool call.
type fakeLacuna struct {
	srv *httptest.Server

	// fixture is the testdata file returned by search_lacuna.
	fixture string
	// textOnly returns the payload only as text content (no structured content).
	textOnly bool
	// toolErrorText, when set, makes search_lacuna return isError=true with this text.
	toolErrorText string
	// delay makes search_lacuna block (or until the request is cancelled).
	delay time.Duration
	// httpStatus, when non-zero, answers every HTTP request with that status.
	httpStatus int
	retryAfter string

	mu         sync.Mutex
	tools      []string
	args       []map[string]any
	authHeader []string
	httpHits   atomic.Int32
}

func newFakeLacuna(t *testing.T, fixture string) *fakeLacuna {
	t.Helper()
	f := &fakeLacuna{fixture: fixture}
	server := mcp.NewServer(&mcp.Implementation{Name: "fake-lacuna", Version: "0"}, nil)
	schema := map[string]any{"type": "object", "additionalProperties": true}
	for _, name := range []string{lacunaTool, "get_paper"} {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: schema}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args map[string]any
			_ = json.Unmarshal(req.Params.Arguments, &args)
			f.mu.Lock()
			f.tools = append(f.tools, req.Params.Name)
			f.args = append(f.args, args)
			f.mu.Unlock()
			if f.delay > 0 {
				select {
				case <-time.After(f.delay):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			if f.toolErrorText != "" {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: f.toolErrorText}}}, nil
			}
			raw := mustReadTestdata(t, f.fixture)
			res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}
			if !f.textOnly {
				var structured any
				if err := json.Unmarshal(raw, &structured); err != nil {
					t.Errorf("fixture %s: %v", f.fixture, err)
				}
				res.StructuredContent = structured
			}
			return res, nil
		})
	}
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.httpHits.Add(1)
		f.mu.Lock()
		f.authHeader = append(f.authHeader, r.Header.Get("Authorization"))
		f.mu.Unlock()
		if f.httpStatus != 0 {
			if f.retryAfter != "" {
				w.Header().Set("Retry-After", f.retryAfter)
			}
			http.Error(w, "upstream says no", f.httpStatus)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeLacuna) toolCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tools...)
}

func lacunaCfg(f *fakeLacuna, mode privacy.NetworkMode) SourceConfig {
	return SourceConfig{
		Enabled:          true,
		BaseURL:          f.srv.URL,
		DisableRateLimit: true,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(mode)),
	}
}

func TestLacunaSearchMapsRecordedResults(t *testing.T) {
	f := newFakeLacuna(t, "lacuna_search_draft.json")
	p := NewLacunaProvider(lacunaCfg(f, privacy.ModeIdentifiersAndTitle))
	from, to := 2020, 2025
	res, err := p.Search(context.Background(), Query{Keywords: "speculative decoding", Author: "Leviathan", YearFrom: &from, YearTo: &to, Limit: 10})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if got := f.toolCalls(); len(got) != 1 || got[0] != "search_lacuna" {
		t.Fatalf("expected exactly one search_lacuna call, got %v", got)
	}
	args := f.args[0]
	if args["query"] != "speculative decoding Leviathan" || args["search_type"] != "paper" || args["date_from"] != "2020" || args["date_to"] != "2025" || args["limit"] != float64(10) {
		t.Fatalf("unexpected tool arguments: %v", args)
	}
	if len(res) != 5 {
		t.Fatalf("expected 5 results, got %d", len(res))
	}

	byTitle := map[string]Result{}
	for _, r := range res {
		byTitle[r.Title] = r
		if len(r.Creators) != 0 || r.Abstract != "" {
			t.Errorf("Lacuna results must not carry authors or abstracts: %+v", r)
		}
		if len(r.Sources) != 1 || r.Sources[0] != model.DiscoverSourceLacuna || r.SourceURLs[model.DiscoverSourceLacuna] == "" {
			t.Errorf("missing source provenance: %+v", r)
		}
	}

	// OpenReview-only entry: no DOI/arXiv, forum URL, OpenReview PDF is open access, year-only date.
	or := byTitle["Fast Inference from Sequence Models via Draft Decoding"]
	if or.DOI != "" || or.ArXivID != "" || or.Date != "" || or.Type != "conference" || or.VenueShort != "ICML" {
		t.Errorf("unexpected OpenReview-only mapping: %+v", or)
	}
	if or.URL != "https://openreview.net/forum?id=53fc49d17d" || !or.CanDownloadPDF || !strings.HasPrefix(or.OpenAccessPDFURL, "https://openreview.net/pdf/") {
		t.Errorf("OpenReview URL/OA mapping wrong: %+v", or)
	}
	if ev, ok := model.ParseOpenAccessEvidence(or.Extra); !ok || ev.Criterion != model.OAEvidenceOpenReviewPDF {
		t.Errorf("expected openreview.pdf evidence, got %+v", or.Extra)
	}
	if or.CitationCount == nil || *or.CitationCount != 2547 || or.Extra["lacuna_id"] == "" {
		t.Errorf("citation/id mapping wrong: %+v", or)
	}

	// arXiv DBLP entry: arXiv DOI becomes ArXivID only, preprint, arXiv OA, real date.
	ax := byTitle["Accelerating Sequence Model Decoding with Draft Sampling"]
	if ax.ArXivID != "2501.00123" || ax.DOI != "" || !ax.IsPreprint || ax.Type != "preprint" || ax.VenueShort != "" || ax.Date == "" {
		t.Errorf("unexpected arXiv mapping: %+v", ax)
	}
	if ev, ok := model.ParseOpenAccessEvidence(ax.Extra); !ok || ev.Criterion != model.OAEvidenceArXiv || ax.OpenAccessPDFURL != "https://arxiv.org/pdf/2501.00123" {
		t.Errorf("expected arXiv OA evidence, got %+v / %q", ax.Extra, ax.OpenAccessPDFURL)
	}

	// DBLP entry with a publisher DOI: DOI kept, doi.org pdf_url is NOT open access evidence.
	rest := byTitle["FETCH: Retrieval-Based Draft Decoding"]
	if rest.DOI != "10.5555/lacuna.fixture.f8e2" || rest.CanDownloadPDF || rest.OpenAccessPDFURL != "" || rest.VenueShort != "NAACL" {
		t.Errorf("unexpected DOI-only mapping: %+v", rest)
	}
}

func TestLacunaSearchTileAttentionAndTextOnlyFallback(t *testing.T) {
	f := newFakeLacuna(t, "lacuna_search_tileattention.json")
	f.textOnly = true
	p := NewLacunaProvider(lacunaCfg(f, privacy.ModeIdentifiersAndTitle))
	res, err := p.Search(context.Background(), Query{Keywords: "TileAttention", Limit: 2})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("limit 2 must truncate to 2 results, got %d", len(res))
	}
	// proceedings.neurips.cc is not an accepted open-access ground.
	for _, r := range res {
		if r.Title == "TileAttention: Fast and Memory-Efficient Exact Attention with IO-Awareness" && (r.CanDownloadPDF || r.VenueShort != "NeurIPS") {
			t.Errorf("unexpected NeurIPS mapping: %+v", r)
		}
	}
}

func TestLacunaYearFilterAppliedLocally(t *testing.T) {
	f := newFakeLacuna(t, "lacuna_search_draft.json")
	p := NewLacunaProvider(lacunaCfg(f, privacy.ModeIdentifiersAndTitle))
	y := 2024
	res, err := p.Search(context.Background(), Query{Keywords: "speculative decoding", YearFrom: &y, YearTo: &y, Limit: 10})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	for _, r := range res {
		if r.Year == nil || *r.Year != 2024 {
			t.Errorf("year filter leaked %+v", r)
		}
	}
	if len(res) != 2 {
		t.Fatalf("expected 2 results from 2024, got %d", len(res))
	}
}

func TestLacunaOfflineAndIdentifiersOnlySendNothing(t *testing.T) {
	for _, tc := range []struct {
		mode privacy.NetworkMode
		kw   string
	}{
		{privacy.ModeOffline, "speculative decoding"},
		{privacy.ModeOffline, "2501.00123"},
		{privacy.ModeIdentifiersOnly, "speculative decoding"},
	} {
		f := newFakeLacuna(t, "lacuna_search_draft.json")
		p := NewLacunaProvider(lacunaCfg(f, tc.mode))
		_, err := p.Search(context.Background(), Query{Keywords: tc.kw})
		var pe *ProviderError
		if !errors.As(err, &pe) || pe.Class != model.ErrNeedsUser {
			t.Fatalf("mode %s kw %q: expected needs_user ProviderError, got %v", tc.mode, tc.kw, err)
		}
		if f.httpHits.Load() != 0 {
			t.Fatalf("mode %s kw %q: expected zero requests, got %d", tc.mode, tc.kw, f.httpHits.Load())
		}
	}
}

func TestLacunaIdentifierQueryAllowedInIdentifiersOnly(t *testing.T) {
	f := newFakeLacuna(t, "lacuna_search_draft.json")
	p := NewLacunaProvider(lacunaCfg(f, privacy.ModeIdentifiersOnly))
	if _, err := p.Search(context.Background(), Query{Keywords: "2501.00123"}); err != nil {
		t.Fatalf("identifier query in identifiers_only mode must be allowed: %v", err)
	}
	if got := f.toolCalls(); len(got) != 1 {
		t.Fatalf("expected one call, got %v", got)
	}
}

// Every HTTP request of the MCP session must pass the privacy checker with this
// source's RequestMeta; the audit recorder sees the query summary only.
func TestLacunaEveryRequestIsPrivacyCheckedAndAudited(t *testing.T) {
	f := newFakeLacuna(t, "lacuna_search_draft.json")
	cfg := lacunaCfg(f, privacy.ModeIdentifiersAndTitle)
	rc := &recordingChecker{Checker: cfg.Privacy}
	cfg.Privacy = rc
	var events []PrivacyEvent
	var evMu sync.Mutex
	cfg.Recorder = PrivacyRecorderFunc(func(e PrivacyEvent) {
		evMu.Lock()
		events = append(events, e)
		evMu.Unlock()
	})
	p := NewLacunaProvider(cfg)
	if _, err := p.Search(context.Background(), Query{Keywords: "speculative decoding"}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	// Pre-flight check plus the transport-level check of each session request.
	if len(rc.metas) < 3 {
		t.Fatalf("expected the preflight and at least initialize+call to be checked, got %d", len(rc.metas))
	}
	for _, m := range rc.metas {
		if m.Source != model.DiscoverSourceLacuna || m.Kind != privacy.KindScrapeTitle {
			t.Errorf("unexpected RequestMeta %+v", m)
		}
	}
	evMu.Lock()
	defer evMu.Unlock()
	if len(events) != 1 || events[0].Source != model.DiscoverSourceLacuna || !events[0].Allowed || events[0].Query != "speculative decoding" {
		t.Fatalf("unexpected privacy audit events: %+v", events)
	}
}

type recordingChecker struct {
	privacy.Checker
	mu    sync.Mutex
	metas []privacy.RequestMeta
}

func (r *recordingChecker) Check(meta privacy.RequestMeta, u *url.URL) error {
	r.mu.Lock()
	r.metas = append(r.metas, meta)
	r.mu.Unlock()
	return r.Checker.Check(meta, u)
}

func TestLacunaToolErrorAndHTTPFailures(t *testing.T) {
	cases := []struct {
		name       string
		setup      func(*fakeLacuna)
		wantClass  string
		wantStatus string
	}{
		{"quota tool error", func(f *fakeLacuna) { f.toolErrorText = "daily quota exceeded" }, model.ErrNeedsUser, model.ProviderStatusError},
		{"generic tool error", func(f *fakeLacuna) { f.toolErrorText = "backend hiccup" }, model.ErrTransient, model.ProviderStatusError},
		{"401", func(f *fakeLacuna) { f.httpStatus = http.StatusUnauthorized }, model.ErrPermanent, model.ProviderStatusError},
		{"503", func(f *fakeLacuna) { f.httpStatus = http.StatusServiceUnavailable }, model.ErrTransient, model.ProviderStatusError},
		{"429", func(f *fakeLacuna) { f.httpStatus = http.StatusTooManyRequests; f.retryAfter = "7" }, model.ErrTransient, model.ProviderStatusRateLimited},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeLacuna(t, "lacuna_search_draft.json")
			tc.setup(f)
			p := NewLacunaProvider(lacunaCfg(f, privacy.ModeIdentifiersAndTitle))
			_, err := p.Search(context.Background(), Query{Keywords: "speculative decoding"})
			var pe *ProviderError
			if !errors.As(err, &pe) {
				t.Fatalf("expected ProviderError, got %v", err)
			}
			if pe.Class != tc.wantClass || pe.Status != tc.wantStatus {
				t.Fatalf("got class=%s status=%s (%v), want class=%s status=%s", pe.Class, pe.Status, pe, tc.wantClass, tc.wantStatus)
			}
			if strings.Contains(pe.Error(), "speculative decoding") {
				t.Errorf("error leaks the query: %v", pe)
			}
		})
	}
}

func TestLacuna429EntersCooldownWithoutHittingServerAgain(t *testing.T) {
	f := newFakeLacuna(t, "lacuna_search_draft.json")
	f.httpStatus = http.StatusTooManyRequests
	f.retryAfter = "7"
	p := NewLacunaProvider(lacunaCfg(f, privacy.ModeIdentifiersAndTitle))
	_, err := p.Search(context.Background(), Query{Keywords: "speculative decoding"})
	var pe *ProviderError
	if !errors.As(err, &pe) || pe.Status != model.ProviderStatusRateLimited || pe.RetryAfter < 7*time.Second {
		t.Fatalf("expected rate_limited with Retry-After honoured, got %+v", pe)
	}
	hits := f.httpHits.Load()
	_, err = p.Search(context.Background(), Query{Keywords: "speculative decoding"})
	if !errors.As(err, &pe) || pe.Status != model.ProviderStatusRateLimited {
		t.Fatalf("expected cooldown error, got %v", err)
	}
	if f.httpHits.Load() != hits {
		t.Fatalf("cooldown must not hit the server again (%d -> %d)", hits, f.httpHits.Load())
	}
}

func TestLacunaTimeoutIsTransientAndUsesProviderTimeout(t *testing.T) {
	f := newFakeLacuna(t, "lacuna_search_draft.json")
	f.delay = 5 * time.Second
	cfg := lacunaCfg(f, privacy.ModeIdentifiersAndTitle)
	cfg.Timeout = 300 * time.Millisecond
	p := NewLacunaProvider(cfg)
	if p.Timeout() != 300*time.Millisecond {
		t.Fatalf("provider timeout = %v", p.Timeout())
	}
	// Default per-source timeout is 15s, longer than the 8s HTTP default.
	if got := NewLacunaProvider(SourceConfig{}).Timeout(); got != 15*time.Second {
		t.Fatalf("default Lacuna timeout = %v", got)
	}

	svc := NewService(DefaultAllSourcesConfig(cfg.Privacy), WithProviders(p), WithProviderTimeout(time.Minute))
	start := time.Now()
	resp, err := svc.SearchSources(context.Background(), Query{Keywords: "speculative decoding"}, map[string]bool{model.DiscoverSourceLacuna: true})
	if err != nil {
		t.Fatalf("SearchSources: %v", err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("provider timeout not applied, took %v", time.Since(start))
	}
	if len(resp.Providers) != 1 || resp.Providers[0].Status != model.ProviderStatusError || resp.Providers[0].ErrorClass != model.ErrTransient {
		t.Fatalf("expected transient error status, got %+v", resp.Providers)
	}
}

func TestLacunaOnlyAllowListedToolIsCalled(t *testing.T) {
	f := newFakeLacuna(t, "lacuna_search_draft.json")
	p := NewLacunaProvider(lacunaCfg(f, privacy.ModeIdentifiersAndTitle))
	for i := 0; i < 2; i++ {
		if _, err := p.Search(context.Background(), Query{Keywords: "speculative decoding"}); err != nil {
			t.Fatalf("Search: %v", err)
		}
	}
	for _, tool := range f.toolCalls() {
		if tool != "search_lacuna" {
			t.Fatalf("non-allow-listed tool called: %s", tool)
		}
	}
}

func TestMCPBearerHookIsSentWhenConfigured(t *testing.T) {
	f := newFakeLacuna(t, "lacuna_search_draft.json")
	cfg := lacunaCfg(f, privacy.ModeIdentifiersAndTitle)
	cfg.MCPBearer = func(context.Context) (string, error) { return "tok-123", nil }
	p := NewLacunaProvider(cfg)
	if _, err := p.Search(context.Background(), Query{Keywords: "speculative decoding"}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, h := range f.authHeader {
		if h != "Bearer tok-123" {
			t.Fatalf("expected bearer on every request, got %q", h)
		}
	}
	// An anonymous source sends none.
	f2 := newFakeLacuna(t, "lacuna_search_draft.json")
	p2 := NewLacunaProvider(lacunaCfg(f2, privacy.ModeIdentifiersAndTitle))
	if _, err := p2.Search(context.Background(), Query{Keywords: "speculative decoding"}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	f2.mu.Lock()
	defer f2.mu.Unlock()
	for _, h := range f2.authHeader {
		if h != "" {
			t.Fatalf("anonymous Lacuna must not send Authorization, got %q", h)
		}
	}
}

// Lacuna results rank last in field merging: a Crossref record keeps its
// metadata and gains nothing wrong, and the two merge by DOI/arXiv ID.
func TestLacunaDedupesByArXivAndRanksLast(t *testing.T) {
	y := 2023
	lac := Result{
		Type: "preprint", IsPreprint: true, Title: "Accelerating LLM decoding with speculative sampling", Year: &y,
		ArXivID: "2501.00123", Sources: []string{model.DiscoverSourceLacuna}, URL: "https://lacuna.example/x",
	}
	ax := Result{
		Type: "preprint", IsPreprint: true, Title: "Accelerating Sequence Model Decoding with Draft Sampling", Year: &y,
		ArXivID: "2501.00123", Abstract: "We present speculative sampling.", Creators: []model.Creator{{Family: "Chen", Given: "Charlie"}},
		Sources: []string{model.DiscoverSourceArXiv}, URL: "https://arxiv.org/abs/2501.00123",
	}
	merged := DeduplicateAndMerge([]Result{lac, ax})
	if len(merged) != 1 {
		t.Fatalf("expected one merged result, got %d", len(merged))
	}
	m := merged[0]
	if m.Title != ax.Title || m.URL != ax.URL || m.Abstract == "" || len(m.Creators) != 1 {
		t.Fatalf("arXiv fields must win over Lacuna: %+v", m)
	}
	if len(m.Sources) != 2 {
		t.Fatalf("expected both sources recorded, got %v", m.Sources)
	}
}

func TestServiceDefaultsLeaveLacunaOffAndListedLast(t *testing.T) {
	cfg := DefaultAllSourcesConfig(privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)))
	if cfg.Lacuna.Enabled || DefaultSourceEnabled(model.DiscoverSourceLacuna, cfg) {
		t.Fatal("Lacuna must not be preselected")
	}
	names := CanonicalSources()
	if names[len(names)-1] != model.DiscoverSourceAlphaXiv || names[len(names)-2] != model.DiscoverSourceLacuna {
		t.Fatalf("Lacuna and alphaXiv should be last in canonical order, got %v", names)
	}
	if got := SourceEndpointURL(cfg, model.DiscoverSourceLacuna); got != "https://lacuna.tiptreesystems.com/api/mcp" {
		t.Fatalf("endpoint = %q", got)
	}
	if em := EnabledMap(cfg); len(em) != len(names) || em[model.DiscoverSourceLacuna] || !em[model.DiscoverSourceArXiv] {
		t.Fatalf("EnabledMap wrong: %v", em)
	}
	n := 0
	ForEachSourceConfig(&cfg, func(name string, sc *SourceConfig) {
		sc.BaseURL = "x"
		n++
	})
	if n != len(names) || cfg.Lacuna.BaseURL != "x" {
		t.Fatalf("ForEachSourceConfig visited %d", n)
	}
}

// config validation lives in the platform layer and cannot import model, so
// this guards its source-name list against drifting from the canonical discover source list.
func TestConfigAcceptsEveryCanonicalDiscoverSource(t *testing.T) {
	sources := map[string]bool{}
	for _, name := range CanonicalSources() {
		sources[name] = true
	}
	if err := (config.DiscoverSettings{Sources: sources}).Validate(); err != nil {
		t.Fatalf("config rejects a canonical discover source: %v", err)
	}
	if err := (config.DiscoverSettings{Sources: map[string]bool{"nonesuch": true}}).Validate(); err == nil {
		t.Fatal("config must reject unknown discover sources")
	}
}

// TestLacunaLiveAnonymous talks to the real Lacuna service. It is skipped
// unless ARMARI_LIVE_LACUNA=1 and sends one anonymous, identifier-free query.
func TestLacunaLiveAnonymous(t *testing.T) {
	if os.Getenv("ARMARI_LIVE_LACUNA") != "1" {
		t.Skip("set ARMARI_LIVE_LACUNA=1 to run the live Lacuna check")
	}
	p := NewLacunaProvider(SourceConfig{
		Enabled: true,
		Privacy: privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)),
	})
	ctx, cancel := context.WithTimeout(context.Background(), p.Timeout())
	defer cancel()
	res, err := p.Search(ctx, Query{Keywords: "speculative decoding", Limit: 3})
	if err != nil {
		t.Fatalf("live Search: %v", err)
	}
	if len(res) == 0 || res[0].Title == "" {
		t.Fatalf("expected live results, got %+v", res)
	}
}

// In the app every source shares one http.Client with a short timeout; the
// MCP session must ignore it and honour the provider's own budget.
func TestLacunaIgnoresShortSharedHTTPClientTimeout(t *testing.T) {
	f := newFakeLacuna(t, "lacuna_search_draft.json")
	f.delay = time.Second
	cfg := lacunaCfg(f, privacy.ModeIdentifiersAndTitle)
	cfg.HTTPClient = &http.Client{Timeout: 200 * time.Millisecond}
	cfg.Timeout = 5 * time.Second
	p := NewLacunaProvider(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), p.Timeout())
	defer cancel()
	res, err := p.Search(ctx, Query{Keywords: "speculative decoding"})
	if err != nil || len(res) == 0 {
		t.Fatalf("provider budget must win over the shared client timeout: %v", err)
	}

	// A real deadline is transient, not "upstream interface changed".
	ctx2, cancel2 := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel2()
	_, err = p.Search(ctx2, Query{Keywords: "speculative decoding"})
	var pe *ProviderError
	if !errors.As(err, &pe) || pe.Class != model.ErrTransient {
		t.Fatalf("expected transient timeout, got %v", err)
	}
}

func TestLacunaValidationToolErrorIsNotQuota(t *testing.T) {
	f := newFakeLacuna(t, "lacuna_search_draft.json")
	f.toolErrorText = "limit must be <= 50"
	p := NewLacunaProvider(lacunaCfg(f, privacy.ModeIdentifiersAndTitle))
	_, err := p.Search(context.Background(), Query{Keywords: "x y"})
	var pe *ProviderError
	if !errors.As(err, &pe) || pe.Class != model.ErrTransient {
		t.Fatalf("expected transient, got %v", err)
	}
}

func TestLacunaRejectsNonHTTPURLs(t *testing.T) {
	r := lacunaPaperToResult(lacunaPaper{Title: "T", URL: "javascript:alert(1)", Identifiers: lacunaIdentifiers{OpenReviewURL: "javascript:x"}})
	if r.URL != "" || len(r.SourceURLs) != 0 {
		t.Fatalf("non-http URL leaked: %+v", r)
	}
}

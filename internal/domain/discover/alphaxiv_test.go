package discover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
)

// fakeAlphaXiv is an in-process MCP server standing in for alphaXiv. It serves
// a canned discover_papers result and records every call.
type fakeAlphaXiv struct {
	srv *httptest.Server

	// text and structured are the tool result; structured may be nil.
	text       string
	structured any
	// toolErrorText makes discover_papers return isError=true.
	toolErrorText string
	// httpStatus, when non-zero, answers every HTTP request with that status.
	httpStatus int
	retryAfter string

	mu         sync.Mutex
	tools      []string
	args       []map[string]any
	authHeader []string
	httpHits   atomic.Int32
}

func newFakeAlphaXiv(t *testing.T, text string) *fakeAlphaXiv {
	t.Helper()
	f := &fakeAlphaXiv{text: text}
	server := mcp.NewServer(&mcp.Implementation{Name: "fake-alphaxiv", Version: "0"}, nil)
	schema := map[string]any{"type": "object", "additionalProperties": true}
	// A second tool proves that only the allow-listed one is ever called.
	for _, name := range []string{alphaXivTool, "save_papers_to_folder"} {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: schema}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args map[string]any
			_ = json.Unmarshal(req.Params.Arguments, &args)
			f.mu.Lock()
			f.tools = append(f.tools, req.Params.Name)
			f.args = append(f.args, args)
			f.mu.Unlock()
			if f.toolErrorText != "" {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: f.toolErrorText}}}, nil
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: f.text}}, StructuredContent: f.structured}, nil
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

func (f *fakeAlphaXiv) toolCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tools...)
}

func alphaXivCfg(f *fakeAlphaXiv, mode privacy.NetworkMode, bearer func(context.Context) (string, error)) SourceConfig {
	return SourceConfig{
		Enabled:          true,
		BaseURL:          f.srv.URL,
		DisableRateLimit: true,
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(mode)),
		MCPBearer:        bearer,
	}
}

func staticBearer(tok string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return tok, nil }
}

func TestAlphaXivSearchMapsTextResults(t *testing.T) {
	f := newFakeAlphaXiv(t, string(mustReadTestdata(t, "alphaxiv_discover_papers.txt")))
	p := NewAlphaXivProvider(alphaXivCfg(f, privacy.ModeIdentifiersAndTitle, staticBearer("tok-1")))
	from, to := 2020, 2025
	res, err := p.Search(context.Background(), Query{Keywords: "speculative decoding", Author: "Leviathan", YearFrom: &from, YearTo: &to, Limit: 10})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if got := f.toolCalls(); len(got) != 1 || got[0] != alphaXivTool {
		t.Fatalf("expected exactly one discover_papers call, got %v", got)
	}
	args := f.args[0]
	kws, _ := args["keywords"].([]any)
	if args["question"] != "speculative decoding by Leviathan" || args["difficulty"] != float64(alphaXivDifficulty) ||
		args["published_after"] != "2020-01-01" || args["published_before"] != "2025-12-31" || len(kws) == 0 || len(kws) > alphaXivMaxKeywords {
		t.Fatalf("unexpected tool arguments: %v", args)
	}
	f.mu.Lock()
	for _, h := range f.authHeader {
		if h != "Bearer tok-1" {
			t.Errorf("Authorization header = %q", h)
		}
	}
	f.mu.Unlock()

	// The entry without an arXiv ID is dropped.
	if len(res) != 2 {
		t.Fatalf("expected 2 results, got %d: %+v", len(res), res)
	}
	a, b := res[0], res[1]
	if a.ArXivID != "2211.17192" || a.Title != "Fast Inference from Transformers via Speculative Decoding" ||
		a.Year == nil || *a.Year != 2022 || a.Date != "2022-11-30" || !strings.HasPrefix(a.Abstract, "Inference from large") {
		t.Errorf("unexpected first result: %+v", a)
	}
	if orgs, _ := a.Extra["alphaxiv_orgs"].([]string); len(orgs) != 1 || orgs[0] != "Google Research" {
		t.Errorf("orgs = %+v", a.Extra)
	}
	if b.ArXivID != "2302.01318" || b.Title != "Accelerating Large Language Model Decoding with Speculative Sampling" ||
		!strings.HasPrefix(b.Abstract, "We present speculative sampling") {
		t.Errorf("unexpected second result: %+v", b)
	}
	for _, r := range res {
		if !r.IsPreprint || r.Type != "preprint" || len(r.Creators) != 0 {
			t.Errorf("preprint mapping wrong: %+v", r)
		}
		if r.SourceURLs[model.DiscoverSourceAlphaXiv] != "https://www.alphaxiv.org/abs/"+r.ArXivID || r.URL != "https://arxiv.org/abs/"+r.ArXivID {
			t.Errorf("urls wrong: %+v", r)
		}
		if ev, ok := model.ParseOpenAccessEvidence(r.Extra); !ok || ev.Criterion != model.OAEvidenceArXiv || r.OpenAccessPDFURL != "https://arxiv.org/pdf/"+r.ArXivID {
			t.Errorf("arXiv OA evidence missing: %+v", r)
		}
	}
}

func TestAlphaXivSearchMapsStructuredResults(t *testing.T) {
	var structured any
	raw := mustReadTestdata(t, "alphaxiv_discover_papers.json")
	if err := json.Unmarshal(raw, &structured); err != nil {
		t.Fatal(err)
	}
	f := newFakeAlphaXiv(t, string(raw))
	f.structured = structured
	p := NewAlphaXivProvider(alphaXivCfg(f, privacy.ModeIdentifiersAndTitle, staticBearer("k")))
	res, err := p.Search(context.Background(), Query{Keywords: "speculative decoding", Limit: 1})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(res) != 1 || res[0].ArXivID != "2211.17192" || res[0].Date != "2022-11-30" {
		t.Fatalf("limit 1 must truncate to the first structured result: %+v", res)
	}
}

func TestAlphaXivYearFilterAppliedLocally(t *testing.T) {
	f := newFakeAlphaXiv(t, string(mustReadTestdata(t, "alphaxiv_discover_papers.txt")))
	p := NewAlphaXivProvider(alphaXivCfg(f, privacy.ModeIdentifiersAndTitle, staticBearer("k")))
	y := 2023
	res, err := p.Search(context.Background(), Query{Keywords: "speculative decoding", YearFrom: &y, YearTo: &y})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ArXivID != "2302.01318" {
		t.Fatalf("expected only the 2023 paper, got %+v", res)
	}
}

func TestAlphaXivOfflineAndIdentifiersOnlySendNothing(t *testing.T) {
	for _, mode := range []privacy.NetworkMode{privacy.ModeOffline, privacy.ModeIdentifiersOnly} {
		f := newFakeAlphaXiv(t, "x")
		p := NewAlphaXivProvider(alphaXivCfg(f, mode, staticBearer("k")))
		_, err := p.Search(context.Background(), Query{Keywords: "speculative decoding"})
		var pe *ProviderError
		if !errors.As(err, &pe) || pe.Class != model.ErrNeedsUser {
			t.Fatalf("mode %s: expected needs_user, got %v", mode, err)
		}
		if f.httpHits.Load() != 0 {
			t.Fatalf("mode %s: expected zero requests, got %d", mode, f.httpHits.Load())
		}
	}
}

func TestAlphaXivEveryRequestCarriesDiscoverPurpose(t *testing.T) {
	f := newFakeAlphaXiv(t, string(mustReadTestdata(t, "alphaxiv_discover_papers.txt")))
	cfg := alphaXivCfg(f, privacy.ModeIdentifiersAndTitle, staticBearer("k"))
	rc := &recordingChecker{Checker: cfg.Privacy}
	cfg.Privacy = rc
	p := NewAlphaXivProvider(cfg)
	if _, err := p.Search(context.Background(), Query{Keywords: "speculative decoding"}); err != nil {
		t.Fatal(err)
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if len(rc.metas) < 3 {
		t.Fatalf("expected the preflight and the session requests to be checked, got %d", len(rc.metas))
	}
	for _, m := range rc.metas {
		if m.Source != model.DiscoverSourceAlphaXiv || m.Kind != privacy.KindScrapeTitle {
			t.Errorf("unexpected RequestMeta %+v", m)
		}
	}
}

func TestAlphaXivFailureClassification(t *testing.T) {
	cases := []struct {
		name       string
		setup      func(*fakeAlphaXiv)
		wantClass  string
		wantStatus string
	}{
		{"401 needs the user", func(f *fakeAlphaXiv) { f.httpStatus = http.StatusUnauthorized }, model.ErrNeedsUser, model.ProviderStatusError},
		{"403 needs the user", func(f *fakeAlphaXiv) { f.httpStatus = http.StatusForbidden }, model.ErrNeedsUser, model.ProviderStatusError},
		{"429 cools down", func(f *fakeAlphaXiv) { f.httpStatus = http.StatusTooManyRequests; f.retryAfter = "7" }, model.ErrTransient, model.ProviderStatusRateLimited},
		{"503 is transient", func(f *fakeAlphaXiv) { f.httpStatus = http.StatusServiceUnavailable }, model.ErrTransient, model.ProviderStatusError},
		{"quota tool error needs the user", func(f *fakeAlphaXiv) { f.toolErrorText = "Assistant quota exceeded" }, model.ErrNeedsUser, model.ProviderStatusError},
		{"other tool error is transient", func(f *fakeAlphaXiv) { f.toolErrorText = "backend hiccup" }, model.ErrTransient, model.ProviderStatusError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAlphaXiv(t, "x")
			tc.setup(f)
			p := NewAlphaXivProvider(alphaXivCfg(f, privacy.ModeIdentifiersAndTitle, staticBearer("k")))
			_, err := p.Search(context.Background(), Query{Keywords: "speculative decoding"})
			var pe *ProviderError
			if !errors.As(err, &pe) {
				t.Fatalf("expected ProviderError, got %v", err)
			}
			if pe.Class != tc.wantClass || pe.Status != tc.wantStatus {
				t.Fatalf("got class=%s status=%s (%v), want class=%s status=%s", pe.Class, pe.Status, pe, tc.wantClass, tc.wantStatus)
			}
			if strings.Contains(pe.Error(), "speculative decoding") || strings.Contains(pe.Error(), "Bearer") {
				t.Errorf("error leaks the query or token: %v", pe)
			}
		})
	}
}

func TestAlphaXiv429EntersCooldown(t *testing.T) {
	f := newFakeAlphaXiv(t, "x")
	f.httpStatus = http.StatusTooManyRequests
	f.retryAfter = "30"
	p := NewAlphaXivProvider(alphaXivCfg(f, privacy.ModeIdentifiersAndTitle, staticBearer("k")))
	_, _ = p.Search(context.Background(), Query{Keywords: "speculative decoding"})
	before := f.httpHits.Load()
	_, err := p.Search(context.Background(), Query{Keywords: "speculative decoding"})
	var pe *ProviderError
	if !errors.As(err, &pe) || pe.Status != model.ProviderStatusRateLimited {
		t.Fatalf("expected a rate-limited error, got %v", err)
	}
	if f.httpHits.Load() != before {
		t.Fatalf("a cooling-down source must not call the server again")
	}
}

// A bearer provider that reports "user action required" (not connected, sign-in
// expired) must surface as needs_user without any request to alphaXiv.
func TestAlphaXivBearerNeedsUserSendsNothing(t *testing.T) {
	f := newFakeAlphaXiv(t, "x")
	bearer := func(context.Context) (string, error) {
		return "", fmt.Errorf("%w: reconnect required", ErrNeedsUser)
	}
	p := NewAlphaXivProvider(alphaXivCfg(f, privacy.ModeIdentifiersAndTitle, bearer))
	_, err := p.Search(context.Background(), Query{Keywords: "speculative decoding"})
	var pe *ProviderError
	if !errors.As(err, &pe) || pe.Class != model.ErrNeedsUser {
		t.Fatalf("expected needs_user, got %v", err)
	}
	if f.httpHits.Load() != 0 {
		t.Fatalf("expected zero requests, got %d", f.httpHits.Load())
	}
}

func TestAlphaXivMalformedResults(t *testing.T) {
	for name, text := range map[string]string{
		"empty text":            "",
		"whitespace only":       "  \n ",
		"unusable JSON object":  `{"hello": "world"}`,
		"bare JSON string list": `["a","b"]`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAlphaXiv(t, text)
			p := NewAlphaXivProvider(alphaXivCfg(f, privacy.ModeIdentifiersAndTitle, staticBearer("k")))
			res, err := p.Search(context.Background(), Query{Keywords: "speculative decoding"})
			if name == "empty text" || name == "whitespace only" {
				var pe *ProviderError
				if !errors.As(err, &pe) || pe.Class != model.ErrPermanent {
					t.Fatalf("expected a permanent shape error, got %v", err)
				}
				return
			}
			// Parseable but without any paper that has an arXiv ID: no results, no panic.
			if err == nil && len(res) != 0 {
				t.Fatalf("expected no results, got %+v", res)
			}
		})
	}
}

func TestAlphaXivNoMatchMessageYieldsNoResults(t *testing.T) {
	f := newFakeAlphaXiv(t, "No papers matched your request.")
	p := NewAlphaXivProvider(alphaXivCfg(f, privacy.ModeIdentifiersAndTitle, staticBearer("k")))
	res, err := p.Search(context.Background(), Query{Keywords: "zzzz"})
	if err != nil || len(res) != 0 {
		t.Fatalf("expected an empty result, got %+v / %v", res, err)
	}
}

func TestAlphaXivKeywords(t *testing.T) {
	got := alphaXivKeywords("How to reduce hallucination and improve factuality in LLMs, by Smith")
	want := []string{"reduce", "hallucination", "improve", "factuality"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v want %v", got, want)
	}
	if got := alphaXivKeywords("the of"); len(got) != 1 {
		t.Fatalf("at least one keyword is required, got %v", got)
	}
}

func TestAlphaXivIsACanonicalSourceOffByDefault(t *testing.T) {
	if !IsValidSource("alphaxiv") {
		t.Fatal("alphaxiv must be a canonical source")
	}
	cfg := DefaultAllSourcesConfig(nil)
	if DefaultSourceEnabled(model.DiscoverSourceAlphaXiv, cfg) || cfg.AlphaXiv.Enabled {
		t.Fatal("alphaXiv must not be pre-selected")
	}
	if SourceEndpointURL(cfg, model.DiscoverSourceAlphaXiv) != defaultAlphaXivBaseURL {
		t.Fatal("default endpoint wrong")
	}
}

func TestAlphaXivTextLayouts(t *testing.T) {
	const a = "https://www.alphaxiv.org/abs/2211.17192"
	const b = "https://www.alphaxiv.org/abs/2302.01318"
	layouts := map[string]string{
		"handle on the line after the numbered title": "Results:\n1. Paper A\n[ID=h1]\n" + a + "\nFirst published: 2022-11-30\n\n2. Paper B\n[ID=h2]\n" + b + "\nFirst published: 2023-02-02\n",
		"handles without numbers":                     "Found 2 papers.\n\n[ID=h1] Paper A\n" + a + "\n\nAbstract: about A.\n\n[ID=h2] Paper B\n" + b + "\nFirst published: 2023-02-02\n",
		"no handles and no numbers":                   "Here are the papers.\n\nPaper A\n" + a + "\nFirst published: 2022-11-30\n\nPaper B\n" + b + "\nFirst published: 2023-02-02\n",
		"markdown links":                              "1. [Paper A](" + a + ")\n   2022-11-30\n2. [Paper B](" + b + ")\n   2023-02-02\n",
	}
	for name, text := range layouts {
		t.Run(name, func(t *testing.T) {
			items := parseAlphaXivText(text)
			if len(items) != 2 {
				t.Fatalf("expected 2 items, got %+v", items)
			}
			if items[0].title != "Paper A" || items[0].arxivID != "2211.17192" || items[1].title != "Paper B" || items[1].arxivID != "2302.01318" {
				t.Fatalf("items mixed up: %+v", items)
			}
		})
	}
}

// Header or echo lines (and the no-match message) must never become results,
// even when they contain the arXiv ID the user searched for.
func TestAlphaXivEchoLinesAreNotResults(t *testing.T) {
	for _, text := range []string{
		`Found 1 papers for "2211.17192".`,
		"No papers matched 2211.17192.",
		"Found 1 papers for 2211.17192.\n\n[ID=h1] Real Title\nhttps://www.alphaxiv.org/abs/2211.17192\n",
		"Found 1 papers for 2211.17192.\n\n1. Real Title\nhttps://www.alphaxiv.org/abs/2211.17192\n",
	} {
		items := parseAlphaXivText(text)
		for _, it := range items {
			if strings.Contains(it.title, "Found") || strings.Contains(it.title, "No papers") {
				t.Fatalf("echo line became a result: %+v (input %q)", it, text)
			}
		}
		if strings.Contains(text, "Real Title") && (len(items) != 1 || items[0].title != "Real Title") {
			t.Fatalf("expected the real result only, got %+v", items)
		}
		if !strings.Contains(text, "Real Title") && len(items) != 0 {
			t.Fatalf("expected no results for %q, got %+v", text, items)
		}
	}
}

func TestAlphaXivBearerResolvedOncePerSearch(t *testing.T) {
	f := newFakeAlphaXiv(t, string(mustReadTestdata(t, "alphaxiv_discover_papers.txt")))
	var calls atomic.Int32
	bearer := func(context.Context) (string, error) { calls.Add(1); return "tok", nil }
	p := NewAlphaXivProvider(alphaXivCfg(f, privacy.ModeIdentifiersAndTitle, bearer))
	if _, err := p.Search(context.Background(), Query{Keywords: "speculative decoding"}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("bearer called %d times, want 1", calls.Load())
	}
}

func TestAlphaXiv401NotifiesOwner(t *testing.T) {
	f := newFakeAlphaXiv(t, "x")
	f.httpStatus = http.StatusUnauthorized
	var rejected atomic.Int32
	cfg := alphaXivCfg(f, privacy.ModeIdentifiersAndTitle, staticBearer("tok"))
	cfg.OnAuthRejected = func(context.Context) { rejected.Add(1) }
	p := NewAlphaXivProvider(cfg)
	_, err := p.Search(context.Background(), Query{Keywords: "speculative decoding"})
	var pe *ProviderError
	if !errors.As(err, &pe) || pe.Class != model.ErrNeedsUser {
		t.Fatalf("expected needs_user, got %v", err)
	}
	if rejected.Load() != 1 {
		t.Fatalf("OnAuthRejected called %d times, want 1", rejected.Load())
	}
}

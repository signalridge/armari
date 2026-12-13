package graph_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/graph"
	"github.com/signalridge/armari/internal/domain/privacy"
)

// openAlexBudgetServer mimics OpenAlex's credit model: singleton /works/{id}
// lookups are free (always 200) while list requests return 429 with
// reason=daily_budget and a Retry-After until the next UTC midnight when the
// caller has no API key. A keyed caller has its own budget and is served.
type openAlexBudgetServer struct {
	*httptest.Server
	singleton atomic.Int32
	list      atomic.Int32
}

func newOpenAlexBudgetServer(t *testing.T) *openAlexBudgetServer {
	t.Helper()
	s := &openAlexBudgetServer{}
	oaSeed := readFixture(t, "openalex_seed.json")
	oaCites := readFixture(t, "openalex_cites.json")
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/works/") {
			s.singleton.Add(1)
			_, _ = w.Write(oaSeed)
			return
		}
		s.list.Add(1)
		if r.URL.Query().Get("api_key") == "" {
			w.Header().Set("Retry-After", "17303")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"Rate limit exceeded","reason":"daily_budget","retryAfter":17303}`))
			return
		}
		_, _ = w.Write(oaCites)
	}))
	t.Cleanup(s.Close)
	return s
}

func newBudgetProvider(srv *httptest.Server, key string, lim graph.ProviderLimiter, now time.Time) *graph.OpenAlexProvider {
	privMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	return graph.NewOpenAlexProvider(graph.ProviderConfig{
		BaseURL:    srv.URL,
		APIKeyFunc: func(context.Context) string { return key },
		Privacy:    privMgr,
		Authorizer: &fakeAuthorizer{approved: map[string]bool{graph.ProviderOpenAlex: true}},
		Limiter:    lim,
		Now:        func() time.Time { return now },
	})
}

func budgetFetchReq() graph.ProviderFetchRequest {
	return graph.ProviderFetchRequest{
		LibraryID: "lib1",
		Seed:      graph.SeedPaper{PaperID: "p1", DOI: "10.1000/seed-attention"},
		Direction: graph.DirectionCitations,
		Limit:     10,
	}
}

// A daily_budget 429 is the provider's no-key budget running out. It must
// surface as a quota error, must not write a persisted provider-wide cooldown
// or pause (free singleton lookups and keyed requests still work), and must
// short-circuit further no-key list requests without another round trip.
func TestOpenAlexDailyBudgetIsScopedNotProviderWideCooldown(t *testing.T) {
	srv := newOpenAlexBudgetServer(t)
	lim := newFakeLimiter()
	now := time.Date(2026, 12, 7, 19, 0, 0, 0, time.UTC)
	p := newBudgetProvider(srv.Server, "", lim, now)

	_, err := p.Fetch(context.Background(), budgetFetchReq())
	var qErr *graph.QuotaExceededError
	if !errors.As(err, &qErr) {
		t.Fatalf("daily_budget 429 error = %v, want *QuotaExceededError", err)
	}
	if qErr.RetryAfter != 17303*time.Second {
		t.Fatalf("QuotaExceededError.RetryAfter = %v, want provider's 17303s", qErr.RetryAfter)
	}
	lim.mu.Lock()
	pauses, retries := len(lim.pauses), len(lim.retryAfters)
	lim.mu.Unlock()
	if pauses != 0 || retries != 0 {
		t.Fatalf("daily_budget must not pause/persist a provider-wide cooldown: pauses=%d retryAfters=%d", pauses, retries)
	}

	// Second call: the no-key list request is skipped locally, the free singleton still goes out.
	listBefore, singleBefore := srv.list.Load(), srv.singleton.Load()
	if _, err := p.Fetch(context.Background(), budgetFetchReq()); !errors.As(err, &qErr) {
		t.Fatalf("second fetch error = %v, want *QuotaExceededError", err)
	}
	if got := srv.list.Load() - listBefore; got != 0 {
		t.Fatalf("known-exhausted no-key list request hit the network %d times", got)
	}
	if got := srv.singleton.Load() - singleBefore; got != 1 {
		t.Fatalf("free singleton lookup requests = %d, want 1 (not blocked by cooldown)", got)
	}

	// A fresh provider instance (restart) has no stored cooldown and probes again.
	fresh := newBudgetProvider(srv.Server, "", newFakeLimiter(), now)
	listBefore = srv.list.Load()
	_, _ = fresh.Fetch(context.Background(), budgetFetchReq())
	if srv.list.Load()-listBefore != 1 {
		t.Fatalf("fresh instance must probe once, not inherit a cooldown")
	}
}

// The no-key budget is exhausted but a keyed provider has its own budget.
func TestOpenAlexDailyBudgetDoesNotBlockKeyedRequests(t *testing.T) {
	srv := newOpenAlexBudgetServer(t)
	now := time.Date(2026, 12, 7, 19, 0, 0, 0, time.UTC)
	noKey := newBudgetProvider(srv.Server, "", newFakeLimiter(), now)
	if _, err := noKey.Fetch(context.Background(), budgetFetchReq()); err == nil {
		t.Fatal("expected no-key budget error")
	}
	keyed := newBudgetProvider(srv.Server, "my-key", newFakeLimiter(), now)
	res, err := keyed.Fetch(context.Background(), budgetFetchReq())
	if err != nil {
		t.Fatalf("keyed fetch: %v", err)
	}
	if len(res.Nodes) == 0 {
		t.Fatal("keyed fetch returned no nodes")
	}
}

// A plain 429 (no daily_budget body) keeps the existing Retry-After-driven pause.
func TestOpenAlexPlain429KeepsRetryAfterPause(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	lim := newFakeLimiter()
	p := newBudgetProvider(srv, "k", lim, time.Now())
	_, err := p.Fetch(context.Background(), budgetFetchReq())
	var rl *graph.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 7*time.Second {
		t.Fatalf("plain 429 error = %v, want RateLimitError(7s)", err)
	}
	if lim.pauses[graph.ProviderOpenAlex] != 7*time.Second || lim.retryAfters[graph.ProviderOpenAlex] != 7*time.Second {
		t.Fatalf("pause/record = %v/%v, want 7s", lim.pauses, lim.retryAfters)
	}
}

// A non-budget 429 with an absurd Retry-After must not park the provider for
// days: the pause and the recorded cooldown are bounded to an hour.
func TestOpenAlexPlain429RetryAfterIsClamped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "31622400") // 366 days
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	lim := newFakeLimiter()
	p := newBudgetProvider(srv, "k", lim, time.Now())
	_, err := p.Fetch(context.Background(), budgetFetchReq())
	var rl *graph.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != time.Hour {
		t.Fatalf("error = %v, want RateLimitError(1h)", err)
	}
	if lim.pauses[graph.ProviderOpenAlex] != time.Hour || lim.retryAfters[graph.ProviderOpenAlex] != time.Hour {
		t.Fatalf("pause/record = %v/%v, want 1h", lim.pauses, lim.retryAfters)
	}
}

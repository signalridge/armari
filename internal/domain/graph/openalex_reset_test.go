package graph_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/graph"
)

func fetchAgainst429(t *testing.T, headers map[string]string, body string, now time.Time) (error, *fakeLimiter) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	lim := newFakeLimiter()
	_, err := newBudgetProvider(srv, "", lim, now).Fetch(context.Background(), budgetFetchReq())
	return err, lim
}

// OpenAlex documents X-RateLimit-Reset as seconds until the midnight-UTC reset.
// Without a Retry-After the daily-budget error must use it and carry the
// absolute reset time (shown to the user, and used to defer the job).
func TestOpenAlexDailyBudgetUsesResetHeaderAndReportsResetTime(t *testing.T) {
	now := time.Date(2026, 12, 7, 19, 0, 0, 0, time.UTC)
	err, lim := fetchAgainst429(t, map[string]string{"X-RateLimit-Reset": "18000"}, `{"reason":"daily_budget"}`, now)
	var q *graph.QuotaExceededError
	if !errors.As(err, &q) {
		t.Fatalf("err = %v, want *QuotaExceededError", err)
	}
	if q.RetryAfter != 18000*time.Second {
		t.Fatalf("RetryAfter = %v, want 18000s from X-RateLimit-Reset", q.RetryAfter)
	}
	want := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	if !q.ResetAt.Equal(want) {
		t.Fatalf("ResetAt = %v, want %v", q.ResetAt, want)
	}
	if !strings.Contains(q.Error(), "(resets at 2026-12-08T00:00:00Z)") {
		t.Fatalf("error text lacks the reset time: %q", q.Error())
	}
	if len(lim.pauses) != 0 || len(lim.retryAfters) != 0 {
		t.Fatalf("daily budget must not pause the provider: %v %v", lim.pauses, lim.retryAfters)
	}
}

func TestOpenAlexDailyBudgetRetryAfterWinsOverResetHeader(t *testing.T) {
	now := time.Date(2026, 12, 7, 19, 0, 0, 0, time.UTC)
	err, _ := fetchAgainst429(t, map[string]string{"Retry-After": "3600", "X-RateLimit-Reset": "18000"}, `{"reason":"daily_budget"}`, now)
	var q *graph.QuotaExceededError
	if !errors.As(err, &q) || q.RetryAfter != time.Hour {
		t.Fatalf("err = %v, want RetryAfter 1h from Retry-After", err)
	}
}

// With no reset signal at all the documented midnight-UTC reset is assumed.
func TestOpenAlexDailyBudgetFallsBackToMidnightUTC(t *testing.T) {
	now := time.Date(2026, 12, 7, 19, 0, 0, 0, time.UTC)
	err, _ := fetchAgainst429(t, nil, `{"reason":"daily_budget"}`, now)
	var q *graph.QuotaExceededError
	if !errors.As(err, &q) {
		t.Fatalf("err = %v, want *QuotaExceededError", err)
	}
	if q.RetryAfter != 5*time.Hour || !q.ResetAt.Equal(time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("RetryAfter=%v ResetAt=%v, want 5h / next UTC midnight", q.RetryAfter, q.ResetAt)
	}
}

// A per-second 429 spends no budget: short backoff, and X-RateLimit-Reset (still
// counting down to midnight) must not be mistaken for its wait.
func TestOpenAlexPerSecond429IsShortBackoff(t *testing.T) {
	now := time.Date(2026, 12, 7, 19, 0, 0, 0, time.UTC)
	err, lim := fetchAgainst429(t, map[string]string{"X-RateLimit-Reset": "18000"}, `{"reason":"requests_per_second","perSecondLimit":10}`, now)
	var q *graph.QuotaExceededError
	if errors.As(err, &q) {
		t.Fatalf("per-second 429 classified as daily quota: %v", err)
	}
	var rl *graph.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != time.Second {
		t.Fatalf("err = %v, want RateLimitError with 1s backoff", err)
	}
	if lim.pauses[graph.ProviderOpenAlex] != time.Second {
		t.Fatalf("pause = %v, want 1s", lim.pauses)
	}
}

// A huge or garbage reset must not keep the budget "exhausted" for years: it is
// clamped to the next UTC midnight plus an hour.
func TestOpenAlexDailyBudgetResetIsClamped(t *testing.T) {
	now := time.Date(2026, 12, 7, 19, 0, 0, 0, time.UTC)
	limit := 5*time.Hour + time.Hour
	for name, headers := range map[string]map[string]string{
		"huge Retry-After":      {"Retry-After": "99999999999"},
		"huge reset header":     {"X-RateLimit-Reset": "9223372036854775807"},
		"year-long Retry-After": {"Retry-After": "31536000"},
	} {
		err, _ := fetchAgainst429(t, headers, `{"reason":"daily_budget"}`, now)
		var q *graph.QuotaExceededError
		if !errors.As(err, &q) {
			t.Fatalf("%s: err = %v", name, err)
		}
		if q.RetryAfter <= 0 || q.RetryAfter > limit {
			t.Errorf("%s: RetryAfter = %v, want in (0, %v]", name, q.RetryAfter, limit)
		}
	}
	// Garbage values fall through to the documented midnight reset.
	err, _ := fetchAgainst429(t, map[string]string{"Retry-After": "soon", "X-RateLimit-Reset": "-5"}, `{"reason":"daily_budget","retryAfter":-1}`, now)
	var q *graph.QuotaExceededError
	if !errors.As(err, &q) || q.RetryAfter != 5*time.Hour {
		t.Fatalf("garbage reset: err = %v, want 5h to midnight", err)
	}
}

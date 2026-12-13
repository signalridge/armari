package embed

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
)

// Repro #6: Ollama /api/tags and /api/show must preserve Retry-After on HTTP 429
// instead of losing the backoff hint or probing /api/show while rate-limited.
func TestRepro06_OllamaVersionEndpointsPreserveRetryAfter(t *testing.T) {
	t.Run("tags_429_preserves_retry_after", func(t *testing.T) {
		var showCalled bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/tags":
				w.Header().Set("Retry-After", "42")
				http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
			case "/api/show":
				showCalled = true
				http.Error(w, `{"error":"unexpected"}`, http.StatusNotFound)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		o, err := NewRemote(RemoteConfig{
			Provider: "ollama",
			BaseURL:  srv.URL,
			Model:    ModelConfig{Name: "qwen3-embedding:0.6b"},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = o.ResolveVersion(context.Background())
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("ResolveVersion err = %v, want *embed.Error", err)
		}
		if e.StatusCode != http.StatusTooManyRequests || e.Class != model.ErrTransient {
			t.Fatalf("got status=%d class=%q, want 429 transient", e.StatusCode, e.Class)
		}
		if e.RetryAfter != 42*time.Second {
			t.Fatalf("RetryAfter = %v, want 42s", e.RetryAfter)
		}
		if showCalled {
			t.Fatalf("expected /api/tags 429 not to fall through to /api/show")
		}
	})

	t.Run("show_429_preserves_retry_after", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/tags":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"models": []any{}})
			case "/api/show":
				w.Header().Set("Retry-After", "17")
				http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		o, err := NewRemote(RemoteConfig{
			Provider: "ollama",
			BaseURL:  srv.URL,
			Model:    ModelConfig{Name: "qwen3-embedding:0.6b"},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = o.ResolveVersion(context.Background())
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("ResolveVersion err = %v, want *embed.Error", err)
		}
		if e.StatusCode != http.StatusTooManyRequests || e.RetryAfter != 17*time.Second {
			t.Fatalf("got status=%d RetryAfter=%v, want 429 / 17s", e.StatusCode, e.RetryAfter)
		}
	})
}

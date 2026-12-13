package aihttp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestValidateEndpoint(t *testing.T) {
	if _, err := ValidateEndpoint("HTTP://LOCALHOST:11434/v1", false); err != nil {
		t.Fatalf("expected case-insensitive http loopback to succeed, got %v", err)
	}
	if _, err := ValidateEndpoint("HTTPS://api.openai.com/v1", true); err != nil {
		t.Fatalf("expected case-insensitive https remote to succeed, got %v", err)
	}
	if _, err := ValidateEndpoint("https://api.openai.com/v1", false); !errors.Is(err, ErrNonLoopbackEndpoint) {
		t.Fatalf("expected ErrNonLoopbackEndpoint, got %v", err)
	}
	if _, err := ValidateEndpoint("http://api.openai.com/v1", true); !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("expected ErrInvalidEndpoint for cleartext remote, got %v", err)
	}
	if _, err := ValidateEndpoint("ftp://localhost/file", true); !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("expected ErrInvalidEndpoint for ftp scheme, got %v", err)
	}
	if _, err := ValidateEndpoint("   ", true); !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("expected ErrInvalidEndpoint for empty URL, got %v", err)
	}
}

func TestValidateEndpointWithErrorsPreservesBothSentinels(t *testing.T) {
	customInvalid := errors.New("custom: invalid")
	customNonLoopback := errors.New("custom: non-loopback")

	_, err := ValidateEndpointWithErrors("https://example.com", false, customInvalid, customNonLoopback)
	if !errors.Is(err, customNonLoopback) || !errors.Is(err, ErrNonLoopbackEndpoint) {
		t.Fatalf("err = %v, want both customNonLoopback and ErrNonLoopbackEndpoint", err)
	}
	_, err = ValidateEndpointWithErrors("http://example.com", true, customInvalid, customNonLoopback)
	if !errors.Is(err, customInvalid) || !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("err = %v, want both customInvalid and ErrInvalidEndpoint", err)
	}
}

func TestSanitizeURLForLog(t *testing.T) {
	if got := SanitizeURLForLog(nil); got != "" {
		t.Fatalf("SanitizeURLForLog(nil) = %q, want empty", got)
	}
	u, err := url.Parse("https://user:secret@api.example.com/v1/embed?key=sk-12345#frag")
	if err != nil {
		t.Fatal(err)
	}
	got := SanitizeURLForLog(u)
	if got != "https://api.example.com/v1/embed" {
		t.Fatalf("SanitizeURLForLog = %q, want stripped URL", got)
	}
}

type stubRateLimiter struct {
	acquired atomic.Int32
	released atomic.Int32
	paused   atomic.Int32
	pauseDur atomic.Int64
}

func (s *stubRateLimiter) Acquire(_ context.Context, _ string) (func(), error) {
	s.acquired.Add(1)
	return func() { s.released.Add(1) }, nil
}

func (s *stubRateLimiter) Pause(_ string, retryAfter time.Duration) {
	s.paused.Add(1)
	s.pauseDur.Store(int64(retryAfter))
}

func TestNewClientReleasesRateLimiterOnCloseAndPausesOn429(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("slow down"))
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rl := &stubRateLimiter{}
	var attemptStatus int

	client := NewClient(ClientConfig{
		Provider:    "testprov",
		PrivacyKind: privacy.KindEmbed,
		RateLimiter: rl,
		Logger:      logger,
		LogPrefix:   "embed",
		OnAttempt: func(_ *http.Request, status int, _ time.Duration, _ error) {
			attemptStatus = status
		},
	})

	resp, err := client.Get(srv.URL + "/v1/embed?api_key=secret-token")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if rl.acquired.Load() != 1 || rl.released.Load() != 0 {
		t.Fatalf("before close: acquired=%d released=%d, want 1/0", rl.acquired.Load(), rl.released.Load())
	}
	_, _ = io.ReadAll(resp.Body)
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Closing twice must release only once.
	_ = resp.Body.Close()
	if rl.released.Load() != 1 {
		t.Fatalf("after double close: released=%d, want 1", rl.released.Load())
	}
	if rl.paused.Load() != 1 || time.Duration(rl.pauseDur.Load()) != 5*time.Second {
		t.Fatalf("paused=%d dur=%v, want 1 / 5s", rl.paused.Load(), time.Duration(rl.pauseDur.Load()))
	}
	if attemptStatus != http.StatusTooManyRequests {
		t.Fatalf("OnAttempt status = %d, want 429", attemptStatus)
	}
	if strings.Contains(logBuf.String(), "secret-token") {
		t.Fatalf("log leaked query parameter: %s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "embed outbound request completed") {
		t.Fatalf("log missing expected prefix message: %s", logBuf.String())
	}
}

func TestNewClientBlocksNonLoopbackRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.com/steal", http.StatusFound)
	}))
	defer srv.Close()

	customNonLoopback := errors.New("custom: non-loopback")
	client := NewClient(ClientConfig{
		Provider:               "testprov",
		PrivacyKind:            privacy.KindLLM,
		AllowNonLoopback:       false,
		NonLoopbackEndpointErr: customNonLoopback,
	})
	_, err := client.Get(srv.URL)
	if !errors.Is(err, customNonLoopback) || !errors.Is(err, ErrNonLoopbackEndpoint) {
		t.Fatalf("redirect err = %v, want ErrNonLoopbackEndpoint", err)
	}
}

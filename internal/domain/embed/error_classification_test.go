package embed

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
)

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "i/o timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

func TestClassifyError_TimeoutOverloadAndCredentials(t *testing.T) {
	if got := ClassifyError(context.DeadlineExceeded); got != model.ErrTransient {
		t.Fatalf("DeadlineExceeded = %q, want %q", got, model.ErrTransient)
	}
	if got := ClassifyError(timeoutNetErr{}); got != model.ErrTransient {
		t.Fatalf("timeoutNetErr = %q, want %q", got, model.ErrTransient)
	}

	var status atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := int(status.Load())
		if code == 504 {
			time.Sleep(80 * time.Millisecond)
		}
		http.Error(w, `{"error":{"message":"err"}}`, code)
	}))
	defer srv.Close()

	emb, err := NewRemote(RemoteConfig{
		Provider: "openai-compatible",
		BaseURL:  srv.URL,
		Model:    ModelConfig{Name: "text-embedding-3-small", Dim: 256},
	})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		code int
		want string
	}{
		{http.StatusServiceUnavailable, model.ErrTransient},
		{http.StatusTooManyRequests, model.ErrTransient},
		{http.StatusGatewayTimeout, model.ErrTransient},
		{http.StatusUnauthorized, model.ErrNeedsUser},
		{http.StatusForbidden, model.ErrNeedsUser},
		{http.StatusBadRequest, model.ErrPermanent},
	}
	for _, tc := range cases {
		status.Store(int32(tc.code))
		_, err := emb.EmbedDocuments(context.Background(), []string{"hello"})
		if err == nil {
			t.Fatalf("HTTP %d unexpectedly succeeded", tc.code)
		}
		if got := ClassifyError(err); got != tc.want {
			t.Fatalf("HTTP %d ClassifyError = %q, want %q (err=%v)", tc.code, got, tc.want, err)
		}
	}

	// Client context timeout -> transient.
	status.Store(http.StatusGatewayTimeout)
	tCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	_, tErr := emb.EmbedDocuments(tCtx, []string{"hello"})
	if !errors.Is(tErr, context.DeadlineExceeded) && ClassifyError(tErr) != model.ErrTransient {
		t.Fatalf("expected transient error on client timeout, got %v (class=%q)", tErr, ClassifyError(tErr))
	}
}

func TestClassifyError_BuiltinEmbedderClosedIsTransient(t *testing.T) {
	if got := ClassifyError(ErrEmbedderClosed); got != model.ErrTransient {
		t.Fatalf("ClassifyError(ErrEmbedderClosed) = %q, want %q", got, model.ErrTransient)
	}
	if got := ClassifyError(errors.Join(ErrEmbedderClosed)); got != model.ErrTransient {
		t.Fatalf("ClassifyError(wrapped ErrEmbedderClosed) = %q, want %q", got, model.ErrTransient)
	}
}

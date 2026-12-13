package retraction

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/domain/privacy"
)

type allowAllAuthorizer struct{}

func (allowAllAuthorizer) Authorize(context.Context, AuthRequest) error { return nil }

func TestChecker_PreservesPrivacyCheckRedirectOnHTTPSDowngrade(t *testing.T) {
	t.Parallel()

	var httpHits atomic.Int32
	plainHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":{"DOI":"10.1000/test"}}`))
	}))
	defer plainHTTP.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plainHTTP.URL+"/downgraded", http.StatusFound)
	}))
	defer tlsSrv.Close()

	disable := false
	chk := NewChecker(Config{
		Privacy:          privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		Authorizer:       allowAllAuthorizer{},
		HTTPClient:       tlsSrv.Client(),
		CrossrefBaseURL:  tlsSrv.URL,
		OpenAlexEnabled:  &disable,
		DisableRateLimit: true,
	})

	res, _ := chk.Check(context.Background(), Input{
		PaperID: "p1",
		DOI:     "10.1000/test",
	})
	if httpHits.Load() != 0 {
		t.Fatalf("retraction.Checker followed HTTPS->HTTP downgrade redirect (hits=%d); privacy.WrapClient CheckRedirect was dropped", httpHits.Load())
	}
	if !res.PrivacyBlocked {
		t.Fatalf("expected PrivacyBlocked=true on HTTPS->HTTP redirect downgrade, got: %+v", res)
	}
}

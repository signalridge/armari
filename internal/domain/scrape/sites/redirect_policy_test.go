package sites

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestSiteRegistry_PreservesPrivacyCheckRedirectOnHTTPSDowngrade(t *testing.T) {
	t.Parallel()

	var httpHits atomic.Int32
	plainHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><title>Downgraded</title></head><body>ok</body></html>`))
	}))
	defer plainHTTP.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plainHTTP.URL+"/downgraded", http.StatusFound)
	}))
	defer tlsSrv.Close()

	reg := NewSiteRegistry(nil, SiteRegistryConfig{
		Privacy:    privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		HTTPClient: tlsSrv.Client(),
	})

	_, err := reg.FetchSite(context.Background(), tlsSrv.URL+"/paper", SiteFetchOptions{
		AuthorizeHop: func(context.Context, *url.URL, bool) error { return nil },
	})
	if err == nil {
		t.Fatal("SiteRegistry.FetchSite followed HTTPS->HTTP downgrade redirect; privacy.WrapClient CheckRedirect was dropped")
	}
	if httpHits.Load() != 0 {
		t.Fatalf("plain HTTP redirect target received %d hits, want 0", httpHits.Load())
	}
}

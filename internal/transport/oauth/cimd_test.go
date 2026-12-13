package oauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/transport/authn"
)

// cimdFixture builds a Server whose CIMD client is the production SSRF-protected
// client (redirects refused, size/time caps) trusting only srv's certificate.
func cimdFixture(t *testing.T, handler http.HandlerFunc, clock *time.Time) (*Server, *httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)

	client := newSSRFProtectedCIMDClient(true)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	client.Timeout = 400 * time.Millisecond

	dir := t.TempDir()
	st, err := device.Open(context.Background(), dir, device.Options{Now: func() time.Time { return *clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.RegisterLibrary(context.Background(), device.RegisterLibraryInput{
		Name: "l", LibraryUUID: "01950000-0000-7000-8000-000000000301",
		DBPath: filepath.Join(dir, "l.sqlite"), AttachmentDir: filepath.Join(dir, "f"), NetworkMode: device.NetworkIdentifiersOnly,
	}); err != nil {
		t.Fatal(err)
	}
	tm, err := authn.NewTokenManager(authn.TokenManagerConfig{Device: st})
	if err != nil {
		t.Fatal(err)
	}
	oa, err := authn.NewOwnerAuthService(authn.OwnerAuthConfig{Device: st, PublicURL: "https://example.com", OwnerCredentialHash: device.HashToken("x"), Now: func() time.Time { return *clock }})
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(Config{Tokens: tm, OwnerAuth: oa, PublicURL: "https://example.com", CIMDHTTPClient: client, AllowLoopbackCIMDForTest: true, Now: func() time.Time { return *clock }})
	if err != nil {
		t.Fatal(err)
	}
	return s, srv, &hits
}

func TestCIMDFetchNegatives(t *testing.T) {
	clock := time.Now()
	doc := func(srvURL string, mutate func(m map[string]any)) string {
		m := map[string]any{"client_id": srvURL + "/c.json", "client_name": "X", "redirect_uris": []string{"http://127.0.0.1:47000/cb"}, "token_endpoint_auth_method": "none"}
		if mutate != nil {
			mutate(m)
		}
		return jsonString(m)
	}
	var srvURL string
	var behaviour atomic.Value
	behaviour.Store("ok")
	s, srv, hits := cimdFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch behaviour.Load().(string) {
		case "redirect":
			http.Redirect(w, r, "/elsewhere.json", http.StatusFound)
		case "huge":
			_, _ = w.Write([]byte(`{"client_id":"` + strings.Repeat("a", maxCIMDBytes+10) + `"}`))
		case "slow":
			time.Sleep(900 * time.Millisecond)
			_, _ = w.Write([]byte(doc(srvURL, nil)))
		case "idmismatch":
			_, _ = w.Write([]byte(doc(srvURL, func(m map[string]any) { m["client_id"] = "https://other.example/c.json" })))
		case "secret":
			_, _ = w.Write([]byte(doc(srvURL, func(m map[string]any) { m["token_endpoint_auth_method"] = "client_secret_basic" })))
		case "noredirects":
			_, _ = w.Write([]byte(doc(srvURL, func(m map[string]any) { m["redirect_uris"] = []string{} })))
		case "badredirect":
			_, _ = w.Write([]byte(doc(srvURL, func(m map[string]any) { m["redirect_uris"] = []string{"javascript:alert(1)"} })))
		case "notjson":
			_, _ = w.Write([]byte(`<html>`))
		case "500":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			_, _ = w.Write([]byte(doc(srvURL, nil)))
		}
	}, &clock)
	srvURL = srv.URL
	id := srvURL + "/c.json"

	for _, mode := range []string{"redirect", "huge", "slow", "idmismatch", "secret", "noredirects", "badredirect", "notjson", "500"} {
		behaviour.Store(mode)
		if rec, err := s.fetchAndCacheCIMD(context.Background(), id); err == nil {
			t.Fatalf("%s: CIMD fetch must fail, got %+v", mode, rec)
		}
	}
	behaviour.Store("ok")
	if _, err := s.fetchAndCacheCIMD(context.Background(), id); err != nil {
		t.Fatalf("valid CIMD document: %v", err)
	}

	// client_id URL shape rules are enforced before any network access.
	hits.Store(0)
	for _, bad := range []string{
		"https://user:pw@127.0.0.1:1/c.json",
		"https://127.0.0.1:1/c.json#frag",
		"https://127.0.0.1:1/a/../c.json",
		"https://127.0.0.1:1/a/./c.json",
		"https://127.0.0.1:1/",
		"http://127.0.0.1:1/c.json",
	} {
		if err := validateCIMDURL(context.Background(), bad, true); err == nil {
			t.Fatalf("validateCIMDURL(%q) accepted a malformed client_id", bad)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("malformed client_id URLs caused %d outbound fetches", hits.Load())
	}
}

func TestCIMDCacheExpiryTriggersRefetch(t *testing.T) {
	clock := time.Now()
	var srvURL string
	s, srv, hits := cimdFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"client_id":%q,"client_name":"C","redirect_uris":["http://127.0.0.1:47000/cb"]}`, srvURL+"/c.json")
	}, &clock)
	srvURL = srv.URL
	id := srvURL + "/c.json"

	fetch := func() {
		t.Helper()
		if _, status, err := s.resolveClient(context.Background(), id, device.NetworkIdentifiersOnly, "203.0.113.9"); err != nil {
			t.Fatalf("resolveClient: %v (status %d)", err, status)
		}
	}
	fetch()
	fetch()
	if hits.Load() != 1 {
		t.Fatalf("cached CIMD client refetched inside TTL: hits=%d", hits.Load())
	}
	clock = clock.Add(DefaultCIMDCacheTTL + time.Second)
	fetch()
	if hits.Load() != 2 {
		t.Fatalf("expired CIMD cache must refetch: hits=%d, want 2", hits.Load())
	}
}

func TestIsDisallowedCIMDIPCoversTransitionRanges(t *testing.T) {
	for _, bad := range []string{
		"127.0.0.1", "10.1.2.3", "192.168.1.1", "169.254.169.254", "100.64.0.1", "::1", "fe80::1", "fd00::1",
		"64:ff9b::a00:1",      // NAT64 -> 10.0.0.1
		"64:ff9b::7f00:1",     // NAT64 -> 127.0.0.1
		"64:ff9b:1::1",        // local-use NAT64
		"2002:c0a8:101::1",    // 6to4 -> 192.168.1.1
		"2001:0:4136:e378::1", // Teredo
		"::ffff:10.0.0.1",     // IPv4-mapped private
	} {
		if !IsDisallowedCIMDIP(netip.MustParseAddr(bad)) {
			t.Errorf("IsDisallowedCIMDIP(%s) = false, want true", bad)
		}
	}
	for _, good := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111", "2001:4860:4860::8888"} {
		if IsDisallowedCIMDIP(netip.MustParseAddr(good)) {
			t.Errorf("IsDisallowedCIMDIP(%s) = true, want false", good)
		}
	}
}

func TestRedirectURIMatches(t *testing.T) {
	reg := []string{"http://127.0.0.1/cb", "https://app.example.com/cb", "http://localhost/x"}
	for uri, want := range map[string]bool{
		"http://127.0.0.1:5000/cb":     true,
		"http://127.0.0.1/cb":          true,
		"http://127.0.0.1:5000/cb/x":   false,
		"https://app.example.com/cb":   true,
		"https://app.example.com:1/cb": false,
		"http://localhost:5000/x":      false,
		"http://[::1]:5000/cb":         false,
	} {
		if got := redirectURIMatches(reg, uri); got != want {
			t.Errorf("redirectURIMatches(%q) = %v, want %v", uri, got, want)
		}
	}
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

package pipeline

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The cloud job's upload and download hosts are named by the service, so a
// hostname can point at a private address. The hardened transport must refuse
// it at dial time (resolve once, validate, dial that address).
func TestCloudBaseTransportRefusesHostnameResolvingToLoopback(t *testing.T) {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, "")
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the request reached a loopback server")
	}))
	defer srv.Close()
	hostURL := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)

	for name, base := range map[string]http.RoundTripper{
		"nil base":      nil,
		"default clone": http.DefaultTransport.(*http.Transport).Clone(),
	} {
		t.Run(name, func(t *testing.T) {
			client := &http.Client{Transport: cloudBaseTransport(base)}
			resp, err := client.Get(hostURL)
			if err == nil {
				resp.Body.Close()
				t.Fatal("a hostname resolving to loopback was reachable")
			}
			if !strings.Contains(err.Error(), "disallowed") && !strings.Contains(err.Error(), "non-public") {
				t.Fatalf("err = %v, want a disallowed-address refusal", err)
			}
		})
	}
}

func TestCloudBaseTransportLeavesOtherRoundTrippersAlone(t *testing.T) {
	rt := roundTripFn(func(*http.Request) (*http.Response, error) { return nil, nil })
	got := cloudBaseTransport(rt)
	if _, ok := got.(roundTripFn); !ok {
		t.Fatalf("got %T, want the injected round tripper back", got)
	}
}

type roundTripFn func(*http.Request) (*http.Response, error)

func (f roundTripFn) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

package discover

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestMCPRoundTripper_DoesNotReattachBearerAfterCrossOriginRedirect(t *testing.T) {
	t.Parallel()

	const secretToken = "ax-secret-bearer-token-999"
	var gotOriginAuth, gotOtherAuth string

	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotOtherAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer otherSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotOriginAuth = r.Header.Get("Authorization")
		http.Redirect(w, r, otherSrv.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer originSrv.Close()

	originURL, err := url.Parse(originSrv.URL)
	if err != nil {
		t.Fatalf("parse origin URL: %v", err)
	}
	_ = originURL

	// Simulate privacy.WrapClient stripping Authorization on cross-origin redirect,
	// while mcpRoundTripper sits as the underlying Transport.
	rt := &mcpRoundTripper{
		base:  http.DefaultTransport,
		token: secretToken,
		rec:   &mcpHTTPRecord{},
	}
	client := &http.Client{
		Transport: rt,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			req.Header.Del("Authorization")
			return nil
		},
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, originSrv.URL+"/mcp", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do: %v", err)
	}
	_ = resp.Body.Close()

	if gotOriginAuth != "Bearer "+secretToken {
		t.Fatalf("origin server Authorization = %q, want Bearer token", gotOriginAuth)
	}
	if gotOtherAuth != "" {
		t.Fatalf("cross-origin redirect leaked Authorization header: %q", gotOtherAuth)
	}
}

func TestCallMCP_RedactsBearerTokenInErrors(t *testing.T) {
	t.Parallel()

	const secretToken = "ax-secret-leak-token-777"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpcReq struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      rpcReq.ID,
			"error": map[string]any{
				"code":    -32603,
				"message": "upstream echoed token " + secretToken,
			},
		})
	}))
	defer srv.Close()

	mgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	sc := newSourceClient("alphaxiv", srv.URL, SourceConfig{
		Enabled:          true,
		DisableRateLimit: true,
		Privacy:          mgr,
		MCPBearer: func(context.Context) (string, error) {
			return secretToken, nil
		},
	})

	_, err := sc.callMCP(context.Background(), "search", privacy.KindScrapeTitle, "test query", map[string]any{"q": "test"})
	if err == nil {
		t.Fatal("expected callMCP to fail on JSON-RPC error")
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Fatalf("callMCP error leaked bearer token: %v", err)
	}
	if inner := errors.Unwrap(err); inner != nil && strings.Contains(inner.Error(), secretToken) {
		t.Fatalf("callMCP wrapped error leaked bearer token: %v", inner)
	}
}

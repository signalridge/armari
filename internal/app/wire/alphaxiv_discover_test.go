package wire_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/discover"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/oauthclient"
	"github.com/signalridge/armari/internal/platform/secret"
)

// newFakeAlphaXivMCP serves a discover_papers tool and counts HTTP requests and
// the Authorization headers it saw.
func newFakeAlphaXivMCP(t *testing.T, hits *atomic.Int32, lastAuth *atomic.Value) *httptest.Server {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "fake-alphaxiv", Version: "0"}, nil)
	server.AddTool(&mcp.Tool{Name: "discover_papers", InputSchema: map[string]any{"type": "object", "additionalProperties": true}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			text := "1. [ID=abc] Fast Inference from Transformers via Speculative Decoding\n   https://www.alphaxiv.org/abs/2211.17192\n   First published: 2022-11-30\n   Abstract: We introduce speculative decoding, an algorithm to sample from autoregressive models faster."
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
		})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		lastAuth.Store(r.Header.Get("Authorization"))
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func alphaXivProviderStatus(resp discover.Response) (model.DiscoverProviderStatus, bool) {
	for _, st := range resp.Providers {
		if st.Source == model.DiscoverSourceAlphaXiv {
			return st, true
		}
	}
	return model.DiscoverProviderStatus{}, false
}

// The alphaXiv source is selectable only while the account is connected: the
// list shows it disabled with a connect prompt, a search without a connection
// is needs_user with no request, and an API key turns it into a working source.
func TestAlphaXivDiscoverNeedsConnection(t *testing.T) {
	ax := newAXServer(t)
	store := memStore()
	c, ctx := newAuthContainer(t, store, ax, device.NetworkIdentifiersAndTitle)
	var hits atomic.Int32
	var lastAuth atomic.Value
	mcpSrv := newFakeAlphaXivMCP(t, &hits, &lastAuth)
	c.AlphaXivResourceURL = mcpSrv.URL + "/mcp/v1"
	approveTestOutbound(t, ctx, c, device.PurposeDiscover, mcpSrv.URL)

	listItem := func() ops.DiscoverSourceInfo {
		t.Helper()
		reg, caller := newTestOpRegistry(t, ctx, c)
		res, err := reg.Invoke(ctx, caller, "discover.list", json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		var out ops.DiscoverListOut
		if err := json.Unmarshal(res.JSON, &out); err != nil {
			t.Fatal(err)
		}
		for _, it := range out.Items {
			if it.Name == model.DiscoverSourceAlphaXiv {
				return it
			}
		}
		t.Fatalf("alphaxiv missing from discover.list: %+v", out.Items)
		return ops.DiscoverSourceInfo{}
	}

	if it := listItem(); it.Enabled || it.Auth != ops.DiscoverAuthNotConnected || it.DisabledReason == "" {
		t.Fatalf("not connected: %+v", it)
	}

	backend := c.NewDiscoverBackend()
	q := discover.Query{Keywords: "speculative decoding", Limit: 5}
	resp, err := backend.Search(ctx, q, []string{model.DiscoverSourceAlphaXiv})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	st, ok := alphaXivProviderStatus(resp)
	if !ok || st.Status != model.ProviderStatusError || st.ErrorClass != model.ErrNeedsUser {
		t.Fatalf("expected needs_user status, got %+v", st)
	}
	if hits.Load() != 0 {
		t.Fatalf("an unconnected source must send no request, got %d", hits.Load())
	}

	if err := store.Set(ctx, secret.SlotAlphaXivAPIKey, "pasted-key"); err != nil {
		t.Fatal(err)
	}
	if it := listItem(); it.Auth != ops.DiscoverAuthConnected || it.AuthMethod != "api_key" {
		t.Fatalf("connected: %+v", it)
	}
	resp, err = backend.Search(ctx, q, []string{model.DiscoverSourceAlphaXiv})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(resp.Results) != 1 || resp.Results[0].ArXivID != "2211.17192" {
		t.Fatalf("results = %+v", resp.Results)
	}
	if got, _ := lastAuth.Load().(string); got != "Bearer pasted-key" {
		t.Fatalf("Authorization = %q", got)
	}
	if st, _ := alphaXivProviderStatus(resp); st.Status != model.ProviderStatusOK {
		t.Fatalf("status = %+v", st)
	}
}

// When alphaXiv answers 401 to the OAuth token, the stored credential is marked
// unusable so the account status turns to "reconnect" instead of "connected".
func TestAlphaXivDiscover401MarksCredentialExpired(t *testing.T) {
	ax := newAXServer(t)
	store := memStore()
	c, ctx := newAuthContainer(t, store, ax, device.NetworkIdentifiersAndTitle)
	rejecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusUnauthorized)
	}))
	t.Cleanup(rejecting.Close)
	c.AlphaXivResourceURL = rejecting.URL + "/mcp/v1"
	approveTestOutbound(t, ctx, c, device.PurposeDiscover, rejecting.URL)
	cred := oauthclient.Credential{ClientID: "cid", AccessToken: "at", RefreshToken: "rt", Expiry: time.Now().Add(time.Hour)}
	if err := store.Set(ctx, secret.SlotAlphaXivOAuth, cred.Encode()); err != nil {
		t.Fatal(err)
	}
	a := c.NewAlphaXivAuth()
	if st := a.Status(ctx); st.Auth != ops.DiscoverAuthConnected {
		t.Fatalf("before: %+v", st)
	}
	resp, err := c.NewDiscoverBackend().Search(ctx, discover.Query{Keywords: "speculative decoding", Limit: 5}, []string{model.DiscoverSourceAlphaXiv})
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := alphaXivProviderStatus(resp); st.ErrorClass != model.ErrNeedsUser {
		t.Fatalf("status = %+v", st)
	}
	if st := a.Status(ctx); st.Auth != ops.DiscoverAuthExpired {
		t.Fatalf("after 401 the status must ask for a reconnect, got %+v", st)
	}
}

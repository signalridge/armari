package ops_test

import (
	"context"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/testkit"
)

type fakeAlphaXivAuth struct {
	status       ops.AlphaXivStatus
	begins       int
	disconnected int
}

func (f *fakeAlphaXivAuth) Status(context.Context) ops.AlphaXivStatus { return f.status }

func (f *fakeAlphaXivAuth) Begin(context.Context) (ops.AlphaXivBegin, error) {
	f.begins++
	return ops.AlphaXivBegin{FlowID: "flow-1", AuthURL: "https://auth.example/authorize?x=1", ExpiresAt: time.UnixMilli(1_700_000_300_000)}, nil
}

func (f *fakeAlphaXivAuth) Wait(_ context.Context, id string) (ops.AlphaXivWait, error) {
	if id != "flow-1" {
		return ops.AlphaXivWait{}, errs.New(errs.CodeNotFound, "unknown flow")
	}
	return ops.AlphaXivWait{State: ops.DiscoverAuthStateConnected}, nil
}

func (f *fakeAlphaXivAuth) Disconnect(context.Context) (ops.AlphaXivDisconnect, error) {
	f.disconnected++
	return ops.AlphaXivDisconnect{Revoked: false, APIKeyKept: true}, nil
}

func newDiscoverAuthRegistry(t *testing.T, auth ops.AlphaXivAuth, shell ops.HostShell) *op.Registry {
	t.Helper()
	seeded := testkit.VisibilityFixture(t)
	reg := op.NewRegistry()
	if err := ops.RegisterDiscover(reg, ops.DiscoverDeps{
		Discover: fakeDiscoverBackend{},
		DB:       seeded.DB,
		Cache:    ops.NewDiscoverCache(1024, time.Minute),
		AlphaXiv: auth,
		Shell:    shell,
	}); err != nil {
		t.Fatal(err)
	}
	return reg
}

func TestDiscoverAuth_ListShowsAlphaXivConnectionState(t *testing.T) {
	auth := &fakeAlphaXivAuth{status: ops.AlphaXivStatus{Auth: ops.DiscoverAuthExpired, Method: "oauth", CanConnect: true}}
	reg := newDiscoverAuthRegistry(t, auth, nil)
	res, err := reg.Invoke(context.Background(), localOwnerCaller(), "discover.list", mustMarshal(t, ops.DiscoverListIn{}))
	if err != nil {
		t.Fatal(err)
	}
	var out ops.DiscoverListOut
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatal(err)
	}
	var ax *ops.DiscoverSourceInfo
	for i := range out.Items {
		if out.Items[i].Name == "alphaxiv" {
			ax = &out.Items[i]
		}
	}
	if ax == nil {
		t.Fatalf("alphaxiv missing from %+v", out.Items)
	}
	if ax.Auth != "expired" || ax.AuthMethod != "oauth" || !ax.CanConnect || ax.QuotaNote == "" || ax.Enabled {
		t.Fatalf("alphaxiv entry %+v", *ax)
	}
}

func TestDiscoverAuth_BeginOpensBrowserAndReturnsNoSecret(t *testing.T) {
	auth := &fakeAlphaXivAuth{}
	shell := &fakeShell{}
	reg := newDiscoverAuthRegistry(t, auth, shell)
	res, err := reg.Invoke(context.Background(), localOwnerOnlineCaller(), "discover-auth.begin", mustMarshal(t, ops.DiscoverAuthBeginIn{Source: "alphaxiv"}))
	if err != nil {
		t.Fatal(err)
	}
	var out ops.DiscoverAuthBeginOut
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatal(err)
	}
	if out.FlowID != "flow-1" || out.AuthURL == "" || !out.Opened || out.ExpiresAt != 1_700_000_300_000 {
		t.Fatalf("out %+v", out)
	}
	if len(shell.opened) != 1 || shell.opened[0] != out.AuthURL {
		t.Fatalf("browser opened %v", shell.opened)
	}

	// A caller that cannot open a browser still gets the URL.
	shell2 := &fakeShell{err: errs.New(errs.CodeUnavailable, "no browser")}
	reg2 := newDiscoverAuthRegistry(t, auth, shell2)
	res, err = reg2.Invoke(context.Background(), localCLICaller(), "discover-auth.begin", mustMarshal(t, ops.DiscoverAuthBeginIn{Source: "alphaxiv"}))
	if err != nil {
		t.Fatal(err)
	}
	var out2 ops.DiscoverAuthBeginOut
	_ = json.Unmarshal(res.JSON, &out2)
	if out2.Opened || out2.AuthURL == "" {
		t.Fatalf("out %+v", out2)
	}
}

func TestDiscoverAuth_WaitAndDisconnect(t *testing.T) {
	auth := &fakeAlphaXivAuth{}
	reg := newDiscoverAuthRegistry(t, auth, nil)
	ctx := context.Background()
	res, err := reg.Invoke(ctx, localOwnerOnlineCaller(), "discover-auth.wait", mustMarshal(t, ops.DiscoverAuthWaitIn{FlowID: "flow-1"}))
	if err != nil {
		t.Fatal(err)
	}
	var w ops.DiscoverAuthWaitOut
	_ = json.Unmarshal(res.JSON, &w)
	if w.State != "connected" {
		t.Fatalf("wait %+v", w)
	}
	if _, err := reg.Invoke(ctx, localOwnerOnlineCaller(), "discover-auth.wait", mustMarshal(t, ops.DiscoverAuthWaitIn{})); err == nil {
		t.Fatal("empty flowId must be rejected")
	}
	res, err = reg.Invoke(ctx, localOwnerCaller(), "discover-auth.disconnect", mustMarshal(t, ops.DiscoverAuthDisconnectIn{Source: "alphaxiv"}))
	if err != nil {
		t.Fatal(err)
	}
	var d ops.DiscoverAuthDisconnectOut
	_ = json.Unmarshal(res.JSON, &d)
	if d.Revoked || !d.APIKeyKept || auth.disconnected != 1 {
		t.Fatalf("disconnect %+v", d)
	}
}

func TestDiscoverAuth_RefusesRemoteMCPAndOtherSources(t *testing.T) {
	auth := &fakeAlphaXivAuth{}
	reg := newDiscoverAuthRegistry(t, auth, nil)
	ctx := context.Background()

	remote := remoteReadCaller()
	remote.Scopes = op.NewScopes(op.ScopeRead, op.ScopeWrite, op.ScopeOnline)
	remote.Transport = op.TransportHTTP
	if _, err := reg.Invoke(ctx, remote, "discover-auth.begin", mustMarshal(t, ops.DiscoverAuthBeginIn{Source: "alphaxiv"})); err == nil {
		t.Fatal("a remote caller must not connect an account")
	}
	mcp := localOwnerOnlineCaller()
	mcp.Transport = op.TransportMCPStdio
	for _, name := range []string{"discover-auth.begin", "discover-auth.wait", "discover-auth.disconnect"} {
		if _, err := reg.Invoke(ctx, mcp, name, mustMarshal(t, map[string]string{"source": "alphaxiv", "flowId": "flow-1"})); err == nil {
			t.Fatalf("%s must be off for MCP", name)
		}
	}
	if _, err := reg.Invoke(ctx, localOwnerOnlineCaller(), "discover-auth.begin", mustMarshal(t, ops.DiscoverAuthBeginIn{Source: "arxiv"})); err == nil {
		t.Fatal("only alphaxiv can be connected")
	}
	if auth.begins != 0 {
		t.Fatalf("flow started %d times by refused calls", auth.begins)
	}
}

func TestDiscoverAuth_NotConfiguredIsUnavailable(t *testing.T) {
	reg := newDiscoverAuthRegistry(t, nil, nil)
	_, err := reg.Invoke(context.Background(), localOwnerOnlineCaller(), "discover-auth.begin", mustMarshal(t, ops.DiscoverAuthBeginIn{Source: "alphaxiv"}))
	if e, ok := errs.As(err); !ok || e.Code != errs.CodeUnavailable {
		t.Fatalf("err = %v", err)
	}
}

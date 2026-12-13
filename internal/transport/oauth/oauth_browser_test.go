//go:build browser

package oauth_test

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/device"
)

// TestBrowserConsentApproveReachesLoopbackCallback drives the real consent page
// in Chromium through the agent-browser CLI and proves the Approve navigation to
// a different origin is not blocked by the page's CSP form-action (H1). Local
// only: go test -tags browser -run TestBrowser ./internal/transport/oauth
// (needs agent-browser and Chrome; WebKit/Firefox are not covered).
func TestBrowserConsentApproveReachesLoopbackCallback(t *testing.T) {
	if _, err := exec.LookPath("agent-browser"); err != nil {
		t.Skip("agent-browser not installed")
	}
	stack := newRemoteTestStack(t, device.NetworkNoUpstream, false, nil)
	ctx := context.Background()

	cbLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan url.Values, 1)
	cb := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case got <- r.URL.Query():
		default:
		}
		_, _ = w.Write([]byte("callback reached"))
	})}
	go func() { _ = cb.Serve(cbLn) }()
	t.Cleanup(func() { _ = cb.Close() })
	redirect := "http://" + cbLn.Addr().String() + "/cb"
	if _, err := stack.oauthSrv.RegisterPreregisteredClient(ctx, "browser-e2e", "Browser E2E", []string{redirect}, ""); err != nil {
		t.Fatal(err)
	}

	_, port, _ := net.SplitHostPort(stack.tlsSrv.Listener.Addr().String())
	session := "armari-oauth-e2e"
	ab := func(args ...string) string {
		t.Helper()
		full := append([]string{"--session", session, "--ignore-https-errors",
			"--args", "--host-resolver-rules=MAP example.com 127.0.0.1"}, args...)
		out, err := exec.CommandContext(ctx, "agent-browser", full...).CombinedOutput()
		if err != nil {
			t.Fatalf("agent-browser %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	t.Cleanup(func() { _ = exec.Command("agent-browser", "--session", session, "close").Run() })

	boot, err := stack.devStore.IssueBootstrapLink(ctx, "e2e", 15*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	// Sign the browser in through the real bootstrap page (token in the query).
	ab("open", stack.publicURL+"/auth/bootstrap?token="+boot.Token)
	ab("wait", "1500")
	ab("click", "#bootstrap-form button")
	ab("wait", "1500")

	authURL := stack.authorizeURLForTest("browser-e2e", redirect, "https://example.com:"+port+"/mcp")
	ab("open", authURL)
	ab("wait", "1000")
	// Optional: ARMARI_CONSENT_SHOTS=<dir> saves a light and a dark screenshot.
	if dir := os.Getenv("ARMARI_CONSENT_SHOTS"); dir != "" {
		for _, scheme := range []string{"light", "dark"} {
			ab("set", "media", scheme)
			ab("wait", "300")
			ab("screenshot", filepath.Join(dir, "consent-"+scheme+".png"))
		}
		ab("set", "media", "light")
	}
	ab("click", "#consent-approve")

	select {
	case q := <-got:
		if q.Get("code") == "" || q.Get("iss") != stack.publicURL || q.Get("state") != "e2e-state" {
			t.Fatalf("callback query = %v", q)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("browser never reached the loopback callback; page:\n%s", ab("snapshot"))
	}
}

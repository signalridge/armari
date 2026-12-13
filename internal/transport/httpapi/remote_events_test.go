package httpapi_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/transport/authn"
	"github.com/signalridge/armari/internal/transport/httpapi"
)

// TestRemoteEventStreamIsBoundToTokenLibrary checks that a token bound to
// library A never receives events published for library B, never sees any
// library tag, and still receives untagged (process-global) events.
func TestRemoteEventStreamIsBoundToTokenLibrary(t *testing.T) {
	stack := newRealTestRemoteAuth(t, "https://armari.example.com", false)
	pat := stack.issuePAT(t, stack.libA.ID, "events-a", device.ScopeRead)

	bus := event.NewBus(event.Options{})
	busA := bus.Scoped(stack.libA.ID)
	busB := bus.Scoped(stack.libB.ID)

	reg := op.NewRegistry()
	certPath, keyPath, certPool := generateSelfSignedCertFiles(t, "armari.example.com")
	srv, err := httpapi.NewRemoteServer(httpapi.RemoteServerConfig{
		Listen: authn.RemoteListenConfig{
			Addr:        "127.0.0.1:0",
			PublicURL:   "https://armari.example.com",
			TLSCertFile: certPath,
			TLSKeyFile:  keyPath,
		},
		API: httpapi.Config{
			Registry:     reg,
			Bus:          bus,
			SSEKeepAlive: -1,
			Remote: &httpapi.RemoteConfig{
				LibraryID:    stack.libA.ID,
				MultiLibrary: true,
				PublicURL:    "https://armari.example.com",
				Tokens:       stack.tokenMgr,
				OwnerAuth:    stack.ownerAuth,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRemoteServer: %v", err)
	}
	srv.Start()
	t.Cleanup(func() { _ = srv.Close(context.Background()) })

	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: certPool, ServerName: "armari.example.com"},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Addr())
		},
	}}

	// Published before the stream opens, so it exercises the replay loop.
	busB.Publish(event.DomainPaper, "b-before")
	busA.Publish(event.DomainPaper, "a-before")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://armari.example.com/api/v1/events?afterEpoch=0&afterSeq=0", nil)
	req.Header.Set("Authorization", "Bearer "+pat)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET events: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events status=%d", resp.StatusCode)
	}

	lines := make(chan string, 64)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()

	// Live events: B's must be dropped, A's and the untagged one delivered.
	go func() {
		time.Sleep(200 * time.Millisecond)
		busB.Publish(event.DomainJob, "b-live")
		busA.Publish(event.DomainPaper, "a-live")
		bus.Publish(event.DomainConfig)
	}()

	var data []string
	deadline := time.After(5 * time.Second)
	for len(data) < 3 {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("stream closed early; data=%v", data)
			}
			if strings.HasPrefix(l, "data:") {
				data = append(data, l)
			}
		case <-deadline:
			t.Fatalf("timed out; data=%v", data)
		}
	}
	// Give any wrongly forwarded event a moment to show up.
	time.Sleep(300 * time.Millisecond)
	for len(lines) > 0 {
		if l := <-lines; strings.HasPrefix(l, "data:") {
			data = append(data, l)
		}
	}

	all := strings.Join(data, "\n")
	if strings.Contains(all, "b-before") || strings.Contains(all, "b-live") || strings.Contains(all, `"domain":"job"`) {
		t.Fatalf("token for A received library B events:\n%s", all)
	}
	if strings.Contains(strings.ToLower(all), "libraryid") || strings.Contains(all, stack.libA.ID) || strings.Contains(all, stack.libB.ID) {
		t.Fatalf("remote event stream exposed a library id:\n%s", all)
	}
	for _, want := range []string{`"domain":"paper"`, `"domain":"config"`} {
		if !strings.Contains(all, want) {
			t.Fatalf("expected an event with domain %s; got:\n%s", want, all)
		}
	}
}

func TestRemoteEventStreamRequiresReadScope(t *testing.T) {
	stack := newRealTestRemoteAuth(t, "https://armari.example.com", false)
	contentOnlyPAT := stack.issuePAT(t, stack.libA.ID, "events-content-only", device.ScopeContent)

	bus := event.NewBus(event.Options{})
	reg := op.NewRegistry()
	certPath, keyPath, certPool := generateSelfSignedCertFiles(t, "armari.example.com")
	srv, err := httpapi.NewRemoteServer(httpapi.RemoteServerConfig{
		Listen: authn.RemoteListenConfig{
			Addr:        "127.0.0.1:0",
			PublicURL:   "https://armari.example.com",
			TLSCertFile: certPath,
			TLSKeyFile:  keyPath,
		},
		API: httpapi.Config{
			Registry:     reg,
			Bus:          bus,
			SSEKeepAlive: -1,
			Remote: &httpapi.RemoteConfig{
				LibraryID:    stack.libA.ID,
				MultiLibrary: true,
				PublicURL:    "https://armari.example.com",
				Tokens:       stack.tokenMgr,
				OwnerAuth:    stack.ownerAuth,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRemoteServer: %v", err)
	}
	srv.Start()
	t.Cleanup(func() { _ = srv.Close(context.Background()) })

	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: certPool, ServerName: "armari.example.com"},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Addr())
		},
	}}

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://armari.example.com/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+contentOnlyPAT)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET events with content-only PAT: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /api/v1/events with content-only PAT status = %d, want 403", resp.StatusCode)
	}
}

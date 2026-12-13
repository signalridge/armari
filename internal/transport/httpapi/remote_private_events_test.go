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

// A remote caller must not learn that a private paper changed: the event
// stream carries nothing for events about private items (M-R-09), even though
// remote events are ID-stripped, while public changes still arrive and the
// generation counters only count what the stream actually delivered.
func TestRemoteEventStreamDropsEventsAboutPrivateItems(t *testing.T) {
	stack := newRealTestRemoteAuth(t, "https://armari.example.com", false)
	pat := stack.issuePAT(t, stack.libA.ID, "events-private", device.ScopeRead)

	bus := event.NewBus(event.Options{})
	busA := bus.Scoped(stack.libA.ID)
	private := map[string]bool{"priv-1": true, "river:9": true, "paper:priv-1": true}
	busA.SetPrivacyClassifier(func(_ event.Domain, ids []string) map[string]bool {
		out := map[string]bool{}
		for _, id := range ids {
			if private[id] {
				out[id] = true
			}
		}
		return out
	})

	certPath, keyPath, certPool := generateSelfSignedCertFiles(t, "armari.example.com")
	srv, err := httpapi.NewRemoteServer(httpapi.RemoteServerConfig{
		Listen: authn.RemoteListenConfig{
			Addr:        "127.0.0.1:0",
			PublicURL:   "https://armari.example.com",
			TLSCertFile: certPath,
			TLSKeyFile:  keyPath,
		},
		API: httpapi.Config{
			Registry:     op.NewRegistry(),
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

	// Replay path: published before the stream opens.
	busA.Publish(event.DomainPaper, "priv-1")
	busA.PublishPrivate(event.DomainPaper)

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

	// Live: only the private-only events first, then a public one as a marker.
	go func() {
		time.Sleep(200 * time.Millisecond)
		busA.Publish(event.DomainPaper, "priv-1")
		busA.PublishAbout(event.DomainJob, []string{"river:9"})
		// Progress, cancel and retry of private work (a Zotero import's job id,
		// a paper-level cancel/retry batch) are job events about private subjects.
		busA.PublishAbout(event.DomainJob, []string{"river:9", "paper:priv-1"})
		busA.PublishAbout(event.DomainJob, []string{"paper:priv-1"})
		busA.PublishPrivate(event.DomainJob)
		busA.Publish(event.DomainPaper, "pub-1")
		busA.Publish(event.DomainPaper, "priv-1", "pub-2")
		busA.PublishAbout(event.DomainJob, []string{"river:5", "paper:pub-1"}) // public job progress
		busA.Publish(event.DomainPaper)                                        // refresh hint
	}()

	var data []string
	deadline := time.After(5 * time.Second)
	for len(data) < 5 { // the fresh snapshot plus four public events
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
	time.Sleep(300 * time.Millisecond)
	for len(lines) > 0 {
		if l := <-lines; strings.HasPrefix(l, "data:") {
			data = append(data, l)
		}
	}

	if len(data) != 5 {
		t.Fatalf("remote saw %d frames, want the snapshot and exactly 4 public events (2 paper, 1 job, 1 hint):\n%s", len(data), strings.Join(data, "\n"))
	}
	all := strings.Join(data, "\n")
	data = data[1:]
	for _, bad := range []string{"priv-1", "river:", "pub-1", "pub-2", `"private"`, `"ids"`} {
		if strings.Contains(all, bad) {
			t.Fatalf("remote event stream leaked %q:\n%s", bad, all)
		}
	}
	// Counters reflect only delivered events, not the bus-wide totals.
	for i, want := range []string{
		`"domain":"paper","generation":{"paper":1,"job":0,"config":0}`,
		`"domain":"paper","generation":{"paper":2,"job":0,"config":0}`,
		`"domain":"job","generation":{"paper":2,"job":1,"config":0}`,
		`"domain":"paper","generation":{"paper":3,"job":1,"config":0}`,
	} {
		if !strings.Contains(data[i], want) {
			t.Fatalf("frame %d = %s, want %s (counters must not leak private activity)", i, data[i], want)
		}
	}
}

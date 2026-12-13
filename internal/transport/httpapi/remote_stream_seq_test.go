package httpapi_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/transport/authn"
	"github.com/signalridge/armari/internal/transport/httpapi"
)

type sseFrame struct {
	id, name string
	env      event.Envelope
	raw      string
}

type remoteStream struct {
	frames chan sseFrame
	cancel context.CancelFunc
	gate   sync.Mutex // held while the test wants the client to stop reading
}

type remoteSeqHarness struct {
	t       *testing.T
	client  *http.Client
	pat     string
	busA    *event.Bus
	busB    *event.Bus
	process *event.Bus
}

func newRemoteSeqHarness(t *testing.T) *remoteSeqHarness {
	t.Helper()
	stack := newRealTestRemoteAuth(t, "https://armari.example.com", false)
	pat := stack.issuePAT(t, stack.libA.ID, "events-seq", device.ScopeRead)
	bus := event.NewBus(event.Options{})
	busA := bus.Scoped(stack.libA.ID)
	busB := bus.Scoped(stack.libB.ID)
	busA.SetPrivacyClassifier(func(_ event.Domain, ids []string) map[string]bool {
		out := map[string]bool{}
		for _, id := range ids {
			if strings.HasPrefix(id, "priv") {
				out[id] = true
			}
		}
		return out
	})
	certPath, keyPath, certPool := generateSelfSignedCertFiles(t, "armari.example.com")
	srv, err := httpapi.NewRemoteServer(httpapi.RemoteServerConfig{
		Listen: authn.RemoteListenConfig{
			Addr: "127.0.0.1:0", PublicURL: "https://armari.example.com",
			TLSCertFile: certPath, TLSKeyFile: keyPath,
		},
		API: httpapi.Config{
			Registry: op.NewRegistry(), Bus: bus, SSEKeepAlive: -1,
			Remote: &httpapi.RemoteConfig{
				LibraryID: stack.libA.ID, MultiLibrary: true, PublicURL: "https://armari.example.com",
				Tokens: stack.tokenMgr, OwnerAuth: stack.ownerAuth,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRemoteServer: %v", err)
	}
	srv.Start()
	t.Cleanup(func() { _ = srv.Close(context.Background()) })
	return &remoteSeqHarness{
		t: t, pat: pat, busA: busA, busB: busB, process: bus,
		client: &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: certPool, ServerName: "armari.example.com"},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", srv.Addr())
			},
		}},
	}
}

func (h *remoteSeqHarness) open(lastEventID string) *remoteStream {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://armari.example.com/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+h.pat)
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		cancel()
		h.t.Fatalf("GET events: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		cancel()
		h.t.Fatalf("events status=%d", resp.StatusCode)
	}
	s := &remoteStream{frames: make(chan sseFrame, 256), cancel: cancel}
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		var f sseFrame
		for sc.Scan() {
			s.gate.Lock()
			s.gate.Unlock() //nolint:staticcheck // a pause point, not a critical section
			l := sc.Text()
			switch {
			case strings.HasPrefix(l, "id: "):
				f.id = strings.TrimPrefix(l, "id: ")
			case strings.HasPrefix(l, "event: "):
				f.name = strings.TrimPrefix(l, "event: ")
			case strings.HasPrefix(l, "data: "):
				f.raw = strings.TrimPrefix(l, "data: ")
				_ = json.Unmarshal([]byte(f.raw), &f.env)
			case l == "":
				if f.raw != "" {
					s.frames <- f
				}
				f = sseFrame{}
			}
		}
		close(s.frames)
	}()
	h.t.Cleanup(cancel)
	return s
}

func (s *remoteStream) next(t *testing.T) sseFrame {
	t.Helper()
	select {
	case f, ok := <-s.frames:
		if !ok {
			t.Fatal("stream closed early")
		}
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a frame")
	}
	return sseFrame{}
}

func (s *remoteStream) pause()  { s.gate.Lock() }
func (s *remoteStream) resume() { s.gate.Unlock() }

func (s *remoteStream) expectQuiet(t *testing.T) {
	t.Helper()
	select {
	case f := <-s.frames:
		t.Fatalf("unexpected frame: %s", f.raw)
	case <-time.After(300 * time.Millisecond):
	}
}

// A remote stream numbers only what it delivers, so interleaved private and
// other-library events never open a gap that would count them (M-R-09).
func TestRemoteStreamSeqIsContiguousAcrossHiddenEvents(t *testing.T) {
	h := newRemoteSeqHarness(t)
	s := h.open("")
	snap := s.next(t)
	if snap.name != "snapshot" || snap.env.Epoch == 0 || snap.env.Seq != 0 {
		t.Fatalf("snapshot = %+v", snap)
	}
	epoch := snap.env.Epoch
	for i := 0; i < 5; i++ {
		h.busA.Publish(event.DomainPaper, "priv-1") // private
		h.busB.Publish(event.DomainPaper, "other")  // another library
		h.busA.PublishPrivate(event.DomainJob)      // local-only tick
		h.busA.PublishAbout(event.DomainJob, []string{"priv-2"})
		h.busA.Publish(event.DomainPaper, "pub-1") // delivered
	}
	for want := uint64(1); want <= 5; want++ {
		f := s.next(t)
		if f.env.Epoch != epoch || f.env.Seq != want {
			t.Fatalf("frame %d = epoch %d seq %d (id %q), want epoch %d seq %d", want, f.env.Epoch, f.env.Seq, f.id, epoch, want)
		}
		if f.env.Generation.Paper != want {
			t.Fatalf("generation = %+v, want paper %d", f.env.Generation, want)
		}
		if f.id != formatID(epoch, want) {
			t.Fatalf("sse id = %q", f.id)
		}
	}
	s.expectQuiet(t)
}

func formatID(epoch, seq uint64) string {
	b, _ := json.Marshal(epoch)
	c, _ := json.Marshal(seq)
	return string(b) + ":" + string(c)
}

// A reconnect never resumes from Last-Event-ID: the server starts a stream with
// a fresh epoch and a snapshot, which the client reads as "resync".
func TestRemoteStreamReconnectStartsNewEpochAndIgnoresLastEventID(t *testing.T) {
	h := newRemoteSeqHarness(t)
	s1 := h.open("")
	snap1 := s1.next(t)
	h.busA.Publish(event.DomainPaper, "pub-1")
	f1 := s1.next(t)
	s1.cancel()

	// Published while disconnected: a cursor replay would deliver (and number)
	// it; a remote reconnect must not.
	h.busA.Publish(event.DomainPaper, "pub-2")
	h.busB.Publish(event.DomainPaper, "other")

	s2 := h.open(f1.id)
	snap2 := s2.next(t)
	if snap2.name != "snapshot" {
		t.Fatalf("reconnect first frame = %q (%s), want snapshot", snap2.name, snap2.raw)
	}
	if snap2.env.Epoch == 0 || snap2.env.Epoch == snap1.env.Epoch || snap2.env.Seq != 0 {
		t.Fatalf("reconnect snapshot %+v must have a new epoch (old %d) and seq 0", snap2.env, snap1.env.Epoch)
	}
	s2.expectQuiet(t)
	h.busA.Publish(event.DomainPaper, "pub-3")
	f := s2.next(t)
	if f.env.Epoch != snap2.env.Epoch || f.env.Seq != 1 {
		t.Fatalf("first live frame = %+v, want seq 1 of the new epoch", f.env)
	}
	// Garbage cursors are ignored too (still 200, still a snapshot).
	s3 := h.open("junk")
	if s3.next(t).name != "snapshot" {
		t.Fatal("garbage Last-Event-ID must not break a remote stream")
	}
}

// When a burst of hidden (private) events overflows the stream's subscription,
// the bus flags the newest envelope as a gap. That envelope is never delivered
// to a remote caller, but the lost-update signal must not vanish with it: the
// stream sends one bare `resync {"gap":true}` with no id (so the client's cursor
// and seq stay contiguous) per run of hidden overflow envelopes.
//
// The overflow is forced deterministically: the client stops reading, a flood
// of visible events fills the socket so the handler blocks in Write, and the
// hidden burst then overflows its subscription while it is stuck.
func TestRemoteStreamSendsBareResyncWhenHiddenEnvelopeOverflows(t *testing.T) {
	h := newRemoteSeqHarness(t)
	s := h.open("")
	if f := s.next(t); f.name != "snapshot" {
		t.Fatalf("first frame = %q", f.name)
	}
	s.pause()
	for i := 0; i < 150000; i++ {
		h.busA.Publish(event.DomainPaper, "pub-1")
	}
	time.Sleep(200 * time.Millisecond) // let the handler reach its blocked write
	for i := 0; i < 300; i++ {
		h.busA.PublishPrivate(event.DomainJob)
	}
	s.resume()

	var resyncs []sseFrame
	deadline := time.After(20 * time.Second)
	quiet := time.NewTimer(time.Hour)
	defer quiet.Stop()
loop:
	for {
		select {
		case f, ok := <-s.frames:
			if !ok {
				t.Fatal("stream closed")
			}
			if f.name == "resync" {
				resyncs = append(resyncs, f)
				quiet.Reset(500 * time.Millisecond)
			}
		case <-quiet.C:
			break loop
		case <-deadline:
			t.Fatalf("timed out; resyncs so far: %d", len(resyncs))
		}
	}
	var bare []sseFrame
	for _, f := range resyncs {
		if f.id == "" {
			bare = append(bare, f)
		}
	}
	if len(bare) != 1 || bare[0].raw != `{"gap":true}` {
		t.Fatalf("bare resync frames = %d (%v), want exactly one {\"gap\":true} with no id", len(bare), bare)
	}
	// The stream stays consistent for the next visible event.
	h.busA.Publish(event.DomainPaper, "pub-2")
	for {
		f := s.next(t)
		if f.name == "paper" && f.env.Resync == false {
			break
		}
	}
}

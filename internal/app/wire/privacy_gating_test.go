package wire_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/scrape"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
)

type countingProbe struct {
	calls atomic.Int32
}

func (p *countingProbe) ProbeHealth(_ context.Context, _ string, _ bool) (bool, string, error) {
	p.calls.Add(1)
	return true, "0.8.0", nil
}

type recordingTransport struct {
	calls atomic.Int32
}

func (r *recordingTransport) RoundTrip(_ *http.Request) (*http.Response, error) {
	r.calls.Add(1)
	return nil, context.Canceled
}

// B3: Switching to offline mode must prevent health probes (manual, startup, or
// periodic) against previously confirmed non-loopback parsing services, while
// still allowing loopback probes when layout_parse is enabled.
func TestB3OfflineStopsConfirmedNonLoopbackProbes(t *testing.T) {
	ctx := context.Background()
	rec := &recordingTransport{}
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Secrets:       newTestSecrets(),
		HTTPTransport: rec,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	// Real HTTP-client probe path in offline mode with confirmed non-loopback GROBID:
	// zero HTTP requests must reach recordingTransport.
	remoteURL := "https://grobid-remote.example.org:8070"
	setTestNetworkMode(t, ctx, c, device.NetworkOffline)
	applyTestConfig(t, ctx, c, map[string]any{
		"services.grobid.enabled": true,
		"services.grobid.url":     remoteURL,
	})
	approveTestOutbound(t, ctx, c, device.PurposeParse, remoteURL)
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices offline: %v", err)
	}
	c.ServiceMgr.ProbeAll(ctx)
	if got := rec.calls.Load(); got != 0 {
		t.Fatalf("offline ServiceMgr.ProbeAll made %d HTTP transport calls, want 0", got)
	}

	// Online mode with a confirmed non-loopback GROBID endpoint + loopback Docling.
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)
	applyTestConfig(t, ctx, c, map[string]any{
		"services.grobid.enabled":  true,
		"services.grobid.url":      remoteURL,
		"services.docling.enabled": true,
		"services.docling.url":     "http://127.0.0.1:5001",
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices online: %v", err)
	}

	grobidProbe := &countingProbe{}
	doclingProbe := &countingProbe{}
	if err := c.ServiceMgr.RegisterProbe(parse.ServiceGROBID, grobidProbe); err != nil {
		t.Fatal(err)
	}
	if err := c.ServiceMgr.RegisterProbe(parse.ServiceDocling, doclingProbe); err != nil {
		t.Fatal(err)
	}

	// Switch to offline mode, keeping outbound approval intact in device.db.
	setTestNetworkMode(t, ctx, c, device.NetworkOffline)
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices offline: %v", err)
	}
	c.ServiceMgr.ProbeAll(ctx)

	if got := grobidProbe.calls.Load(); got != 0 {
		t.Fatalf("offline mode sent %d probes to confirmed non-loopback service, want 0", got)
	}
	if got := doclingProbe.calls.Load(); got == 0 {
		t.Fatalf("offline mode blocked loopback probe when layout_parse is enabled (calls=%d)", got)
	}

	// Disabling layout_parse must also stop loopback probes.
	doclingProbe.calls.Store(0)
	applyTestConfig(t, ctx, c, map[string]any{
		"privacy.layout_parse": false,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}
	c.ServiceMgr.ProbeAll(ctx)
	if got := doclingProbe.calls.Load(); got != 0 {
		t.Fatalf("layout_parse=false still probed loopback service %d times, want 0", got)
	}
}

// B5: Even in online mode, without device outbound approval (PurposeSync),
// visibility checks, Sync, and DownloadAttachment must fail closed with zero remote calls.
func TestB5SyncDisabledBlocksVisibilitySyncAndDownload(t *testing.T) {
	ctx := context.Background()
	var visCalls atomic.Int32
	visSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, `{"private": false}`)
	}))
	defer visSrv.Close()

	rec := &recordingTransport{}
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Secrets:       newTestSecrets(),
		HTTPTransport: rec,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	// Enable online network mode, but leave sync outbound unapproved in device.db.
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}

	eng, err := c.SyncEngine(ctx)
	if err != nil {
		t.Fatalf("SyncEngine: %v", err)
	}

	gitRem, err := eng.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindGit,
		URL:     "https://github.com/example-user/example-repo",
		Branch:  "main",
		Enabled: true,
	}, "")
	if err != nil {
		t.Fatalf("AddRemote git: %v", err)
	}
	if _, err := eng.CheckRemoteVisibility(ctx, gitRem.ID, "", ""); err == nil {
		t.Fatal("CheckRemoteVisibility succeeded without device sync approval, want error")
	}
	if got := rec.calls.Load(); got != 0 {
		t.Fatalf("CheckRemoteVisibility made %d HTTP calls without approval, want 0", got)
	}

	rem, err := eng.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindWebDAV,
		URL:     visSrv.URL + "/dav",
		Branch:  "main",
		Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
	}, "")
	if err != nil {
		t.Fatalf("AddRemote webdav: %v", err)
	}

	if _, err := eng.Sync(ctx, rem.ID); err == nil {
		t.Fatal("WebDAV eng.Sync succeeded without device sync approval, want error")
	}
	if _, err := eng.Sync(ctx, gitRem.ID); err == nil {
		t.Fatal("Git eng.Sync succeeded without device sync approval, want error")
	}
	if got := visCalls.Load(); got != 0 {
		t.Fatalf("remote endpoint received %d requests without device sync approval, want 0", got)
	}

	if err := eng.DownloadAttachment(ctx, rem.ID, "nonexistent-att"); err == nil {
		t.Fatal("DownloadAttachment succeeded without device sync approval, want error")
	}
}

type stubScraper struct {
	name   string
	sends  scrape.QueryKind
	called *atomic.Int32
	patch  scrape.Patch
}

func (s *stubScraper) Name() string            { return s.name }
func (s *stubScraper) Sends() scrape.QueryKind { return s.sends }
func (s *stubScraper) Applies(d scrape.Draft) bool {
	if s.sends == scrape.QueryIdentifier {
		return d.DOI != "" || d.ArXivID != ""
	}
	return d.Title != ""
}
func (s *stubScraper) Scrape(_ context.Context, _ scrape.Draft) (scrape.Patch, error) {
	s.called.Add(1)
	p := s.patch
	p.Source = s.name
	return p, nil
}

// I27: ScrapeIdentifier and ScrapeTitle toggles must work independently.
// When Mode=identifiers_and_title, ScrapeIdentifier=false, ScrapeTitle=true,
// title lookup/reenrich/scrape stage must still run title scrapers and skip
// identifier scrapers.
func TestI27TitleAndIdentifierTogglesIndependent(t *testing.T) {
	ctx := context.Background()
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    newTestSecrets(),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	var idCalls, titleCalls atomic.Int32
	c.ScrapersOverride = func(_ scrape.AllSourcesConfig) []scrape.Scraper {
		return []scrape.Scraper{
			&stubScraper{
				name:   "stub-id",
				sends:  scrape.QueryIdentifier,
				called: &idCalls,
				patch:  scrape.Patch{Title: "Title From Identifier", DOI: "10.1000/test"},
			},
			&stubScraper{
				name:   "stub-title",
				sends:  scrape.QueryTitle,
				called: &titleCalls,
				patch:  scrape.Patch{Title: "Attention Is All You Need", Venue: "NeurIPS"},
			},
		}
	}

	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)
	applyTestConfig(t, ctx, c, map[string]any{
		"privacy.scrape_identifier": false,
		"privacy.scrape_title":      true,
	})
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}

	paper := model.Paper{
		Status: model.StatusDraft,
		Type:   "article",
		Title:  "Attention Is All You Need",
		DOI:    "10.1000/test",
	}
	if err := c.Library.CreatePaper(ctx, &paper); err != nil {
		t.Fatal(err)
	}

	reg := op.NewRegistry()
	if err := c.RegisterOps(ctx, reg, wire.OpsDepsOptions{AppVersion: "1.0.0-test"}); err != nil {
		t.Fatalf("RegisterOps: %v", err)
	}
	owner := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    c.LibraryID,
		Principal:    "owner",
		ClientID:     "i27-test",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}
	candInput, _ := json.Marshal(map[string]any{"selector": map[string]any{"id": paper.ID}})

	// 1. metadata.candidates should run title scraper and skip identifier scraper.
	if _, err := reg.Invoke(ctx, owner, "metadata.candidates", candInput); err != nil {
		t.Fatalf("metadata.candidates (title only): %v", err)
	}
	if idCalls.Load() != 0 {
		t.Fatalf("identifier scraper called %d times when ScrapeIdentifier=false, want 0", idCalls.Load())
	}
	if titleCalls.Load() != 1 {
		t.Fatalf("title scraper called %d times when ScrapeTitle=true, want 1", titleCalls.Load())
	}

	// 2. scrape.run should enqueue a scrape job (not treat as offline).
	scrapeInput, _ := json.Marshal(map[string]any{"scope": map[string]any{"ids": []string{paper.ID}}})
	if _, err := reg.Invoke(ctx, owner, "scrape.run", scrapeInput); err != nil {
		t.Fatalf("scrape.run: %v", err)
	}

	// 3. Scheduler executes the enqueued scrape job using title scraper only.
	idCalls.Store(0)
	titleCalls.Store(0)
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		views, _ := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: paper.ID, Limit: 10})
		done := false
		for _, v := range views {
			j := wire.SchedViewToModel(v)
			if j.Kind == model.JobScrape && j.Status == model.JobDone {
				done = true
			}
			if j.Kind == model.JobScrape && j.Status == model.JobSkipped {
				t.Fatalf("scrape job was skipped unexpectedly: %s", j.Error)
			}
		}
		if done {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if idCalls.Load() != 0 {
		t.Fatalf("scrape stage called identifier scraper %d times when ScrapeIdentifier=false", idCalls.Load())
	}
	if titleCalls.Load() == 0 {
		t.Fatal("scrape stage never called title scraper when ScrapeTitle=true")
	}

	// 4. Identifier-only combination (ScrapeIdentifier=true, ScrapeTitle=false).
	applyTestConfig(t, ctx, c, map[string]any{
		"privacy.scrape_identifier": true,
		"privacy.scrape_title":      false,
	})
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	idCalls.Store(0)
	titleCalls.Store(0)
	if _, err := reg.Invoke(ctx, owner, "metadata.candidates", candInput); err != nil {
		t.Fatalf("metadata.candidates id-only: %v", err)
	}
	if idCalls.Load() != 1 || titleCalls.Load() != 0 {
		t.Fatalf("id-only calls = (id:%d title:%d), want (1, 0)", idCalls.Load(), titleCalls.Load())
	}

	// 5. Both disabled (ScrapeIdentifier=false, ScrapeTitle=false).
	applyTestConfig(t, ctx, c, map[string]any{
		"privacy.scrape_identifier": false,
		"privacy.scrape_title":      false,
	})
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	idCalls.Store(0)
	titleCalls.Store(0)
	resBothOff, err := reg.Invoke(ctx, owner, "metadata.candidates", candInput)
	if err != nil {
		t.Fatalf("metadata.candidates both-off: %v", err)
	}
	var bothOffOut struct {
		BlockedReason string `json:"blockedReason"`
	}
	_ = json.Unmarshal(resBothOff.JSON, &bothOffOut)
	if bothOffOut.BlockedReason == "" || idCalls.Load() != 0 || titleCalls.Load() != 0 {
		t.Fatalf("both-off expected blockedReason with 0 scraper calls, got %s (id:%d title:%d)", string(resBothOff.JSON), idCalls.Load(), titleCalls.Load())
	}
}

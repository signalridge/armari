package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

func openLaneScheduler(t *testing.T, queues map[string]river.QueueConfig) *sched.Scheduler {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := sched.Open(ctx, sched.Config{
		Writer:               db.Writer(),
		Reader:               db.Reader(),
		WithTx:               db.WithTx,
		Queues:               queues,
		FetchPollInterval:    20 * time.Millisecond,
		FetchCooldown:        5 * time.Millisecond,
		JobTimeout:           10 * time.Second,
		RescueStuckJobsAfter: 30 * time.Second,
		SoftStopTimeout:      2 * time.Second,
		RetryBaseBackoff:     20 * time.Millisecond,
		RetryMaxBackoff:      200 * time.Millisecond,
		MaxAttempts:          2,
		CoalesceWindow:       20 * time.Millisecond,
		TestOnly:             true,
	})
	if err != nil {
		t.Fatalf("sched.Open: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Stop(stopCtx)
	})
	return s
}

func waitLane(t *testing.T, timeout time.Duration, desc string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// gate is a worker body that records peak concurrency and blocks until released.
type gate struct {
	mu      sync.Mutex
	running int
	peak    int
	started chan string
	release chan struct{}
	done    atomic.Int32
}

func newGate() *gate {
	return &gate{started: make(chan string, 64), release: make(chan struct{})}
}

func (g *gate) work(name string) {
	g.mu.Lock()
	g.running++
	if g.running > g.peak {
		g.peak = g.running
	}
	g.mu.Unlock()
	g.started <- name
	<-g.release
	g.mu.Lock()
	g.running--
	g.mu.Unlock()
	g.done.Add(1)
}

func (g *gate) Peak() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.peak
}

func TestJobKindsLandOnTheirLane(t *testing.T) {
	want := map[string]string{
		KindIdentify: sched.QueueParse, KindParseBuiltin: sched.QueueParse, KindParseGROBID: sched.QueueParse,
		KindParseLayout: sched.QueueParse, KindChunk: sched.QueueParse,
		KindScrape: sched.QueueNetwork, KindFetchPDF: sched.QueueNetwork, KindSubscriptionRefresh: sched.QueueNetwork,
		KindGraphExpand: sched.QueueGraph,
		KindEmbed:       sched.QueueEmbed, KindExtract: sched.QueueLLM,
		KindCheckFiles: sched.QueueMaintenance, KindTrashPurge: sched.QueueMaintenance, KindRebuildIndex: sched.QueueMaintenance,
		KindRematchRefs: sched.QueueMaintenance, KindReconcile: sched.QueueMaintenance, KindSubscriptionSchedule: sched.QueueMaintenance,
		KindPreprintRecheck: sched.QueueMaintenance, KindRetractionCheck: sched.QueueMaintenance, KindSync: sched.QueueMaintenance, KindImportZotero: sched.QueueImport,
	}
	for kind, queue := range want {
		args, _, err := BuildJobArgs(EnqueueInput{Kind: kind, PaperID: "p1", Payload: []byte(`{"path":"x"}`)})
		if err != nil {
			t.Fatalf("BuildJobArgs(%s): %v", kind, err)
		}
		withOpts, ok := args.(interface{ InsertOpts() river.InsertOpts })
		if !ok {
			t.Fatalf("%s: no InsertOpts", kind)
		}
		if got := withOpts.InsertOpts().Queue; got != queue {
			t.Errorf("%s queue = %q, want %q", kind, got, queue)
		}
		if _, ok := sched.DefaultQueues()[queue]; !ok {
			t.Errorf("%s: lane %q missing from DefaultQueues", kind, queue)
		}
	}
	caps := map[string]int{sched.QueueDefault: 2, sched.QueueNetwork: 3, sched.QueueGraph: 2, sched.QueueImport: 1, sched.QueueParse: 2, sched.QueueParseRemote: 4, sched.QueueEmbed: 1, sched.QueueLLM: 1}
	for q, n := range caps {
		if got := sched.DefaultQueues()[q].MaxWorkers; got != n {
			t.Errorf("cap %s = %d, want %d", q, got, n)
		}
	}
	if len(sched.DefaultQueues()) != len(caps) || len(sched.AllQueues) != len(caps) {
		t.Errorf("queue sets drifted: DefaultQueues=%d AllQueues=%d want %d", len(sched.DefaultQueues()), len(sched.AllQueues), len(caps))
	}
}

func TestScrapeBacklogDoesNotBlockGraphExpand(t *testing.T) {
	ctx := context.Background()
	s := openLaneScheduler(t, sched.DefaultQueues())
	scrape := newGate()
	graphDone := make(chan string, 4)
	if err := sched.Register(s, river.WorkFunc(func(_ context.Context, j *river.Job[ScrapeJobArgs]) error {
		scrape.work(j.Args.PaperID)
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := sched.Register(s, river.WorkFunc(func(_ context.Context, j *river.Job[GraphExpandJobArgs]) error {
		graphDone <- j.Args.PaperID
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(scrape.release) })

	// A backlog of 8 scrapes saturates the 3 network slots with 5 more waiting.
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("s%d", i)
		if _, err := sched.Enqueue(ctx, s, ScrapeJobArgs{PaperID: id}, sched.JobMeta{PaperID: id}, nil); err != nil {
			t.Fatal(err)
		}
	}
	waitLane(t, 5*time.Second, "3 scrapes running", func() bool { return len(scrape.started) == 3 })

	if _, err := sched.Enqueue(ctx, s, GraphExpandJobArgs{PaperID: "g1"}, sched.JobMeta{PaperID: "g1", Priority: sched.PriorityHigh}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-graphDone:
		if id != "g1" {
			t.Fatalf("graph job = %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("graph_expand starved behind the scrape backlog")
	}
}

// A long Zotero import used to take one of the two maintenance slots (and a
// sync the other), starving scheduled maintenance. It owns its own lane now.
func TestLongImportDoesNotHoldMaintenanceSlots(t *testing.T) {
	ctx := context.Background()
	s := openLaneScheduler(t, sched.DefaultQueues())
	imp := newGate()
	maint := newGate()
	if err := sched.Register(s, river.WorkFunc(func(_ context.Context, j *river.Job[ImportZoteroJobArgs]) error {
		imp.work("import")
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := sched.Register(s, river.WorkFunc(func(_ context.Context, j *river.Job[SyncJobArgs]) error {
		maint.work("sync")
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := sched.Register(s, river.WorkFunc(func(_ context.Context, j *river.Job[CheckFilesJobArgs]) error {
		maint.work("check_files")
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(imp.release); close(maint.release) })

	if _, err := sched.Enqueue(ctx, s, ImportZoteroJobArgs{Path: "/x", RunTag: "r1"}, sched.JobMeta{}, nil); err != nil {
		t.Fatal(err)
	}
	waitLane(t, 5*time.Second, "import running", func() bool { return len(imp.started) == 1 })

	// With the import still running, a sync and a scheduled maintenance job
	// must both be able to run at once (cap 2 on the maintenance lane).
	if _, err := sched.Enqueue(ctx, s, SyncJobArgs{}, sched.JobMeta{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.Enqueue(ctx, s, CheckFilesJobArgs{Bucket: "b"}, sched.JobMeta{}, nil); err != nil {
		t.Fatal(err)
	}
	waitLane(t, 5*time.Second, "sync and check_files running next to the import", func() bool { return len(maint.started) == 2 })
}

func TestLaneCapsAreRespected(t *testing.T) {
	ctx := context.Background()
	s := openLaneScheduler(t, sched.DefaultQueues())
	type lane struct {
		name string
		cap  int
		g    *gate
		enq  func(i int) error
	}
	mk := func(name string, cap int, enq func(i int) error) *lane {
		return &lane{name: name, cap: cap, g: newGate(), enq: enq}
	}
	enq := func(name string, args func(i int) river.JobArgs, paper bool) func(int) error {
		return func(i int) error {
			meta := sched.JobMeta{}
			if paper {
				meta.PaperID = fmt.Sprintf("%s-%d", name, i)
			}
			_, err := sched.Enqueue(ctx, s, args(i), meta, nil)
			return err
		}
	}
	lanes := []*lane{
		mk("network", 3, enq("network", func(i int) river.JobArgs { return ScrapeJobArgs{PaperID: fmt.Sprintf("network-%d", i)} }, true)),
		mk("graph", 2, enq("graph", func(i int) river.JobArgs { return GraphExpandJobArgs{PaperID: fmt.Sprintf("graph-%d", i)} }, true)),
		mk("parse", 2, enq("parse", func(i int) river.JobArgs { return IdentifyJobArgs{PaperID: fmt.Sprintf("parse-%d", i)} }, true)),
		mk("embed", 1, enq("embed", func(i int) river.JobArgs { return EmbedJobArgs{PaperID: fmt.Sprintf("embed-%d", i)} }, true)),
		mk("llm", 1, enq("llm", func(i int) river.JobArgs { return ExtractJobArgs{PaperID: fmt.Sprintf("llm-%d", i)} }, true)),
		mk("maintenance", 2, enq("maintenance", func(i int) river.JobArgs { return PreprintRecheckJobArgs{PaperID: fmt.Sprintf("maintenance-%d", i)} }, true)),
	}
	reg := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	reg(sched.Register(s, river.WorkFunc(func(_ context.Context, j *river.Job[ScrapeJobArgs]) error {
		lanes[0].g.work(j.Args.PaperID)
		return nil
	})))
	reg(sched.Register(s, river.WorkFunc(func(_ context.Context, j *river.Job[GraphExpandJobArgs]) error {
		lanes[1].g.work(j.Args.PaperID)
		return nil
	})))
	reg(sched.Register(s, river.WorkFunc(func(_ context.Context, j *river.Job[IdentifyJobArgs]) error {
		lanes[2].g.work(j.Args.PaperID)
		return nil
	})))
	reg(sched.Register(s, river.WorkFunc(func(_ context.Context, j *river.Job[EmbedJobArgs]) error { lanes[3].g.work(j.Args.PaperID); return nil })))
	reg(sched.Register(s, river.WorkFunc(func(_ context.Context, j *river.Job[ExtractJobArgs]) error {
		lanes[4].g.work(j.Args.PaperID)
		return nil
	})))
	reg(sched.Register(s, river.WorkFunc(func(_ context.Context, j *river.Job[PreprintRecheckJobArgs]) error {
		lanes[5].g.work(j.Args.PaperID)
		return nil
	})))
	reg(s.Start(ctx))

	const total = 6
	for _, l := range lanes {
		for i := 0; i < total; i++ {
			if err := l.enq(i); err != nil {
				t.Fatalf("%s enqueue: %v", l.name, err)
			}
		}
	}
	// Every lane fills exactly to its own cap at the same time, regardless of the others.
	for _, l := range lanes {
		l := l
		waitLane(t, 8*time.Second, l.name+" lane filled", func() bool { return len(l.g.started) >= l.cap })
	}
	time.Sleep(200 * time.Millisecond) // give an over-cap start the chance to show itself
	for _, l := range lanes {
		if got := len(l.g.started); got != l.cap {
			t.Errorf("%s: %d jobs running, cap %d", l.name, got, l.cap)
		}
	}
	for _, l := range lanes {
		close(l.g.release)
	}
	for _, l := range lanes {
		l := l
		waitLane(t, 10*time.Second, l.name+" drained", func() bool { return int(l.g.done.Load()) == total })
		if l.g.Peak() > l.cap {
			t.Errorf("%s: peak concurrency %d > cap %d", l.name, l.g.Peak(), l.cap)
		}
	}
}

func TestInteractiveEnqueueJumpsBackgroundBacklogInLane(t *testing.T) {
	ctx := context.Background()
	s := openLaneScheduler(t, map[string]river.QueueConfig{sched.QueueNetwork: {MaxWorkers: 1}})
	g := newGate()
	if err := sched.Register(s, river.WorkFunc(func(_ context.Context, j *river.Job[ScrapeJobArgs]) error {
		g.work(j.Args.PaperID)
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"hold", "bg1", "bg2", "bg3"} {
		if _, err := sched.Enqueue(ctx, s, ScrapeJobArgs{PaperID: id}, sched.JobMeta{PaperID: id}, nil); err != nil {
			t.Fatal(err)
		}
		if id == "hold" {
			if got := <-g.started; got != "hold" {
				t.Fatalf("first = %q", got)
			}
		}
	}
	if _, err := sched.Enqueue(ctx, s, ScrapeJobArgs{PaperID: "user"}, sched.JobMeta{PaperID: "user", Priority: sched.PriorityInteractive}, nil); err != nil {
		t.Fatal(err)
	}
	g.release <- struct{}{} // finish "hold"
	select {
	case got := <-g.started:
		if got != "user" {
			t.Fatalf("next job = %q, want the interactive one", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no job started after release")
	}
	close(g.release)
}

// Rows queued by an older build (graph_expand and maintenance kinds sat in the
// network and parse queues) must still run: workers are per kind, and the old
// queues stay configured.
func TestJobsInLegacyQueuesStillRun(t *testing.T) {
	ctx := context.Background()
	s := openLaneScheduler(t, sched.DefaultQueues())
	ran := make(chan string, 8)
	if err := sched.Register(s, river.WorkFunc(func(_ context.Context, j *river.Job[GraphExpandJobArgs]) error {
		ran <- "graph_expand:" + j.Queue
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := sched.Register(s, river.WorkFunc(func(_ context.Context, j *river.Job[CheckFilesJobArgs]) error {
		ran <- "check_files:" + j.Queue
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.Enqueue(ctx, s, GraphExpandJobArgs{PaperID: "old"}, sched.JobMeta{PaperID: "old"}, &river.InsertOpts{Queue: sched.QueueNetwork}); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.Enqueue(ctx, s, CheckFilesJobArgs{Bucket: "old"}, sched.JobMeta{}, &river.InsertOpts{Queue: sched.QueueParse}); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for len(got) < 2 {
		select {
		case v := <-ran:
			got[v] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("legacy-queue jobs did not run, got %v", got)
		}
	}
	if !got["graph_expand:network"] || !got["check_files:parse"] {
		t.Fatalf("ran = %v", got)
	}
}

type goldenCase struct {
	kind string
	args river.JobArgs
}

func goldenArgs() []goldenCase {
	return []goldenCase{
		{"identify", IdentifyJobArgs{PaperID: "p1", AttachmentID: "a1", AttachmentSHA256: "ab", Filename: "f.pdf", Force: true, RunTag: "r"}},
		{"scrape", ScrapeJobArgs{PaperID: "p1", AttachmentID: "a1", DOI: "10.1/x", ArXivID: "1706.03762", Sources: []string{"crossref"}, Force: true, RunTag: "r"}},
		{"fetch_pdf", FetchPDFJobArgs{PaperID: "p1", ArXivID: "1706.03762", ArXivVersion: "v1", Force: true, RunTag: "r"}},
		{"graph_expand", GraphExpandJobArgs{LibraryID: "l1", PaperID: "p1", Providers: []string{"openalex"}, Direction: "both", MaxRequests: 5, MaxNodes: 6, MaxEdges: 7, Force: true, RunTag: "r"}},
		{"check_files", CheckFilesJobArgs{Bucket: "b"}},
		{"preprint_recheck", PreprintRecheckJobArgs{PaperID: "p1", Force: true}},
		{"sync", SyncJobArgs{}},
		{"rebuild_index", RebuildIndexJobArgs{}},
		{"trash_purge", TrashPurgeJobArgs{}},
		{"import_zotero", ImportZoteroJobArgs{Path: "/z", Private: true, RunTag: "r"}},
	}
}

// River kind strings and args JSON are the on-disk contract with jobs already
// queued in users' databases: moving a kind to another lane must not change
// either. The JSON below pins the args structs as they are on main (no args struct changed with the lane move).
func TestJobKindStringsAndArgsJSONAreStable(t *testing.T) {
	golden := map[string]string{
		"identify":         `{"paperId":"p1","attachmentId":"a1","attachmentSha256":"ab","filename":"f.pdf","force":true,"runTag":"r"}`,
		"scrape":           `{"paperId":"p1","attachmentId":"a1","doi":"10.1/x","arxivId":"1706.03762","sources":["crossref"],"force":true,"runTag":"r"}`,
		"fetch_pdf":        `{"paperId":"p1","arxivId":"1706.03762","arxivVersion":"v1","force":true,"runTag":"r"}`,
		"graph_expand":     `{"libraryId":"l1","paperId":"p1","providers":["openalex"],"direction":"both","maxRequests":5,"maxNodes":6,"maxEdges":7,"force":true,"runTag":"r"}`,
		"check_files":      `{"bucket":"b"}`,
		"preprint_recheck": `{"paperId":"p1","force":true}`,
		"sync":             `{}`,
		"rebuild_index":    `{}`,
		"trash_purge":      `{}`,
		"import_zotero":    `{"path":"/z","includeAnnotations":false,"includeNotes":false,"preserveCitationKeys":false,"private":true,"runTag":"r"}`,
	}
	for _, c := range goldenArgs() {
		if c.args.Kind() != c.kind {
			t.Errorf("kind %T = %q, want %q", c.args, c.args.Kind(), c.kind)
		}
		got, err := json.Marshal(c.args)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != golden[c.kind] {
			t.Errorf("%s args JSON changed:\n got  %s\n want %s", c.kind, got, golden[c.kind])
		}
	}
}

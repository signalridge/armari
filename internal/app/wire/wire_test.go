package wire_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

func TestAnnotationsCRUDAndChunkSync(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()

	var (
		mu         sync.Mutex
		changedIDs []string
	)
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Secrets:    newTestSecrets(),
		Callbacks: wire.EventCallbacks{
			OnPapersChanged: func(ids []string) {
				mu.Lock()
				changedIDs = append(changedIDs, ids...)
				mu.Unlock()
			},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	impItem := mustImportTestFile(t, ctx, c, samplePDF)
	paperID := impItem.PaperID
	attID := impItem.AttachmentID

	reg, caller := newTestOpRegistry(t, ctx, c)
	sub := c.Events.Subscribe(16)
	defer sub.Close()
	ann := invokeTestOp[ops.AnnotationCreateIn, ops.AnnotationView](t, ctx, reg, caller, "annotation.create", ops.AnnotationCreateIn{
		AttachmentID: attID,
		Type:         "highlight",
		Text:         "unique highlight phrase for annotation test",
		Comment:      "important remark",
		Color:        "yellow",
		Page:         1,
		PageLabel:    "1",
		Rects:        []model.Rect{{72, 200, 300, 220}},
	})

	// Annotation text should be searchable in chunk_fts immediately.
	var chunkCount int
	if err := c.DB.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM chunks WHERE attachment_id = ? AND kind = 'annotation'
	`, attID).Scan(&chunkCount); err != nil || chunkCount != 1 {
		t.Fatalf("expected 1 annotation chunk, got %d (err=%v)", chunkCount, err)
	}

	list := invokeTestOp[ops.AnnotationListIn, op.PageResult[ops.AnnotationView]](t, ctx, reg, caller, "annotation.list", ops.AnnotationListIn{
		AttachmentID: attID,
	})
	if len(list.Data) != 1 || list.Data[0].ID != ann.ID {
		t.Fatalf("annotation.list = %+v", list)
	}

	newComment := "updated annotation comment"
	rev := ann.Revision
	updated := invokeTestOp[ops.AnnotationUpdateIn, ops.AnnotationView](t, ctx, reg, caller, "annotation.update", ops.AnnotationUpdateIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &rev},
		ID:        ann.ID,
		Comment:   op.PatchField[string]{Set: true, Value: newComment},
	})
	if updated.Comment != newComment {
		t.Fatalf("annotation.update = %+v", updated)
	}

	md := invokeTestOp[ops.AnnotationExportIn, ops.AnnotationExportOut](t, ctx, reg, caller, "annotation.export", ops.AnnotationExportIn{
		AttachmentID: attID,
	}).Markdown
	if !strings.Contains(md, newComment) {
		t.Fatalf("annotation.export = %q", md)
	}

	_ = invokeTestOp[ops.AnnotationDeleteIn, ops.AnnotationDeleteOut](t, ctx, reg, caller, "annotation.delete", ops.AnnotationDeleteIn{
		ID: ann.ID,
	})
	if err := c.DB.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM chunks WHERE attachment_id = ? AND kind = 'annotation'
	`, attID).Scan(&chunkCount); err != nil || chunkCount != 0 {
		t.Fatalf("expected 0 annotation chunks after delete, got %d (err=%v)", chunkCount, err)
	}

	var gotPaperEvent bool
drain:
	for {
		select {
		case ev := <-sub.C():
			if ev.Domain == event.DomainPaper {
				gotPaperEvent = true
			}
		default:
			break drain
		}
	}
	if !gotPaperEvent {
		t.Fatalf("expected paper change event on bus for paper %s", paperID)
	}
}

func TestOfflineImportPipelineSearchAndMCPStdio(t *testing.T) {
	ctx := testContext(t)

	dataDir := t.TempDir()
	libDir := t.TempDir()

	wake := newJobWakeHook()
	var (
		mu             sync.Mutex
		progressEvents []wire.JobsProgressEvent
	)
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Secrets:    newTestSecrets(),
		Callbacks: wire.EventCallbacks{
			OnJobsProgress: func(ev wire.JobsProgressEvent) {
				mu.Lock()
				progressEvents = append(progressEvents, ev)
				mu.Unlock()
				wake.Callback(ev)
			},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	// Ensure offline mode (default).
	setTestNetworkMode(t, ctx, c, device.NetworkOffline)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatalf("ReconfigureNetwork: %v", err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}

	samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	impItem := mustImportTestFile(t, ctx, c, samplePDF)
	paperID := impItem.PaperID

	// Wait for identify, parse.builtin, and chunk to reach done and scrape to be skipped on the
	// River-backed scheduler. No embedding model is installed, so the chunk stage enqueues no
	// embed job at all (pipelineHost.EnqueueEmbedTx); one that exists must have been skipped.
	// Requiring a skipped embed job instead only held once the 5-minute periodic reconcile
	// created it, which made this test take about five minutes.
	waitUntil(t, ctx, wake.ch, "offline pipeline completion", func() (bool, error) {
		views, err := c.Sched.ListJobs(ctx, sched.ListFilter{PaperID: paperID, Limit: 50})
		if err != nil {
			return false, err
		}
		byKind := make(map[string]string)
		for _, v := range views {
			j := wire.SchedViewToModel(v)
			byKind[j.Kind] = j.Status
		}
		return byKind[model.JobIdentify] == model.JobDone &&
			byKind[model.JobParseBuiltin] == model.JobDone &&
			byKind[model.JobChunk] == model.JobDone &&
			byKind[model.JobScrape] == model.JobSkipped &&
			(byKind[model.JobEmbed] == "" || byKind[model.JobEmbed] == model.JobSkipped), nil
	})

	// Search fulltext via Searcher directly.
	res, err := c.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{
		Query: "pure",
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("SearchPapers: %v", err)
	}
	if len(res.Hits) == 0 || res.Hits[0].PaperID != paperID {
		t.Fatalf("expected SearchPapers hit for %s, got %+v", paperID, res.Hits)
	}

	mu.Lock()
	gotProgress := len(progressEvents) > 0
	mu.Unlock()
	if !gotProgress {
		t.Fatalf("expected jobs.progress events during pipeline execution")
	}
}

func TestServiceSkipAndRequeueOnAvailable(t *testing.T) {
	ctx := testContext(t)

	var (
		srvMu    sync.Mutex
		grobidUp bool
	)
	grobidSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srvMu.Lock()
		up := grobidUp
		srvMu.Unlock()
		if !up {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/api/isalive":
			_, _ = w.Write([]byte("true"))
		case "/api/version":
			_, _ = w.Write([]byte("0.8.0"))
		case "/api/processFulltextDocument":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<TEI xmlns="http://www.tei-c.org/ns/1.0">
  <teiHeader><fileDesc><titleStmt><title>GROBID Parsed Paper</title></titleStmt></fileDesc></teiHeader>
  <text><body><div><head n="1">Introduction</head><p>GROBID extracted paragraph text with sufficient characters for OK status.</p></div></body></text>
</TEI>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer grobidSrv.Close()

	dataDir := t.TempDir()
	libDir := t.TempDir()
	wake := newJobWakeHook()
	var (
		statusMu     sync.Mutex
		statusEvents []wire.ServicesStatusEvent
	)
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Secrets:    newTestSecrets(),
		Callbacks: wire.EventCallbacks{
			OnJobsProgress: wake.Callback,
			OnServicesStatus: func(ev wire.ServicesStatusEvent) {
				statusMu.Lock()
				statusEvents = append(statusEvents, ev)
				statusMu.Unlock()
			},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	applyTestConfig(t, ctx, c, map[string]any{
		"services.grobid.enabled": true,
		"services.grobid.url":     grobidSrv.URL,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices: %v", err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}

	samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	// Import directly via library + files so QueueParse slots are immediately free for parse.grobid.
	paper := model.Paper{Status: model.StatusDraft, Type: "article", Title: "Sample"}
	if err := c.Library.CreatePaper(ctx, &paper); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}
	att := attachTestPDF(t, ctx, c, paper.ID, samplePDF)
	paperID := paper.ID
	attID := att.ID
	sha := att.SHA256

	gRes, err := sched.Enqueue(ctx, c.Sched, pipeline.ParseGROBIDJobArgs{
		PaperID:          paperID,
		AttachmentID:     attID,
		AttachmentSHA256: sha,
		Parser:           "grobid",
	}, sched.JobMeta{
		PaperID:   paperID,
		DocKey:    paperID,
		DedupeKey: sched.DedupeKey(pipeline.KindParseGROBID, attID, sha),
		Priority:  sched.PriorityInteractive,
	}, nil)
	if err != nil {
		t.Fatalf("Enqueue parse.grobid: %v", err)
	}

	// Wait for parse.grobid to become skipped while GROBID is down.
	waitUntil(t, ctx, wake.ch, "parse.grobid skipped", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, gRes.Job.ID)
		if err != nil {
			return false, err
		}
		return wire.SchedViewToModel(v).Status == model.JobSkipped, nil
	})

	// Now bring mock GROBID online and probe services: status callback must requeue parse.grobid.
	srvMu.Lock()
	grobidUp = true
	srvMu.Unlock()
	c.ServiceMgr.ProbeAll(ctx)

	waitUntil(t, ctx, wake.ch, "parse.grobid requeued and done", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, gRes.Job.ID)
		if err != nil {
			return false, err
		}
		return wire.SchedViewToModel(v).Status == model.JobDone, nil
	})

	statusMu.Lock()
	gotEvents := len(statusEvents)
	statusMu.Unlock()
	if gotEvents == 0 {
		t.Fatalf("expected services.status event when GROBID came online")
	}

	// Verify GROBID's parsed_doc won is_current because it has sections.
	var currentParser string
	if err := c.DB.Reader().QueryRowContext(ctx, `
		SELECT parser FROM parsed_docs WHERE attachment_id = ? AND is_current = 1
	`, attID).Scan(&currentParser); err != nil || currentParser != string(parse.ServiceGROBID) {
		t.Fatalf("expected grobid to be current parser, got %q (err=%v)", currentParser, err)
	}
}

// TestCrashRecoverySubprocess verifies spec.md §8.2: killing the runner process
// mid-job leaves the database intact, and restarting recovers the expired lease
// and finishes without duplicate rows.
func TestCrashRecoverySubprocess(t *testing.T) {
	ctx := testContext(t)

	dataDir := t.TempDir()
	libDir := t.TempDir()

	// Seed a library entry + PDF + queued parse.builtin job before spawning subprocess.
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Secrets:    newTestSecrets(),
	})
	if err != nil {
		t.Fatalf("Open(seed): %v", err)
	}
	samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	impItem := mustImportTestFile(t, ctx, c, samplePDF)
	paperID := impItem.PaperID
	attID := impItem.AttachmentID
	_ = c.Close(context.Background())

	// Spawn a helper subprocess that claims a job with a short lease (300ms)
	// and blocks on a slow stage until we SIGKILL it.
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashRecoverySubprocessHelper$")
	cmd.Env = append(os.Environ(),
		"ARMARI_CRASH_HELPER=1",
		"ARMARI_DATA_DIR="+dataDir,
		"ARMARI_LIBRARY_DIR="+libDir,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start: %v", err)
	}

	buf := make([]byte, 64)
	n, err := stdout.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "CLAIMED") {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("helper failed to claim job: n=%d err=%v out=%q", n, err, string(buf[:n]))
	}

	// Force-kill mid-execution!
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("Kill helper: %v", err)
	}
	_ = cmd.Wait()

	// Wait past the 300ms lease expiration, then restart a full Container + Runner.
	time.Sleep(450 * time.Millisecond)

	wake2 := newJobWakeHook()
	c2, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Secrets:    newTestSecrets(),
		Callbacks:  wire.EventCallbacks{OnJobsProgress: wake2.Callback},
	})
	if err != nil {
		t.Fatalf("Open(restart): %v", err)
	}
	defer c2.Close(context.Background())

	if err := c2.StartSched(ctx); err != nil {
		t.Fatalf("StartSched after crash: %v", err)
	}

	waitUntil(t, ctx, wake2.ch, "recovered parse.builtin and chunk", func() (bool, error) {
		views, err := c2.Sched.ListJobs(ctx, sched.ListFilter{PaperID: paperID, Limit: 20})
		if err != nil {
			return false, err
		}
		byKind := make(map[string]string)
		for _, v := range views {
			j := wire.SchedViewToModel(v)
			byKind[j.Kind] = j.Status
		}
		return byKind[model.JobParseBuiltin] == model.JobDone && byKind[model.JobChunk] == model.JobDone, nil
	})

	// Verify zero duplicate parsed_docs or chunks!
	var docCount, chunkCount, ftsCount int
	if err := c2.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM parsed_docs WHERE attachment_id = ?`, attID).Scan(&docCount); err != nil || docCount != 1 {
		t.Fatalf("expected exactly 1 parsed_doc row after recovery, got %d (err=%v)", docCount, err)
	}
	if err := c2.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks WHERE paper_id = ? AND kind = 'text'`, paperID).Scan(&chunkCount); err != nil || chunkCount == 0 {
		t.Fatalf("expected non-zero chunks after recovery, got %d (err=%v)", chunkCount, err)
	}
	if err := c2.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunk_fts WHERE chunk_fts MATCH 'pure'`).Scan(&ftsCount); err != nil || ftsCount == 0 {
		t.Fatalf("expected FTS hit for 'pure', got %d (err=%v)", ftsCount, err)
	}
	// Ensure no duplicate ordinals in chunks.
	var dupOrdinals int
	if err := c2.DB.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM (
			SELECT doc_id, ordinal, COUNT(*) AS cnt
			FROM chunks WHERE doc_id IS NOT NULL
			GROUP BY doc_id, ordinal HAVING cnt > 1
		)
	`).Scan(&dupOrdinals); err != nil || dupOrdinals != 0 {
		t.Fatalf("found %d duplicate chunk ordinals after crash recovery (err=%v)", dupOrdinals, err)
	}
}

type crashBlockingParseWorker struct {
	river.WorkerDefaults[pipeline.ParseBuiltinJobArgs]
}

func (*crashBlockingParseWorker) Work(context.Context, *river.Job[pipeline.ParseBuiltinJobArgs]) error {
	fmt.Println("CLAIMED")
	select {}
}

type crashNoopIdentifyWorker struct {
	river.WorkerDefaults[pipeline.IdentifyJobArgs]
}

func (*crashNoopIdentifyWorker) Work(context.Context, *river.Job[pipeline.IdentifyJobArgs]) error {
	return nil
}

func TestCrashRecoverySubprocessHelper(t *testing.T) {
	if os.Getenv("ARMARI_CRASH_HELPER") != "1" {
		return
	}
	ctx := context.Background()
	dataDir := os.Getenv("ARMARI_DATA_DIR")
	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper open: %v\n", err)
		os.Exit(2)
	}
	defer db.Close()

	s, err := sched.Open(ctx, sched.Config{
		Writer:            db.Writer(),
		Reader:            db.Reader(),
		WithTx:            db.WithTx,
		FetchPollInterval: 10 * time.Millisecond,
		FetchCooldown:     5 * time.Millisecond,
		Queues:            map[string]river.QueueConfig{sched.QueueParse: {MaxWorkers: 1}},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper sched open: %v\n", err)
		os.Exit(2)
	}
	_ = sched.Register(s, &crashNoopIdentifyWorker{})
	_ = sched.Register(s, &crashBlockingParseWorker{})
	if err := s.Start(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "helper sched start: %v\n", err)
		os.Exit(2)
	}
	select {}
}

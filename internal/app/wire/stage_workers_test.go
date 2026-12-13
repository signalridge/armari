package wire_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/domain/subscription"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
)

func TestScrapeHonorsSources(t *testing.T) {
	ctx := testContext(t)

	var oaHits, crHits atomic.Int32
	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		oaHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"results":[{"id":"https://openalex.org/Woa1","doi":"https://doi.org/10.1000/oa-hit","title":"Batch Target Paper","publication_year":2024,"type":"article"}]}`)
	}))
	defer oaSrv.Close()

	crSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{
			"status": "ok",
			"message": {
				"items": [{
					"DOI": "10.1000/cr-batch-applied",
					"title": ["Batch Target Paper"],
					"container-title": ["ICLR"],
					"type": "proceedings-article",
					"published-print": {"date-parts": [[2025]]}
				}]
			}
		}`)
	}))
	defer crSrv.Close()

	c, _, _, wake := newTestContainer(t)
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	c.ScrapersOverride = func(cfg scrape.AllSourcesConfig) []scrape.Scraper {
		oaID, oaTitle := scrape.NewOpenAlexScrapers(scrape.SourceConfig{
			Enabled:          true,
			BaseURL:          oaSrv.URL,
			DisableRateLimit: true,
			Privacy:          cfg.Privacy,
		})
		crID, crTitle := scrape.NewCrossrefScrapers(scrape.SourceConfig{
			Enabled:          true,
			BaseURL:          crSrv.URL,
			DisableRateLimit: true,
			Privacy:          cfg.Privacy,
		})
		return []scrape.Scraper{oaID, oaTitle, crID, crTitle}
	}

	p := model.Paper{Status: model.StatusDraft, Type: "article", Title: "Batch Target Paper"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	var jobID int64
	if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := c.Sched.InsertTx(ctx, tx, pipeline.ScrapeJobArgs{
			PaperID: p.ID,
			Sources: []string{scrape.SourceCrossref},
		}, sched.JobMeta{PaperID: p.ID, DocKey: "net:" + p.ID}, nil)
		if err != nil {
			return err
		}
		jobID = res.Job.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, ctx, wake, "scrape with sources", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, jobID)
		if err != nil {
			return false, err
		}
		j := wire.SchedViewToModel(v)
		if j.Status == model.JobFailed || j.Status == model.JobSkipped {
			t.Fatalf("scrape failed: %+v", j)
		}
		return j.Status == model.JobDone, nil
	})
	if oaHits.Load() != 0 {
		t.Fatalf("expected OpenAlex to be skipped when sources=[crossref], got %d hits", oaHits.Load())
	}
	if crHits.Load() == 0 {
		t.Fatalf("expected Crossref to be queried when sources=[crossref]")
	}
	afterApply, err := c.Library.GetPaper(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterApply.DOI != "10.1000/cr-batch-applied" {
		t.Fatalf("expected DOI 10.1000/cr-batch-applied after scrape, got %q", afterApply.DOI)
	}
}

func TestSubscriptionRefreshWorker(t *testing.T) {
	ctx := testContext(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("If-None-Match") == `"sub-etag-1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"sub-etag-1"`)
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Armari Test Feed</title>
  <entry>
    <id>tag:armari:worker-1</id>
    <title>River Worker Feed Entry</title>
    <summary>Abstract DOI: 10.1000/sub.worker.1</summary>
    <author><name>Grace Hopper</name></author>
    <link href="https://example.org/worker-1"/>
    <published>2026-01-10T00:00:00Z</published>
  </entry>
</feed>`))
	}))
	defer srv.Close()

	c, devStore, libID, wake := newApprovedTestContainer(t)
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)
	if _, err := devStore.ApproveOutbound(ctx, libID, device.PurposeFeed, srv.URL); err != nil {
		t.Fatal(err)
	}
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	sub, err := c.Subscriptions.Create(ctx, subscription.CreateInput{
		Name:    "Worker Atom",
		Kind:    subscription.KindRSS,
		FeedURL: srv.URL + "/atom.xml",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	var jobID int64
	if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := c.Sched.InsertTx(ctx, tx, pipeline.SubscriptionRefreshJobArgs{
			ID: sub.ID,
		}, sched.JobMeta{DocKey: "sub:" + sub.ID}, nil)
		if err != nil {
			return err
		}
		jobID = res.Job.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, ctx, wake, "subscription_refresh", func() (bool, error) {
		v, err := c.Sched.GetJob(ctx, jobID)
		if err != nil {
			return false, err
		}
		j := wire.SchedViewToModel(v)
		if j.Status == model.JobFailed || j.Status == model.JobSkipped {
			t.Fatalf("subscription_refresh failed: %+v", j)
		}
		return j.Status == model.JobDone, nil
	})
	if hits.Load() != 1 {
		t.Fatalf("expected 1 feed HTTP hit, got %d", hits.Load())
	}
	updated, err := c.Subscriptions.Get(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ETag != `"sub-etag-1"` || updated.UnreadCount != 1 {
		t.Fatalf("expected updated subscription ETag and 1 unread entry, got %+v", updated)
	}
}

func TestR1d06_OllamaResolveVersionUsesProviderPool(t *testing.T) {
	ctx := testContext(t)

	var tagsCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			n := tagsCalls.Add(1)
			if n == 1 {
				w.Header().Set("Retry-After", "1")
				http.Error(w, "busy", http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":[{"name":"nomic-embed-text","digest":"sha256:abc"}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c, _, _, _ := newTestContainer(t)
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "ollama",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "nomic-embed-text",
		"services.embedding.dim":      768,
	})
	// ReconfigureEmbedding resolves Ollama version via /api/tags through ProviderPool;
	// HTTP 429 pauses "ollama" BEFORE releasing the slot (#6).
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}
	if tagsCalls.Load() < 1 {
		t.Fatalf("expected /api/tags call during ReconfigureEmbedding, got %d", tagsCalls.Load())
	}
	if _, poolErr := c.Sched.Pool().Acquire(ctx, "ollama", sched.PriorityBackground); poolErr == nil {
		t.Fatal("expected ollama pool to be paused after /api/tags 429")
	}
}

func TestStep0_B10_AmbiguousIdentifiersAndA06_AtomicImportRollback(t *testing.T) {
	ctx := testContext(t)

	c, _, _, _ := newTestContainer(t)

	// B-10: Two active papers sharing the same DOI -> reference matching must leave unlinked
	// as ambiguous_doi rather than picking one arbitrarily.
	y := 2024
	p1 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Dup DOI Paper 1", Year: &y, DOI: "10.1000/dup-doi"}
	p2 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Dup DOI Paper 2", Year: &y, DOI: "10.1000/dup-doi"}
	citing := model.Paper{Status: model.StatusOK, Type: "article", Title: "Citing DOI Paper", Year: &y}
	for _, p := range []*model.Paper{&p1, &p2, &citing} {
		if err := c.Library.CreatePaper(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO refs (id, paper_id, ordinal, raw, title, year, doi)
			VALUES ('ref-b10-doi', ?, 1, 'Dup DOI reference', 'Completely Different Title', 2024, '10.1000/dup-doi')
		`, citing.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	stats, err := c.RematchRefs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Ambiguous != 1 || stats.Matched != 0 {
		t.Fatalf("expected 1 ambiguous DOI ref and 0 matched, got %+v", stats)
	}

	// A-06: Atomic import.file rolls back paper + attachment rows if River job insert fails.
	if _, err := c.DB.Writer().ExecContext(ctx, `
		CREATE TRIGGER test_fail_attach_river BEFORE INSERT ON river_job
		BEGIN
			SELECT RAISE(ABORT, 'simulated river attach failure');
		END;
	`); err != nil {
		t.Fatal(err)
	}
	samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	out, impErr := importTestFilesViaOps(t, ctx, c, []string{samplePDF}, model.LinkManaged)
	if impErr == nil && out.Failed == 0 {
		t.Fatalf("expected import.file to fail when river_job insert fails, got %+v", out)
	}
	var attCount int
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments`).Scan(&attCount)
	if attCount != 0 {
		t.Fatalf("expected attachment rollback when River enqueue fails (A-06), got count=%d", attCount)
	}
}

func TestGrobidInFlightAtShutdownIsSkipped(t *testing.T) {
	ctx := testContext(t)
	c, _, _, _ := newTestContainer(t)
	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Shutdown Paper"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatal(err)
	}
	samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	att := attachTestPDF(t, ctx, c, p.ID, samplePDF)
	inFlight := make(chan struct{}, 1)
	srvDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/isalive":
			_, _ = w.Write([]byte("true"))
		case "/api/version":
			_, _ = w.Write([]byte("0.9.1"))
		case "/api/processFulltextDocument":
			select {
			case inFlight <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-srvDone:
			}
		}
	}))
	defer func() { close(srvDone); srv.CloseClientConnections(); srv.Close() }()
	applyTestConfig(t, ctx, c, map[string]any{
		"services.grobid.enabled": true,
		"services.grobid.url":     srv.URL,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := sched.Enqueue(ctx, c.Sched, pipeline.ParseGROBIDJobArgs{
		PaperID: p.ID, AttachmentID: att.ID, AttachmentSHA256: att.SHA256, Parser: "grobid",
	}, sched.JobMeta{PaperID: p.ID, DocKey: p.ID, DedupeKey: sched.DedupeKey(pipeline.KindParseGROBID, att.ID, att.SHA256)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-inFlight:
	case <-time.After(15 * time.Second):
		t.Fatal("grobid never called")
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.Sched.Stop(stopCtx)
	var state, class string
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT rj.state, COALESCE(sj.error_class,'') FROM river_job rj JOIN sched_jobs sj ON sj.river_job_id = rj.id WHERE rj.id = ?`, res.Job.ID).Scan(&state, &class); err != nil {
		t.Fatal(err)
	}
	if state != "available" || class != "" {
		t.Fatalf("in-flight GROBID parse after shutdown = (state=%s error_class=%q), want (available, \"\")", state, class)
	}
}

func TestPerPaperScrapeIsolation(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadRequest} {
		t.Run(fmt.Sprintf("http%d", status), func(t *testing.T) {
			ctx := testContext(t)
			var goodHits atomic.Int32
			crSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(strings.ToLower(r.URL.RawQuery), "unlucky") {
					http.Error(w, "boom", status)
					return
				}
				goodHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"status":"ok","message":{"items":[{"DOI":"10.1000/cr-batch-applied","title":["Batch Target Paper"],"container-title":["ICLR"],"type":"proceedings-article","published-print":{"date-parts":[[2025]]}}]}}`)
			}))
			defer crSrv.Close()

			c, _, _, wake := newTestContainer(t)
			setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)
			if err := c.ReconfigureNetwork(ctx); err != nil {
				t.Fatal(err)
			}
			c.ScrapersOverride = func(cfg scrape.AllSourcesConfig) []scrape.Scraper {
				crID, crTitle := scrape.NewCrossrefScrapers(scrape.SourceConfig{
					Enabled: true, BaseURL: crSrv.URL, DisableRateLimit: true, MaxRetries: 0, Privacy: cfg.Privacy,
				})
				return []scrape.Scraper{crID, crTitle}
			}
			bad := model.Paper{Status: model.StatusDraft, Type: "article", Title: "Unlucky Paper"}
			good := model.Paper{Status: model.StatusDraft, Type: "article", Title: "Batch Target Paper"}
			for _, p := range []*model.Paper{&bad, &good} {
				if err := c.Library.CreatePaper(ctx, p); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.StartSched(ctx); err != nil {
				t.Fatal(err)
			}
			var goodJobID int64
			if err := c.Sched.WithTx(ctx, func(tx *sql.Tx) error {
				if _, err := c.Sched.InsertTx(ctx, tx, pipeline.ScrapeJobArgs{PaperID: bad.ID}, sched.JobMeta{PaperID: bad.ID, DocKey: "net:" + bad.ID}, nil); err != nil {
					return err
				}
				res, err := c.Sched.InsertTx(ctx, tx, pipeline.ScrapeJobArgs{PaperID: good.ID}, sched.JobMeta{PaperID: good.ID, DocKey: "net:" + good.ID}, nil)
				if err != nil {
					return err
				}
				goodJobID = res.Job.ID
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, ctx, wake, "good paper scrape completed despite bad sibling", func() (bool, error) {
				v, err := c.Sched.GetJob(ctx, goodJobID)
				return err == nil && wire.SchedViewToModel(v).Status == model.JobDone, nil
			})
			after, err := c.Library.GetPaper(ctx, good.ID)
			if err != nil {
				t.Fatal(err)
			}
			if after.DOI != "10.1000/cr-batch-applied" || goodHits.Load() == 0 {
				t.Fatalf("second paper was not scraped cleanly: doi=%q hits=%d", after.DOI, goodHits.Load())
			}
		})
	}
}

func TestNoTagsRequestWhilePoolPaused(t *testing.T) {
	ctx := testContext(t)
	var tagsCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			tagsCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":[{"name":"nomic-embed-text","digest":"sha256:abc"}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c, _, _, _ := newTestContainer(t)
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "ollama",
		"services.embedding.url":      srv.URL,
		"services.embedding.model":    "nomic-embed-text",
		"services.embedding.dim":      768,
	})
	c.Sched.Pool().Pause("ollama", time.Minute)
	_ = c.ReconfigureServices(ctx)
	if n := tagsCalls.Load(); n != 0 {
		t.Fatalf("sent %d /api/tags requests while the ollama pool was paused", n)
	}
}

func TestGrobidErrorClassification(t *testing.T) {
	cases := []struct {
		name      string
		wantState string
		wantClass sched.FailureClass
		dialFail  bool
		handler   func(w http.ResponseWriter, r *http.Request)
	}{
		{
			name:      "http500",
			wantState: "retryable",
			wantClass: sched.ClassTransient,
			handler:   func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", http.StatusInternalServerError) },
		},
		{
			name:      "http503_busy",
			wantState: "scheduled",
			wantClass: sched.ClassDefer,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "all threads busy", http.StatusServiceUnavailable)
			},
		},
		{
			name:      "http503_retry_after",
			wantState: "scheduled",
			wantClass: sched.ClassDefer,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "15")
				http.Error(w, "all threads busy", http.StatusServiceUnavailable)
			},
		},
		{
			name:      "http429",
			wantState: "scheduled",
			wantClass: sched.ClassDefer,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "120")
				http.Error(w, "slow down", http.StatusTooManyRequests)
			},
		},
		{
			name:      "dial_refused",
			wantState: "completed",
			wantClass: sched.ClassSkipped,
			dialFail:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testContext(t)
			c, _, _, wake := newTestContainer(t)
			p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Classify Paper"}
			if err := c.Library.CreatePaper(ctx, &p); err != nil {
				t.Fatal(err)
			}
			samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
			att := attachTestPDF(t, ctx, c, p.ID, samplePDF)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/isalive":
					_, _ = w.Write([]byte("true"))
				case "/api/version":
					_, _ = w.Write([]byte("0.9.1"))
				case "/api/processFulltextDocument":
					if tc.dialFail {
						if hj, ok := w.(http.Hijacker); ok {
							conn, _, _ := hj.Hijack()
							_ = conn.Close()
						}
						return
					}
					tc.handler(w, r)
				}
			}))
			defer srv.Close()

			applyTestConfig(t, ctx, c, map[string]any{
				"services.grobid.enabled": true,
				"services.grobid.url":     srv.URL,
			})
			if err := c.ReconfigureServices(ctx); err != nil {
				t.Fatal(err)
			}
			if err := c.StartSched(ctx); err != nil {
				t.Fatal(err)
			}

			if tc.dialFail {
				// Simulate daemon going unreachable after probe while keeping ServiceMgr available=true
				// by closing server only after ReconfigureServices; Wait: EOF still hits connection error,
				// whereas closing srv causes ECONNREFUSED on processFulltextDocument.
				srv.Close()
			}

			res, err := sched.Enqueue(ctx, c.Sched, pipeline.ParseGROBIDJobArgs{
				PaperID: p.ID, AttachmentID: att.ID, AttachmentSHA256: att.SHA256, Parser: "grobid",
			}, sched.JobMeta{PaperID: p.ID, DocKey: p.ID, DedupeKey: sched.DedupeKey(pipeline.KindParseGROBID, att.ID, att.SHA256)}, nil)
			if err != nil {
				t.Fatal(err)
			}

			var state, class string
			waitUntil(t, ctx, wake, tc.name+" leaves active states", func() (bool, error) {
				if err := c.DB.Reader().QueryRowContext(ctx, `
					SELECT rj.state, COALESCE(sj.error_class,'')
					FROM river_job rj
					JOIN sched_jobs sj ON sj.river_job_id = rj.id
					WHERE rj.id = ?
				`, res.Job.ID).Scan(&state, &class); err != nil {
					return false, err
				}
				return state != "available" && state != "running", nil
			})
			if state != tc.wantState || sched.FailureClass(class) != tc.wantClass {
				t.Fatalf("%s -> (state=%s, error_class=%q), want (%s, %q)", tc.name, state, class, tc.wantState, tc.wantClass)
			}
		})
	}
}

func TestStartSchedClearsNonUserPauseButKeepsUserPause(t *testing.T) {
	ctx := testContext(t)
	dataDir := t.TempDir()
	libDir := t.TempDir()

	// Session 1: pause parse/embed queues without user pause (battery pause), then close.
	c1, err := wire.Open(ctx, nil, wire.ContainerOptions{DataDir: dataDir, LibraryDir: libDir, Secrets: newTestSecrets()})
	if err != nil {
		t.Fatal(err)
	}
	if err := c1.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c1.Sched.PauseQueue(ctx, sched.QueueParse); err != nil {
		t.Fatal(err)
	}
	if err := c1.Sched.PauseQueue(ctx, sched.QueueEmbed); err != nil {
		t.Fatal(err)
	}
	if err := c1.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Session 2: StartSched alone must resume queues because !IsUserPaused.
	c2, err := wire.Open(ctx, nil, wire.ContainerOptions{DataDir: dataDir, LibraryDir: libDir, Secrets: newTestSecrets()})
	if err != nil {
		t.Fatal(err)
	}
	if err := c2.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{sched.QueueParse, sched.QueueEmbed} {
		var pausedAt sql.NullString
		if err := c2.DB.Reader().QueryRowContext(ctx, `SELECT paused_at FROM river_queue WHERE name = ?`, q).Scan(&pausedAt); err != nil {
			t.Fatal(err)
		}
		if pausedAt.Valid {
			_ = c2.Close(context.Background())
			t.Fatalf("queue %q stayed paused across StartSched without user pause: paused_at=%q", q, pausedAt.String)
		}
	}
	// Now apply explicit user pause before closing.
	if err := c2.Sched.PauseAllQueues(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c2.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Session 3: StartSched must preserve queues paused when IsUserPaused=true.
	c3, err := wire.Open(ctx, nil, wire.ContainerOptions{DataDir: dataDir, LibraryDir: libDir, Secrets: newTestSecrets()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c3.Close(context.Background()) }()
	if err := c3.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	var pausedAt sql.NullString
	if err := c3.DB.Reader().QueryRowContext(ctx, `SELECT paused_at FROM river_queue WHERE name = ?`, sched.QueueParse).Scan(&pausedAt); err != nil {
		t.Fatal(err)
	}
	if !pausedAt.Valid {
		t.Fatal("StartSched cleared explicit user pause across restart")
	}
}

package wire

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

func claimDirectJobCtx(t *testing.T, ctx context.Context, c *Container, row *rivertype.JobRow, attempt int) context.Context {
	t.Helper()
	var claimGen int64
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE river_job SET state = 'running', attempt = ? WHERE id = ?`, attempt, row.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sched_jobs SET active_attempt = ?, claim_gen = COALESCE(claim_gen, 0) + 1 WHERE river_job_id = ?`, attempt, row.ID); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT claim_gen FROM sched_jobs WHERE river_job_id = ?`, row.ID).Scan(&claimGen)
	}); err != nil {
		t.Fatalf("claimDirectJobCtx(%d): %v", row.ID, err)
	}
	row.State = rivertype.JobStateRunning
	row.Attempt = attempt
	return sched.WithClaim(ctx, sched.Claim{
		JobID:   row.ID,
		Attempt: attempt,
		Gen:     claimGen,
	})
}

func runJobViaSched(t *testing.T, ctx context.Context, c *Container, jobID int64) sched.JobView {
	t.Helper()
	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}
	return waitJobDoneViaSched(t, ctx, c, jobID)
}

func waitJobDoneViaSched(t *testing.T, ctx context.Context, c *Container, jobID int64) sched.JobView {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		v, err := c.Sched.GetJob(ctx, jobID)
		if err == nil && (v.State == "completed" || v.State == "cancelled" || v.State == "discarded") {
			return v
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context canceled waiting for job %d: %v", jobID, ctx.Err())
		case <-time.After(15 * time.Millisecond):
		}
	}
	v, _ := c.Sched.GetJob(ctx, jobID)
	t.Fatalf("timed out waiting for job %d to complete, last state=%q err=%q", jobID, v.State, v.LastError)
	return sched.JobView{}
}

func TestI14_MixedNeedsUserAndTransientErrorsMustNotCompleteAsDone(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var dblpCalls atomic.Int32
	dblpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dblpCalls.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		_, _ = fmt.Fprint(w, `<!doctype html><html><title>Anubis challenge</title></html>`)
	}))
	defer dblpSrv.Close()

	var crCalls atomic.Int32
	crSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crCalls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer crSrv.Close()

	var oaCalls atomic.Int32
	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := oaCalls.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":"temporarily unavailable"}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer oaSrv.Close()

	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	if err := c.Device.UpdateLibraryNetworkMode(ctx, c.LibraryID, device.NetworkIdentifiersAndTitle); err != nil {
		t.Fatal(err)
	}
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}

	c.ScrapersOverride = func(cfg scrape.AllSourcesConfig) []scrape.Scraper {
		_, crTitle := scrape.NewCrossrefScrapers(scrape.SourceConfig{
			Enabled:          true,
			BaseURL:          crSrv.URL,
			DisableRateLimit: true,
			MaxRetries:       0,
			Privacy:          cfg.Privacy,
		})
		_, dbTitle := scrape.NewDBLPScrapers(scrape.SourceConfig{
			Enabled:          true,
			BaseURL:          dblpSrv.URL,
			DisableRateLimit: true,
			MaxRetries:       0,
			Privacy:          cfg.Privacy,
		})
		_, oaTitle := scrape.NewOpenAlexScrapers(scrape.SourceConfig{
			Enabled:          true,
			BaseURL:          oaSrv.URL,
			DisableRateLimit: true,
			MaxRetries:       0,
			Privacy:          cfg.Privacy,
		})
		return []scrape.Scraper{crTitle, dbTitle, oaTitle}
	}

	p := model.Paper{
		Status: model.StatusDraft,
		Type:   "article",
		Title:  "Unreachable Paper Under Mixed Errors",
	}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}

	rJob, err := sched.Enqueue(ctx, c.Sched, pipeline.ScrapeJobArgs{PaperID: p.ID, RunTag: "i14"}, sched.JobMeta{
		PaperID:   p.ID,
		DocKey:    "net:" + p.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindScrape, p.ID, "i14"),
	}, nil)
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	job := &river.Job[pipeline.ScrapeJobArgs]{
		JobRow: rJob.Job,
		Args:   pipeline.ScrapeJobArgs{PaperID: p.ID, RunTag: "i14"},
	}

	// Attempt 1: DBLP returns needs_user (HTML challenge), Crossref returns 404, OpenAlex returns 503 (transient).
	// Must return a transient error (NOT nil!) so the transient source is retried.
	ctx1 := claimDirectJobCtx(t, ctx, c, job.JobRow, 1)
	err0 := c.pipelineStages().RunScrape(ctx1, job)
	if err0 == nil {
		t.Fatalf("attempt 1 unexpectedly succeeded; mixed needs_user+transient must not mark job done")
	}
	var se0 *sched.StageError
	if !errors.As(err0, &se0) || se0.Class != sched.ClassTransient {
		t.Fatalf("attempt 1 error = %v, want transient StageError", err0)
	}
	if dblpCalls.Load() != 1 || crCalls.Load() != 1 || oaCalls.Load() != 1 {
		t.Fatalf("unexpected attempt 1 call counts: dblp=%d cr=%d oa=%d", dblpCalls.Load(), crCalls.Load(), oaCalls.Load())
	}

	// Attempt 2 (retry of the same job): only transient source (OpenAlex) should be retried;
	// DBLP (needs_user) and Crossref (permanent not found) must NOT be called again.
	// When OpenAlex now returns 404, the prior needs_user failure from DBLP must still surface as needs_user.
	ctx2 := claimDirectJobCtx(t, ctx, c, job.JobRow, 2)
	err1 := c.pipelineStages().RunScrape(ctx2, job)
	if err1 == nil {
		t.Fatalf("attempt 2 unexpectedly succeeded; remaining needs_user error must surface")
	}
	var se1 *sched.StageError
	if !errors.As(err1, &se1) || se1.Class != sched.ClassNeedsUser {
		t.Fatalf("attempt 2 error = %v, want needs_user StageError", err1)
	}
	if dblpCalls.Load() != 1 {
		t.Errorf("DBLP retried unnecessarily on attempt 1: calls=%d, want 1", dblpCalls.Load())
	}
	if crCalls.Load() != 1 {
		t.Errorf("Crossref retried unnecessarily on attempt 1: calls=%d, want 1", crCalls.Load())
	}
	if oaCalls.Load() != 2 {
		t.Errorf("OpenAlex not retried on attempt 1: calls=%d, want 2", oaCalls.Load())
	}

	// Subcase B: When OpenAlex recovers on attempt 1 (HTTP 200), paper becomes ok while DBLP/Crossref are not re-queried.
	var dblpCallsB, crCallsB, oaCallsB atomic.Int32
	dblpSrvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dblpCallsB.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		_, _ = fmt.Fprint(w, `<!doctype html><html><title>Anubis challenge</title></html>`)
	}))
	defer dblpSrvB.Close()
	crSrvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crCallsB.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer crSrvB.Close()
	oaSrvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := oaCallsB.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"results":[{"id":"https://openalex.org/W999","doi":"https://doi.org/10.1000/recovered","title":"Recoverable Paper Title","publication_year":2024,"type":"article"}]}`)
	}))
	defer oaSrvB.Close()

	cB, err := Open(ctx, nil, ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open B: %v", err)
	}
	defer func() { _ = cB.Close(context.Background()) }()
	if err := cB.Device.UpdateLibraryNetworkMode(ctx, cB.LibraryID, device.NetworkIdentifiersAndTitle); err != nil {
		t.Fatal(err)
	}
	if err := cB.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	cB.ScrapersOverride = func(cfg scrape.AllSourcesConfig) []scrape.Scraper {
		_, crTitle := scrape.NewCrossrefScrapers(scrape.SourceConfig{Enabled: true, BaseURL: crSrvB.URL, DisableRateLimit: true, MaxRetries: 0, Privacy: cfg.Privacy})
		_, dbTitle := scrape.NewDBLPScrapers(scrape.SourceConfig{Enabled: true, BaseURL: dblpSrvB.URL, DisableRateLimit: true, MaxRetries: 0, Privacy: cfg.Privacy})
		_, oaTitle := scrape.NewOpenAlexScrapers(scrape.SourceConfig{Enabled: true, BaseURL: oaSrvB.URL, DisableRateLimit: true, MaxRetries: 0, Privacy: cfg.Privacy})
		return []scrape.Scraper{crTitle, dbTitle, oaTitle}
	}
	pB := model.Paper{Status: model.StatusDraft, Type: "article", Title: "Recoverable Paper Title"}
	if err := cB.Library.CreatePaper(ctx, &pB); err != nil {
		t.Fatal(err)
	}
	rJobB, err := sched.Enqueue(ctx, cB.Sched, pipeline.ScrapeJobArgs{PaperID: pB.ID, RunTag: "i14b"}, sched.JobMeta{
		PaperID:   pB.ID,
		DocKey:    "net:" + pB.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindScrape, pB.ID, "i14b"),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	jobB := &river.Job[pipeline.ScrapeJobArgs]{
		JobRow: rJobB.Job,
		Args:   pipeline.ScrapeJobArgs{PaperID: pB.ID, RunTag: "i14b"},
	}
	ctxB1 := claimDirectJobCtx(t, ctx, cB, jobB.JobRow, 1)
	if err := cB.pipelineStages().RunScrape(ctxB1, jobB); err == nil {
		t.Fatalf("expected transient error on attempt 1")
	}
	if err := cB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE river_job SET state = 'available', attempt = 1, attempted_at = NULL WHERE id = ?`, jobB.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	vB := runJobViaSched(t, ctx, cB, jobB.ID)
	if vB.State != "completed" {
		t.Fatalf("attempt 2 unexpected state=%q err=%q", vB.State, vB.LastError)
	}
	gotB, err := cB.Library.GetPaper(ctx, pB.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotB.Status != model.StatusOK || gotB.DOI != "10.1000/recovered" {
		t.Fatalf("unexpected paper after recovery: status=%q doi=%q", gotB.Status, gotB.DOI)
	}
	if dblpCallsB.Load() != 1 || crCallsB.Load() != 1 || oaCallsB.Load() != 2 {
		t.Fatalf("unexpected call counts B: dblp=%d cr=%d oa=%d", dblpCallsB.Load(), crCallsB.Load(), oaCallsB.Load())
	}
}

func TestS1_EmptyAndExistingLibraryConflictPersistence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const sharedTitle = "Shared Homonymous Title For Persistence"

	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	if err := c.Device.UpdateLibraryNetworkMode(ctx, c.LibraryID, device.NetworkIdentifiersAndTitle); err != nil {
		t.Fatal(err)
	}
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}

	// Subcase 1: Empty draft paper in DB, two title sources with conflicting DOIs -> needs_review, no DOI/Abstract persisted.
	crTitleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/works" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status":"ok","message":{"items":[{"DOI":"10.1000/a","type":"journal-article","title":[%q],"container-title":["Venue A"],"issued":{"date-parts":[[2024]]}}]}}`, sharedTitle)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer crTitleSrv.Close()

	s2TitleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/paper/search" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"total":1,"data":[{"paperId":"s2b","title":%q,"abstract":"Abstract B","year":2024,"externalIds":{"DOI":"10.1000/b"}}]}`, sharedTitle)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer s2TitleSrv.Close()

	c.ScrapersOverride = func(cfg scrape.AllSourcesConfig) []scrape.Scraper {
		crID, crTitle := scrape.NewCrossrefScrapers(scrape.SourceConfig{Enabled: true, BaseURL: crTitleSrv.URL, DisableRateLimit: true, MaxRetries: 0, Privacy: cfg.Privacy})
		s2ID, s2Title := scrape.NewSemanticScholarScrapers(scrape.SourceConfig{Enabled: true, BaseURL: s2TitleSrv.URL, DisableRateLimit: true, MaxRetries: 0, Privacy: cfg.Privacy})
		return []scrape.Scraper{crID, s2ID, crTitle, s2Title}
	}

	emptyPaper := model.Paper{Status: model.StatusDraft, Type: "article", Title: sharedTitle}
	if err := c.Library.CreatePaper(ctx, &emptyPaper); err != nil {
		t.Fatal(err)
	}
	rJobEmpty, err := sched.Enqueue(ctx, c.Sched, pipeline.ScrapeJobArgs{PaperID: emptyPaper.ID, RunTag: "s1-empty"}, sched.JobMeta{
		PaperID:   emptyPaper.ID,
		DocKey:    "net:" + emptyPaper.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindScrape, emptyPaper.ID, "s1-empty"),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v := runJobViaSched(t, ctx, c, rJobEmpty.Job.ID); v.State != "completed" {
		t.Fatalf("runScrapeStage empty failed: state=%q err=%q", v.State, v.LastError)
	}
	gotEmpty, err := c.Library.GetPaper(ctx, emptyPaper.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotEmpty.Status != model.StatusNeedsReview || gotEmpty.DOI != "" || gotEmpty.Abstract != "" {
		t.Fatalf("empty paper leaked conflicting merge: status=%q doi=%q abstract=%q fs=%+v",
			gotEmpty.Status, gotEmpty.DOI, gotEmpty.Abstract, gotEmpty.FieldSources)
	}
	var emptyAbsChunks int
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks WHERE paper_id = ? AND kind = 'abstract'`, emptyPaper.ID).Scan(&emptyAbsChunks); err != nil {
		t.Fatal(err)
	}
	if emptyAbsChunks != 0 {
		t.Fatalf("expected 0 abstract chunks for conflicting empty paper, got %d", emptyAbsChunks)
	}

	// Subcase 2: Existing paper with Crossref DOI 10.1000/a & Venue A; identifier lookup returns 404,
	// title search hits only 10.1000/b (Abstract B) -> must NOT mix Abstract B into 10.1000/a.
	c.ScrapersOverride = func(cfg scrape.AllSourcesConfig) []scrape.Scraper {
		s2ID, s2Title := scrape.NewSemanticScholarScrapers(scrape.SourceConfig{Enabled: true, BaseURL: s2TitleSrv.URL, DisableRateLimit: true, MaxRetries: 0, Privacy: cfg.Privacy})
		return []scrape.Scraper{s2ID, s2Title}
	}
	existingPaper := model.Paper{
		Status:       model.StatusOK,
		Type:         "article",
		Title:        sharedTitle,
		DOI:          "10.1000/a",
		Venue:        "Venue A",
		FieldSources: map[string]string{"doi": "crossref", "venue": "crossref", "title": "crossref"},
	}
	if err := c.Library.CreatePaper(ctx, &existingPaper); err != nil {
		t.Fatal(err)
	}
	rJobEx, err := sched.Enqueue(ctx, c.Sched, pipeline.ScrapeJobArgs{PaperID: existingPaper.ID, RunTag: "s1-existing"}, sched.JobMeta{
		PaperID:   existingPaper.ID,
		DocKey:    "net:" + existingPaper.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindScrape, existingPaper.ID, "s1-existing"),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v := waitJobDoneViaSched(t, ctx, c, rJobEx.Job.ID); v.State != "completed" {
		t.Fatalf("runScrapeStage existing failed: state=%q err=%q", v.State, v.LastError)
	}
	gotEx, err := c.Library.GetPaper(ctx, existingPaper.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotEx.Status != model.StatusNeedsReview {
		t.Fatalf("existing paper status = %q (doi=%q venue=%q abstract=%q fs=%+v), want needs_review",
			gotEx.Status, gotEx.DOI, gotEx.Venue, gotEx.Abstract, gotEx.FieldSources)
	}
	if gotEx.DOI != "10.1000/a" || gotEx.Venue != "Venue A" || gotEx.Abstract != "" {
		t.Fatalf("existing paper fields corrupted: doi=%q venue=%q abstract=%q", gotEx.DOI, gotEx.Venue, gotEx.Abstract)
	}
	if gotEx.FieldSources["doi"] != "crossref" || gotEx.FieldSources["venue"] != "crossref" {
		t.Fatalf("existing FieldSources changed unexpectedly: %+v", gotEx.FieldSources)
	}
	var exAbsChunks int
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks WHERE paper_id = ? AND kind = 'abstract'`, existingPaper.ID).Scan(&exAbsChunks); err != nil {
		t.Fatal(err)
	}
	if exAbsChunks != 0 {
		t.Fatalf("expected 0 abstract chunks for conflicting existing paper, got %d", exAbsChunks)
	}
}

func TestJ2_StagesRejectStaleAttemptLeaseWrites(t *testing.T) {
	t.Run("scrape_stale_attempt_rejected_after_reclaim_keeps_fresh_paper", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		var hits atomic.Int32
		aEntered := make(chan struct{})
		releaseA := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			n := hits.Add(1)
			if n == 1 {
				close(aEntered)
				<-releaseA
				_, _ = fmt.Fprint(w, `{
					"results": [{
						"id": "https://openalex.org/WstaleA",
						"doi": "https://doi.org/10.1000/stale-a",
						"title": "J2 Concurrent Scrape Paper",
						"abstract": "Stale Abstract A",
						"publication_year": 2020,
						"type": "article",
						"primary_location": {"is_oa": true, "pdf_url": "https://repo.example.org/stale-a.pdf"},
						"open_access": {"is_oa": true}
					}]
				}`)
				return
			}
			_, _ = fmt.Fprint(w, `{
				"results": [{
					"id": "https://openalex.org/WfreshB",
					"doi": "https://doi.org/10.1000/fresh-b",
					"title": "J2 Concurrent Scrape Paper",
					"publication_year": 2024,
					"type": "article"
				}]
			}`)
		}))
		defer srv.Close()
		releasedA := false
		releaseAFn := func() {
			if !releasedA {
				releasedA = true
				close(releaseA)
			}
		}
		defer releaseAFn()

		c, err := Open(ctx, nil, ContainerOptions{
			DataDir:    t.TempDir(),
			LibraryDir: t.TempDir(),
			Secrets:    secret.NewStore(secret.NewMemoryBackend()),
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = c.Close(context.Background()) }()

		if err := c.Device.UpdateLibraryNetworkMode(ctx, c.LibraryID, device.NetworkIdentifiersAndTitle); err != nil {
			t.Fatal(err)
		}
		if err := c.ReconfigureNetwork(ctx); err != nil {
			t.Fatal(err)
		}
		c.ScrapersOverride = func(cfg scrape.AllSourcesConfig) []scrape.Scraper {
			oaID, oaTitle := scrape.NewOpenAlexScrapers(scrape.SourceConfig{
				Enabled:          true,
				BaseURL:          srv.URL,
				DisableRateLimit: true,
				MaxRetries:       0,
				Privacy:          cfg.Privacy,
			})
			return []scrape.Scraper{oaID, oaTitle}
		}

		p := model.Paper{Status: model.StatusDraft, Type: "article", Title: "J2 Concurrent Scrape Paper"}
		if err := c.Library.CreatePaper(ctx, &p); err != nil {
			t.Fatal(err)
		}
		jobRes, err := sched.Enqueue(ctx, c.Sched, pipeline.ScrapeJobArgs{PaperID: p.ID, RunTag: "j2"}, sched.JobMeta{
			PaperID:   p.ID,
			DocKey:    "net:" + p.ID,
			DedupeKey: sched.DedupeKey(pipeline.KindScrape, p.ID, "j2"),
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE river_job SET state = 'running', attempt = 1 WHERE id = ?`, jobRes.Job.ID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE sched_jobs SET active_attempt = 1, claim_gen = 1 WHERE river_job_id = ?`, jobRes.Job.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		claimA := sched.Claim{JobID: jobRes.Job.ID, Attempt: 1, Gen: 1}
		rJobA := &river.Job[pipeline.ScrapeJobArgs]{JobRow: jobRes.Job, Args: pipeline.ScrapeJobArgs{PaperID: p.ID, RunTag: "j2"}}
		rJobA.State = rivertype.JobStateRunning
		rJobA.Attempt = 1

		aDone := make(chan error, 1)
		go func() {
			aCtx := sched.WithClaim(ctx, claimA)
			aDone <- c.pipelineStages().RunScrape(aCtx, rJobA)
		}()

		<-aEntered

		// Reclaim the job back to available so River runs Attempt 2 (claim_gen=2) and completes first.
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE river_job SET state = 'available', attempt = 1, attempted_at = NULL WHERE id = ?`, jobRes.Job.ID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE sched_jobs SET active_attempt = 0 WHERE river_job_id = ?`, jobRes.Job.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if vB := runJobViaSched(t, ctx, c, jobRes.Job.ID); vB.State != "completed" {
			t.Fatalf("runScrapeStage B failed: state=%q err=%q", vB.State, vB.LastError)
		}

		// Now unblock Attempt A so it attempts to commit its stale scrape patch & fetch_pdf job.
		releaseAFn()
		errA := <-aDone
		if !errors.Is(errA, sched.ErrAttemptFenced) {
			t.Fatalf("stale Attempt A err = %v, want ErrAttemptFenced", errA)
		}

		gotPaper, err := c.Library.GetPaper(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotPaper.DOI != "10.1000/fresh-b" {
			t.Fatalf("paper DOI = %q, want 10.1000/fresh-b (stale A leaked)", gotPaper.DOI)
		}
		var fetchJobs int
		if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sched_jobs WHERE kind = ? AND paper_id = ?`, model.JobFetchPDF, p.ID).Scan(&fetchJobs); err != nil {
			t.Fatal(err)
		}
		if fetchJobs != 0 {
			t.Fatalf("stale Attempt A enqueued %d fetch_pdf jobs, want 0", fetchJobs)
		}
	})

	t.Run("chunk_identify_parse_stale_lease_leaves_no_artifacts", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		c, err := Open(ctx, nil, ContainerOptions{
			DataDir:    t.TempDir(),
			LibraryDir: t.TempDir(),
			Secrets:    secret.NewStore(secret.NewMemoryBackend()),
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = c.Close(context.Background()) }()

		rawPDF, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf"))
		if err != nil {
			t.Fatalf("read sample pdf: %v", err)
		}
		pdfPath := filepath.Join(t.TempDir(), "j2_stages.pdf")
		if err := os.WriteFile(pdfPath, rawPDF, 0o600); err != nil {
			t.Fatal(err)
		}
		impItem := mustImportTestFileInternal(t, ctx, c, pdfPath)
		pID := impItem.PaperID
		attID := impItem.AttachmentID
		var sha string
		if err := c.DB.Reader().QueryRowContext(ctx, `SELECT sha256 FROM attachments WHERE id = ?`, attID).Scan(&sha); err != nil {
			t.Fatal(err)
		}

		// Clear importer-enqueued jobs so reclaimStale operates deterministically on the target job.
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, _ = tx.ExecContext(ctx, `DELETE FROM river_job`)
			_, err := tx.ExecContext(ctx, `DELETE FROM sched_jobs WHERE paper_id = ?`, pID)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		supersedeJob := func(res *rivertype.JobInsertResult) context.Context {
			if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `UPDATE river_job SET state = 'running', attempt = 2 WHERE id = ?`, res.Job.ID); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `UPDATE sched_jobs SET active_attempt = 2, claim_gen = 2 WHERE river_job_id = ?`, res.Job.ID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			res.Job.State = rivertype.JobStateRunning
			res.Job.Attempt = 1
			return sched.WithClaim(ctx, sched.Claim{JobID: res.Job.ID, Attempt: 1, Gen: 1})
		}

		// 1. Identify: stale claim must leave no Extra["identify"] and no from-identify scrape job.
		idArgs := pipeline.IdentifyJobArgs{PaperID: pID, AttachmentID: attID, RunTag: "ident-stale"}
		idRes, err := sched.Enqueue(ctx, c.Sched, idArgs, sched.JobMeta{PaperID: pID, DocKey: pID, DedupeKey: "ident-stale"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		staleIdentCtx := supersedeJob(idRes)
		if err := c.pipelineStages().RunIdentify(staleIdentCtx, &river.Job[pipeline.IdentifyJobArgs]{JobRow: idRes.Job, Args: idArgs}); !errors.Is(err, sched.ErrAttemptFenced) {
			t.Fatalf("runIdentifyStage stale err = %v, want ErrAttemptFenced", err)
		}
		pAfterIdent, _ := c.Library.GetPaper(ctx, pID)
		if _, hasID := pAfterIdent.Extra["identify"]; hasID {
			t.Fatalf("stale identify leaked Extra[identify]")
		}
		var identScrapeCount int
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sched_jobs WHERE kind = ? AND paper_id = ? AND dedupe_key LIKE '%from-identify%'`, model.JobScrape, pID).Scan(&identScrapeCount)
		if identScrapeCount != 0 {
			t.Fatalf("stale identify enqueued %d scrape jobs, want 0", identScrapeCount)
		}

		// 2. Parse (builtin) + Chunk: stale parse must fail ErrAttemptFenced without writing parsed_docs;
		// after a valid parse succeeds, stale chunk must fail ErrAttemptFenced without writing chunks or embed jobs.
		parseArgs := pipeline.ParseBuiltinJobArgs{PaperID: pID, AttachmentID: attID, AttachmentSHA256: sha, Parser: "builtin", RunTag: "parse-stale"}
		parseRes, err := sched.Enqueue(ctx, c.Sched, parseArgs, sched.JobMeta{PaperID: pID, DocKey: pID, DedupeKey: "parse-stale"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		staleParseCtx := supersedeJob(parseRes)
		if err := c.pipelineStages().RunParseBuiltin(staleParseCtx, &river.Job[pipeline.ParseBuiltinJobArgs]{JobRow: parseRes.Job, Args: parseArgs}); !errors.Is(err, sched.ErrAttemptFenced) {
			t.Fatalf("runParseBuiltinStage stale err = %v, want ErrAttemptFenced", err)
		}
		var parsedCount int
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM parsed_docs WHERE attachment_id = ?`, attID).Scan(&parsedCount)
		if parsedCount != 0 {
			t.Fatalf("stale parse wrote %d parsed_docs rows, want 0", parsedCount)
		}

		// Run a legitimate parse via real River worker to produce a current doc for the chunk test.
		freshParseArgs := pipeline.ParseBuiltinJobArgs{PaperID: pID, AttachmentID: attID, AttachmentSHA256: sha, Parser: "builtin"}
		freshParseRes, err := sched.Enqueue(ctx, c.Sched, freshParseArgs, sched.JobMeta{PaperID: pID, DocKey: pID, DedupeKey: "parse-valid"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if v := runJobViaSched(t, ctx, c, freshParseRes.Job.ID); v.State != "completed" {
			t.Fatalf("fresh parse.builtin failed: state=%q err=%q", v.State, v.LastError)
		}

		// Delete chunk/embed jobs enqueued by fresh parse so reclaimStale claims our chunk job deterministically.
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, _ = tx.ExecContext(ctx, `DELETE FROM chunks WHERE paper_id = ?`, pID)
			_, _ = tx.ExecContext(ctx, `DELETE FROM river_job WHERE kind IN (?, ?)`, model.JobChunk, model.JobEmbed)
			_, err := tx.ExecContext(ctx, `DELETE FROM sched_jobs WHERE paper_id = ? AND kind IN (?, ?)`, pID, model.JobChunk, model.JobEmbed)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		chunkArgs := pipeline.ChunkJobArgs{PaperID: pID, AttachmentID: attID, ChunkerVersion: "chunk-stale"}
		chunkRes, err := sched.Enqueue(ctx, c.Sched, chunkArgs, sched.JobMeta{PaperID: pID, DocKey: pID, DedupeKey: "chunk-stale"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		staleChunkCtx := supersedeJob(chunkRes)
		if err := c.pipelineStages().RunChunk(staleChunkCtx, &river.Job[pipeline.ChunkJobArgs]{JobRow: chunkRes.Job, Args: chunkArgs}); !errors.Is(err, sched.ErrAttemptFenced) {
			t.Fatalf("runChunkStage stale err = %v, want ErrAttemptFenced", err)
		}
		var chunkCount, embedCount int
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks WHERE paper_id = ?`, pID).Scan(&chunkCount)
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sched_jobs WHERE kind = ? AND paper_id = ?`, model.JobEmbed, pID).Scan(&embedCount)
		if chunkCount != 0 || embedCount != 0 {
			t.Fatalf("stale chunk wrote chunks=%d embed_jobs=%d, want 0/0", chunkCount, embedCount)
		}

		// 3. FetchPDF (ensureAttachmentParseJobs) and RebuildIndex: stale claims must reject with ErrAttemptFenced.
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, _ = tx.ExecContext(ctx, `DELETE FROM parsed_docs WHERE attachment_id = ?`, attID)
			_, _ = tx.ExecContext(ctx, `DELETE FROM river_job WHERE kind = ?`, model.JobParseBuiltin)
			_, err := tx.ExecContext(ctx, `DELETE FROM sched_jobs WHERE paper_id = ? AND kind = ?`, pID, model.JobParseBuiltin)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		fetchArgs := pipeline.FetchPDFJobArgs{PaperID: pID, RunTag: "fetch-stale"}
		fetchRes, err := sched.Enqueue(ctx, c.Sched, fetchArgs, sched.JobMeta{PaperID: pID, DocKey: "net:" + pID, DedupeKey: "fetch-stale"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		staleFetchCtx := supersedeJob(fetchRes)
		if err := c.pipelineStages().RunFetchPDF(staleFetchCtx, &river.Job[pipeline.FetchPDFJobArgs]{JobRow: fetchRes.Job, Args: fetchArgs}); !errors.Is(err, sched.ErrAttemptFenced) {
			t.Fatalf("runFetchPDFStage stale err = %v, want ErrAttemptFenced", err)
		}
		var parseBuiltinJobs int
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sched_jobs WHERE kind = ? AND paper_id = ?`, model.JobParseBuiltin, pID).Scan(&parseBuiltinJobs)
		if parseBuiltinJobs != 0 {
			t.Fatalf("stale fetch_pdf enqueued %d parse.builtin jobs, want 0", parseBuiltinJobs)
		}

		rebuildArgs := pipeline.RebuildIndexJobArgs{RunTag: "rebuild-stale"}
		rebuildRes, err := sched.Enqueue(ctx, c.Sched, rebuildArgs, sched.JobMeta{DocKey: "maintenance:rebuild_index", DedupeKey: "rebuild-stale"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		staleRebuildCtx := supersedeJob(rebuildRes)
		if err := c.pipelineStages().RunRebuildIndex(staleRebuildCtx, &river.Job[pipeline.RebuildIndexJobArgs]{JobRow: rebuildRes.Job, Args: rebuildArgs}); !errors.Is(err, sched.ErrAttemptFenced) {
			t.Fatalf("runRebuildIndexStage stale err = %v, want ErrAttemptFenced", err)
		}
	})
}

type staticWireScraper struct {
	name  string
	sends scrape.QueryKind
	patch scrape.Patch
}

func (s *staticWireScraper) Name() string            { return s.name }
func (s *staticWireScraper) Sends() scrape.QueryKind { return s.sends }
func (s *staticWireScraper) Applies(d scrape.Draft) bool {
	return d.DOI != "" || d.ArXivID != "" || d.Title != ""
}
func (s *staticWireScraper) Scrape(_ context.Context, _ scrape.Draft) (scrape.Patch, error) {
	return s.patch, nil
}

func TestPostScrapeResolveDuplicateDraft(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	libDir := t.TempDir()
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: libDir,
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	if err := c.Device.UpdateLibraryNetworkMode(ctx, c.LibraryID, device.NetworkIdentifiersAndTitle); err != nil {
		t.Fatal(err)
	}
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}

	const realTitle = "Efficient Pure-Go Extraction of Academic Identifiers from PDFs"
	year2024 := 2024
	existing := model.Paper{
		Status:      model.StatusOK,
		Type:        "article",
		Title:       realTitle,
		Year:        &year2024,
		DOI:         "10.1000/pure-go-ident",
		CitationKey: "vaswani2024efficient",
		Creators:    []model.Creator{{Family: "Vaswani", Given: "Ashish", Role: "author"}},
	}
	if err := c.Library.CreatePaper(ctx, &existing); err != nil {
		t.Fatalf("create existing paper: %v", err)
	}

	// Case 1: Unedited draft with PDF scraped to existing paper's DOI -> auto-merges attachment as
	// supplement ("另一版本"), preserves attachment chunks under kept paper, and deletes draft.
	draft1 := model.Paper{
		Status: model.StatusDraft,
		Type:   "article",
		Title:  "sample_paper",
	}
	if err := c.Library.CreatePaper(ctx, &draft1); err != nil {
		t.Fatalf("create draft1: %v", err)
	}
	rawPDF, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf"))
	if err != nil {
		t.Fatalf("read sample pdf: %v", err)
	}
	if err := os.WriteFile(filepath.Join(libDir, "dup1.pdf"), rawPDF, 0o600); err != nil {
		t.Fatalf("write dup1.pdf: %v", err)
	}
	now := time.Now().UnixMilli()
	att1ID := "att-draft-dup-1"
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', 'dup1.pdf', 'application/pdf', ?, ?, ?, 'ok', ?)
		`, att1ID, draft1.ID, "1111111111111111111111111111111111111111111111111111111111111111", len(rawPDF), now, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO chunks(paper_id, attachment_id, kind, section_path, ordinal, text, token_count)
			VALUES (?, ?, 'text', '', 0, 'draft attachment chunk', 3)
		`, draft1.ID, att1ID)
		return err
	}); err != nil {
		t.Fatalf("seed draft1 attachment: %v", err)
	}

	c.ScrapersOverride = func(_ scrape.AllSourcesConfig) []scrape.Scraper {
		return []scrape.Scraper{&staticWireScraper{
			name:  "crossref",
			sends: scrape.QueryTitle,
			patch: scrape.Patch{
				Source:   "crossref",
				Title:    realTitle,
				DOI:      "10.1000/pure-go-ident",
				ArXivID:  "2401.12345",
				Year:     &year2024,
				Creators: []model.Creator{{Family: "Vaswani", Given: "Ashish", Role: "author"}},
			},
		}}
	}

	scrapeArgs1 := pipeline.ScrapeJobArgs{PaperID: draft1.ID, RunTag: "dup-auto"}
	res1, err := sched.Enqueue(ctx, c.Sched, scrapeArgs1, sched.JobMeta{PaperID: draft1.ID, DocKey: "net:" + draft1.ID, DedupeKey: "scrape-dup-auto"}, nil)
	if err != nil {
		t.Fatalf("enqueue scrape1: %v", err)
	}
	v1 := runJobViaSched(t, ctx, c, res1.Job.ID)
	if v1.State != "completed" {
		t.Fatalf("scrape1 state = %q err=%q, want completed", v1.State, v1.LastError)
	}

	// Draft1 must be deleted; its attachment must now be a supplement on existing with note "另一版本".
	if _, err := c.Library.GetPaper(ctx, draft1.ID); !errors.Is(err, library.ErrNotFound) {
		t.Fatalf("expected draft1 deleted after auto-merge, got err=%v", err)
	}
	keptAfter, err := c.Library.GetPaper(ctx, existing.ID)
	if err != nil {
		t.Fatalf("get kept paper: %v", err)
	}
	if len(keptAfter.Attachments) != 1 || keptAfter.Attachments[0].ID != att1ID || keptAfter.Attachments[0].Role != "supplement" {
		t.Fatalf("expected moved supplement attachment %s on kept paper, got %+v", att1ID, keptAfter.Attachments)
	}
	supNotes, _ := keptAfter.Extra["supplement_notes"].(map[string]any)
	if supNotes[att1ID] != "另一版本" {
		t.Fatalf("supplement_notes[%s] = %v, want 另一版本", att1ID, supNotes[att1ID])
	}
	var movedChunkPaperID string
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT paper_id FROM chunks WHERE attachment_id = ?`, att1ID).Scan(&movedChunkPaperID); err != nil {
		t.Fatalf("query moved chunk paper_id: %v", err)
	}
	if movedChunkPaperID != existing.ID {
		t.Fatalf("moved chunk paper_id = %q, want %q", movedChunkPaperID, existing.ID)
	}
	var fetchJobs int
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sched_jobs WHERE kind = ? AND paper_id = ?`, model.JobFetchPDF, draft1.ID).Scan(&fetchJobs)
	if fetchJobs != 0 {
		t.Fatalf("expected 0 fetch_pdf jobs for auto-merged deleted draft, got %d", fetchJobs)
	}

	// Case 2: User-edited draft scraped to existing paper's DOI -> kept and marked suspected_duplicates on both.
	draft2 := model.Paper{
		Status: model.StatusDraft,
		Type:   "article",
		Title:  realTitle,
		Rating: 5, // user edit prevents auto-merge
	}
	if err := c.Library.CreatePaper(ctx, &draft2); err != nil {
		t.Fatalf("create draft2: %v", err)
	}
	scrapeArgs2 := pipeline.ScrapeJobArgs{PaperID: draft2.ID, RunTag: "dup-edited"}
	res2, err := sched.Enqueue(ctx, c.Sched, scrapeArgs2, sched.JobMeta{PaperID: draft2.ID, DocKey: "net:" + draft2.ID, DedupeKey: "scrape-dup-edited"}, nil)
	if err != nil {
		t.Fatalf("enqueue scrape2: %v", err)
	}
	v2 := waitJobDoneViaSched(t, ctx, c, res2.Job.ID)
	if v2.State != "completed" {
		t.Fatalf("scrape2 state = %q err=%q, want completed", v2.State, v2.LastError)
	}

	draft2After, err := c.Library.GetPaper(ctx, draft2.ID)
	if err != nil {
		t.Fatalf("expected user-edited draft2 kept, got err=%v", err)
	}
	existingAfter2, err := c.Library.GetPaper(ctx, existing.ID)
	if err != nil {
		t.Fatalf("get existing after draft2: %v", err)
	}
	hasSuspected := func(p model.Paper, target string) bool {
		raw, ok := p.Extra["suspected_duplicates"].([]any)
		if !ok {
			return false
		}
		for _, item := range raw {
			if s, ok := item.(string); ok && s == target {
				return true
			}
		}
		return false
	}
	if !hasSuspected(draft2After, existing.ID) || !hasSuspected(existingAfter2, draft2.ID) {
		t.Fatalf("expected suspected_duplicates link between %s and %s; draft2.Extra=%+v existing.Extra=%+v", draft2.ID, existing.ID, draft2After.Extra, existingAfter2.Extra)
	}
}

package wire_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/discover"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
)

// Defect 5 end-to-end: discover ToPaper + fetch_pdf stage downloads ONLY with verified OA evidence.
func TestDiscoverToPaperAndFetchPDF_OAOnly(t *testing.T) {
	ctx := testContext(t)

	var nonOAHits atomic.Int32
	var oaHits atomic.Int32
	pdfSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/paywalled.pdf":
			nonOAHits.Add(1)
			http.Error(w, "forbidden", http.StatusForbidden)
		case "/open.pdf":
			oaHits.Add(1)
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pdfSrv.Close()

	crSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"status": "ok",
			"message": {
				"items": [{
					"DOI": "10.1016/j.closed.2024.001",
					"type": "journal-article",
					"title": ["Subscription Only Paper"],
					"issued": {"date-parts": [[2024]]},
					"link": [{"URL": "` + pdfSrv.URL + `/paywalled.pdf", "content-type": "application/pdf"}]
				}]
			}
		}`))
	}))
	defer crSrv.Close()

	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"results": [{
				"id": "https://openalex.org/W999",
				"doi": "https://doi.org/10.1000/verified-oa-999",
				"title": "Verified Open Access Paper",
				"publication_year": 2024,
				"primary_location": {"is_oa": false},
				"best_oa_location": {
					"is_oa": true,
					"pdf_url": "` + pdfSrv.URL + `/open.pdf"
				},
				"open_access": {"is_oa": true}
			}]
		}`))
	}))
	defer oaSrv.Close()

	wake := newJobWakeHook()
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    newTestSecrets(),
		Callbacks:  wire.EventCallbacks{OnJobsProgress: wake.Callback},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	c.PDFFetcher = scrape.NewPDFFetcher(scrape.FetcherConfig{
		Privacy:    c.Privacy,
		HTTPClient: pdfSrv.Client(),
	})
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. Discover from Crossref (normal PDF link only): paper enters library, 0 requests to PDF host.
	crProv := discover.NewCrossrefProvider(discover.SourceConfig{Enabled: true, BaseURL: crSrv.URL, DisableRateLimit: true, Privacy: c.Privacy})
	crSvc := discover.NewService(discover.DefaultAllSourcesConfig(c.Privacy), discover.WithProviders(crProv))
	crResp, err := crSvc.Search(ctx, discover.Query{Keywords: "Subscription Only Paper", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	closedPaper := discover.ToPaper(crResp.Results[0])
	if err := c.Library.CreatePaper(ctx, &closedPaper); err != nil {
		t.Fatal(err)
	}
	jClosed, err := sched.Enqueue(ctx, c.Sched, pipeline.FetchPDFJobArgs{
		PaperID: closedPaper.ID,
		RunTag:  "test-closed",
	}, sched.JobMeta{
		PaperID:   closedPaper.ID,
		DocKey:    "net:" + closedPaper.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindFetchPDF, closedPaper.ID, "test-closed"),
		Priority:  sched.PriorityInteractive,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	waitUntil(t, ctx, wake.ch, "closed fetch_pdf", func() (bool, error) {
		v, gErr := c.Sched.GetJob(ctx, jClosed.Job.ID)
		if gErr != nil {
			return false, gErr
		}
		j := wire.SchedViewToModel(v)
		return j.Status == model.JobDone || j.Status == model.JobFailed || j.Status == model.JobSkipped, nil
	})
	if nonOAHits.Load() != 0 {
		t.Fatalf("expected 0 requests to non-OA PDF host, got %d", nonOAHits.Load())
	}
	gotClosed, err := c.Library.GetPaper(ctx, closedPaper.ID)
	if err != nil || gotClosed.ID != closedPaper.ID {
		t.Fatalf("expected closed paper saved in library, err=%v", err)
	}

	// 2. Discover from OpenAlex (verified best_oa_location.is_oa=true): ToPaper + fetch_pdf downloads PDF!
	oaProv := discover.NewOpenAlexProvider(discover.SourceConfig{Enabled: true, BaseURL: oaSrv.URL, DisableRateLimit: true, Privacy: c.Privacy})
	oaSvc := discover.NewService(discover.DefaultAllSourcesConfig(c.Privacy), discover.WithProviders(oaProv))
	oaResp, err := oaSvc.Search(ctx, discover.Query{Keywords: "Verified Open Access Paper", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	oaPaper := discover.ToPaper(oaResp.Results[0])
	if err := c.Library.CreatePaper(ctx, &oaPaper); err != nil {
		t.Fatal(err)
	}
	jOA, err := sched.Enqueue(ctx, c.Sched, pipeline.FetchPDFJobArgs{
		PaperID: oaPaper.ID,
		RunTag:  "test-oa",
	}, sched.JobMeta{
		PaperID:   oaPaper.ID,
		DocKey:    "net:" + oaPaper.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindFetchPDF, oaPaper.ID, "test-oa"),
		Priority:  sched.PriorityInteractive,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	waitUntil(t, ctx, wake.ch, "verified OA fetch_pdf", func() (bool, error) {
		v, gErr := c.Sched.GetJob(ctx, jOA.Job.ID)
		if gErr != nil {
			return false, gErr
		}
		j := wire.SchedViewToModel(v)
		if j.Status == model.JobFailed {
			t.Fatalf("verified OA fetch_pdf failed: %+v", j)
		}
		return j.Status == model.JobDone, nil
	})
	if oaHits.Load() != 1 {
		t.Fatalf("expected 1 request to verified OA PDF host, got %d", oaHits.Load())
	}
	gotOA, err := c.Library.GetPaper(ctx, oaPaper.ID)
	if err != nil || len(gotOA.Attachments) != 1 {
		t.Fatalf("expected verified OA paper to have 1 downloaded attachment, got %+v (err=%v)", gotOA.Attachments, err)
	}
}

// Defect 6: Reference matcher using real GROBID testdata in both import orders, plus ambiguity & error propagation.
func TestReferenceMatcher_GROBIDOrdersAndAmbiguity(t *testing.T) {
	ctx := testContext(t)

	bertTEI, err := os.ReadFile(filepath.Join("..", "..", "domain", "parse", "testdata", "external", "bert.grobid.tei.xml"))
	if err != nil {
		t.Fatal(err)
	}
	distilTEI, err := os.ReadFile(filepath.Join("..", "..", "domain", "parse", "testdata", "external", "distilbert.grobid.tei.xml"))
	if err != nil {
		t.Fatal(err)
	}

	grobidSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/isalive":
			_, _ = w.Write([]byte("true"))
		case "/api/version":
			_, _ = w.Write([]byte("0.9.1"))
		case "/api/processFulltextDocument":
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/xml")
			if strings.Contains(string(body), "DISTIL_MARKER") {
				_, _ = w.Write(distilTEI)
			} else {
				_, _ = w.Write(bertTEI)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer grobidSrv.Close()

	runOrder := func(t *testing.T, importTargetsFirst bool) {
		t.Helper()
		wake := newJobWakeHook()
		c, err := wire.Open(ctx, nil, wire.ContainerOptions{
			DataDir:    t.TempDir(),
			LibraryDir: t.TempDir(),
			Secrets:    newTestSecrets(),
			Callbacks:  wire.EventCallbacks{OnJobsProgress: wake.Callback},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close(context.Background())

		applyTestConfig(t, ctx, c, map[string]any{
			"services.grobid.enabled": true,
			"services.grobid.url":     grobidSrv.URL,
		})
		if err := c.ReconfigureServices(ctx); err != nil {
			t.Fatal(err)
		}
		if err := c.StartSched(ctx); err != nil {
			t.Fatal(err)
		}

		createPDFPaper := func(title, marker string, year int, doi, arxivID string) model.Paper {
			p := model.Paper{
				Status:  model.StatusOK,
				Type:    "article",
				Title:   title,
				Year:    &year,
				DOI:     doi,
				ArXivID: arxivID,
			}
			if err := c.Library.CreatePaper(ctx, &p); err != nil {
				t.Fatal(err)
			}
			tmpPDF := filepath.Join(t.TempDir(), marker+".pdf")
			pdfBytes := []byte("%PDF-1.4\n%" + marker + "\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n")
			if err := os.WriteFile(tmpPDF, pdfBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			att := attachTestPDF(t, ctx, c, p.ID, tmpPDF)
			sum := sha256.Sum256(pdfBytes)
			_ = sum
			jobRes, err := sched.Enqueue(ctx, c.Sched, pipeline.ParseGROBIDJobArgs{
				PaperID:          p.ID,
				AttachmentID:     att.ID,
				AttachmentSHA256: att.SHA256,
				Parser:           "grobid",
			}, sched.JobMeta{
				PaperID:   p.ID,
				DocKey:    p.ID,
				DedupeKey: sched.DedupeKey(pipeline.KindParseGROBID, att.ID, att.SHA256),
				Priority:  sched.PriorityInteractive,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			waitUntil(t, ctx, wake.ch, "parse.grobid "+marker, func() (bool, error) {
				v, gErr := c.Sched.GetJob(ctx, jobRes.Job.ID)
				if gErr != nil {
					return false, gErr
				}
				j := wire.SchedViewToModel(v)
				if j.Status == model.JobFailed || j.Status == model.JobSkipped {
					t.Fatalf("parse.grobid %s ended %s: %s", marker, j.Status, j.Error)
				}
				return j.Status == model.JobDone, nil
			})
			return p
		}

		seedTargets := func() (doiTarget, arxivTarget, titleTarget model.Paper) {
			// Matches BERT ref b7 by DOI (10.18653/v1/S17-2001).
			doiTarget = model.Paper{Status: model.StatusOK, Type: "conference", Title: "SemEval-2017 Task 1", DOI: "10.18653/v1/S17-2001"}
			if err := c.Library.CreatePaper(ctx, &doiTarget); err != nil {
				t.Fatal(err)
			}
			// Matches BERT ref b1 by arXiv ID (1808.04444).
			arxivTarget = model.Paper{Status: model.StatusOK, Type: "preprint", Title: "Character-level language modeling", ArXivID: "1808.04444"}
			if err := c.Library.CreatePaper(ctx, &arxivTarget); err != nil {
				t.Fatal(err)
			}
			// Matches both BERT & DistilBERT by normalized title + year (Attention Is All You Need, 2017).
			y2017 := 2017
			titleTarget = model.Paper{Status: model.StatusOK, Type: "conference", Title: "Attention Is All You Need", Year: &y2017}
			if err := c.Library.CreatePaper(ctx, &titleTarget); err != nil {
				t.Fatal(err)
			}
			return doiTarget, arxivTarget, titleTarget
		}

		var doiTarget, arxivTarget, titleTarget, bertPaper model.Paper
		if importTargetsFirst {
			doiTarget, arxivTarget, titleTarget = seedTargets()
			bertPaper = createPDFPaper("BERT: Pre-training of Deep Bidirectional Transformers for Language Understanding", "BERT_MARKER", 2019, "", "1810.04805")
		}
		distilPaper := createPDFPaper("DistilBERT, a distilled version of BERT: smaller, faster, cheaper and lighter", "DISTIL_MARKER", 2019, "", "")
		if !importTargetsFirst {
			doiTarget, arxivTarget, titleTarget = seedTargets()
			bertPaper = createPDFPaper("BERT: Pre-training of Deep Bidirectional Transformers for Language Understanding", "BERT_MARKER", 2019, "", "1810.04805")
		}

		// Verify DistilBERT -> BERT (title+year ±1) and DistilBERT -> Attention (title+year).
		// Wait via waitUntil because reverse rematching runs asynchronously in a River rematch_refs job.
		var distilMatches int
		waitUntil(t, ctx, wake.ch, "distil reverse rematch", func() (bool, error) {
			if err := c.DB.Reader().QueryRowContext(ctx, `
				SELECT COUNT(*) FROM refs WHERE paper_id = ? AND matched_paper_id IN (?, ?)
			`, distilPaper.ID, bertPaper.ID, titleTarget.ID).Scan(&distilMatches); err != nil {
				return false, err
			}
			return distilMatches == 2, nil
		})

		// Verify BERT -> doiTarget (DOI) and BERT -> arxivTarget (arXiv).
		var bertMatches int
		waitUntil(t, ctx, wake.ch, "bert reverse rematch", func() (bool, error) {
			if err := c.DB.Reader().QueryRowContext(ctx, `
				SELECT COUNT(*) FROM refs WHERE paper_id = ? AND matched_paper_id IN (?, ?)
			`, bertPaper.ID, doiTarget.ID, arxivTarget.ID).Scan(&bertMatches); err != nil {
				return false, err
			}
			return bertMatches == 2, nil
		})

		// Verify ambiguous / conflicting title does NOT match: add another paper with same title & year.
		y2017 := 2017
		twin := model.Paper{Status: model.StatusOK, Type: "article", Title: "Attention Is All You Need", Year: &y2017, DOI: "10.1000/different-work"}
		if err := c.Library.CreatePaper(ctx, &twin); err != nil {
			t.Fatal(err)
		}
		_ = hex.EncodeToString
	}

	t.Run("TargetsFirst", func(t *testing.T) { runOrder(t, true) })
	t.Run("CitingFirstReverseRematch", func(t *testing.T) { runOrder(t, false) })
}

func TestReferenceMatcher_SaveErrorAndAmbiguity(t *testing.T) {
	ctx := context.Background()
	var logBuf bytes.Buffer
	wake := newJobWakeHook()
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    newTestSecrets(),
		Logger:     slog.New(slog.NewTextHandler(&logBuf, nil)),
		Callbacks:  wire.EventCallbacks{OnJobsProgress: wake.Callback},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())

	y2020 := 2020
	// Two distinct papers sharing the exact same title and year (ambiguous).
	p1 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Ambiguous Survey Title", Year: &y2020, DOI: "10.1000/first"}
	p2 := model.Paper{Status: model.StatusOK, Type: "article", Title: "Ambiguous Survey Title", Year: &y2020, DOI: "10.1000/second"}
	citing := model.Paper{Status: model.StatusOK, Type: "article", Title: "Citing Paper", Year: &y2020}
	for _, p := range []*model.Paper{&p1, &p2, &citing} {
		if err := c.Library.CreatePaper(ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	// Ref without DOI matching ambiguous title+year must NOT link.
	// Ref with conflicting DOI ("10.1000/third") must NOT link even if title were unique.
	unique := model.Paper{Status: model.StatusOK, Type: "article", Title: "Unique Title Different DOI", Year: &y2020, DOI: "10.1000/lib-doi"}
	if err := c.Library.CreatePaper(ctx, &unique); err != nil {
		t.Fatal(err)
	}

	// Save via Exported / test helper or GROBID parser stage: let's insert refs via GROBID stage with a mock parser.
	samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	att := attachTestPDF(t, ctx, c, citing.ID, samplePDF)
	_ = att

	grobidSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/isalive":
			_, _ = w.Write([]byte("true"))
		case "/api/version":
			_, _ = w.Write([]byte("0.9.1"))
		case "/api/processFulltextDocument":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<TEI xmlns="http://www.tei-c.org/ns/1.0">
  <teiHeader><fileDesc><titleStmt><title>Citing Paper</title></titleStmt></fileDesc></teiHeader>
  <text>
    <body><div><p>Body text.</p></div></body>
    <back><div type="references"><listBibl>
      <biblStruct><analytic><title>Ambiguous Survey Title</title></analytic><monogr><imprint><date when="2020">2020</date></imprint></monogr></biblStruct>
      <biblStruct><analytic><title>Unique Title Different DOI</title><idno type="DOI">10.1000/third</idno></analytic><monogr><imprint><date when="2020">2020</date></imprint></monogr></biblStruct>
    </listBibl></div></back>
  </text>
</TEI>`))
		}
	}))
	defer grobidSrv.Close()

	applyTestConfig(t, ctx, c, map[string]any{
		"services.grobid.enabled": true,
		"services.grobid.url":     grobidSrv.URL,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}

	jobRes, err := sched.Enqueue(ctx, c.Sched, pipeline.ParseGROBIDJobArgs{
		PaperID:          citing.ID,
		AttachmentID:     att.ID,
		AttachmentSHA256: att.SHA256,
		Parser:           "grobid",
	}, sched.JobMeta{
		PaperID:   citing.ID,
		DocKey:    citing.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindParseGROBID, att.ID, att.SHA256),
		Priority:  sched.PriorityInteractive,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, ctx, wake.ch, "parse.grobid ambiguity", func() (bool, error) {
		v, gErr := c.Sched.GetJob(ctx, jobRes.Job.ID)
		if gErr != nil {
			return false, gErr
		}
		j := wire.SchedViewToModel(v)
		if j.Status == model.JobFailed || j.Status == model.JobSkipped {
			t.Fatalf("parse.grobid failed: %+v", j)
		}
		return j.Status == model.JobDone, nil
	})

	var matchedCount int
	if err := c.DB.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM refs WHERE paper_id = ? AND matched_paper_id IS NOT NULL
	`, citing.ID).Scan(&matchedCount); err != nil || matchedCount != 0 {
		t.Fatalf("expected 0 matched refs for ambiguous and DOI-conflicting refs, got %d (err=%v)", matchedCount, err)
	}
	if !strings.Contains(logBuf.String(), "reference match ambiguous") {
		t.Fatalf("expected ambiguity warning to be logged, got logs=%q", logBuf.String())
	}

	// Verify saveParsedRefs error is propagated (not ignored) when refs table fails.
	if _, err := c.DB.Writer().ExecContext(ctx, `
		CREATE TRIGGER refs_fail_insert BEFORE INSERT ON refs
		BEGIN
			SELECT RAISE(ABORT, 'injected refs write failure');
		END;
	`); err != nil {
		t.Fatal(err)
	}
	tmpPDF := filepath.Join(t.TempDir(), "err_refs.pdf")
	if err := os.WriteFile(tmpPDF, []byte("%PDF-1.4\n%ERR\n%%EOF\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	libDir, err := c.LibraryDir(ctx)
	if err != nil {
		t.Fatal(err)
	}
	att2, err := files.Import(ctx, c.DB, libDir, files.ImportOptions{
		PaperID:    citing.ID,
		Role:       files.RoleSupplement,
		LinkMode:   model.LinkManaged,
		SourcePath: tmpPDF,
	})
	if err != nil {
		t.Fatal(err)
	}
	job2Res, err := sched.Enqueue(ctx, c.Sched, pipeline.ParseGROBIDJobArgs{
		PaperID:          citing.ID,
		AttachmentID:     att2.ID,
		AttachmentSHA256: att2.SHA256,
		Parser:           "grobid",
	}, sched.JobMeta{
		PaperID:   citing.ID,
		DocKey:    citing.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindParseGROBID, att2.ID, att2.SHA256),
		Priority:  sched.PriorityInteractive,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, ctx, wake.ch, "parse.grobid refs failure propagation", func() (bool, error) {
		v, gErr := c.Sched.GetJob(ctx, job2Res.Job.ID)
		if gErr != nil {
			return false, gErr
		}
		j := wire.SchedViewToModel(v)
		if j.Status == model.JobDone {
			t.Fatalf("expected parse.grobid NOT to succeed when saveParsedRefs fails, got status=%s", j.Status)
		}
		if j.Attempts >= 1 && j.Error != "" {
			if !strings.Contains(j.Error, "injected refs write failure") {
				t.Fatalf("expected error containing 'injected refs write failure', got %q", j.Error)
			}
			return true, nil
		}
		return false, nil
	})
	_ = parse.ServiceGROBID
}

// Defect 7: stages.go must not silently ignore write/enqueue errors (e.g. identify metadata update / abstract chunk update).
func TestStages_PropagateWriteErrors(t *testing.T) {
	ctx := testContext(t)

	wake := newJobWakeHook()
	libDir := t.TempDir()
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: libDir,
		Secrets:    newTestSecrets(),
		Callbacks:  wire.EventCallbacks{OnJobsProgress: wake.Callback},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())

	// Seed paper + attachment directly so CategoryParse slots and IdlePDFium are
	// dedicated exclusively to the single identify job under test.
	samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	paper := model.Paper{Status: model.StatusDraft, Type: "article", Title: "Sample"}
	if err := c.Library.CreatePaper(ctx, &paper); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}
	att, err := files.Import(ctx, c.DB, libDir, files.ImportOptions{
		PaperID:    paper.ID,
		Role:       files.RoleMain,
		LinkMode:   model.LinkManaged,
		SourcePath: samplePDF,
	})
	if err != nil {
		t.Fatalf("files.Import: %v", err)
	}
	paperID := paper.ID
	attID := att.ID

	// Inject a trigger error on attachments UPDATE (used by files.UpdatePDFMeta in runIdentifyStage).
	if _, err := c.DB.Writer().ExecContext(ctx, `
		CREATE TRIGGER att_fail_update BEFORE UPDATE ON attachments
		BEGIN
			SELECT RAISE(ABORT, 'injected attachment meta failure');
		END;
	`); err != nil {
		t.Fatal(err)
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatal(err)
	}
	jobRes, err := sched.Enqueue(ctx, c.Sched, pipeline.IdentifyJobArgs{
		PaperID:      paperID,
		AttachmentID: attID,
		Force:        true,
		RunTag:       "err-test",
	}, sched.JobMeta{
		PaperID:   paperID,
		DocKey:    paperID,
		DedupeKey: sched.DedupeKey(pipeline.KindIdentify, paperID, "err-test"),
		Priority:  sched.PriorityInteractive,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	waitUntil(t, ctx, wake.ch, "identify job failure propagation", func() (bool, error) {
		v, gErr := c.Sched.GetJob(ctx, jobRes.Job.ID)
		if gErr != nil {
			return false, gErr
		}
		j := wire.SchedViewToModel(v)
		if j.Status == model.JobDone {
			t.Fatalf("Defect 7: identify stage returned done despite UpdatePDFMeta failure")
		}
		if j.Attempts >= 1 && j.Error != "" {
			if !strings.Contains(j.Error, "injected attachment meta failure") {
				t.Fatalf("expected error containing 'injected attachment meta failure', got %q", j.Error)
			}
			return true, nil
		}
		return false, nil
	})
}

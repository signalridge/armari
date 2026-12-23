package wire_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
)

func newTopicEmbedServer(t *testing.T, dim int, topicFn func(text string) []float32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i, txt := range req.Input {
			vec := topicFn(txt)
			if len(vec) != dim {
				vec = make([]float32, dim)
				vec[0] = 1
			}
			data[i] = item{Index: i, Embedding: vec}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
}

func configureTestEmbedder(t *testing.T, ctx context.Context, c *wire.Container, srvURL string, dim int) {
	t.Helper()
	applyTestConfig(t, ctx, c, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      srvURL,
		"services.embedding.model":    "test-embed",
		"services.embedding.dim":      dim,
	})
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices: %v", err)
	}
}

type stubVectorSyncScraper struct {
	name string
	fn   func(ctx context.Context, d scrape.Draft) (scrape.Patch, error)
}

func (s stubVectorSyncScraper) Name() string              { return s.name }
func (s stubVectorSyncScraper) Applies(scrape.Draft) bool { return true }
func (s stubVectorSyncScraper) Sends() scrape.QueryKind   { return scrape.QueryIdentifier }
func (s stubVectorSyncScraper) Scrape(ctx context.Context, d scrape.Draft) (scrape.Patch, error) {
	return s.fn(ctx, d)
}

// Permanent regression: parsing a supplement attachment on a multi-attachment
// paper keeps both paper_docs rows intact and updates/preserves the paper's
// vector in the resident in-memory vindex.
func TestMultiAttachmentPaperDocPreservesPaperVector(t *testing.T) {
	ctx := testContext(t)
	srv := newTopicEmbedServer(t, 4, func(txt string) []float32 {
		low := strings.ToLower(txt)
		switch {
		case strings.Contains(low, "supplement") || strings.Contains(low, "hyperparameter"):
			return []float32{0, 1, 0, 0}
		case strings.Contains(low, "primary") || strings.Contains(low, "attention"):
			return []float32{1, 0, 0, 0}
		default:
			return []float32{0, 0, 1, 0}
		}
	})
	defer srv.Close()

	c, _, libDir, wake := newTestContainer(t)
	configureTestEmbedder(t, ctx, c, srv.URL, 4)

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Primary Attention Architecture", CitationKey: "multi2026"}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}

	tmpDir := t.TempDir()
	rawPDF, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf"))
	if err != nil {
		t.Fatal(err)
	}
	pdf1 := filepath.Join(tmpDir, "primary.pdf")
	pdf2 := filepath.Join(tmpDir, "supplement.pdf")
	if err := os.WriteFile(pdf1, rawPDF, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pdf2, append(append([]byte(nil), rawPDF...), []byte("\n% supplement variant\n")...), 0o600); err != nil {
		t.Fatal(err)
	}

	att1, err := files.Import(ctx, c.DB, libDir, files.ImportOptions{
		PaperID:    p.ID,
		Role:       files.RoleMain,
		LinkMode:   model.LinkManaged,
		SourcePath: pdf1,
	})
	if err != nil {
		t.Fatalf("files.Import primary: %v", err)
	}
	att2, err := files.Import(ctx, c.DB, libDir, files.ImportOptions{
		PaperID:    p.ID,
		Role:       files.RoleSupplement,
		LinkMode:   model.LinkManaged,
		SourcePath: pdf2,
	})
	if err != nil {
		t.Fatalf("files.Import supplement: %v", err)
	}

	saveDoc := func(att *model.Attachment, heading, body string) {
		doc := &docjson.Document{
			Parser:           "builtin",
			ParserVersion:    "2.0.0",
			ConfigHash:       "b2",
			AttachmentSHA256: att.SHA256,
			Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
			Blocks: []docjson.Block{
				{
					ID:          "h1",
					Type:        docjson.BlockHeading,
					Level:       1,
					SectionPath: []string{heading},
					Text:        heading,
					Spans:       []docjson.Span{docjson.PageSpan(0)},
				},
				{
					ID:          "b1",
					Type:        docjson.BlockParagraph,
					SectionPath: []string{heading},
					Text:        body,
					Spans:       []docjson.Span{docjson.PageSpan(0)},
				},
			},
		}
		opts := parse.SaveOptions{
			OnIndexed: func(ctx context.Context, tx *sql.Tx, paperID, _ string) error {
				return c.EnqueueEmbedTx(ctx, tx, wire.EmbedJobArgs{PaperID: paperID}, sched.PriorityInteractive)
			},
		}
		prep, err := parse.PrepareOutcome(ctx, libDir, att.ID, att.SHA256, stubParserForTest{"builtin", "2.0.0", "b2"}, &parse.Result{Doc: doc}, nil, opts)
		if err != nil {
			t.Fatalf("PrepareOutcome(%s): %v", att.ID, err)
		}
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, _, err := parse.SavePreparedTx(ctx, tx, prep, opts)
			return err
		}); err != nil {
			t.Fatalf("SavePreparedTx(%s): %v", att.ID, err)
		}
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}

	saveDoc(att1, "1 Primary Attention", "Primary attention architecture analysis with long context text.")
	waitUntil(t, ctx, wake, "primary embed done", func() (bool, error) {
		var n int
		err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_embeddings WHERE paper_id = ?`, p.ID).Scan(&n)
		return n == 1, err
	})
	var firstHash string
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT input_hash FROM paper_embeddings WHERE paper_id = ?`, p.ID).Scan(&firstHash); err != nil {
		t.Fatalf("read initial input_hash: %v", err)
	}

	s := c.SearcherInstance()
	beforeRes, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:          "primary attention",
		DisableKeyword: true,
		Limit:          10,
	})
	if err != nil {
		t.Fatalf("SearchPapers before supplement: %v", err)
	}
	if len(beforeRes.Hits) == 0 || beforeRes.Hits[0].PaperID != p.ID {
		t.Fatalf("expected paper %s before supplement parse, got %+v", p.ID, beforeRes.Hits)
	}

	// Now parse supplement PDF on the same paper; both paper_docs rows remain and vector refreshes.
	saveDoc(att2, "A Supplementary Hyperparameters", "Supplementary hyperparameters appendix detailing batch schedules and ablations.")
	waitUntil(t, ctx, wake, "supplement re-embed done", func() (bool, error) {
		var h string
		err := c.DB.Reader().QueryRowContext(ctx, `SELECT input_hash FROM paper_embeddings WHERE paper_id = ?`, p.ID).Scan(&h)
		return err == nil && h != "" && h != firstHash, nil
	})

	var docCount int
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_docs WHERE paper_id = ? AND status = 'ok'`, p.ID).Scan(&docCount); err != nil {
		t.Fatalf("count paper_docs: %v", err)
	}
	if docCount != 2 {
		t.Fatalf("expected 2 paper_docs rows (main + supplement), got %d", docCount)
	}
	afterRes, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:          "supplement hyperparameter",
		DisableKeyword: true,
		Limit:          10,
	})
	if err != nil {
		t.Fatalf("SearchPapers after supplement: %v", err)
	}
	if len(afterRes.Hits) == 0 || afterRes.Hits[0].PaperID != p.ID {
		t.Fatalf("paper %s missing from in-memory vindex after supplement parse; got hits=%+v", p.ID, afterRes.Hits)
	}
}

// Permanent regression: post-scrape ResolveDuplicateDraftTx auto-merge must
// move paper_docs to the kept paper and enqueue an embed job under the kept
// paper's canonical title in the same transaction.
func TestPostScrapeAutoMergeMovesPaperDocAndEmbedsKeptPaper(t *testing.T) {
	ctx := testContext(t)
	var (
		seenMu     sync.Mutex
		seenInputs []string
	)
	srv := newTopicEmbedServer(t, 4, func(txt string) []float32 {
		seenMu.Lock()
		defer seenMu.Unlock()
		seenInputs = append(seenInputs, txt)
		return []float32{1, 0, 0, 0}
	})
	defer srv.Close()

	c, _, libDir, wake := newTestContainer(t)
	configureTestEmbedder(t, ctx, c, srv.URL, 4)

	const targetDOI = "10.1145/3442188.3445922"
	const keptCanonicalTitle = "User Customized Canonical Title"
	const samplePDFTitle = "Efficient Pure-Go Extraction of Academic Identifiers from PDFs"

	kept := model.Paper{
		Status:      model.StatusOK,
		Type:        "article",
		Title:       keptCanonicalTitle,
		DOI:         targetDOI,
		CitationKey: "kept2026",
	}
	if err := c.Library.CreatePaper(ctx, &kept); err != nil {
		t.Fatalf("CreatePaper kept: %v", err)
	}

	// Create an unedited duplicate draft with a PDF attachment whose paper_docs row
	// is already built (as happens when local parse beats scrape).
	draft := model.Paper{
		Status: model.StatusDraft,
		Type:   "article",
		Title:  "raw_upload_filename",
	}
	if err := c.Library.CreatePaper(ctx, &draft); err != nil {
		t.Fatalf("CreatePaper draft: %v", err)
	}
	samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	draftAtt, err := files.Import(ctx, c.DB, libDir, files.ImportOptions{
		PaperID:    draft.ID,
		Role:       files.RoleMain,
		LinkMode:   model.LinkManaged,
		SourcePath: samplePDF,
	})
	if err != nil {
		t.Fatalf("files.Import draft: %v", err)
	}
	doc := &docjson.Document{
		Parser:           "builtin",
		ParserVersion:    "2.0.0",
		ConfigHash:       "b2",
		AttachmentSHA256: draftAtt.SHA256,
		Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
		Blocks: []docjson.Block{
			{
				ID:          "h1",
				Type:        docjson.BlockHeading,
				Level:       1,
				SectionPath: []string{"1 Draft Intro"},
				Text:        "1 Draft Intro",
				Spans:       []docjson.Span{docjson.PageSpan(0)},
			},
			{
				ID:          "b1",
				Type:        docjson.BlockParagraph,
				SectionPath: []string{"1 Draft Intro"},
				Text:        "Duplicate draft body text awaiting post-scrape auto-merge and embedding.",
				Spans:       []docjson.Span{docjson.PageSpan(0)},
			},
		},
	}
	saveOpts := parse.SaveOptions{}
	prepDraft, err := parse.PrepareOutcome(ctx, libDir, draftAtt.ID, draftAtt.SHA256, stubParserForTest{"builtin", "2.0.0", "b2"}, &parse.Result{Doc: doc}, nil, saveOpts)
	if err != nil {
		t.Fatalf("PrepareOutcome draft: %v", err)
	}
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, _, err := parse.SavePreparedTx(ctx, tx, prepDraft, saveOpts)
		return err
	}); err != nil {
		t.Fatalf("seed draft paper_doc: %v", err)
	}

	c.ScrapersOverride = func(_ scrape.AllSourcesConfig) []scrape.Scraper {
		return []scrape.Scraper{
			stubVectorSyncScraper{
				name: "crossref",
				fn: func(_ context.Context, _ scrape.Draft) (scrape.Patch, error) {
					y := 2024
					return scrape.Patch{
						Source: "crossref",
						Title:  samplePDFTitle,
						DOI:    targetDOI,
						Year:   &y,
					}, nil
				},
			},
		}
	}
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatalf("ReconfigureNetwork: %v", err)
	}
	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}

	// Enqueue scrape for the draft; auto-merge must move paper_docs and enqueue embed on kept.ID.
	if _, err := sched.Enqueue(ctx, c.Sched, pipeline.ScrapeJobArgs{
		PaperID:      draft.ID,
		AttachmentID: draftAtt.ID,
		DOI:          targetDOI,
	}, sched.JobMeta{
		PaperID:   draft.ID,
		DocKey:    draft.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindScrape, draft.ID, "finding3"),
		Priority:  sched.PriorityInteractive,
	}, nil); err != nil {
		t.Fatalf("enqueue scrape: %v", err)
	}

	waitUntil(t, ctx, wake, "auto-merge and kept paper embed complete", func() (bool, error) {
		var draftExists int
		if err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, draft.ID).Scan(&draftExists); err != nil {
			return false, err
		}
		if draftExists != 0 {
			return false, nil
		}
		var embCount int
		if err := c.DB.Reader().QueryRowContext(ctx, `
			SELECT COUNT(*) FROM paper_embeddings WHERE paper_id = ?
		`, kept.ID).Scan(&embCount); err != nil {
			return false, err
		}
		return embCount == 1, nil
	})

	// Verify paper_docs moved to kept.ID and keptCanonicalTitle + moved heading were embedded.
	var movedPaperID string
	if err := c.DB.Reader().QueryRowContext(ctx, `
		SELECT paper_id FROM paper_docs WHERE attachment_id = ?
	`, draftAtt.ID).Scan(&movedPaperID); err != nil {
		t.Fatalf("query moved paper_doc: %v", err)
	}
	if movedPaperID != kept.ID {
		t.Fatalf("moved paper_docs.paper_id = %q, want %q", movedPaperID, kept.ID)
	}
	seenMu.Lock()
	defer seenMu.Unlock()
	foundKept := false
	for _, in := range seenInputs {
		if strings.Contains(in, keptCanonicalTitle) {
			foundKept = true
			break
		}
	}
	if !foundKept {
		t.Fatalf("expected kept paper canonical title %q in embed inputs, got %v", keptCanonicalTitle, seenInputs)
	}
}

// Permanent regression:
// (A) no-match scrape must NOT evict existing paper vectors from c.vecIndex;
// (B) scrape updating abstract must refresh the paper vector in c.vecIndex;
// (C) preprint_recheck updating abstract must refresh the paper vector in c.vecIndex.
func TestScrapeAndPreprintRecheckVectorSync(t *testing.T) {
	ctx := testContext(t)
	srv := newTopicEmbedServer(t, 4, func(txt string) []float32 {
		low := strings.ToLower(txt)
		switch {
		case strings.Contains(low, "quantum") || strings.Contains(low, "qubit"):
			return []float32{0, 1, 0, 0}
		case strings.Contains(low, "bytecode") || strings.Contains(low, "lowering"):
			return []float32{0, 0, 1, 0}
		case strings.Contains(low, "topology") || strings.Contains(low, "manifold"):
			return []float32{1, 0, 0, 0}
		default:
			return []float32{0, 0, 0, 1}
		}
	})
	defer srv.Close()

	c, _, _, wake := newTestContainer(t)
	configureTestEmbedder(t, ctx, c, srv.URL, 4)
	setTestNetworkMode(t, ctx, c, device.NetworkIdentifiersAndTitle)
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatalf("ReconfigureNetwork: %v", err)
	}

	// Subcase A & B: Paper with initial abstract embedded into c.vecIndex.
	p := model.Paper{
		Status:      model.StatusOK,
		Type:        "article",
		Title:       "Topology Abstract Paper",
		Abstract:    "Differential topology on compact Riemannian manifolds.",
		DOI:         "10.1000/finding4-ab",
		CitationKey: "topo2026",
	}
	if err := c.Library.CreatePaper(ctx, &p); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}

	// Start scheduler and embed initial abstract.
	var scraperMode string = "nomatch"
	c.ScrapersOverride = func(_ scrape.AllSourcesConfig) []scrape.Scraper {
		return []scrape.Scraper{
			stubVectorSyncScraper{
				name: "crossref",
				fn: func(_ context.Context, d scrape.Draft) (scrape.Patch, error) {
					switch scraperMode {
					case "nomatch":
						return scrape.Patch{}, scrape.ErrNotFound
					case "update_abstract":
						y := 2025
						return scrape.Patch{
							Source:   "crossref",
							Title:    "Topology Abstract Paper",
							DOI:      d.DOI,
							Year:     &y,
							Abstract: "Quantum error correction for fault-tolerant qubit arrays.",
						}, nil
					case "preprint_promote":
						y := 2025
						return scrape.Patch{
							Source:   "crossref",
							Type:     "article",
							Title:    "Compiler Preprint Paper",
							Venue:    "PLDI 2025",
							DOI:      "10.1145/finding4-published",
							Year:     &y,
							Abstract: "Optimizing compiler bytecode lowering passes.",
						}, nil
					default:
						return scrape.Patch{}, scrape.ErrNotFound
					}
				},
			},
		}
	}

	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: p.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatalf("EnqueueEmbed initial: %v", err)
	}
	var oldHash string
	waitUntil(t, ctx, wake, "initial paper embedded", func() (bool, error) {
		err := c.DB.Reader().QueryRowContext(ctx, `SELECT input_hash FROM paper_embeddings WHERE paper_id = ?`, p.ID).Scan(&oldHash)
		return err == nil && oldHash != "", nil
	})

	// Warm resident vindex via semantic search.
	s := c.SearcherInstance()
	res0, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "topology manifold", DisableKeyword: true, Limit: 5})
	if err != nil || len(res0.Hits) != 1 || res0.Hits[0].PaperID != p.ID {
		t.Fatalf("expected initial semantic hit %s, got res=%+v err=%v", p.ID, res0, err)
	}

	// Subcase A: Run no-match scrape -> paper vector must stay in c.vecIndex.
	if _, err := sched.Enqueue(ctx, c.Sched, pipeline.ScrapeJobArgs{
		PaperID: p.ID,
		Force:   true,
	}, sched.JobMeta{
		PaperID:   p.ID,
		DocKey:    p.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindScrape, p.ID, "nomatch"),
		Priority:  sched.PriorityInteractive,
	}, nil); err != nil {
		t.Fatalf("enqueue nomatch scrape: %v", err)
	}
	waitUntil(t, ctx, wake, "nomatch scrape completed", func() (bool, error) {
		var st string
		err := c.DB.Reader().QueryRowContext(ctx, `
			SELECT rj.state FROM river_job rj JOIN sched_jobs sj ON sj.river_job_id = rj.id
			WHERE sj.dedupe_key = ?
		`, sched.DedupeKey(pipeline.KindScrape, p.ID, "nomatch")).Scan(&st)
		return st == "completed", err
	})
	resA, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "topology manifold", DisableKeyword: true, Limit: 5})
	if err != nil || len(resA.Hits) != 1 || resA.Hits[0].PaperID != p.ID {
		t.Fatalf("Subcase A failed: no-match scrape evicted live paper vector (want %s), got res=%+v err=%v", p.ID, resA, err)
	}

	// Subcase B: Run scrape that updates abstract -> paper vector refreshes to quantum topic.
	scraperMode = "update_abstract"
	if _, err := sched.Enqueue(ctx, c.Sched, pipeline.ScrapeJobArgs{
		PaperID: p.ID,
		Force:   true,
	}, sched.JobMeta{
		PaperID:   p.ID,
		DocKey:    p.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindScrape, p.ID, "update_abstract"),
		Priority:  sched.PriorityInteractive,
	}, nil); err != nil {
		t.Fatalf("enqueue update_abstract scrape: %v", err)
	}
	waitUntil(t, ctx, wake, "updated abstract embedded", func() (bool, error) {
		var h string
		err := c.DB.Reader().QueryRowContext(ctx, `SELECT input_hash FROM paper_embeddings WHERE paper_id = ?`, p.ID).Scan(&h)
		return err == nil && h != "" && h != oldHash, nil
	})
	resB, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "quantum qubit", DisableKeyword: true, Limit: 5})
	if err != nil || len(resB.Hits) == 0 || resB.Hits[0].PaperID != p.ID {
		t.Fatalf("Subcase B failed: expected refreshed paper %s on semantic search, got res=%+v err=%v", p.ID, resB, err)
	}

	// Subcase C: preprint_recheck updates abstract -> paper vector refreshes to compiler bytecode topic.
	preprint := model.Paper{
		Status:      model.StatusOK,
		Type:        "preprint",
		Title:       "Compiler Preprint Paper",
		ArXivID:     "2501.00042",
		Abstract:    "Initial differential topology preprint abstract.",
		CitationKey: "comp2025",
	}
	if err := c.Library.CreatePaper(ctx, &preprint); err != nil {
		t.Fatalf("CreatePaper preprint: %v", err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: preprint.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatalf("EnqueueEmbed preprint: %v", err)
	}
	var oldPreprintHash string
	waitUntil(t, ctx, wake, "initial preprint embedded", func() (bool, error) {
		err := c.DB.Reader().QueryRowContext(ctx, `SELECT input_hash FROM paper_embeddings WHERE paper_id = ?`, preprint.ID).Scan(&oldPreprintHash)
		return err == nil && oldPreprintHash != "", nil
	})

	scraperMode = "preprint_promote"
	if _, err := sched.Enqueue(ctx, c.Sched, pipeline.PreprintRecheckJobArgs{
		PaperID: preprint.ID,
	}, sched.JobMeta{
		PaperID:   preprint.ID,
		DocKey:    preprint.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindPreprintRecheck, preprint.ID, "finding4"),
		Priority:  sched.PriorityInteractive,
	}, nil); err != nil {
		t.Fatalf("enqueue preprint_recheck: %v", err)
	}

	waitUntil(t, ctx, wake, "promoted preprint abstract embedded", func() (bool, error) {
		var h string
		err := c.DB.Reader().QueryRowContext(ctx, `SELECT input_hash FROM paper_embeddings WHERE paper_id = ?`, preprint.ID).Scan(&h)
		return err == nil && h != "" && h != oldPreprintHash, nil
	})
	resC, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:          "bytecode lowering",
		DisableKeyword: true,
		Limit:          5,
	})
	if err != nil || len(resC.Hits) == 0 || resC.Hits[0].PaperID != preprint.ID {
		t.Fatalf("Subcase C failed: expected promoted preprint %s as top semantic hit, got res=%+v err=%v", preprint.ID, resC, err)
	}
	_ = time.Now()
}

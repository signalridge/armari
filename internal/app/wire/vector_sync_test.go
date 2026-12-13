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
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/chunk"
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

type noopParseEnqueuer struct{}

func (noopParseEnqueuer) EnqueueChunkJobTx(context.Context, *sql.Tx, string, string, string, string, string, string, string, int64) error {
	return nil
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

// Permanent regression: chunking a supplement attachment on a multi-attachment
// paper must NOT evict sibling attachments' vectors from the resident in-memory vindex.
func TestMultiAttachmentChunkPreservesSiblingVectors(t *testing.T) {
	ctx := testContext(t)
	srv := newTopicEmbedServer(t, 4, func(txt string) []float32 {
		low := strings.ToLower(txt)
		switch {
		case strings.Contains(low, "primary") || strings.Contains(low, "attention"):
			return []float32{1, 0, 0, 0}
		case strings.Contains(low, "supplement") || strings.Contains(low, "hyperparameter"):
			return []float32{0, 1, 0, 0}
		default:
			return []float32{0, 0, 1, 0}
		}
	})
	defer srv.Close()

	c, _, libDir, wake := newTestContainer(t)
	configureTestEmbedder(t, ctx, c, srv.URL, 4)

	p := model.Paper{Status: model.StatusOK, Type: "article", Title: "Multi Attachment Paper", CitationKey: "multi2026"}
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

	saveDoc := func(att *model.Attachment, body string) string {
		doc := &docjson.Document{
			Parser:           "builtin",
			ParserVersion:    "1.0.0",
			ConfigHash:       "b1",
			AttachmentSHA256: att.SHA256,
			Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
			Blocks: []docjson.Block{{
				ID:          "b1",
				Type:        docjson.BlockParagraph,
				SectionPath: []string{"1 Intro"},
				Text:        body,
				Spans:       []docjson.Span{docjson.PageSpan(0)},
			}},
		}
		opts := parse.SaveOptions{JobEnqueuer: noopParseEnqueuer{}}
		prep, err := parse.PrepareOutcome(ctx, libDir, att.ID, att.SHA256, stubParserForTest{"builtin", "1.0.0", "b1"}, &parse.Result{Doc: doc}, nil, opts)
		if err != nil {
			t.Fatalf("PrepareOutcome(%s): %v", att.ID, err)
		}
		var docID string
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			pd, _, err := parse.SavePreparedTx(ctx, tx, prep, opts)
			if err != nil {
				return err
			}
			docID = pd.ID
			return nil
		}); err != nil {
			t.Fatalf("SavePreparedTx(%s): %v", att.ID, err)
		}
		return docID
	}

	doc1ID := saveDoc(att1, "Primary attention architecture analysis with long context text for chunking stability.")
	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}

	// Enqueue chunk for primary PDF and wait for embed completion.
	if _, err := sched.Enqueue(ctx, c.Sched, pipeline.ChunkJobArgs{
		PaperID:      p.ID,
		AttachmentID: att1.ID,
		DocID:        doc1ID,
	}, sched.JobMeta{
		PaperID:   p.ID,
		DocKey:    p.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindChunk, att1.ID, doc1ID),
		Priority:  sched.PriorityInteractive,
	}, nil); err != nil {
		t.Fatalf("enqueue chunk1: %v", err)
	}
	waitUntil(t, ctx, wake, "primary chunk+embed done", func() (bool, error) {
		var n int
		err := c.DB.Reader().QueryRowContext(ctx, `
			SELECT COUNT(*) FROM embeddings e JOIN chunks ch ON ch.id = e.chunk_id
			WHERE ch.attachment_id = ?
		`, att1.ID).Scan(&n)
		return n >= 1, err
	})

	var primaryChunkID int64
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT id FROM chunks WHERE attachment_id = ? LIMIT 1`, att1.ID).Scan(&primaryChunkID); err != nil {
		t.Fatalf("read primaryChunkID: %v", err)
	}

	// Warm in-memory vector index via semantic search and verify primary chunk is hit.
	s := c.SearcherInstance()
	beforeRes, err := s.SearchPassages(ctx, search.PassageSearchRequest{
		Query:          "primary attention",
		DisableKeyword: true,
		Limit:          10,
	})
	if err != nil {
		t.Fatalf("SearchPassages before supplement: %v", err)
	}
	if len(beforeRes.Hits) == 0 || beforeRes.Hits[0].ChunkID != primaryChunkID {
		t.Fatalf("expected primaryChunkID %d before supplement chunking, got %+v", primaryChunkID, beforeRes.Hits)
	}

	// Now save & chunk supplement PDF on the same paper.
	doc2ID := saveDoc(att2, "Supplementary hyperparameters appendix detailing batch schedules and ablations.")
	if _, err := sched.Enqueue(ctx, c.Sched, pipeline.ChunkJobArgs{
		PaperID:      p.ID,
		AttachmentID: att2.ID,
		DocID:        doc2ID,
	}, sched.JobMeta{
		PaperID:   p.ID,
		DocKey:    p.ID,
		DedupeKey: sched.DedupeKey(pipeline.KindChunk, att2.ID, doc2ID),
		Priority:  sched.PriorityInteractive,
	}, nil); err != nil {
		t.Fatalf("enqueue chunk2: %v", err)
	}
	waitUntil(t, ctx, wake, "supplement chunk+embed done", func() (bool, error) {
		var n int
		err := c.DB.Reader().QueryRowContext(ctx, `
			SELECT COUNT(*) FROM embeddings e JOIN chunks ch ON ch.id = e.chunk_id
			WHERE ch.attachment_id = ?
		`, att2.ID).Scan(&n)
		return n >= 1, err
	})

	// Primary PDF chunk must STILL be present in the resident in-memory vector index!
	afterRes, err := s.SearchPassages(ctx, search.PassageSearchRequest{
		Query:          "primary attention",
		DisableKeyword: true,
		Limit:          10,
	})
	if err != nil {
		t.Fatalf("SearchPassages after supplement: %v", err)
	}
	foundPrimary := false
	for _, h := range afterRes.Hits {
		if h.ChunkID == primaryChunkID {
			foundPrimary = true
			break
		}
	}
	if !foundPrimary {
		t.Fatalf("primary chunk %d was evicted from in-memory vindex when supplement was chunked; got hits=%+v", primaryChunkID, afterRes.Hits)
	}
}

// Permanent regression: post-scrape ResolveDuplicateDraftTx auto-merge must
// recompute content_hash for moved chunks under the kept paper's canonical title and
// enqueue an embed job for the kept paper in the same transaction.
func TestPostScrapeAutoMergeRecomputesContentHashAndEmbedsKeptPaper(t *testing.T) {
	ctx := testContext(t)
	srv := newTopicEmbedServer(t, 4, func(txt string) []float32 {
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

	// Create an unedited duplicate draft with a PDF attachment whose chunks are already built
	// under the draft's filename title (as happens when local parse->chunk beats scrape).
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
		ParserVersion:    "1.0.0",
		ConfigHash:       "b1",
		AttachmentSHA256: draftAtt.SHA256,
		Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
		Blocks: []docjson.Block{{
			ID:          "b1",
			Type:        docjson.BlockParagraph,
			SectionPath: []string{"1 Intro"},
			Text:        "Duplicate draft body text awaiting post-scrape auto-merge and embedding.",
			Spans:       []docjson.Span{docjson.PageSpan(0)},
		}},
	}
	saveOpts := parse.SaveOptions{JobEnqueuer: noopParseEnqueuer{}}
	prepDraft, err := parse.PrepareOutcome(ctx, libDir, draftAtt.ID, draftAtt.SHA256, stubParserForTest{"builtin", "1.0.0", "b1"}, &parse.Result{Doc: doc}, nil, saveOpts)
	if err != nil {
		t.Fatalf("PrepareOutcome draft: %v", err)
	}
	var draftDocID string
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		pd, _, err := parse.SavePreparedTx(ctx, tx, prepDraft, saveOpts)
		if err != nil {
			return err
		}
		draftDocID = pd.ID
		ids, err := chunk.ChunkDocTx(ctx, tx, draftDocID, doc, chunk.Options{})
		if err != nil {
			return err
		}
		for _, id := range ids {
			h := chunk.ContentHash(draft.Title, "1 Intro", doc.Blocks[0].Text)
			if _, err := tx.ExecContext(ctx, `UPDATE chunks SET content_hash = ? WHERE id = ?`, h, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed draft doc+chunks: %v", err)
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

	// Enqueue scrape for the draft; auto-merge must refresh content_hash and enqueue embed on kept.ID.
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
			SELECT COUNT(*) FROM embeddings e
			JOIN chunks ch ON ch.id = e.chunk_id
			WHERE ch.paper_id = ? AND ch.attachment_id = ?
		`, kept.ID, draftAtt.ID).Scan(&embCount); err != nil {
			return false, err
		}
		return embCount >= 1, nil
	})

	// Verify moved chunk's content_hash matches keptCanonicalTitle (not draft.Title or samplePDFTitle).
	var gotHash, gotSec, gotText string
	if err := c.DB.Reader().QueryRowContext(ctx, `
		SELECT content_hash, section_path, text FROM chunks
		WHERE paper_id = ? AND attachment_id = ? LIMIT 1
	`, kept.ID, draftAtt.ID).Scan(&gotHash, &gotSec, &gotText); err != nil {
		t.Fatalf("query moved chunk: %v", err)
	}
	wantHash := chunk.ContentHash(keptCanonicalTitle, gotSec, gotText)
	if gotHash != wantHash {
		t.Fatalf("moved chunk content_hash = %q, want %q for kept title %q", gotHash, wantHash, keptCanonicalTitle)
	}
}

// Permanent regression:
// (A) no-match scrape must NOT evict existing abstract vectors from c.vecIndex;
// (B) scrape updating abstract must evict the old abstract vector and enqueue embed for the new abstract;
// (C) preprint_recheck updating abstract must evict the old abstract vector and enqueue embed for the new abstract.
func TestScrapeAndPreprintRecheckVectorSync(t *testing.T) {
	ctx := testContext(t)
	srv := newTopicEmbedServer(t, 4, func(txt string) []float32 {
		low := strings.ToLower(txt)
		switch {
		case strings.Contains(low, "topology") || strings.Contains(low, "manifold"):
			return []float32{1, 0, 0, 0}
		case strings.Contains(low, "quantum") || strings.Contains(low, "qubit"):
			return []float32{0, 1, 0, 0}
		case strings.Contains(low, "compiler") || strings.Contains(low, "bytecode"):
			return []float32{0, 0, 1, 0}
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
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := chunk.ReplacePaperAbstractTx(ctx, tx, p.ID, p.Abstract, chunk.Options{})
		return err
	}); err != nil {
		t.Fatalf("seed abstract chunk: %v", err)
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
	waitUntil(t, ctx, wake, "initial abstract embedded", func() (bool, error) {
		var n int
		err := c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM embeddings e JOIN chunks ch ON ch.id = e.chunk_id WHERE ch.paper_id = ?`, p.ID).Scan(&n)
		return n == 1, err
	})
	var oldAbstractChunkID int64
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT id FROM chunks WHERE paper_id = ? AND kind = 'abstract'`, p.ID).Scan(&oldAbstractChunkID); err != nil {
		t.Fatalf("read oldAbstractChunkID: %v", err)
	}

	// Warm resident vindex via semantic search.
	s := c.SearcherInstance()
	res0, err := s.SearchPassages(ctx, search.PassageSearchRequest{Query: "topology manifold", DisableKeyword: true, Limit: 5})
	if err != nil || len(res0.Hits) != 1 || res0.Hits[0].ChunkID != oldAbstractChunkID {
		t.Fatalf("expected initial abstract semantic hit %d, got res=%+v err=%v", oldAbstractChunkID, res0, err)
	}

	// Subcase A: Run no-match scrape -> abstract vector must stay in c.vecIndex.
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
	resA, err := s.SearchPassages(ctx, search.PassageSearchRequest{Query: "topology manifold", DisableKeyword: true, Limit: 5})
	if err != nil || len(resA.Hits) != 1 || resA.Hits[0].ChunkID != oldAbstractChunkID {
		t.Fatalf("Subcase A failed: no-match scrape evicted live abstract vector (want chunk %d), got res=%+v err=%v", oldAbstractChunkID, resA, err)
	}

	// Subcase B: Run scrape that updates abstract -> old abstract chunk evicted & new abstract embedded.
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
	var newAbstractChunkID int64
	waitUntil(t, ctx, wake, "updated abstract embedded", func() (bool, error) {
		var cid int64
		err := c.DB.Reader().QueryRowContext(ctx, `
			SELECT ch.id FROM chunks ch JOIN embeddings e ON e.chunk_id = ch.id
			WHERE ch.paper_id = ? AND ch.kind = 'abstract' AND ch.id != ?
		`, p.ID, oldAbstractChunkID).Scan(&cid)
		if err != nil {
			return false, nil
		}
		newAbstractChunkID = cid
		return true, nil
	})
	resB, err := s.SearchPassages(ctx, search.PassageSearchRequest{Query: "quantum qubit", DisableKeyword: true, Limit: 5})
	if err != nil || len(resB.Hits) == 0 || resB.Hits[0].ChunkID != newAbstractChunkID {
		t.Fatalf("Subcase B failed: expected new abstract chunk %d on semantic search, got res=%+v err=%v", newAbstractChunkID, resB, err)
	}
	for _, h := range resB.Hits {
		if h.ChunkID == oldAbstractChunkID {
			t.Fatalf("Subcase B failed: old abstract chunk %d leaked as ghost hit in vindex", oldAbstractChunkID)
		}
	}

	// Subcase C: preprint_recheck updates abstract -> old abstract chunk evicted & new abstract embedded.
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
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := chunk.ReplacePaperAbstractTx(ctx, tx, preprint.ID, preprint.Abstract, chunk.Options{})
		return err
	}); err != nil {
		t.Fatalf("seed preprint abstract: %v", err)
	}
	if _, err := c.EnqueueEmbed(ctx, wire.EmbedJobArgs{PaperID: preprint.ID}, sched.PriorityInteractive, false); err != nil {
		t.Fatalf("EnqueueEmbed preprint: %v", err)
	}
	var oldPreprintChunkID int64
	waitUntil(t, ctx, wake, "initial preprint abstract embedded", func() (bool, error) {
		err := c.DB.Reader().QueryRowContext(ctx, `
			SELECT ch.id FROM chunks ch JOIN embeddings e ON e.chunk_id = ch.id
			WHERE ch.paper_id = ? AND ch.kind = 'abstract'
		`, preprint.ID).Scan(&oldPreprintChunkID)
		return err == nil && oldPreprintChunkID > 0, nil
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

	var newPreprintChunkID int64
	waitUntil(t, ctx, wake, "promoted preprint abstract embedded", func() (bool, error) {
		var cid int64
		err := c.DB.Reader().QueryRowContext(ctx, `
			SELECT ch.id FROM chunks ch JOIN embeddings e ON e.chunk_id = ch.id
			WHERE ch.paper_id = ? AND ch.kind = 'abstract' AND ch.id != ?
		`, preprint.ID, oldPreprintChunkID).Scan(&cid)
		if err != nil {
			return false, nil
		}
		newPreprintChunkID = cid
		return true, nil
	})
	resC, err := s.SearchPassages(ctx, search.PassageSearchRequest{
		Query:          "compiler bytecode",
		PaperIDs:       []string{preprint.ID},
		DisableKeyword: true,
		Limit:          5,
	})
	if err != nil || len(resC.Hits) == 0 || resC.Hits[0].ChunkID != newPreprintChunkID {
		t.Fatalf("Subcase C failed: expected new preprint abstract chunk %d, got res=%+v err=%v", newPreprintChunkID, resC, err)
	}
	for _, h := range resC.Hits {
		if h.ChunkID == oldPreprintChunkID {
			t.Fatalf("Subcase C failed: old preprint abstract chunk %d leaked as ghost hit in vindex", oldPreprintChunkID)
		}
	}
	_ = time.Now()
}

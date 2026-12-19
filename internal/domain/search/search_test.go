package search_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/migrations"
)

type fakeEmbedder struct {
	modelID      string
	dim          int
	vectors      map[string][]float32
	err          error
	calls        atomic.Int64
	onEmbedQuery func()
}

func (f *fakeEmbedder) ModelID() string { return f.modelID }
func (f *fakeEmbedder) Dim() int        { return f.dim }

func (f *fakeEmbedder) EmbedDocuments(_ context.Context, texts []string) ([][]float32, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = f.vecFor(t)
	}
	return out, nil
}

func (f *fakeEmbedder) EmbedQuery(_ context.Context, text string) ([]float32, error) {
	f.calls.Add(1)
	if f.onEmbedQuery != nil {
		f.onEmbedQuery()
	}
	if f.err != nil {
		return nil, f.err
	}
	return f.vecFor(text), nil
}

func (f *fakeEmbedder) vecFor(text string) []float32 {
	if v, ok := f.vectors[text]; ok {
		n, _ := embed.NormalizeL2(v)
		return n
	}
	v := make([]float32, f.dim)
	v[0] = 1
	return v
}

func unitVec(dim int, weights map[int]float32) []float32 {
	v := make([]float32, dim)
	for idx, w := range weights {
		v[idx] = w
	}
	n, err := embed.NormalizeL2(v)
	if err != nil {
		panic(err)
	}
	return n
}

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "armari.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close db: %v", err)
		}
	})
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	} {
		if _, err := db.Exec(pragma); err != nil {
			t.Fatalf("pragma %q: %v", pragma, err)
		}
	}
	for _, name := range []string{"0001_init.sql", "0002_paper_index.sql"} {
		ddl, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		if _, err := db.Exec(string(ddl)); err != nil {
			t.Fatalf("exec migration %s: %v", name, err)
		}
	}
	return db
}

type seedPaper struct {
	id              string
	seq             int64
	title           string
	abstract        string
	year            *int
	venue           string
	venueShort      string
	citationKey     string
	authors         [][2]string // {given, family}
	tags            []string
	notes           string
	annotationsText string // folded into paper_fts.notes as library does
	extra           string // optional JSON object (e.g. citation_count / retraction)
	private         bool
	deletedAt       *int64
	addedAt         int64
}

type seedAttachment struct {
	id          string
	paperID     string
	role        string
	linkMode    string
	path        string
	contentType string
	sha256      string
	size        int64
	pageCount   int
	state       string
}

type seedAnnotation struct {
	id           string
	attachmentID string
	pageIndex    int
	pageLabel    string
	rects        []model.Rect
	text         string
	comment      string
}

func insertPaper(t *testing.T, db *sql.DB, p seedPaper) {
	t.Helper()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	priv := 0
	if p.private {
		priv = 1
	}
	var del any
	if p.deletedAt != nil {
		del = *p.deletedAt
	}
	var yr any
	if p.year != nil {
		yr = *p.year
	}
	var ckey any
	if p.citationKey != "" {
		ckey = p.citationKey
	}
	extra := p.extra
	if extra == "" {
		extra = "{}"
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO papers (id, seq, status, type, title, abstract, year, venue, venue_short, citation_key, extra, private, added_at, updated_at, deleted_at)
		VALUES (?, ?, 'ok', 'article', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.id, p.seq, p.title, p.abstract, yr, p.venue, p.venueShort, ckey, extra, priv, p.addedAt, p.addedAt, del,
	); err != nil {
		t.Fatalf("insert paper %s: %v", p.id, err)
	}

	var authorNames []string
	for pos, a := range p.authors {
		cid := fmt.Sprintf("cr-%s-%d", p.id, pos)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO creators (id, family, given) VALUES (?, ?, ?)`,
			cid, a[1], a[0],
		); err != nil {
			t.Fatalf("insert creator: %v", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, ?, 'author', ?)`,
			p.id, cid, pos,
		); err != nil {
			t.Fatalf("insert paper_creator: %v", err)
		}
		authorNames = append(authorNames, strings.TrimSpace(a[0]+" "+a[1]))
	}

	for _, tagName := range p.tags {
		var tagID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM tags WHERE name = ?`, tagName).Scan(&tagID)
		if errors.Is(err, sql.ErrNoRows) {
			tagID = "tag-" + tagName
			if _, err := tx.ExecContext(ctx, `INSERT INTO tags (id, name) VALUES (?, ?)`, tagID, tagName); err != nil {
				t.Fatalf("insert tag: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO paper_tags (paper_id, tag_id) VALUES (?, ?)`, p.id, tagID); err != nil {
			t.Fatalf("insert paper_tag: %v", err)
		}
	}

	if p.notes != "" {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO notes (id, paper_id, body_md, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
			"note-"+p.id, p.id, p.notes, p.addedAt, p.addedAt,
		); err != nil {
			t.Fatalf("insert note: %v", err)
		}
	}

	combinedNotes := strings.TrimSpace(p.notes + "\n" + p.annotationsText)
	if err := ftsindex.InsertPaper(ctx, tx, p.seq, ftsindex.PaperDoc{
		Title:    p.title,
		Creators: strings.Join(authorNames, " "),
		Abstract: p.abstract,
		Venue:    strings.TrimSpace(p.venue + " " + p.venueShort),
		Tags:     strings.Join(p.tags, " "),
		Notes:    combinedNotes,
	}); err != nil {
		t.Fatalf("insert paper_fts: %v", err)
	}

	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func insertAttachment(t *testing.T, db *sql.DB, a seedAttachment) {
	t.Helper()
	if a.contentType == "" {
		a.contentType = "application/pdf"
	}
	if a.state == "" {
		a.state = model.StateOK
	}
	if a.linkMode == "" {
		a.linkMode = model.LinkManaged
	}
	if a.role == "" {
		a.role = "main"
	}
	if _, err := db.Exec(`
		INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, state, added_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1000, ?, ?, 1000)`,
		a.id, a.paperID, a.role, a.linkMode, a.path, a.contentType, a.sha256, a.size, a.pageCount, a.state,
	); err != nil {
		t.Fatalf("insert attachment %s: %v", a.id, err)
	}
}

func insertAnnotation(t *testing.T, db *sql.DB, a seedAnnotation) {
	t.Helper()
	rectsBytes, err := json.Marshal(a.rects)
	if err != nil {
		t.Fatal(err)
	}
	if a.rects == nil {
		rectsBytes = []byte("[]")
	}
	if _, err := db.Exec(`
		INSERT INTO annotations (id, attachment_id, type, text, comment, page_index, page_label, rects, sort_index, created_at, updated_at)
		VALUES (?, ?, 'highlight', ?, ?, ?, ?, ?, '00001', 1000, 1000)`,
		a.id, a.attachmentID, a.text, a.comment, a.pageIndex, a.pageLabel, string(rectsBytes),
	); err != nil {
		t.Fatalf("insert annotation %s: %v", a.id, err)
	}
}

func ensureModel(t *testing.T, db *sql.DB, modelID string, dim int) {
	t.Helper()
	if _, err := db.Exec(`
		INSERT OR IGNORE INTO embedding_models (id, provider, name, native_dim, dim, supports_truncation, quantization, query_instruction, active)
		VALUES (?, 'ollama', 'fake-embed', ?, ?, 1, 'int8', '', 1)`,
		modelID, dim, dim,
	); err != nil {
		t.Fatalf("insert embedding_model: %v", err)
	}
}

func insertPaperEmbedding(t *testing.T, db *sql.DB, paperID, modelID string, vec []float32) {
	t.Helper()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	q := embed.QuantizeInt8(vec)
	if err := vindex.UpsertPaperEmbedding(ctx, tx, paperID, modelID, "hash-"+paperID, q, 1000); err != nil {
		t.Fatalf("UpsertPaperEmbedding %s: %v", paperID, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// insertPaperDocBlocks ensures the attachment exists and writes a builtin 2.0
// paper_docs + paper_body_fts entry from blocks.
func insertPaperDocBlocks(t *testing.T, db *sql.DB, paperID, attID string, blocks []docjson.Block, pages ...docjson.Page) {
	t.Helper()
	ctx := context.Background()

	var sha string
	err := db.QueryRowContext(ctx, `SELECT sha256 FROM attachments WHERE id = ?`, attID).Scan(&sha)
	if errors.Is(err, sql.ErrNoRows) {
		sha = fmt.Sprintf("%064x", len(attID)+len(paperID)*31)
		if len(sha) > 64 {
			sha = sha[:64]
		}
		insertAttachment(t, db, seedAttachment{
			id: attID, paperID: paperID, role: "main", linkMode: model.LinkManaged,
			path: paperID + "/" + attID + ".pdf", sha256: sha, size: 1024, pageCount: max(1, len(pages)), state: model.StateOK,
		})
	} else if err != nil {
		t.Fatal(err)
	}

	if len(pages) == 0 {
		maxP := 0
		for _, b := range blocks {
			for _, sp := range b.Spans {
				if sp.Page > maxP {
					maxP = sp.Page
				}
			}
		}
		pages = make([]docjson.Page, maxP+1)
		for i := range pages {
			pages[i] = docjson.Page{Index: i, Width: 612, Height: 792, Label: fmt.Sprintf("%d", i+1)}
		}
	}

	doc := &docjson.Document{
		AttachmentSHA256: sha,
		Parser:           "builtin",
		ParserVersion:    "2.0.0",
		ConfigHash:       "cfg",
		Pages:            pages,
		Blocks:           blocks,
	}
	prep, err := paperdoc.PrepareFromDoc(paperID, attID, sha, doc, 1000)
	if err != nil {
		t.Fatalf("PrepareFromDoc(%s/%s): %v", paperID, attID, err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, _, err := paperdoc.UpsertTx(ctx, tx, prep); err != nil {
		t.Fatalf("UpsertTx(%s/%s): %v", paperID, attID, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func intPtr(v int) *int       { return &v }
func int64Ptr(v int64) *int64 { return &v }

func TestSearchPapers_HybridFiveWayRRFAndDeterminism(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const modelID = "fake/test#d=4"
	ensureModel(t, db, modelID, 4)

	libDir := t.TempDir()

	// P1: strong metadata + strong keyword body + strong paper embedding -> ranks #1.
	insertPaper(t, db, seedPaper{
		id:          "p1",
		seq:         1,
		title:       "SCARF: Self-Supervised Contrastive Learning for Tabular Data",
		abstract:    "We propose contrastive learning for tabular datasets.",
		year:        intPtr(2022),
		venue:       "International Conference on Learning Representations",
		venueShort:  "ICLR",
		citationKey: "bahri2022scarf",
		authors:     [][2]string{{"Dara", "Bahri"}, {"Heinrich", "Jiang"}},
		tags:        []string{"tabular", "表格"},
		extra:       `{"citation_count": 420}`,
		addedAt:     1000,
	})
	insertAttachment(t, db, seedAttachment{
		id: "att1", paperID: "p1", role: "main", linkMode: model.LinkManaged,
		path: "p1/scarf.pdf", sha256: strings.Repeat("a", 64), size: 1234, pageCount: 16, state: model.StateOK,
	})
	rect1 := model.Rect{72, 100, 500, 140}
	insertPaperDocBlocks(t, db, "p1", "att1", []docjson.Block{
		{ID: "h1", Type: docjson.BlockHeading, Level: 1, Text: "3 Method", Spans: []docjson.Span{{Page: 2}}},
		{ID: "b1", Type: docjson.BlockParagraph, Text: "Contrastive learning corrupts features for tabular pretraining.", Spans: []docjson.Span{{Page: 2, Rect: &rect1}}},
		{ID: "h2", Type: docjson.BlockHeading, Level: 1, Text: "4 Experiments", Spans: []docjson.Span{{Page: 5}}},
		{ID: "b2", Type: docjson.BlockParagraph, Text: "Tabular benchmarks improve under contrastive loss.", Spans: []docjson.Span{{Page: 5}}},
	})
	insertPaperEmbedding(t, db, "p1", modelID, unitVec(4, map[int]float32{0: 0.9, 1: 0.4}))

	// P2: semantic-only match (no keyword overlap), linked attachment state='changed'.
	insertPaper(t, db, seedPaper{
		id:          "p2",
		seq:         2,
		title:       "Representation Learning via Corruption",
		abstract:    "Embedding alignment for structured records.",
		year:        intPtr(2023),
		citationKey: "lee2023rep",
		authors:     [][2]string{{"Alice", "Lee"}},
		addedAt:     2000,
	})
	insertAttachment(t, db, seedAttachment{
		id: "att2", paperID: "p2", role: "main", linkMode: model.LinkLinked,
		path: "/abs/linked/p2.pdf", sha256: strings.Repeat("b", 64), size: 555, pageCount: 10, state: model.StateChanged,
	})
	insertPaperDocBlocks(t, db, "p2", "att2", []docjson.Block{
		{ID: "h1", Type: docjson.BlockHeading, Level: 1, Text: "2 Approach", Spans: []docjson.Span{{Page: 1}}},
		{ID: "b1", Type: docjson.BlockParagraph, Text: "Dual-view corruption aligns positive pairs in latent space.", Spans: []docjson.Span{{Page: 1}}},
	})
	insertPaperEmbedding(t, db, "p2", modelID, unitVec(4, map[int]float32{0: 0.99, 1: 0.1}))

	// P3: metadata-only hit (no PDF / no paper_docs) -> File must be nil, Snippets empty.
	insertPaper(t, db, seedPaper{
		id:          "p3",
		seq:         3,
		title:       "A Note on Contrastive Learning",
		abstract:    "Short note about contrastive learning.",
		year:        intPtr(2021),
		citationKey: "chen2021note",
		extra:       `{"retraction":{"status":"retracted"}}`,
		addedAt:     3000,
	})

	// P4: soft-deleted paper -> MUST NEVER appear even though paper_body_fts & paper_embeddings exist.
	insertPaper(t, db, seedPaper{
		id:        "p4",
		seq:       4,
		title:     "Deleted Contrastive Learning Paper",
		abstract:  "Contrastive learning.",
		year:      intPtr(2024),
		deletedAt: int64Ptr(9999),
		addedAt:   4000,
	})
	insertPaperDocBlocks(t, db, "p4", "att4", []docjson.Block{
		{ID: "b1", Type: docjson.BlockParagraph, Text: "Contrastive learning deleted body.", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperEmbedding(t, db, "p4", modelID, unitVec(4, map[int]float32{0: 1}))

	emb := &fakeEmbedder{
		modelID: modelID,
		dim:     4,
		vectors: map[string][]float32{
			"contrastive learning": {1, 0, 0, 0},
		},
	}

	s, err := search.New(db, search.Options{
		Embedder:   emb,
		LibraryDir: libDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "contrastive learning",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.SemanticAvailable || res.DegradedReason != "" {
		t.Fatalf("expected semantic available, got avail=%v reason=%q", res.SemanticAvailable, res.DegradedReason)
	}
	if res.Total != 3 || len(res.Hits) != 3 {
		t.Fatalf("got %d hits (total %d), want 3", len(res.Hits), res.Total)
	}

	// P1 must be #1 (hits meta + body-AND + body-NEAR + vec + L2).
	if res.Hits[0].PaperID != "p1" {
		t.Fatalf("top paper = %s, want p1", res.Hits[0].PaperID)
	}
	if res.Hits[0].CitationCount == nil || *res.Hits[0].CitationCount != 420 {
		t.Fatalf("p1 citationCount = %v, want 420", res.Hits[0].CitationCount)
	}
	if res.Hits[0].File == nil {
		t.Fatal("p1 File is nil")
	}
	wantPath := filepath.Join(libDir, "p1", "scarf.pdf")
	if res.Hits[0].File.Path != wantPath || res.Hits[0].File.SHA256 != strings.Repeat("a", 64) {
		t.Fatalf("p1 File = %+v, want path %q", res.Hits[0].File, wantPath)
	}
	if len(res.Hits[0].Attachments) != 1 || res.Hits[0].Attachments[0].ID != "att1" || res.Hits[0].Attachments[0].Role != "main" {
		t.Fatalf("p1 attachments = %+v", res.Hits[0].Attachments)
	}
	if len(res.Hits[0].Snippets) != 2 {
		t.Fatalf("p1 snippets = %d, want 2", len(res.Hits[0].Snippets))
	}
	sn0 := res.Hits[0].Snippets[0]
	if len(sn0.Highlights) == 0 {
		t.Fatalf("expected highlights in snippet %q", sn0.Text)
	}
	if sn0.Locator == nil || sn0.Locator.PageIndex != 2 || sn0.Locator.PageLabel != "3" || len(sn0.Locator.Rects) != 1 {
		t.Fatalf("unexpected snippet locator: %+v", sn0.Locator)
	}

	byID := map[string]search.PaperHit{}
	for _, h := range res.Hits {
		byID[h.PaperID] = h
	}
	if byID["p2"].File == nil || byID["p2"].File.State != model.StateChanged || byID["p2"].File.Path != "/abs/linked/p2.pdf" {
		t.Fatalf("p2 File = %+v", byID["p2"].File)
	}
	if byID["p3"].File != nil || len(byID["p3"].Snippets) != 0 || !byID["p3"].Retracted {
		t.Fatalf("p3 expected nil File, 0 snippets, retracted=true, got %+v", byID["p3"])
	}

	// Deterministic across repeated executions.
	res2, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "contrastive learning"})
	if err != nil {
		t.Fatal(err)
	}
	for i := range res.Hits {
		if res.Hits[i].PaperID != res2.Hits[i].PaperID || res.Hits[i].Score != res2.Hits[i].Score {
			t.Fatalf("non-deterministic ordering at %d: %+v vs %+v", i, res.Hits[i], res2.Hits[i])
		}
	}
}

func TestSearchTieBreakingAndMaxThreeSnippetsPerPageCap(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	insertPaper(t, db, seedPaper{id: "older", seq: 1, title: "Graph Neural Networks", addedAt: 1000})
	insertPaper(t, db, seedPaper{id: "newer", seq: 2, title: "Graph Neural Networks", addedAt: 2000})

	// 5 pages with matching paragraphs plus 2 blocks on page 0 to check per-page cap 1 & max 3 snippets.
	insertPaperDocBlocks(t, db, "newer", "att-newer", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Graph neural networks layer 0a representation.", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "Graph neural networks layer 0b representation.", Spans: []docjson.Span{{Page: 0}}},
		{Type: docjson.BlockParagraph, Text: "Graph neural networks layer 1 representation.", Spans: []docjson.Span{{Page: 1}}},
		{Type: docjson.BlockParagraph, Text: "Graph neural networks layer 2 representation.", Spans: []docjson.Span{{Page: 2}}},
		{Type: docjson.BlockParagraph, Text: "Graph neural networks layer 3 representation.", Spans: []docjson.Span{{Page: 3}}},
	})
	insertPaperDocBlocks(t, db, "older", "att-older", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Graph neural networks layer 1 representation.", Spans: []docjson.Span{{Page: 0}}},
	})

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "graph neural"})
	if err != nil {
		t.Fatal(err)
	}
	if res.SemanticAvailable {
		t.Fatal("expected SemanticAvailable=false when embedder is nil")
	}
	if len(res.Hits) != 2 || res.Hits[0].PaperID != "newer" || res.Hits[1].PaperID != "older" {
		t.Fatalf("unexpected order: %+v", res.Hits)
	}
	if len(res.Hits[0].Snippets) != 3 {
		t.Fatalf("expected max 3 snippets, got %d", len(res.Hits[0].Snippets))
	}
	// Verify per-page cap 1: all 3 snippets must come from distinct pages.
	seenPages := make(map[int]bool)
	for _, sn := range res.Hits[0].Snippets {
		if sn.Locator == nil {
			t.Fatalf("expected locator on body snippet %+v", sn)
		}
		if seenPages[sn.Locator.PageIndex] {
			t.Fatalf("per-page cap 1 violated: duplicate page %d in %+v", sn.Locator.PageIndex, res.Hits[0].Snippets)
		}
		seenPages[sn.Locator.PageIndex] = true
	}
}

func TestSearchChineseEnglishMixedAndFilters(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const modelID = "fake/cjk#d=4"
	ensureModel(t, db, modelID, 4)

	insertPaper(t, db, seedPaper{
		id:       "cn1",
		seq:      1,
		title:    "基于Transformer的表格对比学习",
		abstract: "本文研究表格数据的对比学习方法。",
		year:     intPtr(2023),
		tags:     []string{"表格"},
		addedAt:  1000,
	})
	insertPaperDocBlocks(t, db, "cn1", "att-cn1", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "实验表明Transformer对比学习在表格分类上显著超越基线。", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperEmbedding(t, db, "cn1", modelID, unitVec(4, map[int]float32{0: 0.8, 1: 0.6}))

	insertPaper(t, db, seedPaper{
		id:       "cn2",
		seq:      2,
		title:    "对比和学习在自然语言处理中的差异",
		abstract: "讨论对比与学习的关系。",
		year:     intPtr(2020),
		tags:     []string{"NLP"},
		addedAt:  2000,
	})
	insertPaperDocBlocks(t, db, "cn2", "att-cn2", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "对比和学习是两个概念。", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperEmbedding(t, db, "cn2", modelID, unitVec(4, map[int]float32{0: 1.0}))

	emb := &fakeEmbedder{
		modelID: modelID,
		dim:     4,
		vectors: map[string][]float32{
			"对比学习":            {1, 0, 0, 0},
			"Transformer对比学习": {1, 0, 0, 0},
		},
	}

	s, err := search.New(db, search.Options{Embedder: emb, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Chinese phrase + filter must return only cn1.
	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "tag:表格 year:>=2022 对比学习",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 1 || res.Hits[0].PaperID != "cn1" {
		t.Fatalf("got hits %+v, want only cn1", res.Hits)
	}
	if len(res.Hits[0].Snippets) == 0 || len(res.Hits[0].Snippets[0].Highlights) == 0 {
		t.Fatalf("expected highlighted Chinese snippet, got %+v", res.Hits[0].Snippets)
	}
	sn := res.Hits[0].Snippets[0]
	snRunes := []rune(sn.Text)
	gotHL := string(snRunes[sn.Highlights[0][0]:sn.Highlights[0][1]])
	if gotHL != "对比学习" {
		t.Fatalf("highlighted = %q, want %q", gotHL, "对比学习")
	}

	// 2. Mixed CJK + Latin query.
	mixedRes, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "Transformer对比学习",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(mixedRes.Hits) == 0 || mixedRes.Hits[0].PaperID != "cn1" {
		t.Fatalf("mixed query failed: %+v", mixedRes.Hits)
	}

	// 3. Filter-only query ordered by added_at DESC.
	filterOnly, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "year:>=2020",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(filterOnly.Hits) != 2 || filterOnly.Hits[0].PaperID != "cn2" || filterOnly.Hits[1].PaperID != "cn1" {
		t.Fatalf("filter-only order = %+v, want [cn2, cn1]", filterOnly.Hits)
	}

	// 4. Empty-filter short-circuit must NOT call EmbedQuery.
	callsBefore := emb.calls.Load()
	emptyFilterRes, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query: "year:>=2099 对比学习",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(emptyFilterRes.Hits) != 0 || emb.calls.Load() != callsBefore {
		t.Fatalf("expected short-circuit without embedder call; hits=%d calls=%d->%d",
			len(emptyFilterRes.Hits), callsBefore, emb.calls.Load())
	}
}

func TestSearchPapers_SupplementAttachmentIndexedAndLocated(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	libDir := t.TempDir()

	insertPaper(t, db, seedPaper{id: "p1", seq: 1, title: "Paper One", addedAt: 1000})
	insertAttachment(t, db, seedAttachment{
		id: "main1", paperID: "p1", role: "main", linkMode: model.LinkManaged,
		path: "p1/main.pdf", sha256: strings.Repeat("1", 64), size: 100, state: model.StateOK,
	})
	insertAttachment(t, db, seedAttachment{
		id: "supp1", paperID: "p1", role: "supplement", linkMode: model.LinkManaged,
		path: "p1/supp.pdf", sha256: strings.Repeat("2", 64), size: 200, state: model.StateMissing,
	})

	insertPaperDocBlocks(t, db, "p1", "main1", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "General overview without target phrase.", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperDocBlocks(t, db, "p1", "supp1", []docjson.Block{
		{Type: docjson.BlockHeading, Level: 1, Text: "Appendix A", Spans: []docjson.Span{{Page: 3}}},
		{Type: docjson.BlockParagraph, Text: "Quantum attention proof details in appendix.", Spans: []docjson.Span{{Page: 3}}},
	})

	s, err := search.New(db, search.Options{LibraryDir: libDir})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:    "quantum attention",
		PaperIDs: []string{"p1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 1 || len(res.Hits[0].Snippets) != 1 {
		t.Fatalf("expected 1 hit with 1 supplement snippet, got %+v", res.Hits)
	}
	if len(res.Hits[0].Attachments) != 2 {
		t.Fatalf("expected 2 attachments listed, got %+v", res.Hits[0].Attachments)
	}
	sn := res.Hits[0].Snippets[0]
	det := res.SnippetDetails[0][0]
	if sn.Locator == nil || sn.Locator.AttachmentID != "supp1" || sn.Locator.PageIndex != 3 {
		t.Fatalf("supplement locator = %+v", sn.Locator)
	}
	if det.AttachmentID != "supp1" || det.File == nil || det.File.AttachmentID != "supp1" || det.File.State != model.StateMissing {
		t.Fatalf("supplement snippet detail = %+v", det)
	}
}

func TestExcludePrivateAndEmbeddingDegradation(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const modelID = "fake/priv#d=4"
	ensureModel(t, db, modelID, 4)

	insertPaper(t, db, seedPaper{
		id: "pub", seq: 1, title: "Public Diffusion Study", private: false, addedAt: 1000,
	})
	insertPaperDocBlocks(t, db, "pub", "att-pub", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Diffusion models generate images.", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperEmbedding(t, db, "pub", modelID, unitVec(4, map[int]float32{0: 0.7, 1: 0.7}))

	insertPaper(t, db, seedPaper{
		id: "priv", seq: 2, title: "Secret Diffusion Notes", private: true, addedAt: 2000,
	})
	insertPaperDocBlocks(t, db, "priv", "att-priv", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "Diffusion secret draft.", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperEmbedding(t, db, "priv", modelID, unitVec(4, map[int]float32{0: 1.0}))

	// Failing embedder tests graceful degradation to keyword-only.
	brokenEmb := &fakeEmbedder{
		modelID: modelID,
		dim:     4,
		err:     errors.New("connection refused"),
	}
	s, err := search.New(db, search.Options{Embedder: brokenEmb, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:          "diffusion",
		ExcludePrivate: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.SemanticAvailable || !strings.Contains(res.DegradedReason, "connection refused") {
		t.Fatalf("expected degradation reason, got avail=%v reason=%q", res.SemanticAvailable, res.DegradedReason)
	}
	if len(res.Hits) != 1 || res.Hits[0].PaperID != "pub" {
		t.Fatalf("ExcludePrivate failed: %+v", res.Hits)
	}

	// Explicit is:private filter must still return nothing when ExcludePrivate=true.
	privBypass, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:          "is:private diffusion",
		ExcludePrivate: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(privBypass.Hits) != 0 {
		t.Fatalf("is:private leaked private paper: %+v", privBypass.Hits)
	}

	// With ExcludePrivate=false, private paper IS returned.
	allRes, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:          "diffusion",
		ExcludePrivate: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(allRes.Hits) != 2 {
		t.Fatalf("expected 2 papers when ExcludePrivate=false, got %d", len(allRes.Hits))
	}

	// Context cancellation must return ctx.Err(), not degrade silently.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.SearchPapers(cctx, search.PaperSearchRequest{Query: "diffusion"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestFindRelated_VectorAndCitations(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const modelID = "fake/rel#d=4"
	ensureModel(t, db, modelID, 4)

	insertPaper(t, db, seedPaper{id: "src", seq: 1, title: "Source Paper", addedAt: 1000})
	insertPaperEmbedding(t, db, "src", modelID, unitVec(4, map[int]float32{0: 1}))

	insertPaper(t, db, seedPaper{id: "cited", seq: 2, title: "Cited Paper", addedAt: 2000})
	insertPaperEmbedding(t, db, "cited", modelID, unitVec(4, map[int]float32{0: 0.9, 1: 0.4}))

	insertPaper(t, db, seedPaper{id: "vecOnly", seq: 3, title: "Vector Neighbor", addedAt: 3000})
	insertPaperEmbedding(t, db, "vecOnly", modelID, unitVec(4, map[int]float32{0: 0.85, 2: 0.5}))

	insertPaper(t, db, seedPaper{id: "privCited", seq: 4, title: "Private Cited", private: true, addedAt: 4000})

	if _, err := db.Exec(`INSERT INTO refs (id, paper_id, ordinal, raw, matched_paper_id) VALUES ('r1', 'src', 1, 'ref', 'cited')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO refs (id, paper_id, ordinal, raw, matched_paper_id) VALUES ('r2', 'src', 2, 'ref2', 'privCited')`); err != nil {
		t.Fatal(err)
	}

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	rel, err := s.FindRelated(ctx, search.RelatedRequest{
		PaperID:        "src",
		Limit:          10,
		ExcludePrivate: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rel.SemanticAvailable {
		t.Fatalf("expected semantic available for FindRelated via stored active model, reason=%q", rel.DegradedReason)
	}
	if len(rel.Hits) != 2 {
		t.Fatalf("got %d related hits, want 2 (cited, vecOnly): %+v", len(rel.Hits), rel.Hits)
	}
	if rel.Hits[0].PaperID != "cited" || rel.Hits[0].CitationRelation != "cites" {
		t.Fatalf("expected cited #1 with relation 'cites', got %+v", rel.Hits[0])
	}
	if rel.Hits[1].PaperID != "vecOnly" || rel.Hits[1].CitationRelation != "" {
		t.Fatalf("expected vecOnly #2, got %+v", rel.Hits[1])
	}

	_, err = s.FindRelated(ctx, search.RelatedRequest{
		PaperID:        "privCited",
		ExcludePrivate: true,
	})
	if !errors.Is(err, search.ErrPaperNotFound) {
		t.Fatalf("expected ErrPaperNotFound for private paper, got %v", err)
	}
}

func TestBuildSnippetWindowAndHighlights(t *testing.T) {
	prefix := strings.Repeat("background ", 20)
	target := "Café résumé naïve ﬁle Contrastive Learning in Ｈｅｌｌｏ"
	suffix := strings.Repeat(" appendix", 20)
	full := prefix + target + suffix

	sn := search.BuildSnippet(full, []search.HighlightTerm{
		{Text: "Cafe"},
		{Text: "file"},
		{Text: "contrastive learning", Phrase: true},
		{Text: "Hello"},
	}, 100)

	if !strings.HasPrefix(sn.Text, "…") || !strings.HasSuffix(sn.Text, "…") {
		t.Fatalf("expected clipped snippet with ellipses, got %q", sn.Text)
	}
	if len(sn.Highlights) < 4 {
		t.Fatalf("expected >=4 highlights, got %v in %q", sn.Highlights, sn.Text)
	}
	runes := []rune(sn.Text)
	var matched []string
	for _, iv := range sn.Highlights {
		matched = append(matched, string(runes[iv[0]:iv[1]]))
	}
	joined := strings.Join(matched, "|")
	for _, want := range []string{"Café", "ﬁle", "Contrastive Learning", "Ｈｅｌｌｏ"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing highlight %q in %q (snippet=%q)", want, joined, sn.Text)
		}
	}
}

func TestConcurrentSearchRace(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const modelID = "fake/race#d=4"
	ensureModel(t, db, modelID, 4)

	for i := 1; i <= 10; i++ {
		pid := fmt.Sprintf("p%d", i)
		insertPaper(t, db, seedPaper{
			id: pid, seq: int64(i), title: fmt.Sprintf("Paper %d Contrastive", i),
			year: intPtr(2020 + i%5), addedAt: int64(i * 100),
		})
		insertPaperDocBlocks(t, db, pid, fmt.Sprintf("att%d", i), []docjson.Block{
			{Type: docjson.BlockHeading, Level: 1, Text: "1 Intro", Spans: []docjson.Span{{Page: 0}}},
			{Type: docjson.BlockParagraph, Text: fmt.Sprintf("Contrastive learning block %d.", i), Spans: []docjson.Span{{Page: 0}}},
		})
		insertPaperEmbedding(t, db, pid, modelID, unitVec(4, map[int]float32{0: float32(i), 1: 1}))
	}

	s, err := search.New(db, search.Options{
		Embedder:   &fakeEmbedder{modelID: modelID, dim: 4},
		LibraryDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				if _, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "year:>=2022 contrastive"}); err != nil {
					t.Errorf("SearchPapers error: %v", err)
				}
				if _, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "contrastive", Mode: search.SearchModeForest}); err != nil {
					t.Errorf("SearchPapers forest error: %v", err)
				}
				if _, err := s.FindRelated(ctx, search.RelatedRequest{PaperID: "p1", Limit: 5}); err != nil {
					t.Errorf("FindRelated error: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}

func TestFilterOnlyPageKeepsTotalAndTieOrder(t *testing.T) {
	db := openTestDB(t)
	year := 2024
	for i, id := range []string{"b", "a", "private"} {
		insertPaper(t, db, seedPaper{id: id, seq: int64(i + 1), title: id, year: &year, addedAt: 1000, private: id == "private"})
	}
	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		offset, limit int
		want          string
	}{
		{0, 1, "a"}, {1, math.MaxInt, "b"}, {2, 1, ""},
	} {
		r, err := s.SearchPapers(t.Context(), search.PaperSearchRequest{Query: "year:2024", ExcludePrivate: true, Offset: tc.offset, Limit: tc.limit})
		if err != nil {
			t.Fatal(err)
		}
		if r.Total != 2 || r.Hits == nil {
			t.Fatalf("offset %d: total=%d, hits=%v", tc.offset, r.Total, r.Hits)
		}
		if tc.want == "" {
			if len(r.Hits) != 0 {
				t.Fatalf("past last page: %v", r.Hits)
			}
		} else if len(r.Hits) != 1 || r.Hits[0].PaperID != tc.want {
			t.Fatalf("offset %d: got %v, want %s", tc.offset, r.Hits, tc.want)
		}
	}
}

func TestSearchPapersMatchesCitationKeyPrefixLeadingAtDOIAndArxiv(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()

	for i := 1; i <= 250; i++ {
		id := fmt.Sprintf("decoy-%03d", i)
		insertPaper(t, db, seedPaper{
			id:          id,
			seq:         int64(i),
			title:       fmt.Sprintf("Unrelated Study %03d", i),
			citationKey: fmt.Sprintf("decoy2020p%03d", i),
			addedAt:     int64(i),
		})
	}
	insertPaper(t, db, seedPaper{
		id:          "p-resnet",
		seq:         251,
		title:       "Deep Residual Learning for Image Recognition",
		citationKey: "he2016deep",
		addedAt:     300,
	})
	if _, err := db.ExecContext(ctx,
		`UPDATE papers SET doi = ?, arxiv_id = ? WHERE id = ?`,
		"10.1109/CVPR.2016.90", "1512.03385", "p-resnet",
	); err != nil {
		t.Fatal(err)
	}

	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	for _, q := range []string{"he2016", "@he2016deep", "@he2016", "10.1109/CVPR.2016.90", "1512.03385"} {
		res, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: q, Limit: 10})
		if err != nil {
			t.Fatalf("SearchPapers(%q): %v", q, err)
		}
		if len(res.Hits) == 0 || res.Hits[0].PaperID != "p-resnet" {
			t.Fatalf("SearchPapers(%q) hits = %+v, want p-resnet first", q, res.Hits)
		}
	}
}

func TestSearchPapersGlossaryTermStillMatchesCitationKey(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()
	insertPaper(t, db, seedPaper{id: "p-key", seq: 1, title: "Unrelated Title", citationKey: "強化学習2020", addedAt: 1})
	s, err := search.New(db, search.Options{LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "強化学習", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) == 0 || res.Hits[0].PaperID != "p-key" {
		t.Fatalf("hits = %+v, want p-key via citation-key prefix", res.Hits)
	}

	res, err = s.SearchPapers(ctx, search.PaperSearchRequest{Query: "強化学習 エージェント", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range res.Hits {
		if h.PaperID == "p-key" {
			t.Fatalf("multi-term query matched by citation key: %+v", res.Hits)
		}
	}
}

func TestSearchRestoreSwapAcrossConnections(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "armari.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(4)
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	} {
		if _, err := db.Exec(pragma); err != nil {
			t.Fatalf("pragma %q: %v", pragma, err)
		}
	}
	for _, name := range []string{"0001_init.sql", "0002_paper_index.sql"} {
		ddl, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		if _, err := db.Exec(string(ddl)); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
	}

	reader, err := sql.Open("sqlite", dbPath+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	reader.SetMaxOpenConns(4)
	reader.SetMaxIdleConns(0)

	yr := 2024
	ensureModel(t, db, "m1", 4)
	v := unitVec(4, map[int]float32{0: 1})
	insertPaper(t, db, seedPaper{id: "p1", seq: 1, title: "Alpha Paper", year: &yr, addedAt: 1})
	insertPaper(t, db, seedPaper{id: "p2", seq: 2, title: "Beta Paper", year: &yr, addedAt: 2})
	insertPaperEmbedding(t, db, "p1", "m1", v)
	insertPaperEmbedding(t, db, "p2", "m1", v)

	if _, err := db.ExecContext(ctx, `UPDATE papers SET deleted_at = 100 WHERE id = 'p2'`); err != nil {
		t.Fatalf("soft-delete p2: %v", err)
	}

	emb := &fakeEmbedder{modelID: "m1", dim: 4, vectors: map[string][]float32{"query": v}}
	idx := vindex.NewFlat(4)
	qVec := embed.QuantizeInt8(v)
	_ = idx.Upsert(1, qVec)
	_ = idx.Upsert(2, qVec)
	s, err := search.New(reader, search.Options{Embedder: emb, ModelID: "m1", VectorIndex: idx})
	if err != nil {
		t.Fatalf("search.New: %v", err)
	}

	res1, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "year:2024 query", Limit: 10})
	if err != nil {
		t.Fatalf("SearchPapers #1: %v", err)
	}
	if len(res1.Hits) != 1 || res1.Hits[0].PaperID != "p1" {
		t.Fatalf("initial hits = %+v, want [p1]", res1.Hits)
	}

	// Swap visibility across connections: soft-delete p1, restore p2.
	if _, err := db.ExecContext(ctx, `UPDATE papers SET deleted_at = 200 WHERE id = 'p1'`); err != nil {
		t.Fatalf("soft-delete p1: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE papers SET deleted_at = NULL WHERE id = 'p2'`); err != nil {
		t.Fatalf("restore p2: %v", err)
	}

	res2, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "year:2024 query", Limit: 10})
	if err != nil {
		t.Fatalf("SearchPapers #2: %v", err)
	}
	if len(res2.Hits) != 1 || res2.Hits[0].PaperID != "p2" {
		t.Fatalf("post-swap hits = %+v, want [p2]", res2.Hits)
	}
}

func TestSearchPrivateTransitionDuringEmbeddingDoesNotLeak(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	yr := 2024
	ensureModel(t, db, "m1", 4)
	v := unitVec(4, map[int]float32{0: 1})

	insertPaper(t, db, seedPaper{
		id:      "pub-1",
		seq:     1,
		title:   "Public Quantum Survey",
		year:    &yr,
		addedAt: 10,
	})
	insertPaper(t, db, seedPaper{
		id:      "priv-transition",
		seq:     2,
		title:   "Secret Quantum Protocol",
		year:    &yr,
		addedAt: 20,
	})
	insertPaperDocBlocks(t, db, "pub-1", "att-pub-1", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "quantum benchmark overview", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperDocBlocks(t, db, "priv-transition", "att-priv-t", []docjson.Block{
		{Type: docjson.BlockParagraph, Text: "quantum confidential passage", Spans: []docjson.Span{{Page: 0}}},
	})
	insertPaperEmbedding(t, db, "pub-1", "m1", v)
	insertPaperEmbedding(t, db, "priv-transition", "m1", v)

	emb := &fakeEmbedder{
		modelID: "m1",
		dim:     4,
		vectors: map[string][]float32{"quantum": v},
	}
	idx := vindex.NewFlat(4)
	qVec := embed.QuantizeInt8(v)
	_ = idx.Upsert(1, qVec)
	_ = idx.Upsert(2, qVec)
	s, err := search.New(db, search.Options{Embedder: emb, ModelID: "m1", VectorIndex: idx, LibraryDir: t.TempDir()})
	if err != nil {
		t.Fatalf("search.New: %v", err)
	}

	emb.onEmbedQuery = func() {
		if _, err := db.ExecContext(ctx, `UPDATE papers SET private = 1 WHERE id = 'priv-transition'`); err != nil {
			t.Fatalf("mark paper private: %v", err)
		}
	}

	paperRes, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:          "quantum",
		ExcludePrivate: true,
		Limit:          1,
	})
	if err != nil {
		t.Fatalf("SearchPapers: %v", err)
	}
	for _, h := range paperRes.Hits {
		if h.PaperID == "priv-transition" || strings.Contains(h.Title, "Secret") {
			t.Fatalf("SearchPapers leaked newly-private paper: %+v", h)
		}
	}
	if len(paperRes.Hits) != 1 || paperRes.Hits[0].PaperID != "pub-1" || paperRes.Total != 1 {
		t.Fatalf("SearchPapers hits=%+v total=%d, want [pub-1] total=1", paperRes.Hits, paperRes.Total)
	}

	// Owner with ExcludePrivate=false sees both.
	emb.onEmbedQuery = nil
	ownerRes, err := s.SearchPapers(ctx, search.PaperSearchRequest{
		Query:          "quantum",
		ExcludePrivate: false,
		Limit:          10,
	})
	if err != nil {
		t.Fatalf("SearchPapers owner: %v", err)
	}
	if len(ownerRes.Hits) != 2 {
		t.Fatalf("SearchPapers owner hits = %d, want 2", len(ownerRes.Hits))
	}
}

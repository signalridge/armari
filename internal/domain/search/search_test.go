package search_test

import (
	"context"
	"database/sql"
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

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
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
	ddl, err := fs.ReadFile(migrations.FS, "0001_init.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	if _, err := db.Exec(string(ddl)); err != nil {
		t.Fatalf("exec migration: %v", err)
	}
	return db
}

type seedPaper struct {
	id          string
	seq         int64
	title       string
	abstract    string
	year        *int
	venue       string
	venueShort  string
	citationKey string
	authors     [][2]string // {given, family}
	tags        []string
	notes       string
	private     bool
	deletedAt   *int64
	addedAt     int64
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

type seedChunk struct {
	id           int64
	paperID      string
	attachmentID *string
	docID        *string
	kind         string
	sectionPath  string
	ordinal      int
	text         string
	pageStart    *int
	rects        *string
	tokenCount   int
	vec          []float32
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

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO papers (id, seq, status, type, title, abstract, year, venue, venue_short, citation_key, private, added_at, updated_at, deleted_at)
		VALUES (?, ?, 'ok', 'article', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.id, p.seq, p.title, p.abstract, yr, p.venue, p.venueShort, ckey, priv, p.addedAt, p.addedAt, del,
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

	if err := ftsindex.InsertPaper(ctx, tx, p.seq, ftsindex.PaperDoc{
		Title:    p.title,
		Creators: strings.Join(authorNames, " "),
		Abstract: p.abstract,
		Venue:    strings.TrimSpace(p.venue + " " + p.venueShort),
		Tags:     strings.Join(p.tags, " "),
		Notes:    p.notes,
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
	if _, err := db.Exec(`
		INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, state, added_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1000, ?, ?, 1000)`,
		a.id, a.paperID, a.role, a.linkMode, a.path, a.contentType, a.sha256, a.size, a.pageCount, a.state,
	); err != nil {
		t.Fatalf("insert attachment %s: %v", a.id, err)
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

func insertChunk(t *testing.T, db *sql.DB, modelID string, c seedChunk) {
	t.Helper()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	if c.kind == "" {
		c.kind = "text"
	}
	if c.tokenCount == 0 {
		c.tokenCount = 50
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO chunks (id, paper_id, attachment_id, doc_id, kind, section_path, ordinal, text, page_start, rects, token_count)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.id, c.paperID, c.attachmentID, c.docID, c.kind, c.sectionPath, c.ordinal, c.text, c.pageStart, c.rects, c.tokenCount,
	); err != nil {
		t.Fatalf("insert chunk %d: %v", c.id, err)
	}

	if err := ftsindex.InsertChunk(ctx, tx, c.id, c.text); err != nil {
		t.Fatalf("insert chunk_fts: %v", err)
	}

	if len(c.vec) > 0 {
		q := embed.QuantizeInt8(c.vec)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO embeddings (chunk_id, model_id, input_hash, vec) VALUES (?, ?, 'h', ?)`,
			c.id, modelID, vindex.EncodeInt8(q),
		); err != nil {
			t.Fatalf("insert embedding: %v", err)
		}
	}

	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func intPtr(v int) *int       { return &v }
func int64Ptr(v int64) *int64 { return &v }
func strPtr(v string) *string { return &v }

func TestSearchPapersAndPassages_HybridRRFAndDeterminism(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	const modelID = "fake/test#d=4"
	ensureModel(t, db, modelID, 4)

	libDir := t.TempDir()

	// P1: strong metadata + strong keyword chunk + strong semantic chunk -> ranks #1.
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
		addedAt:     1000,
	})
	insertAttachment(t, db, seedAttachment{
		id: "att1", paperID: "p1", role: "main", linkMode: model.LinkManaged,
		path: "p1/scarf.pdf", sha256: strings.Repeat("a", 64), size: 1234, pageCount: 16, state: model.StateOK,
	})
	rects1 := `[{"page":2,"rect":[72,100,500,140]}]`
	insertChunk(t, db, modelID, seedChunk{
		id: 101, paperID: "p1", attachmentID: strPtr("att1"), sectionPath: "3 Method",
		ordinal: 1, text: "Contrastive learning corrupts features for tabular pretraining.",
		pageStart: intPtr(2), rects: &rects1, tokenCount: 40,
		vec: unitVec(4, map[int]float32{0: 0.9, 1: 0.4}),
	})
	insertChunk(t, db, modelID, seedChunk{
		id: 102, paperID: "p1", attachmentID: strPtr("att1"), sectionPath: "4 Experiments",
		ordinal: 2, text: "Tabular benchmarks improve under contrastive loss.",
		pageStart: intPtr(5), tokenCount: 35,
		vec: unitVec(4, map[int]float32{0: 0.8, 1: 0.5}),
	})

	// P2: semantic-only match in body (no keyword overlap), no metadata hit.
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
	insertChunk(t, db, modelID, seedChunk{
		id: 201, paperID: "p2", attachmentID: strPtr("att2"), sectionPath: "2 Approach",
		ordinal: 1, text: "Dual-view corruption aligns positive pairs in latent space.",
		pageStart: intPtr(1), tokenCount: 60,
		vec: unitVec(4, map[int]float32{0: 0.99, 1: 0.1}),
	})

	// P3: metadata-only hit (no chunks), no PDF -> File must be nil, Snippets must be empty.
	insertPaper(t, db, seedPaper{
		id:          "p3",
		seq:         3,
		title:       "A Note on Contrastive Learning",
		abstract:    "Short note about contrastive learning.",
		year:        intPtr(2021),
		citationKey: "chen2021note",
		addedAt:     3000,
	})

	// P4: soft-deleted paper with matching title & chunk -> MUST NEVER appear.
	insertPaper(t, db, seedPaper{
		id:        "p4",
		seq:       4,
		title:     "Deleted Contrastive Learning Paper",
		abstract:  "Contrastive learning.",
		year:      intPtr(2024),
		deletedAt: int64Ptr(9999),
		addedAt:   4000,
	})
	insertChunk(t, db, modelID, seedChunk{
		id: 401, paperID: "p4", ordinal: 1,
		text: "Contrastive learning deleted chunk.",
		vec:  unitVec(4, map[int]float32{0: 1}),
	})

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

	// P1 must be #1 (appears in both metadata and body paths).
	if res.Hits[0].PaperID != "p1" {
		t.Fatalf("top paper = %s, want p1", res.Hits[0].PaperID)
	}
	// Verify FileRef for managed attachment.
	if res.Hits[0].File == nil {
		t.Fatal("p1 File is nil")
	}
	wantPath := filepath.Join(libDir, "p1", "scarf.pdf")
	if res.Hits[0].File.Path != wantPath || res.Hits[0].File.SHA256 != strings.Repeat("a", 64) {
		t.Fatalf("p1 File = %+v, want path %q", res.Hits[0].File, wantPath)
	}
	if len(res.Hits[0].Snippets) != 2 {
		t.Fatalf("p1 snippets = %d, want 2", len(res.Hits[0].Snippets))
	}
	// Check snippet highlights rune offsets and locator coords.
	sn0 := res.Hits[0].Snippets[0]
	if len(sn0.Highlights) == 0 {
		t.Fatalf("expected highlights in snippet %q", sn0.Text)
	}
	runes := []rune(sn0.Text)
	for _, iv := range sn0.Highlights {
		if iv[0] < 0 || iv[1] > len(runes) || iv[0] >= iv[1] {
			t.Fatalf("invalid highlight span %v for %q", iv, sn0.Text)
		}
		gotSub := strings.ToLower(string(runes[iv[0]:iv[1]]))
		if gotSub != "contrastive" && gotSub != "learning" {
			t.Fatalf("unexpected highlighted text %q in %q", gotSub, sn0.Text)
		}
	}
	if sn0.Locator == nil || sn0.Locator.PageIndex != 2 || len(sn0.Locator.Rects) != 1 {
		t.Fatalf("unexpected snippet locator: %+v", sn0.Locator)
	}

	// Verify p2 & p3 rules: p2 has state='changed' and still returned; p3 has File=nil and 0 snippets.
	byID := map[string]search.PaperHit{}
	for _, h := range res.Hits {
		byID[h.PaperID] = h
	}
	if byID["p2"].File == nil || byID["p2"].File.State != model.StateChanged || byID["p2"].File.Path != "/abs/linked/p2.pdf" {
		t.Fatalf("p2 File = %+v", byID["p2"].File)
	}
	if byID["p3"].File != nil || len(byID["p3"].Snippets) != 0 {
		t.Fatalf("p3 expected nil File and 0 snippets, got file=%+v snippets=%d", byID["p3"].File, len(byID["p3"].Snippets))
	}

	// Exact RRF score check:
	// paper_fts ranks: p3 #1 (shorter doc -> better BM25), p1 #2.
	// body path ranks: p1 #1 (chunk 101 hits both keyword & semantic), p2 #2 (semantic-only).
	// Total: p1 = 1/62 + 1/61, p3 = 1/61, p2 = 1/62 -> order [p1, p3, p2].
	wantScores := map[string]float64{
		"p1": 1.0/62.0 + 1.0/61.0,
		"p3": 1.0 / 61.0,
		"p2": 1.0 / 62.0,
	}
	if res.Hits[1].PaperID != "p3" || res.Hits[2].PaperID != "p2" {
		t.Fatalf("order = [%s, %s, %s], want [p1, p3, p2]", res.Hits[0].PaperID, res.Hits[1].PaperID, res.Hits[2].PaperID)
	}
	for _, h := range res.Hits {
		if math.Abs(h.Score-wantScores[h.PaperID]) > 1e-12 {
			t.Fatalf("%s RRF score = %v, want %v", h.PaperID, h.Score, wantScores[h.PaperID])
		}
	}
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

func TestSearchTieBreakingAndMaxThreeSnippets(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// Two papers with identical titles & chunk texts (identical BM25) -> newer addedAt must win.
	insertPaper(t, db, seedPaper{id: "older", seq: 1, title: "Graph Neural Networks", addedAt: 1000})
	insertPaper(t, db, seedPaper{id: "newer", seq: 2, title: "Graph Neural Networks", addedAt: 2000})

	for i := 1; i <= 5; i++ {
		insertChunk(t, db, "", seedChunk{
			id: int64(i), paperID: "newer", ordinal: i,
			text: fmt.Sprintf("Graph neural networks layer %d representation.", i),
		})
	}
	insertChunk(t, db, "", seedChunk{
		id: 10, paperID: "older", ordinal: 1,
		text: "Graph neural networks layer 1 representation.",
	})

	s, err := search.New(db, search.Options{})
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

	// Passage tie-breaking: newer paper comes first, then lower ordinal.
	pres, err := s.SearchPassages(ctx, search.PassageSearchRequest{Query: "graph neural"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pres.Hits) != 6 {
		t.Fatalf("got %d passages, want 6", len(pres.Hits))
	}
	if pres.Hits[0].PaperID != "newer" || pres.Hits[5].PaperID != "older" {
		t.Fatalf("unexpected passage tie-break order: first=%s last=%s", pres.Hits[0].PaperID, pres.Hits[5].PaperID)
	}
	for i := 0; i < 5; i++ {
		if pres.Hits[i].ChunkID != int64(i+1) {
			t.Fatalf("expected ordinal order chunk %d, got %d", i+1, pres.Hits[i].ChunkID)
		}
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
	insertChunk(t, db, modelID, seedChunk{
		id: 1, paperID: "cn1", ordinal: 1,
		text: "实验表明Transformer对比学习在表格分类上显著超越基线。",
		vec:  unitVec(4, map[int]float32{0: 0.8, 1: 0.6}),
	})

	insertPaper(t, db, seedPaper{
		id:       "cn2",
		seq:      2,
		title:    "对比和学习在自然语言处理中的差异",
		abstract: "讨论对比与学习的关系。",
		year:     intPtr(2020),
		tags:     []string{"NLP"},
		addedAt:  2000,
	})
	insertChunk(t, db, modelID, seedChunk{
		id: 2, paperID: "cn2", ordinal: 1,
		text: "对比和学习是两个概念。",
		vec:  unitVec(4, map[int]float32{0: 1.0}), // higher vector score, but filtered out by year:>=2022!
	})

	emb := &fakeEmbedder{
		modelID: modelID,
		dim:     4,
		vectors: map[string][]float32{
			"对比学习":            {1, 0, 0, 0},
			"Transformer对比学习": {1, 0, 0, 0},
		},
	}

	s, err := search.New(db, search.Options{Embedder: emb})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Chinese phrase + filter must return only cn1 (even though cn2 has higher vector similarity).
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

func TestSearchPassages_MaxTokensFilterAndSupplementAttachment(t *testing.T) {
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

	// Abstract chunk: attachment_id is NULL -> Locator must be nil, File falls back to main PDF.
	insertChunk(t, db, "", seedChunk{
		id: 1, paperID: "p1", attachmentID: nil, kind: "abstract", sectionPath: "Abstract",
		ordinal: 0, text: "Quantum attention mechanism overview.", tokenCount: 100,
	})
	// Supplement chunk: File must be supp1 (with state='missing'), Locator points to supp1.
	insertChunk(t, db, "", seedChunk{
		id: 2, paperID: "p1", attachmentID: strPtr("supp1"), kind: "text", sectionPath: "Appendix A",
		ordinal: 1, text: "Quantum attention proof details in appendix.", pageStart: intPtr(3), tokenCount: 120,
	})
	// Third chunk: exceeds max_tokens budget.
	insertChunk(t, db, "", seedChunk{
		id: 3, paperID: "p1", attachmentID: strPtr("main1"), kind: "text", sectionPath: "4 Conclusion",
		ordinal: 2, text: "Quantum attention future work.", pageStart: intPtr(8), tokenCount: 150,
	})

	s, err := search.New(db, search.Options{LibraryDir: libDir})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SearchPassages(ctx, search.PassageSearchRequest{
		Query:     "quantum attention",
		PaperIDs:  []string{"p1"},
		MaxTokens: 250,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || res.TotalCandidates != 3 || len(res.Hits) != 2 || res.TotalTokens > 250 {
		t.Fatalf("unexpected max_tokens packing: hits=%d totalTokens=%d truncated=%v candidates=%d",
			len(res.Hits), res.TotalTokens, res.Truncated, res.TotalCandidates)
	}

	byChunk := map[int64]model.PassageHit{}
	for _, h := range res.Hits {
		byChunk[h.ChunkID] = h
	}
	if h, ok := byChunk[1]; ok {
		if h.Locator != nil {
			t.Fatalf("abstract chunk must have nil locator, got %+v", h.Locator)
		}
		if h.File == nil || h.File.AttachmentID != "main1" {
			t.Fatalf("abstract chunk expected main1 fallback FileRef, got %+v", h.File)
		}
	}
	if h, ok := byChunk[2]; ok {
		if h.File == nil || h.File.AttachmentID != "supp1" || h.File.State != model.StateMissing {
			t.Fatalf("supplement chunk File = %+v", h.File)
		}
		if h.Locator == nil || h.Locator.AttachmentID != "supp1" || h.Locator.PageIndex != 3 {
			t.Fatalf("supplement chunk Locator = %+v", h.Locator)
		}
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
	insertChunk(t, db, modelID, seedChunk{
		id: 1, paperID: "pub", ordinal: 1, text: "Diffusion models generate images.",
		vec: unitVec(4, map[int]float32{0: 0.7, 1: 0.7}),
	})

	insertPaper(t, db, seedPaper{
		id: "priv", seq: 2, title: "Secret Diffusion Notes", private: true, addedAt: 2000,
	})
	insertChunk(t, db, modelID, seedChunk{
		id: 2, paperID: "priv", ordinal: 1, text: "Diffusion secret draft.",
		vec: unitVec(4, map[int]float32{0: 1.0}),
	})

	// Failing embedder tests graceful degradation to keyword-only.
	brokenEmb := &fakeEmbedder{
		modelID: modelID,
		dim:     4,
		err:     errors.New("connection refused"),
	}
	s, err := search.New(db, search.Options{Embedder: brokenEmb})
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
	insertChunk(t, db, modelID, seedChunk{
		id: 1, paperID: "src", ordinal: 1, text: "Source chunk",
		vec: unitVec(4, map[int]float32{0: 1}),
	})

	insertPaper(t, db, seedPaper{id: "cited", seq: 2, title: "Cited Paper", addedAt: 2000})
	insertChunk(t, db, modelID, seedChunk{
		id: 2, paperID: "cited", ordinal: 1, text: "Cited chunk",
		vec: unitVec(4, map[int]float32{0: 0.9, 1: 0.4}),
	})

	insertPaper(t, db, seedPaper{id: "vecOnly", seq: 3, title: "Vector Neighbor", addedAt: 3000})
	insertChunk(t, db, modelID, seedChunk{
		id: 3, paperID: "vecOnly", ordinal: 1, text: "Neighbor chunk",
		vec: unitVec(4, map[int]float32{0: 0.85, 2: 0.5}),
	})

	insertPaper(t, db, seedPaper{id: "privCited", seq: 4, title: "Private Cited", private: true, addedAt: 4000})

	if _, err := db.Exec(`INSERT INTO refs (id, paper_id, ordinal, raw, matched_paper_id) VALUES ('r1', 'src', 1, 'ref', 'cited')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO refs (id, paper_id, ordinal, raw, matched_paper_id) VALUES ('r2', 'src', 2, 'ref2', 'privCited')`); err != nil {
		t.Fatal(err)
	}

	// Notice: Embedder is nil, yet FindRelated uses active model in embedding_models!
	s, err := search.New(db, search.Options{})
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

	// Private source paper should return ErrPaperNotFound when ExcludePrivate=true.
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
		insertChunk(t, db, modelID, seedChunk{
			id: int64(i), paperID: pid, ordinal: 1,
			text: fmt.Sprintf("Contrastive learning chunk %d", i),
			vec:  unitVec(4, map[int]float32{0: float32(i), 1: 1}),
		})
	}

	s, err := search.New(db, search.Options{
		Embedder: &fakeEmbedder{modelID: modelID, dim: 4},
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				if _, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "year:>=2022 contrastive"}); err != nil {
					t.Errorf("SearchPapers error: %v", err)
				}
				if _, err := s.SearchPassages(ctx, search.PassageSearchRequest{Query: "contrastive", MaxTokens: 150}); err != nil {
					t.Errorf("SearchPassages error: %v", err)
				}
				if _, err := s.FindRelated(ctx, search.RelatedRequest{PaperID: "p1", Limit: 5}); err != nil {
					t.Errorf("FindRelated error: %v", err)
				}
				if i%4 == 0 {
					s.InvalidateCache()
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestFilterOnlyPageKeepsTotalAndTieOrder(t *testing.T) {
	db := openTestDB(t)
	year := 2024
	for i, id := range []string{"b", "a", "private"} {
		insertPaper(t, db, seedPaper{id: id, seq: int64(i + 1), title: id, year: &year, addedAt: 1000, private: id == "private"})
	}
	s, err := search.New(db, search.Options{})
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

	// Seed 250 decoy papers so only global SQL search finds the target.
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

	s, err := search.New(db, search.Options{})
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

func TestSearchAbstractAndNoteChunkKindAndHighlights(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()
	libDir := t.TempDir()

	insertPaper(t, db, seedPaper{id: "p-abs", seq: 1, title: "Attention Is All You Need", addedAt: 1000})
	insertAttachment(t, db, seedAttachment{
		id: "att-main", paperID: "p-abs", role: "main", linkMode: model.LinkManaged,
		path: "p-abs/1706.03762.pdf", sha256: strings.Repeat("a", 64), size: 512, state: model.StateOK,
	})
	// Abstract chunk (attachment_id = NULL, section_path = "")
	insertChunk(t, db, "", seedChunk{
		id: 1, paperID: "p-abs", attachmentID: nil, kind: "abstract", sectionPath: "",
		ordinal: 0, text: "Scaled dot-product attention divides by *sqrt(d_k)* for 大模型长上下文推理.", tokenCount: 20,
	})
	// Note chunk (attachment_id = NULL, section_path = "")
	insertChunk(t, db, "", seedChunk{
		id: 2, paperID: "p-abs", attachmentID: nil, kind: "note", sectionPath: "",
		ordinal: 1, text: "## Reading Notes\n- Verify multi-head projection matrix", tokenCount: 14,
	})

	s, err := search.New(db, search.Options{LibraryDir: libDir})
	if err != nil {
		t.Fatal(err)
	}

	psAbs, err := s.SearchPapers(ctx, search.PaperSearchRequest{Query: "dot-product 大模型", DisableSemantic: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(psAbs.Hits) != 1 || len(psAbs.SnippetDetails) != 1 || len(psAbs.SnippetDetails[0]) != 1 {
		t.Fatalf("expected 1 paper hit with snippet detail, got hits=%+v details=%+v", psAbs.Hits, psAbs.SnippetDetails)
	}
	if psAbs.SnippetDetails[0][0].Kind != "abstract" {
		t.Fatalf("expected snippet detail kind 'abstract', got %+v", psAbs.SnippetDetails[0][0])
	}
	if psAbs.Hits[0].File == nil || psAbs.Hits[0].File.AttachmentID != "att-main" {
		t.Fatalf("expected main PDF FileRef on abstract paper hit, got %+v", psAbs.Hits[0].File)
	}

	pasAbs, err := s.SearchPassages(ctx, search.PassageSearchRequest{Query: "dot-product 大模型", DisableSemantic: true})
	if err != nil || len(pasAbs.Hits) != 1 {
		t.Fatalf("SearchPassages abstract: hits=%+v err=%v", pasAbs, err)
	}
	if pasAbs.Hits[0].Kind != "abstract" || pasAbs.Hits[0].Section != "" || len(pasAbs.Hits[0].Highlights) == 0 {
		t.Fatalf("expected abstract kind, empty section, and non-empty highlights, got %+v", pasAbs.Hits[0])
	}

	pasNote, err := s.SearchPassages(ctx, search.PassageSearchRequest{Query: "projection matrix", DisableSemantic: true})
	if err != nil || len(pasNote.Hits) != 1 {
		t.Fatalf("SearchPassages note: hits=%+v err=%v", pasNote, err)
	}
	if pasNote.Hits[0].Kind != "note" || len(pasNote.Hits[0].Highlights) == 0 {
		t.Fatalf("expected note kind and non-empty highlights, got %+v", pasNote.Hits[0])
	}
}

// A lone glossary term is expanded into an OR group for the keyword leg, but it
// must still take the identifier / citation-key path as typed.
func TestSearchPapersGlossaryTermStillMatchesCitationKey(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()
	insertPaper(t, db, seedPaper{id: "p-key", seq: 1, title: "Unrelated Title", citationKey: "強化学習2020", addedAt: 1})
	s, err := search.New(db, search.Options{})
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

	// A multi-term glossary query is not a bare term: it must not take the
	// identifier path even when a term matches a citation key.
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

func TestSearcherChunkCacheDetectsRestoreSwapAcrossConnections(t *testing.T) {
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
	ddl, err := fs.ReadFile(migrations.FS, "0001_init.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	if _, err := db.Exec(string(ddl)); err != nil {
		t.Fatalf("apply schema: %v", err)
	}

	// Open a separate reader pool (like store.DB.Reader()) so commits come from
	// another SQLite connection and pooled reader connections vary.
	reader, err := sql.Open("sqlite", dbPath+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	reader.SetMaxOpenConns(4)
	reader.SetMaxIdleConns(0) // Force fresh connections on each query.

	yr := 2024
	ensureModel(t, db, "m1", 4)
	v := unitVec(4, map[int]float32{0: 1})
	insertPaper(t, db, seedPaper{id: "p1", seq: 1, title: "Alpha Paper", year: &yr, addedAt: 1})
	insertPaper(t, db, seedPaper{id: "p2", seq: 2, title: "Beta Paper", year: &yr, addedAt: 2})
	insertChunk(t, db, "m1", seedChunk{id: 101, paperID: "p1", kind: "abstract", ordinal: 0, text: "unique vector alpha", vec: v})
	insertChunk(t, db, "m1", seedChunk{id: 102, paperID: "p2", kind: "abstract", ordinal: 0, text: "unique vector beta", vec: v})

	// Start with p2 soft-deleted so active paper count = 1.
	if _, err := db.ExecContext(ctx, `UPDATE papers SET deleted_at = 100 WHERE id = 'p2'`); err != nil {
		t.Fatalf("soft-delete p2: %v", err)
	}

	emb := &fakeEmbedder{modelID: "m1", dim: 4, vectors: map[string][]float32{"query": v}}
	idx := vindex.NewFlat(4)
	qVec := embed.QuantizeInt8(v)
	idx.Upsert(101, qVec)
	idx.Upsert(102, qVec)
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

	// Soft-delete p1 and restore p2: MAX(chunks.id) and active paper count (1)
	// remain unchanged, and fresh reader connections would report the same
	// PRAGMA data_version. The chunk cache must still detect the change.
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
	insertChunk(t, db, "m1", seedChunk{
		id:      201,
		paperID: "pub-1",
		kind:    "text",
		ordinal: 0,
		text:    "quantum benchmark overview",
		vec:     v,
	})
	insertChunk(t, db, "m1", seedChunk{
		id:      202,
		paperID: "priv-transition",
		kind:    "text",
		ordinal: 0,
		text:    "quantum confidential passage",
		vec:     v,
	})

	emb := &fakeEmbedder{
		modelID: "m1",
		dim:     4,
		vectors: map[string][]float32{"quantum": v},
	}
	idx := vindex.NewFlat(4)
	qVec := embed.QuantizeInt8(v)
	idx.Upsert(201, qVec)
	idx.Upsert(202, qVec)
	s, err := search.New(db, search.Options{Embedder: emb, ModelID: "m1", VectorIndex: idx})
	if err != nil {
		t.Fatalf("search.New: %v", err)
	}

	flipPrivate := func() {
		if _, err := db.ExecContext(ctx, `UPDATE papers SET private = 1 WHERE id = 'priv-transition'`); err != nil {
			t.Fatalf("mark paper private: %v", err)
		}
	}
	resetPublic := func() {
		if _, err := db.ExecContext(ctx, `UPDATE papers SET private = 0 WHERE id = 'priv-transition'`); err != nil {
			t.Fatalf("reset paper public: %v", err)
		}
	}

	// 1. SearchPassages (unscoped): paper flips private during EmbedQuery after keyword selection.
	emb.onEmbedQuery = flipPrivate
	pRes, err := s.SearchPassages(ctx, search.PassageSearchRequest{
		Query:          "quantum",
		ExcludePrivate: true,
		Limit:          10,
	})
	if err != nil {
		t.Fatalf("SearchPassages unscoped: %v", err)
	}
	for _, h := range pRes.Hits {
		if h.PaperID == "priv-transition" || strings.Contains(h.Text, "confidential") {
			t.Fatalf("SearchPassages leaked newly-private passage: %+v", h)
		}
	}
	if len(pRes.Hits) != 1 || pRes.Hits[0].PaperID != "pub-1" {
		t.Fatalf("SearchPassages hits = %+v, want only pub-1", pRes.Hits)
	}

	// 2. SearchPassages with explicit PaperIDs containing the transitioned paper.
	resetPublic()
	pScoped, err := s.SearchPassages(ctx, search.PassageSearchRequest{
		Query:          "quantum",
		PaperIDs:       []string{"pub-1", "priv-transition"},
		ExcludePrivate: true,
		Limit:          10,
	})
	if err != nil {
		t.Fatalf("SearchPassages explicit PaperIDs: %v", err)
	}
	for _, h := range pScoped.Hits {
		if h.PaperID == "priv-transition" {
			t.Fatalf("SearchPassages explicit PaperIDs leaked newly-private passage: %+v", h)
		}
	}
	if len(pScoped.Hits) != 1 || pScoped.Hits[0].PaperID != "pub-1" {
		t.Fatalf("SearchPassages explicit PaperIDs hits = %+v, want only pub-1", pScoped.Hits)
	}

	// 3. SearchPapers (both metadata + body match) with limit=1 so leaking/filtering also checks pagination & total.
	resetPublic()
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

	// 4. ExcludePrivate=false (owner) still sees the private paper and its passage.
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

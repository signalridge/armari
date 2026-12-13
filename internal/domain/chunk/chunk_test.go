package chunk

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/store"
)

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	sdb, err := store.Open(context.Background(), t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = sdb.Close() })
	return sdb.Writer()
}

func TestSplitDocumentStructureAndPageRules(t *testing.T) {
	sha := strings.Repeat("c", 64)

	// Structured doc: section boundaries respected, tables/equations/captions standalone, references excluded.
	structured := &docjson.Document{
		Parser:           "docling",
		ParserVersion:    "2.0.0",
		ConfigHash:       "cfg",
		AttachmentSHA256: sha,
		Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}, {Index: 1, Width: 612, Height: 792}},
		Blocks: []docjson.Block{
			{ID: "h1", Type: docjson.BlockHeading, Level: 1, SectionPath: []string{"1 Intro"}, Text: "1 Intro", Spans: []docjson.Span{docjson.PageSpan(0)}},
			{ID: "p1", Type: docjson.BlockParagraph, SectionPath: []string{"1 Intro"}, Text: strings.Repeat("alpha ", 180), Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 100, 540, 300})}},
			{ID: "p2", Type: docjson.BlockParagraph, SectionPath: []string{"1 Intro"}, Text: strings.Repeat("beta ", 180), Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 310, 540, 500})}},
			{ID: "t1", Type: docjson.BlockTable, SectionPath: []string{"2 Method"}, Text: "Col1 Col2", Markdown: "| Col1 | Col2 |\n|---|---|\n| 1 | 2 |", Spans: []docjson.Span{docjson.RectSpan(1, model.Rect{72, 100, 540, 200})}},
			{ID: "c1", Type: docjson.BlockCaption, SectionPath: []string{"2 Method"}, Text: "Table 1: Method comparison.", Spans: []docjson.Span{docjson.PageSpan(1)}},
			{ID: "e1", Type: docjson.BlockEquation, SectionPath: []string{"2 Method"}, Text: "E = mc^2", Markdown: "$$E = mc^2$$", Spans: []docjson.Span{docjson.PageSpan(1)}},
			{ID: "r1", Type: docjson.BlockReference, SectionPath: []string{"References"}, Text: "[1] Vaswani et al. 2017.", Spans: []docjson.Span{docjson.PageSpan(1)}},
			{ID: "r2", Type: docjson.BlockParagraph, SectionPath: []string{"7 References"}, Text: "[2] Devlin et al. 2019.", Spans: []docjson.Span{docjson.PageSpan(1)}},
		},
	}

	items, err := SplitDocument(structured, Options{})
	if err != nil {
		t.Fatalf("SplitDocument: %v", err)
	}
	if len(items) < 4 {
		t.Fatalf("expected at least 4 chunks, got %d", len(items))
	}

	var kinds []string
	for _, it := range items {
		kinds = append(kinds, it.Kind)
		if strings.Contains(it.Text, "Vaswani") || strings.Contains(it.Text, "Devlin") {
			t.Errorf("reference text leaked into chunk: %+v", it)
		}
		if it.Kind == KindText && it.TokenCount > DefaultMaxTokens {
			t.Errorf("text chunk exceeded max tokens (%d > %d)", it.TokenCount, DefaultMaxTokens)
		}
	}
	if !containsAll(kinds, KindTable, KindCaption, KindEquation, KindText) {
		t.Errorf("missing expected kinds in %v", kinds)
	}

	// Unstructured doc (no sections): must NOT merge across page boundaries.
	unstructured := &docjson.Document{
		Parser:           "builtin",
		ParserVersion:    "1.0.0",
		ConfigHash:       "cfg",
		AttachmentSHA256: sha,
		Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}, {Index: 1, Width: 612, Height: 792}},
		Blocks: []docjson.Block{
			{ID: "p0", Type: docjson.BlockParagraph, Text: "Short page zero paragraph.", Spans: []docjson.Span{docjson.PageSpan(0)}},
			{ID: "p1", Type: docjson.BlockParagraph, Text: "Short page one paragraph.", Spans: []docjson.Span{docjson.PageSpan(1)}},
		},
	}
	uItems, err := SplitDocument(unstructured, Options{})
	if err != nil {
		t.Fatalf("SplitDocument unstructured: %v", err)
	}
	if len(uItems) != 2 {
		t.Fatalf("expected 2 chunks (1 per page), got %d", len(uItems))
	}
	if *uItems[0].PageStart != 0 || *uItems[0].PageEnd != 0 || *uItems[1].PageStart != 1 || *uItems[1].PageEnd != 1 {
		t.Errorf("unexpected page bounds: %+v %+v", uItems[0], uItems[1])
	}
	if len(uItems[0].Spans) != 0 {
		t.Errorf("expected no rect spans for builtin, got %+v", uItems[0].Spans)
	}
}

func TestChunkDocTxConsistencyAndRechunkNoOrphans(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	now := time.Now().UnixMilli()
	sha := strings.Repeat("d", 64)

	if _, err := db.Exec(`INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES ('p1', 1, 'Paper 1', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES ('p2', 2, 'Paper 2', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
		VALUES ('att1', 'p1', 'main', 'managed', 'p1.pdf', 'application/pdf', ?, 100, ?, 'ok', ?)
	`, sha, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO parsed_docs(id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at)
		VALUES ('doc-noncurrent', 'att1', ?, 'builtin', '1.0.0', 'c1', 'ok', 0, 'd1', ?)
	`, sha, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO parsed_docs(id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at)
		VALUES ('doc-current', 'att1', ?, 'docling', '2.0.0', 'c2', 'ok', 1, 'd2', ?)
	`, sha, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO embedding_models(id, provider, name, native_dim, dim, quantization, active)
		VALUES ('model-a', 'ollama', 'qwen', 4, 4, 'int8', 1)
	`); err != nil {
		t.Fatal(err)
	}

	doc := &docjson.Document{
		Parser:           "docling",
		ParserVersion:    "2.0.0",
		ConfigHash:       "c2",
		AttachmentSHA256: sha,
		Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
		Blocks: []docjson.Block{
			{ID: "b1", Type: docjson.BlockParagraph, Text: "Contrastive learning improves representation quality.", Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{10, 20, 300, 40})}},
		},
	}

	// Non-current doc must be rejected.
	tx, _ := db.BeginTx(ctx, nil)
	if _, err := ChunkDocTx(ctx, tx, "doc-noncurrent", doc, Options{}); !errors.Is(err, ErrDocNotCurrent) {
		t.Fatalf("expected ErrDocNotCurrent, got %v", err)
	}
	_ = tx.Rollback()

	// SHA mismatch must be rejected.
	badDoc := *doc
	badDoc.AttachmentSHA256 = strings.Repeat("f", 64)
	tx, _ = db.BeginTx(ctx, nil)
	if _, err := ChunkDocTx(ctx, tx, "doc-current", &badDoc, Options{}); !errors.Is(err, ErrPaperMismatch) {
		t.Fatalf("expected ErrPaperMismatch, got %v", err)
	}
	_ = tx.Rollback()

	// Insert annotation chunk first to verify re-chunking doc does not delete user annotations.
	tx, _ = db.BeginTx(ctx, nil)
	annIDs, err := ReplaceAttachmentAnnotationsTx(ctx, tx, "att1", []model.Annotation{
		{ID: "a1", AttachmentID: "att1", Type: "highlight", Text: "User highlighted quote", PageIndex: 0, Rects: []model.Rect{{1, 2, 3, 4}}},
	}, Options{})
	if err != nil || len(annIDs) != 1 {
		t.Fatalf("ReplaceAttachmentAnnotationsTx: ids=%v err=%v", annIDs, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// First chunking of doc-current.
	tx, _ = db.BeginTx(ctx, nil)
	ids1, err := ChunkDocTx(ctx, tx, "doc-current", doc, Options{})
	if err != nil || len(ids1) != 1 {
		t.Fatalf("ChunkDocTx 1: ids=%v err=%v", ids1, err)
	}
	if _, err := tx.Exec(`INSERT INTO embeddings(chunk_id, model_id, input_hash, vec) VALUES (?, 'model-a', 'h1', X'01020304')`, ids1[0]); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Verify paper_id matches attachment's paper_id and FTS matches.
	var paperID string
	var ftsCount int
	if err := db.QueryRow(`SELECT paper_id FROM chunks WHERE id = ?`, ids1[0]).Scan(&paperID); err != nil {
		t.Fatal(err)
	}
	if paperID != "p1" {
		t.Errorf("chunk paper_id = %q, want p1", paperID)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM chunk_fts WHERE chunk_fts MATCH 'contrastive'`).Scan(&ftsCount); err != nil {
		t.Fatal(err)
	}
	if ftsCount != 1 {
		t.Errorf("chunk_fts count = %d, want 1", ftsCount)
	}

	// Re-chunk with updated text -> old chunk, old FTS, and old embedding must be gone; annotation preserved.
	docUpdated := *doc
	docUpdated.Blocks = []docjson.Block{
		{ID: "b1", Type: docjson.BlockParagraph, Text: "Self-supervised pretraining replaces old content."},
	}
	tx, _ = db.BeginTx(ctx, nil)
	ids2, err := ChunkDocTx(ctx, tx, "doc-current", &docUpdated, Options{})
	if err != nil || len(ids2) != 1 {
		t.Fatalf("ChunkDocTx 2: ids=%v err=%v", ids2, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if ids2[0] == ids1[0] {
		t.Errorf("expected AUTOINCREMENT id to advance, got %d == %d", ids2[0], ids1[0])
	}

	var oldFTS, newFTS, oldEmb, annCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM chunk_fts WHERE chunk_fts MATCH 'contrastive'`).Scan(&oldFTS)
	_ = db.QueryRow(`SELECT COUNT(*) FROM chunk_fts WHERE chunk_fts MATCH 'pretraining'`).Scan(&newFTS)
	_ = db.QueryRow(`SELECT COUNT(*) FROM embeddings WHERE chunk_id = ?`, ids1[0]).Scan(&oldEmb)
	_ = db.QueryRow(`SELECT COUNT(*) FROM chunks WHERE attachment_id = 'att1' AND kind = 'annotation'`).Scan(&annCount)

	if oldFTS != 0 || newFTS != 1 || oldEmb != 0 || annCount != 1 {
		t.Errorf("rechunk state mismatch: oldFTS=%d newFTS=%d oldEmb=%d annCount=%d",
			oldFTS, newFTS, oldEmb, annCount)
	}

	// Abstract and Notes chunking + mismatch guard.
	tx, _ = db.BeginTx(ctx, nil)
	if _, err := ReplacePaperAbstractTx(ctx, tx, "p1", "Abstract summary text.", Options{}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReplacePaperNotesTx(ctx, tx, "p1", []model.Note{
		{ID: "n1", PaperID: "p1", BodyMD: "Important observation in note."},
	}, Options{}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReplacePaperNotesTx(ctx, tx, "p1", []model.Note{
		{ID: "n2", PaperID: "p2", BodyMD: "Wrong paper"},
	}, Options{}); !errors.Is(err, ErrPaperMismatch) {
		t.Fatalf("expected ErrPaperMismatch for foreign note, got %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestOversizedParagraphAndEmbedContextHeader(t *testing.T) {
	sha := strings.Repeat("7", 64)
	longChinese := strings.Repeat("对比学习是一种重要的自监督表示学习方法。", 40) // > 512 tokens
	doc := &docjson.Document{
		Parser:           "docling",
		ParserVersion:    "2.0.0",
		ConfigHash:       "cfg",
		AttachmentSHA256: sha,
		Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
		Blocks: []docjson.Block{
			{
				ID:          "b1",
				Type:        docjson.BlockParagraph,
				SectionPath: []string{"3 Method", "3.1 Encoder"},
				Text:        longChinese,
				Spans:       []docjson.Span{docjson.PageSpan(0)},
			},
		},
	}

	items, err := SplitDocument(doc, Options{})
	if err != nil {
		t.Fatalf("SplitDocument: %v", err)
	}
	if len(items) < 2 {
		t.Fatalf("expected oversized Chinese paragraph to split into >= 2 chunks, got %d", len(items))
	}
	for i, it := range items {
		if it.TokenCount > DefaultMaxTokens {
			t.Errorf("chunk %d TokenCount=%d > MaxTokens=%d", i, it.TokenCount, DefaultMaxTokens)
		}
		if strings.Contains(it.Text, "My Paper Title") {
			t.Errorf("chunk.Text must store raw text only, not paper title header")
		}
		input := embed.FormatChunkInput("My Paper Title", it.SectionPath, it.Text)
		if !strings.HasPrefix(input, "My Paper Title > 3 Method > 3.1 Encoder\n") {
			t.Errorf("unexpected FormatChunkInput header: %q", input)
		}
	}
}

func containsAll(slice []string, wants ...string) bool {
	set := make(map[string]struct{}, len(slice))
	for _, s := range slice {
		set[s] = struct{}{}
	}
	for _, w := range wants {
		if _, ok := set[w]; !ok {
			return false
		}
	}
	return true
}

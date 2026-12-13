package parse

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/store"
)

type fakeParser struct {
	name       string
	version    string
	configHash string
	caps       Capabilities
}

func (f fakeParser) Name() string                            { return f.name }
func (f fakeParser) Version(context.Context) (string, error) { return f.version, nil }
func (f fakeParser) ConfigHash() string                      { return f.configHash }
func (f fakeParser) Capabilities() Capabilities              { return f.caps }
func (f fakeParser) Available(context.Context) bool          { return true }
func (f fakeParser) Parse(context.Context, string) (*Result, error) {
	return nil, nil
}

func openTestStore(t *testing.T) (*store.DB, *sql.DB) {
	t.Helper()
	ctx := context.Background()
	sdb, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = sdb.Close() })
	return sdb, sdb.Writer()
}

func seedPaperAndAttachment(t *testing.T, db *sql.DB, paperID, attID, sha string) {
	t.Helper()
	now := time.Now().UnixMilli()
	if _, err := db.Exec(`
		INSERT INTO papers(id, seq, title, added_at, updated_at)
		VALUES (?, 1, 'Test Paper', ?, ?)
	`, paperID, now, now); err != nil {
		t.Fatalf("insert paper: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
		VALUES (?, ?, 'main', 'managed', 'papers/01/test.pdf', 'application/pdf', ?, 1024, ?, 'ok', ?)
	`, attID, paperID, sha, now, now); err != nil {
		t.Fatalf("insert attachment: %v", err)
	}
}

func TestSelectBestOrder(t *testing.T) {
	candidates := []ParsedDoc{
		{ID: "empty-mineru", Parser: "mineru", Status: StatusEmpty, HasCoords: true, HasSections: true, HasTables: true, HasEquations: true, TextChars: 99999},
		{ID: "failed-docling", Parser: "docling", Status: StatusFailed, HasCoords: true},
		{ID: "builtin", Parser: "builtin", Status: StatusOK, TextChars: 5000},
		{ID: "grobid-sections", Parser: "grobid", Status: StatusOK, HasSections: true, TextChars: 4000},
		{ID: "grobid-coords", Parser: "grobid", Status: StatusOK, HasCoords: true, HasSections: true, TextChars: 3000},
		{ID: "docling-tables", Parser: "docling", Status: StatusOK, HasCoords: true, HasSections: true, HasTables: true, TextChars: 2000},
		{ID: "mineru-both", Parser: "mineru", Status: StatusOK, HasCoords: true, HasSections: true, HasTables: true, HasEquations: true, TextChars: 1000},
	}

	got, ok := SelectBest(candidates)
	if !ok {
		t.Fatal("SelectBest returned ok=false")
	}
	if got.ID != "mineru-both" {
		t.Errorf("SelectBest = %q, want mineru-both", got.ID)
	}

	// Tie on all capabilities and text_chars -> parser priority mineru > docling > grobid > builtin
	tied := []ParsedDoc{
		{ID: "b", Parser: "builtin", Status: StatusOK, HasCoords: true, HasSections: true, TextChars: 100},
		{ID: "g", Parser: "grobid", Status: StatusOK, HasCoords: true, HasSections: true, TextChars: 100},
		{ID: "d", Parser: "docling", Status: StatusOK, HasCoords: true, HasSections: true, TextChars: 100},
		{ID: "m", Parser: "mineru", Status: StatusOK, HasCoords: true, HasSections: true, TextChars: 100},
	}
	got, ok = SelectBest(tied)
	if !ok || got.ID != "m" {
		t.Errorf("SelectBest tie = %q (ok=%v), want m", got.ID, ok)
	}

	if _, ok := SelectBest([]ParsedDoc{{ID: "e", Status: StatusEmpty}}); ok {
		t.Error("expected SelectBest to return ok=false when no status='ok' exists")
	}
}

func TestWriteArtifactsImmutable(t *testing.T) {
	libDir := t.TempDir()
	sha := strings.Repeat("a", 64)
	doc := &docjson.Document{
		Parser:           "grobid",
		ParserVersion:    "0.8.0",
		ConfigHash:       "cfg1",
		AttachmentSHA256: sha,
		Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
		Blocks:           []docjson.Block{{ID: "b1", Type: docjson.BlockParagraph, Text: "Original text content here."}},
	}

	relDir, err := WriteArtifacts(libDir, &Result{
		Doc:    doc,
		Raw:    []byte("<TEI>original</TEI>"),
		RawExt: "xml",
	})
	if err != nil {
		t.Fatalf("WriteArtifacts 1: %v", err)
	}
	wantRel := "derived/" + sha + "/grobid-0.8.0-cfg1"
	if relDir != wantRel {
		t.Errorf("relDir = %q, want %q", relDir, wantRel)
	}

	absDir := filepath.Join(libDir, filepath.FromSlash(relDir))
	if _, err := os.Stat(filepath.Join(absDir, "figures")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("figures dir must not be created for a paper without figures: %v", err)
	}
	rawBefore, err := os.ReadFile(filepath.Join(absDir, "raw.xml"))
	if err != nil || string(rawBefore) != "<TEI>original</TEI>" {
		t.Fatalf("raw.xml = %q, err=%v", rawBefore, err)
	}

	// Second call with altered payload must NOT overwrite the immutable directory.
	doc2 := *doc
	doc2.Blocks = []docjson.Block{{ID: "b1", Type: docjson.BlockParagraph, Text: "MUTATED"}}
	relDir2, err := WriteArtifacts(libDir, &Result{
		Doc:    &doc2,
		Raw:    []byte("<TEI>mutated</TEI>"),
		RawExt: "xml",
	})
	if err != nil {
		t.Fatalf("WriteArtifacts 2: %v", err)
	}
	if relDir2 != relDir {
		t.Errorf("relDir2 = %q, want %q", relDir2, relDir)
	}
	decoded, err := docjson.ReadFile(filepath.Join(absDir, "doc.json"))
	if err != nil {
		t.Fatalf("ReadFile doc.json: %v", err)
	}
	if decoded.Blocks[0].Text != "Original text content here." {
		t.Errorf("immutable doc.json was overwritten: got %q", decoded.Blocks[0].Text)
	}
}

type stubChunkEnqueuer struct {
	enqueued []string
}

func (e *stubChunkEnqueuer) EnqueueChunkJobTx(_ context.Context, _ *sql.Tx, paperID, attachmentID, docID, _, _, _, _ string, _ int64) error {
	e.enqueued = append(e.enqueued, paperID+":"+attachmentID+":"+docID)
	return nil
}

func savePreparedForTest(
	ctx context.Context,
	db *sql.DB,
	libDir, attachmentID, sha string,
	p Parser,
	res *Result,
	parseErr error,
	opts SaveOptions,
) (ParsedDoc, bool, error) {
	prep, err := PrepareOutcome(ctx, libDir, attachmentID, sha, p, res, parseErr, opts)
	if err != nil {
		return ParsedDoc{}, false, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return ParsedDoc{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	doc, switched, err := SavePreparedTx(ctx, tx, prep, opts)
	if err != nil {
		return ParsedDoc{}, false, err
	}
	return doc, switched, tx.Commit()
}

func TestSaveAndSelectSwitchPreservesReusableChunksAndEnqueuesJob(t *testing.T) {
	ctx := context.Background()
	_, db := openTestStore(t)
	libDir := t.TempDir()
	sha := strings.Repeat("b", 64)
	seedPaperAndAttachment(t, db, "paper-1", "att-1", sha)
	enq := &stubChunkEnqueuer{}

	// 1. Save an empty builtin result -> must NOT become current, sets has_text_layer=0.
	pBuiltin := fakeParser{name: "builtin", version: "1.0.0", configHash: "c1"}
	emptyRes := &Result{
		Doc: &docjson.Document{
			Parser:           "builtin",
			ParserVersion:    "1.0.0",
			ConfigHash:       "c1",
			AttachmentSHA256: sha,
			Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
			Blocks:           []docjson.Block{{ID: "b0", Type: docjson.BlockParagraph, Text: "hi"}},
		},
	}
	savedEmpty, switched, err := savePreparedForTest(ctx, db, libDir, "att-1", sha, pBuiltin, emptyRes, nil, SaveOptions{JobEnqueuer: enq})
	if err != nil {
		t.Fatalf("SaveAndSelect empty: %v", err)
	}
	if savedEmpty.Status != StatusEmpty || savedEmpty.IsCurrent || switched {
		t.Fatalf("empty result unexpectedly selected: doc=%+v switched=%v", savedEmpty, switched)
	}
	var htl int
	if err := db.QueryRow(`SELECT has_text_layer FROM attachments WHERE id = 'att-1'`).Scan(&htl); err != nil {
		t.Fatalf("query has_text_layer: %v", err)
	}
	if htl != 0 {
		t.Errorf("has_text_layer = %d, want 0", htl)
	}

	// 2. Save a valid builtin result -> becomes current and enqueues chunk job.
	pBuiltin2 := fakeParser{name: "builtin", version: "1.0.1", configHash: "c1"}
	okBuiltinRes := &Result{
		Doc: &docjson.Document{
			Parser:           "builtin",
			ParserVersion:    "1.0.1",
			ConfigHash:       "c1",
			AttachmentSHA256: sha,
			Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
			Blocks: []docjson.Block{
				{ID: "b1", Type: docjson.BlockParagraph, Text: "This is a sufficient body of text extracted from the PDF page.", Spans: []docjson.Span{docjson.PageSpan(0)}},
			},
		},
	}
	savedBuiltin, switched, err := savePreparedForTest(ctx, db, libDir, "att-1", sha, pBuiltin2, okBuiltinRes, nil, SaveOptions{JobEnqueuer: enq})
	if err != nil {
		t.Fatalf("SaveAndSelect builtin ok: %v", err)
	}
	if !savedBuiltin.IsCurrent || !switched {
		t.Fatalf("expected builtin ok to become current: doc=%+v switched=%v", savedBuiltin, switched)
	}

	// Simulate existing chunk + FTS + embedding for att-1 under savedBuiltin.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	resExec, err := tx.Exec(`
		INSERT INTO chunks(paper_id, attachment_id, doc_id, kind, section_path, ordinal, text, page_start, page_end, token_count)
		VALUES ('paper-1', 'att-1', ?, 'text', '', 0, 'old chunk text', 0, 0, 3)
	`, savedBuiltin.ID)
	if err != nil {
		t.Fatal(err)
	}
	oldChunkID, _ := resExec.LastInsertId()
	if err := ftsindex.InsertChunk(ctx, tx, oldChunkID, "old chunk text"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`
		INSERT INTO embedding_models(id, provider, name, native_dim, dim, quantization, active)
		VALUES ('m1', 'ollama', 'qwen', 4, 4, 'int8', 1)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`
		INSERT INTO embeddings(chunk_id, model_id, input_hash, vec)
		VALUES (?, 'm1', 'h1', X'01020304')
	`, oldChunkID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// 3. Save a superior docling result with coords & sections -> switches current
	// and enqueues chunk job while keeping old chunks, FTS, and embeddings intact
	// so the subsequent chunk job can reuse matching vectors by content/input hash (spec.md §8.3, M-A-14b).
	pDocling := fakeParser{name: "docling", version: "2.0.0", configHash: "d1"}
	doclingRes := &Result{
		Doc: &docjson.Document{
			Parser:           "docling",
			ParserVersion:    "2.0.0",
			ConfigHash:       "d1",
			AttachmentSHA256: sha,
			Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
			Blocks: []docjson.Block{
				{
					ID:          "d1",
					Type:        docjson.BlockParagraph,
					SectionPath: []string{"1 Introduction"},
					Text:        "Structured paragraph with coordinates and section path.",
					Spans:       []docjson.Span{docjson.RectSpan(0, model.Rect{72, 100, 500, 140})},
				},
			},
		},
	}
	savedDocling, switched, err := savePreparedForTest(ctx, db, libDir, "att-1", sha, pDocling, doclingRes, nil, SaveOptions{JobEnqueuer: enq})
	if err != nil {
		t.Fatalf("SaveAndSelect docling: %v", err)
	}
	if !savedDocling.IsCurrent || !switched {
		t.Fatalf("expected docling to become current: doc=%+v switched=%v", savedDocling, switched)
	}

	// Old builtin must now have is_current = 0.
	var oldCurrent int
	if err := db.QueryRow(`SELECT is_current FROM parsed_docs WHERE id = ?`, savedBuiltin.ID).Scan(&oldCurrent); err != nil {
		t.Fatal(err)
	}
	if oldCurrent != 0 {
		t.Errorf("old parsed_doc is_current = %d, want 0", oldCurrent)
	}

	// Old chunk, FTS row, and embedding must remain intact until the chunk job runs.
	var chunkCnt, ftsCnt, embCnt int
	_ = db.QueryRow(`SELECT COUNT(*) FROM chunks WHERE attachment_id = 'att-1'`).Scan(&chunkCnt)
	_ = db.QueryRow(`SELECT COUNT(*) FROM chunk_fts WHERE chunk_fts MATCH 'old'`).Scan(&ftsCnt)
	_ = db.QueryRow(`SELECT COUNT(*) FROM embeddings WHERE chunk_id = ?`, oldChunkID).Scan(&embCnt)

	if chunkCnt != 1 || ftsCnt != 1 || embCnt != 1 {
		t.Errorf("existing chunks/embeddings were prematurely deleted on switch: chunks=%d fts=%d emb=%d, want 1/1/1", chunkCnt, ftsCnt, embCnt)
	}
	if len(enq.enqueued) != 2 {
		t.Errorf("expected 2 chunk enqueues (1 per switch), got %d", len(enq.enqueued))
	}

	// 4. Failed parse must record status='failed' and leave current docling result intact.
	pMineru := fakeParser{name: "mineru", version: "1.2.0", configHash: "m1"}
	failedDoc, switchedFail, err := savePreparedForTest(ctx, db, libDir, "att-1", sha, pMineru, nil, errors.New("service timeout"), SaveOptions{JobEnqueuer: enq})
	if err != nil {
		t.Fatalf("SaveAndSelect failed parse: %v", err)
	}
	if failedDoc.Status != StatusFailed || failedDoc.IsCurrent || switchedFail {
		t.Fatalf("failed parse altered current state: doc=%+v switched=%v", failedDoc, switchedFail)
	}
	var curID string
	if err := db.QueryRow(`SELECT id FROM parsed_docs WHERE attachment_id = 'att-1' AND is_current = 1`).Scan(&curID); err != nil {
		t.Fatal(err)
	}
	if curID != savedDocling.ID {
		t.Errorf("current doc changed after failed parse: got %q, want %q", curID, savedDocling.ID)
	}
}

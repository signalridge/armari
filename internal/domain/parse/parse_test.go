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

func TestSaveAndSelectPaperDocsAndZeroBuiltinDerivedWrites(t *testing.T) {
	ctx := context.Background()
	_, db := openTestStore(t)
	libDir := t.TempDir()
	sha := strings.Repeat("b", 64)
	seedPaperAndAttachment(t, db, "paper-1", "att-1", sha)
	var indexed []string
	opts := SaveOptions{
		OnIndexed: func(_ context.Context, _ *sql.Tx, paperID, attID string) error {
			indexed = append(indexed, paperID+":"+attID)
			return nil
		},
	}

	// 1. Save an empty builtin result -> records status='empty', does NOT invoke OnIndexed, sets has_text_layer=0.
	pBuiltin := fakeParser{name: "builtin", version: "2.0.0", configHash: "c1"}
	emptyRes := &Result{
		Doc: &docjson.Document{
			Parser:           "builtin",
			ParserVersion:    "2.0.0",
			ConfigHash:       "c1",
			AttachmentSHA256: sha,
			Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
			Blocks:           []docjson.Block{{ID: "b0", Type: docjson.BlockParagraph, Text: "hi"}},
		},
	}
	savedEmpty, switched, err := savePreparedForTest(ctx, db, libDir, "att-1", sha, pBuiltin, emptyRes, nil, opts)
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

	// 2. Save a valid builtin result -> becomes stored in paper_docs + paper_body_fts, writes ZERO files to derived/.
	okBuiltinRes := &Result{
		Doc: &docjson.Document{
			Parser:           "builtin",
			ParserVersion:    "2.0.0",
			ConfigHash:       "c1",
			AttachmentSHA256: sha,
			Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
			Blocks: []docjson.Block{
				{ID: "b1", Type: docjson.BlockParagraph, Text: "This is a sufficient body of text extracted from the PDF page with alpha_word.", Spans: []docjson.Span{docjson.PageSpan(0)}},
			},
		},
	}
	savedBuiltin, switched, err := savePreparedForTest(ctx, db, libDir, "att-1", sha, pBuiltin, okBuiltinRes, nil, opts)
	if err != nil {
		t.Fatalf("SaveAndSelect builtin ok: %v", err)
	}
	if !savedBuiltin.IsCurrent || !switched {
		t.Fatalf("expected builtin ok to become current: doc=%+v switched=%v", savedBuiltin, switched)
	}
	if _, err := os.Stat(filepath.Join(libDir, "derived")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("builtin parser must never write to derived/, stat err=%v", err)
	}

	// 3. Save a superior docling result with coords & sections -> replaces paper_docs & paper_body_fts atomically (keeping seq stable).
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
					Text:        "Structured paragraph with coordinates and section path beta_word.",
					Spans:       []docjson.Span{docjson.RectSpan(0, model.Rect{72, 100, 500, 140})},
				},
			},
		},
		Raw:    []byte(`{"raw":"docling"}`),
		RawExt: "json",
	}
	savedDocling, switched, err := savePreparedForTest(ctx, db, libDir, "att-1", sha, pDocling, doclingRes, nil, opts)
	if err != nil {
		t.Fatalf("SaveAndSelect docling: %v", err)
	}
	if !savedDocling.IsCurrent || !switched || savedDocling.ID != savedBuiltin.ID {
		t.Fatalf("expected docling to replace keeping seq=%s: doc=%+v switched=%v", savedBuiltin.ID, savedDocling, switched)
	}
	// Old token alpha_word gone, new token beta_word searchable in paper_body_fts.
	var oldHits, newHits int
	_ = db.QueryRow(`SELECT COUNT(*) FROM paper_body_fts WHERE paper_body_fts MATCH 'alpha_word'`).Scan(&oldHits)
	_ = db.QueryRow(`SELECT COUNT(*) FROM paper_body_fts WHERE paper_body_fts MATCH 'beta_word'`).Scan(&newHits)
	if oldHits != 0 || newHits != 1 {
		t.Errorf("paper_body_fts hits = (old=%d, new=%d), want (0, 1)", oldHits, newHits)
	}
	if len(indexed) != 2 {
		t.Errorf("expected 2 OnIndexed callbacks, got %d", len(indexed))
	}

	// 4. Failed parse must NOT overwrite existing ok docling result.
	pMineru := fakeParser{name: "mineru", version: "1.2.0", configHash: "m1"}
	failedDoc, switchedFail, err := savePreparedForTest(ctx, db, libDir, "att-1", sha, pMineru, nil, errors.New("service timeout"), opts)
	if err != nil {
		t.Fatalf("SaveAndSelect failed parse: %v", err)
	}
	if failedDoc.Status != StatusFailed || failedDoc.IsCurrent || switchedFail {
		t.Fatalf("failed parse altered current state: doc=%+v switched=%v", failedDoc, switchedFail)
	}
	var curParser string
	if err := db.QueryRow(`SELECT parser FROM paper_docs WHERE attachment_id = 'att-1'`).Scan(&curParser); err != nil {
		t.Fatal(err)
	}
	if curParser != "docling" {
		t.Errorf("current parser changed after failed parse: got %q, want docling", curParser)
	}
}

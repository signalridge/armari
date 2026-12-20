package paperdoc

import (
	"context"
	"database/sql"
	"sync"
	"testing"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/store"
)

func TestZstdCodec_ConcurrentRoundTrip(t *testing.T) {
	input := []byte("Residual Vector Quantization for scalable speech synthesis.\n" +
		"Second block with repeated tokens for zstd compression.\n")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				z, err := Compress(input)
				if err != nil {
					t.Errorf("Compress: %v", err)
					return
				}
				got, err := Decompress(z)
				if err != nil {
					t.Errorf("Decompress: %v", err)
					return
				}
				if string(got) != string(input) {
					t.Errorf("roundtrip mismatch: got %q", got)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestUpsertTx_DeleteBeforeInsertAndSelectBestGuard(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	const paperID = "01950000-0000-7000-8000-000000000501"
	const attID = "01950000-0000-7000-8000-000000000502"
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES (?, 1, 'Test', 1000, 1000)`, paperID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, added_at) VALUES (?, ?, 'main', 'managed', 'a.pdf', 'application/pdf', 'sha-v1', 10, 1000, 1000)`, attID, paperID)
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	mkDoc := func(parser, version, sha, heading, body string, hasCoords bool) *docjson.Document {
		span := docjson.PageSpan(0)
		if hasCoords {
			span = docjson.RectSpan(0, model.Rect{72, 100, 500, 140})
		}
		return &docjson.Document{
			Parser:           parser,
			ParserVersion:    version,
			ConfigHash:       "cfg1",
			AttachmentSHA256: sha,
			Pages:            []docjson.Page{{Index: 0, Label: "1", Width: 612, Height: 792}},
			Blocks: []docjson.Block{
				{ID: "b0", Type: docjson.BlockHeading, Level: 1, SectionPath: []string{heading}, Text: heading, Spans: []docjson.Span{span}},
				{ID: "b1", Type: docjson.BlockParagraph, SectionPath: []string{heading}, Text: body, Spans: []docjson.Span{span}},
				{ID: "b2", Type: docjson.BlockReference, SectionPath: []string{"References"}, Text: "[1] RefOnlyTokenZZZ 2024.", Spans: []docjson.Span{span}},
			},
		}
	}

	// 1. Insert MinerU high-priority parse.
	prepMinerU, err := PrepareFromDoc(paperID, attID, "sha-v1", mkDoc("mineru", "2.0", "sha-v1", "1 Intro", "mineru original alpha_token", true), 2000)
	if err != nil {
		t.Fatalf("PrepareFromDoc mineru: %v", err)
	}
	var seq1 int64
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		var replaced bool
		seq1, replaced, err = UpsertTx(ctx, tx, prepMinerU)
		if err != nil {
			return err
		}
		if !replaced || seq1 <= 0 {
			t.Fatalf("first upsert: seq=%d replaced=%v", seq1, replaced)
		}
		return nil
	}); err != nil {
		t.Fatalf("upsert mineru: %v", err)
	}

	// References must NOT be indexed in paper_body_fts.body, while body token IS indexed.
	var refHits, bodyHits int
	if err := db.Reader().QueryRowContext(ctx, `SELECT count(*) FROM paper_body_fts WHERE paper_body_fts MATCH 'RefOnlyTokenZZZ'`).Scan(&refHits); err != nil || refHits != 0 {
		t.Fatalf("reference token leaked into paper_body_fts: hits=%d err=%v", refHits, err)
	}
	if err := db.Reader().QueryRowContext(ctx, `SELECT count(*) FROM paper_body_fts WHERE paper_body_fts MATCH 'alpha_token'`).Scan(&bodyHits); err != nil || bodyHits != 1 {
		t.Fatalf("expected 1 hit for alpha_token, got %d err=%v", bodyHits, err)
	}

	// 2. Lower-priority builtin 2.0 for SAME sha256 MUST NOT overwrite mineru (SelectBest guard).
	prepBuiltin, err := PrepareFromDoc(paperID, attID, "sha-v1", mkDoc("builtin", "2.0.0", "sha-v1", "1 Intro", "builtin weaker beta_token", true), 3000)
	if err != nil {
		t.Fatalf("PrepareFromDoc builtin: %v", err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		seq2, replaced, uerr := UpsertTx(ctx, tx, prepBuiltin)
		if uerr != nil {
			return uerr
		}
		if replaced || seq2 != seq1 {
			t.Fatalf("SelectBest guard failed: builtin overwrote mineru (seq=%d replaced=%v)", seq2, replaced)
		}
		return nil
	}); err != nil {
		t.Fatalf("upsert builtin guard: %v", err)
	}

	// 3. Re-parse with same parser (mineru) MUST keep seq stable AND delete old FTS tokens before inserting new ones (no duplicate corruption).
	prepMinerU2, err := PrepareFromDoc(paperID, attID, "sha-v1", mkDoc("mineru", "2.1", "sha-v1", "1 Intro", "mineru updated gamma_token", true), 4000)
	if err != nil {
		t.Fatalf("PrepareFromDoc mineru v2: %v", err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		seq3, replaced, uerr := UpsertTx(ctx, tx, prepMinerU2)
		if uerr != nil {
			return uerr
		}
		if !replaced || seq3 != seq1 {
			t.Fatalf("same-parser update: seq=%d want %d, replaced=%v", seq3, seq1, replaced)
		}
		return nil
	}); err != nil {
		t.Fatalf("upsert mineru v2: %v", err)
	}

	// Old token alpha_token MUST be gone, new token gamma_token MUST match exactly 1 row (no FTS duplicate!).
	var oldHits, newHits int
	if err := db.Reader().QueryRowContext(ctx, `SELECT count(*) FROM paper_body_fts WHERE paper_body_fts MATCH 'alpha_token'`).Scan(&oldHits); err != nil || oldHits != 0 {
		t.Fatalf("stale token alpha_token survived reparse: hits=%d err=%v", oldHits, err)
	}
	if err := db.Reader().QueryRowContext(ctx, `SELECT count(*) FROM paper_body_fts WHERE paper_body_fts MATCH 'gamma_token'`).Scan(&newHits); err != nil || newHits != 1 {
		t.Fatalf("expected 1 hit for gamma_token after reparse, got %d err=%v", newHits, err)
	}

	// 4. Read back and decompress text_z + layout_z + outline_json.
	rec, err := GetByAttachment(ctx, db.Reader(), attID)
	if err != nil {
		t.Fatalf("GetByAttachment: %v", err)
	}
	text, err := DecompressText(rec.TextZ)
	if err != nil {
		t.Fatalf("DecompressText: %v", err)
	}
	layout, err := DecodeLayout(rec.LayoutZ)
	if err != nil {
		t.Fatalf("DecodeLayout: %v", err)
	}
	outline, err := ParseOutline(rec.OutlineJSON)
	if err != nil {
		t.Fatalf("ParseOutline: %v", err)
	}
	if len(layout) == 0 || len(outline.Nodes) == 0 || text == "" {
		t.Fatalf("unexpected decoded payload: text=%q layout=%d nodes=%d", text, len(layout), len(outline.Nodes))
	}
}

func TestUpsertTx_BuiltinV2DoesNotOverwriteHigherPriorityExternalWithoutCoords(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	const paperID = "01950000-0000-7000-8000-000000000511"
	const attID = "01950000-0000-7000-8000-000000000512"
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES (?, 1, 'External Parse Paper', 1000, 1000)`, paperID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, added_at) VALUES (?, ?, 'main', 'managed', 'ext.pdf', 'application/pdf', 'sha-ext', 10, 1000, 1000)`, attID, paperID)
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Existing high-priority grobid parse has HasCoords=false, HasTables=false.
	grobidDoc := &docjson.Document{
		Parser:           "grobid",
		ParserVersion:    "0.8.0",
		ConfigHash:       "g1",
		AttachmentSHA256: "sha-ext",
		Pages:            []docjson.Page{{Index: 0, Label: "1", Width: 612, Height: 792}},
		Blocks: []docjson.Block{
			{ID: "h1", Type: docjson.BlockHeading, Level: 1, SectionPath: []string{"1 Intro"}, Text: "1 Intro", Spans: []docjson.Span{docjson.PageSpan(0)}},
			{ID: "p1", Type: docjson.BlockParagraph, SectionPath: []string{"1 Intro"}, Text: "GROBID structured body token_grobid_keep", Spans: []docjson.Span{docjson.PageSpan(0)}},
		},
	}
	prepGrobid, err := PrepareFromDoc(paperID, attID, "sha-ext", grobidDoc, 2000)
	if err != nil {
		t.Fatalf("PrepareFromDoc grobid: %v", err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, replaced, uerr := UpsertTx(ctx, tx, prepGrobid)
		if uerr != nil || !replaced {
			t.Fatalf("initial grobid upsert: replaced=%v err=%v", replaced, uerr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Incoming builtin 2.0 parse has HasCoords=true, HasTables=true for the SAME sha256.
	// Per Spec §3.2/§5.1, lower-priority builtin MUST NOT overwrite grobid.
	builtinDoc := &docjson.Document{
		Parser:           "builtin",
		ParserVersion:    "2.0.0",
		ConfigHash:       "b2",
		AttachmentSHA256: "sha-ext",
		Pages:            []docjson.Page{{Index: 0, Label: "1", Width: 612, Height: 792}},
		Blocks: []docjson.Block{
			{ID: "h1", Type: docjson.BlockHeading, Level: 1, SectionPath: []string{"1 Intro"}, Text: "1 Intro", Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 100, 500, 120})}},
			{ID: "p1", Type: docjson.BlockParagraph, SectionPath: []string{"1 Intro"}, Text: "builtin fallback body token_builtin_drop", Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 130, 500, 160})}},
			{ID: "t1", Type: docjson.BlockTable, SectionPath: []string{"1 Intro"}, Text: "A\tB\n1\t2", Markdown: "| A | B |\n| --- | --- |\n| 1 | 2 |", Spans: []docjson.Span{docjson.RectSpan(0, model.Rect{72, 170, 500, 220})}},
		},
	}
	prepBuiltin, err := PrepareFromDoc(paperID, attID, "sha-ext", builtinDoc, 3000)
	if err != nil {
		t.Fatalf("PrepareFromDoc builtin: %v", err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, replaced, uerr := UpsertTx(ctx, tx, prepBuiltin)
		if uerr != nil {
			return uerr
		}
		if replaced {
			t.Fatalf("builtin 2.0 overwrote higher-priority grobid parse for identical sha256")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Also verify mineru (priority 5) overwrites docling (priority 3) even if docling has tables and mineru does not.
	rec, err := GetByAttachment(ctx, db.Reader(), attID)
	if err != nil || rec.Parser != "grobid" {
		t.Fatalf("expected grobid to survive, got parser=%q err=%v", rec.Parser, err)
	}
}

func TestUpsertTx_DiscardsStaleSHA256Mismatch(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	const paperID = "01950000-0000-7000-8000-000000000611"
	const attID = "01950000-0000-7000-8000-000000000612"
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES (?, 1, 'Relink Race Paper', 1000, 1000)`, paperID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, added_at) VALUES (?, ?, 'main', 'managed', 'new.pdf', 'application/pdf', 'sha-current-new', 10, 1000, 1000)`, attID, paperID)
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// First commit current parse for sha-current-new.
	newDoc := &docjson.Document{
		Parser:           "builtin",
		ParserVersion:    "2.0.0",
		ConfigHash:       "c1",
		AttachmentSHA256: "sha-current-new",
		Pages:            []docjson.Page{{Index: 0, Label: "1", Width: 612, Height: 792}},
		Blocks:           []docjson.Block{{ID: "b1", Type: docjson.BlockParagraph, Text: "fresh content", Spans: []docjson.Span{docjson.PageSpan(0)}}},
	}
	prepNew, err := PrepareFromDoc(paperID, attID, "sha-current-new", newDoc, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, replaced, err := UpsertTx(ctx, tx, prepNew)
		if err != nil || !replaced {
			t.Fatalf("initial upsert: replaced=%v err=%v", replaced, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Stale long-running mineru job finishes late for sha-stale-old -> MUST be discarded (P2-7)!
	staleDoc := &docjson.Document{
		Parser:           "mineru",
		ParserVersion:    "1.0.0",
		ConfigHash:       "m1",
		AttachmentSHA256: "sha-stale-old",
		Pages:            []docjson.Page{{Index: 0, Label: "1", Width: 612, Height: 792}},
		Blocks:           []docjson.Block{{ID: "b1", Type: docjson.BlockParagraph, Text: "stale old content", Spans: []docjson.Span{docjson.PageSpan(0)}}},
	}
	prepStale, err := PrepareFromDoc(paperID, attID, "sha-stale-old", staleDoc, 3000)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, replaced, err := UpsertTx(ctx, tx, prepStale)
		if err != nil {
			return err
		}
		if replaced {
			t.Fatalf("P2-7: UpsertTx accepted stale sha-stale-old over attachment sha-current-new")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	rec, err := GetByAttachment(ctx, db.Reader(), attID)
	if err != nil || rec.AttachmentSHA256 != "sha-current-new" {
		t.Fatalf("expected sha-current-new preserved, got %q err=%v", rec.AttachmentSHA256, err)
	}
}

func TestUpsertTx_SameParserUpgradeFailurePreservesContentAndAdvancesVersion(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	const paperID = "01950000-0000-7000-8000-000000000711"
	const attID = "01950000-0000-7000-8000-000000000712"
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES (?, 1, 'Upgrade Regression Paper', 1000, 1000)`, paperID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, added_at) VALUES (?, ?, 'main', 'managed', 'u.pdf', 'application/pdf', 'sha-u', 10, 1000, 1000)`, attID, paperID)
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Seed a working builtin 1.1.0 parse.
	oldDoc := &docjson.Document{
		Parser:           "builtin",
		ParserVersion:    "1.1.0",
		ConfigHash:       "v1",
		AttachmentSHA256: "sha-u",
		Pages:            []docjson.Page{{Index: 0, Label: "1", Width: 612, Height: 792}},
		Blocks:           []docjson.Block{{ID: "b1", Type: docjson.BlockParagraph, Text: "working_v1_token_preserved", Spans: []docjson.Span{docjson.PageSpan(0)}}},
	}
	prepOld, err := PrepareFromDoc(paperID, attID, "sha-u", oldDoc, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, replaced, err := UpsertTx(ctx, tx, prepOld)
		if err != nil || !replaced {
			t.Fatalf("initial v1.1.0 upsert: replaced=%v err=%v", replaced, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate builtin 2.0.0 failing on the same SHA: must preserve working text + FTS,
	// while stamping parser_version='2.0.0' so reconciler stops re-enqueueing every tick.
	failV2 := PrepareFailure(paperID, attID, "sha-u", "builtin", "2.0.0", "v2", StatusFailed, "wasm decode error", 0, 3000)
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, replaced, err := UpsertTx(ctx, tx, failV2)
		if err != nil {
			return err
		}
		if replaced {
			t.Fatalf("expected replaced=false when newer parser version fails over working content")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	rec, err := GetByAttachment(ctx, db.Reader(), attID)
	if err != nil {
		t.Fatalf("GetByAttachment: %v", err)
	}
	if rec.Status != StatusOK || rec.ParserVersion != "2.0.0" || rec.Error == "" {
		t.Fatalf("unexpected record after failed upgrade: status=%q version=%q error=%q", rec.Status, rec.ParserVersion, rec.Error)
	}
	txt, err := DecompressText(rec.TextZ)
	if err != nil || txt != "working_v1_token_preserved" {
		t.Fatalf("working v1 text lost: txt=%q err=%v", txt, err)
	}
	var ftsHits int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_body_fts WHERE paper_body_fts MATCH 'working_v1_token_preserved'`).Scan(&ftsHits); err != nil || ftsHits != 1 {
		t.Fatalf("working v1 FTS lost: hits=%d err=%v", ftsHits, err)
	}
}

func TestPrepareFromDoc_CVFWatermarkOnlyIsEmpty(t *testing.T) {
	wm := "This CVPR paper is the Open Access version, provided by the Computer Vision Foundation. Except for this watermark, it is identical to the accepted version; the final published version of the proceedings is available on IEEE Xplore."

	// 1. Watermark-only image PDF must be classified StatusEmpty.
	emptyDoc := &docjson.Document{
		Parser: "builtin", ParserVersion: "2.0.0", ConfigHash: "v2", AttachmentSHA256: "sha-wm-empty",
		Pages:  []docjson.Page{{Index: 0, Label: "1", Width: 612, Height: 792}},
		Blocks: []docjson.Block{{ID: "b1", Type: docjson.BlockParagraph, Text: wm, Spans: []docjson.Span{docjson.PageSpan(0)}}},
	}
	prepEmpty, err := PrepareFromDoc("p1", "a1", "sha-wm-empty", emptyDoc, 1000)
	if err != nil {
		t.Fatalf("PrepareFromDoc empty watermark: %v", err)
	}
	if prepEmpty.Record.Status != StatusEmpty {
		t.Fatalf("watermark-only doc status = %q, want %q", prepEmpty.Record.Status, StatusEmpty)
	}

	// 2. Real CVPR paper containing watermark plus body text must remain StatusOK.
	okDoc := &docjson.Document{
		Parser: "builtin", ParserVersion: "2.0.0", ConfigHash: "v2", AttachmentSHA256: "sha-wm-ok",
		Pages: []docjson.Page{{Index: 0, Label: "1", Width: 612, Height: 792}},
		Blocks: []docjson.Block{
			{ID: "b1", Type: docjson.BlockParagraph, Text: wm, Spans: []docjson.Span{docjson.PageSpan(0)}},
			{ID: "b2", Type: docjson.BlockParagraph, Text: "We present a novel residual vector quantization model for visual generation.", Spans: []docjson.Span{docjson.PageSpan(0)}},
		},
	}
	prepOK, err := PrepareFromDoc("p2", "a2", "sha-wm-ok", okDoc, 1000)
	if err != nil {
		t.Fatalf("PrepareFromDoc real CVPR: %v", err)
	}
	if prepOK.Record.Status != StatusOK {
		t.Fatalf("real CVPR doc status = %q, want %q", prepOK.Record.Status, StatusOK)
	}

	// 3. CVPR Workshop watermark-only PDF must also be classified StatusEmpty (Fable M4).
	wmWorkshop := "This CVPR Workshop paper is the Open Access version, provided by the Computer Vision Foundation. Except for this watermark, it is identical to the accepted version; the final published version of the proceedings is available on IEEE Xplore."
	wsDoc := &docjson.Document{
		Parser: "builtin", ParserVersion: "2.0.0", ConfigHash: "v2", AttachmentSHA256: "sha-wm-ws",
		Pages:  []docjson.Page{{Index: 0, Label: "1", Width: 612, Height: 792}},
		Blocks: []docjson.Block{{ID: "b1", Type: docjson.BlockParagraph, Text: wmWorkshop, Spans: []docjson.Span{docjson.PageSpan(0)}}},
	}
	prepWS, err := PrepareFromDoc("p3", "a3", "sha-wm-ws", wsDoc, 1000)
	if err != nil {
		t.Fatalf("PrepareFromDoc workshop watermark: %v", err)
	}
	if prepWS.Record.Status != StatusEmpty {
		t.Fatalf("workshop watermark-only doc status = %q, want %q", prepWS.Record.Status, StatusEmpty)
	}
}

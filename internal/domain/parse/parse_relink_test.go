package parse

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/docjson"
)

func okResultFor(parser, version, cfg, sha, text string) *Result {
	return &Result{Doc: &docjson.Document{
		Parser:           parser,
		ParserVersion:    version,
		ConfigHash:       cfg,
		AttachmentSHA256: sha,
		Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
		Blocks: []docjson.Block{
			{ID: "b1", Type: docjson.BlockParagraph, Text: text, Spans: []docjson.Span{docjson.PageSpan(0)}},
		},
	}}
}

// A relinked attachment must not keep a parse of its previous content as current.
func TestRelinkedAttachmentDropsOldParseAsCurrent(t *testing.T) {
	ctx := context.Background()
	_, db := openTestStore(t)
	libDir := t.TempDir()
	oldSHA, newSHA := strings.Repeat("a", 64), strings.Repeat("c", 64)
	seedPaperAndAttachment(t, db, "paper-1", "att-1", oldSHA)
	enq := &stubChunkEnqueuer{}
	p := fakeParser{name: "builtin", version: "1.0.0", configHash: "c1"}

	text := "A long and sufficiently rich body of text extracted from the original PDF page."
	old, _, err := savePreparedForTest(ctx, db, libDir, "att-1", oldSHA, p, okResultFor("builtin", "1.0.0", "c1", oldSHA, text), nil, SaveOptions{JobEnqueuer: enq})
	if err != nil || !old.IsCurrent {
		t.Fatalf("save old parse: doc=%+v err=%v", old, err)
	}

	// Relink: the attachment now holds different content.
	if _, err := db.Exec(`UPDATE attachments SET sha256 = ? WHERE id = 'att-1'`, newSHA); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	switched, err := ReconcileCurrentTx(ctx, tx, "paper-1", "att-1", enq, time.Now().UnixMilli())
	if err != nil || switched {
		t.Fatalf("Reconcile after relink: switched=%v err=%v", switched, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var cur int
	if err := db.QueryRow(`SELECT count(*) FROM parsed_docs WHERE attachment_id = 'att-1' AND is_current = 1`).Scan(&cur); err != nil || cur != 0 {
		t.Fatalf("current parses after relink = %d (err %v), want 0", cur, err)
	}

	// The new content's parse becomes current even though it is shorter.
	nu, switched, err := savePreparedForTest(ctx, db, libDir, "att-1", newSHA, p, okResultFor("builtin", "1.0.0", "c1", newSHA, "Short but enough text for the new PDF."), nil, SaveOptions{JobEnqueuer: enq})
	if err != nil || !nu.IsCurrent || !switched {
		t.Fatalf("save new parse: doc=%+v switched=%v err=%v", nu, switched, err)
	}
}

// The same PDF attached to two papers gets one parse row per attachment.
func TestSameContentOnTwoAttachmentsBothParse(t *testing.T) {
	ctx := context.Background()
	_, db := openTestStore(t)
	libDir := t.TempDir()
	sha := strings.Repeat("d", 64)
	seedPaperAndAttachment(t, db, "paper-1", "att-1", sha)
	now := time.Now().UnixMilli()
	if _, err := db.Exec(`INSERT INTO papers(id, seq, title, added_at, updated_at) VALUES ('paper-2', 2, 'Second', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
		VALUES ('att-2', 'paper-2', 'main', 'managed', 'papers/02/test.pdf', 'application/pdf', ?, 1024, ?, 'ok', ?)`, sha, now, now); err != nil {
		t.Fatal(err)
	}
	enq := &stubChunkEnqueuer{}
	p := fakeParser{name: "builtin", version: "1.0.0", configHash: "c1"}
	text := "Shared PDF with enough extracted body text to be selected as the current parse."
	for _, att := range []string{"att-1", "att-2"} {
		d, _, err := savePreparedForTest(ctx, db, libDir, att, sha, p, okResultFor("builtin", "1.0.0", "c1", sha, text), nil, SaveOptions{JobEnqueuer: enq})
		if err != nil {
			t.Fatalf("save parse for %s: %v", att, err)
		}
		if !d.IsCurrent || d.AttachmentID != att {
			t.Fatalf("parse for %s: %+v", att, d)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM parsed_docs WHERE is_current = 1`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("current parses = %d (err %v), want 2", n, err)
	}
}

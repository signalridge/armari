package library_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
)

func TestAnnotations_SyncIntoPaperFTSAndStartupBackfill(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	lib, db, _ := openTestLibrary(t, func() time.Time { return now })

	p := &model.Paper{Title: "Speech Paper"}
	if err := lib.CreatePaper(ctx, p); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}
	const attID = "01950000-0000-7000-8000-000000000901"
	insertTestAttachment(t, db, attID, p.ID, "main", "managed", "p.pdf", "sha1")

	matchCount := func(term string) int {
		var cnt int
		if err := db.Reader().QueryRowContext(ctx, `SELECT count(*) FROM paper_fts WHERE paper_fts MATCH ?`, term).Scan(&cnt); err != nil {
			t.Fatalf("query paper_fts %q: %v", term, err)
		}
		return cnt
	}

	var annID string
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		rec, _, err := library.CreateAnnotationTx(ctx, tx, now.UnixMilli(), model.CreateAnnotationInput{
			AttachmentID: attID,
			Type:         "highlight",
			Text:         "uniquehighlightquote99",
			Comment:      "insightfulcomment88",
			PageIndex:    2,
			Rects:        []model.Rect{{10, 20, 100, 40}},
		})
		if err != nil {
			return err
		}
		annID = rec.ID
		return nil
	}); err != nil {
		t.Fatalf("CreateAnnotationTx: %v", err)
	}
	if matchCount(`"uniquehighlightquote99"`) != 1 || matchCount(`"insightfulcomment88"`) != 1 {
		t.Fatalf("annotation text/comment not synced into paper_fts.notes")
	}

	newComment := "revisedcomment77"
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, _, err := library.PatchAnnotationTx(ctx, tx, now.UnixMilli()+1, annID, nil, library.AnnotationPatch{Comment: &newComment})
		return err
	}); err != nil {
		t.Fatalf("PatchAnnotationTx: %v", err)
	}
	if matchCount(`"insightfulcomment88"`) != 0 || matchCount(`"revisedcomment77"`) != 1 {
		t.Fatalf("patched annotation comment not refreshed in paper_fts.notes")
	}

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM paper_fts`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES ('index.annotations_fts_backfill_v2', 'true') ON CONFLICT(key) DO UPDATE SET value = 'true'`)
		return err
	}); err != nil {
		t.Fatalf("seed backfill flag: %v", err)
	}
	synced, err := lib.BackfillAnnotatedPapersFTS(ctx)
	if err != nil || synced != 1 {
		t.Fatalf("BackfillAnnotatedPapersFTS = (%d, %v), want (1, nil)", synced, err)
	}
	if matchCount(`"revisedcomment77"`) != 1 {
		t.Fatalf("backfilled annotation not searchable in paper_fts")
	}
	if synced2, err := lib.BackfillAnnotatedPapersFTS(ctx); err != nil || synced2 != 0 {
		t.Fatalf("second BackfillAnnotatedPapersFTS = (%d, %v), want (0, nil)", synced2, err)
	}

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, _, err := library.DeleteAnnotationTx(ctx, tx, annID)
		return err
	}); err != nil {
		t.Fatalf("DeleteAnnotationTx: %v", err)
	}
	if matchCount(`"revisedcomment77"`) != 0 || matchCount(`"uniquehighlightquote99"`) != 0 {
		t.Fatalf("deleted annotation text remained in paper_fts.notes")
	}
}

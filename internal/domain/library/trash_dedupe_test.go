package library_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/store"
)

func insertTestAttachment(t *testing.T, db *store.DB, id, paperID, role, linkMode, path, sha string) {
	t.Helper()
	err := db.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `
			INSERT INTO attachments (
				id, paper_id, role, link_mode, path, content_type,
				sha256, size, mtime, state, added_at
			) VALUES (?, ?, ?, ?, ?, 'application/pdf', ?, 1234, 1700000000, 'ok', 1700000000)
		`, id, paperID, role, linkMode, path, sha)
		return err
	})
	if err != nil {
		t.Fatalf("insertTestAttachment %s: %v", id, err)
	}
}

func insertTestAnnotation(t *testing.T, db *store.DB, id, attachmentID, text string) {
	t.Helper()
	err := db.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `
			INSERT INTO annotations (
				id, attachment_id, type, text, page_index, rects, sort_index, created_at, updated_at
			) VALUES (?, ?, 'highlight', ?, 0, '[[0,0,10,10]]', '00001', 1700000000, 1700000000)
		`, id, attachmentID, text)
		return err
	})
	if err != nil {
		t.Fatalf("insertTestAnnotation %s: %v", id, err)
	}
}

func TestTrashSoftDeleteRestoreAndPurge(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	lib, db, _ := openTestLibrary(t, func() time.Time { return now })

	// Create a real file in TempDir to verify PurgeExpiredTrash does NOT delete files on disk.
	diskDir := t.TempDir()
	managedRel := "papers/01/p1/main.pdf"
	managedAbs := filepath.Join(diskDir, managedRel)
	if err := os.MkdirAll(filepath.Dir(managedAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managedAbs, []byte("%PDF-1.4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkedAbs := filepath.Join(diskDir, "external.pdf")
	if err := os.WriteFile(linkedAbs, []byte("%PDF-1.4\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p1 := &model.Paper{
		Status:   model.StatusOK,
		Title:    "Deep Residual Learning",
		Year:     intPtr(2016),
		DOI:      "10.1109/cvpr.2016.90",
		Creators: []model.Creator{{Family: "He", Given: "Kaiming", Role: "author"}},
	}
	if err := lib.CreatePaper(ctx, p1); err != nil {
		t.Fatal(err)
	}
	if p1.CitationKey != "he2016deep" {
		t.Fatalf("p1 CitationKey = %q, want he2016deep", p1.CitationKey)
	}
	insertTestAttachment(t, db, "att-managed", p1.ID, "main", model.LinkManaged, managedRel, "aaaa")
	insertTestAttachment(t, db, "att-linked", p1.ID, "supplement", model.LinkLinked, linkedAbs, "bbbb")

	// Soft-delete p1.
	if err := lib.SoftDeletePaper(ctx, p1.ID); err != nil {
		t.Fatalf("SoftDeletePaper: %v", err)
	}

	// Excluded from normal List and FTS, present in ListTrash.
	_, total, _ := lib.List(ctx, "Residual", library.SortDefault, 0, 10)
	if total != 0 {
		t.Fatalf("soft-deleted paper still returned in List: total=%d", total)
	}
	trash, trashTotal, err := lib.ListTrash(ctx, "", library.SortDefault, 0, 10)
	if err != nil || trashTotal != 1 || trash[0].ID != p1.ID {
		t.Fatalf("ListTrash got total=%d err=%v", trashTotal, err)
	}

	// Add an active paper p2 that gets the same citation key and matches p1's title/DOI.
	now = now.Add(time.Hour)
	p2 := &model.Paper{
		Status:   model.StatusOK,
		Title:    "Deep Residual Learning!",
		Year:     intPtr(2016),
		DOI:      "10.1109/cvpr.2016.90",
		Creators: []model.Creator{{Family: "He", Given: "Kaiming", Role: "author"}},
	}
	if err := lib.CreatePaper(ctx, p2); err != nil {
		t.Fatal(err)
	}
	if p2.CitationKey != "he2016deep" {
		t.Fatalf("p2 CitationKey = %q, want he2016deep", p2.CitationKey)
	}

	// Restore p1: must NOT fail despite citation_key collision and duplicate DOI/title.
	res, err := lib.RestorePaper(ctx, p1.ID)
	if err != nil {
		t.Fatalf("RestorePaper failed: %v", err)
	}
	if !res.CitationKeyReassigned || res.Paper.CitationKey != "he2016deepa" {
		t.Fatalf("RestorePaper citation key = %q (reassigned=%v), want he2016deepa", res.Paper.CitationKey, res.CitationKeyReassigned)
	}
	if len(res.Duplicates) != 1 || res.Duplicates[0].PaperID != p2.ID {
		t.Fatalf("RestorePaper duplicates = %+v, want p2", res.Duplicates)
	}
	if got, _ := lib.GetPaper(ctx, p1.ID); len(got.Extra["suspected_duplicates"].([]any)) == 0 {
		t.Fatalf("restored paper missing suspected_duplicates mark: %+v", got.Extra)
	}

	// Soft-delete p1 again, verify 29 days later NOT purged, 31 days later purged.
	if err := lib.SoftDeletePaper(ctx, p1.ID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(29 * 24 * time.Hour)
	earlyPurge, err := lib.PurgeExpiredTrash(ctx, 0)
	if err != nil || len(earlyPurge.PurgedPaperIDs) != 0 {
		t.Fatalf("29-day purge should not delete p1: %+v, err=%v", earlyPurge, err)
	}

	// Add a paper_docs + paper_body_fts entry for p1 to confirm purge cascades and cleans paper_body_fts too.
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		var attID string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM attachments WHERE paper_id = ? LIMIT 1`, p1.ID).Scan(&attID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO paper_docs (seq, attachment_id, paper_id, attachment_sha256, parser, parser_version, config_hash, status, outline_json, text_z, updated_at) VALUES (77, ?, ?, 'sha', 'builtin', '2.0.0', 'cfg', 'ok', '{}', X'00', 1000)`,
			attID, p1.ID,
		); err != nil {
			return err
		}
		return ftsindex.InsertPaperBody(ctx, tx, 77, ftsindex.PaperBodyDoc{Headings: "Intro", Body: "residual body text"})
	}); err != nil {
		t.Fatal(err)
	}

	now = now.Add(2 * 24 * time.Hour)
	purgeRes, err := lib.PurgeExpiredTrash(ctx, 0)
	if err != nil {
		t.Fatalf("31-day purge failed: %v", err)
	}
	if !slices.Equal(purgeRes.PurgedPaperIDs, []string{p1.ID}) {
		t.Fatalf("PurgedPaperIDs = %v, want [%s]", purgeRes.PurgedPaperIDs, p1.ID)
	}
	// Only managed path returned, never linked path.
	if !slices.Equal(purgeRes.AttachmentPaths, []string{managedRel}) {
		t.Fatalf("AttachmentPaths = %v, want [%s]", purgeRes.AttachmentPaths, managedRel)
	}
	// Files on disk must still exist (files package is responsible for deleting them).
	if _, err := os.Stat(managedAbs); err != nil {
		t.Fatalf("library must not delete files from disk itself: %v", err)
	}
	if _, err := os.Stat(linkedAbs); err != nil {
		t.Fatalf("linked file was touched: %v", err)
	}
	// paper_body_fts row cleaned by cascade + trigger.
	var bodyHits int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_body_fts WHERE paper_body_fts MATCH '"residual"'`).Scan(&bodyHits); err != nil {
		t.Fatal(err)
	}
	if bodyHits != 0 {
		t.Fatalf("paper_body_fts still has %d rows after purge", bodyHits)
	}
	// p2's suspected_duplicates referencing p1 was cleaned up.
	p2After, err := lib.GetPaper(ctx, p2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p2After.Extra["suspected_duplicates"]; ok {
		t.Fatalf("p2 suspected_duplicates should be cleared after p1 purge: %+v", p2After.Extra)
	}
}

func TestDeduplicationAndMerge(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	lib, db, _ := openTestLibrary(t, func() time.Time { return now })

	existing := &model.Paper{
		Status:   model.StatusOK,
		Title:    "Attention Is All You Need",
		Abstract: "Original abstract",
		Year:     intPtr(2017),
		Venue:    "NeurIPS",
		DOI:      "10.5555/3295222.3295349",
		ArXivID:  "1706.03762",
		Creators: []model.Creator{{Family: "Vaswani", Given: "Ashish", Role: "author"}},
		Tags:     []model.Tag{{Name: "transformers", Source: "auto"}},
	}
	if err := lib.CreatePaper(ctx, existing); err != nil {
		t.Fatal(err)
	}
	insertTestAttachment(t, db, "att-existing-main", existing.ID, "main", model.LinkManaged, "papers/ex/main.pdf", "hash1")

	// 1. Unmodified draft with matching arXiv ID -> auto-merges attachment as supplement and deletes draft.
	draft := &model.Paper{
		Status:  model.StatusDraft,
		Title:   "1706.03762v5.pdf",
		ArXivID: "https://arxiv.org/abs/1706.03762v5",
	}
	if err := lib.CreatePaper(ctx, draft); err != nil {
		t.Fatal(err)
	}
	insertTestAttachment(t, db, "att-draft-main", draft.ID, "main", model.LinkManaged, "papers/dr/main.pdf", "hash2")

	res, err := lib.ResolveDuplicateDraft(ctx, draft.ID)
	if err != nil {
		t.Fatalf("ResolveDuplicateDraft: %v", err)
	}
	if !res.AutoMerged || res.KeptPaperID != existing.ID || res.RemovedDraftID != draft.ID {
		t.Fatalf("unexpected auto-merge resolution: %+v", res)
	}
	if _, err := lib.GetPaper(ctx, draft.ID); err != library.ErrNotFound {
		t.Fatalf("draft should be deleted after auto-merge, got err=%v", err)
	}
	existingAfter, err := lib.GetPaper(ctx, existing.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(existingAfter.Attachments) != 2 {
		t.Fatalf("expected 2 attachments after auto-merge, got %d", len(existingAfter.Attachments))
	}
	var foundSupp bool
	for _, a := range existingAfter.Attachments {
		if a.ID == "att-draft-main" && a.Role == "supplement" {
			foundSupp = true
		}
	}
	if !foundSupp {
		t.Fatalf("moved attachment should have role=supplement: %+v", existingAfter.Attachments)
	}

	// 2. Title + year (±1) duplicate -> marked as suspected duplicate, not auto-merged.
	nearYear := &model.Paper{
		Status: model.StatusDraft,
		Title:  "attention: is all you need!",
		Year:   intPtr(2018),
	}
	if err := lib.CreatePaper(ctx, nearYear); err != nil {
		t.Fatal(err)
	}
	res2, err := lib.ResolveDuplicateDraft(ctx, nearYear.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res2.AutoMerged || !res2.MarkedDuplicate {
		t.Fatalf("title+year match should mark duplicate without auto-merge: %+v", res2)
	}

	// Year diff > 1 does NOT match by title.
	farYear := &model.Paper{
		Status: model.StatusDraft,
		Title:  "Attention Is All You Need",
		Year:   intPtr(2020),
	}
	if err := lib.CreatePaper(ctx, farYear); err != nil {
		t.Fatal(err)
	}
	cands, err := lib.FindDuplicates(ctx, farYear.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 0 {
		t.Fatalf("year diff > 1 should not match: %+v", cands)
	}

	// 3. Manual merge of nearYear into existing.
	col1, err := lib.CreateCollection(ctx, "", "NLP", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.AddPaperToCollection(ctx, col1.ID, nearYear.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.AddPaperTag(ctx, nearYear.ID, "transformers", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.AddPaperTag(ctx, nearYear.ID, "seq2seq", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.CreateNote(ctx, nearYear.ID, "Note from duplicate"); err != nil {
		t.Fatal(err)
	}
	insertTestAttachment(t, db, "att-near-main", nearYear.ID, "main", model.LinkManaged, "papers/ny/main.pdf", "hash3")
	insertTestAnnotation(t, db, "ann-near-1", "att-near-main", "important quote")

	// Update nearYear abstract via user edit so we can choose it in MergePapers.
	if _, err := lib.UpdatePaper(ctx, nearYear.ID, library.PaperUpdate{
		Abstract: strPtr("Better merged abstract"),
	}); err != nil {
		t.Fatal(err)
	}

	merged, err := lib.MergePapers(ctx, existing.ID, nearYear.ID, library.MergeOptions{
		TakeFromSource: []string{"abstract"},
	})
	if err != nil {
		t.Fatalf("MergePapers: %v", err)
	}
	if merged.Abstract != "Better merged abstract" {
		t.Fatalf("merged Abstract = %q", merged.Abstract)
	}
	if merged.CitationKey != existing.CitationKey {
		t.Fatalf("merged CitationKey = %q, want kept %q", merged.CitationKey, existing.CitationKey)
	}
	if len(merged.Attachments) != 3 {
		t.Fatalf("merged Attachments = %d, want 3", len(merged.Attachments))
	}
	if len(merged.Collections) != 1 || merged.Collections[0] != col1.ID {
		t.Fatalf("merged Collections = %v, want [%s]", merged.Collections, col1.ID)
	}
	// Tag "transformers" should be upgraded to "user" source and "seq2seq" added.
	tagSrc := map[string]string{}
	for _, tg := range merged.Tags {
		tagSrc[tg.Name] = tg.Source
	}
	if tagSrc["transformers"] != "user" || tagSrc["seq2seq"] != "user" {
		t.Fatalf("merged Tags = %+v", merged.Tags)
	}
	notes, err := lib.ListNotes(ctx, existing.ID)
	if err != nil || len(notes) != 1 || notes[0].BodyMD != "Note from duplicate" {
		t.Fatalf("merged Notes = %+v, err=%v", notes, err)
	}
	// Annotations moved via attachment_id!
	var annCount int
	if err := db.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM annotations a JOIN attachments att ON att.id = a.attachment_id WHERE att.paper_id = ?`,
		existing.ID,
	).Scan(&annCount); err != nil || annCount != 1 {
		t.Fatalf("merged annotation count = %d, err=%v", annCount, err)
	}
	// Source paper deleted.
	if _, err := lib.GetPaper(ctx, nearYear.ID); err != library.ErrNotFound {
		t.Fatalf("source paper should be deleted after merge, got err=%v", err)
	}
}

func TestMergePapersPreservesFeedEntryLinkage(t *testing.T) {
	ctx := context.Background()
	lib, db, _ := openTestLibrary(t, nil)

	keep := &model.Paper{Title: "Keep Paper", Status: model.StatusOK, DOI: "10.1000/keep"}
	src := &model.Paper{Title: "Source Paper", Status: model.StatusOK, DOI: "10.1000/src"}
	if err := lib.CreatePaper(ctx, keep); err != nil {
		t.Fatalf("create keep: %v", err)
	}
	if err := lib.CreatePaper(ctx, src); err != nil {
		t.Fatalf("create src: %v", err)
	}

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO subscriptions(id, name, kind, enabled, created_at, updated_at)
			VALUES ('sub-1', 'Test Feed', 'rss', 1, 1000, 1000)
		`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO feed_entries(id, subscription_id, external_id, title, paper_id, fetched_at)
			VALUES ('fe-1', 'sub-1', 'ext-1', 'Source Paper', ?, 1000)
		`, src.ID)
		return err
	}); err != nil {
		t.Fatalf("seed feed_entries: %v", err)
	}

	if _, err := lib.MergePapers(ctx, keep.ID, src.ID, library.MergeOptions{}); err != nil {
		t.Fatalf("MergePapers: %v", err)
	}

	var linkedPaperID sql.NullString
	if err := db.Reader().QueryRowContext(ctx, `SELECT paper_id FROM feed_entries WHERE id = 'fe-1'`).Scan(&linkedPaperID); err != nil {
		t.Fatalf("query feed_entries: %v", err)
	}
	if !linkedPaperID.Valid || linkedPaperID.String != keep.ID {
		t.Fatalf("feed_entries.paper_id = %+v, want %q", linkedPaperID, keep.ID)
	}
}

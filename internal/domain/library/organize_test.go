package library_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/library/query"
	"github.com/signalridge/armari/internal/domain/model"
)

func TestTagsAndFTSSync(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000100, 0)
	lib, _, notifier := openTestLibrary(t, func() time.Time { return now })

	p := &model.Paper{Status: model.StatusOK, Title: "Attention Paper"}
	if err := lib.CreatePaper(ctx, p); err != nil {
		t.Fatal(err)
	}
	notifier.reset()

	tag, err := lib.AddPaperTag(ctx, p.ID, "机器学习", "user")
	if err != nil {
		t.Fatalf("AddPaperTag: %v", err)
	}
	if tag.Count != 0 { // AddPaperTag returns created/attached tag without count; ListTags computes count
	}

	// Search by tag text via FTS.
	hits, total, err := lib.List(ctx, "机器学习", library.SortDefault, 0, 10)
	if err != nil || total != 1 || hits[0].ID != p.ID {
		t.Fatalf("search by tag before rename: total=%d err=%v", total, err)
	}

	// Rename tag -> updates paper_fts in same tx.
	renamed, err := lib.UpdateTag(ctx, tag.ID, "深度学习", "#3b82f6")
	if err != nil {
		t.Fatalf("UpdateTag: %v", err)
	}
	if renamed.Name != "深度学习" || renamed.Count != 1 {
		t.Fatalf("renamed tag = %+v", renamed)
	}

	hits, total, err = lib.List(ctx, "机器学习", library.SortDefault, 0, 10)
	if err != nil || total != 0 || len(hits) != 0 {
		t.Fatalf("old tag name still matched in FTS: total=%d err=%v", total, err)
	}
	hits, total, err = lib.List(ctx, "深度学习", library.SortDefault, 0, 10)
	if err != nil || total != 1 || hits[0].ID != p.ID {
		t.Fatalf("new tag name did not match in FTS: total=%d err=%v", total, err)
	}

	// Duplicate tag name fails cleanly.
	if _, err := lib.CreateTag(ctx, "深度学习", ""); !errors.Is(err, library.ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists, got %v", err)
	}

	// Delete tag -> updates paper_fts in same tx.
	if err := lib.DeleteTag(ctx, tag.ID); err != nil {
		t.Fatalf("DeleteTag: %v", err)
	}
	_, total, err = lib.List(ctx, "深度学习", library.SortDefault, 0, 10)
	if err != nil || total != 0 {
		t.Fatalf("deleted tag still matched in FTS: total=%d err=%v", total, err)
	}

	// Verify notifications fired for add, rename, delete.
	if calls := notifier.allCalls(); len(calls) != 3 {
		t.Fatalf("notifier calls = %d, want 3", len(calls))
	}
}

func TestCollectionsCycleAndCounts(t *testing.T) {
	ctx := context.Background()
	lib, _, _ := openTestLibrary(t, nil)

	root, err := lib.CreateCollection(ctx, "", "Root", 0)
	if err != nil {
		t.Fatal(err)
	}
	child, err := lib.CreateCollection(ctx, root.ID, "Child", 0)
	if err != nil {
		t.Fatal(err)
	}
	grand, err := lib.CreateCollection(ctx, child.ID, "Grandchild", 0)
	if err != nil {
		t.Fatal(err)
	}

	// Self-parent rejected.
	if err := lib.MoveCollection(ctx, root.ID, root.ID, 0); !errors.Is(err, library.ErrCollectionCycle) {
		t.Fatalf("self move got %v, want ErrCollectionCycle", err)
	}
	// Moving ancestor under descendant rejected.
	if err := lib.MoveCollection(ctx, root.ID, grand.ID, 0); !errors.Is(err, library.ErrCollectionCycle) {
		t.Fatalf("ancestor->descendant move got %v, want ErrCollectionCycle", err)
	}
	if err := lib.MoveCollection(ctx, child.ID, grand.ID, 0); !errors.Is(err, library.ErrCollectionCycle) {
		t.Fatalf("child->grandchild move got %v, want ErrCollectionCycle", err)
	}

	// Valid move: grandchild directly under root.
	if err := lib.MoveCollection(ctx, grand.ID, root.ID, 1); err != nil {
		t.Fatalf("valid move failed: %v", err)
	}
	gotGrand, err := lib.GetCollection(ctx, grand.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotGrand.ParentID != root.ID || gotGrand.Position != 1 {
		t.Fatalf("moved collection = %+v", gotGrand)
	}

	// Move to top-level root.
	if err := lib.MoveCollection(ctx, grand.ID, "", 2); err != nil {
		t.Fatalf("move to root failed: %v", err)
	}
	gotGrand, _ = lib.GetCollection(ctx, grand.ID)
	if gotGrand.ParentID != "" {
		t.Fatalf("expected empty ParentID after move to root, got %q", gotGrand.ParentID)
	}

	// Paper membership and counts.
	p := &model.Paper{Title: "Paper in collection"}
	if err := lib.CreatePaper(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := lib.AddPaperToCollection(ctx, root.ID, p.ID); err != nil {
		t.Fatal(err)
	}
	cols, err := lib.ListCollections(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var rootCount int
	for _, c := range cols {
		if c.ID == root.ID {
			rootCount = c.Count
		}
	}
	if rootCount != 1 {
		t.Fatalf("root collection count = %d, want 1", rootCount)
	}

	hits, total, err := lib.List(ctx, "collection:Root", library.SortDefault, 0, 10)
	if err != nil || total != 1 || hits[0].ID != p.ID {
		t.Fatalf("collection filter query got total=%d err=%v", total, err)
	}

	if err := lib.RemovePaperFromCollection(ctx, root.ID, p.ID); err != nil {
		t.Fatal(err)
	}
	cAfter, _ := lib.GetCollection(ctx, root.ID)
	if cAfter.Count != 0 {
		t.Fatalf("root count after remove = %d, want 0", cAfter.Count)
	}
}

func TestNotesAndSmartFilters(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000200, 0)
	lib, _, _ := openTestLibrary(t, func() time.Time { return now })

	p := &model.Paper{Title: "Paper With Notes"}
	if err := lib.CreatePaper(ctx, p); err != nil {
		t.Fatal(err)
	}

	note, err := lib.CreateNote(ctx, p.ID, "实验表明梯度裁剪有效")
	if err != nil {
		t.Fatalf("CreateNote: %v", err)
	}

	// Note body searchable via paper_fts.
	hits, total, err := lib.List(ctx, "梯度裁剪", library.SortDefault, 0, 10)
	if err != nil || total != 1 || hits[0].ID != p.ID {
		t.Fatalf("search note before update: total=%d err=%v", total, err)
	}

	now = now.Add(time.Second)
	updated, err := lib.UpdateNote(ctx, note.ID, "改用余弦退火调度器")
	if err != nil {
		t.Fatalf("UpdateNote: %v", err)
	}
	if updated.BodyMD != "改用余弦退火调度器" {
		t.Fatalf("updated note = %+v", updated)
	}

	_, total, _ = lib.List(ctx, "梯度裁剪", library.SortDefault, 0, 10)
	if total != 0 {
		t.Fatalf("old note text still matched in FTS")
	}
	_, total, _ = lib.List(ctx, "余弦退火", library.SortDefault, 0, 10)
	if total != 1 {
		t.Fatalf("updated note text did not match in FTS")
	}

	if err := lib.DeleteNote(ctx, note.ID); err != nil {
		t.Fatalf("DeleteNote: %v", err)
	}
	_, total, _ = lib.List(ctx, "余弦退火", library.SortDefault, 0, 10)
	if total != 0 {
		t.Fatalf("deleted note text still matched in FTS")
	}

	// Smart filter CRUD + syntax validation.
	sf, err := lib.CreateSmartFilter(ctx, "High Rated", "rating:>=4 is:unread")
	if err != nil {
		t.Fatalf("CreateSmartFilter: %v", err)
	}
	if _, err := lib.CreateSmartFilter(ctx, "Broken", "tag:ml OR survey"); err == nil {
		t.Fatalf("expected syntax error on mixed OR smart filter")
	} else {
		var synErr *query.SyntaxError
		if !errors.As(err, &synErr) {
			t.Fatalf("expected *query.SyntaxError, got %T (%v)", err, err)
		}
	}

	sf2, err := lib.UpdateSmartFilter(ctx, sf.ID, "Top Papers", "rating:>=5")
	if err != nil || sf2.Name != "Top Papers" {
		t.Fatalf("UpdateSmartFilter: %+v, err=%v", sf2, err)
	}
	list, err := lib.ListSmartFilters(ctx)
	if err != nil || len(list) != 1 || list[0].Query != "rating:>=5" {
		t.Fatalf("ListSmartFilters: %+v, err=%v", list, err)
	}
	if err := lib.DeleteSmartFilter(ctx, sf.ID); err != nil {
		t.Fatalf("DeleteSmartFilter: %v", err)
	}
	if _, err := lib.GetSmartFilter(ctx, sf.ID); !errors.Is(err, library.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

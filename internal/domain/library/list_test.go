package library_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
)

func TestListSortsPaginationPrivateAndFilters(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700002000, 0)
	lib, db, _ := openTestLibrary(t, func() time.Time { return now })

	p1 := &model.Paper{
		Status:     model.StatusOK,
		Type:       "conference",
		Title:      "Beta Paper",
		Year:       intPtr(2021),
		Venue:      "NeurIPS",
		Rating:     3,
		Flagged:    true,
		ReadStatus: model.ReadReading,
		Creators:   []model.Creator{{Family: "Smith", Given: "Alice", Role: "author"}},
		Tags:       []model.Tag{{Name: "ml"}},
	}
	if err := lib.CreatePaper(ctx, p1); err != nil {
		t.Fatal(err)
	}

	now = now.Add(10 * time.Second)
	p2 := &model.Paper{
		Status:     model.StatusOK,
		Type:       "article",
		Title:      "Alpha Paper",
		Year:       intPtr(2023),
		Venue:      "Nature",
		Rating:     5,
		Private:    true,
		ReadStatus: model.ReadRead,
		Creators:   []model.Creator{{Family: "Zeta", Given: "Bob", Role: "author"}},
	}
	if err := lib.CreatePaper(ctx, p2); err != nil {
		t.Fatal(err)
	}
	insertTestAttachment(t, db, "att-p2", p2.ID, "main", model.LinkManaged, "papers/p2/main.pdf", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")

	now = now.Add(10 * time.Second)
	p3 := &model.Paper{
		Status: model.StatusNeedsReview,
		Type:   "preprint",
		Title:  "Gamma Paper",
		Rating: 1,
	}
	if err := lib.CreatePaper(ctx, p3); err != nil {
		t.Fatal(err)
	}

	// Sort title_asc + pagination.
	page1, total, err := lib.List(ctx, "", library.SortTitleAsc, 0, 2)
	if err != nil || total != 3 || len(page1) != 2 || page1[0].ID != p2.ID || page1[1].ID != p1.ID {
		t.Fatalf("title_asc page1 got total=%d items=%+v err=%v", total, page1, err)
	}
	page2, total, err := lib.List(ctx, "", library.SortTitleAsc, 2, 2)
	if err != nil || total != 3 || len(page2) != 1 || page2[0].ID != p3.ID {
		t.Fatalf("title_asc page2 got total=%d items=%+v err=%v", total, page2, err)
	}

	// Sort year_desc puts NULL year last.
	byYear, _, err := lib.List(ctx, "", library.SortYearDesc, 0, 10)
	if err != nil || byYear[0].ID != p2.ID || byYear[1].ID != p1.ID || byYear[2].ID != p3.ID {
		t.Fatalf("year_desc got %+v, err=%v", byYear, err)
	}

	// ExcludePrivate excludes p2.
	nonPriv, total, err := lib.ListWithOptions(ctx, library.ListOptions{
		ExcludePrivate: true,
		Sort:           library.SortAddedAsc,
	})
	if err != nil || total != 2 || nonPriv[0].ID != p1.ID || nonPriv[1].ID != p3.ID {
		t.Fatalf("ExcludePrivate got total=%d err=%v", total, err)
	}

	// Filter combinations: sha256 prefix, is:flagged, author, type, has:pdf.
	if items, tot, err := lib.List(ctx, "sha256:01234567 has:pdf is:private", library.SortDefault, 0, 10); err != nil || tot != 1 || items[0].ID != p2.ID {
		t.Fatalf("sha256+has:pdf+is:private got tot=%d err=%v", tot, err)
	}
	if items, tot, err := lib.List(ctx, `author:"Alice Smith" is:flagged type:conference`, library.SortDefault, 0, 10); err != nil || tot != 1 || items[0].ID != p1.ID {
		t.Fatalf("author+flagged+type got tot=%d err=%v", tot, err)
	}
}

func TestCitationKeyLifecycle(t *testing.T) {
	ctx := context.Background()
	lib, _, _ := openTestLibrary(t, nil)

	d1 := &model.Paper{
		Status:   model.StatusDraft,
		Title:    "ResNet Paper",
		Year:     intPtr(2016),
		Creators: []model.Creator{{Family: "He", Given: "Kaiming", Role: "author"}},
	}
	if err := lib.CreatePaper(ctx, d1); err != nil {
		t.Fatal(err)
	}
	if d1.CitationKey != "" {
		t.Fatalf("draft must have empty citation key, got %q", d1.CitationKey)
	}

	confirmed, err := lib.ConfirmPaper(ctx, d1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if confirmed.CitationKey != "he2016resnet" {
		t.Fatalf("confirmed CitationKey = %q, want he2016resnet", confirmed.CitationKey)
	}

	// Second paper with same author/year/first word gets suffix "a".
	d2 := &model.Paper{
		Status:   model.StatusOK,
		Title:    "ResNet Revisited",
		Year:     intPtr(2016),
		Creators: []model.Creator{{Family: "He", Given: "Kaiming", Role: "author"}},
	}
	if err := lib.CreatePaper(ctx, d2); err != nil {
		t.Fatal(err)
	}
	if d2.CitationKey != "he2016resneta" {
		t.Fatalf("d2 CitationKey = %q, want he2016resneta", d2.CitationKey)
	}

	// Manual edit collision rejected.
	if _, err := lib.UpdatePaper(ctx, d2.ID, library.PaperUpdate{CitationKey: strPtr("he2016resnet")}); !errors.Is(err, library.ErrDuplicateCitationKey) {
		t.Fatalf("expected ErrDuplicateCitationKey, got %v", err)
	}

	// Regenerate with custom template.
	regen, err := lib.RegenerateCitationKey(ctx, d2.ID, "{author}{year}")
	if err != nil {
		t.Fatal(err)
	}
	if regen != "he2016" {
		t.Fatalf("regenerated key = %q, want he2016", regen)
	}
}

package library_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/store"
)

type recordingNotifier struct {
	mu    sync.Mutex
	calls [][]string
}

func (n *recordingNotifier) PapersChanged(ids []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	cp := append([]string(nil), ids...)
	n.calls = append(n.calls, cp)
}

func (n *recordingNotifier) reset() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = nil
}

func (n *recordingNotifier) allCalls() [][]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([][]string, len(n.calls))
	for i, c := range n.calls {
		out[i] = append([]string(nil), c...)
	}
	return out
}

func openTestLibrary(t *testing.T, nowFn func() time.Time) (*library.Store, *store.DB, *recordingNotifier) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
	})

	notifier := &recordingNotifier{}
	opts := []library.Option{library.WithNotifier(notifier)}
	if nowFn != nil {
		opts = append(opts, library.WithClock(nowFn))
	}
	lib, err := library.New(db, opts...)
	if err != nil {
		t.Fatalf("library.New: %v", err)
	}
	return lib, db, notifier
}

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }

func TestPaperCRUDFieldLockingAndEnrichment(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	lib, _, notifier := openTestLibrary(t, func() time.Time { return now })

	p := &model.Paper{
		Status:   model.StatusDraft,
		Type:     "article",
		Title:    "Draft Title",
		DOI:      "https://doi.org/10.1145/1234.5678",
		ArXivID:  "arXiv:2401.12345v2",
		Creators: []model.Creator{{Family: "He", Given: "Kaiming", Role: "author"}, {Family: "Sun", Given: "Jian", Role: "author"}},
	}
	if err := lib.CreatePaper(ctx, p); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}

	// UUIDv7 and seq assigned.
	parsedID, err := uuid.Parse(p.ID)
	if err != nil {
		t.Fatalf("invalid paper ID %q: %v", p.ID, err)
	}
	if parsedID.Version() != 7 {
		t.Fatalf("paper ID version = %d, want 7", parsedID.Version())
	}
	if p.Seq != 1 {
		t.Fatalf("paper Seq = %d, want 1", p.Seq)
	}
	if p.DOI != "10.1145/1234.5678" {
		t.Fatalf("normalized DOI = %q", p.DOI)
	}
	if p.ArXivID != "2401.12345" {
		t.Fatalf("normalized ArXivID = %q", p.ArXivID)
	}
	if p.Extra["arxiv_version"] != "v2" {
		t.Fatalf("extra.arxiv_version = %v, want v2", p.Extra["arxiv_version"])
	}
	if p.CitationKey != "" {
		t.Fatalf("draft should not have citation key, got %q", p.CitationKey)
	}

	// User edits Title (locks field_sources["title"] = "user").
	now = now.Add(time.Second)
	updated, err := lib.UpdatePaper(ctx, p.ID, library.PaperUpdate{
		Title: strPtr("User Edited Title"),
	})
	if err != nil {
		t.Fatalf("UpdatePaper: %v", err)
	}
	if updated.Title != "User Edited Title" {
		t.Fatalf("Title = %q", updated.Title)
	}
	if updated.FieldSources["title"] != "user" {
		t.Fatalf("FieldSources[title] = %q, want user", updated.FieldSources["title"])
	}

	// Enrichment tries to overwrite Title (locked) and sets Venue, Year, Abstract, Status=ok.
	now = now.Add(time.Second)
	enriched, err := lib.ApplyEnrichment(ctx, p.ID, "crossref", library.EnrichmentPatch{
		Status:   strPtr(model.StatusOK),
		Title:    strPtr("Crossref Title Should Be Skipped"),
		Venue:    strPtr("CVPR"),
		Year:     intPtr(2016),
		Abstract: strPtr("Deep residual learning."),
	})
	if err != nil {
		t.Fatalf("ApplyEnrichment: %v", err)
	}
	if enriched.Title != "User Edited Title" {
		t.Fatalf("locked Title overwritten: %q", enriched.Title)
	}
	if enriched.Venue != "CVPR" || enriched.Year == nil || *enriched.Year != 2016 {
		t.Fatalf("unlocked fields not updated: %+v", enriched)
	}
	if enriched.FieldSources["title"] != "user" || enriched.FieldSources["venue"] != "crossref" {
		t.Fatalf("unexpected FieldSources: %+v", enriched.FieldSources)
	}
	if enriched.CitationKey != "he2016user" {
		t.Fatalf("CitationKey = %q, want he2016user", enriched.CitationKey)
	}

	// Subsequent enrichment does not mutate existing CitationKey.
	enriched2, err := lib.ApplyEnrichment(ctx, p.ID, "dblp", library.EnrichmentPatch{
		Year: intPtr(2017),
	})
	if err != nil {
		t.Fatalf("ApplyEnrichment 2: %v", err)
	}
	if enriched2.CitationKey != "he2016user" {
		t.Fatalf("CitationKey changed on later enrichment: %q", enriched2.CitationKey)
	}

	// Creators order preserved.
	got, err := lib.GetPaper(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetPaper: %v", err)
	}
	if len(got.Creators) != 2 || got.Creators[0].Family != "He" || got.Creators[1].Family != "Sun" {
		t.Fatalf("Creators order wrong: %+v", got.Creators)
	}

	if calls := notifier.allCalls(); len(calls) != 4 {
		t.Fatalf("notifier calls = %d (%v), want 4", len(calls), calls)
	}

	// Failed update does not notify.
	notifier.reset()
	_, err = lib.UpdatePaper(ctx, "nonexistent", library.PaperUpdate{Title: strPtr("x")})
	if !errors.Is(err, library.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if len(notifier.allCalls()) != 0 {
		t.Fatalf("notifier should not be called on failed tx")
	}
}

func TestListAndQueryMVP(t *testing.T) {
	ctx := context.Background()
	t0 := time.Unix(1700000000, 0)
	lib, _, _ := openTestLibrary(t, func() time.Time { return t0 })

	p1 := &model.Paper{
		Status:   model.StatusOK,
		Title:    "Contrastive Learning with SCARF",
		Abstract: "Self-supervised contrastive learning for tabular data.",
		Year:     intPtr(2022),
		Venue:    "ICLR",
		Rating:   5,
		Creators: []model.Creator{{Family: "Bahri", Given: "Dara", Role: "author"}},
		Tags:     []model.Tag{{Name: "tabular"}},
	}
	if err := lib.CreatePaper(ctx, p1); err != nil {
		t.Fatal(err)
	}

	t0 = t0.Add(time.Second)
	p2 := &model.Paper{
		Status:   model.StatusOK,
		Title:    "基于对比学习的表格表示方法",
		Abstract: "一种新的对比学习框架。",
		Year:     intPtr(2024),
		Venue:    "NeurIPS",
		Rating:   4,
		Creators: []model.Creator{{Family: "张", Given: "伟", Role: "author"}},
		Tags:     []model.Tag{{Name: "表格"}},
	}
	if err := lib.CreatePaper(ctx, p2); err != nil {
		t.Fatal(err)
	}

	// List all.
	items, total, err := lib.List(ctx, "", library.SortAddedDesc, 0, 10)
	if err != nil {
		t.Fatalf("List all: %v", err)
	}
	if total != 2 || len(items) != 2 {
		t.Fatalf("List all got len=%d total=%d, want 2/2", len(items), total)
	}
	if items[0].ID != p2.ID || items[1].ID != p1.ID {
		t.Fatalf("unexpected order: %s, %s", items[0].ID, items[1].ID)
	}
	// List projection leaves Abstract empty.
	if items[0].Abstract != "" {
		t.Fatalf("list projection should omit Abstract, got %q", items[0].Abstract)
	}

	// Combined CJK + filter query.
	items, total, err = lib.List(ctx, "对比学习 tag:表格 year:>=2023", library.SortDefault, 0, 10)
	if err != nil {
		t.Fatalf("List CJK+filter: %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].ID != p2.ID {
		t.Fatalf("List CJK+filter got total=%d items=%+v, want [%s]", total, items, p2.ID)
	}

	// Negated text query with filter.
	items, total, err = lib.List(ctx, "year:>=2020 -SCARF", library.SortDefault, 0, 10)
	if err != nil {
		t.Fatalf("List negated text: %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].ID != p2.ID {
		t.Fatalf("List negated text got total=%d items=%+v, want [%s]", total, items, p2.ID)
	}
}

func TestBulkImportHandlesConcurrentTagAndCitekeyCollisions(t *testing.T) {
	ctx := context.Background()
	lib, db, _ := openTestLibrary(t, nil)

	// Snapshot an empty BulkImportCache.
	cache, err := library.LoadBulkImportCache(ctx, db.Reader())
	if err != nil {
		t.Fatalf("LoadBulkImportCache: %v", err)
	}

	// Simulate a concurrent writer creating a tag and a paper with the same
	// auto-generated citation key after the cache snapshot was taken.
	year := 2024
	concurrent := &model.Paper{
		Title:  "Alpha",
		Status: model.StatusOK,
		Year:   &year,
		Creators: []model.Creator{
			{Role: "author", Family: "Smith", Given: "Jane"},
		},
		Tags: []model.Tag{{Name: "ml"}},
	}
	if err := lib.CreatePaper(ctx, concurrent); err != nil {
		t.Fatalf("create concurrent paper: %v", err)
	}
	if concurrent.CitationKey == "" {
		t.Fatal("expected concurrent paper to receive a generated citation key")
	}

	// Now run a bulk-cached import with the same tag name and matching author/year/title
	// so both tag creation and auto-generated citekey collide with the DB state.
	batch := cache.BeginBatch()
	imported := &model.Paper{
		Title:  "Alpha",
		Status: model.StatusOK,
		Year:   &year,
		Creators: []model.Creator{
			{Role: "author", Family: "Smith", Given: "Jane"},
		},
		Tags: []model.Tag{{Name: "ml"}},
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		txCtx := library.WithBulkImportBatch(ctx, batch)
		return lib.CreatePaperWithOriginTx(txCtx, tx, imported, "zotero")
	}); err != nil {
		t.Fatalf("CreatePaperWithOriginTx with stale bulk cache: %v", err)
	}
	batch.Commit()

	if imported.CitationKey == "" || imported.CitationKey == concurrent.CitationKey {
		t.Fatalf("imported citation key = %q, want distinct non-empty key from %q", imported.CitationKey, concurrent.CitationKey)
	}
	if len(imported.Tags) != 1 || imported.Tags[0].ID != concurrent.Tags[0].ID {
		t.Fatalf("imported tags = %+v, want reused tag ID %q", imported.Tags, concurrent.Tags[0].ID)
	}
}

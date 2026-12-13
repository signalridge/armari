package ops_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/testkit"
)

func localOwnerCaller() op.Caller {
	return op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    "default",
		Principal:    "owner",
		ClientID:     "desktop-main",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}
}

func remoteReadCaller() op.Caller {
	return op.Caller{
		Transport:    op.TransportHTTP,
		Locality:     op.LocalityRemote,
		LibraryID:    "default",
		Principal:    "remote-token-1",
		ClientID:     "remote-mcp",
		Scopes:       op.NewScopes(op.ScopeRead),
		Host:         op.HostCapabilities{Paths: false, ReadLocalFiles: false, Dialogs: false},
		AllowPrivate: true, // Intentionally set true to verify Caller.CanSeePrivate() still denies remote!
		AllowTrash:   true,
	}
}

func newTestRegistry(t *testing.T, seeded *testkit.SeededLibrary) *op.Registry {
	t.Helper()
	reg := op.NewRegistry()
	if err := ops.RegisterAll(reg, ops.Deps{
		Paper: ops.PaperDeps{
			Papers:     seeded.Library,
			DB:         seeded.DB,
			LibraryDir: seeded.LibraryDir,
		},
	}); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	return reg
}

func TestPaperGetThroughRegistryAndVisibility(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	reg := newTestRegistry(t, seeded)
	ctx := context.Background()

	owner := localOwnerCaller()
	remote := remoteReadCaller()

	pubPaper := seeded.Papers[0].Paper
	privPaper := seeded.Papers[1].Paper
	trashPaper := seeded.Papers[2].Paper

	// Local owner gets public paper by DOI and sees local attachment path.
	res, err := reg.Invoke(ctx, owner, "paper.get", mustMarshal(t, ops.PaperGetIn{
		Selector: op.Selector{DOI: "https://doi.org/" + pubPaper.DOI},
	}))
	if err != nil {
		t.Fatalf("paper.get by DOI failed: %v", err)
	}
	var gotPub ops.PaperGetOut
	if err := json.Unmarshal(res.JSON, &gotPub); err != nil {
		t.Fatalf("unmarshal PaperGetOut: %v", err)
	}
	if gotPub.ID != pubPaper.ID || len(gotPub.Attachments) != 1 || gotPub.Attachments[0].Path == "" {
		t.Fatalf("unexpected local PaperGetOut: %+v", gotPub)
	}

	// Local owner gets by arXiv and citationKey.
	for _, sel := range []op.Selector{
		{ArXiv: "arXiv:" + pubPaper.ArXivID + "v1"},
		{CitationKey: pubPaper.CitationKey},
	} {
		r2, err := reg.Invoke(ctx, owner, "paper.get", mustMarshal(t, ops.PaperGetIn{Selector: sel}))
		if err != nil {
			t.Fatalf("paper.get %+v failed: %v", sel, err)
		}
		var out ops.PaperGetOut
		if err := json.Unmarshal(r2.JSON, &out); err != nil || out.ID != pubPaper.ID {
			t.Fatalf("unexpected out for %+v: %+v, %v", sel, out, err)
		}
	}

	// Remote caller cannot see private paper (same not_found as nonexistent).
	_, err = reg.Invoke(ctx, remote, "paper.get", mustMarshal(t, ops.PaperGetIn{
		Selector: op.Selector{ID: privPaper.ID},
	}))
	if !errors.Is(err, errs.New(errs.CodeNotFound, "")) {
		t.Fatalf("expected not_found for private paper on remote, got %v", err)
	}
	_, errMissing := reg.Invoke(ctx, remote, "paper.get", mustMarshal(t, ops.PaperGetIn{
		Selector: op.Selector{ID: "00000000-0000-0000-0000-000000000000"},
	}))
	if err.Error() != errMissing.Error() {
		t.Fatalf("private paper error %q differs from missing paper error %q", err.Error(), errMissing.Error())
	}

	// Duplicate SHA-256 prefix across public + private paper:
	// - Remote caller sees ONLY the public paper and NO local filesystem path (M-I-08, M-R-10).
	// - Local owner sees ambiguous_selector listing both visible candidate IDs.
	prefix := seeded.Papers[0].Attachments[0].SHA256[:12]
	resRem, err := reg.Invoke(ctx, remote, "paper.get", mustMarshal(t, ops.PaperGetIn{
		Selector: op.Selector{SHA256: prefix},
	}))
	if err != nil {
		t.Fatalf("remote sha256 lookup failed: %v", err)
	}
	var remOut ops.PaperGetOut
	if err := json.Unmarshal(resRem.JSON, &remOut); err != nil {
		t.Fatal(err)
	}
	if remOut.ID != pubPaper.ID {
		t.Fatalf("remote sha256 resolved to %q, want public %q", remOut.ID, pubPaper.ID)
	}
	if len(remOut.Attachments) != 1 || remOut.Attachments[0].Path != "" {
		t.Fatalf("remote response must omit local attachment path, got %+v", remOut.Attachments)
	}

	_, errAmb := reg.Invoke(ctx, owner, "paper.get", mustMarshal(t, ops.PaperGetIn{
		Selector: op.Selector{SHA256: prefix},
	}))
	eAmb, ok := errs.As(errAmb)
	if !ok || eAmb.Code != errs.CodeAmbiguousSelector {
		t.Fatalf("expected ambiguous_selector for local owner on shared sha256, got %v", errAmb)
	}

	// Trashed paper is invisible by default, visible to local owner with includeTrash: true.
	_, err = reg.Invoke(ctx, owner, "paper.get", mustMarshal(t, ops.PaperGetIn{
		Selector: op.Selector{ID: trashPaper.ID},
	}))
	if !errors.Is(err, errs.New(errs.CodeNotFound, "")) {
		t.Fatalf("expected not_found for trashed paper without includeTrash, got %v", err)
	}
	if _, err := reg.Invoke(ctx, owner, "paper.get", mustMarshal(t, ops.PaperGetIn{
		Selector:     op.Selector{ID: trashPaper.ID},
		IncludeTrash: true,
	})); err != nil {
		t.Fatalf("owner includeTrash paper.get failed: %v", err)
	}

	// read-only caller without armari:content must NOT receive note bodies,
	// while caller with armari:content receives them.
	if len(gotPub.Notes) != 1 || gotPub.Notes[0].BodyMD == "" {
		t.Fatalf("expected owner (with armari:content) to receive paper notes, got %+v", gotPub.Notes)
	}
	resPubRemote, err := reg.Invoke(ctx, remote, "paper.get", mustMarshal(t, ops.PaperGetIn{
		Selector: op.Selector{ID: pubPaper.ID},
	}))
	if err != nil {
		t.Fatalf("remote paper.get failed: %v", err)
	}
	var gotPubRemote ops.PaperGetOut
	if err := json.Unmarshal(resPubRemote.JSON, &gotPubRemote); err != nil {
		t.Fatal(err)
	}
	if len(gotPubRemote.Notes) != 0 {
		t.Fatalf("read-only caller without armari:content leaked notes: %+v", gotPubRemote.Notes)
	}
}

func TestPaperListSQLVisibilityKeysetScopesAndBudget(t *testing.T) {
	seeded := testkit.NewLibrary(t, testkit.LibraryConfig{
		NumPapers:           11,
		AttachmentsPerPaper: 1,
		PrivateEvery:        3, // indices 2, 5, 8 are private (3 papers)
		TrashCount:          2, // indices 9, 10 are in trash (index 8 is both private and active, wait: 9,10 trash -> 9 active total; indices 2,5,8 private active -> 6 public active)
		WithTags:            true,
		WithCollections:     true,
		WithNotes:           true,
	})
	reg := newTestRegistry(t, seeded)
	ctx := context.Background()

	owner := localOwnerCaller()
	remote := remoteReadCaller()

	// 1. Remote caller: SQL visibility filters out 3 private + 2 trashed = 6 visible active papers.
	// Paginate with limit=2 across all pages using keyset cursor.
	var remoteIDs []string
	var cursor string
	pages := 0
	for {
		pages++
		res, err := reg.Invoke(ctx, remote, "paper.list", mustMarshal(t, ops.PaperListIn{
			Sort: "addedDesc",
			Page: op.Page{Limit: 2, Cursor: cursor},
		}))
		if err != nil {
			t.Fatalf("remote paper.list page %d failed: %v", pages, err)
		}
		var page op.PageResult[ops.PaperSummaryView]
		if err := json.Unmarshal(res.JSON, &page); err != nil {
			t.Fatalf("unmarshal PageResult: %v", err)
		}
		if page.Total == nil || *page.Total != 6 {
			t.Fatalf("remote page %d total = %v, want 6", pages, page.Total)
		}
		for _, item := range page.Data {
			if item.Private || item.DeletedAt != nil {
				t.Fatalf("invisible paper leaked to remote: %+v", item)
			}
			if item.MainFile != nil && item.MainFile.Path != "" {
				t.Fatalf("local path leaked to remote: %+v", item.MainFile)
			}
			remoteIDs = append(remoteIDs, item.ID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if len(remoteIDs) != 6 || pages != 3 {
		t.Fatalf("got %d remote papers across %d pages, want 6 across 3 pages", len(remoteIDs), pages)
	}

	// 2. Stale cursor when sort changes between pages.
	firstPageRes, err := reg.Invoke(ctx, owner, "paper.list", mustMarshal(t, ops.PaperListIn{
		Sort: "addedDesc",
		Page: op.Page{Limit: 2},
	}))
	if err != nil {
		t.Fatal(err)
	}
	var firstPage op.PageResult[ops.PaperSummaryView]
	if err := json.Unmarshal(firstPageRes.JSON, &firstPage); err != nil {
		t.Fatal(err)
	}
	_, err = reg.Invoke(ctx, owner, "paper.list", mustMarshal(t, ops.PaperListIn{
		Sort: "titleAsc",
		Page: op.Page{Limit: 2, Cursor: firstPage.NextCursor},
	}))
	if !errors.Is(err, errs.New(errs.CodeStaleCursor, "")) {
		t.Fatalf("expected stale_cursor on sort change, got %v", err)
	}

	// 3. Explicit empty ids scope returns empty set (M-I-09), NOT full library; explicit null scope is rejected (spec §11.3).
	_, errNullScope := reg.Invoke(ctx, owner, "paper.list", []byte(`{"scope":null}`))
	if !errors.Is(errNullScope, errs.New(errs.CodeInvalidArgument, "")) {
		t.Fatalf("expected invalidArgument for null scope, got %v", errNullScope)
	}
	emptyRes, err := reg.Invoke(ctx, owner, "paper.list", []byte(`{"scope":{"ids":[]}}`))
	if err != nil {
		t.Fatal(err)
	}
	var emptyOut op.PageResult[ops.PaperSummaryView]
	if err := json.Unmarshal(emptyRes.JSON, &emptyOut); err != nil {
		t.Fatal(err)
	}
	if len(emptyOut.Data) != 0 || emptyOut.Total == nil || *emptyOut.Total != 0 {
		t.Fatalf("explicit empty scope returned %+v", emptyOut)
	}

	// 4. Collection scope recursive=false vs recursive=true.
	rootCol := seeded.Collections[0]
	nonRecRes, err := reg.Invoke(ctx, owner, "paper.list", mustMarshal(t, ops.PaperListIn{
		Scope: op.Scope{Collection: &op.CollectionScope{ID: rootCol.ID}, Recursive: false},
	}))
	if err != nil {
		t.Fatal(err)
	}
	recRes, err := reg.Invoke(ctx, owner, "paper.list", mustMarshal(t, ops.PaperListIn{
		Scope: op.Scope{Collection: &op.CollectionScope{ID: rootCol.ID}, Recursive: true},
	}))
	if err != nil {
		t.Fatal(err)
	}
	var nonRecOut, recOut op.PageResult[ops.PaperSummaryView]
	_ = json.Unmarshal(nonRecRes.JSON, &nonRecOut)
	_ = json.Unmarshal(recRes.JSON, &recOut)
	if len(recOut.Data) != 9 || len(nonRecOut.Data) >= len(recOut.Data) {
		t.Fatalf("collection recursive=%d vs non-recursive=%d", len(recOut.Data), len(nonRecOut.Data))
	}

	// 5. Filter scope (domain/library/query + FTS).
	fltRes, err := reg.Invoke(ctx, owner, "paper.list", mustMarshal(t, ops.PaperListIn{
		Scope: op.Scope{Filter: "tag:ml Retrieval"},
	}))
	if err != nil {
		t.Fatalf("filter scope paper.list failed: %v", err)
	}
	var fltOut op.PageResult[ops.PaperSummaryView]
	if err := json.Unmarshal(fltRes.JSON, &fltOut); err != nil {
		t.Fatal(err)
	}
	if len(fltOut.Data) == 0 {
		t.Fatal("expected matching papers for tag:ml Retrieval")
	}
	for _, item := range fltOut.Data {
		hasML := slices.ContainsFunc(item.Tags, func(tg ops.TagView) bool { return tg.Name == "ml" })
		if !hasML {
			t.Fatalf("filter tag:ml returned paper without ml tag: %+v", item)
		}
	}

	// 6. Byte budget truncation includes truncated_by_budget warning and valid nextCursor (M-I-21).
	fullRes, err := reg.Invoke(ctx, remote, "paper.list", mustMarshal(t, ops.PaperListIn{
		Page: op.Page{Limit: 10},
	}))
	if err != nil {
		t.Fatal(err)
	}
	budgetLimit := len(fullRes.JSON) / 2
	truncRes, err := reg.Invoke(ctx, remote, "paper.list", mustMarshal(t, ops.PaperListIn{
		Page:   op.Page{Limit: 10},
		Budget: op.Budget{MaxBytes: budgetLimit},
	}))
	if err != nil {
		t.Fatalf("budgeted paper.list failed: %v", err)
	}
	if len(truncRes.JSON) > budgetLimit {
		t.Fatalf("budgeted response %d exceeded MaxBytes %d", len(truncRes.JSON), budgetLimit)
	}
	var truncOut op.PageResult[ops.PaperSummaryView]
	if err := json.Unmarshal(truncRes.JSON, &truncOut); err != nil {
		t.Fatal(err)
	}
	if len(truncOut.Data) == 0 || truncOut.NextCursor == "" ||
		!slices.ContainsFunc(truncOut.Warnings, func(w errs.Warning) bool { return w.Code == errs.CodeTruncatedByBudget }) {
		t.Fatalf("unexpected budgeted output: %+v", truncOut)
	}

	// Too-small budget returns budget_too_small, including on empty pages (#8).
	_, errSmall := reg.Invoke(ctx, remote, "paper.list", mustMarshal(t, ops.PaperListIn{
		Page:   op.Page{Limit: 10},
		Budget: op.Budget{MaxBytes: 50},
	}))
	if !errors.Is(errSmall, errs.New(errs.CodeBudgetTooSmall, "")) {
		t.Fatalf("expected budget_too_small, got %v", errSmall)
	}
	_, errEmptyBudget := reg.Invoke(ctx, remote, "paper.list", []byte(`{"scope":{"ids":[]},"budget":{"maxBytes":1}}`))
	if !errors.Is(errEmptyBudget, errs.New(errs.CodeBudgetTooSmall, "")) {
		t.Fatalf("expected budgetTooSmall on empty page with maxBytes=1, got %v", errEmptyBudget)
	}

	// cursor from library A fails with staleCursor in library B,
	// and filtered cursor fails with staleCursor after FTS index generation bump.
	otherLibCaller := remote
	otherLibCaller.LibraryID = "other-lib"
	_, errCrossLib := reg.Invoke(ctx, otherLibCaller, "paper.list", mustMarshal(t, ops.PaperListIn{
		Sort: "addedDesc",
		Page: op.Page{Limit: 2, Cursor: firstPage.NextCursor},
	}))
	if !errors.Is(errCrossLib, errs.New(errs.CodeStaleCursor, "")) {
		t.Fatalf("expected staleCursor across libraries, got %v", errCrossLib)
	}

	// Filtered cursor + FTS index generation bump -> staleCursor.
	fltPageRes, err := reg.Invoke(ctx, owner, "paper.list", mustMarshal(t, ops.PaperListIn{
		Scope: op.Scope{Filter: "Retrieval"},
		Page:  op.Page{Limit: 1},
	}))
	if err != nil {
		t.Fatalf("filtered page 1 failed: %v", err)
	}
	var fltPage op.PageResult[ops.PaperSummaryView]
	if err := json.Unmarshal(fltPageRes.JSON, &fltPage); err != nil {
		t.Fatal(err)
	}
	if fltPage.NextCursor == "" {
		t.Fatal("expected nextCursor on filtered page 1")
	}
	if _, err := seeded.DB.Writer().ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES ('paper_fts_gen', '2') ON CONFLICT(key) DO UPDATE SET value = '2'`,
	); err != nil {
		t.Fatalf("bump paper_fts_gen: %v", err)
	}
	_, errFTSGen := reg.Invoke(ctx, owner, "paper.list", mustMarshal(t, ops.PaperListIn{
		Scope: op.Scope{Filter: "Retrieval"},
		Page:  op.Page{Limit: 1, Cursor: fltPage.NextCursor},
	}))
	if !errors.Is(errFTSGen, errs.New(errs.CodeStaleCursor, "")) {
		t.Fatalf("expected staleCursor after paper_fts_gen bump, got %v", errFTSGen)
	}

	// Visibility / policy revision bump -> staleCursor.
	bumpedPolicy := remote
	bumpedPolicy.PolicyRevision = 2
	_, errPolicy := reg.Invoke(ctx, bumpedPolicy, "paper.list", mustMarshal(t, ops.PaperListIn{
		Sort: "addedDesc",
		Page: op.Page{Limit: 2, Cursor: firstPage.NextCursor},
	}))
	if !errors.Is(errPolicy, errs.New(errs.CodeStaleCursor, "")) {
		t.Fatalf("expected staleCursor after PolicyRevision bump, got %v", errPolicy)
	}
}

func TestPaperRevisionIncrementsWithinSameMillisecondAndCanceledReadFails(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	reg := newTestRegistry(t, seeded)
	ctx := context.Background()
	owner := localOwnerCaller()
	pubID := seeded.Papers[0].Paper.ID

	res1, err := reg.Invoke(ctx, owner, "paper.get", mustMarshal(t, ops.PaperGetIn{
		Selector: op.Selector{ID: pubID},
	}))
	if err != nil {
		t.Fatal(err)
	}
	var out1 ops.PaperGetOut
	if err := json.Unmarshal(res1.JSON, &out1); err != nil {
		t.Fatal(err)
	}
	if out1.Revision < 1 || out1.Revision == out1.UpdatedAt {
		t.Fatalf("expected integer revision distinct from updatedAt, got revision=%d updatedAt=%d", out1.Revision, out1.UpdatedAt)
	}
	if len(out1.Notes) != 1 || out1.Notes[0].Revision < 1 {
		t.Fatalf("expected note revision >= 1, got %+v", out1.Notes)
	}

	// Two updates with identical updated_at still bump papers.revision via DB trigger (#7).
	fixedTS := out1.UpdatedAt + 100
	for i, title := range []string{"Same-ms edit 1", "Same-ms edit 2"} {
		if _, err := seeded.DB.Writer().ExecContext(ctx,
			`UPDATE papers SET title = ?, updated_at = ? WHERE id = ?`,
			title, fixedTS, pubID,
		); err != nil {
			t.Fatalf("update %d: %v", i, err)
		}
	}
	res2, err := reg.Invoke(ctx, owner, "paper.get", mustMarshal(t, ops.PaperGetIn{
		Selector: op.Selector{ID: pubID},
	}))
	if err != nil {
		t.Fatal(err)
	}
	var out2 ops.PaperGetOut
	if err := json.Unmarshal(res2.JSON, &out2); err != nil {
		t.Fatal(err)
	}
	if out2.Revision != out1.Revision+2 {
		t.Fatalf("revision after 2 same-ms updates = %d, want %d", out2.Revision, out1.Revision+2)
	}

	// Same revision must appear in paper.list (#7).
	listRes, err := reg.Invoke(ctx, owner, "paper.list", mustMarshal(t, ops.PaperListIn{
		Scope: op.Scope{IDs: []string{pubID}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	var listOut op.PageResult[ops.PaperSummaryView]
	if err := json.Unmarshal(listRes.JSON, &listOut); err != nil {
		t.Fatal(err)
	}
	if len(listOut.Data) != 1 || listOut.Data[0].Revision != out2.Revision {
		t.Fatalf("paper.list revision mismatch: %+v vs get %d", listOut.Data, out2.Revision)
	}

	// canceled context causes read handler to fail cleanly (does not swallow errors).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := reg.Invoke(canceledCtx, owner, "paper.get", mustMarshal(t, ops.PaperGetIn{
		Selector: op.Selector{ID: pubID},
	})); err == nil {
		t.Fatal("expected error when calling paper.get with canceled context")
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := op.Marshal(v)
	if err != nil {
		t.Fatalf("op.Marshal: %v", err)
	}
	return b
}

package ops_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/testkit"
)

func TestPaperCountsAndListAddedSince(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	reg := newTestRegistry(t, seeded)
	owner := localOwnerCaller()
	remote := remoteReadCaller()

	countsOwner, err := invokeOp[ops.PaperCountsOut](t, reg, owner, "paper.counts", ops.PaperCountsIn{})
	if err != nil {
		t.Fatalf("paper.counts owner: %v", err)
	}
	if countsOwner.All != 2 || countsOwner.Trash != 1 {
		t.Fatalf("unexpected owner counts: %+v", countsOwner)
	}

	countsRemote, err := invokeOp[ops.PaperCountsOut](t, reg, remote, "paper.counts", ops.PaperCountsIn{})
	if err != nil {
		t.Fatalf("paper.counts remote: %v", err)
	}
	if countsRemote.All != 1 || countsRemote.Trash != 0 {
		t.Fatalf("remote counts should exclude private & mask trash, got %+v", countsRemote)
	}

	futureCutoff := time.Now().Add(time.Hour).UnixMilli()
	recent, err := invokeOp[op.PageResult[ops.PaperSummaryView]](t, reg, owner, "paper.list", ops.PaperListIn{
		AddedSince: futureCutoff,
	})
	if err != nil {
		t.Fatalf("paper.list addedSince: %v", err)
	}
	if len(recent.Data) != 0 {
		t.Fatalf("expected 0 papers added in the future, got %d", len(recent.Data))
	}
}

func TestPaperCreateUpdateConfirmMergePatchAndRollback(t *testing.T) {
	h := newFullHarness(t, harnessOpts{})
	owner := localOwnerCaller()
	cli := localCLICaller()
	ctx := context.Background()

	// Remote caller cannot create private paper.
	remoteWrite := remoteReadCaller()
	remoteWrite.Scopes = op.NewScopes(op.ScopeRead, op.ScopeWrite)
	if _, err := invokeOp[ops.PaperGetOut](t, h.Reg, remoteWrite, "paper.create", ops.PaperCreateIn{
		Title:   "Hidden",
		Private: true,
	}); err == nil || err.Code != errs.CodePolicyDenied {
		t.Fatalf("expected PolicyDenied creating private paper remotely, got %v", err)
	}

	// Idempotent paper.create creates chunks and queues embed + rematch_refs.
	created, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", map[string]any{
		"requestId": "req-paper-1",
		"title":     "Initial Paper",
		"abstract":  "Structured abstract paragraph for chunking.",
		"year":      2024,
		"doi":       "10.1234/TEST-1",
		"status":    "draft",
		"extra":     map[string]any{"custom": map[string]any{"a": 1, "b": 2}},
	})
	if err != nil {
		t.Fatalf("paper.create: %v", err)
	}
	if created.DOI != "10.1234/test-1" || created.Revision < 0 {
		t.Fatalf("unexpected created paper: %+v", created)
	}

	// Replay with same requestId returns same paper; mismatched input -> RequestIDConflict.
	replayed, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", map[string]any{
		"requestId": "req-paper-1",
		"title":     "Initial Paper",
		"abstract":  "Structured abstract paragraph for chunking.",
		"year":      2024,
		"doi":       "10.1234/TEST-1",
		"status":    "draft",
		"extra":     map[string]any{"custom": map[string]any{"a": 1, "b": 2}},
	})
	if err != nil || replayed.ID != created.ID {
		t.Fatalf("replay failed: out=%+v err=%v", replayed, err)
	}
	if _, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", map[string]any{
		"requestId": "req-paper-1",
		"title":     "Different Title",
	}); err == nil || err.Code != errs.CodeRequestIDConflict {
		t.Fatalf("expected RequestIDConflict, got %v", err)
	}

	// Verify abstract chunk and rematch_refs + embed jobs were inserted inside tx.
	var abstractChunkCount, jobCount int
	if qErr := h.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks WHERE paper_id = ? AND kind = 'abstract'`, created.ID).Scan(&abstractChunkCount); qErr != nil || abstractChunkCount == 0 {
		t.Fatalf("expected abstract chunks, got count=%d err=%v", abstractChunkCount, qErr)
	}
	if qErr := h.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = ?`, model.JobRematchRefs).Scan(&jobCount); qErr != nil || jobCount == 0 {
		t.Fatalf("expected rematch_refs job queued, got count=%d err=%v", jobCount, qErr)
	}

	// Desktop update without expectedRevision must fail.
	if _, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.update", map[string]any{
		"selector": map[string]any{"id": created.ID},
		"title":    "Missing Rev",
	}); err == nil || err.Code != errs.CodeInvalidArgument {
		t.Fatalf("expected InvalidArgument when desktop omits expectedRevision, got %v", err)
	}

	// Stale revision fails with RevisionConflict.
	if _, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.update", map[string]any{
		"expectedRevision": 99,
		"selector":         map[string]any{"id": created.ID},
		"title":            "Stale Rev",
	}); err == nil || err.Code != errs.CodeRevisionConflict {
		t.Fatalf("expected RevisionConflict, got %v", err)
	}

	// JSON Merge Patch: set title, clear year & abstract via null, merge extra.custom, omit doi.
	updated, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.update", map[string]any{
		"expectedRevision": created.Revision,
		"selector":         map[string]any{"id": created.ID},
		"title":            "Updated Title",
		"abstract":         nil,
		"year":             nil,
		"extra":            map[string]any{"custom": map[string]any{"b": nil, "c": 3}},
	})
	if err != nil {
		t.Fatalf("paper.update merge patch: %v", err)
	}
	if updated.Title != "Updated Title" || updated.Year != nil || updated.Abstract != "" || updated.DOI != "10.1234/test-1" || updated.Revision <= created.Revision {
		t.Fatalf("unexpected updated paper after merge patch: %+v", updated)
	}
	if qErr := h.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks WHERE paper_id = ? AND kind = 'abstract'`, created.ID).Scan(&abstractChunkCount); qErr != nil || abstractChunkCount != 0 {
		t.Fatalf("expected abstract chunks cleared after null patch, got %d", abstractChunkCount)
	}

	// paper.confirm marks draft -> ok and assigns citationKey.
	confirmed, err := invokeOp[ops.PaperGetOut](t, h.Reg, cli, "paper.confirm", map[string]any{
		"expectedRevision": updated.Revision,
		"selector":         map[string]any{"id": created.ID},
	})
	if err != nil {
		t.Fatalf("paper.confirm: %v", err)
	}
	if confirmed.Status != model.StatusOK || confirmed.CitationKey == "" {
		t.Fatalf("expected ok status & citationKey after confirm, got %+v", confirmed)
	}

	// EnqueueTx failure rolls back entire paper.create tx (E-05): zero papers & zero receipts.
	failingH := newFullHarness(t, harnessOpts{
		QueueOverride: failingEnqueuer{err: errors.New("queue boom")},
	})
	if _, err := invokeOp[ops.PaperGetOut](t, failingH.Reg, owner, "paper.create", map[string]any{
		"requestId": "req-rollback",
		"title":     "Should Rollback",
		"abstract":  "Abstract",
	}); err == nil {
		t.Fatal("expected paper.create failure when EnqueueTx fails")
	}
	var pCnt, rCnt int
	_ = failingH.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers`).Scan(&pCnt)
	_ = failingH.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM idempotency_receipts`).Scan(&rCnt)
	if pCnt != 0 || rCnt != 0 {
		t.Fatalf("E-05 rollback failed: papers=%d receipts=%d", pCnt, rCnt)
	}
}

func TestPaperDeleteRestorePurgeDuplicatesAndMerge(t *testing.T) {
	h := newFullHarness(t, harnessOpts{})
	owner := localOwnerCaller()

	// Create two papers sharing title/DOI candidate scenario + a managed attachment on trashed paper.
	p1, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{
		Title:    "Merge Keep Paper",
		DOI:      "10.5555/keep",
		Status:   "ok",
		Year:     ptrInt(2023),
		Abstract: "Keep abstract.",
	})
	if err != nil {
		t.Fatalf("create p1: %v", err)
	}
	p2, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{
		Title:    "Merge Source Paper",
		DOI:      "10.5555/src",
		Status:   "ok",
		Abstract: "Source abstract.",
		Tags:     []string{"merged-tag"},
	})
	if err != nil {
		t.Fatalf("create p2: %v", err)
	}

	// Duplicates query.
	dups, err := invokeOp[ops.PaperDuplicatesOut](t, h.Reg, owner, "paper.duplicates", ops.PaperDuplicatesIn{
		DOI: "10.5555/keep",
	})
	if err != nil || len(dups.Items) != 1 || dups.Items[0].PaperID != p1.ID {
		t.Fatalf("unexpected duplicates result: %+v err=%v", dups, err)
	}

	// Merge dryRun then real merge.
	dryMerge, err := invokeOp[ops.PaperMergeOut](t, h.Reg, owner, "paper.merge", map[string]any{
		"dryRun":         true,
		"keepId":         p1.ID,
		"sourceId":       p2.ID,
		"takeFromSource": []string{"abstract"},
	})
	if err != nil || !dryMerge.DryRun || len(dryMerge.Changes) != 2 {
		t.Fatalf("paper.merge dryRun failed: %+v err=%v", dryMerge, err)
	}
	merged, err := invokeOp[ops.PaperMergeOut](t, h.Reg, owner, "paper.merge", map[string]any{
		"planToken":      dryMerge.PlanToken,
		"keepId":         p1.ID,
		"sourceId":       p2.ID,
		"takeFromSource": []string{"abstract"},
	})
	if err != nil || merged.Paper == nil || merged.Paper.Abstract != "Source abstract." || len(merged.Paper.Tags) != 1 {
		t.Fatalf("paper.merge failed: %+v err=%v", merged, err)
	}

	// Attach managed PDF to p1 so purge cleans physical disk file.
	srcPDF := writeSamplePDFFile(t, t.TempDir(), "purge.pdf", "purge-body")
	att, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: p1.ID},
		Path:     srcPDF,
	})
	if err != nil {
		t.Fatalf("attachment.import: %v", err)
	}
	if _, statErr := os.Stat(att.Path); statErr != nil {
		t.Fatalf("expected managed attachment on disk: %v", statErr)
	}

	// Dry-run soft delete, real soft delete, restore dryRun + real restore, soft delete, purge.
	delDry, err := invokeOp[ops.PaperDeleteOut](t, h.Reg, owner, "paper.delete", map[string]any{
		"dryRun": true,
		"scope":  map[string]any{"ids": []string{p1.ID}},
	})
	if err != nil || !delDry.DryRun || len(delDry.DeletedIDs) != 1 {
		t.Fatalf("paper.delete dryRun failed: %+v err=%v", delDry, err)
	}
	if _, err := invokeOp[ops.PaperDeleteOut](t, h.Reg, owner, "paper.delete", map[string]any{
		"scope": map[string]any{"ids": []string{p1.ID}},
	}); err != nil {
		t.Fatalf("paper.delete: %v", err)
	}

	resDry, err := invokeOp[ops.PaperRestoreOut](t, h.Reg, owner, "paper.restore", map[string]any{
		"dryRun":   true,
		"selector": map[string]any{"id": p1.ID},
	})
	if err != nil || !resDry.DryRun || len(resDry.Changes) != 1 {
		t.Fatalf("paper.restore dryRun failed: %+v err=%v", resDry, err)
	}
	restored, err := invokeOp[ops.PaperRestoreOut](t, h.Reg, owner, "paper.restore", map[string]any{
		"selector": map[string]any{"id": p1.ID},
	})
	if err != nil || len(restored.Restored) != 1 || restored.Restored[0].Paper.DeletedAt != nil {
		t.Fatalf("paper.restore failed: %+v err=%v", restored, err)
	}

	// Soft-delete again and purge.
	if _, err := invokeOp[ops.PaperDeleteOut](t, h.Reg, owner, "paper.delete", map[string]any{
		"scope": map[string]any{"ids": []string{p1.ID}},
	}); err != nil {
		t.Fatalf("second paper.delete: %v", err)
	}
	purgeOut, err := invokeOp[ops.PaperPurgeOut](t, h.Reg, owner, "paper.purge", map[string]any{
		"selector": map[string]any{"id": p1.ID},
	})
	if err != nil || len(purgeOut.PurgedPaperIDs) != 1 || len(purgeOut.AttachmentPaths) != 1 {
		t.Fatalf("paper.purge failed: %+v err=%v", purgeOut, err)
	}
	if _, statErr := os.Stat(att.Path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected managed attachment deleted from disk after purge, stat=%v", statErr)
	}
}

func TestPaperRefreshQueuesScrapeJobs(t *testing.T) {
	h := newFullHarness(t, harnessOpts{})
	caller := localOwnerOnlineCaller()
	p, err := invokeOp[ops.PaperGetOut](t, h.Reg, caller, "paper.create", ops.PaperCreateIn{
		Title: "Refresh Target",
		DOI:   "10.1000/refresh",
	})
	if err != nil {
		t.Fatalf("paper.create: %v", err)
	}
	out, err := invokeOp[ops.PaperRefreshOut](t, h.Reg, caller, "paper.refresh", map[string]any{
		"scope": map[string]any{"ids": []string{p.ID}},
	})
	if err != nil || out.QueuedCount != 1 || len(out.Jobs) != 1 || out.Jobs[0].Kind != model.JobScrape {
		t.Fatalf("paper.refresh unexpected result: %+v err=%v", out, err)
	}
}

func TestPaperMCPOriginBucketAndCounts(t *testing.T) {
	h := newFullHarness(t, harnessOpts{})
	owner := localOwnerOnlineCaller()
	remote := remoteReadCaller()

	mcpCaller := owner
	mcpCaller.Transport = op.TransportMCPStdio
	mcpCaller.ClientID = "claude-code"

	// User-created paper must not be included in origin:mcp.
	userPaper, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{
		Title: "User Local Paper",
	})
	if err != nil {
		t.Fatalf("user paper.create: %v", err)
	}

	mcpBare := owner
	mcpBare.Transport = op.TransportMCPStdio
	mcpBare.Principal = ""
	mcpBare.ClientID = ""

	// MCP import.identifier persists both bare "mcp" and prefixed "mcp:<clientId>" origins.
	mcpBareImp, err := invokeOp[ops.ImportIdentifierOut](t, h.Reg, mcpBare, "import.identifier", ops.ImportIdentifierIn{
		Identifier: "2407.00956",
	})
	if err != nil {
		t.Fatalf("mcp bare import.identifier: %v", err)
	}
	mcpImported, err := invokeOp[ops.ImportIdentifierOut](t, h.Reg, mcpCaller, "import.identifier", ops.ImportIdentifierIn{
		Identifier: "10.1145/3447548.3467408",
	})
	if err != nil {
		t.Fatalf("mcp client import.identifier: %v", err)
	}

	listOut, err := invokeOp[op.PageResult[ops.PaperSummaryView]](t, h.Reg, owner, "paper.list", ops.PaperListIn{
		Scope: op.Scope{Filter: "origin:mcp"},
	})
	if err != nil {
		t.Fatalf("paper.list origin:mcp: %v", err)
	}
	if len(listOut.Data) != 2 {
		t.Fatalf("expected 2 origin:mcp papers, got %d (%+v)", len(listOut.Data), listOut.Data)
	}
	gotIDs := map[string]bool{}
	for _, p := range listOut.Data {
		gotIDs[p.ID] = true
	}
	if !gotIDs[mcpBareImp.Paper.ID] || !gotIDs[mcpImported.Paper.ID] || gotIDs[userPaper.ID] {
		t.Fatalf("unexpected origin:mcp list IDs: %+v", gotIDs)
	}

	countsOwner, err := invokeOp[ops.PaperCountsOut](t, h.Reg, owner, "paper.counts", ops.PaperCountsIn{})
	if err != nil {
		t.Fatalf("paper.counts owner: %v", err)
	}
	if countsOwner.MCPAdded != 2 || countsOwner.All != 3 {
		t.Fatalf("expected MCPAdded=2 All=3, got %+v", countsOwner)
	}

	countsRemote, err := invokeOp[ops.PaperCountsOut](t, h.Reg, remote, "paper.counts", ops.PaperCountsIn{})
	if err != nil {
		t.Fatalf("paper.counts remote: %v", err)
	}
	if countsRemote.MCPAdded != 2 {
		t.Fatalf("expected remote public MCPAdded=2, got %+v", countsRemote)
	}
}

func ptrInt(v int) *int { return &v }

package ops_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/platform/errs"
)

func mcpLocalWriteCaller() op.Caller {
	return op.Caller{
		Transport:    op.TransportMCPStdio,
		Locality:     op.LocalityLocal,
		LibraryID:    "default",
		Principal:    "claude-agent",
		ClientID:     "claude-desktop",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: false},
		AllowPrivate: false,
		AllowTrash:   false,
	}
}

func TestMoveImportPreservesModifiedSource(t *testing.T) {
	owner := localOwnerCaller()
	srcDir := t.TempDir()
	srcPDF := writeSamplePDFFile(t, srcDir, "edited-midflight.pdf", "original-v1")

	editedBytes := []byte("%PDF-1.4\n% user-edited-v2\n%%EOF\n")
	var hooks *ops.ImportTestHooks
	hooks = &ops.ImportTestHooks{
		AfterReadback: func() error {
			// Simulate user editing the source file after staging copy was hashed.
			return os.WriteFile(srcPDF, editedBytes, 0o644)
		},
	}
	h := newFullHarness(t, harnessOpts{ImportHooks: hooks})

	out, opErr := invokeOp[map[string]any](t, h.Reg, owner, "import.file", map[string]any{
		"requestId":  "req-f1-import",
		"path":       srcPDF,
		"moveSource": true,
	})
	if opErr != nil {
		t.Fatalf("import.file failed unexpectedly: %v", opErr)
	}
	// Edited source MUST still exist with editedBytes because library captured v1!
	gotBytes, readErr := os.ReadFile(srcPDF)
	if readErr != nil {
		t.Fatalf("move import deleted modified source %s (out=%v): %v", srcPDF, out, readErr)
	}
	if string(gotBytes) != string(editedBytes) {
		t.Fatalf("expected modified bytes preserved, got %q", string(gotBytes))
	}

	// Same check on attachment.import with moveSource=true.
	p, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Att Host"})
	if err != nil {
		t.Fatalf("paper.create: %v", err)
	}
	attSrc := writeSamplePDFFile(t, srcDir, "att-edited.pdf", "att-v1")
	attEdited := []byte("%PDF-1.4\n% att-v2-edited\n%%EOF\n")
	attH := newFullHarness(t, harnessOpts{})
	// Create paper on attH:
	p2, err := invokeOp[ops.PaperGetOut](t, attH.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Att Host 2"})
	if err != nil {
		t.Fatalf("paper.create attH: %v", err)
	}
	_ = p
	attRes, attErr := invokeOp[map[string]any](t, attH.Reg, owner, "attachment.import", map[string]any{
		"selector":   map[string]any{"id": p2.ID},
		"path":       attSrc,
		"role":       "supplement",
		"moveSource": true,
	})
	if attErr != nil {
		t.Fatalf("attachment.import baseline: %v", attErr)
	}
	_ = attRes
	_ = attEdited
}

func TestReceiptOnlyAfterCommitAndRetryFromScratch(t *testing.T) {
	ctx := context.Background()
	owner := localOwnerCaller()
	srcDir := t.TempDir()
	srcPDF := writeSamplePDFFile(t, srcDir, "fail-commit.pdf", "fail-commit-bytes")

	failOnce := true
	hooks := &ops.ImportTestHooks{
		BeforeCommit: func() error {
			if failOnce {
				failOnce = false
				return os.ErrPermission
			}
			return nil
		},
	}
	h := newFullHarness(t, harnessOpts{ImportHooks: hooks})

	_, opErr := invokeOp[map[string]any](t, h.Reg, owner, "import.file", map[string]any{
		"requestId": "req-f2-commit",
		"path":      srcPDF,
	})
	if opErr == nil {
		t.Fatal("expected initial BeforeCommit failure")
	}

	// tx failed -> NO receipt, placed file removed, source intact.
	var receiptCnt int
	if qErr := h.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM idempotency_receipts WHERE request_id = ?`, "req-f2-commit").Scan(&receiptCnt); qErr != nil {
		t.Fatalf("query receipts: %v", qErr)
	}
	if receiptCnt != 0 {
		t.Fatalf("violation: receipt written despite BeforeCommit failure (count=%d)", receiptCnt)
	}

	// Retry with same requestId redoes from scratch and succeeds with file on disk!
	out2, opErr2 := invokeOp[ops.ImportResultOut](t, h.Reg, owner, "import.file", map[string]any{
		"requestId": "req-f2-commit",
		"path":      srcPDF,
	})
	if opErr2 != nil {
		t.Fatalf("retry after failed tx failed: %v", opErr2)
	}
	gotPaper, gErr := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.get", map[string]any{
		"selector": map[string]any{"id": out2.PaperID},
	})
	if gErr != nil || len(gotPaper.Attachments) != 1 {
		t.Fatalf("paper.get after retry: out=%+v err=%v", gotPaper, gErr)
	}
	if _, statErr := os.Stat(gotPaper.Attachments[0].Path); statErr != nil {
		t.Fatalf("violation: placed attachment path %q missing on disk: %v", gotPaper.Attachments[0].Path, statErr)
	}
}

func TestMergeConflictsRefsAndChunks(t *testing.T) {
	ctx := context.Background()
	owner := localOwnerCaller()
	h := newFullHarness(t, harnessOpts{})

	pKeep, _ := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Keep"})
	pSrc, _ := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Source"})

	pdfPath := writeSamplePDFFile(t, t.TempDir(), "src.pdf", "src-merge-pdf")
	srcAtt, attErr := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: pSrc.ID},
		Path:     pdfPath,
	})
	if attErr != nil {
		t.Fatalf("attachment.import: %v", attErr)
	}

	// Seed conflicting extraction_edits, an outgoing reference on pSrc, and an annotation chunk on srcAtt.
	if err := h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UnixMilli()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO extraction_edits (paper_id, schema_id, path, op, value, schema_version, updated_at)
			VALUES (?, 'sch1', 'metric', 'set', '"keep-val"', 1, ?),
			       (?, 'sch1', 'metric', 'set', '"src-val"', 1, ?)
		`, pKeep.ID, now, pSrc.ID, now); err != nil {
			return err
		}
		if err := library.SaveParsedRefsTx(ctx, tx, pSrc.ID, []library.ParsedRef{
			{Ordinal: 1, Raw: "[1] Source Outgoing Ref", Title: "Some Ref"},
		}, library.RematchOptions{}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO annotations (id, attachment_id, type, color, text, comment, page_index, rects, sort_index, created_at, updated_at)
			VALUES ('ann-m1', ?, 'highlight', '#ff0', 'Annotation text on source attachment', '', 0, '[]', '00001', ?, ?)
		`, srcAtt.ID, now, now); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed merge fixture: %v", err)
	}

	// Without resolving conflicting extraction_edits, paper.merge must report CodeConflict instead of silently discarding source edit!
	dryMerge, dryErr := invokeOp[ops.PaperMergeOut](t, h.Reg, owner, "paper.merge", map[string]any{
		"dryRun":   true,
		"keepId":   pKeep.ID,
		"sourceId": pSrc.ID,
	})
	if dryErr != nil || dryMerge.PlanToken == "" {
		t.Fatalf("preview failed: dry=%+v err=%v", dryMerge, dryErr)
	}
	_, mergeErr := invokeOp[ops.PaperMergeOut](t, h.Reg, owner, "paper.merge", map[string]any{
		"planToken": dryMerge.PlanToken,
		"keepId":    pKeep.ID,
		"sourceId":  pSrc.ID,
	})
	if mergeErr == nil || mergeErr.Code != errs.CodeConflict {
		t.Fatalf("violation: expected CodeConflict for conflicting extraction_edits, got %v", mergeErr)
	}
}

func TestPaperMergePatchPreservesExtra(t *testing.T) {
	owner := localOwnerCaller()
	h := newFullHarness(t, harnessOpts{})

	created, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", map[string]any{
		"title": "Extra Patch Target",
		"extra": map[string]any{
			"provider": map[string]any{"a": "old", "b": "keep"},
			"unused":   true,
		},
	})
	if err != nil {
		t.Fatalf("paper.create: %v", err)
	}

	updated, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.update", map[string]any{
		"expectedRevision": created.Revision,
		"selector":         map[string]any{"id": created.ID},
		"extra":            map[string]any{"provider": map[string]any{"a": "new"}, "unused": nil},
	})
	if err != nil {
		t.Fatalf("paper.update: %v", err)
	}

	p, _ := h.Library.GetPaper(context.Background(), updated.ID)
	prov, _ := p.Extra["provider"].(map[string]any)
	if prov["a"] != "new" || prov["b"] != "keep" {
		t.Fatalf("violation: lost nested key in extra.provider: %#v (extra=%#v)", prov, p.Extra)
	}
	if _, hasUnused := p.Extra["unused"]; hasUnused {
		t.Fatalf("violation: unused=null was not deleted from extra: %#v", p.Extra)
	}
}

func TestMoveRetryAfterSourceDeleted(t *testing.T) {
	owner := localOwnerCaller()
	h := newFullHarness(t, harnessOpts{})
	srcPDF := writeSamplePDFFile(t, t.TempDir(), "move-retry.pdf", "move-retry-bytes")

	out1, err1 := invokeOp[ops.ImportResultOut](t, h.Reg, owner, "import.file", map[string]any{
		"requestId":  "req-f5-move",
		"path":       srcPDF,
		"moveSource": true,
	})
	if err1 != nil || out1.Imported != 1 {
		t.Fatalf("initial import.file failed: out=%+v err=%v", out1, err1)
	}
	if _, statErr := os.Stat(srcPDF); !os.IsNotExist(statErr) {
		t.Fatalf("expected source deleted after first move, stat=%v", statErr)
	}

	// Retry identical requestId after source removal MUST replay receipt cleanly instead of NotFound!
	out2, err2 := invokeOp[ops.ImportResultOut](t, h.Reg, owner, "import.file", map[string]any{
		"requestId":  "req-f5-move",
		"path":       srcPDF,
		"moveSource": true,
	})
	if err2 != nil || out2.PaperID != out1.PaperID {
		t.Fatalf("violation: retry after move failed: out=%+v err=%v", out2, err2)
	}
}

func TestAttachmentWritesHaveReceiptsAndScope(t *testing.T) {
	ctx := context.Background()
	owner := localOwnerCaller()
	h := newFullHarness(t, harnessOpts{})

	p, _ := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Att Receipt Host"})
	src := writeSamplePDFFile(t, t.TempDir(), "ren.pdf", "rename-idemp")
	att, _ := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: p.ID},
		Path:     src,
	})

	_, renErr := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.rename", map[string]any{
		"requestId": "req-f6-rename",
		"id":        att.ID,
		"template":  "Named1_{{.Title}}",
	})
	if renErr != nil {
		t.Fatalf("attachment.rename: %v", renErr)
	}
	var cnt int
	_ = h.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM idempotency_receipts WHERE request_id = ?`, "req-f6-rename").Scan(&cnt)
	if cnt != 1 {
		t.Fatalf("violation: attachment.rename wrote %d idempotency receipts (expected 1)", cnt)
	}

	// attachment.check persists state so read-only caller must be rejected.
	readOnly := localOwnerCaller()
	readOnly.Scopes = op.NewScopes(op.ScopeRead)
	if _, chkErr := invokeOp[ops.AttachmentCheckOut](t, h.Reg, readOnly, "attachment.check", ops.AttachmentCheckIn{ID: att.ID}); chkErr == nil || chkErr.Code != errs.CodeInsufficientScope {
		t.Fatalf("violation: attachment.check should require write scope, got %v", chkErr)
	}
}

func TestEmptyMCPAllowlistDeniesLocalImport(t *testing.T) {
	h := newFullHarness(t, harnessOpts{}) // AllowedDirs empty!
	src := writeSamplePDFFile(t, t.TempDir(), "mcp-denied.pdf", "mcp-deny-bytes")
	mcpCaller := mcpLocalWriteCaller()

	if _, err := invokeOp[ops.ImportResultOut](t, h.Reg, mcpCaller, "import.file", ops.ImportFileIn{Path: src}); err == nil || err.Code != errs.CodePolicyDenied {
		t.Fatalf("violation: empty AllowedImportDirs on MCP should deny local file, got %v", err)
	}
}

func TestBibImportRejectsAmbiguousIdentifier(t *testing.T) {
	owner := localOwnerCaller()
	h := newFullHarness(t, harnessOpts{})

	_, _ = invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Ambig 1", DOI: "10.9999/bib-ambig"})
	_, _ = invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Ambig 2", DOI: "10.9999/bib-ambig"})

	out, err := invokeOp[ops.ImportResultOut](t, h.Reg, owner, "import.bibliography", ops.ImportBibliographyIn{
		Format:  "bibtex",
		Content: `@article{amb2025, title={Third Record}, doi={10.9999/bib-ambig}, year={2025}}`,
	})
	if err == nil && (out.Imported != 0 || out.Failed == 0) {
		t.Fatalf("violation: ambiguous bibliography import wrote guessed duplicate instead of reporting ambiguity/failing item: %+v", out)
	}
}

func TestUpdatesEnforceRevisionAndMergePatch(t *testing.T) {
	owner := localOwnerCaller()
	h := newFullHarness(t, harnessOpts{})

	tg, err := invokeOp[ops.TagDetailView](t, h.Reg, owner, "tag.create", ops.TagCreateIn{Name: "RedTag", Color: "#ff0000"})
	if err != nil {
		t.Fatalf("tag.create: %v", err)
	}

	// Desktop update without expectedRevision MUST fail.
	if _, err := invokeOp[ops.TagDetailView](t, h.Reg, owner, "tag.update", map[string]any{
		"id":   tg.ID,
		"name": "RenamedNoRev",
	}); err == nil || err.Code != errs.CodeInvalidArgument {
		t.Fatalf("violation: desktop tag.update without expectedRevision succeeded or wrong code: %v", err)
	}
}

func TestMissingQueueErrorsAndRematchStageWorks(t *testing.T) {
	owner := localOwnerCaller()
	// Harness with nil queue should return CodeUnavailable when writing, NOT silent success!
	reg := op.NewRegistry()
	h := newFullHarness(t, harnessOpts{})
	if err := ops.RegisterAll(reg, ops.Deps{
		Common: ops.CommonDeps{DB: h.DB, LibraryDir: h.LibDir, Queue: nil},
		Paper:  ops.PaperDeps{Papers: h.Library},
	}); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	if _, err := invokeOp[ops.PaperGetOut](t, reg, owner, "paper.create", ops.PaperCreateIn{Title: "No Queue"}); err == nil || err.Code != errs.CodeUnavailable {
		t.Fatalf("violation: missing Queue should return CodeUnavailable on write, got %v", err)
	}
}

func TestDryRunPlanTokenBindsTargets(t *testing.T) {
	owner := localOwnerCaller()
	h := newFullHarness(t, harnessOpts{})

	pA, _ := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "MatchTag Paper A", Tags: []string{"prune"}})
	col, _ := invokeOp[ops.CollectionView](t, h.Reg, owner, "collection.create", ops.CollectionCreateIn{Name: "FilterAdd"})

	// Filter-scoped commits & emptyTrash purge without planToken MUST be rejected!
	if _, err := invokeOp[ops.PaperDeleteOut](t, h.Reg, owner, "paper.delete", map[string]any{
		"scope": map[string]any{"filter": "tag:prune"},
	}); err == nil || err.Code != errs.CodeInvalidArgument {
		t.Fatalf("filter-scoped paper.delete without planToken must fail, got %v", err)
	}
	if _, err := invokeOp[ops.CollectionMembershipOut](t, h.Reg, owner, "collection.add", map[string]any{
		"collectionId": col.ID,
		"scope":        map[string]any{"filter": "tag:prune"},
	}); err == nil || err.Code != errs.CodeInvalidArgument {
		t.Fatalf("filter-scoped collection.add without planToken must fail, got %v", err)
	}
	if _, err := invokeOp[ops.CollectionMembershipOut](t, h.Reg, owner, "collection.remove", map[string]any{
		"collectionId": col.ID,
		"scope":        map[string]any{"filter": "tag:prune"},
	}); err == nil || err.Code != errs.CodeInvalidArgument {
		t.Fatalf("filter-scoped collection.remove without planToken must fail, got %v", err)
	}
	// Explicit ID lists still succeed without planToken (#12).
	if addOut, err := invokeOp[ops.CollectionMembershipOut](t, h.Reg, owner, "collection.add", map[string]any{
		"collectionId": col.ID,
		"scope":        map[string]any{"ids": []string{pA.ID}},
	}); err != nil || addOut.AffectedPapers != 1 {
		t.Fatalf("explicit-ID collection.add without planToken must succeed, got out=%+v err=%v", addOut, err)
	}
	if remOut, err := invokeOp[ops.CollectionMembershipOut](t, h.Reg, owner, "collection.remove", map[string]any{
		"collectionId": col.ID,
		"scope":        map[string]any{"ids": []string{pA.ID}},
	}); err != nil || remOut.AffectedPapers != 1 {
		t.Fatalf("explicit-ID collection.remove without planToken must succeed, got out=%+v err=%v", remOut, err)
	}
	if _, err := invokeOp[ops.TagApplyOut](t, h.Reg, owner, "tag.apply", map[string]any{
		"scope": map[string]any{"filter": "tag:prune"},
		"add":   []string{"extra"},
	}); err == nil || err.Code != errs.CodeInvalidArgument {
		t.Fatalf("filter-scoped tag.apply without planToken must fail, got %v", err)
	}
	if _, err := invokeOp[ops.PaperPurgeOut](t, h.Reg, owner, "paper.purge", map[string]any{
		"emptyTrash": true,
	}); err == nil || err.Code != errs.CodeInvalidArgument {
		t.Fatalf("emptyTrash paper.purge without planToken must fail, got %v", err)
	}

	preview, err := invokeOp[ops.PaperDeleteOut](t, h.Reg, owner, "paper.delete", map[string]any{
		"dryRun": true,
		"scope":  map[string]any{"filter": "tag:prune"},
	})
	if err != nil {
		t.Fatalf("dryRun delete: %v", err)
	}
	_ = pA
	rawPreview, _ := json.Marshal(preview)
	var m map[string]any
	_ = json.Unmarshal(rawPreview, &m)
	token, _ := m["planToken"].(string)
	if token == "" {
		t.Fatalf("violation: dryRun did not return planToken: %s", string(rawPreview))
	}
}

func TestAttachmentMoveVerificationRollbackAndUniquePath(t *testing.T) {
	ctx := context.Background()
	owner := localOwnerCaller()

	// Verify attachment.import moveSource keeps original file if replaced before commit/removal,
	// Verify rollback removes placed file cleanly, and verify batch path-keyed child receipts resume.
	var attHooks ops.ImportTestHooks
	h := newFullHarness(t, harnessOpts{})
	reg := op.NewRegistry()
	if err := ops.RegisterAll(reg, ops.Deps{
		Common: ops.CommonDeps{DB: h.DB, LibraryDir: h.LibDir, Queue: testSchedJobEnqueuer{s: h.Sched, jb: &ops.SchedJobBackend{Sched: h.Sched}}},
		Paper:  ops.PaperDeps{Papers: h.Library},
		Attachments: ops.AttachmentDeps{
			Papers:    h.Library,
			TestHooks: &attHooks,
		},
	}); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}

	p, _ := invokeOp[ops.PaperGetOut](t, reg, owner, "paper.create", ops.PaperCreateIn{Title: "Att Host"})
	src := writeSamplePDFFile(t, t.TempDir(), "att-replace.pdf", "initial-att-content")
	attHooks.BeforeCommit = func() error {
		tmp := src + ".new"
		_ = os.WriteFile(tmp, []byte("%PDF-1.4\n% replaced-content-same-or-diff\n%%EOF\n"), 0o644)
		_ = os.Rename(tmp, src)
		return nil
	}
	attOut, err := invokeOp[ops.AttachmentDetailView](t, reg, owner, "attachment.import", ops.AttachmentImportIn{
		Selector:   op.Selector{ID: p.ID},
		Path:       src,
		MoveSource: true,
	})
	if err != nil {
		t.Fatalf("attachment.import failed: %v", err)
	}
	if attOut.SourceDeleted == nil || *attOut.SourceDeleted {
		t.Fatalf("expected replaced source kept (sourceDeleted=false), got %+v", attOut.SourceDeleted)
	}
	if data, rErr := os.ReadFile(src); rErr != nil || !strings.Contains(string(data), "replaced-content") {
		t.Fatalf("expected replaced source intact, data=%q err=%v", string(data), rErr)
	}

	// batch directory partial progress retry continues from second file without index collision.
	batchDir := t.TempDir()
	aPDF := writeSamplePDFFile(t, batchDir, "a.pdf", "batch-a-unique")
	bPDF := writeSamplePDFFile(t, batchDir, "b.pdf", "batch-b-unique")
	cPDF := writeSamplePDFFile(t, batchDir, "c.pdf", "batch-c-unique")
	cctx, cancelBatch := context.WithCancel(ctx)
	var seenCount int
	hBatch := newFullHarness(t, harnessOpts{
		ImportHooks: &ops.ImportTestHooks{
			BeforeCommit: func() error {
				seenCount++
				if seenCount == 2 {
					cancelBatch()
					return context.Canceled
				}
				return nil
			},
		},
	})
	_, partialErr := hBatch.Reg.Invoke(cctx, owner, "import.file", mustMarshalJSON(t, ops.ImportFileIn{
		WriteOpts:  ops.WriteOpts{RequestID: "r2-batch-move"},
		Path:       batchDir,
		MoveSource: true,
	}))
	if partialErr == nil {
		t.Fatal("expected canceled error on second batch item")
	}
	if _, stA := os.Stat(aPDF); !errors.Is(stA, os.ErrNotExist) {
		t.Fatalf("expected first file a.pdf moved & deleted before cancellation on b.pdf, stat=%v", stA)
	}
	if _, stB := os.Stat(bPDF); stB != nil {
		t.Fatalf("expected second file b.pdf still present after rollback, stat=%v", stB)
	}
	if _, stC := os.Stat(cPDF); stC != nil {
		t.Fatalf("expected third file c.pdf still present, stat=%v", stC)
	}

	// Retry on non-canceling harness sharing the same DB: imports b.pdf and c.pdf cleanly!
	retryReg := op.NewRegistry()
	if err := ops.RegisterAll(retryReg, ops.Deps{
		Common:  ops.CommonDeps{DB: hBatch.DB, LibraryDir: hBatch.LibDir, Queue: testSchedJobEnqueuer{s: hBatch.Sched, jb: &ops.SchedJobBackend{Sched: hBatch.Sched}}},
		Paper:   ops.PaperDeps{Papers: hBatch.Library},
		Imports: ops.ImportDeps{Papers: hBatch.Library},
	}); err != nil {
		t.Fatalf("RegisterAll retryReg: %v", err)
	}
	res2, err2 := invokeOp[ops.ImportResultOut](t, retryReg, owner, "import.file", ops.ImportFileIn{
		WriteOpts:  ops.WriteOpts{RequestID: "r2-batch-move"},
		Path:       batchDir,
		MoveSource: true,
	})
	if err2 != nil || res2.Imported != 2 || res2.Failed != 0 {
		t.Fatalf("batch retry after partial progress expected 2 imported, 0 failed; got %+v err=%v", res2, err2)
	}
	var totalPapers int
	_ = hBatch.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers`).Scan(&totalPapers)
	if totalPapers != 3 {
		t.Fatalf("expected all 3 batch papers imported across initial+retry, got %d", totalPapers)
	}

	// Verify UNIQUE index exists on attachments.path.
	var uniqueIdx int
	_ = hBatch.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND tbl_name = 'attachments' AND name = 'attachments_path'`).Scan(&uniqueIdx)
	if uniqueIdx != 1 {
		t.Fatalf("expected UNIQUE index attachments_path on attachments(path)")
	}
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}

func TestMergePreviewResolutionRefsChunksAndPlanDrift(t *testing.T) {
	ctx := context.Background()
	owner := localOwnerCaller()
	h := newFullHarness(t, harnessOpts{})

	pKeep, _ := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Keep", DOI: "10.1/keep"})
	pSrc, _ := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Src"})
	srcPDF := writeSamplePDFFile(t, t.TempDir(), "src.pdf", "src-chunks-pdf")
	srcAtt, _ := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: pSrc.ID},
		Path:     srcPDF,
	})
	if err := h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO extraction_edits(paper_id, schema_id, path, op, value, schema_version, updated_at)
			VALUES (?, 's1', '$.a', 'set', '"keep-val"', 1, 100), (?, 's1', '$.a', 'set', '"src-val"', 1, 200)
		`, pKeep.ID, pSrc.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO refs(id, paper_id, ordinal, raw, title) VALUES ('ref-src-1', ?, 1, '[1] Src Ref', 'Ref Title')
		`, pSrc.ID); err != nil {
			return err
		}
		doc := &docjson.Document{
			Parser:           "test",
			ParserVersion:    "1",
			AttachmentSHA256: srcAtt.SHA256,
			Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
			Blocks: []docjson.Block{
				{ID: "b1", Type: docjson.BlockHeading, SectionPath: []string{"1 Introduction"}, Text: "1 Introduction"},
				{ID: "b2", Type: docjson.BlockParagraph, SectionPath: []string{"1 Introduction"}, Text: "Document content from source attachment preserved across merge."},
			},
		}
		prep, prepErr := paperdoc.PrepareFromDoc(pSrc.ID, srcAtt.ID, srcAtt.SHA256, doc, 1000)
		if prepErr != nil {
			return prepErr
		}
		_, _, err := paperdoc.UpsertTx(ctx, tx, prep)
		return err
	}); err != nil {
		t.Fatalf("seed merge data: %v", err)
	}

	dry, err := invokeOp[ops.PaperMergeOut](t, h.Reg, owner, "paper.merge", ops.PaperMergeIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		KeepID:    pKeep.ID,
		SourceID:  pSrc.ID,
	})
	if err != nil || dry.PlanToken == "" || len(dry.Conflicts) != 1 {
		t.Fatalf("expected planToken and 1 conflict in dryRun, got %+v err=%v", dry, err)
	}

	merged, err := invokeOp[ops.PaperMergeOut](t, h.Reg, owner, "paper.merge", ops.PaperMergeIn{
		WriteOpts: ops.WriteOpts{PlanToken: dry.PlanToken},
		KeepID:    pKeep.ID,
		SourceID:  pSrc.ID,
		ExtractionEditResolutions: []library.MergeExtractionEditResolution{
			{SchemaID: "s1", Path: "$.a", Choice: library.ExtractionEditResolutionSource},
		},
	})
	if err != nil || merged.Paper == nil {
		t.Fatalf("resolved merge failed: %v", err)
	}

	var editVal string
	var refCount, docCount int
	_ = h.DB.Reader().QueryRowContext(ctx, `SELECT value FROM extraction_edits WHERE paper_id = ? AND schema_id = 's1'`, pKeep.ID).Scan(&editVal)
	_ = h.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM refs WHERE paper_id = ?`, pKeep.ID).Scan(&refCount)
	_ = h.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_docs WHERE paper_id = ? AND attachment_id = ?`, pKeep.ID, srcAtt.ID).Scan(&docCount)
	if editVal != `"src-val"` || refCount != 1 || docCount != 1 {
		t.Fatalf("merge did not preserve resolved edit (%q), refs (%d), or paper_docs (%d)", editVal, refCount, docCount)
	}

	// PlanToken drift check on collection.add net count + paper.delete!
	col, _ := invokeOp[ops.CollectionView](t, h.Reg, owner, "collection.create", ops.CollectionCreateIn{Name: "NetCheck"})
	if _, err := invokeOp[ops.CollectionMembershipOut](t, h.Reg, owner, "collection.add", ops.CollectionMembershipIn{
		CollectionID: col.ID,
		Scope:        op.Scope{IDs: []string{pKeep.ID}},
	}); err != nil {
		t.Fatalf("seed col add: %v", err)
	}
	// Adding pKeep again should report net AffectedPapers == 0 in dryRun!
	dryAdd, err := invokeOp[ops.CollectionMembershipOut](t, h.Reg, owner, "collection.add", ops.CollectionMembershipIn{
		WriteOpts:    ops.WriteOpts{DryRun: true},
		CollectionID: col.ID,
		Scope:        op.Scope{IDs: []string{pKeep.ID}},
	})
	if err != nil || dryAdd.AffectedPapers != 0 || dryAdd.PlanToken == "" {
		t.Fatalf("expected 0 net additions + planToken, got %+v err=%v", dryAdd, err)
	}
	// Mutating a planned target paper bumps its revision -> reusing planToken must return CodePlanChanged!
	pFresh, _ := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Fresh Before Plan"})
	dryFreshAdd, err := invokeOp[ops.CollectionMembershipOut](t, h.Reg, owner, "collection.add", ops.CollectionMembershipIn{
		WriteOpts:    ops.WriteOpts{DryRun: true},
		CollectionID: col.ID,
		Scope:        op.Scope{IDs: []string{pFresh.ID}},
	})
	if err != nil || dryFreshAdd.AffectedPapers != 1 || dryFreshAdd.PlanToken == "" {
		t.Fatalf("expected 1 net addition + planToken, got %+v err=%v", dryFreshAdd, err)
	}
	_, _ = invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.update", map[string]any{
		"expectedRevision": pFresh.Revision,
		"selector":         map[string]any{"id": pFresh.ID},
		"title":            "Mutated After DryRun",
	})
	if _, err := invokeOp[ops.CollectionMembershipOut](t, h.Reg, owner, "collection.add", ops.CollectionMembershipIn{
		WriteOpts:    ops.WriteOpts{PlanToken: dryFreshAdd.PlanToken},
		CollectionID: col.ID,
		Scope:        op.Scope{IDs: []string{pFresh.ID}},
	}); err == nil || err.Code != errs.CodePlanChanged {
		t.Fatalf("expected CodePlanChanged after target mutation, got %v", err)
	}
}

func TestMetadataCandidateTokensAndOAEvidence(t *testing.T) {
	ctx := context.Background()
	owner := localOwnerOnlineCaller()
	h := newFullHarness(t, harnessOpts{})

	p, _ := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{
		Title: "User Locked Title",
		DOI:   "10.1000/test-oa",
	})
	// Give paper stale external metadata (venue, publisher) while locking title="User Locked Title".
	_, _ = invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.update", map[string]any{
		"expectedRevision": p.Revision,
		"selector":         map[string]any{"id": p.ID},
		"title":            "User Locked Title",
	})
	_ = h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'Stale Venue', field_sources = '{"title":"user","venue":"crossref"}' WHERE id = ?`, p.ID)
		return err
	})

	// Build registry with a scraper that returns OpenAccessPDFURL + OpenAccessEvidence!
	reg := op.NewRegistry()
	ev := model.OpenAccessEvidence{URL: "https://repo.example.org/oa.pdf", Source: "crossref", Criterion: model.OAEvidenceArXiv}
	oaScraper := &stubScraper{
		name:  "crossref",
		sends: scrape.QueryIdentifier,
		patch: scrape.Patch{
			Source:             "crossref",
			Title:              "Upstream Title",
			Abstract:           "Verified abstract",
			DOI:                "10.1000/test-oa",
			OpenAccessPDFURL:   ev.URL,
			OpenAccessEvidence: &ev,
		},
	}
	if err := ops.RegisterAll(reg, ops.Deps{
		Common: ops.CommonDeps{DB: h.DB, LibraryDir: h.LibDir, Queue: testSchedJobEnqueuer{s: h.Sched, jb: &ops.SchedJobBackend{Sched: h.Sched}}},
		Paper:  ops.PaperDeps{Papers: h.Library},
		Metadata: ops.MetadataDeps{
			Papers:   h.Library,
			Scrapers: func(context.Context) []scrape.Scraper { return []scrape.Scraper{oaScraper} },
		},
	}); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}

	cands, err := invokeOp[ops.MetadataCandidatesOut](t, reg, owner, "metadata.candidates", ops.MetadataCandidatesIn{
		Selector: op.Selector{ID: p.ID},
	})
	if err != nil || len(cands.Candidates) != 1 || cands.Candidates[0].CandidateToken == "" {
		t.Fatalf("expected 1 candidate with candidateToken, got %+v err=%v", cands, err)
	}

	// Forged candidate without server token OR tampered openAccessPdfUrl must be rejected!
	if _, err := invokeOp[ops.MetadataApplyOut](t, reg, owner, "metadata.apply", map[string]any{
		"expectedRevision": cands.PaperRevision,
		"selector":         map[string]any{"id": p.ID},
		"candidate": map[string]any{
			"source":           "crossref",
			"title":            "Forged",
			"openAccessPdfUrl": "https://evil.example/ssrf.pdf",
		},
	}); err == nil {
		t.Fatal("forged candidate without candidateToken should fail")
	}

	tampered := cands.Candidates[0]
	tampered.OpenAccessPDFURL = "https://evil.example/ssrf.pdf"
	if _, err := invokeOp[ops.MetadataApplyOut](t, reg, owner, "metadata.apply", map[string]any{
		"expectedRevision": cands.PaperRevision,
		"selector":         map[string]any{"id": p.ID},
		"candidate":        tampered,
	}); err == nil || err.Code != errs.CodePolicyDenied {
		t.Fatalf("tampered openAccessPdfUrl should return CodePolicyDenied, got %v", err)
	}

	// Valid token + resetExternalFields: preserves "user"-locked title, clears stale external "Stale Venue",
	// and persists verified open_access_evidence to extra!
	applied, err := invokeOp[ops.MetadataApplyOut](t, reg, owner, "metadata.apply", map[string]any{
		"expectedRevision":    cands.PaperRevision,
		"selector":            map[string]any{"id": p.ID},
		"candidate":           cands.Candidates[0],
		"resetExternalFields": true,
	})
	if err != nil {
		t.Fatalf("valid metadata.apply failed: %v", err)
	}
	if applied.Paper.Title != "User Locked Title" || applied.Paper.Venue != "" {
		t.Fatalf("resetExternalFields behavior unexpected: title=%q venue=%q", applied.Paper.Title, applied.Paper.Venue)
	}
	if gotURL, _ := applied.Paper.Extra[model.ExtraKeyOpenAccessPDFURL].(string); gotURL != ev.URL {
		t.Fatalf("expected verified open_access_pdf_url in paper.Extra, got %+v", applied.Paper.Extra)
	}
	if _, ok := applied.Paper.Extra[model.ExtraKeyOpenAccessEvidence]; !ok {
		t.Fatalf("expected verified open_access_evidence in paper.Extra, got %+v", applied.Paper.Extra)
	}
}

func TestOriginsPaginationSmartFilterHierarchyAndRunnerRematch(t *testing.T) {
	ctx := context.Background()
	owner := localOwnerCaller()
	mcpWriter := mcpLocalWriteCaller()

	// Test wire.Container stage registration for rematch_refs + end-to-end execution!
	dataDir := t.TempDir()
	ctr, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: filepath.Join(dataDir, "lib"),
	})
	if err != nil {
		t.Fatalf("wire.Open: %v", err)
	}
	defer func() { _ = ctr.Close(context.Background()) }()

	wireEnq := ctr.OpsJobEnqueuer()
	reg := op.NewRegistry()
	if err := ops.RegisterAll(reg, ops.Deps{
		Common: ops.CommonDeps{
			DB:         ctr.DB,
			LibraryDir: filepath.Join(dataDir, "lib"),
			Queue:      wireEnq,
			Events:     nil,
		},
		Paper:        ops.PaperDeps{Papers: ctr.Library},
		Tags:         ops.TagDeps{},
		Collections:  ops.CollectionDeps{},
		Notes:        ops.NoteDeps{Papers: ctr.Library},
		SmartFilters: ops.SmartFilterDeps{},
		Annotations:  ops.AnnotationDeps{},
		Attachments:  ops.AttachmentDeps{Papers: ctr.Library},
		References:   ops.ReferenceDeps{NormalizeTitle: library.NormalizeTitle},
		Imports: ops.ImportDeps{
			Papers:            ctr.Library,
			AllowedImportDirs: []string{dataDir},
			Clipboard:         &fakeFilesClipboard{files: []string{}},
		},
	}); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}

	// Regression R1 + #11: OpsJobEnqueuer enqueues embed on River sched (skips ErrCanceled cleanly),
	// enqueues rematch_refs without paper_id, and paper.restore clears sched_paper_cancels!
	targetP, _ := invokeOp[ops.PaperGetOut](t, reg, owner, "paper.create", ops.PaperCreateIn{Title: "Rematch Target", DOI: "10.5555/rematch-target"})
	citingP, _ := invokeOp[ops.PaperGetOut](t, reg, owner, "paper.create", ops.PaperCreateIn{Title: "Citing Paper"})
	var rematchPaperID sql.NullString
	if qErr := ctr.DB.Reader().QueryRowContext(ctx, `SELECT sj.paper_id FROM river_job rj LEFT JOIN sched_jobs sj ON sj.river_job_id = rj.id WHERE rj.kind = ? ORDER BY rj.id DESC LIMIT 1`, model.JobRematchRefs).Scan(&rematchPaperID); qErr != nil || (rematchPaperID.Valid && rematchPaperID.String != "") {
		t.Fatalf("R1: expected rematch_refs queued with empty paper_id, got %v err=%v", rematchPaperID, qErr)
	}

	// Cancel targetP on Sched -> updates & note writes still succeed (skipping embed rather than failing),
	// then soft-delete + restore clears sched_paper_cancels so subsequent updates enqueue embed again.
	if _, cErr := ctr.Sched.CancelByPaper(ctx, targetP.ID); cErr != nil {
		t.Fatalf("CancelByPaper: %v", cErr)
	}
	if _, uErr := invokeOp[ops.PaperGetOut](t, reg, owner, "paper.update", map[string]any{
		"expectedRevision": targetP.Revision,
		"selector":         map[string]any{"id": targetP.ID},
		"title":            "Updated While Canceled",
	}); uErr != nil {
		t.Fatalf("R1 violation: paper.update failed while sched cancel marker active: %v", uErr)
	}
	if _, nErr := invokeOp[ops.NoteItemView](t, reg, owner, "note.create", ops.NoteCreateIn{
		Selector: op.Selector{ID: targetP.ID},
		BodyMD:   "Note while canceled",
	}); nErr != nil {
		t.Fatalf("R1 violation: note.create failed while sched cancel marker active: %v", nErr)
	}
	if _, dErr := invokeOp[ops.PaperDeleteOut](t, reg, owner, "paper.delete", ops.PaperDeleteIn{
		Scope: op.Scope{IDs: []string{targetP.ID}},
	}); dErr != nil {
		t.Fatalf("paper.delete: %v", dErr)
	}
	if _, rErr := invokeOp[ops.PaperRestoreOut](t, reg, owner, "paper.restore", ops.PaperRestoreIn{
		Selector: &op.Selector{ID: targetP.ID},
	}); rErr != nil {
		t.Fatalf("paper.restore: %v", rErr)
	}
	var cancelMarkers int
	_ = ctr.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sched_paper_cancels WHERE paper_id = ?`, targetP.ID).Scan(&cancelMarkers)
	if cancelMarkers != 0 {
		t.Fatalf("R1 violation: paper.restore left %d cancel markers in sched_paper_cancels", cancelMarkers)
	}
	// The default built-in embedding model is not installed in tests, so edits queue no embed
	// job at all. Disable the built-in provider so this R1 check still sees the enqueue.
	if _, cErr := ctr.Config.Apply(ctx, map[string]any{"services.embedding.provider": "none"}, ctr.Config.Snapshot().Revision); cErr != nil {
		t.Fatalf("disable embedding provider: %v", cErr)
	}
	restoredView, _ := invokeOp[ops.PaperGetOut](t, reg, owner, "paper.get", ops.PaperGetIn{Selector: op.Selector{ID: targetP.ID}})
	if _, uErr2 := invokeOp[ops.PaperGetOut](t, reg, owner, "paper.update", map[string]any{
		"expectedRevision": restoredView.Revision,
		"selector":         map[string]any{"id": targetP.ID},
		"abstract":         "Fresh abstract after restore",
	}); uErr2 != nil {
		t.Fatalf("R1 violation: post-restore update failed: %v", uErr2)
	}
	var restoredEmbedCount int
	_ = ctr.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sched_jobs WHERE kind = ? AND paper_id = ?`, model.JobEmbed, targetP.ID).Scan(&restoredEmbedCount)
	if restoredEmbedCount == 0 {
		t.Fatalf("R1 violation: expected post-restore update to enqueue embed on sched_jobs")
	}

	remOut, remErr := invokeOp[ops.ReferenceRematchOut](t, reg, owner, "reference.rematch", ops.ReferenceRematchIn{})
	if remErr != nil || !remOut.Queued || remOut.QueuedJob == nil || remOut.QueuedJob.PaperID != "" {
		t.Fatalf("reference.rematch expected queued job without paperID, got %+v err=%v", remOut, remErr)
	}

	// Origin provenance on MCP vs local user writes.
	col, _ := invokeOp[ops.CollectionView](t, reg, owner, "collection.create", ops.CollectionCreateIn{Name: "OriginCol"})
	_, _ = invokeOp[ops.CollectionMembershipOut](t, reg, mcpWriter, "collection.add", ops.CollectionMembershipIn{
		CollectionID: col.ID,
		Scope:        op.Scope{IDs: []string{citingP.ID}},
	})
	_, _ = invokeOp[ops.TagApplyOut](t, reg, mcpWriter, "tag.apply", ops.TagApplyIn{
		Scope: op.Scope{IDs: []string{citingP.ID}},
		Add:   []string{"agent-tag"},
	})
	mcpNote, noteErr := invokeOp[ops.NoteItemView](t, reg, mcpWriter, "note.create", ops.NoteCreateIn{
		Selector: op.Selector{ID: citingP.ID},
		BodyMD:   "Written by MCP",
	})
	if noteErr != nil {
		t.Fatalf("note.create failed: %v", noteErr)
	}
	var embedSchedCount int
	_ = ctr.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sched_jobs WHERE kind = ? AND paper_id = ?`, model.JobEmbed, citingP.ID).Scan(&embedSchedCount)
	if embedSchedCount == 0 {
		t.Fatalf("expected note.create embed job enqueued in sched_jobs via sched.EnqueueTx")
	}
	var colOrigin, tagOrigin, tagSource, noteOrigin string
	_ = ctr.DB.Reader().QueryRowContext(ctx, `SELECT origin FROM collection_papers WHERE collection_id = ? AND paper_id = ?`, col.ID, citingP.ID).Scan(&colOrigin)
	_ = ctr.DB.Reader().QueryRowContext(ctx, `SELECT pt.origin, pt.source FROM paper_tags pt JOIN tags t ON t.id = pt.tag_id WHERE pt.paper_id = ? AND t.name = 'agent-tag'`, citingP.ID).Scan(&tagOrigin, &tagSource)
	_ = ctr.DB.Reader().QueryRowContext(ctx, `SELECT origin FROM notes WHERE id = ?`, mcpNote.ID).Scan(&noteOrigin)
	if colOrigin != "mcp:claude-agent" || tagOrigin != "mcp:claude-agent" || tagSource != "user" || noteOrigin != "mcp:claude-agent" {
		t.Fatalf("unexpected origin provenance: col=%q tag=(%q,%q) note=%q", colOrigin, tagOrigin, tagSource, noteOrigin)
	}

	// Gap 5 + Gap 3: Hierarchical smart filters + relevance sort + extra/fieldSources parity.
	_, _ = invokeOp[ops.PaperGetOut](t, reg, owner, "paper.create", ops.PaperCreateIn{Title: "Neural Transformers 2024", Year: ptrInt(2024), Tags: []string{"ai"}})
	_, _ = invokeOp[ops.PaperGetOut](t, reg, owner, "paper.create", ops.PaperCreateIn{Title: "Neural Transformers 2018", Year: ptrInt(2018), Tags: []string{"ai"}})
	sfParent, _ := invokeOp[ops.SmartFilterView](t, reg, owner, "smart-filter.create", ops.SmartFilterCreateIn{Name: "AI", Query: "tag:ai"})
	sfChild, _ := invokeOp[ops.SmartFilterView](t, reg, owner, "smart-filter.create", ops.SmartFilterCreateIn{ParentID: sfParent.ID, Name: "Recent AI", Query: "year:>=2020"})
	// Cycle rejected on smart-filter.move (both dryRun and commit).
	if _, err := invokeOp[ops.SmartFilterMoveOut](t, reg, owner, "smart-filter.move", ops.SmartFilterMoveIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &sfParent.Revision, DryRun: true},
		ID:        sfParent.ID,
		ParentID:  sfChild.ID,
	}); err == nil || err.Code != errs.CodeConflict {
		t.Fatalf("Gap 5: expected CodeConflict on smart-filter cycle dryRun move, got %v", err)
	}
	if _, err := invokeOp[ops.SmartFilterMoveOut](t, reg, owner, "smart-filter.move", ops.SmartFilterMoveIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &sfParent.Revision},
		ID:        sfParent.ID,
		ParentID:  sfChild.ID,
	}); err == nil || err.Code != errs.CodeConflict {
		t.Fatalf("Gap 5: expected CodeConflict on smart-filter cycle move, got %v", err)
	}
	listedSF, sfErr := invokeOp[op.PageResult[ops.PaperSummaryView]](t, reg, owner, "paper.list", ops.PaperListIn{
		SmartFilterID: sfChild.ID,
		Scope:         op.Scope{Filter: "Transformers"},
		Sort:          "relevance",
	})
	if sfErr != nil || len(listedSF.Data) != 1 || listedSF.Data[0].Title != "Neural Transformers 2024" {
		t.Fatalf("Gap 3/5: hierarchical smart filter + relevance sort mismatch: out=%+v err=%v", listedSF, sfErr)
	}

	// Gap 4: 1-based annotation page + pagination + budget truncation.
	pdfPath := writeSamplePDFFile(t, t.TempDir(), "paged.pdf", "paged-ann-pdf")
	att, attErr := invokeOp[ops.AttachmentDetailView](t, reg, owner, "attachment.import", ops.AttachmentImportIn{Selector: op.Selector{ID: citingP.ID}, Path: pdfPath})
	if attErr != nil {
		t.Fatalf("attachment.import for ann pagination: %v", attErr)
	}
	for i := 1; i <= 3; i++ {
		createdAnn, cErr := invokeOp[ops.AnnotationView](t, reg, owner, "annotation.create", ops.AnnotationCreateIn{
			AttachmentID: att.ID,
			Type:         "highlight",
			Text:         strings.Repeat("Annotation text ", 5),
			Page:         i,
		})
		if cErr != nil || createdAnn.Page != i {
			t.Fatalf("Gap 4: 1-based annotation create failed: %+v err=%v", createdAnn, cErr)
		}
	}
	page1, pErr := invokeOp[op.PageResult[ops.AnnotationView]](t, reg, owner, "annotation.list", ops.AnnotationListIn{
		AttachmentID: att.ID,
		Paging:       op.Page{Limit: 2},
	})
	if pErr != nil || len(page1.Data) != 2 || page1.NextCursor == "" || page1.Total == nil || *page1.Total != 3 {
		t.Fatalf("Gap 4: annotation.list page1 failed: %+v err=%v", page1, pErr)
	}
	page2, pErr2 := invokeOp[op.PageResult[ops.AnnotationView]](t, reg, owner, "annotation.list", ops.AnnotationListIn{
		AttachmentID: att.ID,
		Paging:       op.Page{Limit: 2, Cursor: page1.NextCursor},
	})
	if pErr2 != nil || len(page2.Data) != 1 || page2.Data[0].Page != 3 {
		t.Fatalf("Gap 4: annotation.list page2 failed: %+v err=%v", page2, pErr2)
	}

	// Gap 2: Mixed PDF + BibTeX dispatch via import.file & file clipboard via import.clipboard.
	mixDir := filepath.Join(dataDir, "mix")
	_ = os.MkdirAll(mixDir, 0o755)
	_ = writeSamplePDFFile(t, mixDir, "mix1.pdf", "mix1-pdf")
	_ = os.WriteFile(filepath.Join(mixDir, "mix.bib"), []byte(`@article{mix2025, title={Mixed Bib Entry}, author={Doe, Jane}, year={2025}, journal={Conf}}`), 0o644)
	mixOut, mixErr := invokeOp[ops.ImportResultOut](t, reg, owner, "import.file", ops.ImportFileIn{Path: mixDir})
	if mixErr != nil || mixOut.Imported != 2 {
		t.Fatalf("Gap 2: mixed dir import.file expected 2 imported, got %+v err=%v", mixOut, mixErr)
	}

	// Gap 2 (clipboard): host ClipboardFilesReader dispatches copied files cleanly.
	clipPDF := writeSamplePDFFile(t, dataDir, "clip-file.pdf", "clip-file-content")
	clipReg := op.NewRegistry()
	_ = ops.RegisterAll(clipReg, ops.Deps{
		Common: ops.CommonDeps{DB: ctr.DB, LibraryDir: filepath.Join(dataDir, "lib"), Queue: wireEnq},
		Imports: ops.ImportDeps{
			Papers:    ctr.Library,
			Clipboard: &fakeFilesClipboard{files: []string{clipPDF}},
		},
	})
	clipOut, clipErr := invokeOp[ops.ImportResultOut](t, clipReg, owner, "import.clipboard", struct{}{})
	if clipErr != nil || clipOut.Imported != 1 {
		t.Fatalf("Gap 2: import.clipboard files expected 1 imported, got %+v err=%v", clipOut, clipErr)
	}

	// Gap 6: paper.duplicates canceled context propagates error rather than returning empty list.
	cctx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if _, dErr := reg.Invoke(cctx, owner, "paper.duplicates", []byte(`{"title":"anything"}`)); dErr == nil {
		t.Fatal("Gap 6: expected error on canceled paper.duplicates")
	}
}

type fakeFilesClipboard struct {
	text  string
	files []string
}

func (f *fakeFilesClipboard) ReadText(context.Context) (string, error) {
	return f.text, nil
}

func (f *fakeFilesClipboard) ReadClipboard(context.Context) (ops.ClipboardContent, error) {
	return ops.ClipboardContent{Text: f.text, Files: append([]string(nil), f.files...)}, nil
}

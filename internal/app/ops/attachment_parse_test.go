package ops_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/platform/errs"
)

func TestAttachmentParseQueuesLayoutJobForOnePaper(t *testing.T) {
	var sawPrivate []bool
	parser := ops.LayoutParserInfo{Service: "mineru", Remote: true}
	var parserErr error
	h := newFullHarness(t, harnessOpts{
		LayoutParser: func(_ context.Context, private bool) (ops.LayoutParserInfo, error) {
			sawPrivate = append(sawPrivate, private)
			return parser, parserErr
		},
	})
	owner := localOwnerOnlineCaller()
	ctx := context.Background()

	p, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Scanned"})
	if err != nil {
		t.Fatalf("paper.create: %v", err)
	}
	other, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Other"})
	if err != nil {
		t.Fatalf("paper.create other: %v", err)
	}
	pdf := writeSamplePDFFile(t, t.TempDir(), "scan.pdf", "scanned-pdf")
	att, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: p.ID}, Path: pdf, Role: files.RoleMain, LinkMode: model.LinkManaged,
	})
	if err != nil {
		t.Fatalf("attachment.import: %v", err)
	}
	pdf2 := writeSamplePDFFile(t, t.TempDir(), "other.pdf", "other-pdf")
	if _, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: other.ID}, Path: pdf2, Role: files.RoleMain, LinkMode: model.LinkManaged,
	}); err != nil {
		t.Fatalf("attachment.import other: %v", err)
	}
	count := func(paperID string) int {
		var n int
		if qErr := h.DB.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM river_job rj JOIN sched_jobs sj ON sj.river_job_id = rj.id WHERE rj.kind = ? AND sj.paper_id = ?`,
			model.JobParseLayout, paperID).Scan(&n); qErr != nil {
			t.Fatalf("count layout jobs: %v", qErr)
		}
		return n
	}

	// A dry run reports the service and queues nothing.
	dry, err := invokeOp[ops.AttachmentParseOut](t, h.Reg, owner, "attachment.parse", map[string]any{"id": att.ID, "dryRun": true})
	if err != nil || dry.Service != "mineru" || !dry.Remote || !dry.DryRun || dry.Job != nil {
		t.Fatalf("dry run: out=%+v err=%v", dry, err)
	}
	if count(p.ID) != 0 {
		t.Fatalf("dry run queued a job")
	}

	// A real run queues exactly one parse.layout job for this paper's attachment, and none elsewhere.
	out, err := invokeOp[ops.AttachmentParseOut](t, h.Reg, owner, "attachment.parse", ops.AttachmentParseIn{ID: att.ID})
	if err != nil || out.Job == nil || out.Job.Kind != model.JobParseLayout || out.Job.PaperID != p.ID {
		t.Fatalf("attachment.parse: out=%+v err=%v", out, err)
	}
	if count(p.ID) != 1 || count(other.ID) != 0 {
		t.Fatalf("layout jobs: paper=%d other=%d, want 1 and 0", count(p.ID), count(other.ID))
	}
	// The job carries this attachment and its digest (the args column is an opaque encoding).
	var args []byte
	if qErr := h.DB.Reader().QueryRowContext(ctx, `SELECT args FROM river_job WHERE kind = ?`, model.JobParseLayout).Scan(&args); qErr != nil {
		t.Fatalf("read job args: %v", qErr)
	}
	if !strings.Contains(string(args), att.ID) || !strings.Contains(string(args), att.SHA256) {
		t.Fatalf("job args %q lack attachment %s / sha %s", args, att.ID, att.SHA256)
	}
	for _, private := range sawPrivate {
		if private {
			t.Fatalf("paper is not private but the privacy gate saw private=true")
		}
	}

	// The privacy gate and a missing parser surface as errors and queue nothing.
	parserErr = errs.New(errs.CodePolicyDenied, "not approved")
	if _, e := invokeOp[ops.AttachmentParseOut](t, h.Reg, owner, "attachment.parse", ops.AttachmentParseIn{ID: att.ID}); e == nil || e.Code != errs.CodePolicyDenied {
		t.Fatalf("denied parser: err=%v, want policyDenied", e)
	}
	parserErr = errs.New(errs.CodeUnavailable, "none")
	if _, e := invokeOp[ops.AttachmentParseOut](t, h.Reg, owner, "attachment.parse", ops.AttachmentParseIn{ID: att.ID}); e == nil || e.Code != errs.CodeUnavailable {
		t.Fatalf("no parser: err=%v, want unavailable", e)
	}
	if count(p.ID) != 1 {
		t.Fatalf("a failed attempt queued a job: %d", count(p.ID))
	}

	// A caller without write scope may not queue parses.
	readOnly := owner
	readOnly.Scopes = op.NewScopes(op.ScopeRead)
	if _, e := invokeOp[ops.AttachmentParseOut](t, h.Reg, readOnly, "attachment.parse", ops.AttachmentParseIn{ID: att.ID}); e == nil || e.Code != errs.CodeInsufficientScope {
		t.Fatalf("read-only caller: err=%v, want insufficientScope", e)
	}
}

func TestAttachmentParseHonoursRequestID(t *testing.T) {
	h := newFullHarness(t, harnessOpts{
		LayoutParser: func(context.Context, bool) (ops.LayoutParserInfo, error) {
			return ops.LayoutParserInfo{Service: "mineru", Remote: true}, nil
		},
	})
	owner := localOwnerOnlineCaller()
	ctx := context.Background()
	importPDF := func(title, name string) ops.AttachmentDetailView {
		p, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: title})
		if err != nil {
			t.Fatalf("paper.create: %v", err)
		}
		att, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
			Selector: op.Selector{ID: p.ID}, Path: writeSamplePDFFile(t, t.TempDir(), name, name), Role: files.RoleMain, LinkMode: model.LinkManaged,
		})
		if err != nil {
			t.Fatalf("attachment.import: %v", err)
		}
		return att
	}
	a, b := importPDF("A", "a.pdf"), importPDF("B", "b.pdf")
	count := func() int {
		var n int
		if qErr := h.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = ?`, model.JobParseLayout).Scan(&n); qErr != nil {
			t.Fatalf("count layout jobs: %v", qErr)
		}
		return n
	}

	first, err := invokeOp[ops.AttachmentParseOut](t, h.Reg, owner, "attachment.parse", ops.AttachmentParseIn{WriteOpts: ops.WriteOpts{RequestID: "req-1"}, ID: a.ID})
	if err != nil || first.Job == nil {
		t.Fatalf("first parse: out=%+v err=%v", first, err)
	}
	// The job finishes; a retry with the same requestId must not queue a second parse.
	if _, e := h.DB.Writer().ExecContext(ctx, `UPDATE river_job SET state = 'completed', finalized_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now')`); e != nil {
		t.Fatalf("finish job: %v", e)
	}
	replay, err := invokeOp[ops.AttachmentParseOut](t, h.Reg, owner, "attachment.parse", ops.AttachmentParseIn{WriteOpts: ops.WriteOpts{RequestID: "req-1"}, ID: a.ID})
	if err != nil || replay.Job == nil || replay.Job.ID != first.Job.ID {
		t.Fatalf("replay: out=%+v err=%v, want job %s", replay, err, first.Job.ID)
	}
	if count() != 1 {
		t.Fatalf("replay queued another job: %d layout jobs", count())
	}
	// The same requestId with a different attachment is a conflict and queues nothing.
	if _, e := invokeOp[ops.AttachmentParseOut](t, h.Reg, owner, "attachment.parse", ops.AttachmentParseIn{WriteOpts: ops.WriteOpts{RequestID: "req-1"}, ID: b.ID}); e == nil || e.Code != errs.CodeRequestIDConflict {
		t.Fatalf("different payload: err=%v, want requestIdConflict", e)
	}
	if count() != 1 {
		t.Fatalf("conflict queued a job: %d", count())
	}
}

func TestAttachmentParseScopedToScannedPDFsAndPinsService(t *testing.T) {
	h := newFullHarness(t, harnessOpts{
		LayoutParser: func(context.Context, bool) (ops.LayoutParserInfo, error) {
			return ops.LayoutParserInfo{Service: "paddleocr", Remote: false}, nil
		},
	})
	owner := localOwnerOnlineCaller()
	ctx := context.Background()
	p, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Text layer"})
	if err != nil {
		t.Fatalf("paper.create: %v", err)
	}
	att, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: p.ID}, Path: writeSamplePDFFile(t, t.TempDir(), "t.pdf", "text-layer"), Role: files.RoleMain, LinkMode: model.LinkManaged,
	})
	if err != nil {
		t.Fatalf("attachment.import: %v", err)
	}
	setLayer := func(v int) {
		if _, e := h.DB.Writer().ExecContext(ctx, `UPDATE attachments SET has_text_layer = ? WHERE id = ?`, v, att.ID); e != nil {
			t.Fatalf("set has_text_layer: %v", e)
		}
	}
	count := func() int {
		var n int
		if qErr := h.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = ?`, model.JobParseLayout).Scan(&n); qErr != nil {
			t.Fatalf("count: %v", qErr)
		}
		return n
	}

	// A PDF that already has a text layer is refused (spec §8.3: scanned PDFs only), even as a dry run.
	setLayer(1)
	for _, dry := range []bool{false, true} {
		_, e := invokeOp[ops.AttachmentParseOut](t, h.Reg, owner, "attachment.parse", map[string]any{"id": att.ID, "dryRun": dry})
		if e == nil || e.Code != errs.CodeInvalidArgument {
			t.Fatalf("text-layer PDF (dryRun=%v): err=%v, want invalidArgument", dry, e)
		}
	}
	if count() != 0 {
		t.Fatalf("a refused parse queued a job")
	}

	// A scanned PDF queues a job pinned to the service the op reported.
	setLayer(0)
	out, e := invokeOp[ops.AttachmentParseOut](t, h.Reg, owner, "attachment.parse", ops.AttachmentParseIn{ID: att.ID})
	if e != nil || out.Job == nil || out.Service != "paddleocr" {
		t.Fatalf("scanned PDF: out=%+v err=%v", out, e)
	}
	var args []byte
	if qErr := h.DB.Reader().QueryRowContext(ctx, `SELECT args FROM river_job WHERE kind = ?`, model.JobParseLayout).Scan(&args); qErr != nil {
		t.Fatalf("read job args: %v", qErr)
	}
	if !strings.Contains(string(args), "parser\x97paddleocr") {
		t.Fatalf("job args %q do not carry parser=paddleocr", args)
	}
}

// Relinking a main PDF to different content drops the old parse as current and
// queues a parse job for the new content.
func TestAttachmentRelinkInvalidatesOldParseAndQueuesReparse(t *testing.T) {
	h := newFullHarness(t, harnessOpts{})
	owner := localOwnerOnlineCaller()
	ctx := context.Background()

	p, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Relink"})
	if err != nil {
		t.Fatalf("paper.create: %v", err)
	}
	srcDir := t.TempDir()
	att, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: p.ID}, Path: writeSamplePDFFile(t, srcDir, "a.pdf", "relink-old"), Role: files.RoleMain, LinkMode: model.LinkLinked,
	})
	if err != nil {
		t.Fatalf("attachment.import: %v", err)
	}
	var oldSHA string
	if qErr := h.DB.Reader().QueryRowContext(ctx, `SELECT sha256 FROM attachments WHERE id = ?`, att.ID).Scan(&oldSHA); qErr != nil {
		t.Fatal(qErr)
	}
	if err := h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		doc := &docjson.Document{
			Parser:           "builtin",
			ParserVersion:    "2.0.0",
			ConfigHash:       "c",
			AttachmentSHA256: oldSHA,
			Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}},
			Blocks: []docjson.Block{
				{ID: "p1", Type: docjson.BlockParagraph, Text: "Old relinked PDF text content with enough characters."},
			},
		}
		prep, prepErr := paperdoc.PrepareFromDoc(p.ID, att.ID, oldSHA, doc, 1000)
		if prepErr != nil {
			return prepErr
		}
		_, _, err := paperdoc.UpsertTx(ctx, tx, prep)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	countParse := func() int {
		var n int
		if qErr := h.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job WHERE kind = ?`, model.JobParseBuiltin).Scan(&n); qErr != nil {
			t.Fatal(qErr)
		}
		return n
	}
	before := countParse()

	if _, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.relink", ops.AttachmentRelinkIn{
		ID: att.ID, Path: writeSamplePDFFile(t, srcDir, "b.pdf", "relink-new"),
	}); err != nil {
		t.Fatalf("attachment.relink: %v", err)
	}
	var docCount int
	if qErr := h.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM paper_docs WHERE attachment_id = ?`, att.ID).Scan(&docCount); qErr != nil || docCount != 0 {
		t.Fatalf("old paper_docs row count = %d (err %v), want 0 after relink", docCount, qErr)
	}
	if after := countParse(); after != before+1 {
		t.Fatalf("parse jobs %d -> %d, want one new job", before, after)
	}
}

func TestAttachmentOpsRespectLibraryRootLock(t *testing.T) {
	h := newFullHarness(t, harnessOpts{})
	owner := localOwnerOnlineCaller()

	p, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "RootLock"})
	if err != nil {
		t.Fatalf("paper.create: %v", err)
	}
	srcDir := t.TempDir()

	assertBlockedWhileLocked := func(name string, run func() error) {
		t.Helper()
		unlock := h.DB.LockLibraryRoot()
		done := make(chan error, 1)
		go func() {
			done <- run()
		}()
		select {
		case err := <-done:
			unlock()
			t.Fatalf("%s completed while LockLibraryRoot was held (err=%v)", name, err)
		case <-time.After(40 * time.Millisecond):
		}
		unlock()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s failed after LockLibraryRoot released: %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not complete after LockLibraryRoot released", name)
		}
	}

	var imported ops.AttachmentDetailView
	assertBlockedWhileLocked("attachment.import", func() error {
		var opErr *errs.Error
		imported, opErr = invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
			Selector: op.Selector{ID: p.ID},
			Path:     writeSamplePDFFile(t, srcDir, "a.pdf", "root-lock-a"),
			Role:     files.RoleMain,
			LinkMode: model.LinkLinked,
		})
		if opErr != nil {
			return opErr
		}
		return nil
	})

	assertBlockedWhileLocked("attachment.relink", func() error {
		_, opErr := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.relink", ops.AttachmentRelinkIn{
			ID:   imported.ID,
			Path: writeSamplePDFFile(t, srcDir, "b.pdf", "root-lock-b"),
		})
		if opErr != nil {
			return opErr
		}
		return nil
	})

	assertBlockedWhileLocked("attachment.convert", func() error {
		_, opErr := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.convert", ops.AttachmentConvertIn{
			ID: imported.ID,
		})
		if opErr != nil {
			return opErr
		}
		return nil
	})

	assertBlockedWhileLocked("attachment.rename", func() error {
		_, opErr := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.rename", ops.AttachmentRenameIn{
			ID:       imported.ID,
			Template: "{title}-renamed",
		})
		if opErr != nil {
			return opErr
		}
		return nil
	})
}

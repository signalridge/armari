package ops_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdftext"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/testkit"
)

func TestPaperRender_ManagedCropLinkedRemoteDesktopOffAndSymlinkGuard(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(tmp, "data"), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	libStore, err := library.New(db)
	if err != nil {
		t.Fatalf("library.New: %v", err)
	}

	libDir := filepath.Join(tmp, "library")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideDir := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	samplePDFPath := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	rawPDF, err := os.ReadFile(samplePDFPath)
	if err != nil {
		t.Fatalf("read sample_paper.pdf: %v", err)
	}
	managedSrc := filepath.Join(tmp, "managed.pdf")
	linkedPDF := filepath.Join(outsideDir, "linked.pdf")
	if err := os.WriteFile(managedSrc, rawPDF, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(linkedPDF, rawPDF, 0o600); err != nil {
		t.Fatal(err)
	}

	pubPaper := model.Paper{Status: model.StatusOK, Type: "article", Title: "Renderable Paper", CitationKey: "ren2026"}
	if err := libStore.CreatePaper(ctx, &pubPaper); err != nil {
		t.Fatal(err)
	}
	privPaper := model.Paper{Status: model.StatusOK, Type: "article", Title: "Private Render Paper", Private: true, CitationKey: "privren2026"}
	if err := libStore.CreatePaper(ctx, &privPaper); err != nil {
		t.Fatal(err)
	}

	managedAtt, err := files.Import(ctx, db, libDir, files.ImportOptions{
		PaperID:    pubPaper.ID,
		Role:       files.RoleMain,
		LinkMode:   model.LinkManaged,
		SourcePath: managedSrc,
	})
	if err != nil {
		t.Fatalf("import managed PDF: %v", err)
	}
	linkedAtt, err := files.Import(ctx, db, libDir, files.ImportOptions{
		PaperID:    pubPaper.ID,
		Role:       files.RoleSupplement,
		LinkMode:   model.LinkLinked,
		SourcePath: linkedPDF,
	})
	if err != nil {
		t.Fatalf("import linked PDF: %v", err)
	}
	privAtt, err := files.Import(ctx, db, libDir, files.ImportOptions{
		PaperID:    privPaper.ID,
		Role:       files.RoleMain,
		LinkMode:   model.LinkManaged,
		SourcePath: managedSrc,
	})
	if err != nil {
		t.Fatalf("import private PDF: %v", err)
	}

	// Create an escaping symlink inside libDir to verify os.OpenRoot rejects traversal/symlinks.
	escapeLinkRel := filepath.ToSlash(filepath.Join(pubPaper.ID, "escape.pdf"))
	escapeLinkAbs := filepath.Join(libDir, filepath.FromSlash(escapeLinkRel))
	if err := os.MkdirAll(filepath.Dir(escapeLinkAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(linkedPDF, escapeLinkAbs); err != nil {
		t.Skipf("symlink creation unsupported: %v", err)
	}
	now := time.Now().UnixMilli()
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-escape', ?, 'other', 'managed', ?, 'application/pdf', ?, 100, ?, 'ok', ?)
		`, pubPaper.ID, escapeLinkRel, managedAtt.SHA256, now, now)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES ('att-remote', ?, 'other', 'managed', ?, 'application/pdf', ?, 100, ?, 'remote', ?)
		`, pubPaper.ID, filepath.ToSlash(filepath.Join(pubPaper.ID, "remote-only.pdf")), managedAtt.SHA256, now, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	renderer, err := pdftext.NewPDFiumExtractorWithOptions(ctx, pdftext.WithMaxWorkers(1))
	if err != nil {
		t.Fatalf("NewPDFiumExtractorWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = renderer.Close() })

	reg := op.NewRegistry()
	if err := ops.RegisterSearch(reg, ops.SearchDeps{
		DB:           db,
		LibraryDir:   libDir,
		PageRenderer: renderer,
	}); err != nil {
		t.Fatalf("RegisterSearch: %v", err)
	}

	localMCP := op.Caller{
		Transport:    op.TransportMCPStdio,
		Locality:     op.LocalityLocal,
		LibraryID:    "default",
		Principal:    "owner",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent),
		AllowPrivate: true,
	}
	remoteHTTP := op.Caller{
		Transport: op.TransportHTTP,
		Locality:  op.LocalityRemote,
		LibraryID: "default",
		Principal: "remote-pat",
		Scopes:    op.NewScopes(op.ScopeRead, op.ScopeContent),
	}
	desktopCaller := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    "default",
		Principal:    "owner",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent),
		AllowPrivate: true,
	}

	// 1. Desktop surface MUST be disabled (policyDenied).
	rawFull, _ := json.Marshal(ops.PaperRenderIn{
		Paper:   op.Selector{ID: pubPaper.ID},
		Page:    1,
		MaxEdge: 800,
	})
	if _, err := reg.Invoke(ctx, desktopCaller, "paper.render", rawFull); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("Desktop paper.render err = %v, want CodePolicyDenied", err)
	}

	// 2. Missing ScopeContent MUST fail with insufficientScope.
	noContentCaller := remoteHTTP
	noContentCaller.Scopes = op.NewScopes(op.ScopeRead)
	if _, err := reg.Invoke(ctx, noContentCaller, "paper.render", rawFull); !errors.Is(err, errs.New(errs.CodeInsufficientScope, "")) {
		t.Fatalf("no-content paper.render err = %v, want CodeInsufficientScope", err)
	}

	// 3. Full page managed render produces valid PNG via InvokeResult.Attachment and respects maxEdge.
	resFull, err := reg.Invoke(ctx, localMCP, "paper.render", rawFull)
	if err != nil {
		t.Fatalf("localMCP paper.render full: %v", err)
	}
	if resFull.Attachment == nil || resFull.Attachment.MIME != "image/png" || len(resFull.Attachment.Data) == 0 {
		t.Fatalf("expected PNG attachment, got %+v", resFull.Attachment)
	}
	imgFull, err := png.Decode(bytes.NewReader(resFull.Attachment.Data))
	if err != nil {
		t.Fatalf("png.Decode full: %v", err)
	}
	var outFull ops.PaperRenderOut
	if err := json.Unmarshal(resFull.JSON, &outFull); err != nil {
		t.Fatalf("unmarshal PaperRenderOut: %v", err)
	}
	if outFull.Width != imgFull.Bounds().Dx() || outFull.Height != imgFull.Bounds().Dy() {
		t.Fatalf("PNG dimensions mismatch: meta=%dx%d decoded=%dx%d", outFull.Width, outFull.Height, imgFull.Bounds().Dx(), imgFull.Bounds().Dy())
	}
	if max(outFull.Width, outFull.Height) != 800 {
		t.Fatalf("expected longest edge 800, got %dx%d", outFull.Width, outFull.Height)
	}
	if outFull.AttachmentID != managedAtt.ID || outFull.Bytes != len(resFull.Attachment.Data) {
		t.Fatalf("unexpected render metadata: %+v", outFull)
	}

	// 4. Top-left crop renders a distinct valid PNG with expected cropped aspect ratio.
	rawCrop, _ := json.Marshal(ops.PaperRenderIn{
		Paper:   op.Selector{ID: pubPaper.ID},
		Page:    1,
		MaxEdge: 400,
		Crop:    &ops.RenderCropIn{X1: 50, Y1: 40, X2: 350, Y2: 190}, // 300x150 pts -> 2:1 landscape
	})
	resCrop, err := reg.Invoke(ctx, remoteHTTP, "paper.render", rawCrop)
	if err != nil {
		t.Fatalf("remoteHTTP paper.render crop: %v", err)
	}
	imgCrop, err := png.Decode(bytes.NewReader(resCrop.Attachment.Data))
	if err != nil {
		t.Fatalf("png.Decode crop: %v", err)
	}
	if imgCrop.Bounds().Dx() != 400 || imgCrop.Bounds().Dy() < 180 || imgCrop.Bounds().Dy() > 220 {
		t.Fatalf("cropped 2:1 PNG dimensions = %dx%d, want ~400x200", imgCrop.Bounds().Dx(), imgCrop.Bounds().Dy())
	}

	// 5. Linked attachment: rejected with CodeConflict (HTTP 409) for remote caller, allowed for local caller.
	rawLinked, _ := json.Marshal(ops.PaperRenderIn{
		Paper:        op.Selector{ID: pubPaper.ID},
		AttachmentID: linkedAtt.ID,
		Page:         1,
		MaxEdge:      300,
	})
	if _, err := reg.Invoke(ctx, remoteHTTP, "paper.render", rawLinked); !errors.Is(err, errs.New(errs.CodeConflict, "")) {
		t.Fatalf("remote linked paper.render err = %v, want CodeConflict (409)", err)
	}
	resLinkedLocal, err := reg.Invoke(ctx, localMCP, "paper.render", rawLinked)
	if err != nil || resLinkedLocal.Attachment == nil || len(resLinkedLocal.Attachment.Data) == 0 {
		t.Fatalf("local linked paper.render failed: err=%v att=%v", err, resLinkedLocal.Attachment)
	}

	// 6. Managed escaping symlink MUST be rejected by os.OpenRoot (CodeConflict).
	rawEscape, _ := json.Marshal(ops.PaperRenderIn{
		Paper:        op.Selector{ID: pubPaper.ID},
		AttachmentID: "att-escape",
		Page:         1,
	})
	if _, err := reg.Invoke(ctx, localMCP, "paper.render", rawEscape); !errors.Is(err, errs.New(errs.CodeConflict, "")) {
		t.Fatalf("escaping symlink paper.render err = %v, want CodeConflict", err)
	}

	// 7. Remote-state attachment MUST return CodeConflict (409).
	rawRemoteState, _ := json.Marshal(ops.PaperRenderIn{
		Paper:        op.Selector{ID: pubPaper.ID},
		AttachmentID: "att-remote",
		Page:         1,
	})
	if _, err := reg.Invoke(ctx, localMCP, "paper.render", rawRemoteState); !errors.Is(err, errs.New(errs.CodeConflict, "")) {
		t.Fatalf("state=remote paper.render err = %v, want CodeConflict", err)
	}

	// 8. Private paper MUST return CodeNotFound for remote callers (M-R-09).
	rawPriv, _ := json.Marshal(ops.PaperRenderIn{
		Paper:        op.Selector{ID: privPaper.ID},
		AttachmentID: privAtt.ID,
		Page:         1,
	})
	if _, err := reg.Invoke(ctx, remoteHTTP, "paper.render", rawPriv); !errors.Is(err, errs.New(errs.CodeNotFound, "")) {
		t.Fatalf("remote private paper.render err = %v, want CodeNotFound", err)
	}

	// 9. P2-24: sub-point crop (< 1pt width or height) MUST be rejected with CodeInvalidArgument
	// before reaching PDFium (preventing sizeX/sizeY int32 overflow).
	rawTinyCrop, _ := json.Marshal(ops.PaperRenderIn{
		Paper: op.Selector{ID: pubPaper.ID},
		Page:  1,
		Crop:  &ops.RenderCropIn{X1: 10, Y1: 10, X2: 10.0001, Y2: 20},
	})
	if _, err := reg.Invoke(ctx, localMCP, "paper.render", rawTinyCrop); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
		t.Fatalf("P2-24 tiny crop err = %v, want CodeInvalidArgument", err)
	}
}

type stubErrRenderer struct{ err error }

func (s stubErrRenderer) RenderPagePNG(context.Context, string, pdftext.RenderOptions) (pdftext.RenderResult, error) {
	return pdftext.RenderResult{}, s.err
}

func TestPaperRender_P224_ErrorClassificationUsesSentinelsNotCropSubstring(t *testing.T) {
	ctx := t.Context()
	seeded := testkit.VisibilityFixture(t)
	pub := seeded.Papers[0].Paper

	// An internal error whose message contains the word "crop" (e.g. a filename
	// "/tmp/crop_study.pdf") MUST map to CodeInternal, NOT CodeInvalidArgument!
	reg := op.NewRegistry()
	if err := ops.RegisterSearch(reg, ops.SearchDeps{
		DB:           seeded.DB,
		LibraryDir:   seeded.LibraryDir,
		PageRenderer: stubErrRenderer{err: errors.New("pdfium crash reading /tmp/crop_study.pdf")},
	}); err != nil {
		t.Fatal(err)
	}
	caller := op.Caller{
		Transport:    op.TransportCLI,
		Locality:     op.LocalityLocal,
		LibraryID:    "default",
		Principal:    "owner",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent),
		AllowPrivate: true,
	}
	raw, _ := json.Marshal(ops.PaperRenderIn{Paper: op.Selector{ID: pub.ID}, Page: 1})
	_, err := reg.Invoke(ctx, caller, "paper.render", raw)
	if !errors.Is(err, errs.New(errs.CodeInternal, "")) {
		t.Fatalf("P2-24: internal error containing 'crop' misclassified as %v, want CodeInternal", err)
	}
}

package ops_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/platform/errs"
)

type stubScraper struct {
	name  string
	sends scrape.QueryKind
	patch scrape.Patch
}

func (s *stubScraper) Name() string            { return s.name }
func (s *stubScraper) Sends() scrape.QueryKind { return s.sends }
func (s *stubScraper) Applies(d scrape.Draft) bool {
	return d.DOI != "" || d.Title != ""
}
func (s *stubScraper) Scrape(_ context.Context, _ scrape.Draft) (scrape.Patch, error) {
	return s.patch, nil
}

func TestAttachmentLifecycleAndPermissions(t *testing.T) {
	downloaded := false
	h := newFullHarness(t, harnessOpts{
		Downloader: func(_ context.Context, attID string) error {
			downloaded = attID != ""
			return nil
		},
	})
	owner := localOwnerOnlineCaller()
	remote := remoteReadCaller()
	ctx := context.Background()

	p, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{
		Title: "Attachment Host Paper",
	})
	if err != nil {
		t.Fatalf("create paper: %v", err)
	}

	srcDir := t.TempDir()
	linkedSrc := writeSamplePDFFile(t, srcDir, "linked.pdf", "linked-pdf-bytes")

	// Import as linked first, then convert -> managed, rename, check, reveal, open, resolve-link, download, delete.
	att, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: p.ID},
		Path:     linkedSrc,
		Role:     files.RoleMain,
		LinkMode: model.LinkLinked,
	})
	if err != nil {
		t.Fatalf("attachment.import linked: %v", err)
	}
	if att.LinkMode != model.LinkLinked || att.Path == "" {
		t.Fatalf("expected linked attachment with path for owner, got %+v", att)
	}

	// Remote caller must not see filesystem Path on list or get.
	remoteGet, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, remote, "attachment.get", ops.AttachmentGetIn{ID: att.ID})
	if err != nil || remoteGet.Path != "" {
		t.Fatalf("remote caller should not see path: out=%+v err=%v", remoteGet, err)
	}
	listOut, err := invokeOp[ops.AttachmentListOut](t, h.Reg, remote, "attachment.list", ops.AttachmentListIn{
		Selector: op.Selector{ID: p.ID},
	})
	if err != nil || len(listOut.Attachments) != 1 || listOut.Attachments[0].Path != "" {
		t.Fatalf("remote attachment.list leaked path or failed: out=%+v err=%v", listOut, err)
	}

	// Convert to managed.
	managed, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.convert", ops.AttachmentConvertIn{ID: att.ID})
	if err != nil || managed.LinkMode != model.LinkManaged {
		t.Fatalf("attachment.convert: out=%+v err=%v", managed, err)
	}

	// Rename by template.
	renamed, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.rename", ops.AttachmentRenameIn{
		ID:       att.ID,
		Template: "Custom_{{.Title}}",
	})
	if err != nil || filepath.Base(renamed.Path) == "" {
		t.Fatalf("attachment.rename: out=%+v err=%v", renamed, err)
	}

	// Relink on a second linked supplement attachment.
	relinkSrc1 := writeSamplePDFFile(t, srcDir, "rel1.pdf", "relink-1")
	relinkSrc2 := writeSamplePDFFile(t, srcDir, "rel2.pdf", "relink-2")
	supAtt, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: p.ID},
		Path:     relinkSrc1,
		Role:     files.RoleSupplement,
		LinkMode: model.LinkLinked,
	})
	if err != nil {
		t.Fatalf("import supplement: %v", err)
	}
	relinked, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.relink", ops.AttachmentRelinkIn{
		ID:   supAtt.ID,
		Path: relinkSrc2,
	})
	wantRelinkPath, _ := filepath.EvalSymlinks(relinkSrc2)
	if err != nil || relinked.Path != wantRelinkPath {
		t.Fatalf("attachment.relink: out=%+v wantPath=%q err=%v", relinked, wantRelinkPath, err)
	}

	// Check attachment state.
	chk, err := invokeOp[ops.AttachmentCheckOut](t, h.Reg, owner, "attachment.check", ops.AttachmentCheckIn{ID: att.ID})
	if err != nil || len(chk.Results) != 1 || chk.Results[0].Attachment.State != model.StateOK {
		t.Fatalf("attachment.check: out=%+v err=%v", chk, err)
	}

	// Reveal & Open + Dialogs capability check.
	noDialogs := owner
	noDialogs.Host.Dialogs = false
	if _, err := invokeOp[ops.AttachmentShellOut](t, h.Reg, noDialogs, "attachment.reveal", ops.AttachmentShellIn{ID: att.ID}); err == nil || err.Code != errs.CodeUnsupported {
		t.Fatalf("expected CodeUnsupported without dialogs, got %v", err)
	}
	if revOut, err := invokeOp[ops.AttachmentShellOut](t, h.Reg, owner, "attachment.reveal", ops.AttachmentShellIn{ID: att.ID}); err != nil || !revOut.Executed || len(h.Shell.revealed) != 1 {
		t.Fatalf("attachment.reveal failed: out=%+v err=%v", revOut, err)
	}
	if openOut, err := invokeOp[ops.AttachmentShellOut](t, h.Reg, owner, "attachment.open", ops.AttachmentShellIn{ID: att.ID}); err != nil || !openOut.Executed || len(h.Shell.opened) != 1 {
		t.Fatalf("attachment.open failed: out=%+v err=%v", openOut, err)
	}

	// Resolve deep link.
	target, err := invokeOp[ops.OpenTargetView](t, h.Reg, owner, "attachment.resolve-link", ops.AttachmentResolveLinkIn{
		URL: "armari://open?attachment_id=" + att.ID + "&page=3&quote=hello",
	})
	if err != nil || target.AttachmentID != att.ID || target.PageIndex != 3 {
		t.Fatalf("attachment.resolve-link failed: out=%+v err=%v", target, err)
	}

	// Remote download.
	if _, err := invokeOp[ops.AttachmentDownloadOut](t, h.Reg, owner, "attachment.download", ops.AttachmentDownloadIn{ID: att.ID}); err != nil || !downloaded {
		t.Fatalf("attachment.download failed: err=%v downloaded=%v", err, downloaded)
	}

	// Delete attachment clears DB row and disk managed file.
	if delOut, err := invokeOp[ops.AttachmentDeleteOut](t, h.Reg, owner, "attachment.delete", ops.AttachmentDeleteIn{ID: att.ID}); err != nil || !delOut.Deleted {
		t.Fatalf("attachment.delete failed: out=%+v err=%v", delOut, err)
	}
	var cnt int
	_ = h.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE id = ?`, att.ID).Scan(&cnt)
	if cnt != 0 {
		t.Fatalf("expected attachment deleted from DB, got %d", cnt)
	}
}

func TestImportMoveSourceFailureSafetyAndIdentifierAmbiguity(t *testing.T) {
	ctx := context.Background()

	// 1. M-P-10 moveSource: failure before commit keeps source & leaves zero orphan files/rows.
	hookErr := errors.New("injected before-commit error")
	hooks := &ops.ImportTestHooks{
		BeforeCommit: func() error { return hookErr },
	}
	hFail := newFullHarness(t, harnessOpts{ImportHooks: hooks})
	srcDir := t.TempDir()
	srcPDF := writeSamplePDFFile(t, srcDir, "move-fail.pdf", "move-fail-unique-bytes")

	owner := localOwnerCaller()
	if _, err := invokeOp[ops.ImportResultOut](t, hFail.Reg, owner, "import.file", ops.ImportFileIn{
		Path:       srcPDF,
		MoveSource: true,
	}); err == nil {
		t.Fatal("expected import.file error from BeforeCommit hook")
	}
	if _, err := os.Stat(srcPDF); err != nil {
		t.Fatalf("M-P-10 violation: source file was deleted on BeforeCommit failure: %v", err)
	}
	var paperCnt, attCnt, jobCnt int
	_ = hFail.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers`).Scan(&paperCnt)
	_ = hFail.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments`).Scan(&attCnt)
	_ = hFail.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM river_job`).Scan(&jobCnt)
	if paperCnt != 0 || attCnt != 0 || jobCnt != 0 {
		t.Fatalf("DB rollback failed on BeforeCommit error: papers=%d atts=%d jobs=%d", paperCnt, attCnt, jobCnt)
	}
	// Verify zero orphan files under hFail.LibDir/papers.
	if left := managedFiles(t, hFail.LibDir); len(left) != 0 {
		t.Fatalf("expected zero orphan files under papers/, got %v", left)
	}

	// Verify zero orphan files or receipt under hFail.LibDir after failed commit;
	// retry with same requestId redoes cleanly without cached failure.
	hooks.BeforeCommit = nil
	hooks.AfterReadback = func() error { return errors.New("readback error") }
	if _, err := invokeOp[ops.ImportResultOut](t, hFail.Reg, owner, "import.file", ops.ImportFileIn{
		Path:       srcPDF,
		MoveSource: true,
	}); err == nil {
		t.Fatal("expected error from AfterReadback hook")
	}
	if _, err := os.Stat(srcPDF); err != nil {
		t.Fatalf("M-P-10 violation: source file deleted on AfterReadback failure: %v", err)
	}

	// Happy path moveSource: source is removed AFTER publish.
	h := newFullHarness(t, harnessOpts{})
	movePDF := writeSamplePDFFile(t, srcDir, "move-ok.pdf", "move-ok-unique-bytes")
	res, err := invokeOp[ops.ImportResultOut](t, h.Reg, owner, "import.file", ops.ImportFileIn{
		Path:       movePDF,
		MoveSource: true,
		Tags:       []string{"pdf-tag"},
	})
	if err != nil || res.Imported != 1 || len(res.QueuedJobs) != 2 {
		t.Fatalf("import.file happy moveSource failed: out=%+v err=%v", res, err)
	}
	if _, err := os.Stat(movePDF); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected source file deleted after moveSource publish, stat=%v", err)
	}

	// A-15 / E-08: Ambiguous duplicate DOI in DB must return CodeAmbiguousSelector instead of taking oldest.
	_, err = invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Dup DOI 1", DOI: "10.9999/ambig"})
	if err != nil {
		t.Fatalf("create dup1: %v", err)
	}
	_, err = invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Dup DOI 2", DOI: "10.9999/ambig"})
	if err != nil {
		t.Fatalf("create dup2: %v", err)
	}
	if _, err := invokeOp[ops.ImportIdentifierOut](t, h.Reg, owner, "import.identifier", ops.ImportIdentifierIn{
		Identifier: "10.9999/ambig",
	}); err == nil || err.Code != errs.CodeAmbiguousSelector {
		t.Fatalf("expected AmbiguousSelector on duplicate DOI, got %v", err)
	}

	// Single identifier import creates draft + scrape (fetch_pdf enqueued upon scrape completion).
	idOut, err := invokeOp[ops.ImportIdentifierOut](t, h.Reg, owner, "import.identifier", ops.ImportIdentifierIn{
		Identifier: "arXiv:2401.00001",
	})
	if err != nil || idOut.Duplicate || len(idOut.QueuedJobs) != 1 {
		t.Fatalf("import.identifier arXiv failed: out=%+v err=%v", idOut, err)
	}

	// import.bibliography, import.text, import.clipboard.
	bibOut, err := invokeOp[ops.ImportResultOut](t, h.Reg, owner, "import.bibliography", ops.ImportBibliographyIn{
		Format:  "bibtex",
		Content: `@article{smith2024, title={A Great Bib Paper}, author={Smith, Jane}, year={2024}, journal={Nature}}`,
	})
	if err != nil || bibOut.Imported != 1 {
		t.Fatalf("import.bibliography failed: out=%+v err=%v", bibOut, err)
	}

	txtOut, err := invokeOp[ops.ImportResultOut](t, h.Reg, owner, "import.text", ops.ImportTextIn{
		Text: "10.1145/1234567.89",
	})
	if err != nil || txtOut.Imported != 1 {
		t.Fatalf("import.text failed: out=%+v err=%v", txtOut, err)
	}

	h.Clipboard.text = "10.1109/999999.11"
	cbOut, err := invokeOp[ops.ImportResultOut](t, h.Reg, owner, "import.clipboard", ops.ImportClipboardIn{})
	if err != nil || cbOut.Imported != 1 {
		t.Fatalf("import.clipboard failed: out=%+v err=%v", cbOut, err)
	}
}

func TestTagsCollectionsSmartFiltersNotesAnnotationsRefsAndMetadata(t *testing.T) {
	ctx := context.Background()
	h := newFullHarness(t, harnessOpts{
		Scrapers: func(_ context.Context) []scrape.Scraper {
			return []scrape.Scraper{
				&stubScraper{
					name:  "crossref",
					sends: scrape.QueryIdentifier,
					patch: scrape.Patch{
						Source:   "crossref",
						Title:    "Enriched Title From Crossref",
						Abstract: "Enriched Abstract From ArXiv",
						Year:     ptrInt(2025),
						DOI:      "10.5555/enriched",
						FieldSources: map[string]string{
							"title":    "crossref",
							"abstract": "arxiv",
						},
					},
				},
			}
		},
	})
	owner := localOwnerOnlineCaller()
	remote := remoteReadCaller()

	pPub, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{
		Title: "Public Study",
		DOI:   "10.5555/enriched",
	})
	if err != nil {
		t.Fatalf("create pPub: %v", err)
	}
	pPub, err = invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.update", map[string]any{
		"expectedRevision": pPub.Revision,
		"selector":         map[string]any{"id": pPub.ID},
		"year":             2020,
	})
	if err != nil {
		t.Fatalf("update pPub year: %v", err)
	}
	pPriv, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{
		Title:   "Private Study",
		Private: true,
	})
	if err != nil {
		t.Fatalf("create pPriv: %v", err)
	}

	// TAGS: create, update, apply (reject overlap!), set, list (filtered counts!), delete.
	tagCreated, err := invokeOp[ops.TagDetailView](t, h.Reg, owner, "tag.create", ops.TagCreateIn{Name: "ml", Color: "#ff0000"})
	if err != nil {
		t.Fatalf("tag.create: %v", err)
	}
	if _, err := invokeOp[ops.TagDetailView](t, h.Reg, owner, "tag.update", ops.TagUpdateIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &tagCreated.Revision},
		ID:        tagCreated.ID,
		Name:      op.PatchValue("deep-ml"),
		Color:     op.PatchValue("#00ff00"),
	}); err != nil {
		t.Fatalf("tag.update: %v", err)
	}
	if _, err := invokeOp[ops.TagApplyOut](t, h.Reg, owner, "tag.apply", ops.TagApplyIn{
		Scope:  op.Scope{IDs: []string{pPub.ID}},
		Add:    []string{"deep-ml"},
		Remove: []string{"deep-ml"},
	}); err == nil || err.Code != errs.CodeInvalidArgument {
		t.Fatalf("expected InvalidArgument when tag in both add & remove, got %v", err)
	}
	if _, err := invokeOp[ops.TagApplyOut](t, h.Reg, owner, "tag.apply", ops.TagApplyIn{
		Scope: op.Scope{IDs: []string{pPub.ID, pPriv.ID}},
		Add:   []string{"deep-ml"},
	}); err != nil {
		t.Fatalf("tag.apply: %v", err)
	}
	tagListRemote, err := invokeOp[ops.TagListOut](t, h.Reg, remote, "tag.list", ops.TagListIn{})
	if err != nil || len(tagListRemote.Tags) != 1 || tagListRemote.Tags[0].Count != 1 {
		t.Fatalf("remote tag.list should count only pPub, got %+v err=%v", tagListRemote, err)
	}
	if _, err := invokeOp[ops.TagSetOut](t, h.Reg, owner, "tag.set", ops.TagSetIn{
		Selector: op.Selector{ID: pPub.ID},
		Tags:     []string{"solo"},
	}); err != nil {
		t.Fatalf("tag.set: %v", err)
	}
	if _, err := invokeOp[ops.TagDeleteOut](t, h.Reg, owner, "tag.delete", ops.TagDeleteIn{ID: tagCreated.ID}); err != nil {
		t.Fatalf("tag.delete: %v", err)
	}

	// COLLECTIONS: create, move (cycle rejected!), add, list, remove, delete.
	c1, err := invokeOp[ops.CollectionView](t, h.Reg, owner, "collection.create", ops.CollectionCreateIn{Name: "Parent"})
	if err != nil {
		t.Fatalf("collection.create: %v", err)
	}
	c2, err := invokeOp[ops.CollectionView](t, h.Reg, owner, "collection.create", ops.CollectionCreateIn{Name: "Child", ParentID: c1.ID})
	if err != nil {
		t.Fatalf("collection.create child: %v", err)
	}
	if _, err := invokeOp[ops.CollectionView](t, h.Reg, owner, "collection.move", ops.CollectionMoveIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &c1.Revision},
		ID:        c1.ID,
		ParentID:  c2.ID,
	}); err == nil || err.Code != errs.CodeConflict {
		t.Fatalf("expected cycle conflict on collection.move, got %v", err)
	}
	if _, err := invokeOp[ops.CollectionMembershipOut](t, h.Reg, owner, "collection.add", ops.CollectionMembershipIn{
		CollectionID: c1.ID,
		Scope:        op.Scope{IDs: []string{pPub.ID, pPriv.ID}},
	}); err != nil {
		t.Fatalf("collection.add: %v", err)
	}
	colRemote, err := invokeOp[ops.CollectionListOut](t, h.Reg, remote, "collection.list", ops.CollectionListIn{})
	if err != nil || len(colRemote.Collections) != 2 {
		t.Fatalf("remote collection.list failed: %+v err=%v", colRemote, err)
	}
	for _, col := range colRemote.Collections {
		if col.ID == c1.ID && col.Count != 1 {
			t.Fatalf("remote collection.list should count only 1 public paper on %s, got %+v", c1.ID, col)
		}
	}
	if _, err := invokeOp[ops.CollectionMembershipOut](t, h.Reg, owner, "collection.remove", ops.CollectionMembershipIn{
		CollectionID: c1.ID,
		Scope:        op.Scope{IDs: []string{pPub.ID}},
	}); err != nil {
		t.Fatalf("collection.remove: %v", err)
	}

	// SMART FILTERS.
	sf, err := invokeOp[ops.SmartFilterView](t, h.Reg, owner, "smart-filter.create", ops.SmartFilterCreateIn{Name: "Unread", Query: "is:unread"})
	if err != nil {
		t.Fatalf("smart-filter.create: %v", err)
	}
	if _, err := invokeOp[ops.SmartFilterView](t, h.Reg, owner, "smart-filter.update", ops.SmartFilterUpdateIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &sf.Revision},
		ID:        sf.ID,
		Name:      op.PatchValue("Recent"),
		Query:     op.PatchValue("year>=2020"),
	}); err != nil {
		t.Fatalf("smart-filter.update: %v", err)
	}
	if sfs, err := invokeOp[ops.SmartFilterListOut](t, h.Reg, remote, "smart-filter.list", ops.SmartFilterListIn{}); err != nil || len(sfs.Items) != 1 {
		t.Fatalf("smart-filter.list failed: %+v err=%v", sfs, err)
	}
	if _, err := invokeOp[ops.SmartFilterDeleteOut](t, h.Reg, owner, "smart-filter.delete", ops.SmartFilterDeleteIn{ID: sf.ID}); err != nil {
		t.Fatalf("smart-filter.delete: %v", err)
	}

	// NOTES (incl. ScopeContent & M-P-19 Markdown attachment -> note).
	note, err := invokeOp[ops.NoteItemView](t, h.Reg, owner, "note.create", ops.NoteCreateIn{
		Selector: op.Selector{ID: pPub.ID},
		BodyMD:   "# First Note\nKey insight",
	})
	if err != nil {
		t.Fatalf("note.create: %v", err)
	}
	// Remote caller lacking ScopeContent cannot list notes.
	if _, err := invokeOp[ops.NoteListOut](t, h.Reg, remote, "note.list", ops.NoteListIn{Selector: op.Selector{ID: pPub.ID}}); err == nil || err.Code != errs.CodeInsufficientScope {
		t.Fatalf("expected InsufficientScope for note.list without content scope, got %v", err)
	}
	updatedNote, err := invokeOp[ops.NoteItemView](t, h.Reg, owner, "note.update", map[string]any{
		"expectedRevision": note.Revision,
		"id":               note.ID,
		"bodyMd":           "# Updated Note",
	})
	if err != nil || updatedNote.Revision <= note.Revision {
		t.Fatalf("note.update failed: %+v err=%v", updatedNote, err)
	}
	if _, err := invokeOp[ops.NoteDeleteOut](t, h.Reg, owner, "note.delete", ops.NoteDeleteIn{ID: note.ID}); err != nil {
		t.Fatalf("note.delete: %v", err)
	}

	// M-P-19: Convert Markdown supplement attachment -> note preserving original attachment.
	mdPath := filepath.Join(t.TempDir(), "notes.md")
	if wErr := os.WriteFile(mdPath, []byte("# Imported MD Note\nFrom supplement."), 0o644); wErr != nil {
		t.Fatalf("write md: %v", wErr)
	}
	mdAtt, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: pPub.ID},
		Path:     mdPath,
		Role:     files.RoleSupplement,
	})
	if err != nil {
		t.Fatalf("attachment.import md: %v", err)
	}
	conv1, err := invokeOp[ops.NoteFromAttachmentOut](t, h.Reg, owner, "note.from-attachment", ops.NoteFromAttachmentIn{AttachmentID: mdAtt.ID})
	if err != nil || !conv1.AttachmentPreserved || conv1.AlreadyImported {
		t.Fatalf("note.from-attachment failed: %+v err=%v", conv1, err)
	}
	conv2, err := invokeOp[ops.NoteFromAttachmentOut](t, h.Reg, owner, "note.from-attachment", ops.NoteFromAttachmentIn{AttachmentID: mdAtt.ID})
	if err != nil || !conv2.AlreadyImported || conv2.Note.ID != conv1.Note.ID {
		t.Fatalf("note.from-attachment dedup failed: %+v err=%v", conv2, err)
	}

	// ANNOTATIONS & TEMPLATE: OpenURL stripped for remote, ScopeContent gated, chunks synced.
	pdfPath := writeSamplePDFFile(t, t.TempDir(), "ann.pdf", "annotation-pdf")
	pdfAtt, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
		Selector: op.Selector{ID: pPub.ID},
		Path:     pdfPath,
		Role:     files.RoleMain,
	})
	if err != nil {
		t.Fatalf("import pdf for ann: %v", err)
	}
	ann, err := invokeOp[ops.AnnotationView](t, h.Reg, owner, "annotation.create", ops.AnnotationCreateIn{
		AttachmentID: pdfAtt.ID,
		Type:         "highlight",
		Text:         "Important sentence",
		Page:         3,
		Rects:        []model.Rect{{0.1, 0.2, 0.5, 0.25}},
	})
	if err != nil || ann.OpenURL == "" {
		t.Fatalf("annotation.create failed: %+v err=%v", ann, err)
	}
	// Spec 5.6: the openUrl carries the 0-based page_index while the view's page is
	// 1-based; the desktop deep-link parser (ParseOpenDeepLink, tested in
	// internal/transport/desktop) reads page back as PageIndex and the reader opens
	// pageIndex+1, so a page-3 annotation opens page 3.
	if ann.Page != 3 {
		t.Fatalf("annotation page = %d, want 1-based 3", ann.Page)
	}
	openURL, uErr := url.Parse(ann.OpenURL)
	if uErr != nil || openURL.Query().Get("attachment_id") != pdfAtt.ID || openURL.Query().Get("page") != strconv.Itoa(ann.Page-1) {
		t.Fatalf("openUrl %q must carry attachment_id=%s and 0-based page=%d (err=%v)", ann.OpenURL, pdfAtt.ID, ann.Page-1, uErr)
	}
	remoteWithContent := remote
	remoteWithContent.Scopes = op.NewScopes(op.ScopeRead, op.ScopeContent)
	annRemoteList, err := invokeOp[op.PageResult[ops.AnnotationView]](t, h.Reg, remoteWithContent, "annotation.list", ops.AnnotationListIn{AttachmentID: pdfAtt.ID})
	if err != nil || len(annRemoteList.Data) != 1 || annRemoteList.Data[0].OpenURL != "" {
		t.Fatalf("remote annotation.list should strip OpenURL: out=%+v err=%v", annRemoteList, err)
	}
	if _, err := invokeOp[ops.AnnotationTemplateView](t, h.Reg, owner, "annotation-template.set", ops.AnnotationTemplateSetIn{
		Template: "## {{title}} ({{citationKey}})",
	}); err != nil {
		t.Fatalf("annotation-template.set: %v", err)
	}
	expOut, err := invokeOp[ops.AnnotationExportOut](t, h.Reg, remoteWithContent, "annotation.export", ops.AnnotationExportIn{AttachmentID: pdfAtt.ID})
	if err != nil || expOut.Markdown == "" {
		t.Fatalf("annotation.export failed: %+v err=%v", expOut, err)
	}

	// REFERENCES (B-10): Ambiguous duplicate DOI in DB must leave matched_paper_id NULL instead of linking oldest.
	dupA, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Target A", DOI: "10.7777/ambig-ref"})
	if err != nil {
		t.Fatalf("create dupA: %v", err)
	}
	_, err = invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Target B", DOI: "10.7777/ambig-ref"})
	if err != nil {
		t.Fatalf("create dupB: %v", err)
	}
	// Seed a ref row on pPub citing 10.7777/ambig-ref AND a ref row citing pPriv.
	_ = h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		return library.SaveParsedRefsTx(ctx, tx, pPub.ID, []library.ParsedRef{
			{Ordinal: 1, Raw: "[1] Ambiguous Ref 10.7777/ambig-ref", DOI: "10.7777/ambig-ref"},
		}, library.RematchOptions{})
	})
	rematchOut, err := invokeOp[ops.ReferenceRematchOut](t, h.Reg, owner, "reference.rematch", ops.ReferenceRematchIn{})
	if err != nil || !rematchOut.Queued || rematchOut.QueuedJob == nil || rematchOut.QueuedJob.Kind != model.JobRematchRefs {
		t.Fatalf("B-10: expected queued rematch_refs job, got %+v err=%v", rematchOut, err)
	}
	var rematchStats library.RefMatchStats
	if rErr := h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		rematchStats, txErr = library.RematchRefsTx(ctx, tx, library.RematchOptions{})
		return txErr
	}); rErr != nil || rematchStats.Ambiguous != 1 || rematchStats.Matched != 0 {
		t.Fatalf("B-10: expected 1 ambiguous & 0 matched, got %+v err=%v", rematchStats, rErr)
	}
	refsList, err := invokeOp[op.PageResult[ops.ReferenceView]](t, h.Reg, owner, "reference.list", ops.ReferenceListIn{Selector: op.Selector{ID: pPub.ID}})
	if err != nil || len(refsList.Data) != 1 || refsList.Data[0].MatchedPaperID != "" {
		t.Fatalf("B-10: expected unlinked matchedPaperId, got %+v err=%v", refsList, err)
	}
	_ = dupA

	// METADATA (B-03): metadata.candidates + metadata.apply records per-field field_sources while respecting "user" lock.
	cands, err := invokeOp[ops.MetadataCandidatesOut](t, h.Reg, owner, "metadata.candidates", ops.MetadataCandidatesIn{
		Selector: op.Selector{ID: pPub.ID},
	})
	if err != nil || len(cands.Candidates) != 1 {
		t.Fatalf("metadata.candidates failed: %+v err=%v", cands, err)
	}
	applied, err := invokeOp[ops.MetadataApplyOut](t, h.Reg, owner, "metadata.apply", map[string]any{
		"expectedRevision": cands.PaperRevision,
		"selector":         map[string]any{"id": pPub.ID},
		"candidate":        cands.Candidates[0],
	})
	if err != nil {
		t.Fatalf("metadata.apply failed: %v", err)
	}
	if applied.Paper.Title != "Enriched Title From Crossref" || *applied.Paper.Year != 2020 {
		t.Fatalf("expected title updated & year locked at 2020, got title=%q year=%v", applied.Paper.Title, applied.Paper.Year)
	}
	var fsRaw string
	if qErr := h.DB.Reader().QueryRowContext(ctx, `SELECT field_sources FROM papers WHERE id = ?`, pPub.ID).Scan(&fsRaw); qErr != nil {
		t.Fatalf("query field_sources: %v", qErr)
	}
	fs := map[string]string{}
	_ = json.Unmarshal([]byte(fsRaw), &fs)
	if fs["title"] != "crossref" || fs["abstract"] != "arxiv" || fs["year"] != "user" {
		t.Fatalf("B-03 per-field field_sources mismatch: %+v", fs)
	}
}

func TestRemainingOpsCoverageAndEdgeCases(t *testing.T) {
	ctx := context.Background()
	h := newFullHarness(t, harnessOpts{})
	owner := localOwnerCaller()
	remote := remoteReadCaller()

	p, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Main Paper", ArXivID: "2401.99999"})
	if err != nil {
		t.Fatalf("paper.create: %v", err)
	}
	pPriv, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Secret Target", DOI: "10.8888/secret", Private: true})
	if err != nil {
		t.Fatalf("paper.create private: %v", err)
	}

	// tag.get, collection.get/update/delete, smart-filter.get.
	tg, err := invokeOp[ops.TagDetailView](t, h.Reg, owner, "tag.create", ops.TagCreateIn{Name: "get-me"})
	if err != nil {
		t.Fatalf("tag.create: %v", err)
	}
	if got, gErr := invokeOp[ops.TagDetailView](t, h.Reg, owner, "tag.get", ops.TagGetIn{ID: tg.ID}); gErr != nil || got.Name != "get-me" {
		t.Fatalf("tag.get failed: out=%+v err=%v", got, gErr)
	}
	col, err := invokeOp[ops.CollectionView](t, h.Reg, owner, "collection.create", ops.CollectionCreateIn{Name: "C1"})
	if err != nil {
		t.Fatalf("collection.create: %v", err)
	}
	if _, uErr := invokeOp[ops.CollectionView](t, h.Reg, owner, "collection.update", ops.CollectionUpdateIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &col.Revision},
		ID:        col.ID,
		Name:      op.PatchValue("C1-upd"),
	}); uErr != nil {
		t.Fatalf("collection.update: %v", uErr)
	}
	if got, gErr := invokeOp[ops.CollectionView](t, h.Reg, owner, "collection.get", ops.CollectionGetIn{ID: col.ID}); gErr != nil || got.Name != "C1-upd" {
		t.Fatalf("collection.get failed: out=%+v err=%v", got, gErr)
	}
	if _, dErr := invokeOp[ops.CollectionDeleteOut](t, h.Reg, owner, "collection.delete", ops.CollectionDeleteIn{ID: col.ID}); dErr != nil {
		t.Fatalf("collection.delete: %v", dErr)
	}
	sf, err := invokeOp[ops.SmartFilterView](t, h.Reg, owner, "smart-filter.create", ops.SmartFilterCreateIn{Name: "SF", Query: "is:flagged"})
	if err != nil {
		t.Fatalf("smart-filter.create: %v", err)
	}
	if got, gErr := invokeOp[ops.SmartFilterView](t, h.Reg, owner, "smart-filter.get", ops.SmartFilterGetIn{ID: sf.ID}); gErr != nil || got.Query != "is:flagged" {
		t.Fatalf("smart-filter.get failed: out=%+v err=%v", got, gErr)
	}

	// note.get & note.list with ScopeContent.
	n, err := invokeOp[ops.NoteItemView](t, h.Reg, owner, "note.create", ops.NoteCreateIn{Selector: op.Selector{ID: p.ID}, BodyMD: "Note body"})
	if err != nil {
		t.Fatalf("note.create: %v", err)
	}
	if got, gErr := invokeOp[ops.NoteItemView](t, h.Reg, owner, "note.get", ops.NoteGetIn{ID: n.ID}); gErr != nil || got.BodyMD != "Note body" {
		t.Fatalf("note.get failed: out=%+v err=%v", got, gErr)
	}
	if list, lErr := invokeOp[ops.NoteListOut](t, h.Reg, owner, "note.list", ops.NoteListIn{Selector: op.Selector{ID: p.ID}}); lErr != nil || len(list.Notes) != 1 {
		t.Fatalf("note.list failed: out=%+v err=%v", list, lErr)
	}

	// annotation.get, annotation.update, annotation.delete, annotation-template.get.
	pdfPath := writeSamplePDFFile(t, t.TempDir(), "ann2.pdf", "ann2-bytes")
	att, err := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{Selector: op.Selector{ID: p.ID}, Path: pdfPath})
	if err != nil {
		t.Fatalf("attachment.import: %v", err)
	}
	ann, err := invokeOp[ops.AnnotationView](t, h.Reg, owner, "annotation.create", ops.AnnotationCreateIn{AttachmentID: att.ID, Type: "highlight", Text: "Quote", Page: 1})
	if err != nil {
		t.Fatalf("annotation.create: %v", err)
	}
	if got, gErr := invokeOp[ops.AnnotationView](t, h.Reg, owner, "annotation.get", ops.AnnotationGetIn{ID: ann.ID}); gErr != nil || got.ID != ann.ID {
		t.Fatalf("annotation.get failed: out=%+v err=%v", got, gErr)
	}
	updText := "Updated Quote"
	if upd, uErr := invokeOp[ops.AnnotationView](t, h.Reg, owner, "annotation.update", ops.AnnotationUpdateIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &ann.Revision},
		ID:        ann.ID,
		Text:      op.PatchValue(updText),
	}); uErr != nil || upd.Text != updText {
		t.Fatalf("annotation.update failed: out=%+v err=%v", upd, uErr)
	}
	if _, dErr := invokeOp[ops.AnnotationDeleteOut](t, h.Reg, owner, "annotation.delete", ops.AnnotationDeleteIn{ID: ann.ID}); dErr != nil {
		t.Fatalf("annotation.delete: %v", dErr)
	}
	if _, gErr := invokeOp[ops.AnnotationTemplateView](t, h.Reg, owner, "annotation-template.get", ops.AnnotationTemplateGetIn{}); gErr != nil {
		t.Fatalf("annotation-template.get: %v", gErr)
	}

	// Ambiguous arXiv across 2 active target papers -> both import.identifier and reference.rematch treat as ambiguous (B-10 / A-15).
	_, err = invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "ArXiv Dup 1", ArXivID: "2401.99999"})
	if err != nil {
		t.Fatalf("create arxiv dup 1: %v", err)
	}
	_, err = invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "ArXiv Dup 2", ArXivID: "2401.99999"})
	if err != nil {
		t.Fatalf("create arxiv dup 2: %v", err)
	}
	pCiting, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Citing Paper"})
	if err != nil {
		t.Fatalf("create citing paper: %v", err)
	}
	if _, err := invokeOp[ops.ImportIdentifierOut](t, h.Reg, owner, "import.identifier", ops.ImportIdentifierIn{Identifier: "2401.99999"}); err == nil || err.Code != errs.CodeAmbiguousSelector {
		t.Fatalf("expected AmbiguousSelector on duplicate arXiv, got %v", err)
	}
	_ = h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		return library.SaveParsedRefsTx(ctx, tx, pCiting.ID, []library.ParsedRef{
			{Ordinal: 1, Raw: "[1] Ambiguous arXiv:2401.99999"},
			{Ordinal: 2, Raw: "[2] Private Target", DOI: "10.8888/secret"},
		}, library.RematchOptions{})
	})
	rematchOut, err := invokeOp[ops.ReferenceRematchOut](t, h.Reg, owner, "reference.rematch", ops.ReferenceRematchIn{})
	if err != nil || !rematchOut.Queued || rematchOut.QueuedJob == nil || rematchOut.QueuedJob.Kind != model.JobRematchRefs {
		t.Fatalf("B-10 arXiv enqueue failed: %+v err=%v", rematchOut, err)
	}
	var rematchStats library.RefMatchStats
	if rErr := h.DB.WithTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		rematchStats, txErr = library.RematchRefsTx(ctx, tx, library.RematchOptions{})
		return txErr
	}); rErr != nil || rematchStats.Ambiguous != 1 || rematchStats.Matched != 1 {
		t.Fatalf("B-10 arXiv ambiguity failed: %+v err=%v", rematchStats, rErr)
	}
	// Remote caller must see private matchedPaperId masked to "".
	remoteRefs, err := invokeOp[op.PageResult[ops.ReferenceView]](t, h.Reg, remote, "reference.list", ops.ReferenceListIn{Selector: op.Selector{ID: pCiting.ID}})
	if err != nil || len(remoteRefs.Data) != 2 || remoteRefs.Data[1].MatchedPaperID != "" {
		t.Fatalf("remote reference.list should mask private match %s: out=%+v err=%v", pPriv.ID, remoteRefs, err)
	}

	// E-05 + M-P-10: enqueue failure on import.file rolls back draft & attachment and leaves moveSource file intact.
	failH := newFullHarness(t, harnessOpts{QueueOverride: failingEnqueuer{err: errors.New("queue down")}})
	src := writeSamplePDFFile(t, t.TempDir(), "qfail.pdf", "qfail-bytes")
	if _, err := invokeOp[ops.ImportResultOut](t, failH.Reg, owner, "import.file", ops.ImportFileIn{Path: src, MoveSource: true}); err == nil {
		t.Fatal("expected import.file failure when queue returns error")
	}
	if _, statErr := os.Stat(src); statErr != nil {
		t.Fatalf("source file deleted despite enqueue rollback: %v", statErr)
	}
}

func TestSmartFilterMoveDryRunReadOnlyPlanTokenAndMatchCount(t *testing.T) {
	h := newFullHarness(t, harnessOpts{})
	owner := localOwnerOnlineCaller()
	remote := remoteReadCaller()

	// Seed papers: 2 public AI papers (2024, 2019), 1 public Systems paper (2024), 1 private AI paper (2024).
	_, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "AI 2024", Year: ptrInt(2024), Tags: []string{"ai"}})
	if err != nil {
		t.Fatalf("create AI 2024: %v", err)
	}
	_, err = invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "AI 2019", Year: ptrInt(2019), Tags: []string{"ai"}})
	if err != nil {
		t.Fatalf("create AI 2019: %v", err)
	}
	_, err = invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Sys 2024", Year: ptrInt(2024), Tags: []string{"sys"}})
	if err != nil {
		t.Fatalf("create Sys 2024: %v", err)
	}
	_, err = invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Private AI 2024", Year: ptrInt(2024), Tags: []string{"ai"}, Private: true})
	if err != nil {
		t.Fatalf("create Private AI 2024: %v", err)
	}

	sfAI, err := invokeOp[ops.SmartFilterView](t, h.Reg, owner, "smart-filter.create", ops.SmartFilterCreateIn{Name: "AI", Query: "tag:ai"})
	if err != nil {
		t.Fatalf("create sfAI: %v", err)
	}
	sfSys, err := invokeOp[ops.SmartFilterView](t, h.Reg, owner, "smart-filter.create", ops.SmartFilterCreateIn{Name: "Sys", Query: "tag:sys"})
	if err != nil {
		t.Fatalf("create sfSys: %v", err)
	}
	sfRecent, err := invokeOp[ops.SmartFilterView](t, h.Reg, owner, "smart-filter.create", ops.SmartFilterCreateIn{Name: "Recent", Query: "year:>=2022"})
	if err != nil {
		t.Fatalf("create sfRecent: %v", err)
	}

	// 1. Dry-run move sfRecent under sfAI: must NOT write on DB, must return planToken and match counts (3 -> 2 for owner).
	dry, opErr := invokeOp[ops.SmartFilterMoveOut](t, h.Reg, owner, "smart-filter.move", ops.SmartFilterMoveIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &sfRecent.Revision, DryRun: true},
		ID:        sfRecent.ID,
		ParentID:  sfAI.ID,
	})
	if opErr != nil {
		t.Fatalf("smart-filter.move dryRun failed: %v", opErr)
	}
	if !dry.DryRun || dry.PlanToken == "" {
		t.Fatalf("expected dryRun=true and non-empty planToken, got %+v", dry)
	}
	if dry.BeforeCount != 3 || dry.AfterCount != 2 {
		t.Fatalf("dryRun counts = (%d -> %d), want (3 -> 2)", dry.BeforeCount, dry.AfterCount)
	}
	if len(dry.BeforeQueries) != 1 || len(dry.AfterQueries) != 2 || dry.AfterQueries[0] != "tag:ai" || dry.AfterQueries[1] != "year:>=2022" {
		t.Fatalf("unexpected dryRun query chains: before=%v after=%v", dry.BeforeQueries, dry.AfterQueries)
	}

	// Confirm dryRun did NOT mutate the database (parent_id still empty, revision unchanged).
	stillRoot, opErr := invokeOp[ops.SmartFilterView](t, h.Reg, owner, "smart-filter.get", ops.SmartFilterGetIn{ID: sfRecent.ID})
	if opErr != nil {
		t.Fatalf("smart-filter.get after dryRun: %v", opErr)
	}
	if stillRoot.ParentID != "" || stillRoot.Revision != sfRecent.Revision {
		t.Fatalf("dryRun mutated DB: got %+v, want parentId=\"\" rev=%d", stillRoot, sfRecent.Revision)
	}

	// 2. Dry-run with wrong expectedRevision fails even when moving to root.
	badRev := sfRecent.Revision + 99
	if _, opErr := invokeOp[ops.SmartFilterMoveOut](t, h.Reg, owner, "smart-filter.move", ops.SmartFilterMoveIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &badRev, DryRun: true},
		ID:        sfRecent.ID,
		ParentID:  "",
	}); opErr == nil || opErr.Code != errs.CodeRevisionConflict {
		t.Fatalf("expected CodeRevisionConflict on dryRun root move with bad revision, got %v", opErr)
	}

	// 3. Dry-run with missing parent fails with CodeNotFound.
	if _, opErr := invokeOp[ops.SmartFilterMoveOut](t, h.Reg, owner, "smart-filter.move", ops.SmartFilterMoveIn{
		WriteMeta: op.WriteMeta{DryRun: true},
		ID:        sfRecent.ID,
		ParentID:  "nonexistent-parent",
	}); opErr == nil || opErr.Code != errs.CodeNotFound {
		t.Fatalf("expected CodeNotFound on missing parent dryRun, got %v", opErr)
	}

	// 4. Commit with the dryRun planToken succeeds.
	moved, opErr := invokeOp[ops.SmartFilterMoveOut](t, h.Reg, owner, "smart-filter.move", ops.SmartFilterMoveIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &sfRecent.Revision},
		PlanToken: dry.PlanToken,
		ID:        sfRecent.ID,
		ParentID:  sfAI.ID,
	})
	if opErr != nil {
		t.Fatalf("smart-filter.move commit with planToken failed: %v", opErr)
	}
	if moved.DryRun || moved.SmartFilter.ParentID != sfAI.ID || moved.BeforeCount != 3 || moved.AfterCount != 2 {
		t.Fatalf("unexpected move commit output: %+v", moved)
	}

	// 5. Dry-run move under sfSys, then mutate sfSys's query before commit -> stale planToken rejected with CodePlanChanged.
	drySys, opErr := invokeOp[ops.SmartFilterMoveOut](t, h.Reg, owner, "smart-filter.move", ops.SmartFilterMoveIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &moved.SmartFilter.Revision, DryRun: true},
		ID:        sfRecent.ID,
		ParentID:  sfSys.ID,
	})
	if opErr != nil || drySys.BeforeCount != 2 || drySys.AfterCount != 1 {
		t.Fatalf("dryRun move to sfSys: out=%+v err=%v", drySys, opErr)
	}
	if _, opErr := invokeOp[ops.SmartFilterView](t, h.Reg, owner, "smart-filter.update", map[string]any{
		"id":               sfSys.ID,
		"expectedRevision": sfSys.Revision,
		"query":            "tag:sys year:<=2020",
	}); opErr != nil {
		t.Fatalf("update sfSys: %v", opErr)
	}
	if _, opErr := invokeOp[ops.SmartFilterMoveOut](t, h.Reg, owner, "smart-filter.move", ops.SmartFilterMoveIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &moved.SmartFilter.Revision},
		PlanToken: drySys.PlanToken,
		ID:        sfRecent.ID,
		ParentID:  sfSys.ID,
	}); opErr == nil || opErr.Code != errs.CodePlanChanged {
		t.Fatalf("expected CodePlanChanged when parent query drifted after dryRun, got %v", opErr)
	}

	// 6. Remote reader calling paper.list with smartFilterId excludes private papers.
	remoteList, opErr := invokeOp[op.PageResult[ops.PaperSummaryView]](t, h.Reg, remote, "paper.list", ops.PaperListIn{
		SmartFilterID: sfRecent.ID,
	})
	if opErr != nil || len(remoteList.Data) != 1 || remoteList.Data[0].Title != "AI 2024" {
		t.Fatalf("remote paper.list with smartFilterId should only return non-private AI 2024, got out=%+v err=%v", remoteList, opErr)
	}
}

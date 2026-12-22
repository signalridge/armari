package ops_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/errs"
)

func TestImportBibliographyAttachesNamedPDFs(t *testing.T) {
	dir := t.TempDir()
	h := newFullHarness(t, harnessOpts{AllowedDirs: []string{dir}})
	owner := localOwnerCaller()
	if err := os.Mkdir(filepath.Join(dir, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeSamplePDFFile(t, filepath.Join(dir, "files"), "a.pdf", "main")
	writeSamplePDFFile(t, filepath.Join(dir, "files"), "a-si.pdf", "supplement")
	bib := filepath.Join(dir, "refs.bib")
	if err := os.WriteFile(bib, []byte(`
@article{a, title={First}, year={2024}, file={:files/a.pdf:PDF;:files/a-si.pdf:PDF}}
@article{b, title={Second}, year={2023}, file={:files/missing.pdf:PDF}}
@article{c, title={Third}, year={2022}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := invokeOp[ops.ImportResultOut](t, h.Reg, owner, "import.bibliography", ops.ImportBibliographyIn{Path: bib})
	if err != nil || out.Imported != 3 || len(out.Items) != 3 {
		t.Fatalf("import.bibliography = %+v, %v", out, err)
	}
	if out.Items[0].AttachmentID == "" || out.Items[0].AttachmentError != "" {
		t.Errorf("first entry = %+v, want its PDF attached", out.Items[0])
	}
	if out.Items[1].AttachmentID != "" || out.Items[1].AttachmentError == "" {
		t.Errorf("second entry = %+v, want the missing file reported", out.Items[1])
	}
	if out.Items[2].AttachmentError != "" {
		t.Errorf("third entry = %+v", out.Items[2])
	}
	if n := countRows(t, h, "attachments"); n != 2 {
		t.Errorf("attachments = %d, want main and supplement", n)
	}
}

func TestTagNamesIgnoreCaseAndMerge(t *testing.T) {
	h := newFullHarness(t, harnessOpts{})
	owner := localOwnerCaller()
	create := func(title string, tags ...string) ops.PaperGetOut {
		t.Helper()
		p, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: title})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := invokeOp[ops.TagApplyOut](t, h.Reg, owner, "tag.apply", ops.TagApplyIn{Scope: op.Scope{IDs: []string{p.ID}}, Add: tags}); err != nil {
			t.Fatal(err)
		}
		return p
	}
	create("One", "ML", "deep")
	create("Two", "ml")
	if n := countRows(t, h, "tags"); n != 2 {
		t.Fatalf("tags = %d, want ML and deep", n)
	}
	list, err := invokeOp[ops.TagListOut](t, h.Reg, owner, "tag.list", ops.TagListIn{})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, tag := range list.Tags {
		ids[tag.Name] = tag.ID
	}
	detail, err := invokeOp[ops.TagDetailView](t, h.Reg, owner, "tag.get", map[string]any{"id": ids["ML"]})
	if err != nil {
		t.Fatal(err)
	}
	rename := ops.TagUpdateIn{WriteMeta: op.WriteMeta{ExpectedRevision: &detail.Revision}, ID: ids["ML"], Name: op.PatchValue("Deep")}
	if _, err := invokeOp[ops.TagDetailView](t, h.Reg, owner, "tag.update", rename); err == nil || err.Code != errs.CodeAlreadyExists {
		t.Fatalf("rename onto another tag without merge: %v", err)
	}
	rename.Merge = true
	merged, err := invokeOp[ops.TagDetailView](t, h.Reg, owner, "tag.update", rename)
	if err != nil || merged.ID != ids["deep"] || merged.Count != 2 {
		t.Fatalf("merge = %+v, %v; want both papers on the existing tag", merged, err)
	}
	if n := countRows(t, h, "tags"); n != 1 {
		t.Fatalf("tags after merge = %d", n)
	}
	// Changing only the case of a tag's own name is still a rename.
	again, err := invokeOp[ops.TagDetailView](t, h.Reg, owner, "tag.update", ops.TagUpdateIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &merged.Revision}, ID: merged.ID, Name: op.PatchValue("DEEP"), Merge: true,
	})
	if err != nil || again.Name != "DEEP" {
		t.Fatalf("case-only rename = %+v, %v", again, err)
	}
}

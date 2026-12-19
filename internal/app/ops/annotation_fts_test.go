package ops_test

import (
	"database/sql"
	"slices"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/search"
)

// annotationFTSRowids returns the paper_fts rowids matching term, ordered.
func annotationFTSRowids(t *testing.T, db *sql.DB, term string) []int64 {
	t.Helper()
	rows, err := db.Query(`SELECT rowid FROM paper_fts WHERE paper_fts MATCH ? ORDER BY rowid`, term)
	if err != nil {
		t.Fatalf("paper_fts match %q: %v", term, err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

// annotationPaperSeqs returns the papers.seq of non-deleted papers having an
// annotation whose text or comment contains term, ordered.
func annotationPaperSeqs(t *testing.T, db *sql.DB, term string) []int64 {
	t.Helper()
	rows, err := db.Query(`
		SELECT DISTINCT p.seq
		FROM annotations an
		JOIN attachments a ON a.id = an.attachment_id
		JOIN papers p ON p.id = a.paper_id
		WHERE p.deleted_at IS NULL
		  AND (instr(an.text, ?) > 0 OR instr(an.comment, ?) > 0)
		ORDER BY p.seq
	`, term, term)
	if err != nil {
		t.Fatalf("annotation paper seqs: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

// TestAnnotationTextAndCommentSearchConsistency verifies that annotation quotes
// and comments are indexed in paper_fts in the same transaction as the
// annotation write, returned with exact jump locators by paper.search, and
// stay consistent across update, delete, merge, trash/restore and purge.
func TestAnnotationTextAndCommentSearchConsistency(t *testing.T) {
	owner := localOwnerCaller()
	h := newFullHarness(t, harnessOpts{})
	srch, err := search.New(h.DB.Reader(), search.Options{LibraryDir: h.LibDir})
	if err != nil {
		t.Fatalf("search.New: %v", err)
	}
	sreg := op.NewRegistry()
	if err := ops.RegisterSearch(sreg, ops.SearchDeps{Searcher: srch, DB: h.DB, LibraryDir: h.LibDir}); err != nil {
		t.Fatalf("RegisterSearch: %v", err)
	}
	db := h.DB.Reader()

	newPaperWithPDF := func(title, name string, private bool) (string, string) {
		p, perr := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", map[string]any{"title": title, "private": private})
		if perr != nil {
			t.Fatalf("paper.create: %v", perr)
		}
		att, aerr := invokeOp[ops.AttachmentDetailView](t, h.Reg, owner, "attachment.import", ops.AttachmentImportIn{
			Selector: op.Selector{ID: p.ID},
			Path:     writeSamplePDFFile(t, t.TempDir(), name+".pdf", name),
			Role:     files.RoleMain,
		})
		if aerr != nil {
			t.Fatalf("attachment.import: %v", aerr)
		}
		return p.ID, att.ID
	}
	annotate := func(attID, text, comment string) ops.AnnotationView {
		a, aerr := invokeOp[ops.AnnotationView](t, h.Reg, owner, "annotation.create", ops.AnnotationCreateIn{
			AttachmentID: attID, Type: "highlight", Text: text, Comment: comment, Page: 2,
			Rects: []model.Rect{{10, 20, 200, 40}},
		})
		if aerr != nil {
			t.Fatalf("annotation.create: %v", aerr)
		}
		return a
	}
	// annotationHits returns the paper ids of paper.search hits carrying an annotation snippet for q.
	annotationHits := func(caller op.Caller, q string) []string {
		out, serr := invokeOp[ops.PaperSearchOut](t, sreg, caller, "paper.search", ops.PaperSearchIn{Query: q, DisableSemantic: true})
		if serr != nil {
			t.Fatalf("paper.search %q: %v", q, serr)
		}
		var ids []string
		for _, it := range out.Data {
			for _, sn := range it.Snippets {
				if sn.Kind == "annotation" {
					if sn.Locator == nil || sn.Locator.Page != 2 || sn.Locator.AttachmentID == "" {
						t.Fatalf("annotation snippet lacks reader locator: %+v", sn)
					}
					ids = append(ids, it.PaperID)
					break
				}
			}
		}
		return ids
	}
	// assertConsistent checks that the paper_fts rows for term equal the papers with matching annotations.
	assertConsistent := func(step, term string, wantPapers int) {
		t.Helper()
		got := annotationFTSRowids(t, db, term)
		want := annotationPaperSeqs(t, db, term)
		if len(want) != wantPapers || !slices.Equal(got, want) {
			t.Fatalf("%s: paper_fts rowids %v, annotation papers %v (want %d)", step, got, want, wantPapers)
		}
	}

	keepID, keepAtt := newPaperWithPDF("Keep Paper", "keep-ann", false)
	srcID, srcAtt := newPaperWithPDF("Source Paper", "src-ann", false)
	privID, privAtt := newPaperWithPDF("Private Paper", "priv-ann", true)

	// Create: both the quoted text and the comment are searchable.
	a1 := annotate(keepAtt, "zebrafish quote alpha", "marginalia beta")
	assertConsistent("create", "zebrafish", 1)
	if got := annotationHits(owner, "zebrafish"); !slices.Equal(got, []string{keepID}) {
		t.Fatalf("quote search = %v, want [%s]", got, keepID)
	}
	if got := annotationHits(owner, "marginalia"); !slices.Equal(got, []string{keepID}) {
		t.Fatalf("comment search = %v, want [%s]", got, keepID)
	}

	// Update: the old comment disappears, the new one is found.
	rev := a1.Revision
	if _, uerr := invokeOp[ops.AnnotationView](t, h.Reg, owner, "annotation.update", ops.AnnotationUpdateIn{
		WriteMeta: op.WriteMeta{ExpectedRevision: &rev}, ID: a1.ID,
		Comment: op.PatchField[string]{Set: true, Value: "revised gamma"},
	}); uerr != nil {
		t.Fatalf("annotation.update: %v", uerr)
	}
	if got := annotationHits(owner, "marginalia"); len(got) != 0 {
		t.Fatalf("stale comment still searchable: %v", got)
	}
	if got := annotationHits(owner, "gamma"); !slices.Equal(got, []string{keepID}) {
		t.Fatalf("updated comment search = %v, want [%s]", got, keepID)
	}
	assertConsistent("update", "zebrafish", 1)

	// Delete: the hit goes away with the annotation.
	if _, derr := invokeOp[ops.AnnotationDeleteOut](t, h.Reg, owner, "annotation.delete", ops.AnnotationDeleteIn{ID: a1.ID}); derr != nil {
		t.Fatalf("annotation.delete: %v", derr)
	}
	if got := annotationHits(owner, "zebrafish"); len(got) != 0 {
		t.Fatalf("deleted annotation still searchable: %v", got)
	}
	assertConsistent("delete", "zebrafish", 0)

	// Merge: the source's annotation is searchable under the kept paper.
	annotate(srcAtt, "axolotl regeneration", "delta note")
	annotate(privAtt, "secretword in private paper", "hidden epsilon")
	dry, merr := invokeOp[ops.PaperMergeOut](t, h.Reg, owner, "paper.merge", map[string]any{"dryRun": true, "keepId": keepID, "sourceId": srcID})
	if merr != nil {
		t.Fatalf("paper.merge dry: %v", merr)
	}
	if _, merr = invokeOp[ops.PaperMergeOut](t, h.Reg, owner, "paper.merge", map[string]any{"planToken": dry.PlanToken, "keepId": keepID, "sourceId": srcID}); merr != nil {
		t.Fatalf("paper.merge: %v", merr)
	}
	if got := annotationHits(owner, "axolotl"); !slices.Equal(got, []string{keepID}) {
		t.Fatalf("after merge hits = %v, want [%s]", got, keepID)
	}
	assertConsistent("merge", "axolotl", 1)

	// Privacy: a remote caller never sees annotation text of a private paper.
	remote := remoteReadCaller()
	remote.Scopes = op.NewScopes(op.ScopeRead, op.ScopeContent)
	if got := annotationHits(owner, "secretword"); !slices.Equal(got, []string{privID}) {
		t.Fatalf("owner private search = %v", got)
	}
	if got := annotationHits(remote, "secretword"); len(got) != 0 {
		t.Fatalf("remote leaked private annotation: %v", got)
	}
	if got := annotationHits(remote, "axolotl"); !slices.Equal(got, []string{keepID}) {
		t.Fatalf("remote public annotation search = %v", got)
	}

	// Trash hides the hit, restore brings it back, purge removes the index rows.
	if _, derr := invokeOp[ops.PaperDeleteOut](t, h.Reg, owner, "paper.delete", ops.PaperDeleteIn{Scope: op.Scope{IDs: []string{keepID}}}); derr != nil {
		t.Fatalf("paper.delete: %v", derr)
	}
	if got := annotationHits(owner, "axolotl"); len(got) != 0 {
		t.Fatalf("trashed paper annotation searchable: %v", got)
	}
	if _, rerr := invokeOp[ops.PaperRestoreOut](t, h.Reg, owner, "paper.restore", ops.PaperRestoreIn{Selector: &op.Selector{ID: keepID}}); rerr != nil {
		t.Fatalf("paper.restore: %v", rerr)
	}
	if got := annotationHits(owner, "axolotl"); !slices.Equal(got, []string{keepID}) {
		t.Fatalf("restored annotation hits = %v", got)
	}
	assertConsistent("restore", "axolotl", 1)

	if _, derr := invokeOp[ops.PaperDeleteOut](t, h.Reg, owner, "paper.delete", ops.PaperDeleteIn{Scope: op.Scope{IDs: []string{keepID}}}); derr != nil {
		t.Fatalf("paper.delete 2: %v", derr)
	}
	if _, perr := invokeOp[ops.PaperPurgeOut](t, h.Reg, owner, "paper.purge", map[string]any{"selector": map[string]any{"id": keepID}}); perr != nil {
		t.Fatalf("paper.purge: %v", perr)
	}
	if ids := annotationFTSRowids(t, db, "axolotl"); len(ids) != 0 {
		t.Fatalf("purge left paper_fts rows %v", ids)
	}
	assertConsistent("purge", "secretword", 1)
}

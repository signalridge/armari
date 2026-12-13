package wire_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
)

const zoteroTestBaseSchema = `
CREATE TABLE libraries (libraryID INTEGER PRIMARY KEY, type TEXT NOT NULL);
CREATE TABLE itemTypes (itemTypeID INTEGER PRIMARY KEY, typeName TEXT NOT NULL);
CREATE TABLE fields (fieldID INTEGER PRIMARY KEY, fieldName TEXT NOT NULL);
CREATE TABLE itemDataValues (valueID INTEGER PRIMARY KEY, value TEXT);
CREATE TABLE items (
	itemID INTEGER PRIMARY KEY,
	itemTypeID INTEGER NOT NULL,
	dateAdded TEXT NOT NULL,
	dateModified TEXT NOT NULL,
	libraryID INTEGER NOT NULL,
	key TEXT NOT NULL
);
CREATE TABLE deletedItems (itemID INTEGER PRIMARY KEY);
CREATE TABLE itemData (itemID INTEGER NOT NULL, fieldID INTEGER NOT NULL, valueID INTEGER NOT NULL);
CREATE TABLE creatorTypes (creatorTypeID INTEGER PRIMARY KEY, creatorType TEXT NOT NULL);
CREATE TABLE creators (creatorID INTEGER PRIMARY KEY, firstName TEXT, lastName TEXT, fieldMode INTEGER DEFAULT 0);
CREATE TABLE itemCreators (itemID INTEGER NOT NULL, creatorID INTEGER NOT NULL, creatorTypeID INTEGER NOT NULL, orderIndex INTEGER NOT NULL);
CREATE TABLE collections (collectionID INTEGER PRIMARY KEY, collectionName TEXT NOT NULL, parentCollectionID INTEGER, libraryID INTEGER NOT NULL, key TEXT NOT NULL);
CREATE TABLE deletedCollections (collectionID INTEGER PRIMARY KEY);
CREATE TABLE collectionItems (collectionID INTEGER NOT NULL, itemID INTEGER NOT NULL, orderIndex INTEGER NOT NULL DEFAULT 0);
CREATE TABLE tags (tagID INTEGER PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE itemTags (itemID INTEGER NOT NULL, tagID INTEGER NOT NULL, type INTEGER NOT NULL DEFAULT 0);
CREATE TABLE syncedSettings (setting TEXT NOT NULL, libraryID INTEGER NOT NULL, value TEXT);
CREATE TABLE itemNotes (itemID INTEGER PRIMARY KEY, parentItemID INTEGER, note TEXT, title TEXT);
CREATE TABLE itemAttachments (itemID INTEGER PRIMARY KEY, parentItemID INTEGER, linkMode INTEGER NOT NULL, contentType TEXT, path TEXT);
CREATE TABLE itemAnnotations (
	itemID INTEGER PRIMARY KEY,
	parentItemID INTEGER NOT NULL,
	type INTEGER NOT NULL,
	authorName TEXT,
	text TEXT,
	comment TEXT,
	color TEXT,
	pageLabel TEXT,
	sortIndex TEXT,
	position TEXT,
	isExternal INTEGER DEFAULT 0
);
INSERT INTO libraries VALUES (1, 'user');
INSERT INTO itemTypes VALUES (1, 'conferencePaper'), (2, 'journalArticle'), (3, 'attachment'), (4, 'note'), (5, 'annotation'), (6, 'book');
INSERT INTO fields VALUES
	(1, 'title'), (2, 'date'), (3, 'DOI'), (4, 'proceedingsTitle'),
	(5, 'publicationTitle'), (6, 'abstractNote'), (7, 'extra'), (8, 'ISBN');
INSERT INTO creatorTypes VALUES (1, 'author'), (2, 'editor'), (3, 'translator');
`

func seedZoteroDB(t *testing.T, dir, extraSQL string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir zotero dir: %v", err)
	}
	sqlitePath := filepath.Join(dir, "zotero.sqlite")
	db, err := sql.Open("sqlite", sqlitePath)
	if err != nil {
		t.Fatalf("open zotero sqlite: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(zoteroTestBaseSchema + "\n" + extraSQL); err != nil {
		t.Fatalf("seed zotero sqlite: %v", err)
	}
	return sqlitePath
}

func runZoteroPreviewAndCommit(t *testing.T, h *zoteroTestHarness, caller op.Caller, in ops.ImportZoteroIn) (ops.ImportZoteroOut, ops.ImportZoteroOut) {
	t.Helper()
	dryIn := in
	dryIn.DryRun = true
	dryIn.PlanToken = ""
	dryRes, err := h.invoke(caller, "import.zotero", dryIn)
	if err != nil {
		t.Fatalf("import.zotero dryRun: %v", err)
	}
	var dryOut ops.ImportZoteroOut
	if err := json.Unmarshal(dryRes.JSON, &dryOut); err != nil {
		t.Fatalf("unmarshal dryRun: %v", err)
	}

	commitIn := in
	commitIn.DryRun = false
	commitIn.PlanToken = dryOut.PlanToken
	commitRes, err := h.invoke(caller, "import.zotero", commitIn)
	if err != nil {
		t.Fatalf("import.zotero commit: %v", err)
	}
	if commitRes.Accepted {
		var jobRef op.JobRef
		if err := json.Unmarshal(commitRes.JSON, &jobRef); err != nil {
			t.Fatalf("unmarshal jobRef: %v", err)
		}
		waitRes, err := h.invoke(caller, "job.wait", ops.JobWaitIn{ID: jobRef.JobID, TimeoutMs: 55_000})
		if err != nil {
			t.Fatalf("job.wait(%s): %v", jobRef.JobID, err)
		}
		var waitOut ops.JobWaitOut
		if err := json.Unmarshal(waitRes.JSON, &waitOut); err != nil || !waitOut.Completed || waitOut.Job == nil {
			t.Fatalf("job did not complete: %+v", waitOut)
		}
		if waitOut.Job.Status != model.JobDone {
			t.Fatalf("expected job done, got status=%s err=%s", waitOut.Job.Status, waitOut.Job.Error)
		}
		raw, _ := json.Marshal(waitOut.Job.Progress.Summary)
		var out ops.ImportZoteroOut
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal summary: %v", err)
		}
		out.JobID = waitOut.Job.ID
		return dryOut, out
	}
	var commitOut ops.ImportZoteroOut
	if err := json.Unmarshal(commitRes.JSON, &commitOut); err != nil {
		t.Fatalf("unmarshal commit: %v", err)
	}
	return dryOut, commitOut
}

// Regression: CJK family-first order, ALL-CAPS normalization, multi-creators,
// roles (author/editor/translator), non-contiguous orderIndex, single-field CJK,
// and institutional authors must match model.FormatCreatorName in preview, result,
// and persisted Paper.Creators.
func TestImportZotero_CreatorFormattingMultiCreatorsRolesCJKAndInstitutional(t *testing.T) {
	h := newZoteroTestHarness(t, 10*time.Second)
	sqlitePath := seedZoteroDB(t, filepath.Join(h.tmpDir, "zot-mf1"), `
INSERT INTO items VALUES
	(100, 2, '2024-01-10 10:00:00', '2024-01-10 10:00:00', 1, 'Z1_CJK'),
	(200, 1, '2024-01-11 10:00:00', '2024-01-11 10:00:00', 1, 'Z1_CAPS'),
	(300, 2, '2025-01-01 10:00:00', '2025-01-01 10:00:00', 1, 'Z1_ORG');
INSERT INTO itemDataValues VALUES
	(1, '多作者中文文献'), (2, '2024'),
	(3, 'Attention Multi-Author'), (4, '2017'),
	(5, 'Global Health Report'), (6, '2025');
INSERT INTO itemData VALUES
	(100, 1, 1), (100, 2, 2),
	(200, 1, 3), (200, 2, 4),
	(300, 1, 5), (300, 2, 6);
INSERT INTO creators VALUES
	(1, '明', '张', 0),
	(2, 'メアリー', '加藤', 0),
	(3, '', '司马迁', 1),
	(4, '', '中国科学院计算技术研究所', 1),
	(5, '伟', '王', 0),
	(6, '花子', '佐藤', 0),
	(7, 'ASHISH', 'VASWANI', 0),
	(8, 'Noam', 'Shazeer', 0),
	(9, 'Niki', 'Parmar', 0),
	(10, 'Jakob', 'Uszkoreit', 0),
	(11, '', 'World Health Organization', 1);
-- Non-contiguous orderIndex + editor & translator roles
INSERT INTO itemCreators VALUES
	(100, 1, 1, 0),
	(100, 2, 1, 5),
	(100, 3, 1, 10),
	(100, 4, 1, 15),
	(100, 5, 2, 20),
	(100, 6, 3, 25),
	(200, 7, 1, 0),
	(200, 8, 1, 2),
	(200, 9, 1, 4),
	(200, 10, 1, 6),
	(300, 11, 1, 0);
`)

	dryOut, commitOut := runZoteroPreviewAndCommit(t, h, h.owner, ops.ImportZoteroIn{
		Path: sqlitePath,
	})

	wantByKey := map[string]string{
		"Z1_CJK":  "张明, 加藤メアリー, 司马迁 et al.",
		"Z1_CAPS": "Ashish Vaswani, Noam Shazeer, Niki Parmar et al.",
		"Z1_ORG":  "World Health Organization",
	}
	for label, rows := range map[string][]ops.ZoteroImportPreviewItem{
		"dryRun": dryOut.Preview,
		"commit": commitOut.Preview,
	} {
		if len(rows) != 3 {
			t.Fatalf("%s preview len = %d, want 3", label, len(rows))
		}
		for _, row := range rows {
			if want := wantByKey[row.ZoteroKey]; row.Authors != want {
				t.Fatalf("%s Preview[%s].Authors = %q, want %q", label, row.ZoteroKey, row.Authors, want)
			}
		}
	}

	// Verify round-tripped Paper.Creators preserve all 6 creators, roles, and institutional citekey.
	for _, row := range commitOut.Preview {
		p, err := h.c.Library.GetPaper(h.ctx, row.PaperID)
		if err != nil {
			t.Fatalf("GetPaper(%s): %v", row.PaperID, err)
		}
		switch row.ZoteroKey {
		case "Z1_CJK":
			if len(p.Creators) != 6 {
				t.Fatalf("Z1_CJK creators len = %d, want 6: %+v", len(p.Creators), p.Creators)
			}
			roles := map[string]int{}
			for _, c := range p.Creators {
				roles[c.Role]++
			}
			if roles["author"] != 4 || roles["editor"] != 1 || roles["translator"] != 1 {
				t.Fatalf("unexpected roles: %+v", roles)
			}
			if p.Creators[2].Literal != "司马迁" || p.Creators[3].Literal != "中国科学院计算技术研究所" {
				t.Fatalf("expected literal CJK & institutional authors, got %+v", p.Creators[2:4])
			}
		case "Z1_ORG":
			if len(p.Creators) != 1 || p.Creators[0].Literal != "World Health Organization" {
				t.Fatalf("Z1_ORG creators = %+v", p.Creators)
			}
			if !strings.HasPrefix(p.CitationKey, "worldhealthorganization2025") {
				t.Fatalf("Z1_ORG citationKey = %q, want worldhealthorganization2025*", p.CitationKey)
			}
		}
	}
}

// Regression: Missing Zotero attachments must be persisted with state="missing",
// retain their Zotero 7 PDF annotations, and transition cleanly to state="ok" on attachment.relink.
func TestImportZotero_MissingAttachmentStateAnnotationsAndRelink(t *testing.T) {
	h := newZoteroTestHarness(t, 10*time.Second)
	sqlitePath := seedZoteroDB(t, filepath.Join(h.tmpDir, "zot-mf2"), `
INSERT INTO items VALUES
	(100, 2, '2024-03-01 10:00:00', '2024-03-01 10:00:00', 1, 'Z2_PAPER'),
	(101, 3, '2024-03-01 10:00:00', '2024-03-01 10:00:00', 1, 'Z2_ATT'),
	(102, 5, '2024-03-01 10:05:00', '2024-03-01 10:05:00', 1, 'Z2_ANN');
INSERT INTO itemDataValues VALUES (1, 'Paper With Unsynced Zotero PDF'), (2, '2024');
INSERT INTO itemData VALUES (100, 1, 1), (100, 2, 2);
INSERT INTO itemAttachments VALUES (101, 100, 0, 'application/pdf', 'storage:unsynced_paper.pdf');
INSERT INTO itemAnnotations VALUES (
	102, 101, 1, 'Bob', 'Highlighted text on unsynced PDF',
	'Must survive missing PDF until relink', '#ffd400', '1', '00000|000010|00001',
	'{"pageIndex":0,"rects":[[72,680,300,700]]}', 0
);
`)

	dryOut, commitOut := runZoteroPreviewAndCommit(t, h, h.owner, ops.ImportZoteroIn{
		Path: sqlitePath,
	})
	if dryOut.Counts.MissingAttachments != 1 || dryOut.Counts.Annotations != 1 {
		t.Fatalf("unexpected dryRun counts: %+v", dryOut.Counts)
	}
	if commitOut.Counts.Imported != 1 || commitOut.Counts.Failed != 0 || commitOut.Counts.MissingAttachments != 1 || commitOut.Counts.Annotations != 1 {
		t.Fatalf("unexpected commit counts: %+v", commitOut.Counts)
	}
	if len(commitOut.PaperIDs) != 1 {
		t.Fatalf("expected 1 paperId, got %v", commitOut.PaperIDs)
	}

	p, err := h.c.Library.GetPaper(h.ctx, commitOut.PaperIDs[0])
	if err != nil {
		t.Fatalf("GetPaper: %v", err)
	}
	if len(p.Attachments) != 1 {
		t.Fatalf("expected 1 missing attachment row, got %d", len(p.Attachments))
	}
	att := p.Attachments[0]
	if att.State != model.StateMissing || att.Role != files.RoleMain || att.ContentType != "application/pdf" {
		t.Fatalf("unexpected missing attachment: %+v", att)
	}

	annsBefore, err := library.ListAnnotationsByAttachmentQuery(h.ctx, h.c.DB.Reader(), att.ID)
	if err != nil || len(annsBefore) != 1 || annsBefore[0].Comment != "Must survive missing PDF until relink" {
		t.Fatalf("Zotero 7 annotation was not preserved on missing attachment: err=%v anns=%+v", err, annsBefore)
	}

	// Relink the missing attachment to a real PDF file via attachment.relink.
	relinkSrc := filepath.Join(h.tmpDir, "recovered.pdf")
	if err := os.WriteFile(relinkSrc, samplePDFBytes(t), 0o600); err != nil {
		t.Fatalf("write recovered pdf: %v", err)
	}
	relinkRes, err := h.invoke(h.owner, "attachment.relink", ops.AttachmentRelinkIn{
		ID:   att.ID,
		Path: relinkSrc,
	})
	if err != nil {
		t.Fatalf("attachment.relink: %v", err)
	}
	var relinkOut ops.AttachmentDetailView
	if err := json.Unmarshal(relinkRes.JSON, &relinkOut); err != nil {
		t.Fatalf("unmarshal relinkOut: %v", err)
	}
	if relinkOut.State != model.StateOK || relinkOut.SHA256 == "" {
		t.Fatalf("relinked attachment should be ok with sha256, got %+v", relinkOut)
	}

	annsAfter, err := library.ListAnnotationsByAttachmentQuery(h.ctx, h.c.DB.Reader(), att.ID)
	if err != nil || len(annsAfter) != 1 {
		t.Fatalf("annotation lost after relink: err=%v anns=%+v", err, annsAfter)
	}
}

// Regression: identifier-only conflict detection (DOI/arXiv/ISBN, never title),
// idempotent re-import by zotero_key (no duplicate papers/tags/folders/notes/annotations),
// accurate net-new dryRun counts, and linked+keep_both without UNIQUE constraint crash.
func TestImportZotero_IdentifierConflictsIdempotentZoteroKeyAndLinkedKeepBoth(t *testing.T) {
	h := newZoteroTestHarness(t, 10*time.Second)

	// Pre-seed a book with ISBN so ISBN conflict detection is verified.
	year2009 := 2009
	if err := h.c.Library.CreatePaper(h.ctx, &model.Paper{
		Status: model.StatusOK,
		Type:   "book",
		Title:  "Introduction to Algorithms",
		Year:   &year2009,
		Extra:  map[string]any{"ISBN": "9780262033848"},
	}); err != nil {
		t.Fatalf("seed ISBN paper: %v", err)
	}

	zotDir := filepath.Join(h.tmpDir, "zot-mf3")
	attDir := filepath.Join(zotDir, "storage", "Z3ATT01")
	if err := os.MkdirAll(attDir, 0o755); err != nil {
		t.Fatalf("mkdir attDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(attDir, "linked_test.pdf"), samplePDFBytes(t), 0o600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}

	sqlitePath := seedZoteroDB(t, zotDir, `
INSERT INTO collections VALUES (10, 'Z3Folder', NULL, 1, 'COL_Z3');
INSERT INTO tags VALUES (1, 'Z3Tag');
INSERT INTO items VALUES
	-- Two distinct 2024 "Editorial" papers with DIFFERENT DOIs (must NOT collide on title)
	(100, 2, '2024-01-01 00:00:00', '2024-01-01 00:00:00', 1, 'Z3_ED1'),
	(101, 2, '2024-01-02 00:00:00', '2024-01-02 00:00:00', 1, 'Z3_ED2'),
	-- Matching ISBN (hyphenated vs unhyphenated -> must conflict as duplicate_isbn)
	(102, 6, '2024-01-03 00:00:00', '2024-01-03 00:00:00', 1, 'Z3_ISBN'),
	-- Punctuation-only title without DOI/arXiv/ISBN/PDF + note + folder + tag (tests zotero_key idempotency)
	(103, 2, '2024-01-04 00:00:00', '2024-01-04 00:00:00', 1, 'Z3_NOID'),
	(104, 4, '2024-01-04 00:05:00', '2024-01-04 00:05:00', 1, 'Z3_NOTE'),
	-- Paper with stored PDF for linked + keep_both test
	(105, 2, '2024-01-05 00:00:00', '2024-01-05 00:00:00', 1, 'Z3_PDF'),
	(106, 3, '2024-01-05 00:00:00', '2024-01-05 00:00:00', 1, 'Z3ATT01');
INSERT INTO itemDataValues VALUES
	(1, 'Editorial'), (2, '2024'), (3, '10.1000/editorial-1'), (4, '10.1000/editorial-2'),
	(5, 'CLRS Algorithms'), (6, '978-0-262-03384-8'),
	(7, '???'),
	(8, 'Linked Mode Test Paper');
INSERT INTO itemData VALUES
	(100, 1, 1), (100, 2, 2), (100, 3, 3),
	(101, 1, 1), (101, 2, 2), (101, 3, 4),
	(102, 1, 5), (102, 8, 6),
	(103, 1, 7),
	(105, 1, 8), (105, 2, 2);
INSERT INTO collectionItems VALUES (10, 103, 0);
INSERT INTO itemTags VALUES (103, 1, 0);
INSERT INTO itemNotes VALUES (104, 103, '<p>Keep only one copy of this note.</p>', 'Note');
INSERT INTO itemAttachments VALUES (106, 105, 0, 'application/pdf', 'storage:linked_test.pdf');
`)

	// 1st import in linked mode: 4 of 5 papers import (both "Editorial" papers import; ISBN paper skipped).
	dry1, out1 := runZoteroPreviewAndCommit(t, h, h.owner, ops.ImportZoteroIn{
		Path:     sqlitePath,
		LinkMode: model.LinkLinked,
	})
	if dry1.Counts.ToImport != 4 || dry1.Counts.Conflicts != 1 || dry1.Counts.Skipped != 1 {
		t.Fatalf("1st dryRun counts mismatch: %+v", dry1.Counts)
	}
	if out1.Counts.Imported != 4 || out1.Counts.Skipped != 1 || out1.Counts.Failed != 0 {
		t.Fatalf("1st commit counts mismatch: %+v errors=%v", out1.Counts, out1.Errors)
	}
	var isbnConflictFound bool
	var noIDPaperID string
	for _, r := range out1.Preview {
		if r.ZoteroKey == "Z3_ISBN" && r.Reason == "duplicate_isbn" {
			isbnConflictFound = true
		}
		if r.ZoteroKey == "Z3_NOID" {
			noIDPaperID = r.PaperID
		}
	}
	if !isbnConflictFound || noIDPaperID == "" {
		t.Fatalf("expected ISBN conflict and Z3_NOID paper, preview=%+v", out1.Preview)
	}

	// Edit Z3_NOID's title in Armari; re-import must STILL match by zotero_key.
	newTitle := "Edited Title In Armari"
	if _, err := h.c.Library.UpdatePaper(h.ctx, noIDPaperID, library.PaperUpdate{Title: &newTitle}); err != nil {
		t.Fatalf("UpdatePaper Z3_NOID: %v", err)
	}

	// 2nd dry-run & commit with conflictPolicy=skip: 100% idempotent, zero net-new counts.
	dry2, out2 := runZoteroPreviewAndCommit(t, h, h.owner, ops.ImportZoteroIn{
		Path:     sqlitePath,
		LinkMode: model.LinkLinked,
	})
	if dry2.Counts.ToImport != 0 || dry2.Counts.Conflicts != 5 || dry2.Counts.Skipped != 5 ||
		dry2.Counts.Collections != 0 || dry2.Counts.Tags != 0 ||
		dry2.Counts.Attachments != 0 || dry2.Counts.Notes != 0 || dry2.Counts.Annotations != 0 {
		t.Fatalf("2nd dryRun must have zero net-new counts, got %+v", dry2.Counts)
	}
	if out2.Counts.Imported != 0 || out2.Counts.Collections != 0 || out2.Counts.Tags != 0 ||
		out2.Counts.Attachments != 0 || out2.Counts.Notes != 0 || out2.Counts.Annotations != 0 {
		t.Fatalf("2nd commit must be idempotent (all zero), got %+v", out2.Counts)
	}

	// 3rd import: linked + keep_both must NOT crash on UNIQUE constraint attachments.path!
	_, out3 := runZoteroPreviewAndCommit(t, h, h.owner, ops.ImportZoteroIn{
		Path:           sqlitePath,
		LinkMode:       model.LinkLinked,
		ConflictPolicy: "keep_both",
	})
	if out3.Counts.Failed != 0 || out3.Counts.Imported != 5 {
		t.Fatalf("linked + keep_both failed: counts=%+v errors=%v", out3.Counts, out3.Errors)
	}
}

// Regression: private Zotero imports must be denied to !CanSeePrivate callers,
// completely hidden from remote/non-private job.get/job.list/job.wait, and non-private
// Zotero import jobs must redact paperIds/preview/warnings/errors/message for remote callers.
func TestImportZotero_PrivateImportJobIsolationAndRedaction(t *testing.T) {
	h := newZoteroTestHarness(t, 10*time.Second)
	sqlitePath := seedZoteroDB(t, filepath.Join(h.tmpDir, "zot-mf4"), `
INSERT INTO items VALUES (100, 2, '2024-01-01 00:00:00', '2024-01-01 00:00:00', 1, 'Z4_SECRET');
INSERT INTO itemDataValues VALUES (1, 'Top Secret Private Paper'), (2, '2024');
INSERT INTO itemData VALUES (100, 1, 1), (100, 2, 2);
`)

	// Local caller without AllowPrivate cannot import private papers or into a default_private collection.
	localNoPriv := h.owner
	localNoPriv.AllowPrivate = false
	if _, err := h.invoke(localNoPriv, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		Path:      sqlitePath,
		Private:   true,
	}); err == nil || errs.FromError(err).Code != errs.CodePolicyDenied {
		t.Fatalf("expected CodePolicyDenied for local !AllowPrivate private import, got %v", err)
	}

	privColRes, err := h.invoke(h.owner, "collection.create", ops.CollectionCreateIn{
		Name:           "SecretFolder",
		DefaultPrivate: true,
	})
	if err != nil {
		t.Fatalf("collection.create private: %v", err)
	}
	var privCol ops.CollectionView
	if err := json.Unmarshal(privColRes.JSON, &privCol); err != nil || privCol.ID == "" {
		t.Fatalf("unmarshal privCol: err=%v out=%+v raw=%s", err, privCol, string(privColRes.JSON))
	}
	if _, err := h.invoke(localNoPriv, "import.zotero", ops.ImportZoteroIn{
		WriteOpts:    ops.WriteOpts{DryRun: true},
		Path:         sqlitePath,
		CollectionID: privCol.ID,
	}); err == nil || errs.FromError(err).Code != errs.CodePolicyDenied {
		t.Fatalf("expected CodePolicyDenied for !AllowPrivate into default_private collection, got %v", err)
	}

	// Owner executes a private Zotero import.
	_, privOut := runZoteroPreviewAndCommit(t, h, h.owner, ops.ImportZoteroIn{
		Path:    sqlitePath,
		Private: true,
	})
	if privOut.JobID == "" || privOut.Counts.Imported != 1 {
		t.Fatalf("expected private import job, got %+v", privOut)
	}

	// Remote caller (AllowPrivate=false, Host.Paths=false) must NOT see the private job in job.get, job.list, or job.wait.
	remoteCaller := op.Caller{
		Transport:    op.TransportHTTP,
		Locality:     op.LocalityRemote,
		LibraryID:    h.c.LibraryID,
		Principal:    "remote-agent",
		ClientID:     "remote-1",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite),
		AllowPrivate: false,
		AllowTrash:   false,
	}
	if _, err := h.invoke(remoteCaller, "job.get", ops.JobGetIn{ID: privOut.JobID}); err == nil || errs.FromError(err).Code != errs.CodeNotFound {
		t.Fatalf("M-R-09 violation: remote job.get on private import returned %v, want CodeNotFound", err)
	}
	if _, err := h.invoke(remoteCaller, "job.wait", ops.JobWaitIn{ID: privOut.JobID, TimeoutMs: 1000}); err == nil || errs.FromError(err).Code != errs.CodeNotFound {
		t.Fatalf("M-R-09 violation: remote job.wait on private import returned %v, want CodeNotFound", err)
	}
	listRes, err := h.invoke(remoteCaller, "job.list", ops.JobListIn{Kinds: []string{model.JobImportZotero}})
	if err != nil {
		t.Fatalf("remote job.list: %v", err)
	}
	var listOut ops.JobListOut
	if err := json.Unmarshal(listRes.JSON, &listOut); err != nil {
		t.Fatalf("unmarshal listOut: %v", err)
	}
	if len(listOut.Data) != 0 {
		t.Fatalf("M-R-09 violation: remote job.list leaked %d private import jobs: %+v", len(listOut.Data), listOut.Data)
	}

	// Now run a PUBLIC import with a missing attachment (which produces warnings) and verify remote caller gets redacted progress.
	pubSQLite := seedZoteroDB(t, filepath.Join(h.tmpDir, "zot-mf4-pub"), `
INSERT INTO items VALUES
	(200, 2, '2024-01-01 00:00:00', '2024-01-01 00:00:00', 1, 'Z4_PUB'),
	(201, 3, '2024-01-01 00:00:00', '2024-01-01 00:00:00', 1, 'Z4_MIS');
INSERT INTO itemDataValues VALUES (1, 'Public Paper'), (2, '2024');
INSERT INTO itemData VALUES (200, 1, 1), (200, 2, 2);
INSERT INTO itemAttachments VALUES (201, 200, 0, 'application/pdf', 'storage:secret_local_path.pdf');
`)
	_, pubOut := runZoteroPreviewAndCommit(t, h, h.owner, ops.ImportZoteroIn{
		Path: pubSQLite,
	})
	getRes, err := h.invoke(remoteCaller, "job.get", ops.JobGetIn{ID: pubOut.JobID})
	if err != nil {
		t.Fatalf("remote job.get on public import: %v", err)
	}
	var getOut ops.JobGetOut
	if err := json.Unmarshal(getRes.JSON, &getOut); err != nil {
		t.Fatalf("unmarshal getOut: %v", err)
	}
	if getOut.Job.Progress != nil && getOut.Job.Progress.Summary != nil {
		for _, forbidden := range []string{"paperIds", "preview", "warnings", "errors"} {
			if _, leaked := getOut.Job.Progress.Summary[forbidden]; leaked {
				t.Fatalf("M-R-09/M-R-10 violation: remote job.get leaked %q in progress.summary: %+v", forbidden, getOut.Job.Progress.Summary)
			}
		}
	}
}

// Regression: annotation.export-pdf forbids DataDir and LibraryDir (including
// other papers' managed PDFs) even with confirmOverwrite=true, honors requestId
// idempotency, enforces ScopeContent on annotation.import-pdf, and surfaces DB errors.
func TestPDFAnnotationOps_ConfinementRequestIDIdempotencyAndScopeContent(t *testing.T) {
	h := newZoteroTestHarness(t, 5*time.Second)

	pdf1 := filepath.Join(h.tmpDir, "paper1.pdf")
	pdf2 := filepath.Join(h.tmpDir, "paper2.pdf")
	data1 := samplePDFBytes(t)
	data2 := append(append([]byte(nil), data1...), []byte("\n% paper2-distinct\n")...)
	if err := os.WriteFile(pdf1, data1, 0o600); err != nil {
		t.Fatalf("write pdf1: %v", err)
	}
	if err := os.WriteFile(pdf2, data2, 0o600); err != nil {
		t.Fatalf("write pdf2: %v", err)
	}

	imp1Res, err := h.invoke(h.owner, "import.file", ops.ImportFileIn{Path: pdf1})
	if err != nil {
		t.Fatalf("import pdf1: %v", err)
	}
	var imp1 ops.ImportResultOut
	_ = json.Unmarshal(imp1Res.JSON, &imp1)
	att1ID := imp1.Items[0].AttachmentID

	imp2Res, err := h.invoke(h.owner, "import.file", ops.ImportFileIn{Path: pdf2})
	if err != nil {
		t.Fatalf("import pdf2: %v", err)
	}
	var imp2 ops.ImportResultOut
	_ = json.Unmarshal(imp2Res.JSON, &imp2)
	p2, err := h.c.Library.GetPaper(h.ctx, imp2.Items[0].PaperID)
	if err != nil {
		t.Fatalf("GetPaper p2: %v", err)
	}
	p2ManagedPath, err := files.ResolvePath(p2.Attachments[0], h.libDir)
	if err != nil {
		t.Fatalf("ResolvePath p2: %v", err)
	}
	p2OrigSHA := sha256File(t, p2ManagedPath)

	// 1. Cannot overwrite ANOTHER paper's managed PDF inside LibraryDir even with confirmOverwrite=true.
	if _, err := h.invoke(h.owner, "annotation.export-pdf", ops.AnnotationExportPDFIn{
		AttachmentID:     att1ID,
		DestPath:         p2ManagedPath,
		ConfirmOverwrite: true,
	}); err == nil || errs.FromError(err).Code != errs.CodeConflict {
		t.Fatalf("expected CodeConflict targeting another paper's managed PDF, got %v", err)
	}
	if sha256File(t, p2ManagedPath) != p2OrigSHA {
		t.Fatal("other paper's managed PDF was modified!")
	}

	// 2. Cannot export inside DataDir even with confirmOverwrite=true.
	if _, err := h.invoke(h.owner, "annotation.export-pdf", ops.AnnotationExportPDFIn{
		AttachmentID:     att1ID,
		DestPath:         filepath.Join(h.dataDir, "bad.pdf"),
		ConfirmOverwrite: true,
	}); err == nil || errs.FromError(err).Code != errs.CodeInvalidArgument {
		t.Fatalf("expected CodeInvalidArgument targeting DataDir, got %v", err)
	}

	// 3. requestId idempotency: retrying identical request replays 200 OK instead of 409 Conflict.
	exportDest := filepath.Join(h.tmpDir, "idempotent-export.pdf")
	expIn := ops.AnnotationExportPDFIn{
		WriteOpts:    ops.WriteOpts{RequestID: "exp-idem-1"},
		AttachmentID: att1ID,
		DestPath:     exportDest,
	}
	res1, err := h.invoke(h.owner, "annotation.export-pdf", expIn)
	if err != nil {
		t.Fatalf("1st export-pdf with requestId: %v", err)
	}
	res2, err := h.invoke(h.owner, "annotation.export-pdf", expIn)
	if err != nil {
		t.Fatalf("2nd export-pdf replay with same requestId failed: %v", err)
	}
	var out1, out2 ops.AnnotationExportPDFOut
	_ = json.Unmarshal(res1.JSON, &out1)
	_ = json.Unmarshal(res2.JSON, &out2)
	if out1.BytesWritten != out2.BytesWritten || out1.DestPath != out2.DestPath {
		t.Fatalf("idempotent replay mismatch: out1=%+v out2=%+v", out1, out2)
	}
	// Reusing same requestId with different DestPath must return CodeRequestIDConflict.
	expInDiff := expIn
	expInDiff.DestPath = filepath.Join(h.tmpDir, "other-export.pdf")
	if _, err := h.invoke(h.owner, "annotation.export-pdf", expInDiff); err == nil || errs.FromError(err).Code != errs.CodeRequestIDConflict {
		t.Fatalf("expected CodeRequestIDConflict for reused requestId with different input, got %v", err)
	}

	// 4. annotation.import-pdf requires op.ScopeContent.
	noContentCaller := h.owner
	noContentCaller.Scopes = op.NewScopes(op.ScopeRead, op.ScopeWrite)
	if _, err := h.invoke(noContentCaller, "annotation.import-pdf", ops.AnnotationImportPDFIn{
		WriteOpts:    ops.WriteOpts{DryRun: true},
		AttachmentID: att1ID,
	}); err == nil || errs.FromError(err).Code != errs.CodeInsufficientScope {
		t.Fatalf("expected CodeInsufficientScope without ScopeContent on annotation.import-pdf, got %v", err)
	}

	// 5. DB update error on linked source overwrite must be surfaced and original PDF restored.
	linkedSrc := filepath.Join(h.tmpDir, "external-linked-overwrite.pdf")
	linkedBytes := append(append([]byte(nil), data1...), []byte("\n% linked-overwrite\n")...)
	if err := os.WriteFile(linkedSrc, linkedBytes, 0o600); err != nil {
		t.Fatalf("write linkedSrc: %v", err)
	}
	origLinkedSHA := sha256File(t, linkedSrc)
	impLinkedRes, err := h.invoke(h.owner, "import.file", ops.ImportFileIn{Path: linkedSrc, LinkMode: model.LinkLinked})
	if err != nil {
		t.Fatalf("import linkedSrc: %v", err)
	}
	var impLinked ops.ImportResultOut
	_ = json.Unmarshal(impLinkedRes.JSON, &impLinked)
	linkedAttID := impLinked.Items[0].AttachmentID

	if _, err := h.c.DB.Writer().ExecContext(h.ctx, `
		CREATE TRIGGER fail_att_update BEFORE UPDATE ON attachments
		BEGIN
			SELECT RAISE(ABORT, 'simulated db write failure');
		END;
	`); err != nil {
		t.Fatalf("create failing trigger: %v", err)
	}
	_, dbFailErr := h.invoke(h.owner, "annotation.export-pdf", ops.AnnotationExportPDFIn{
		AttachmentID:     linkedAttID,
		DestPath:         linkedSrc,
		ConfirmOverwrite: true,
	})
	_, _ = h.c.DB.Writer().ExecContext(h.ctx, `DROP TRIGGER IF EXISTS fail_att_update`)
	if dbFailErr == nil {
		t.Fatal("expected DB error to be surfaced when attachments update fails")
	}
	if gotSHA := sha256File(t, linkedSrc); gotSHA != origLinkedSHA {
		t.Fatalf("original linked PDF was not restored after DB failure: got=%s want=%s", gotSHA, origLinkedSHA)
	}
}

// Regression: uncheckpointed WAL writes between Preview and Commit must invalidate planToken.
func TestImportZotero_WALMutationInvalidatesPlanToken(t *testing.T) {
	h := newZoteroTestHarness(t, 5*time.Second)
	zotDir := filepath.Join(h.tmpDir, "zot-wal")
	sqlitePath := seedZoteroDB(t, zotDir, `
INSERT INTO items VALUES (100, 2, '2024-01-01 00:00:00', '2024-01-01 00:00:00', 1, 'WAL_1');
INSERT INTO itemDataValues VALUES (1, 'Initial WAL Paper'), (2, '2024');
INSERT INTO itemData VALUES (100, 1, 1), (100, 2, 2);
`)

	liveDB, err := sql.Open("sqlite", sqlitePath)
	if err != nil {
		t.Fatalf("open live wal db: %v", err)
	}
	defer liveDB.Close()
	if _, err := liveDB.Exec(`PRAGMA journal_mode = WAL; PRAGMA wal_autocheckpoint = 0;`); err != nil {
		t.Fatalf("enable wal: %v", err)
	}

	dryRes, err := h.invoke(h.owner, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		Path:      sqlitePath,
	})
	if err != nil {
		t.Fatalf("dryRun before WAL write: %v", err)
	}
	var dryOut ops.ImportZoteroOut
	_ = json.Unmarshal(dryRes.JSON, &dryOut)

	// Write an uncheckpointed row into the WAL while liveDB stays open.
	if _, err := liveDB.Exec(`
		INSERT INTO items VALUES (101, 2, '2024-01-02 00:00:00', '2024-01-02 00:00:00', 1, 'WAL_2');
		INSERT INTO itemDataValues VALUES (3, 'Added In WAL');
		INSERT INTO itemData VALUES (101, 1, 3);
	`); err != nil {
		t.Fatalf("write WAL row: %v", err)
	}

	if _, err := h.invoke(h.owner, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{PlanToken: dryOut.PlanToken},
		Path:      sqlitePath,
	}); err == nil || errs.FromError(err).Code != errs.CodePlanChanged {
		t.Fatalf("expected CodePlanChanged after uncheckpointed WAL write, got %v", err)
	}
}

// Regression: 5,000-item synthetic Zotero 7 metadata import must
// preview quickly, support responsive cancellation, and commit all 5,000 items
// well under 60 seconds without spawning 5,000 live embed jobs mid-import.
func TestImportZotero_LargeLibrary5000ItemsPerformanceAndCancel(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 5,000-item benchmark in -short mode")
	}
	if raceEnabled {
		t.Skip("5,000-item import is a wall-clock budget (30s); the race detector slows SQLite ~30x, so it runs in the normal build only")
	}

	const totalItems = 5000
	zotDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(zotDir); err == nil {
		zotDir = resolved
	}
	sqlitePath := filepath.Join(zotDir, "zotero.sqlite")
	seedStart := time.Now()
	db, err := sql.Open("sqlite", sqlitePath)
	if err != nil {
		t.Fatalf("open 5k zotero db: %v", err)
	}
	if _, err := db.Exec(zoteroTestBaseSchema); err != nil {
		_ = db.Close()
		t.Fatalf("seed 5k schema: %v", err)
	}
	tx, err := db.Begin()
	if err != nil {
		_ = db.Close()
		t.Fatalf("begin 5k seed tx: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO collections VALUES (10, 'Bench', NULL, 1, 'COL_BENCH')`); err != nil {
		t.Fatalf("insert col: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO tags VALUES (1, 'BenchTag')`); err != nil {
		t.Fatalf("insert tag: %v", err)
	}
	stmtItem, _ := tx.Prepare(`INSERT INTO items VALUES (?, 2, '2024-01-01 00:00:00', '2024-01-01 00:00:00', 1, ?)`)
	stmtVal, _ := tx.Prepare(`INSERT INTO itemDataValues VALUES (?, ?)`)
	stmtData, _ := tx.Prepare(`INSERT INTO itemData VALUES (?, ?, ?)`)
	stmtCreator, _ := tx.Prepare(`INSERT INTO creators VALUES (?, ?, ?, 0)`)
	stmtIC, _ := tx.Prepare(`INSERT INTO itemCreators VALUES (?, ?, 1, 0)`)
	stmtCI, _ := tx.Prepare(`INSERT INTO collectionItems VALUES (10, ?, ?)`)
	stmtIT, _ := tx.Prepare(`INSERT INTO itemTags VALUES (?, 1, 0)`)

	for i := 1; i <= totalItems; i++ {
		key := fmt.Sprintf("ZK%06d", i)
		_, _ = stmtItem.Exec(i, key)
		vTitle := i*3 - 2
		vYear := i*3 - 1
		vDOI := i * 3
		_, _ = stmtVal.Exec(vTitle, fmt.Sprintf("Synthetic Benchmark Paper %04d", i))
		_, _ = stmtVal.Exec(vYear, fmt.Sprintf("%d", 2000+(i%25)))
		_, _ = stmtVal.Exec(vDOI, fmt.Sprintf("10.5555/bench.%06d", i))
		_, _ = stmtData.Exec(i, 1, vTitle)
		_, _ = stmtData.Exec(i, 2, vYear)
		_, _ = stmtData.Exec(i, 3, vDOI)
		_, _ = stmtCreator.Exec(i, fmt.Sprintf("Alice%d", i%500), fmt.Sprintf("Smith%d", i))
		_, _ = stmtIC.Exec(i, i)
		_, _ = stmtCI.Exec(i, i)
		_, _ = stmtIT.Exec(i)
	}
	for _, s := range []*sql.Stmt{stmtItem, stmtVal, stmtData, stmtCreator, stmtIC, stmtCI, stmtIT} {
		_ = s.Close()
	}
	if err := tx.Commit(); err != nil {
		_ = db.Close()
		t.Fatalf("commit 5k seed: %v", err)
	}
	_ = db.Close()
	t.Logf("Seeded %d-item Zotero 7 SQLite DB in %v", totalItems, time.Since(seedStart))

	// Part 1: Preview + responsive cancel check.
	hCancel := newZoteroTestHarness(t, 50*time.Millisecond)
	dryStart := time.Now()
	dryRes, err := hCancel.invoke(hCancel.owner, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		Path:      sqlitePath,
	})
	if err != nil {
		t.Fatalf("5k dryRun: %v", err)
	}
	dryElapsed := time.Since(dryStart)
	var dryOut ops.ImportZoteroOut
	_ = json.Unmarshal(dryRes.JSON, &dryOut)
	t.Logf("5,000-item dryRun took %v (total=%d toImport=%d previewLen=%d truncated=%v)",
		dryElapsed, dryOut.Counts.TotalItems, dryOut.Counts.ToImport, len(dryOut.Preview), dryOut.PreviewTruncated)
	if dryOut.Counts.TotalItems != totalItems || dryOut.Counts.ToImport != totalItems || !dryOut.PreviewTruncated {
		t.Fatalf("unexpected 5k dryRun counts: %+v truncated=%v", dryOut.Counts, dryOut.PreviewTruncated)
	}

	commitRes, err := hCancel.invoke(hCancel.owner, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{PlanToken: dryOut.PlanToken},
		Path:      sqlitePath,
	})
	if err != nil {
		t.Fatalf("5k async commit: %v", err)
	}
	if commitRes.Accepted {
		var ref op.JobRef
		_ = json.Unmarshal(commitRes.JSON, &ref)
		cancelStart := time.Now()
		if _, err := hCancel.invoke(hCancel.owner, "job.cancel", ops.JobCancelIn{ID: ref.JobID}); err != nil {
			t.Fatalf("job.cancel 5k: %v", err)
		}
		waitRes, err := hCancel.invoke(hCancel.owner, "job.wait", ops.JobWaitIn{ID: ref.JobID, TimeoutMs: 10_000})
		if err != nil {
			t.Fatalf("job.wait after cancel: %v", err)
		}
		var waitOut ops.JobWaitOut
		_ = json.Unmarshal(waitRes.JSON, &waitOut)
		t.Logf("5k cancel wait finished in %v (status=%s)", time.Since(cancelStart), waitOut.Job.Status)
		if !waitOut.Completed || (waitOut.Job.Status != model.JobCanceled && waitOut.Job.Status != model.JobDone) {
			t.Fatalf("expected canceled/done after cancel, got %+v", waitOut.Job)
		}
	}

	// Part 2: Full 5,000-item metadata import to completion well under 60s.
	hFull := newZoteroTestHarness(t, 200*time.Millisecond)
	dryFullRes, err := hFull.invoke(hFull.owner, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		Path:      sqlitePath,
	})
	if err != nil {
		t.Fatalf("5k full dryRun: %v", err)
	}
	var dryFull ops.ImportZoteroOut
	_ = json.Unmarshal(dryFullRes.JSON, &dryFull)

	fullStart := time.Now()
	fullCommitRes, err := hFull.invoke(hFull.owner, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{PlanToken: dryFull.PlanToken},
		Path:      sqlitePath,
	})
	if err != nil {
		t.Fatalf("5k full commit: %v", err)
	}
	var finalCounts ops.ZoteroImportCounts
	if fullCommitRes.Accepted {
		var ref op.JobRef
		_ = json.Unmarshal(fullCommitRes.JSON, &ref)
		waitRes, err := hFull.invoke(hFull.owner, "job.wait", ops.JobWaitIn{ID: ref.JobID, TimeoutMs: 55_000})
		if err != nil {
			t.Fatalf("5k job.wait: %v", err)
		}
		var waitOut ops.JobWaitOut
		_ = json.Unmarshal(waitRes.JSON, &waitOut)
		if !waitOut.Completed || waitOut.TimedOut || waitOut.Job == nil || waitOut.Job.Status != model.JobDone {
			t.Fatalf("5,000-item import did not finish in time: completed=%v timedOut=%v job=%+v", waitOut.Completed, waitOut.TimedOut, waitOut.Job)
		}
		raw, _ := json.Marshal(waitOut.Job.Progress.Summary)
		var out ops.ImportZoteroOut
		_ = json.Unmarshal(raw, &out)
		finalCounts = out.Counts
	} else {
		var out ops.ImportZoteroOut
		_ = json.Unmarshal(fullCommitRes.JSON, &out)
		finalCounts = out.Counts
	}
	fullElapsed := time.Since(fullStart)
	t.Logf("5,000-item full metadata import completed in %v (imported=%d failed=%d)",
		fullElapsed, finalCounts.Imported, finalCounts.Failed)

	if finalCounts.Imported != totalItems || finalCounts.Failed != 0 {
		t.Fatalf("expected %d imported / 0 failed, got %+v", totalItems, finalCounts)
	}
	if fullElapsed >= 30*time.Second {
		t.Fatalf("5,000-item import too slow: %v (want well under 60s)", fullElapsed)
	}

	// Verify we did NOT enqueue 5,000 individual embed jobs during import (deferred to reconcile_embed).
	var embedJobCount int
	if err := hFull.c.DB.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM river_job WHERE kind = ?`, pipeline.KindEmbed).Scan(&embedJobCount); err != nil {
		t.Fatalf("count embed jobs: %v", err)
	}
	if embedJobCount != 0 {
		t.Fatalf("expected 0 per-paper embed jobs enqueued during bulk Zotero import, got %d", embedJobCount)
	}
}

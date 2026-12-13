package wire_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
)

type zoteroTestHarness struct {
	t        *testing.T
	ctx      context.Context
	tmpDir   string
	dataDir  string
	libDir   string
	devStore *device.Store
	c        *wire.Container
	reg      *op.Registry
	owner    op.Caller
	libB     device.LibraryBinding
}

func newZoteroTestHarness(t *testing.T, shortWait time.Duration) *zoteroTestHarness {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = resolved
	}
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")

	bus := event.NewBus(event.Options{})
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	devStore, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	secStore := secret.NewStore(secret.NewMemoryBackend())
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		AppVersion: "1.0.0-test",
		Config:     cfgMgr,
		Device:     devStore,
		Secrets:    secStore,
		Events:     bus,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := c.Sched.Start(ctx); err != nil {
		t.Fatalf("Sched.Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	// Register a second distinct library in device.db to test cross-library isolation.
	libB, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "secondary-private",
		LibraryUUID:   "01950000-0000-7000-8000-0000000000bb",
		DBPath:        filepath.Join(tmp, "other-lib", "armari.db"),
		AttachmentDir: filepath.Join(tmp, "other-lib", "files"),
		NetworkMode:   device.NetworkOffline,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary B: %v", err)
	}

	reg := op.NewRegistry()
	if err := c.RegisterOps(ctx, reg, wire.OpsDepsOptions{
		AppVersion:        "1.0.0-test",
		AllowedImportDirs: []string{tmp},
		ShortWait:         shortWait,
	}); err != nil {
		t.Fatalf("RegisterOps: %v", err)
	}

	owner := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    c.LibraryID,
		Principal:    "owner",
		ClientID:     "zotero-test",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}

	return &zoteroTestHarness{
		t:        t,
		ctx:      ctx,
		tmpDir:   tmp,
		dataDir:  dataDir,
		libDir:   libDir,
		devStore: devStore,
		c:        c,
		reg:      reg,
		owner:    owner,
		libB:     libB,
	}
}

func (h *zoteroTestHarness) invoke(caller op.Caller, name string, req any) (op.InvokeResult, error) {
	h.t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		h.t.Fatalf("marshal %s: %v", name, err)
	}
	return h.reg.Invoke(h.ctx, caller, name, raw)
}

func samplePDFBytes(t *testing.T) []byte {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		cand := filepath.Join(dir, "testdata", "pdf", "sample_paper.pdf")
		if data, rErr := os.ReadFile(cand); rErr == nil {
			return data
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate testdata/pdf/sample_paper.pdf")
		}
		dir = parent
	}
}

func sha256File(t *testing.T, p string) string {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("open %s: %v", p, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatalf("hash %s: %v", p, err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func buildRealZotero7Fixture(t *testing.T, zotDir string, pdfBytes []byte) string {
	t.Helper()
	attDir := filepath.Join(zotDir, "storage", "ZATT0001")
	if err := os.MkdirAll(attDir, 0o755); err != nil {
		t.Fatalf("mkdir zotero storage: %v", err)
	}
	if err := os.WriteFile(filepath.Join(attDir, "attention.pdf"), pdfBytes, 0o600); err != nil {
		t.Fatalf("write zotero pdf: %v", err)
	}

	sqlitePath := filepath.Join(zotDir, "zotero.sqlite")
	db, err := sql.Open("sqlite", sqlitePath)
	if err != nil {
		t.Fatalf("open zotero fixture sqlite: %v", err)
	}
	defer db.Close()

	schema := `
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
INSERT INTO itemTypes VALUES (1, 'conferencePaper'), (2, 'journalArticle'), (3, 'attachment'), (4, 'note'), (5, 'annotation');
INSERT INTO fields VALUES
	(1, 'title'), (2, 'date'), (3, 'DOI'), (4, 'proceedingsTitle'),
	(5, 'publicationTitle'), (6, 'abstractNote'), (7, 'extra'), (8, 'language');
INSERT INTO creatorTypes VALUES (1, 'author');

-- Collections: AI -> Transformers
INSERT INTO collections VALUES (10, 'AI', NULL, 1, 'COL_AI');
INSERT INTO collections VALUES (11, 'Transformers', 10, 1, 'COL_TR');

-- Tags with color
INSERT INTO tags VALUES (1, 'Transformer'), (2, 'Attention');
INSERT INTO syncedSettings VALUES ('tagColors', 1, '[{"name":"Transformer","color":"#ff6666"}]');

-- Item 1: Attention Is All You Need (with PDF, HTML note, Zotero 7 annotation)
INSERT INTO items VALUES (100, 1, '2024-01-10 10:00:00', '2024-01-11 10:00:00', 1, 'ZITEM001');
INSERT INTO itemDataValues VALUES
	(1, 'Attention Is All You Need'),
	(2, '2017-12-06'),
	(3, '10.48550/arXiv.1706.03762'),
	(4, 'NeurIPS'),
	(5, 'We propose a new simple network architecture, the Transformer.'),
	(6, 'Citation Key: vaswani2017attention');
INSERT INTO itemData VALUES (100,1,1),(100,2,2),(100,3,3),(100,4,4),(100,6,5),(100,7,6);
INSERT INTO creators VALUES (1, 'Ashish', 'Vaswani', 0);
INSERT INTO itemCreators VALUES (100, 1, 1, 0);
INSERT INTO collectionItems VALUES (11, 100, 0);
INSERT INTO itemTags VALUES (100, 1, 0), (100, 2, 1);

-- Child Note on Item 1
INSERT INTO items VALUES (101, 4, '2024-01-12 08:00:00', '2024-01-12 08:00:00', 1, 'ZNOTE001');
INSERT INTO itemNotes VALUES (101, 100, '<h1>Summary</h1><p>Self-attention replaces recurrence.</p><script>alert(1)</script>', 'Summary');

-- Child Stored PDF Attachment on Item 1
INSERT INTO items VALUES (102, 3, '2024-01-10 10:00:00', '2024-01-10 10:00:00', 1, 'ZATT0001');
INSERT INTO itemAttachments VALUES (102, 100, 0, 'application/pdf', 'storage:attention.pdf');

-- Child Missing PDF Attachment on Item 1 (to exercise missingAttachments warning)
INSERT INTO items VALUES (103, 3, '2024-01-10 10:00:00', '2024-01-10 10:00:00', 1, 'ZATT_MIS');
INSERT INTO itemAttachments VALUES (103, 100, 0, 'application/pdf', 'storage:missing.pdf');

-- Zotero 7 Annotation on ZATT0001
INSERT INTO items VALUES (104, 5, '2024-01-13 09:00:00', '2024-01-13 09:00:00', 1, 'ZANN0001');
INSERT INTO itemAnnotations VALUES (
	104, 102, 1, 'Alice', 'The Transformer relies entirely on self-attention.',
	'Key architectural insight', '#ffd400', '1', '00000|000100|00050',
	'{"pageIndex":0,"rects":[[72,680,320,700]]}', 0
);

-- Item 2: Chinese paper (no PDF, tests CJK metadata + conflict detection when pre-seeded)
INSERT INTO items VALUES (200, 2, '2024-02-01 10:00:00', '2024-02-01 10:00:00', 1, 'ZITEM002');
INSERT INTO itemDataValues VALUES
	(10, '基于大语言模型的文献检索方法'),
	(11, '2024-05-01'),
	(12, '10.1234/zh-llm-2024'),
	(13, '计算机学报');
INSERT INTO itemData VALUES (200,1,10),(200,2,11),(200,3,12),(200,5,13);
INSERT INTO creators VALUES (2, '明', '张', 0);
INSERT INTO itemCreators VALUES (200, 2, 1, 0);
INSERT INTO collectionItems VALUES (10, 200, 0);
INSERT INTO itemTags VALUES (200, 1, 0);
`
	if _, err := db.Exec(schema); err != nil {
		t.Fatalf("seed zotero fixture sqlite: %v", err)
	}
	return sqlitePath
}

func TestImportZotero_DryRunCommitConflictCancelAndLibraryBinding(t *testing.T) {
	h := newZoteroTestHarness(t, 10*time.Second)

	// Pre-seed one paper with matching DOI to exercise conflict detection.
	year2024 := 2024
	if err := h.c.Library.CreatePaper(h.ctx, &model.Paper{
		Status: model.StatusOK,
		Type:   "article",
		Title:  "基于大语言模型的文献检索方法",
		Year:   &year2024,
		DOI:    "10.1234/zh-llm-2024",
	}); err != nil {
		t.Fatalf("seed conflict paper: %v", err)
	}

	zotDir := filepath.Join(h.tmpDir, "zotero-data")
	sqlitePath := buildRealZotero7Fixture(t, zotDir, samplePDFBytes(t))
	beforeHash := sha256File(t, sqlitePath)

	// 1. Dry-run preview returns counts, conflict details, missing attachment count, and planToken without writing.
	dryRes, err := h.invoke(h.owner, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		Path:      sqlitePath,
	})
	if err != nil {
		t.Fatalf("import.zotero dryRun: %v", err)
	}
	var dryOut ops.ImportZoteroOut
	if err := json.Unmarshal(dryRes.JSON, &dryOut); err != nil {
		t.Fatalf("unmarshal dryRun: %v", err)
	}
	if !dryOut.DryRun || dryOut.PlanToken == "" {
		t.Fatalf("expected dryRun=true with planToken, got %+v", dryOut)
	}
	if dryOut.Counts.TotalItems != 2 || dryOut.Counts.ToImport != 1 || dryOut.Counts.Conflicts != 1 || dryOut.Counts.Skipped != 1 {
		t.Fatalf("unexpected dry-run counts: %+v", dryOut.Counts)
	}
	if dryOut.Counts.Collections != 2 || dryOut.Counts.Tags != 2 || dryOut.Counts.Notes != 1 || dryOut.Counts.Attachments != 1 || dryOut.Counts.MissingAttachments != 1 || dryOut.Counts.Annotations != 1 {
		t.Fatalf("unexpected dry-run metadata counts: %+v", dryOut.Counts)
	}
	var sawConflict bool
	for _, row := range dryOut.Preview {
		if row.Status == "conflict" && row.Reason == "duplicate_doi" {
			sawConflict = true
		}
	}
	if !sawConflict {
		t.Fatalf("expected duplicate_doi conflict row in preview, got %+v", dryOut.Preview)
	}

	// Verify DB still has only the 1 pre-seeded paper after dry-run.
	if papers, _, _ := h.c.Library.List(h.ctx, "", library.SortAddedDesc, 0, 20); len(papers) != 1 {
		t.Fatalf("dry-run mutated library: paper count = %d, want 1", len(papers))
	}

	// 2. PlanToken mismatch fails closed with CodePlanChanged.
	if _, err := h.invoke(h.owner, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{PlanToken: "stale-plan-token"},
		Path:      sqlitePath,
	}); err == nil || errs.FromError(err).Code != errs.CodePlanChanged {
		t.Fatalf("expected CodePlanChanged for mismatched planToken, got %v", err)
	}

	// 3. Commit with planToken executes via River worker and persists folders, colored tags, paper, notes, attachment, and Zotero 7 annotations.
	commitRes, err := h.invoke(h.owner, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{PlanToken: dryOut.PlanToken, RequestID: "zot-commit-1"},
		Path:      sqlitePath,
	})
	if err != nil {
		t.Fatalf("import.zotero commit: %v", err)
	}
	var commitOut ops.ImportZoteroOut
	if err := json.Unmarshal(commitRes.JSON, &commitOut); err != nil {
		t.Fatalf("unmarshal commitOut: %v", err)
	}
	if commitOut.Counts.Imported != 1 || commitOut.Counts.Skipped != 1 || commitOut.Counts.Conflicts != 1 || commitOut.Counts.Failed != 0 {
		t.Fatalf("unexpected commit counts: %+v", commitOut.Counts)
	}
	if commitOut.Counts.Collections != 2 || commitOut.Counts.Notes != 1 || commitOut.Counts.Attachments != 1 || commitOut.Counts.Annotations != 1 {
		t.Fatalf("unexpected commit secondary counts: %+v", commitOut.Counts)
	}
	if len(commitOut.PaperIDs) != 1 {
		t.Fatalf("expected 1 imported paper ID, got %+v", commitOut.PaperIDs)
	}

	// Source zotero.sqlite must NEVER be modified.
	if afterHash := sha256File(t, sqlitePath); afterHash != beforeHash {
		t.Fatalf("zotero.sqlite modified during import! before=%s after=%s", beforeHash, afterHash)
	}

	// Verify persisted paper, attachment, note, annotation, nested collection, and colored tag.
	importedPaper, err := h.c.Library.GetPaper(h.ctx, commitOut.PaperIDs[0])
	if err != nil {
		t.Fatalf("GetPaper imported: %v", err)
	}
	if importedPaper.Title != "Attention Is All You Need" || importedPaper.CitationKey != "vaswani2017attention" {
		t.Fatalf("unexpected imported paper: title=%q citekey=%q", importedPaper.Title, importedPaper.CitationKey)
	}
	notes, err := h.c.Library.ListNotes(h.ctx, importedPaper.ID)
	if err != nil || len(notes) != 1 || strings.Contains(notes[0].BodyMD, "<script>") {
		t.Fatalf("unexpected imported notes: len=%d err=%v notes=%+v", len(notes), err, notes)
	}
	atts := importedPaper.Attachments
	if len(atts) != 2 {
		t.Fatalf("unexpected imported attachments: len=%d", len(atts))
	}
	var okAttID string
	var missingCount int
	for _, a := range atts {
		switch a.State {
		case model.StateOK:
			okAttID = a.ID
		case model.StateMissing:
			missingCount++
		}
	}
	if okAttID == "" || missingCount != 1 {
		t.Fatalf("expected 1 ok and 1 missing attachment, got %+v", atts)
	}
	anns, err := library.ListAnnotationsByAttachmentQuery(h.ctx, h.c.DB.Reader(), okAttID)
	if err != nil || len(anns) != 1 || anns[0].Comment != "Key architectural insight" {
		t.Fatalf("unexpected imported Zotero 7 annotations: len=%d err=%v anns=%+v", len(anns), err, anns)
	}
	// Verify job record carries progress metadata.
	if commitOut.JobID != "" {
		jRes, jErr := h.invoke(h.owner, "job.get", ops.JobGetIn{ID: commitOut.JobID})
		if jErr != nil {
			t.Fatalf("job.get(%s): %v", commitOut.JobID, jErr)
		}
		var jOut ops.JobGetOut
		if err := json.Unmarshal(jRes.JSON, &jOut); err != nil {
			t.Fatalf("unmarshal job.get: %v", err)
		}
		if jOut.Job.Kind != model.JobImportZotero || jOut.Job.Status != model.JobDone || jOut.Job.Progress == nil {
			t.Fatalf("unexpected completed zotero job: %+v", jOut.Job)
		}
	}

	// 4. Zotero CSV dry-run & commit.
	csvPath := filepath.Join(h.tmpDir, "export.csv")
	csvContent := "Key,Item Type,Publication Year,Author,Title,Publication Title,DOI,Manual Tags,Collections\n" +
		"CSV001,journalArticle,2023,\"Doe, Jane\",CSV Imported Paper,Nature,10.5555/csv-2023,vision,AI/Vision\n"
	if err := os.WriteFile(csvPath, []byte(csvContent), 0o600); err != nil {
		t.Fatalf("write csv: %v", err)
	}
	csvRes, err := h.invoke(h.owner, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{RequestID: "zot-csv-1"},
		Path:      csvPath,
	})
	if err != nil {
		t.Fatalf("import.zotero csv: %v", err)
	}
	var csvOut ops.ImportZoteroOut
	if err := json.Unmarshal(csvRes.JSON, &csvOut); err != nil {
		t.Fatalf("unmarshal csvOut: %v", err)
	}
	if csvOut.Source != "zotero-csv" || csvOut.Counts.Imported != 1 {
		t.Fatalf("unexpected CSV import result: %+v", csvOut)
	}

	// 5. Long-running async return + job.cancel works cleanly when queue is paused.
	if _, err := h.invoke(h.owner, "job.pause", ops.JobPauseIn{}); err != nil {
		t.Fatalf("job.pause: %v", err)
	}
	shortH := op.NewRegistry()
	if err := h.c.RegisterOps(h.ctx, shortH, wire.OpsDepsOptions{
		AppVersion:        "1.0.0-test",
		AllowedImportDirs: []string{h.tmpDir},
		ShortWait:         50 * time.Millisecond,
	}); err != nil {
		t.Fatalf("RegisterOps shortWait: %v", err)
	}
	rawAsync, _ := json.Marshal(ops.ImportZoteroIn{
		WriteOpts:      ops.WriteOpts{RequestID: "zot-cancel-1"},
		Path:           csvPath,
		ConflictPolicy: "keep_both",
	})
	asyncRes, err := shortH.Invoke(h.ctx, h.owner, "import.zotero", rawAsync)
	if err != nil {
		t.Fatalf("import.zotero async while paused: %v", err)
	}
	if !asyncRes.Accepted {
		t.Fatalf("expected Accepted=true while queue paused, got %s", string(asyncRes.JSON))
	}
	var jobRef op.JobRef
	if err := json.Unmarshal(asyncRes.JSON, &jobRef); err != nil || jobRef.JobID == "" {
		t.Fatalf("expected JobRef with jobId, got %s", string(asyncRes.JSON))
	}
	cancelRes, err := h.invoke(h.owner, "job.cancel", ops.JobCancelIn{ID: jobRef.JobID})
	if err != nil {
		t.Fatalf("job.cancel(%s): %v", jobRef.JobID, err)
	}
	var cancelOut ops.JobActionOut
	if err := json.Unmarshal(cancelRes.JSON, &cancelOut); err != nil || cancelOut.Job == nil || cancelOut.Job.Status != model.JobCanceled {
		t.Fatalf("expected canceled job, got %+v", cancelOut)
	}
	_, _ = h.invoke(h.owner, "job.resume", ops.JobResumeIn{})

	// 6. Caller library binding & remote locality enforcement.
	if _, err := h.invoke(h.owner, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		LibraryID: h.libB.Name,
		Path:      sqlitePath,
	}); err == nil || errs.FromError(err).Code != errs.CodePolicyDenied {
		t.Fatalf("expected CodePolicyDenied for cross-library libraryId, got %v", err)
	}

	wrongCaller := h.owner
	wrongCaller.LibraryID = h.libB.ID
	if _, err := h.invoke(wrongCaller, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		Path:      sqlitePath,
	}); err == nil || errs.FromError(err).Code != errs.CodePolicyDenied {
		t.Fatalf("expected CodePolicyDenied for cross-library caller.LibraryID, got %v", err)
	}

	if _, err := h.invoke(h.owner, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		LibraryID: "nonexistent-library-id",
		Path:      sqlitePath,
	}); err == nil || errs.FromError(err).Code != errs.CodeNotFound {
		t.Fatalf("expected CodeNotFound for unknown libraryId, got %v", err)
	}

	remoteCaller := h.owner
	remoteCaller.Transport = op.TransportHTTP
	remoteCaller.Locality = op.LocalityRemote
	remoteCaller.Host = op.HostCapabilities{}
	if _, err := h.invoke(remoteCaller, "import.zotero", ops.ImportZoteroIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		Path:      sqlitePath,
	}); err == nil || errs.FromError(err).Code != errs.CodePolicyDenied {
		t.Fatalf("expected CodePolicyDenied for remote import.zotero, got %v", err)
	}
}

func TestPDFAnnotationOps_ImportExportOverwriteGuardLibraryBindingAndHTTPMCP(t *testing.T) {
	h := newZoteroTestHarness(t, 5*time.Second)

	// Import a real PDF paper into the library.
	srcPDF := filepath.Join(h.tmpDir, "source.pdf")
	if err := os.WriteFile(srcPDF, samplePDFBytes(t), 0o600); err != nil {
		t.Fatalf("write sample pdf: %v", err)
	}
	impRes, err := h.invoke(h.owner, "import.file", ops.ImportFileIn{Path: srcPDF})
	if err != nil {
		t.Fatalf("import.file: %v", err)
	}
	var impOut ops.ImportResultOut
	if err := json.Unmarshal(impRes.JSON, &impOut); err != nil || len(impOut.Items) != 1 {
		t.Fatalf("unmarshal import.file: %v", err)
	}
	att1ID := impOut.Items[0].AttachmentID
	paper1ID := impOut.Items[0].PaperID

	// Create 2 annotations on paper 1.
	for _, in := range []ops.AnnotationCreateIn{
		{
			AttachmentID: att1ID,
			Type:         "highlight",
			Text:         "Important theorem",
			Comment:      "Check proof",
			Color:        "yellow",
			Page:         1,
			Rects:        []model.Rect{{72, 100, 300, 120}},
		},
		{
			AttachmentID: att1ID,
			Type:         "note",
			Comment:      "中文批注测试",
			Color:        "blue",
			Page:         1,
			Rects:        []model.Rect{{120, 220, 144, 244}},
		},
	} {
		if _, err := h.invoke(h.owner, "annotation.create", in); err != nil {
			t.Fatalf("annotation.create: %v", err)
		}
	}

	p1, err := h.c.Library.GetPaper(h.ctx, paper1ID)
	if err != nil || len(p1.Attachments) != 1 {
		t.Fatalf("GetPaper(%s): err=%v atts=%d", paper1ID, err, len(p1.Attachments))
	}
	managedSrcPath, err := files.ResolvePath(p1.Attachments[0], h.libDir)
	if err != nil {
		t.Fatalf("ResolvePath: %v", err)
	}
	origManagedSHA := sha256File(t, managedSrcPath)

	// 1. Export to NEW file (dry-run then commit).
	exportedPath := filepath.Join(h.tmpDir, "exported-copy.pdf")
	dryExpRes, err := h.invoke(h.owner, "annotation.export-pdf", ops.AnnotationExportPDFIn{
		WriteOpts:    ops.WriteOpts{DryRun: true},
		AttachmentID: att1ID,
		DestPath:     exportedPath,
	})
	if err != nil {
		t.Fatalf("annotation.export-pdf dryRun: %v", err)
	}
	var dryExp ops.AnnotationExportPDFOut
	if err := json.Unmarshal(dryExpRes.JSON, &dryExp); err != nil {
		t.Fatalf("unmarshal dryExp: %v", err)
	}
	if !dryExp.DryRun || dryExp.AnnotationCount != 2 || dryExp.WouldOverwriteExisting || dryExp.WouldOverwriteSource {
		t.Fatalf("unexpected dry-run export output: %+v", dryExp)
	}

	expRes, err := h.invoke(h.owner, "annotation.export-pdf", ops.AnnotationExportPDFIn{
		WriteOpts:    ops.WriteOpts{PlanToken: dryExp.PlanToken},
		AttachmentID: att1ID,
		DestPath:     exportedPath,
	})
	if err != nil {
		t.Fatalf("annotation.export-pdf commit: %v", err)
	}
	var expOut ops.AnnotationExportPDFOut
	if err := json.Unmarshal(expRes.JSON, &expOut); err != nil {
		t.Fatalf("unmarshal expOut: %v", err)
	}
	if expOut.AnnotationCount != 2 || expOut.BytesWritten <= 0 {
		t.Fatalf("unexpected export output: %+v", expOut)
	}
	if sha256File(t, managedSrcPath) != origManagedSHA {
		t.Fatal("source managed PDF was modified during export to copy")
	}

	// 2. Never overwrite existing destination or source PDF without confirmOverwrite=true.
	if _, err := h.invoke(h.owner, "annotation.export-pdf", ops.AnnotationExportPDFIn{
		AttachmentID: att1ID,
		DestPath:     exportedPath,
	}); err == nil || errs.FromError(err).Code != errs.CodeConflict {
		t.Fatalf("expected CodeConflict overwriting existing dest without confirmOverwrite, got %v", err)
	}
	if _, err := h.invoke(h.owner, "annotation.export-pdf", ops.AnnotationExportPDFIn{
		AttachmentID: att1ID,
		DestPath:     managedSrcPath,
	}); err == nil || errs.FromError(err).Code != errs.CodeConflict {
		t.Fatalf("expected CodeConflict overwriting source PDF without confirmOverwrite, got %v", err)
	}
	if sha256File(t, managedSrcPath) != origManagedSHA {
		t.Fatal("source managed PDF changed after refused overwrite")
	}

	// 3. Import embedded PDF annotations onto a second paper (dry-run, commit, idempotent re-import).
	imp2Res, err := h.invoke(h.owner, "import.file", ops.ImportFileIn{Path: exportedPath})
	if err != nil {
		t.Fatalf("import.file exported copy: %v", err)
	}
	var imp2Out ops.ImportResultOut
	if err := json.Unmarshal(imp2Res.JSON, &imp2Out); err != nil || len(imp2Out.Items) != 1 {
		t.Fatalf("unmarshal import2: %v", err)
	}
	att2ID := imp2Out.Items[0].AttachmentID

	dryImpRes, err := h.invoke(h.owner, "annotation.import-pdf", ops.AnnotationImportPDFIn{
		WriteOpts:    ops.WriteOpts{DryRun: true},
		AttachmentID: att2ID,
	})
	if err != nil {
		t.Fatalf("annotation.import-pdf dryRun: %v", err)
	}
	var dryImp ops.AnnotationImportPDFOut
	if err := json.Unmarshal(dryImpRes.JSON, &dryImp); err != nil {
		t.Fatalf("unmarshal dryImp: %v", err)
	}
	if !dryImp.DryRun || dryImp.Found != 2 || dryImp.Imported != 2 || dryImp.Duplicates != 0 {
		t.Fatalf("unexpected import-pdf dry-run: %+v", dryImp)
	}

	commitImpRes, err := h.invoke(h.owner, "annotation.import-pdf", ops.AnnotationImportPDFIn{
		WriteOpts:    ops.WriteOpts{PlanToken: dryImp.PlanToken, RequestID: "imp-pdf-1"},
		AttachmentID: att2ID,
	})
	if err != nil {
		t.Fatalf("annotation.import-pdf commit: %v", err)
	}
	var commitImp ops.AnnotationImportPDFOut
	if err := json.Unmarshal(commitImpRes.JSON, &commitImp); err != nil {
		t.Fatalf("unmarshal commitImp: %v", err)
	}
	if commitImp.Found != 2 || commitImp.Imported != 2 || commitImp.Duplicates != 0 || len(commitImp.Annotations) != 2 {
		t.Fatalf("unexpected import-pdf commit: %+v", commitImp)
	}

	// Re-importing the same PDF deduplicates cleanly (0 new, 2 duplicates).
	reImpRes, err := h.invoke(h.owner, "annotation.import-pdf", ops.AnnotationImportPDFIn{
		AttachmentID: att2ID,
	})
	if err != nil {
		t.Fatalf("annotation.import-pdf second run: %v", err)
	}
	var reImp ops.AnnotationImportPDFOut
	if err := json.Unmarshal(reImpRes.JSON, &reImp); err != nil {
		t.Fatalf("unmarshal reImp: %v", err)
	}
	if reImp.Imported != 0 || reImp.Duplicates != 2 {
		t.Fatalf("expected idempotent re-import (0 new, 2 dup), got %+v", reImp)
	}

	// 4. Caller library binding enforced on annotation.import-pdf and annotation.export-pdf.
	if _, err := h.invoke(h.owner, "annotation.import-pdf", ops.AnnotationImportPDFIn{
		LibraryID:    h.libB.Name,
		AttachmentID: att2ID,
	}); err == nil || errs.FromError(err).Code != errs.CodePolicyDenied {
		t.Fatalf("expected CodePolicyDenied for cross-library annotation.import-pdf, got %v", err)
	}
	if _, err := h.invoke(h.owner, "annotation.export-pdf", ops.AnnotationExportPDFIn{
		LibraryID:    h.libB.Name,
		AttachmentID: att1ID,
		DestPath:     filepath.Join(h.tmpDir, "cross.pdf"),
	}); err == nil || errs.FromError(err).Code != errs.CodePolicyDenied {
		t.Fatalf("expected CodePolicyDenied for cross-library annotation.export-pdf, got %v", err)
	}

	// 5. Managed PDFs inside LibraryDir can NEVER be overwritten even with confirmOverwrite=true;
	// explicit confirmOverwrite=true works on an existing external copy outside LibraryDir/DataDir.
	if _, err := h.invoke(h.owner, "annotation.export-pdf", ops.AnnotationExportPDFIn{
		AttachmentID:     att1ID,
		DestPath:         managedSrcPath,
		ConfirmOverwrite: true,
	}); err == nil || errs.FromError(err).Code != errs.CodeConflict {
		t.Fatalf("expected CodeConflict for managed library PDF even with confirmOverwrite=true, got %v", err)
	}
	if sha256File(t, managedSrcPath) != origManagedSHA {
		t.Fatal("managed source PDF was modified despite refusal")
	}
	owRes, err := h.invoke(h.owner, "annotation.export-pdf", ops.AnnotationExportPDFIn{
		AttachmentID:     att1ID,
		DestPath:         exportedPath,
		ConfirmOverwrite: true,
	})
	if err != nil {
		t.Fatalf("annotation.export-pdf confirmOverwrite on external existing copy: %v", err)
	}
	var owOut ops.AnnotationExportPDFOut
	if err := json.Unmarshal(owRes.JSON, &owOut); err != nil {
		t.Fatalf("unmarshal owOut: %v", err)
	}
	if owOut.OverwroteSource || !owOut.OverwroteExisting {
		t.Fatalf("expected OverwroteSource=false OverwroteExisting=true, got %+v", owOut)
	}
}

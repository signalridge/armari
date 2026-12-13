package ops_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/testkit"
)

type notFoundTitleScraper struct{}

func (notFoundTitleScraper) Name() string            { return "stub" }
func (notFoundTitleScraper) Sends() scrape.QueryKind { return scrape.QueryTitle }
func (notFoundTitleScraper) Applies(d scrape.Draft) bool {
	return strings.TrimSpace(d.Title) != ""
}
func (notFoundTitleScraper) Scrape(context.Context, scrape.Draft) (scrape.Patch, error) {
	return scrape.Patch{}, scrape.ErrNotFound
}

func TestSiteListScrapeSiteApplyEndToEndAndScholarOps(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := context.Background()
	owner := localOwnerOnlineCaller()
	owner.Host.Dialogs = true
	pub := seeded.Papers[0].Paper
	priv := seeded.Papers[1].Paper

	aclDoc, err := os.ReadFile(filepath.Join("..", "..", "domain", "scrape", "sites", "testdata", "acl_anthology.html"))
	if err != nil {
		t.Fatalf("read acl fixture: %v", err)
	}
	botDoc, err := os.ReadFile(filepath.Join("..", "..", "domain", "scrape", "sites", "testdata", "antibot_challenge.html"))
	if err != nil {
		t.Fatalf("read antibot fixture: %v", err)
	}

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/bot" {
			_, _ = w.Write(botDoc)
			return
		}
		_, _ = w.Write(aclDoc)
	}))
	defer srv.Close()

	// Fail closed when ScrapeDeps.Privacy is nil (zero upstream hits).
	nilPrivReg := op.NewRegistry()
	if err := ops.RegisterScrape(nilPrivReg, ops.ScrapeDeps{
		CommonDeps:   ops.CommonDeps{DB: seeded.DB},
		OutboundGate: denyingSiteGate{},
		HTTPClient:   srv.Client(),
	}); err != nil {
		t.Fatalf("RegisterScrape nil privacy: %v", err)
	}
	if _, err := nilPrivReg.Invoke(ctx, owner, "scrape.site", mustMarshal(t, ops.ScrapeSiteIn{
		URL: srv.URL + "/N19-1423",
	})); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("scrape.site with nil Privacy must fail closed, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("nil Privacy fail-closed test issued %d HTTP hits", hits.Load())
	}

	privMgr := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle))
	sh := &fakeShell{}
	schedObj, jb := newTestSchedBackend(t, seeded.DB, false)
	queue := testSchedJobEnqueuer{s: schedObj, jb: jb}
	reg := op.NewRegistry()
	if err := ops.RegisterScrape(reg, ops.ScrapeDeps{
		CommonDeps: ops.CommonDeps{
			DB:      seeded.DB,
			Queue:   queue,
			Privacy: privMgr,
		},
		Scrapers:     []scrape.Scraper{notFoundTitleScraper{}},
		Papers:       seeded.Library,
		Jobs:         jb,
		OutboundGate: denyingSiteGate{},
		HTTPClient:   srv.Client(),
		Shell:        sh,
	}); err != nil {
		t.Fatalf("RegisterScrape: %v", err)
	}

	// 1. site.list returns data-driven adapters.
	listRes, err := reg.Invoke(ctx, owner, "site.list", []byte(`{}`))
	if err != nil {
		t.Fatalf("site.list: %v", err)
	}
	var slOut ops.SiteListOut
	if err := json.Unmarshal(listRes.JSON, &slOut); err != nil || len(slOut.Items) < 16 {
		t.Fatalf("unexpected site.list: %+v err=%v", slOut, err)
	}

	// 2. scrape.site uses explicit adapter override and returns OA evidence + CandidateToken for ACL.
	siteRes, err := reg.Invoke(ctx, owner, "scrape.site", mustMarshal(t, ops.ScrapeSiteIn{
		URL:     srv.URL + "/N19-1423",
		Adapter: "acl",
	}))
	if err != nil {
		t.Fatalf("scrape.site acl: %v", err)
	}
	var sOut ops.ScrapeSiteOut
	if err := json.Unmarshal(siteRes.JSON, &sOut); err != nil {
		t.Fatalf("unmarshal ScrapeSiteOut: %v", err)
	}
	if sOut.Adapter != "acl" ||
		sOut.Candidate.OpenAccessPDFURL != "https://aclanthology.org/N19-1423.pdf" ||
		sOut.Candidate.CandidateToken == "" {
		t.Fatalf("unexpected ACL scrape.site output: %+v", sOut)
	}

	// 2b. End-to-end scrape.apply on a draft paper: persists OA evidence, per-field FieldSources,
	// generates citation_key on status -> ok, updates abstract chunks, and enqueues embed/rematch_refs/fetch_pdf.
	draft := &model.Paper{
		Title:  "Draft Placeholder",
		Status: model.StatusNeedsReview,
	}
	if err := seeded.Library.CreatePaper(ctx, draft); err != nil {
		t.Fatalf("CreatePaper draft: %v", err)
	}

	// Forged openAccessPdfUrl without matching CandidateToken fails closed.
	if _, err := reg.Invoke(ctx, owner, "scrape.apply", mustMarshal(t, ops.ScrapeApplyIn{
		WriteMeta:        op.WriteMeta{RequestID: "forged-oa"},
		Paper:            op.Selector{ID: draft.ID},
		Source:           "site:acl",
		Status:           model.StatusOK,
		OpenAccessPDFURL: "https://evil.example.org/malware.pdf",
	})); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected CodePolicyDenied for unverified openAccessPdfUrl, got %v", err)
	}

	applyRes, err := reg.Invoke(ctx, owner, "scrape.apply", mustMarshal(t, ops.ScrapeApplyIn{
		WriteMeta:      op.WriteMeta{RequestID: "apply-acl-1"},
		Paper:          op.Selector{ID: draft.ID},
		Source:         "site",
		CandidateToken: sOut.Candidate.CandidateToken,
		Status:         model.StatusOK,
		Abstract:       "BERT pre-training bidirectional transformer abstract.",
	}))
	if err != nil {
		t.Fatalf("scrape.apply verified candidate: %v", err)
	}
	var applyOut ops.ScrapeApplyOut
	if err := json.Unmarshal(applyRes.JSON, &applyOut); err != nil {
		t.Fatalf("unmarshal ScrapeApplyOut: %v", err)
	}
	if applyOut.CitationKey == "" {
		t.Fatalf("expected citation_key generated when transitioning status to ok: %+v", applyOut)
	}
	var kinds []string
	for _, j := range applyOut.QueuedJobs {
		kinds = append(kinds, j.Kind)
	}
	if len(applyOut.QueuedJobs) < 2 {
		t.Fatalf("expected embed and fetch_pdf jobs queued, got %+v", kinds)
	}
	updated, err := seeded.Library.GetPaper(ctx, draft.ID)
	if err != nil {
		t.Fatalf("GetPaper updated: %v", err)
	}
	ev, hasEv := model.ParseOpenAccessEvidence(updated.Extra)
	if !hasEv || ev.URL != "https://aclanthology.org/N19-1423.pdf" {
		t.Fatalf("expected persisted OA evidence, got %+v (extra=%+v)", ev, updated.Extra)
	}
	if updated.FieldSources["title"] != "site:acl" {
		t.Fatalf("expected per-field provenance site:acl, got %+v", updated.FieldSources)
	}

	// 3. Anti-bot challenge returns CodeUnavailable with allowManualEntry detail (never bypasses).
	_, err = reg.Invoke(ctx, owner, "scrape.site", mustMarshal(t, ops.ScrapeSiteIn{
		URL: srv.URL + "/bot",
	}))
	var coded *errs.Error
	if !errors.As(err, &coded) || coded.Code != errs.CodeUnavailable || coded.Details["allowManualEntry"] != true {
		t.Fatalf("expected CodeUnavailable with allowManualEntry=true on anti-bot, got %+v", err)
	}

	// 4. scrape.search returns ScholarFallback hint with i18n DisclosureKey when all scrapers return 0 matches.
	searchRes, err := reg.Invoke(ctx, owner, "scrape.search", mustMarshal(t, ops.ScrapeSearchIn{
		Title: "Unindexed Title XYZ",
	}))
	if err != nil {
		t.Fatalf("scrape.search empty: %v", err)
	}
	var ssOut ops.ScrapeSearchOut
	_ = json.Unmarshal(searchRes.JSON, &ssOut)
	if ssOut.ScholarFallback == nil || !ssOut.ScholarFallback.Available || ssOut.ScholarFallback.DisclosureKey != scrape.ScholarDisclosureKey {
		t.Fatalf("expected ScholarFallback hint with DisclosureKey, got %+v", ssOut)
	}

	// 5. scholar.search: unconfirmed returns disclosure + key without opening browser.
	schUnconf, err := reg.Invoke(ctx, owner, "scholar.search", mustMarshal(t, ops.ScholarSearchIn{
		Paper: &op.Selector{ID: pub.ID},
	}))
	if err != nil {
		t.Fatalf("scholar.search unconfirmed: %v", err)
	}
	var schOut1 ops.ScholarSearchOut
	_ = json.Unmarshal(schUnconf.JSON, &schOut1)
	if !schOut1.RequiresConfirmation || schOut1.URL != "" || len(sh.opened) != 0 || schOut1.DisclosureKey != scrape.ScholarDisclosureKey {
		t.Fatalf("unconfirmed scholar.search mismatch: %+v opened=%v", schOut1, sh.opened)
	}

	// 6. scholar.search confirmed + openBrowser opens host shell URL on GUI caller,
	// and returns CodeUnsupported on headless caller (Host.Dialogs == false).
	headless := localOwnerOnlineCaller()
	headless.Host.Dialogs = false
	if _, err := reg.Invoke(ctx, headless, "scholar.search", mustMarshal(t, ops.ScholarSearchIn{
		Paper:       &op.Selector{ID: pub.ID},
		Confirm:     true,
		OpenBrowser: true,
	})); !errors.Is(err, errs.New(errs.CodeUnsupported, "")) {
		t.Fatalf("expected CodeUnsupported on headless caller for openBrowser, got %v", err)
	}

	schConf, err := reg.Invoke(ctx, owner, "scholar.search", mustMarshal(t, ops.ScholarSearchIn{
		Paper:       &op.Selector{ID: pub.ID},
		Confirm:     true,
		OpenBrowser: true,
	}))
	if err != nil {
		t.Fatalf("scholar.search confirmed: %v", err)
	}
	var schOut2 ops.ScholarSearchOut
	_ = json.Unmarshal(schConf.JSON, &schOut2)
	if !schOut2.Confirmed || !schOut2.Opened || !strings.HasPrefix(schOut2.URL, scrape.DefaultScholarSearchBaseURL) || len(sh.opened) != 1 {
		t.Fatalf("confirmed scholar.search mismatch: %+v opened=%v", schOut2, sh.opened)
	}

	// 7. scholar.search refuses private paper and offline / identifiers_only modes.
	if _, err := reg.Invoke(ctx, owner, "scholar.search", mustMarshal(t, ops.ScholarSearchIn{
		Paper:   &op.Selector{ID: priv.ID},
		Confirm: true,
	})); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected CodePolicyDenied for private paper in scholar.search, got %v", err)
	}

	privMgr.SetPolicy(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly))
	if _, err := reg.Invoke(ctx, owner, "scholar.search", mustMarshal(t, ops.ScholarSearchIn{
		Title:   pub.Title,
		Confirm: true,
	})); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected CodePolicyDenied in identifiers_only mode, got %v", err)
	}
}

func TestCollectionBibLifecycleCollisionParentDeleteSymlinkAndConcurrency(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := context.Background()
	owner := localOwnerCaller()
	bus := event.NewBus(event.Options{})

	devDir := t.TempDir()
	devStore, err := device.Open(ctx, devDir, device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	defer devStore.Close()

	libBind, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "default",
		DBPath:        seeded.DB.DBPath(),
		AttachmentDir: seeded.LibraryDir,
		NetworkMode:   device.NetworkOffline,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}
	owner.LibraryID = libBind.ID

	reg := op.NewRegistry()
	if err := ops.RegisterCollection(reg, ops.CollectionDeps{
		CommonDeps: ops.CommonDeps{
			DB:         seeded.DB,
			LibraryDir: seeded.LibraryDir,
			Events:     bus,
		},
		BibStore: devStore,
	}); err != nil {
		t.Fatalf("RegisterCollection: %v", err)
	}

	col, err := seeded.Library.CreateCollection(ctx, "", "ML Reading", 0)
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	colB, err := seeded.Library.CreateCollection(ctx, "", "Systems", 0)
	if err != nil {
		t.Fatalf("CreateCollection B: %v", err)
	}
	pub := seeded.Papers[0].Paper
	priv := seeded.Papers[1].Paper

	tmpRoot := t.TempDir()
	// Reject non-.bib extensions (e.g. config.toml).
	if _, err := reg.Invoke(ctx, owner, "collection-bib.set", mustMarshal(t, ops.CollectionBibSetIn{
		IdempotentMeta:   ops.IdempotentMeta{RequestID: "non-bib-ext"},
		CollectionID:     col.ID,
		TargetPath:       filepath.Join(tmpRoot, "config.toml"),
		ConfirmOverwrite: true,
	})); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
		t.Fatalf("expected CodeInvalidArgument for non-.bib extension, got %v", err)
	}

	targetBib := filepath.Join(tmpRoot, "ml-reading.bib")
	if err := os.WriteFile(targetBib, []byte("% existing user file\n"), 0o644); err != nil {
		t.Fatalf("seed existing bib file: %v", err)
	}

	// 1. Dry-run warns with WarningKey that existing file will be overwritten; set without ConfirmOverwrite fails.
	dryRes, err := reg.Invoke(ctx, owner, "collection-bib.set", mustMarshal(t, ops.CollectionBibSetIn{
		IdempotentMeta: ops.IdempotentMeta{DryRun: true},
		CollectionID:   col.ID,
		TargetPath:     targetBib,
	}))
	if err != nil || !dryRes.DryRun {
		t.Fatalf("collection-bib.set dryRun: res=%+v err=%v", dryRes, err)
	}
	var dryOut ops.CollectionBibSetOut
	_ = json.Unmarshal(dryRes.JSON, &dryOut)
	if !dryOut.WillOverwrite || dryOut.WarningKey != "collectionBibOverwriteWarning" {
		t.Fatalf("expected overwrite warning + WarningKey on existing file, got %+v", dryOut)
	}

	if _, err := reg.Invoke(ctx, owner, "collection-bib.set", mustMarshal(t, ops.CollectionBibSetIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "bib-set-unconf"},
		CollectionID:   col.ID,
		TargetPath:     targetBib,
	})); !errors.Is(err, errs.New(errs.CodeConfirmationRequired, "")) {
		t.Fatalf("expected CodeConfirmationRequired without confirmOverwrite, got %v", err)
	}

	// 2. Confirmed bind overwrites atomically (0 papers initially).
	if _, err := reg.Invoke(ctx, owner, "collection-bib.set", mustMarshal(t, ops.CollectionBibSetIn{
		IdempotentMeta:   ops.IdempotentMeta{RequestID: "bib-set-1"},
		CollectionID:     col.ID,
		TargetPath:       targetBib,
		ConfirmOverwrite: true,
	})); err != nil {
		t.Fatalf("collection-bib.set confirmed: %v", err)
	}

	// 3. Adding public + private papers via collection.add automatically rewrites .bib (excluding private by default!).
	if _, err := reg.Invoke(ctx, owner, "collection.add", mustMarshal(t, ops.CollectionMembershipIn{
		WriteOpts:    ops.WriteOpts{RequestID: "col-add-1"},
		CollectionID: col.ID,
		Scope:        op.Scope{IDs: []string{pub.ID, priv.ID}},
	})); err != nil {
		t.Fatalf("collection.add: %v", err)
	}
	bibBytes, err := os.ReadFile(targetBib)
	if err != nil {
		t.Fatalf("read auto-synced bib: %v", err)
	}
	if !strings.Contains(string(bibBytes), pub.CitationKey) || strings.Contains(string(bibBytes), priv.CitationKey) {
		t.Fatalf("expected public paper %q and excluded private paper %q in bib, got:\n%s", pub.CitationKey, priv.CitationKey, string(bibBytes))
	}

	// Regression #2.1: Attempting to bind Collection B to Collection A's targetBib MUST fail with CodeAlreadyExists
	// BEFORE touching targetBib on disk, and Collection A's next sync must remain unpaused!
	if _, err := reg.Invoke(ctx, owner, "collection-bib.set", mustMarshal(t, ops.CollectionBibSetIn{
		IdempotentMeta:   ops.IdempotentMeta{RequestID: "bib-collide-b"},
		CollectionID:     colB.ID,
		TargetPath:       targetBib,
		ConfirmOverwrite: true,
	})); !errors.Is(err, errs.New(errs.CodeAlreadyExists, "")) {
		t.Fatalf("expected CodeAlreadyExists when colliding on bound .bib, got %v", err)
	}
	afterCollisionBytes, _ := os.ReadFile(targetBib)
	if string(afterCollisionBytes) != string(bibBytes) {
		t.Fatalf("collision overwrote Collection A's .bib on disk!\nbefore=%q\nafter=%q", string(bibBytes), string(afterCollisionBytes))
	}
	syncAfterColl, err := reg.Invoke(ctx, owner, "collection-bib.sync", mustMarshal(t, ops.CollectionBibSyncIn{CollectionID: col.ID}))
	if err != nil {
		t.Fatalf("sync after collision: %v", err)
	}
	var syncCollOut ops.CollectionBibSyncOut
	_ = json.Unmarshal(syncAfterColl.JSON, &syncCollOut)
	if len(syncCollOut.Items) != 1 || syncCollOut.Items[0].Paused {
		t.Fatalf("Collection A paused unexpectedly after rejected collision: %+v", syncCollOut)
	}

	// Regression #2.3: Concurrent sync stress must NEVER self-pause Armari's own writes.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = reg.Invoke(ctx, owner, "collection-bib.sync", mustMarshal(t, ops.CollectionBibSyncIn{CollectionID: col.ID}))
		}()
	}
	wg.Wait()
	chkView, err := devStore.GetCollectionBib(ctx, libBind.ID, col.ID)
	if err != nil || chkView.Paused {
		t.Fatalf("concurrent sync falsely paused binding: %+v err=%v", chkView, err)
	}

	// Regression #2.4: Symlinked parent directory preserves M-I-18 idempotent replay & update confirmation check.
	realDir := filepath.Join(tmpRoot, "realdir")
	linkDir := filepath.Join(tmpRoot, "linkdir")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	symlinkBib := filepath.Join(linkDir, "sym.bib")
	colSym, err := seeded.Library.CreateCollection(ctx, "", "Symlinked", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Invoke(ctx, owner, "collection-bib.set", mustMarshal(t, ops.CollectionBibSetIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "sym-req-1"},
		CollectionID:   colSym.ID,
		TargetPath:     symlinkBib,
	})); err != nil {
		t.Fatalf("first symlinked set failed: %v", err)
	}
	// Replay identical requestId with ConfirmOverwrite=false must succeed via SQLite receipt!
	if _, err := reg.Invoke(ctx, owner, "collection-bib.set", mustMarshal(t, ops.CollectionBibSetIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "sym-req-1"},
		CollectionID:   colSym.ID,
		TargetPath:     symlinkBib,
	})); err != nil {
		t.Fatalf("idempotent replay through symlink failed: %v", err)
	}
	// Updating IncludePrivate on same canonical symlinked path with new requestId must NOT ask overwrite confirmation!
	if _, err := reg.Invoke(ctx, owner, "collection-bib.set", mustMarshal(t, ops.CollectionBibSetIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "sym-req-2"},
		CollectionID:   colSym.ID,
		TargetPath:     symlinkBib,
		IncludePrivate: true,
	})); err != nil {
		t.Fatalf("update includePrivate on same symlinked target failed: %v", err)
	}

	// Regression #2.2: Deleting parent collection cascades unbind to child collection & never truncates child's .bib!
	parentCol, err := seeded.Library.CreateCollection(ctx, "", "Parent Folder", 0)
	if err != nil {
		t.Fatal(err)
	}
	childCol, err := seeded.Library.CreateCollection(ctx, parentCol.ID, "Child Folder", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Invoke(ctx, owner, "collection.add", mustMarshal(t, ops.CollectionMembershipIn{
		WriteOpts:    ops.WriteOpts{RequestID: "child-add-1"},
		CollectionID: childCol.ID,
		Scope:        op.Scope{IDs: []string{pub.ID}},
	})); err != nil {
		t.Fatal(err)
	}
	childBib := filepath.Join(tmpRoot, "child.bib")
	if _, err := reg.Invoke(ctx, owner, "collection-bib.set", mustMarshal(t, ops.CollectionBibSetIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "child-bib-set"},
		CollectionID:   childCol.ID,
		TargetPath:     childBib,
	})); err != nil {
		t.Fatal(err)
	}
	beforeDeleteChildBib, _ := os.ReadFile(childBib)
	if len(beforeDeleteChildBib) == 0 {
		t.Fatal("expected non-empty child.bib before parent delete")
	}
	if _, err := reg.Invoke(ctx, owner, "collection.delete", mustMarshal(t, ops.CollectionDeleteIn{
		WriteOpts: ops.WriteOpts{RequestID: "parent-del-1"},
		ID:        parentCol.ID,
	})); err != nil {
		t.Fatalf("collection.delete parent: %v", err)
	}
	if _, gerr := devStore.GetCollectionBib(ctx, libBind.ID, childCol.ID); !errors.Is(gerr, device.ErrNotFound) {
		t.Fatalf("expected child collection bib binding deleted on parent delete, got err=%v", gerr)
	}
	afterDeleteChildBib, _ := os.ReadFile(childBib)
	if string(afterDeleteChildBib) != string(beforeDeleteChildBib) {
		t.Fatalf("child.bib modified/wiped on parent delete!\nbefore=%q\nafter=%q", string(beforeDeleteChildBib), string(afterDeleteChildBib))
	}

	// 4. Backup + Restore into a separate library binding does NOT inherit auto-.bib target path!
	backupDir := filepath.Join(t.TempDir(), "backup")
	if _, err := seeded.DB.Backup(ctx, store.BackupOptions{DestDir: backupDir, LibraryDir: seeded.LibraryDir}); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	restoredDataDir := t.TempDir()
	restoredLibDir := filepath.Join(t.TempDir(), "restored-lib")
	if err := store.Restore(ctx, backupDir, restoredDataDir, store.RestoreOptions{
		LibraryDir:       restoredLibDir,
		ActiveDataDir:    seeded.DataDir,
		ActiveLibraryDir: seeded.LibraryDir,
	}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restoredDB, err := store.OpenExisting(ctx, restoredDataDir, store.Options{})
	if err != nil {
		t.Fatalf("OpenExisting restored: %v", err)
	}
	defer restoredDB.Close()
	restoredBind, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "restored-copy",
		DBPath:        restoredDB.DBPath(),
		AttachmentDir: restoredLibDir,
		NetworkMode:   device.NetworkOffline,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary restored: %v", err)
	}
	restoredBindings, err := devStore.ListCollectionBibs(ctx, restoredBind.ID)
	if err != nil || len(restoredBindings) != 0 {
		t.Fatalf("restored library must not inherit auto-.bib bindings, got %+v err=%v", restoredBindings, err)
	}

	// 5. External modification pauses auto-export without overwriting user's edit.
	extText := "% hand modified externally\n"
	if err := os.WriteFile(targetBib, []byte(extText), 0o644); err != nil {
		t.Fatalf("write external edit: %v", err)
	}
	syncRes, err := reg.Invoke(ctx, owner, "collection-bib.sync", mustMarshal(t, ops.CollectionBibSyncIn{
		CollectionID: col.ID,
	}))
	if err != nil {
		t.Fatalf("collection-bib.sync: %v", err)
	}
	var syncOut ops.CollectionBibSyncOut
	_ = json.Unmarshal(syncRes.JSON, &syncOut)
	if len(syncOut.Items) != 1 || !syncOut.Items[0].Paused || syncOut.Items[0].PauseReason != "external_modification" {
		t.Fatalf("expected paused item on external modification, got %+v", syncOut)
	}
	stillExt, _ := os.ReadFile(targetBib)
	if string(stillExt) != extText {
		t.Fatalf("externally modified file was overwritten: %q", string(stillExt))
	}

	// 6. Explicit rebind with ConfirmOverwrite resumes auto-export.
	if _, err := reg.Invoke(ctx, owner, "collection-bib.set", mustMarshal(t, ops.CollectionBibSetIn{
		IdempotentMeta:   ops.IdempotentMeta{RequestID: "bib-rebind-1"},
		CollectionID:     col.ID,
		TargetPath:       targetBib,
		ConfirmOverwrite: true,
	})); err != nil {
		t.Fatalf("collection-bib.set rebind: %v", err)
	}
	getRes, err := reg.Invoke(ctx, owner, "collection-bib.get", mustMarshal(t, ops.CollectionBibGetIn{
		CollectionID: col.ID,
	}))
	if err != nil {
		t.Fatalf("collection-bib.get: %v", err)
	}
	var getView ops.CollectionBibView
	_ = json.Unmarshal(getRes.JSON, &getView)
	if getView.Paused {
		t.Fatalf("expected unpaused after explicit rebind, got %+v", getView)
	}

	// 7. A .bib symlink pointing to a non-.bib file must be rejected BEFORE any write.
	bibDir := filepath.Dir(targetBib)
	nonBibTarget := filepath.Join(bibDir, "victim.txt")
	const sentinel = "do-not-overwrite"
	if err := os.WriteFile(nonBibTarget, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	nonBibSymlink := filepath.Join(bibDir, "alias.bib")
	if err := os.Symlink(nonBibTarget, nonBibSymlink); err == nil {
		if _, err := reg.Invoke(ctx, owner, "collection-bib.set", mustMarshal(t, ops.CollectionBibSetIn{
			IdempotentMeta:   ops.IdempotentMeta{RequestID: "bib-symlink-reject"},
			CollectionID:     col.ID,
			TargetPath:       nonBibSymlink,
			ConfirmOverwrite: true,
		})); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
			t.Fatalf("expected CodeInvalidArgument for .bib symlink targeting non-.bib file, got %v", err)
		}
		after, err := os.ReadFile(nonBibTarget)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != sentinel {
			t.Fatalf("non-.bib symlink target was overwritten: got %q, want %q", string(after), sentinel)
		}
	}
	_ = library.ErrNotFound
}

func TestImportURLRestrictionMCPvsLocalPaste(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	ctx := context.Background()
	owner := localOwnerOnlineCaller()
	schedObj, jb := newTestSchedBackend(t, seeded.DB, false)
	queue := testSchedJobEnqueuer{s: schedObj, jb: jb}

	reg := op.NewRegistry()
	if err := ops.RegisterAll(reg, ops.Deps{
		Common: ops.CommonDeps{
			DB:         seeded.DB,
			LibraryDir: seeded.LibraryDir,
			Queue:      queue,
		},
		Paper: ops.PaperDeps{Papers: seeded.Library},
		Imports: ops.ImportDeps{
			Papers: seeded.Library,
		},
	}); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}

	// MCP caller cannot pass arbitrary publisher URLs to import.identifier (spec.md §11.2).
	mcpWriteCaller := op.Caller{
		Transport:        op.TransportMCPStdio,
		Locality:         op.LocalityLocal,
		Principal:        "mcp-client",
		Scopes:           op.NewScopes(op.ScopeRead, op.ScopeWrite),
		MCPToolWhitelist: map[string]bool{"import_identifier": true},
	}
	if _, err := reg.Invoke(ctx, mcpWriteCaller, "import.identifier", mustMarshal(t, ops.ImportIdentifierIn{
		WriteOpts:  ops.WriteOpts{RequestID: "mcp-url-1"},
		Identifier: "https://dl.acm.org/doi/10.1145/3442188.3445922?cid=123",
	})); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
		t.Fatalf("MCP import_identifier must reject publisher URL per spec §11.2, got %v", err)
	}

	// Local import.text extracts Wiley percent-encoded DOI URL cleanly.
	txtRes, err := reg.Invoke(ctx, owner, "import.text", mustMarshal(t, ops.ImportTextIn{
		WriteOpts: ops.WriteOpts{RequestID: "local-url-paste-1"},
		Text:      "https://onlinelibrary.wiley.com/doi/10.1002%2Fadma.202000001#sec1",
	}))
	if err != nil {
		t.Fatalf("local import.text Wiley URL: %v", err)
	}
	var impOut ops.ImportResultOut
	_ = json.Unmarshal(txtRes.JSON, &impOut)
	if impOut.Imported != 1 {
		t.Fatalf("expected 1 paper imported from Wiley URL, got %+v", impOut)
	}
}

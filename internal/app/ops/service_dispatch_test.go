package ops_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/discover"
	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/scrape"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/testkit"
)

func mustParseRiverID(t *testing.T, id string) int64 {
	t.Helper()
	num, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(id), "river:"), 10, 64)
	if err != nil {
		t.Fatalf("parse river job id %q: %v", id, err)
	}
	return num
}

func TestServiceDispatchJobsAndGates(t *testing.T) {
	ctx := context.Background()
	owner := onlineOwnerCaller()
	remote := remoteReadCaller()

	// llm.ask must be completely removed from the registry (Gate M-P-09).
	t.Run("no_llm_ask", func(t *testing.T) {
		reg, err := ops.ContractRegistry()
		if err != nil {
			t.Fatalf("ContractRegistry: %v", err)
		}
		if _, ok := reg.Get("llm.ask"); ok {
			t.Fatal("llm.ask must be deleted from ops registry per M-P-09")
		}
		if _, ok := reg.Get("citation.format"); !ok {
			t.Fatal("citation.format must be registered now that M-P-13 CSL engine and golden fixtures are in place")
		}
	})

	// Job tests: real queued jobs, idempotency, visibility, wait, cancel, keyset.
	t.Run("jobs_queue_idempotency_visibility_keyset", func(t *testing.T) {
		seeded := testkit.VisibilityFixture(t)
		seedSearchFulltext(t, seeded)
		_, jb := newTestSchedBackend(t, seeded.DB, false)
		svc, err := extract.NewService(seeded.DB, extract.ServiceConfig{})
		if err != nil {
			t.Fatalf("extract.NewService: %v", err)
		}
		_ = svc.EnsureBuiltinSchemas(ctx)

		reg := op.NewRegistry()
		bus := event.NewBus(event.Options{})
		if err := ops.RegisterJobs(reg, ops.JobDeps{Jobs: jb, DB: seeded.DB, Bus: bus, ShortWait: 10 * time.Millisecond}); err != nil {
			t.Fatalf("RegisterJobs: %v", err)
		}
		if err := ops.RegisterExtract(reg, ops.ExtractDeps{
			Extract:   svc,
			DB:        seeded.DB,
			Jobs:      jb,
			Bus:       bus,
			ShortWait: 10 * time.Millisecond,
		}); err != nil {
			t.Fatalf("RegisterExtract: %v", err)
		}
		if err := ops.RegisterScrape(reg, ops.ScrapeDeps{
			CommonDeps: ops.CommonDeps{DB: seeded.DB, Events: bus},
			Jobs:       jb,
			ShortWait:  10 * time.Millisecond,
		}); err != nil {
			t.Fatalf("RegisterScrape: %v", err)
		}

		pubID := seeded.Papers[0].Paper.ID
		privID := seeded.Papers[1].Paper.ID

		// #1: extraction.run accepted job must be retrievable via job.get.
		resExt, err := reg.Invoke(ctx, owner, "extraction.run", mustMarshal(t, ops.ExtractionRunIn{
			WriteMeta: op.WriteMeta{RequestID: "ext-q-1"},
			Paper:     op.Selector{ID: pubID},
		}))
		if err != nil || !resExt.Accepted {
			t.Fatalf("expected Accepted extraction.run, res=%+v err=%v", resExt, err)
		}
		var extRef op.JobRef
		_ = json.Unmarshal(resExt.JSON, &extRef)
		if _, err := reg.Invoke(ctx, owner, "job.get", mustMarshal(t, ops.JobGetIn{ID: extRef.JobID})); err != nil {
			t.Fatalf("job.get on accepted extraction.run jobId %q failed: %v", extRef.JobID, err)
		}

		// #1: scrape.run with sources must persist queued per-paper scrape job with sources in args.
		resScrape, err := reg.Invoke(ctx, owner, "scrape.run", mustMarshal(t, ops.ScrapeRunIn{
			WriteMeta: op.WriteMeta{RequestID: "scr-q-1"},
			Scope:     op.Scope{IDs: []string{pubID}},
			Sources:   []string{"crossref"},
		}))
		if err != nil || !resScrape.Accepted {
			t.Fatalf("expected Accepted scrape.run, res=%+v err=%v", resScrape, err)
		}
		var scrRef op.JobRef
		_ = json.Unmarshal(resScrape.JSON, &scrRef)
		var payloadStr string
		if err := seeded.DB.Reader().QueryRowContext(ctx, `SELECT json(args) FROM river_job WHERE id = ?`, mustParseRiverID(t, scrRef.JobID)).Scan(&payloadStr); err != nil {
			t.Fatalf("query scrape job payload: %v", err)
		}
		if !strings.Contains(payloadStr, `"sources":["crossref"]`) {
			t.Fatalf("expected sources persisted in scrape job payload, got %s", payloadStr)
		}

		// #2: index.rebuild idempotent replay returns same job ID, changed input returns requestIdConflict.
		r1, err := reg.Invoke(ctx, owner, "index.rebuild", mustMarshal(t, ops.IndexRebuildIn{
			IdempotentMeta: ops.IdempotentMeta{RequestID: "reb-idem-1"},
			AllDerived:     false,
		}))
		if err != nil {
			t.Fatalf("index.rebuild 1: %v", err)
		}
		var refReb1 op.JobRef
		_ = json.Unmarshal(r1.JSON, &refReb1)
		r2, err := reg.Invoke(ctx, owner, "index.rebuild", mustMarshal(t, ops.IndexRebuildIn{
			IdempotentMeta: ops.IdempotentMeta{RequestID: "reb-idem-1"},
			AllDerived:     false,
		}))
		if err != nil {
			t.Fatalf("index.rebuild replay: %v", err)
		}
		var refReb2 op.JobRef
		_ = json.Unmarshal(r2.JSON, &refReb2)
		if refReb1.JobID != refReb2.JobID {
			t.Fatalf("index.rebuild replay produced new job ID: %s vs %s", refReb1.JobID, refReb2.JobID)
		}
		if _, err := reg.Invoke(ctx, owner, "index.rebuild", mustMarshal(t, ops.IndexRebuildIn{
			IdempotentMeta: ops.IdempotentMeta{RequestID: "reb-idem-1"},
			AllDerived:     true,
		})); !errors.Is(err, errs.New(errs.CodeRequestIDConflict, "")) {
			t.Fatalf("expected CodeRequestIDConflict on changed index.rebuild input, got %v", err)
		}

		// #3: private failed job must not count in remote stats or remote batch retry.
		privJob, err := jb.EnqueueJob(ctx, ops.EnqueueJobInput{
			Kind:      model.JobParseBuiltin,
			PaperID:   privID,
			Payload:   json.RawMessage(`{}`),
			DedupeKey: "priv-fail-test",
		})
		if err != nil {
			t.Fatalf("enqueue priv job: %v", err)
		}
		if _, err := seeded.DB.Writer().ExecContext(ctx, `UPDATE river_job SET state = 'discarded', finalized_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now') WHERE id = ?`, mustParseRiverID(t, privJob.ID)); err != nil {
			t.Fatalf("mark priv job failed: %v", err)
		}
		resListRemote, err := reg.Invoke(ctx, remote, "job.list", mustMarshal(t, ops.JobListIn{}))
		if err != nil {
			t.Fatalf("job.list remote: %v", err)
		}
		var jListRemote ops.JobListOut
		_ = json.Unmarshal(resListRemote.JSON, &jListRemote)
		if jListRemote.Stats.Failed != 0 {
			t.Fatalf("remote job.list Stats.Failed leaked private failed job: %d", jListRemote.Stats.Failed)
		}
		remoteWrite := remoteReadCaller()
		remoteWrite.Scopes = op.NewScopes(op.ScopeRead, op.ScopeWrite)
		resBatchRetry, err := reg.Invoke(ctx, remoteWrite, "job.retry", mustMarshal(t, ops.JobRetryIn{
			Status: model.JobFailed,
		}))
		if err != nil {
			t.Fatalf("remote batch retry: %v", err)
		}
		var brOut ops.JobActionOut
		_ = json.Unmarshal(resBatchRetry.JSON, &brOut)
		if brOut.Succeeded != 0 {
			t.Fatalf("remote batch retry modified private failed job! Succeeded=%d", brOut.Succeeded)
		}

		// Medium Job: skipped job is terminal on wait; cancel on done returns current job; keyset skips newly inserted item.
		skipJob, _ := jb.EnqueueJob(ctx, ops.EnqueueJobInput{Kind: model.JobExtract, PaperID: pubID, Payload: json.RawMessage(`{}`), DedupeKey: "skip-test"})
		doneJob, _ := jb.EnqueueJob(ctx, ops.EnqueueJobInput{Kind: model.JobEmbed, PaperID: pubID, Payload: json.RawMessage(`{}`), DedupeKey: "done-test"})
		skipID := mustParseRiverID(t, skipJob.ID)
		doneID := mustParseRiverID(t, doneJob.ID)
		_, _ = seeded.DB.Writer().ExecContext(ctx, `UPDATE river_job SET state = 'completed', finalized_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now') WHERE id = ?`, skipID)
		_, _ = seeded.DB.Writer().ExecContext(ctx, `UPDATE sched_jobs SET error_class = 'skipped' WHERE river_job_id = ?`, skipID)
		_, _ = seeded.DB.Writer().ExecContext(ctx, `UPDATE river_job SET state = 'completed', finalized_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now') WHERE id = ?`, doneID)

		resWaitSkip, err := reg.Invoke(ctx, owner, "job.wait", mustMarshal(t, ops.JobWaitIn{ID: skipJob.ID, TimeoutMs: 50}))
		if err != nil {
			t.Fatalf("job.wait skipped: %v", err)
		}
		var wSkip ops.JobWaitOut
		_ = json.Unmarshal(resWaitSkip.JSON, &wSkip)
		if !wSkip.Completed || wSkip.TimedOut {
			t.Fatalf("expected skipped job to complete immediately without timeout, got %+v", wSkip)
		}

		resCancelDone, err := reg.Invoke(ctx, owner, "job.cancel", mustMarshal(t, ops.JobCancelIn{ID: doneJob.ID}))
		if err != nil {
			t.Fatalf("job.cancel done job must succeed returning terminal state per spec §22.6, got %v", err)
		}
		var cDone ops.JobActionOut
		_ = json.Unmarshal(resCancelDone.JSON, &cDone)
		if cDone.Job == nil || cDone.Job.Status != model.JobDone {
			t.Fatalf("expected terminal done job returned on cancel, got %+v", cDone)
		}

		// Keyset stability across insert between page 1 and page 2.
		p1Res, _ := reg.Invoke(ctx, owner, "job.list", mustMarshal(t, ops.JobListIn{Page: op.Page{Limit: 1}}))
		var p1 ops.JobListOut
		_ = json.Unmarshal(p1Res.JSON, &p1)
		newJob, _ := jb.EnqueueJob(ctx, ops.EnqueueJobInput{Kind: model.JobCheckFiles, DedupeKey: "insert-mid"})
		_, _ = seeded.DB.Writer().ExecContext(ctx, `UPDATE sched_jobs SET created_at = ? WHERE river_job_id = ?`, p1.Data[0].CreatedAt+1000, mustParseRiverID(t, newJob.ID))
		p2Res, _ := reg.Invoke(ctx, owner, "job.list", mustMarshal(t, ops.JobListIn{Page: op.Page{Limit: 1, Cursor: p1.NextCursor}}))
		var p2 ops.JobListOut
		_ = json.Unmarshal(p2Res.JSON, &p2)
		if len(p2.Data) > 0 && p2.Data[0].ID == p1.Data[0].ID {
			t.Fatalf("keyset pagination duplicated page 1 item %s after insert", p1.Data[0].ID)
		}
	})

	// Settings and library allowlist
	t.Run("settings_preview_allowlist_and_secret_mcp_handoff", func(t *testing.T) {
		seeded := testkit.VisibilityFixture(t)
		bus := event.NewBus(event.Options{})
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
		if err != nil {
			t.Fatalf("config.Open: %v", err)
		}
		defer func() { _ = cfgMgr.Close() }()

		memStore := secret.NewStore(secret.NewMemoryBackend())
		reg := op.NewRegistry()
		_ = ops.RegisterSettings(reg, ops.SettingDeps{
			Config: cfgMgr,
			DB:     seeded.DB,
			Bus:    bus,
		})
		_ = ops.RegisterSecret(reg, ops.SecretDeps{
			Secrets: memStore.Service(),
			DB:      seeded.DB,
		})

		rev0 := cfgMgr.Snapshot().Revision
		// Medium Setting: numeric ui.theme in dryRun must reject identically to commit, and wrong rev conflicts.
		if _, err := reg.Invoke(ctx, owner, "setting.apply", mustMarshal(t, ops.SettingApplyIn{
			IdempotentMeta:   ops.IdempotentMeta{DryRun: true},
			Changes:          map[string]any{"ui.theme": 12345},
			ExpectedRevision: rev0,
		})); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
			t.Fatalf("expected invalidArgument on dryRun bad type, got %v", err)
		}
		if _, err := reg.Invoke(ctx, owner, "setting.apply", mustMarshal(t, ops.SettingApplyIn{
			IdempotentMeta:   ops.IdempotentMeta{DryRun: true},
			Changes:          map[string]any{"ui.theme": "dark"},
			ExpectedRevision: "bad-revision",
		})); !errors.Is(err, errs.New(errs.CodeRevisionConflict, "")) {
			t.Fatalf("expected revisionConflict on dryRun wrong revision, got %v", err)
		}

		// #2: setting.apply idempotent replay works without revisionConflict and conflicts on changed input.
		sa1Res, err := reg.Invoke(ctx, owner, "setting.apply", mustMarshal(t, ops.SettingApplyIn{
			IdempotentMeta:   ops.IdempotentMeta{RequestID: "sa-idem-1"},
			Changes:          map[string]any{"ui.theme": "dark"},
			ExpectedRevision: rev0,
		}))
		if err != nil {
			t.Fatalf("setting.apply commit: %v", err)
		}
		sa2Res, err := reg.Invoke(ctx, owner, "setting.apply", mustMarshal(t, ops.SettingApplyIn{
			IdempotentMeta:   ops.IdempotentMeta{RequestID: "sa-idem-1"},
			Changes:          map[string]any{"ui.theme": "dark"},
			ExpectedRevision: rev0,
		}))
		if err != nil {
			t.Fatalf("setting.apply replay: %v", err)
		}
		if string(sa1Res.JSON) != string(sa2Res.JSON) {
			t.Fatalf("setting.apply replay differed: %s vs %s", sa1Res.JSON, sa2Res.JSON)
		}

		// Medium library-setting allowlist rejects pipeline.paused.
		if _, err := reg.Invoke(ctx, owner, "library-setting.set", mustMarshal(t, ops.LibrarySettingSetIn{
			IdempotentMeta: ops.IdempotentMeta{RequestID: "ls-bad-1"},
			Key:            "pipeline.paused",
			Value:          true,
		})); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
			t.Fatalf("expected CodeInvalidArgument for internal key pipeline.paused, got %v", err)
		}

		// #4: service.probe requires armari:online regardless of EffectNetwork default or read scope.
		if _, err := reg.Invoke(ctx, remote, "service.probe", mustMarshal(t, ops.ServiceProbeIn{})); !errors.Is(err, errs.New(errs.CodeInsufficientScope, "")) {
			t.Fatalf("expected CodeInsufficientScope for remote service.probe without armari:online, got %v", err)
		}

		// #8 & #2: secret.rotate for mcp_http_token returns token once, updates live listener, and receipt hides token on replay.
		rot1, err := reg.Invoke(ctx, owner, "secret.rotate", mustMarshal(t, ops.SecretRotateIn{
			IdempotentMeta: ops.IdempotentMeta{RequestID: "rot-mcp-1"},
			Slot:           secret.SlotMCPHTTPToken,
			Generate:       true,
		}))
		if err != nil {
			t.Fatalf("secret.rotate: %v", err)
		}
		var rOut1 ops.SecretSetOut
		_ = json.Unmarshal(rot1.JSON, &rOut1)
		stored1, gErr := memStore.Get(ctx, secret.SlotMCPHTTPToken)
		if gErr != nil || rOut1.Token == "" || stored1 != rOut1.Token {
			t.Fatalf("expected one-time MCP token returned and stored, out=%+v stored=%q err=%v", rOut1, stored1, gErr)
		}
		// Ensure plaintext never lands in SQLite idempotency_receipts.
		var rawReceipt string
		_ = seeded.DB.Reader().QueryRowContext(ctx, `SELECT result_json FROM idempotency_receipts WHERE request_id = 'rot-mcp-1'`).Scan(&rawReceipt)
		if strings.Contains(rawReceipt, rOut1.Token) {
			t.Fatal("plaintext MCP token leaked into idempotency_receipts table!")
		}
		// Replay does NOT generate/rotate a second token.
		rot2, err := reg.Invoke(ctx, owner, "secret.rotate", mustMarshal(t, ops.SecretRotateIn{
			IdempotentMeta: ops.IdempotentMeta{RequestID: "rot-mcp-1"},
			Slot:           secret.SlotMCPHTTPToken,
			Generate:       true,
		}))
		if err != nil {
			t.Fatalf("secret.rotate replay: %v", err)
		}
		stored2, _ := memStore.Get(ctx, secret.SlotMCPHTTPToken)
		if stored2 != rOut1.Token {
			t.Fatal("secret.rotate replay rotated the stored token again!")
		}
		var rOut2 ops.SecretSetOut
		_ = json.Unmarshal(rot2.JSON, &rOut2)
		if rOut2.Token != "" {
			t.Fatalf("expected replay to omit one-time token from stored receipt, got %q", rOut2.Token)
		}
	})

	// Gates and redirects, explicit scope, notes FTS, privacy and extraction revisions, HTML and subscriptions
	t.Run("gates_scopes_fts_privacy_extract_and_html", func(t *testing.T) {
		seeded := testkit.VisibilityFixture(t)
		seedSearchFulltext(t, seeded)
		noteText := "Uniqueterm99xyz in note must survive scrape"
		if _, err := seeded.Library.CreateNote(ctx, seeded.Papers[0].Paper.ID, noteText); err != nil {
			t.Fatalf("CreateNote: %v", err)
		}

		// Setup redirect target and page with '>' inside citation_title attribute.
		var blockedHits atomic.Int32
		blockedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			blockedHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer blockedSrv.Close()

		siteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/redir") {
				http.Redirect(w, r, blockedSrv.URL+"/secret", http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><meta name="citation_title" content="A > B Scaling Law"></head></html>`))
		}))
		defer siteSrv.Close()

		reg := op.NewRegistry()
		_ = ops.RegisterCite(reg, ops.CiteDeps{CommonDeps: ops.CommonDeps{DB: seeded.DB}})

		// Fail-closed scrape.site when OutboundGate is nil
		nilGateReg := op.NewRegistry()
		_ = ops.RegisterScrape(nilGateReg, ops.ScrapeDeps{
			CommonDeps: ops.CommonDeps{DB: seeded.DB},
			HTTPClient: siteSrv.Client(),
		})
		if _, err := nilGateReg.Invoke(ctx, owner, "scrape.site", mustMarshal(t, ops.ScrapeSiteIn{URL: siteSrv.URL})); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
			t.Fatalf("scrape.site with nil gate must fail closed, got %v", err)
		}

		// Redirect-checking OutboundGate + '>' in title + #6 note FTS preservation
		gate := allowExceptHostGate{blockPrefix: blockedSrv.URL}
		schedScrape, jbScrape := newTestSchedBackend(t, seeded.DB, false)
		_ = ops.RegisterScrape(reg, ops.ScrapeDeps{
			CommonDeps: ops.CommonDeps{
				DB:      seeded.DB,
				Queue:   testSchedJobEnqueuer{s: schedScrape, jb: jbScrape},
				Privacy: privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersAndTitle)),
			},
			Papers:       seeded.Library,
			Jobs:         jbScrape,
			OutboundGate: gate,
			HTTPClient:   siteSrv.Client(),
		})

		if _, err := reg.Invoke(ctx, owner, "scrape.site", mustMarshal(t, ops.ScrapeSiteIn{URL: siteSrv.URL + "/redir"})); err == nil {
			t.Fatal("expected redirect to blocked host denied")
		}
		if blockedHits.Load() != 0 {
			t.Fatalf("blocked redirect destination received %d HTTP hits!", blockedHits.Load())
		}

		siteOK, err := reg.Invoke(ctx, owner, "scrape.site", mustMarshal(t, ops.ScrapeSiteIn{URL: siteSrv.URL + "/ok"}))
		if err != nil {
			t.Fatalf("scrape.site ok: %v", err)
		}
		var sOut ops.ScrapeSiteOut
		_ = json.Unmarshal(siteOK.JSON, &sOut)
		if sOut.Candidate.Title != "A > B Scaling Law" {
			t.Fatalf("HTML parser truncated '>' in attribute: got %q", sOut.Candidate.Title)
		}

		// #5: Omitted Scope in citation.export and scrape.run is invalidArgument
		if _, err := reg.Invoke(ctx, owner, "citation.export", mustMarshal(t, ops.CitationExportIn{})); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
			t.Fatalf("citation.export with empty scope must be invalidArgument, got %v", err)
		}
		if _, err := reg.Invoke(ctx, owner, "scrape.run", mustMarshal(t, ops.ScrapeRunIn{})); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
			t.Fatalf("scrape.run with empty scope must be invalidArgument, got %v", err)
		}

		// #6: scrape.apply preserves note text in paper_fts!
		if _, err := reg.Invoke(ctx, owner, "scrape.apply", mustMarshal(t, ops.ScrapeApplyIn{
			Paper:  op.Selector{ID: seeded.Papers[0].Paper.ID},
			Source: scrape.SourceCrossref,
			Venue:  "ICLR 2025",
		})); err != nil {
			t.Fatalf("scrape.apply: %v", err)
		}
		srch, _ := search.New(seeded.DB.Reader(), search.Options{LibraryDir: seeded.LibraryDir})
		pRes, err := srch.SearchPapers(ctx, search.PaperSearchRequest{Query: "Uniqueterm99xyz"})
		if err != nil || len(pRes.Hits) != 1 {
			t.Fatalf("expected note term Uniqueterm99xyz still searchable after scrape.apply, hits=%v err=%v", pRes, err)
		}

		// #9: extraction-edit.set rejects stale expectedRevision & privacy.set is all-or-nothing.
		svc, _ := extract.NewService(seeded.DB, extract.ServiceConfig{})
		_ = svc.EnsureBuiltinSchemas(ctx)
		_ = ops.RegisterExtract(reg, ops.ExtractDeps{Extract: svc, DB: seeded.DB})
		stale := int64(999)
		if _, err := reg.Invoke(ctx, owner, "extraction-edit.set", mustMarshal(t, ops.ExtractionEditSetIn{
			WriteMeta:     op.WriteMeta{RequestID: "ed-stale", ExpectedRevision: &stale},
			Paper:         op.Selector{ID: seeded.Papers[0].Paper.ID},
			Path:          "tldr",
			Value:         "v",
			SchemaVersion: 1,
		})); !errors.Is(err, errs.New(errs.CodeRevisionConflict, "")) {
			t.Fatalf("expected CodeRevisionConflict on stale extraction edit, got %v", err)
		}

		tmpDir := t.TempDir()
		cfgMgr, _ := config.Open(config.Options{ConfigPath: filepath.Join(tmpDir, "config.toml")})
		defer func() { _ = cfgMgr.Close() }()
		devStore, _ := device.Open(ctx, tmpDir, device.Options{})
		defer func() { _ = devStore.Close() }()
		_ = ops.RegisterPrivacy(reg, ops.PrivacyDeps{Config: cfgMgr, Device: devStore})
		beforeRev := cfgMgr.Snapshot().Revision
		if _, err := reg.Invoke(ctx, owner, "privacy.set", mustMarshal(t, ops.PrivacySetIn{
			LibraryID:          "nonexistent-library",
			DefaultNetworkMode: op.PatchValue("offline"),
			LibraryNetworkMode: op.PatchValue("offline"),
		})); err == nil {
			t.Fatal("expected error for unknown libraryId in privacy.set")
		}
		if afterRev := cfgMgr.Snapshot().Revision; afterRev != beforeRev {
			t.Fatalf("privacy.set mutated config.toml despite device failure! before=%s after=%s", beforeRev, afterRev)
		}
	})

	// Medium: 1-based Page, HitID, CitationKey, Scoped search, Budget with cursor, Discover conflict matcher & cache re-projection
	t.Run("search_pages_contracts_budgets_and_discover", func(t *testing.T) {
		seeded := testkit.NewLibrary(t, testkit.LibraryConfig{
			NumPapers:           4,
			AttachmentsPerPaper: 1,
			WithCollections:     true,
		})
		seedSearchFulltext(t, seeded)
		srch, _ := search.New(seeded.DB.Reader(), search.Options{LibraryDir: seeded.LibraryDir})
		reg := op.NewRegistry()
		_ = ops.RegisterSearch(reg, ops.SearchDeps{Searcher: srch, DB: seeded.DB, LibraryDir: seeded.LibraryDir})

		// Replace attachment hash without re-parsing to test parse-time hash preservation in paper.get-content.
		targetPaper := seeded.Papers[0].Paper
		if _, err := seeded.DB.Writer().ExecContext(ctx, `UPDATE attachments SET sha256 = 'new-hash-after-replace' WHERE paper_id = ?`, targetPaper.ID); err != nil {
			t.Fatalf("update att hash: %v", err)
		}

		resSearch, err := reg.Invoke(ctx, owner, "paper.search", mustMarshal(t, ops.PaperSearchIn{
			Query: "Transformer",
		}))
		if err != nil {
			t.Fatalf("paper.search: %v", err)
		}
		var psOut ops.PaperSearchOut
		_ = json.Unmarshal(resSearch.JSON, &psOut)
		if len(psOut.Data) == 0 || psOut.Data[0].CitationKey == "" || len(psOut.Data[0].Snippets) == 0 || psOut.Data[0].Snippets[0].HitID == "" {
			t.Fatalf("expected hitId and citationKey on paper.search item, got %+v", psOut.Data)
		}
		if psOut.Data[0].Snippets[0].Locator == nil || psOut.Data[0].Snippets[0].Locator.Page != 1 {
			t.Fatalf("expected 1-based Locator.Page == 1, got %+v", psOut.Data[0].Snippets[0].Locator)
		}

		resGC, err := reg.Invoke(ctx, owner, "paper.get-content", mustMarshal(t, ops.PaperGetContentIn{
			Paper: op.Selector{ID: targetPaper.ID},
			Pages: "1-2",
		}))
		if err != nil {
			t.Fatalf("paper.get-content: %v", err)
		}
		var gcOut ops.PaperGetContentOut
		_ = json.Unmarshal(resGC.JSON, &gcOut)
		if gcOut.Text == "" || gcOut.SHA256 == "new-hash-after-replace" {
			t.Fatalf("paper.get-content used current attachment sha256 instead of parse-time paper_docs.attachment_sha256: %+v", gcOut)
		}

		// Budget packing must not exceed MaxBytes even when NextCursor is emitted.
		resOne, err := reg.Invoke(ctx, owner, "paper.search", mustMarshal(t, ops.PaperSearchIn{
			Query: "Transformer",
			Page:  op.Page{Limit: 1},
		}))
		if err != nil {
			t.Fatalf("paper.search one: %v", err)
		}
		maxB := len(resOne.JSON) + 80
		resBudget, err := reg.Invoke(ctx, owner, "paper.search", mustMarshal(t, ops.PaperSearchIn{
			Query:  "Transformer",
			Page:   op.Page{Limit: 10},
			Budget: op.Budget{MaxBytes: maxB},
		}))
		if err != nil {
			t.Fatalf("paper.search budget: %v", err)
		}
		if len(resBudget.JSON) > maxB {
			t.Fatalf("budget exceeded: got %d bytes > max %d bytes", len(resBudget.JSON), maxB)
		}

		// Discover cache re-projects on page 2 when paper becomes private; conflicting DOI does NOT match title!
		cache := ops.NewDiscoverCache(1<<20, 15*time.Minute)
		_ = ops.RegisterDiscover(reg, ops.DiscoverDeps{
			Discover: fakeDiscoverBackend{
				results: []discover.Result{
					{Title: seeded.Papers[0].Paper.Title, DOI: "10.9999/conflict-doi", Sources: []string{model.DiscoverSourceArXiv}},
					{Title: seeded.Papers[1].Paper.Title, DOI: seeded.Papers[1].Paper.DOI, Sources: []string{model.DiscoverSourceArXiv}},
				},
			},
			DB:    seeded.DB,
			Cache: cache,
		})
		remOnline := remoteReadCaller()
		remOnline.Scopes = op.NewScopes(op.ScopeRead, op.ScopeOnline)
		dP1, err := reg.Invoke(ctx, remOnline, "discover.search", mustMarshal(t, ops.DiscoverSearchIn{
			Keywords: "synthetic",
			Page:     op.Page{Limit: 1},
		}))
		if err != nil {
			t.Fatalf("discover p1: %v", err)
		}
		var ds1 ops.DiscoverSearchOut
		_ = json.Unmarshal(dP1.JSON, &ds1)
		if ds1.Data[0].InLibrary {
			t.Fatalf("title match with conflicting DOI must NOT set InLibrary=true!")
		}
		// Make paper 1 private BEFORE page 2!
		_, _ = seeded.DB.Writer().ExecContext(ctx, `UPDATE papers SET private = 1 WHERE id = ?`, seeded.Papers[1].Paper.ID)
		dP2, err := reg.Invoke(ctx, remOnline, "discover.search", mustMarshal(t, ops.DiscoverSearchIn{
			Keywords: "synthetic",
			Page:     op.Page{Limit: 1, Cursor: ds1.NextCursor},
		}))
		if err != nil {
			t.Fatalf("discover p2: %v", err)
		}
		var ds2 ops.DiscoverSearchOut
		_ = json.Unmarshal(dP2.JSON, &ds2)
		if ds2.Data[0].InLibrary {
			t.Fatalf("discover cache leaked paper ID made private between page 1 and page 2!")
		}
	})
}

type allowExceptHostGate struct {
	blockPrefix string
}

func (g allowExceptHostGate) AuthorizeSite(_ context.Context, rawURL string, _ bool) error {
	if g.blockPrefix != "" && strings.HasPrefix(rawURL, g.blockPrefix) {
		return errs.New(errs.CodePolicyDenied, "blocked redirect target: "+rawURL)
	}
	return nil
}

// TestServiceDispatchSettingsAndVisibility pins settings, visibility and allowlist behaviour of the service ops.
func TestServiceDispatchSettingsAndVisibility(t *testing.T) {
	ctx := context.Background()
	owner := onlineOwnerCaller()

	t.Run("privacy_set_receipt_before_revision_check", func(t *testing.T) {
		seeded := testkit.VisibilityFixture(t)
		tmp := t.TempDir()
		cfg, err := config.Open(config.Options{ConfigPath: filepath.Join(tmp, "config.toml")})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cfg.Close() }()
		dev, err := device.Open(ctx, tmp, device.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dev.Close() }()
		lb, err := dev.RegisterLibrary(ctx, device.RegisterLibraryInput{
			Name:          "Default",
			LibraryUUID:   "default",
			DBPath:        filepath.Join(seeded.LibraryDir, "library.sqlite"),
			AttachmentDir: seeded.LibraryDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		reg := op.NewRegistry()
		if err := ops.RegisterPrivacy(reg, ops.PrivacyDeps{Config: cfg, Device: dev, DB: seeded.DB}); err != nil {
			t.Fatal(err)
		}
		rev0 := cfg.Snapshot().Revision
		pol0, _ := dev.PolicyRevision(ctx)
		in := ops.PrivacySetIn{
			IdempotentMeta:         ops.IdempotentMeta{RequestID: "r2-priv-replay"},
			LibraryID:              lb.ID,
			DefaultNetworkMode:     op.PatchValue("offline"),
			LibraryNetworkMode:     op.PatchValue("identifiers_only"),
			ExpectedConfigRevision: rev0,
			ExpectedPolicyRevision: &pol0,
		}
		ownerForPriv := owner
		ownerForPriv.LibraryID = lb.ID
		first, err := reg.Invoke(ctx, ownerForPriv, "privacy.set", mustMarshal(t, in))
		if err != nil {
			t.Fatalf("first privacy.set: %v", err)
		}
		revAfter := cfg.Snapshot().Revision
		polAfter, _ := dev.PolicyRevision(ctx)
		replay, err := reg.Invoke(ctx, ownerForPriv, "privacy.set", mustMarshal(t, in))
		if err != nil {
			t.Fatalf("replayed privacy.set with original revisions must not fail: %v", err)
		}
		if string(first.JSON) != string(replay.JSON) {
			t.Fatalf("replay differed: %s vs %s", first.JSON, replay.JSON)
		}
		if polNow, _ := dev.PolicyRevision(ctx); cfg.Snapshot().Revision != revAfter || polNow != polAfter {
			t.Fatalf("replay mutated config or policy revision again")
		}
	})

	t.Run("job_wait_all_and_paper_checks_non_terminal_not_top200", func(t *testing.T) {
		seeded := testkit.VisibilityFixture(t)
		_, jb := newTestSchedBackend(t, seeded.DB, false)
		reg := op.NewRegistry()
		if err := ops.RegisterJobs(reg, ops.JobDeps{Jobs: jb, DB: seeded.DB}); err != nil {
			t.Fatal(err)
		}
		pub := seeded.Papers[0].Paper.ID
		oldQueued, err := jb.EnqueueJob(ctx, ops.EnqueueJobInput{Kind: model.JobParseBuiltin, PaperID: pub, Payload: json.RawMessage(`{}`), DedupeKey: "r2-old-q"})
		if err != nil {
			t.Fatal(err)
		}
		db := seeded.DB.Writer()
		if _, err := db.ExecContext(ctx, `UPDATE sched_jobs SET created_at = created_at - 1000000 WHERE river_job_id = ?`, mustParseRiverID(t, oldQueued.ID)); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 205; i++ {
			doneJ, err := jb.EnqueueJob(ctx, ops.EnqueueJobInput{
				Kind:      model.JobParseBuiltin,
				PaperID:   pub,
				Payload:   json.RawMessage(`{"runTag":"` + strconv.Itoa(i) + `"}`),
				DedupeKey: strings.Join([]string{"r2-done", string(rune('a' + i/26)), string(rune('a' + i%26)), time.Now().Format("150405.000000000")}, "-"),
			})
			if err != nil {
				t.Fatal(err)
			}
			_, _ = db.ExecContext(ctx, `UPDATE river_job SET state = 'completed', finalized_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now') WHERE id = ?`, mustParseRiverID(t, doneJ.ID))
		}
		for _, in := range []ops.JobWaitIn{
			{All: true, TimeoutMs: 40},
			{Paper: &op.Selector{ID: pub}, TimeoutMs: 40},
		} {
			res, err := reg.Invoke(ctx, owner, "job.wait", mustMarshal(t, in))
			if err != nil {
				t.Fatalf("job.wait: %v", err)
			}
			var out ops.JobWaitOut
			_ = json.Unmarshal(res.JSON, &out)
			if out.Completed || !out.TimedOut {
				t.Fatalf("expected Completed=false TimedOut=true while old queued job %s exists, got %+v", oldQueued.ID, out)
			}
		}
	})

	t.Run("scrape_batch_kind_and_extract_per_paper_dedupe", func(t *testing.T) {
		seeded := testkit.VisibilityFixture(t)
		pub := seeded.Papers[0].Paper.ID
		_, jb := newTestSchedBackend(t, seeded.DB, false)
		svc, _ := extract.NewService(seeded.DB, extract.ServiceConfig{})
		_ = svc.EnsureBuiltinSchemas(ctx)
		reg := op.NewRegistry()
		if err := ops.RegisterScrape(reg, ops.ScrapeDeps{
			CommonDeps: ops.CommonDeps{DB: seeded.DB},
			Jobs:       jb,
			ShortWait:  15 * time.Millisecond,
		}); err != nil {
			t.Fatal(err)
		}
		if err := ops.RegisterExtract(reg, ops.ExtractDeps{Extract: svc, Jobs: jb, DB: seeded.DB, ShortWait: 15 * time.Millisecond}); err != nil {
			t.Fatal(err)
		}

		res, err := reg.Invoke(ctx, owner, "scrape.run", mustMarshal(t, ops.ScrapeRunIn{
			WriteMeta: op.WriteMeta{RequestID: "r2-scrape-batch-kind"},
			Scope:     op.Scope{IDs: []string{pub}},
		}))
		if err != nil || !res.Accepted {
			t.Fatalf("scrape.run: res=%+v err=%v", res, err)
		}
		var ref op.JobRef
		_ = json.Unmarshal(res.JSON, &ref)
		rec, err := jb.GetJob(ctx, ref.JobID, false, false)
		if err != nil {
			t.Fatalf("jb.GetJob(%s): %v", ref.JobID, err)
		}
		if rec.Kind != model.JobScrape {
			t.Fatalf("scrape.run enqueued kind=%q, want %s", rec.Kind, model.JobScrape)
		}

		// 3x extraction.run for same paper+schema without requestId must yield 1 queued job row.
		for i := 0; i < 3; i++ {
			if _, err := reg.Invoke(ctx, owner, "extraction.run", mustMarshal(t, ops.ExtractionRunIn{
				Paper: op.Selector{ID: pub},
			})); err != nil {
				t.Fatalf("extraction.run #%d: %v", i+1, err)
			}
		}
		var n int
		_ = seeded.DB.Reader().QueryRowContext(ctx, `
			SELECT COUNT(*) FROM river_job rj
			JOIN sched_jobs sj ON sj.river_job_id = rj.id
			WHERE rj.kind = 'extract' AND sj.paper_id = ? AND rj.state IN ('available','pending','retryable','scheduled')
		`, pub).Scan(&n)
		if n != 1 {
			t.Fatalf("expected 1 queued extract job for same paper+schema without requestId, got %d", n)
		}
	})

	t.Run("secret_no_value_hash_and_mcp_client_requires_callback", func(t *testing.T) {
		seeded := testkit.VisibilityFixture(t)
		mem := secret.NewStore(secret.NewMemoryBackend())
		cfg, err := config.Open(config.Options{ConfigPath: filepath.Join(t.TempDir(), "config.toml")})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cfg.Close() }()
		reg := op.NewRegistry()
		_ = ops.RegisterSecret(reg, ops.SecretDeps{Secrets: mem.Service(), DB: seeded.DB})
		_ = ops.RegisterSettings(reg, ops.SettingDeps{Config: cfg, DB: seeded.DB})

		const weak = "hunter2"
		if _, err := reg.Invoke(ctx, owner, "secret.set", mustMarshal(t, ops.SecretSetIn{
			IdempotentMeta: ops.IdempotentMeta{RequestID: "r2-sec-weak"},
			Slot:           secret.SlotMCPHTTPToken,
			Value:          weak,
		})); err != nil {
			t.Fatalf("secret.set: %v", err)
		}
		var ih string
		_ = seeded.DB.Reader().QueryRowContext(ctx, `SELECT input_hash FROM idempotency_receipts WHERE request_id = 'r2-sec-weak'`).Scan(&ih)
		guess, _ := op.CanonicalHash(struct {
			Slot     string
			Value    string
			Generate bool
		}{secret.SlotMCPHTTPToken, weak, false})
		if ih == guess {
			t.Fatalf("receipt input_hash leaked unsalted hash of secret value %q", weak)
		}
		if _, err := reg.Invoke(ctx, owner, "mcp-client.list", []byte(`{}`)); !errors.Is(err, errs.New(errs.CodeUnavailable, "")) {
			t.Fatalf("mcp-client.list without MCPConfigGen must return CodeUnavailable, got %v", err)
		}
	})
}

func TestScrapeRunMultiPaperAndInvalidPayload(t *testing.T) {
	ctx := context.Background()
	owner := onlineOwnerCaller()

	t.Run("scrape_run_multi_paper_first_fails_second_succeeds", func(t *testing.T) {
		seeded := testkit.VisibilityFixture(t)
		var firstFailDone atomic.Int32
		var secondDone atomic.Int32
		a, b := seeded.Papers[0].Paper.ID, seeded.Papers[1].Paper.ID

		s, jb := newTestSchedBackend(t, seeded.DB, false)
		// Re-open with a worker where first paper fails permanently and second completes.
		_ = s.Stop(context.Background())
		var err error
		s, err = sched.Open(ctx, sched.Config{
			Writer: seeded.DB.Writer(), Reader: seeded.DB.Reader(), WithTx: seeded.DB.WithTx,
			FetchPollInterval: 5 * time.Millisecond, FetchCooldown: 2 * time.Millisecond,
			CoalesceWindow: 5 * time.Millisecond, TestOnly: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Stop(context.Background()) })
		if err := sched.Register(s, river.WorkFunc(func(_ context.Context, job *river.Job[pipeline.ScrapeJobArgs]) error {
			if job.ID == 1 {
				firstFailDone.Add(1)
				return sched.PermanentError(errors.New("crossref: HTTP 400"))
			}
			secondDone.Add(1)
			return nil
		})); err != nil {
			t.Fatal(err)
		}
		if err := s.Start(ctx); err != nil {
			t.Fatal(err)
		}
		jb = &ops.SchedJobBackend{Sched: s}

		reg := op.NewRegistry()
		if err := ops.RegisterScrape(reg, ops.ScrapeDeps{
			CommonDeps: ops.CommonDeps{DB: seeded.DB},
			Jobs:       jb,
			ShortWait:  30 * time.Second,
		}); err != nil {
			t.Fatal(err)
		}

		res, err := reg.Invoke(ctx, owner, "scrape.run", mustMarshal(t, ops.ScrapeRunIn{
			WriteMeta: op.WriteMeta{RequestID: "rv2-multi"},
			Scope:     op.Scope{IDs: []string{a, b}},
		}))
		if err != nil || res.Accepted {
			t.Fatalf("multi-paper scrape.run must succeed with ScrapeRunOut at once even if first paper fails: err=%v accepted=%v json=%s", err, res.Accepted, string(res.JSON))
		}
		var out ops.ScrapeRunOut
		if err := json.Unmarshal(res.JSON, &out); err != nil {
			t.Fatalf("unmarshal ScrapeRunOut: %v", err)
		}
		if len(out.PaperIDs) != 2 || len(out.JobIDs) != 2 {
			t.Fatalf("unexpected ScrapeRunOut: %+v (want 2 paperIds & 2 jobIds)", out)
		}
		if (out.PaperIDs[0] != a && out.PaperIDs[0] != b) || (out.PaperIDs[1] != a && out.PaperIDs[1] != b) || out.PaperIDs[0] == out.PaperIDs[1] {
			t.Fatalf("unexpected PaperIDs set: %+v (want %s and %s)", out.PaperIDs, a, b)
		}
		if out.JobIDs[0] == "" || out.JobIDs[1] == "" || out.JobIDs[0] == out.JobIDs[1] {
			t.Fatalf("expected 2 distinct jobIds, got %+v", out.JobIDs)
		}
		for i := range out.JobIDs {
			v, gErr := s.GetJob(ctx, mustParseRiverID(t, out.JobIDs[i]))
			if gErr != nil {
				t.Fatalf("GetJob(%s): %v", out.JobIDs[i], gErr)
			}
			if v.PaperID != out.PaperIDs[i] {
				t.Fatalf("jobIds[%d]=%s belongs to paper %q, want paperIds[%d]=%q", i, out.JobIDs[i], v.PaperID, i, out.PaperIDs[i])
			}
		}

		// Replay with the same RequestID must return identical JobIDs/PaperIDs.
		replayRes, err := reg.Invoke(ctx, owner, "scrape.run", mustMarshal(t, ops.ScrapeRunIn{
			WriteMeta: op.WriteMeta{RequestID: "rv2-multi"},
			Scope:     op.Scope{IDs: []string{a, b}},
		}))
		if err != nil {
			t.Fatalf("replay scrape.run: %v", err)
		}
		var replayOut ops.ScrapeRunOut
		if err := json.Unmarshal(replayRes.JSON, &replayOut); err != nil {
			t.Fatal(err)
		}
		if len(replayOut.JobIDs) != 2 || replayOut.JobIDs[0] != out.JobIDs[0] || replayOut.JobIDs[1] != out.JobIDs[1] {
			t.Fatalf("replay returned %+v, want %+v", replayOut, out)
		}

		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			j1, err1 := jb.GetJob(ctx, out.JobIDs[0], false, false)
			j2, err2 := jb.GetJob(ctx, out.JobIDs[1], false, false)
			if err1 == nil && err2 == nil && j1.Status == model.JobFailed && j2.Status == model.JobDone {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		j1, _ := jb.GetJob(ctx, out.JobIDs[0], false, false)
		j2, _ := jb.GetJob(ctx, out.JobIDs[1], false, false)
		if j1.Status != model.JobFailed || j2.Status != model.JobDone {
			t.Fatalf("unexpected final job statuses: j1=%s j2=%s (first=%d second=%d)", j1.Status, j2.Status, firstFailDone.Load(), secondDone.Load())
		}
	})

	t.Run("enqueue_wrong_payload_type_is_invalidArgument", func(t *testing.T) {
		seeded := testkit.VisibilityFixture(t)
		_, jb := newTestSchedBackend(t, seeded.DB, false)
		if _, err := jb.EnqueueJob(ctx, ops.EnqueueJobInput{
			Kind:    pipeline.KindScrape,
			Payload: json.RawMessage(`{"paperId": 5}`),
		}); !errors.Is(err, sched.ErrInvalidArgument) {
			t.Fatalf("expected sched.ErrInvalidArgument, got %v", err)
		}
		if _, err := jb.EnqueueJob(ctx, ops.EnqueueJobInput{
			Kind:    "bogus.kind",
			Payload: json.RawMessage(`{}`),
		}); !errors.Is(err, sched.ErrInvalidArgument) {
			t.Fatalf("expected sched.ErrInvalidArgument on unsupported kind, got %v", err)
		}
	})
}

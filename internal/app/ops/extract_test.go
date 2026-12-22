package ops_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/testkit"
)

type fakeLLM struct {
	modelID  string
	loopback bool
	delay    time.Duration
	respFn   func(req llm.Request) (json.RawMessage, error)
}

func (f *fakeLLM) ModelID() string  { return f.modelID }
func (f *fakeLLM) IsLoopback() bool { return f.loopback }
func (f *fakeLLM) Generate(ctx context.Context, req llm.Request) (json.RawMessage, llm.Usage, error) {
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, llm.Usage{}, ctx.Err()
		}
	}
	raw, err := f.respFn(req)
	return raw, llm.Usage{InputTokens: 100, OutputTokens: 50, TotalTokens: 150}, err
}

func validExtractPayload() json.RawMessage {
	return json.RawMessage(`{
		"data": {
			"tldr": "Reduces gradient memory usage by 50%",
			"paper_type": "method",
			"research_problem": "Sparse gradient memory usage",
			"contributions": [
				{"text": "Compresses activations across blocks"}
			],
			"methods": [
				{"name": "SparseGrad", "description": "Reduces activation RAM"}
			],
			"datasets": [],
			"results": [
				{"dataset": "WikiText", "metric": "Memory", "system": "SparseGrad", "value": "8GB", "is_proposed": true}
			],
			"limitations": [{"text": "Adds 5% compute"}],
			"future_work": [{"text": "Extend to MoE models"}]
		},
		"evidence": [
			{"path": "tldr", "quote": "Benchmark evaluation confirms strong recall across datasets."}
		]
	}`)
}

func newTestExtractWorker(svc *extract.Service, clientFn func() llm.LLM) func(context.Context, *river.Job[pipeline.ExtractJobArgs]) error {
	return func(ctx context.Context, job *river.Job[pipeline.ExtractJobArgs]) error {
		if _, err := svc.ExtractPaper(ctx, job.Args.PaperID, job.Args.SchemaID, clientFn(), extract.ExtractOptions{Force: job.Args.Force}); err != nil {
			return sched.PermanentError(err)
		}
		return nil
	}
}

func TestExtractOps(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	ctx := context.Background()

	svc, err := extract.NewService(seeded.DB, extract.ServiceConfig{})
	if err != nil {
		t.Fatalf("extract.NewService: %v", err)
	}
	if err := svc.EnsureBuiltinSchemas(ctx); err != nil {
		t.Fatalf("EnsureBuiltinSchemas: %v", err)
	}

	bus := event.NewBus(event.Options{})
	client := &fakeLLM{
		modelID:  "fake-local-llm",
		loopback: true,
		respFn: func(req llm.Request) (json.RawMessage, error) {
			return validExtractPayload(), nil
		},
	}

	activeClient := client
	_, jb := newTestSchedBackend(t, seeded.DB, true, testSchedWorkers{
		Extract: newTestExtractWorker(svc, func() llm.LLM { return activeClient }),
	})

	reg := op.NewRegistry()
	if err := ops.RegisterExtract(reg, ops.ExtractDeps{
		Extract:     svc,
		Jobs:        jb,
		DB:          seeded.DB,
		IsLLMRemote: func(context.Context) bool { return !activeClient.IsLoopback() },
		Bus:         bus,
		ShortWait:   30 * time.Second,
	}); err != nil {
		t.Fatalf("RegisterExtract: %v", err)
	}

	owner := localOwnerCaller()
	remoteReadOnly := remoteReadCaller()
	pubPaper := seeded.Papers[0].Paper
	privPaper := seeded.Papers[1].Paper

	// 0. llm.ask is not registered per M-P-09.
	if _, ok := reg.Get("llm.ask"); ok {
		t.Fatalf("llm.ask must not be registered (M-P-09)")
	}

	// 1. extraction-schema.list
	res, err := reg.Invoke(ctx, owner, "extraction-schema.list", mustMarshal(t, ops.ExtractionSchemaListIn{}))
	if err != nil {
		t.Fatalf("extraction-schema.list: %v", err)
	}
	var schOut ops.ExtractionSchemaListOut
	if err := json.Unmarshal(res.JSON, &schOut); err != nil {
		t.Fatalf("unmarshal ExtractionSchemaListOut: %v", err)
	}
	if len(schOut.Items) == 0 || !schOut.Items[0].Builtin {
		t.Fatalf("expected builtin schema, got %+v", schOut.Items)
	}

	// 2. extraction.get before extraction returns extracted=false.
	res, err = reg.Invoke(ctx, owner, "extraction.get", mustMarshal(t, ops.ExtractionGetIn{
		Paper: op.Selector{ID: pubPaper.ID},
	}))
	if err != nil {
		t.Fatalf("extraction.get before run: %v", err)
	}
	var exOut0 ops.ExtractionViewOut
	if err := json.Unmarshal(res.JSON, &exOut0); err != nil {
		t.Fatalf("unmarshal initial ExtractionViewOut: %v", err)
	}
	if exOut0.Extracted {
		t.Fatalf("expected extracted=false before run")
	}

	// 3. extraction.run enqueues real job, completes within ShortWait, and maps built-in card keys to camelCase.
	res, err = reg.Invoke(ctx, owner, "extraction.run", mustMarshal(t, ops.ExtractionRunIn{
		WriteMeta: op.WriteMeta{RequestID: "ext-run-1"},
		Paper:     op.Selector{ID: pubPaper.ID},
	}))
	if err != nil {
		t.Fatalf("extraction.run: %v", err)
	}
	if res.Accepted {
		t.Fatalf("expected synchronous completion within ShortWait, got Accepted=true")
	}
	var exRunOut ops.ExtractionViewOut
	if err := json.Unmarshal(res.JSON, &exRunOut); err != nil {
		t.Fatalf("unmarshal extraction.run output: %v", err)
	}
	if !exRunOut.Extracted || exRunOut.PaperID != pubPaper.ID {
		t.Fatalf("unexpected extraction.run output: %+v", exRunOut)
	}
	if exRunOut.Data["researchProblem"] != "Sparse gradient memory usage" || exRunOut.Data["paperType"] != "method" {
		t.Fatalf("expected camelCase keys on builtin paper_card, got %+v", exRunOut.Data)
	}

	// 4. Edit overlay ops + idempotency + confirm evidence + keep/discard + revision enforcement.
	res, err = reg.Invoke(ctx, owner, "extraction-edit.set", mustMarshal(t, ops.ExtractionEditSetIn{
		WriteMeta:     op.WriteMeta{RequestID: "edit-set-1"},
		Paper:         op.Selector{ID: pubPaper.ID},
		Path:          "tldr",
		Value:         "Edited limitation note",
		SchemaVersion: exRunOut.SchemaVersion,
	}))
	if err != nil {
		t.Fatalf("extraction-edit.set: %v", err)
	}
	// Replay set with same requestId succeeds cleanly without error.
	if _, err := reg.Invoke(ctx, owner, "extraction-edit.set", mustMarshal(t, ops.ExtractionEditSetIn{
		WriteMeta:     op.WriteMeta{RequestID: "edit-set-1"},
		Paper:         op.Selector{ID: pubPaper.ID},
		Path:          "tldr",
		Value:         "Edited limitation note",
		SchemaVersion: exRunOut.SchemaVersion,
	})); err != nil {
		t.Fatalf("extraction-edit.set replay: %v", err)
	}

	if _, err := reg.Invoke(ctx, owner, "extraction-edit.add", mustMarshal(t, ops.ExtractionEditAddIn{
		WriteMeta:     op.WriteMeta{RequestID: "edit-add-1"},
		Paper:         op.Selector{ID: pubPaper.ID},
		Path:          "methods",
		Value:         map[string]any{"name": "FastCheckpoint", "description": "Extra method"},
		SchemaVersion: exRunOut.SchemaVersion,
	})); err != nil {
		t.Fatalf("extraction-edit.add: %v", err)
	}

	page3 := 3
	if _, err := reg.Invoke(ctx, owner, "extraction.confirm", mustMarshal(t, ops.ExtractionConfirmIn{
		WriteMeta:     op.WriteMeta{RequestID: "ext-confirm-1"},
		Paper:         op.Selector{ID: pubPaper.ID},
		Path:          "tldr",
		SchemaVersion: exRunOut.SchemaVersion,
		Locator: &ops.LocatorInput{
			AttachmentID: seeded.Papers[0].Attachments[0].ID,
			Page:         &page3,
			Quote:        "Benchmark evaluation confirms strong recall across datasets.",
		},
	})); err != nil {
		t.Fatalf("extraction.confirm: %v", err)
	}

	// Verify export sees overlay edit.
	res, err = reg.Invoke(ctx, owner, "extraction.export", mustMarshal(t, ops.ExtractionExportIn{
		Paper:  op.Selector{ID: pubPaper.ID},
		Format: "markdown",
	}))
	if err != nil {
		t.Fatalf("extraction.export markdown: %v", err)
	}
	var expOut ops.ExtractionExportOut
	if err := json.Unmarshal(res.JSON, &expOut); err != nil {
		t.Fatalf("unmarshal ExtractionExportOut: %v", err)
	}
	if !strings.Contains(expOut.Text, "Edited limitation note") {
		t.Fatalf("expected exported markdown to contain user edit, got: %s", expOut.Text)
	}

	// Keep & discard & remove.
	if _, err := reg.Invoke(ctx, owner, "extraction-edit.keep", mustMarshal(t, ops.ExtractionEditKeepIn{
		WriteMeta:     op.WriteMeta{RequestID: "edit-keep-1"},
		Paper:         op.Selector{ID: pubPaper.ID},
		Path:          "tldr",
		SchemaVersion: exRunOut.SchemaVersion,
	})); err != nil {
		t.Fatalf("extraction-edit.keep: %v", err)
	}
	if _, err := reg.Invoke(ctx, owner, "extraction-edit.discard", mustMarshal(t, ops.ExtractionEditDiscardIn{
		WriteMeta: op.WriteMeta{RequestID: "edit-discard-1"},
		Paper:     op.Selector{ID: pubPaper.ID},
		Path:      "tldr",
	})); err != nil {
		t.Fatalf("extraction-edit.discard: %v", err)
	}
	if _, err := reg.Invoke(ctx, owner, "extraction-edit.remove", mustMarshal(t, ops.ExtractionEditRemoveIn{
		WriteMeta:     op.WriteMeta{RequestID: "edit-rm-1"},
		Paper:         op.Selector{ID: pubPaper.ID},
		Path:          "methods[k=" + extract.ComputeStableKey("FastCheckpoint") + "]",
		SchemaVersion: exRunOut.SchemaVersion,
	})); err != nil {
		t.Fatalf("extraction-edit.remove: %v", err)
	}

	// 5. Slow LLM triggers AsyncOutcome Accepted=true with real JobRef persisted in jobs queue.
	slowReg := op.NewRegistry()
	activeClient = &fakeLLM{
		modelID:  "slow-llm",
		loopback: true,
		delay:    80 * time.Millisecond,
		respFn:   client.respFn,
	}
	if err := ops.RegisterExtract(slowReg, ops.ExtractDeps{
		Extract:     svc,
		Jobs:        jb,
		DB:          seeded.DB,
		IsLLMRemote: func(context.Context) bool { return false },
		Bus:         bus,
		ShortWait:   10 * time.Millisecond,
	}); err != nil {
		t.Fatalf("RegisterExtract slow: %v", err)
	}
	resSlow, err := slowReg.Invoke(ctx, owner, "extraction.run", mustMarshal(t, ops.ExtractionRunIn{
		WriteMeta: op.WriteMeta{RequestID: "ext-slow-1"},
		Paper:     op.Selector{ID: pubPaper.ID},
		Force:     true,
	}))
	if err != nil {
		t.Fatalf("slow extraction.run: %v", err)
	}
	if !resSlow.Accepted {
		t.Fatalf("expected Accepted=true on ShortWait timeout")
	}
	var jobRef op.JobRef
	if err := json.Unmarshal(resSlow.JSON, &jobRef); err != nil {
		t.Fatalf("unmarshal async JobRef: %v", err)
	}
	if jobRef.JobID == "" || jobRef.RequestID != "ext-slow-1" {
		t.Fatalf("unexpected JobRef: %+v", jobRef)
	}
	if _, err := jb.GetJob(ctx, jobRef.JobID, false, false); err != nil {
		t.Fatalf("expected Accepted JobID %s in real pipeline queue: %v", jobRef.JobID, err)
	}
	// Let runner finish the slow job cleanly before TempDir teardown.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		j, err := jb.GetJob(ctx, jobRef.JobID, false, false)
		if err == nil && j.Status == model.JobDone {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 6. Off-device LLM requires armari:online and blocks private papers.
	activeClient = &fakeLLM{modelID: "remote-llm", loopback: false, respFn: client.respFn}
	offlineCaller := localOwnerCaller()
	if _, err := reg.Invoke(ctx, offlineCaller, "extraction.run", mustMarshal(t, ops.ExtractionRunIn{
		WriteMeta: op.WriteMeta{RequestID: "ext-offline-1"},
		Paper:     op.Selector{ID: pubPaper.ID},
	})); !errors.Is(err, errs.New(errs.CodeInsufficientScope, "")) {
		t.Fatalf("expected CodeInsufficientScope for remote LLM without armari:online, got %v", err)
	}
	onlinePrivateOwner := onlineOwnerCaller()
	onlinePrivateOwner.Scopes = op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline)
	if _, err := reg.Invoke(ctx, onlinePrivateOwner, "extraction.run", mustMarshal(t, ops.ExtractionRunIn{
		WriteMeta: op.WriteMeta{RequestID: "ext-priv-remote-1"},
		Paper:     op.Selector{ID: privPaper.ID},
	})); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected CodePolicyDenied for private paper off-device extraction, got %v", err)
	}

	// 7. Remote caller without armari:content is denied; private paper returns notFound.
	if _, err := reg.Invoke(ctx, remoteReadOnly, "extraction.get", mustMarshal(t, ops.ExtractionGetIn{
		Paper: op.Selector{ID: pubPaper.ID},
	})); !errors.Is(err, errs.New(errs.CodeInsufficientScope, "")) {
		t.Fatalf("expected CodeInsufficientScope, got %v", err)
	}

	remoteContent := remoteReadCaller()
	remoteContent.Scopes = op.NewScopes(op.ScopeRead, op.ScopeContent)
	if _, err := reg.Invoke(ctx, remoteContent, "extraction.get", mustMarshal(t, ops.ExtractionGetIn{
		Paper: op.Selector{ID: privPaper.ID},
	})); !errors.Is(err, errs.New(errs.CodeNotFound, "")) {
		t.Fatalf("expected CodeNotFound for remote private extraction.get, got %v", err)
	}
}

func TestExtractBatchApplyTagsAndListOps(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	ctx := context.Background()

	svc, err := extract.NewService(seeded.DB, extract.ServiceConfig{})
	if err != nil {
		t.Fatalf("extract.NewService: %v", err)
	}
	if err := svc.EnsureBuiltinSchemas(ctx); err != nil {
		t.Fatalf("EnsureBuiltinSchemas: %v", err)
	}

	bus := event.NewBus(event.Options{})
	activeClient := &fakeLLM{
		modelID:  "fake-local-llm",
		loopback: true,
		respFn: func(req llm.Request) (json.RawMessage, error) {
			return json.RawMessage(`{
				"data": {
					"tldr": "Batch extracted summary",
					"paper_type": "method",
					"methods": [{"name": "BatchNet"}],
					"results": [{"dataset": "CIFAR-10", "metric": "Acc", "system": "BatchNet", "value": "95%", "is_proposed": true}],
					"keywords": ["Batch Learning", "ExistingUserTag", "SparseGradients"]
				},
				"evidence": [
					{"path": "tldr", "quote": "Benchmark evaluation confirms strong recall across datasets."}
				]
			}`), nil
		},
	}

	_, jb := newTestSchedBackend(t, seeded.DB, true, testSchedWorkers{
		Extract: newTestExtractWorker(svc, func() llm.LLM { return activeClient }),
	})

	reg := op.NewRegistry()
	if err := ops.RegisterExtract(reg, ops.ExtractDeps{
		Extract:     svc,
		Jobs:        jb,
		DB:          seeded.DB,
		IsLLMRemote: func(context.Context) bool { return !activeClient.IsLoopback() },
		Bus:         bus,
		ShortWait:   30 * time.Second,
	}); err != nil {
		t.Fatalf("RegisterExtract: %v", err)
	}

	owner := localOwnerCaller()
	pubPaper := seeded.Papers[0].Paper
	privPaper := seeded.Papers[1].Paper

	// Create a third visible paper in the same collection with 2 segments (> 24000 tokens),
	// and a fourth visible paper in the collection with NO chunks.
	multiSegPaperID := "01950000-0000-7000-8000-00000000b001"
	noChunkPaperID := "01950000-0000-7000-8000-00000000b002"
	colID := "01950000-0000-7000-8000-00000000c001"
	subColID := "01950000-0000-7000-8000-00000000c002"

	multiSegAttID := "01950000-0000-7000-8000-00000000a001"
	multiSegSHA := strings.Repeat("m", 64)
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{`INSERT INTO papers (id, seq, status, type, title, abstract, added_at, updated_at) VALUES (?, 901, 'ok', 'article', 'Multi Segment Paper', 'Abstract', 1700000000000, 1700000000000)`, []any{multiSegPaperID}},
		{`INSERT INTO papers (id, seq, status, type, title, abstract, added_at, updated_at) VALUES (?, 902, 'ok', 'article', 'No Chunks Paper', '', 1700000000000, 1700000000000)`, []any{noChunkPaperID}},
		{`INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, has_text_layer, state, added_at) VALUES (?, ?, 'main', 'managed', 'papers/multiseg/main.pdf', 'application/pdf', ?, 100, 1000, 2, 1, 'ok', 1000)`, []any{multiSegAttID, multiSegPaperID, multiSegSHA}},
		{`INSERT INTO collections (id, parent_id, name, position) VALUES (?, NULL, 'Batch Folder', 0)`, []any{colID}},
		{`INSERT INTO collections (id, parent_id, name, position) VALUES (?, ?, 'Nested Subfolder', 1)`, []any{subColID, colID}},
		{`INSERT INTO collection_papers (collection_id, paper_id) VALUES (?, ?)`, []any{colID, pubPaper.ID}},
		{`INSERT INTO collection_papers (collection_id, paper_id) VALUES (?, ?)`, []any{subColID, multiSegPaperID}},
		{`INSERT INTO collection_papers (collection_id, paper_id) VALUES (?, ?)`, []any{colID, noChunkPaperID}},
		{`INSERT INTO collection_papers (collection_id, paper_id) VALUES (?, ?)`, []any{colID, privPaper.ID}},
	} {
		if _, err := seeded.DB.Writer().ExecContext(ctx, stmt.q, stmt.args...); err != nil {
			t.Fatalf("seed batch test data (%s): %v", stmt.q, err)
		}
	}
	// Seed a multi-segment paper_doc (> 24,000 tokens -> 2 LLM calls).
	bigSeg := strings.Repeat("tokenword ", 18000)
	if err := seeded.DB.WithTx(ctx, func(tx *sql.Tx) error {
		doc := &docjson.Document{
			Parser:           "test",
			ParserVersion:    "2.0.0",
			AttachmentSHA256: multiSegSHA,
			Pages:            []docjson.Page{{Index: 0, Width: 612, Height: 792}, {Index: 1, Width: 612, Height: 792}},
			Blocks: []docjson.Block{
				{ID: "h1", Type: docjson.BlockHeading, SectionPath: []string{"1 Intro"}, Text: "1 Intro", Spans: []docjson.Span{{Page: 0}}},
				{ID: "p1", Type: docjson.BlockParagraph, SectionPath: []string{"1 Intro"}, Text: bigSeg, Spans: []docjson.Span{{Page: 0}}},
				{ID: "h2", Type: docjson.BlockHeading, SectionPath: []string{"2 Method"}, Text: "2 Method", Spans: []docjson.Span{{Page: 1}}},
				{ID: "p2", Type: docjson.BlockParagraph, SectionPath: []string{"2 Method"}, Text: bigSeg, Spans: []docjson.Span{{Page: 1}}},
			},
		}
		prep, err := paperdoc.PrepareFromDoc(multiSegPaperID, multiSegAttID, multiSegSHA, doc, 1000)
		if err != nil {
			return err
		}
		_, _, err = paperdoc.UpsertTx(ctx, tx, prep)
		return err
	}); err != nil {
		t.Fatalf("seed multi-segment paper_doc: %v", err)
	}

	// Pre-extract pubPaper so it counts as cached unless force=true.
	if _, err := reg.Invoke(ctx, owner, "extraction.run", mustMarshal(t, ops.ExtractionRunIn{
		WriteMeta: op.WriteMeta{RequestID: "pre-ext-pub"},
		Paper:     op.Selector{ID: pubPaper.ID},
	})); err != nil {
		t.Fatalf("pre-extract pubPaper: %v", err)
	}

	// 1. extraction.batch dryRun preview on recursive folder with remote LLM:
	// - pubPaper: cached (skippedCached=1)
	// - multiSegPaperID: 2 segments (36000 > 24000) -> 2 LLM calls
	// - noChunkPaperID: no chunks (skippedNoChunks=1)
	// - privPaper: private & remote LLM (skippedPrivate=1)
	activeClient.loopback = false
	previewRes, err := reg.Invoke(ctx, owner, "extraction.batch", mustMarshal(t, ops.ExtractionBatchIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		Scope:     op.Scope{Collection: &op.CollectionScope{ID: colID}, Recursive: true},
	}))
	if err != nil {
		t.Fatalf("extraction.batch dryRun: %v", err)
	}
	var preview ops.ExtractionBatchOut
	if err := json.Unmarshal(previewRes.JSON, &preview); err != nil {
		t.Fatalf("unmarshal dryRun batch: %v", err)
	}
	if !preview.DryRun || preview.PlanToken == "" {
		t.Fatalf("expected dryRun=true with planToken, got %+v", preview)
	}
	if preview.TotalPapers != 4 || preview.EligiblePapers != 1 || preview.SkippedCached != 1 || preview.SkippedNoChunks != 1 || preview.SkippedPrivate != 1 || preview.EstimatedLLMCalls != 2 {
		t.Fatalf("unexpected batch preview counts: %+v", preview)
	}

	// Folder commit without planToken is rejected.
	activeClient.loopback = true
	if _, err := reg.Invoke(ctx, owner, "extraction.batch", mustMarshal(t, ops.ExtractionBatchIn{
		WriteOpts: ops.WriteOpts{RequestID: "batch-no-token"},
		Scope:     op.Scope{Collection: &op.CollectionScope{ID: colID}, Recursive: true},
	})); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
		t.Fatalf("expected CodeInvalidArgument without planToken, got %v", err)
	}

	// Re-preview with local LLM (now privPaper is eligible too -> 2 eligible, 3 LLM calls).
	previewLocalRes, err := reg.Invoke(ctx, owner, "extraction.batch", mustMarshal(t, ops.ExtractionBatchIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		Scope:     op.Scope{Collection: &op.CollectionScope{ID: colID}, Recursive: true},
	}))
	if err != nil {
		t.Fatalf("extraction.batch local dryRun: %v", err)
	}
	var previewLocal ops.ExtractionBatchOut
	if err := json.Unmarshal(previewLocalRes.JSON, &previewLocal); err != nil {
		t.Fatalf("unmarshal local preview: %v", err)
	}
	if previewLocal.EligiblePapers != 2 || previewLocal.EstimatedLLMCalls != 3 || previewLocal.SkippedPrivate != 0 {
		t.Fatalf("unexpected local batch preview: %+v", previewLocal)
	}

	// Commit batch extraction using previewLocal.PlanToken.
	commitRes, err := reg.Invoke(ctx, owner, "extraction.batch", mustMarshal(t, ops.ExtractionBatchIn{
		WriteOpts: ops.WriteOpts{RequestID: "batch-commit-1", PlanToken: previewLocal.PlanToken},
		Scope:     op.Scope{Collection: &op.CollectionScope{ID: colID}, Recursive: true},
	}))
	if err != nil {
		t.Fatalf("extraction.batch commit: %v", err)
	}
	var commitOut ops.ExtractionBatchOut
	if err := json.Unmarshal(commitRes.JSON, &commitOut); err != nil {
		t.Fatalf("unmarshal commitOut: %v", err)
	}
	if commitOut.QueuedCount != 2 || len(commitOut.JobIDs) != 2 {
		t.Fatalf("expected 2 queued jobs, got %+v", commitOut)
	}

	// Wait for batch jobs to complete.
	deadline := time.Now().Add(3 * time.Second)
	for _, jid := range commitOut.JobIDs {
		for time.Now().Before(deadline) {
			j, jErr := jb.GetJob(ctx, jid, false, false)
			if jErr == nil && j.Status == model.JobDone {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
	}

	// 2. extraction.apply-tags converts keywords to source='auto' tags and preserves existing 'user' tag source.
	if _, err := seeded.DB.Writer().ExecContext(ctx, `
		INSERT INTO tags (id, name, revision) VALUES ('tag-user-1', 'ExistingUserTag', 1);
		INSERT INTO paper_tags (paper_id, tag_id, source, origin) VALUES (?, 'tag-user-1', 'user', 'user');
	`, pubPaper.ID); err != nil {
		t.Fatalf("seed existing user tag: %v", err)
	}

	var curRev int64
	if err := seeded.DB.Reader().QueryRowContext(ctx, `SELECT revision FROM papers WHERE id = ?`, pubPaper.ID).Scan(&curRev); err != nil {
		t.Fatalf("read pubPaper revision: %v", err)
	}

	applyDryRes, err := reg.Invoke(ctx, owner, "extraction.apply-tags", mustMarshal(t, ops.ExtractionApplyTagsIn{
		WriteOpts:        ops.WriteOpts{DryRun: true},
		ExpectedRevision: &curRev,
		Selector:         op.Selector{ID: pubPaper.ID},
	}))
	if err != nil {
		t.Fatalf("extraction.apply-tags dryRun: %v", err)
	}
	var applyDry ops.ExtractionApplyTagsOut
	if err := json.Unmarshal(applyDryRes.JSON, &applyDry); err != nil {
		t.Fatalf("unmarshal applyDry: %v", err)
	}
	if !applyDry.DryRun || len(applyDry.Changes) != 3 || applyDry.PlanToken == "" {
		t.Fatalf("unexpected dryRun apply-tags: %+v", applyDry)
	}

	applyRes, err := reg.Invoke(ctx, owner, "extraction.apply-tags", mustMarshal(t, ops.ExtractionApplyTagsIn{
		WriteOpts:        ops.WriteOpts{RequestID: "apply-tags-1", PlanToken: applyDry.PlanToken},
		ExpectedRevision: &curRev,
		Selector:         op.Selector{ID: pubPaper.ID},
	}))
	if err != nil {
		t.Fatalf("extraction.apply-tags commit: %v", err)
	}
	var applyOut ops.ExtractionApplyTagsOut
	if err := json.Unmarshal(applyRes.JSON, &applyOut); err != nil {
		t.Fatalf("unmarshal applyOut: %v", err)
	}
	var afterRev int64
	if err := seeded.DB.Reader().QueryRowContext(ctx, `SELECT revision FROM papers WHERE id = ?`, pubPaper.ID).Scan(&afterRev); err != nil {
		t.Fatalf("read pubPaper revision after apply-tags: %v", err)
	}
	if len(applyOut.AddedTags) != 3 || applyOut.Revision <= curRev || applyOut.Revision != afterRev {
		t.Fatalf("unexpected apply-tags commit output: %+v (prevRev=%d, afterRev=%d)", applyOut, curRev, afterRev)
	}

	tagSources := map[string]string{}
	rows, err := seeded.DB.Reader().QueryContext(ctx, `
		SELECT t.name, pt.source FROM paper_tags pt
		JOIN tags t ON t.id = pt.tag_id
		WHERE pt.paper_id = ?
	`, pubPaper.ID)
	if err != nil {
		t.Fatalf("query paper_tags: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, src string
		_ = rows.Scan(&name, &src)
		tagSources[name] = src
	}
	if tagSources["Batch Learning"] != "auto" || tagSources["SparseGradients"] != "auto" || tagSources["ExistingUserTag"] != "user" {
		t.Fatalf("unexpected tag sources after apply-tags: %+v", tagSources)
	}

	// 3. extraction.confirm without locator succeeds (abstract/manual confirmation).
	if _, err := reg.Invoke(ctx, owner, "extraction.confirm", mustMarshal(t, ops.ExtractionConfirmIn{
		WriteMeta:     op.WriteMeta{RequestID: "confirm-noloc-1"},
		Paper:         op.Selector{ID: pubPaper.ID},
		Path:          "tldr",
		SchemaVersion: 1,
	})); err != nil {
		t.Fatalf("extraction.confirm without locator: %v", err)
	}

	// 4. extraction.list reflects user edits and respects private visibility.
	if _, err := reg.Invoke(ctx, owner, "extraction-edit.set", mustMarshal(t, ops.ExtractionEditSetIn{
		WriteMeta:     op.WriteMeta{RequestID: "edit-for-list-1"},
		Paper:         op.Selector{ID: pubPaper.ID},
		Path:          "tldr",
		Value:         "Overlaid TLDR in table",
		SchemaVersion: 1,
	})); err != nil {
		t.Fatalf("extraction-edit.set: %v", err)
	}

	remoteContent := remoteReadCaller()
	remoteContent.Scopes = op.NewScopes(op.ScopeRead, op.ScopeContent)
	listRes, err := reg.Invoke(ctx, remoteContent, "extraction.list", mustMarshal(t, ops.ExtractionListIn{
		PaperIDs: []string{pubPaper.ID, privPaper.ID},
	}))
	if err != nil {
		t.Fatalf("extraction.list: %v", err)
	}
	var listOut ops.ExtractionListOut
	if err := json.Unmarshal(listRes.JSON, &listOut); err != nil {
		t.Fatalf("unmarshal listOut: %v", err)
	}
	if len(listOut.Items) != 1 || listOut.Items[0].PaperID != pubPaper.ID {
		t.Fatalf("expected only visible public paper in extraction.list, got %+v", listOut.Items)
	}
	if listOut.Items[0].TLDR != "Overlaid TLDR in table" || listOut.Items[0].Method != "BatchNet" || listOut.Items[0].BestResult != "Acc: 95% · CIFAR-10" {
		t.Fatalf("unexpected extraction.list summary: %+v", listOut.Items[0])
	}
}

func TestExtractRealConfigKeysEvidenceAndBestResult(t *testing.T) {
	ctx := context.Background()
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	pubPaper := seeded.Papers[0].Paper
	privPaper := seeded.Papers[1].Paper

	// seedSearchFulltext already seeded a paper_doc for privPaper.

	// Real ConfigManager wiring: default config has provider="none", model="".
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	defer cfgMgr.Close()

	// Even if a remote URL is left in config while provider="none", batch must report unconfigured & non-remote.
	if _, err := cfgMgr.Apply(ctx, map[string]any{
		"services.llm.provider": "none",
		"services.llm.url":      "https://api.example.com/v1",
		"services.llm.model":    "",
	}, cfgMgr.Snapshot().Revision); err != nil {
		t.Fatalf("cfgMgr.Apply default/none: %v", err)
	}

	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":{"content":` + string(mustMarshal(t, string(validExtractPayload()))) + `},"prompt_eval_count":10,"eval_count":10}`))
	}))
	defer ollamaSrv.Close()

	extSvc, err := extract.NewService(seeded.DB, extract.ServiceConfig{})
	if err != nil {
		t.Fatalf("extract.NewService: %v", err)
	}
	if err := extSvc.EnsureBuiltinSchemas(ctx); err != nil {
		t.Fatalf("EnsureBuiltinSchemas: %v", err)
	}

	_, jb := newTestSchedBackend(t, seeded.DB, true, testSchedWorkers{
		Extract: newTestExtractWorker(extSvc, nil),
	})
	reg := op.NewRegistry()
	if err := ops.RegisterExtract(reg, ops.ExtractDeps{
		Extract: extSvc,
		Jobs:    jb,
		DB:      seeded.DB,
		Config:  cfgMgr,
	}); err != nil {
		t.Fatalf("RegisterExtract: %v", err)
	}

	owner := localOwnerCaller()

	// 1a. Unconfigured provider="none" -> llmConfigured=false, remoteLlm=false, skippedPrivate=0.
	unconfRes, err := reg.Invoke(ctx, owner, "extraction.batch", mustMarshal(t, ops.ExtractionBatchIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		Scope:     op.Scope{IDs: []string{privPaper.ID}},
	}))
	if err != nil {
		t.Fatalf("extraction.batch unconfigured: %v", err)
	}
	var unconfOut ops.ExtractionBatchOut
	if err := json.Unmarshal(unconfRes.JSON, &unconfOut); err != nil {
		t.Fatalf("unmarshal unconfOut: %v", err)
	}
	if unconfOut.LLMConfigured || unconfOut.RemoteLLM || unconfOut.SkippedPrivate != 0 {
		t.Fatalf("expected unconfigured non-remote batch preview for provider=none, got %+v", unconfOut)
	}

	// 1b. Real Ollama LLM + ConfigManager: Extractions persist model="ollama:qwen3:8b"; batch must skip cached!
	if _, err := cfgMgr.Apply(ctx, map[string]any{
		"services.llm.provider": "ollama",
		"services.llm.url":      ollamaSrv.URL,
		"services.llm.model":    "qwen3:8b",
	}, cfgMgr.Snapshot().Revision); err != nil {
		t.Fatalf("cfgMgr.Apply ollama: %v", err)
	}
	ollamaClient, err := llm.NewClient(llm.ClientConfig{
		Provider:         "ollama",
		BaseURL:          ollamaSrv.URL,
		Model:            "qwen3:8b",
		AllowNonLoopback: true,
	})
	if err != nil {
		t.Fatalf("llm.NewClient: %v", err)
	}
	if _, err := extSvc.ExtractPaper(ctx, pubPaper.ID, "", ollamaClient, extract.ExtractOptions{Force: true}); err != nil {
		t.Fatalf("ExtractPaper with real Ollama client: %v", err)
	}

	cachedRes, err := reg.Invoke(ctx, owner, "extraction.batch", mustMarshal(t, ops.ExtractionBatchIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		Scope:     op.Scope{IDs: []string{pubPaper.ID}},
	}))
	if err != nil {
		t.Fatalf("extraction.batch cached: %v", err)
	}
	var cachedOut ops.ExtractionBatchOut
	if err := json.Unmarshal(cachedRes.JSON, &cachedOut); err != nil {
		t.Fatalf("unmarshal cachedOut: %v", err)
	}
	if !cachedOut.LLMConfigured || cachedOut.Model != "ollama:qwen3:8b" {
		t.Fatalf("expected configured ollama:qwen3:8b, got %+v", cachedOut)
	}
	if cachedOut.SkippedCached != 1 || cachedOut.EligiblePapers != 0 || cachedOut.EstimatedLLMCalls != 0 {
		t.Fatalf("expected 100%% cache skip under real ConfigManager, got %+v", cachedOut)
	}

	// 1c. Anthropic fallback to services.llm.model when services.anthropic.model is empty.
	if _, err := cfgMgr.Apply(ctx, map[string]any{
		"services.llm.provider":    "anthropic",
		"services.llm.url":         "",
		"services.llm.model":       "claude-fallback",
		"services.anthropic.model": "",
		"services.anthropic.url":   "",
	}, cfgMgr.Snapshot().Revision); err != nil {
		t.Fatalf("cfgMgr.Apply anthropic fallback: %v", err)
	}
	anthRes, err := reg.Invoke(ctx, owner, "extraction.batch", mustMarshal(t, ops.ExtractionBatchIn{
		WriteOpts: ops.WriteOpts{DryRun: true},
		Scope:     op.Scope{IDs: []string{pubPaper.ID}},
	}))
	if err != nil {
		t.Fatalf("extraction.batch anthropic fallback: %v", err)
	}
	var anthOut ops.ExtractionBatchOut
	if err := json.Unmarshal(anthRes.JSON, &anthOut); err != nil {
		t.Fatalf("unmarshal anthOut: %v", err)
	}
	if !anthOut.LLMConfigured || !anthOut.RemoteLLM || anthOut.Model != "anthropic:claude-fallback" {
		t.Fatalf("expected anthropic:claude-fallback remote, got %+v", anthOut)
	}

	// 2. Adding multiple methods (even bare path) assigns distinct stable keys k and never overwrites;
	// keyword remove + add never resurrects deleted machine keywords or overwrites prior added keywords.
	for i, name := range []string{"UserMethodA", "UserMethodB", "UserMethodA"} {
		if _, err := reg.Invoke(ctx, owner, "extraction-edit.add", mustMarshal(t, ops.ExtractionEditAddIn{
			WriteMeta:     op.WriteMeta{RequestID: "add-m-" + string(rune('1'+i))},
			Paper:         op.Selector{ID: pubPaper.ID},
			Path:          "methods",
			Value:         map[string]any{"name": name},
			SchemaVersion: 1,
		})); err != nil {
			t.Fatalf("add method %s: %v", name, err)
		}
	}
	// Remove machine keyword from validExtractPayload ("contrastive learning"), then add two user keywords.
	if _, err := reg.Invoke(ctx, owner, "extraction-edit.remove", mustMarshal(t, ops.ExtractionEditRemoveIn{
		WriteMeta:     op.WriteMeta{RequestID: "rm-kw-1"},
		Paper:         op.Selector{ID: pubPaper.ID},
		Path:          "keywords",
		Value:         "contrastive learning",
		SchemaVersion: 1,
	})); err != nil {
		t.Fatalf("remove machine keyword: %v", err)
	}
	for _, kw := range []string{"UserKwA", "UserKwB"} {
		if _, err := reg.Invoke(ctx, owner, "extraction-edit.add", mustMarshal(t, ops.ExtractionEditAddIn{
			WriteMeta:     op.WriteMeta{RequestID: "add-kw-" + kw},
			Paper:         op.Selector{ID: pubPaper.ID},
			Path:          "keywords",
			Value:         kw,
			SchemaVersion: 1,
		})); err != nil {
			t.Fatalf("add keyword %s: %v", kw, err)
		}
	}

	getRes, err := reg.Invoke(ctx, owner, "extraction.get", mustMarshal(t, ops.ExtractionGetIn{
		Paper: op.Selector{ID: pubPaper.ID},
	}))
	if err != nil {
		t.Fatalf("extraction.get after adds: %v", err)
	}
	var getOut ops.ExtractionViewOut
	if err := json.Unmarshal(getRes.JSON, &getOut); err != nil {
		t.Fatalf("unmarshal getOut: %v", err)
	}
	methodsRaw, _ := getOut.Data["methods"].([]any)
	if len(methodsRaw) != 4 {
		t.Fatalf("expected 1 machine + 3 added methods (no collision), got %d: %+v", len(methodsRaw), methodsRaw)
	}
	seenKeys := map[string]bool{}
	var removeMethodKey string
	for _, mAny := range methodsRaw {
		mMap, _ := mAny.(map[string]any)
		k, _ := mMap["k"].(string)
		if k == "" || seenKeys[k] {
			t.Fatalf("expected unique non-empty k on every method, got %+v", mMap)
		}
		seenKeys[k] = true
		if mMap["name"] == "UserMethodB" {
			removeMethodKey = k
		}
	}
	if _, err := reg.Invoke(ctx, owner, "extraction-edit.remove", mustMarshal(t, ops.ExtractionEditRemoveIn{
		WriteMeta:     op.WriteMeta{RequestID: "rm-method-b"},
		Paper:         op.Selector{ID: pubPaper.ID},
		Path:          extract.FormatKeyPath("methods", removeMethodKey, ""),
		SchemaVersion: 1,
	})); err != nil {
		t.Fatalf("remove method by key %s: %v", removeMethodKey, err)
	}

	kwRaw, _ := getOut.Data["keywords"].([]any)
	var kwList []string
	for _, item := range kwRaw {
		if s, ok := item.(string); ok {
			kwList = append(kwList, s)
		}
	}
	joinedKw := "|" + strings.Join(kwList, "|") + "|"
	if strings.Contains(joinedKw, "|contrastive learning|") || !strings.Contains(joinedKw, "|UserKwA|") || !strings.Contains(joinedKw, "|UserKwB|") {
		t.Fatalf("unexpected keywords after remove+add: %v", kwList)
	}

	// 3. Editing preserves non-confirmed tier on unconfirmed edits AND preserves confirmed on abstract confirms.
	if _, err := reg.Invoke(ctx, owner, "extraction-edit.set", mustMarshal(t, ops.ExtractionEditSetIn{
		WriteMeta:     op.WriteMeta{RequestID: "set-rp-1"},
		Paper:         op.Selector{ID: pubPaper.ID},
		Path:          "research_problem",
		Value:         "Edited research problem without confirm",
		SchemaVersion: 1,
	})); err != nil {
		t.Fatalf("set unconfirmed research_problem: %v", err)
	}
	if _, err := reg.Invoke(ctx, owner, "extraction.confirm", mustMarshal(t, ops.ExtractionConfirmIn{
		WriteMeta:     op.WriteMeta{RequestID: "confirm-rp-1"},
		Paper:         op.Selector{ID: pubPaper.ID},
		Path:          "research_problem",
		SchemaVersion: 1,
	})); err != nil {
		t.Fatalf("confirm abstract research_problem: %v", err)
	}
	if _, err := reg.Invoke(ctx, owner, "extraction-edit.set", mustMarshal(t, ops.ExtractionEditSetIn{
		WriteMeta:     op.WriteMeta{RequestID: "set-rp-2"},
		Paper:         op.Selector{ID: pubPaper.ID},
		Path:          "research_problem",
		Value:         "Edited again after confirm",
		SchemaVersion: 1,
	})); err != nil {
		t.Fatalf("edit after abstract confirm: %v", err)
	}

	getAfterRes, err := reg.Invoke(ctx, owner, "extraction.get", mustMarshal(t, ops.ExtractionGetIn{
		Paper: op.Selector{ID: pubPaper.ID},
	}))
	if err != nil {
		t.Fatalf("extraction.get verify confirm: %v", err)
	}
	var getAfter ops.ExtractionViewOut
	if err := json.Unmarshal(getAfterRes.JSON, &getAfter); err != nil {
		t.Fatalf("unmarshal getAfter: %v", err)
	}
	rpConfirmed := false
	for _, ev := range getAfter.Evidence {
		if ev.Path == "research_problem" && ev.Check == extract.CheckConfirmed {
			rpConfirmed = true
		}
	}
	if !rpConfirmed {
		t.Fatalf("expected abstract confirmation on research_problem to survive subsequent SetEdit, got %+v", getAfter.Evidence)
	}

	// 10. extraction.list prefers grounded results over no_quote rows.
	noQuoteK := extract.ComputeStableKey("CIFAR-10", "Acc", "UngroundedProposed", "99.9")
	groundedK := extract.ComputeStableKey("ImageNet", "Acc", "GroundedProposed", "81.2")
	bestData := mustMarshal(t, map[string]any{
		"tldr": "Best result test",
		"results": []map[string]any{
			{"k": noQuoteK, "dataset": "CIFAR-10", "metric": "Acc", "system": "UngroundedProposed", "value": "99.9", "unit": "%", "is_proposed": true},
			{"k": groundedK, "dataset": "ImageNet", "metric": "Acc", "system": "GroundedProposed", "value": "81.2", "unit": "%", "is_proposed": true},
		},
	})
	bestEv := mustMarshal(t, []extract.Evidence{
		{Path: "results[k=" + noQuoteK + "]", Check: extract.CheckNoQuote},
		{Path: "results[k=" + groundedK + "]", Check: extract.CheckValueInQuote, Quote: "81.2% on ImageNet"},
	})
	if _, err := seeded.DB.Writer().ExecContext(ctx, `
		INSERT INTO extractions (id, paper_id, schema_id, schema_version, model, input_hash, data, evidence, created_at)
		VALUES ('ext-best-res-test', ?, 'paper_card', 1, 'ollama:qwen3:8b', 'ih-best', ?, ?, ?)
	`, pubPaper.ID, string(bestData), string(bestEv), time.Now().UnixMilli()); err != nil {
		t.Fatalf("insert grounded extraction: %v", err)
	}

	listRes2, err := reg.Invoke(ctx, owner, "extraction.list", mustMarshal(t, ops.ExtractionListIn{
		PaperIDs: []string{pubPaper.ID},
	}))
	if err != nil {
		t.Fatalf("extraction.list grounded preference: %v", err)
	}
	var listOut2 ops.ExtractionListOut
	if err := json.Unmarshal(listRes2.JSON, &listOut2); err != nil {
		t.Fatalf("unmarshal listOut2: %v", err)
	}
	if len(listOut2.Items) != 1 || listOut2.Items[0].BestResult != "Acc: 81.2 % · ImageNet" {
		t.Fatalf("expected grounded result in BestResult, got %+v", listOut2.Items)
	}
}

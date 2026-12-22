package ops_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/testkit"
)

func TestComparisonGetOp(t *testing.T) {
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
	_, jb := newTestSchedBackend(t, seeded.DB, true, testSchedWorkers{
		Extract: newTestExtractWorker(svc, func() llm.LLM { return client }),
	})

	reg := op.NewRegistry()
	if err := ops.RegisterExtract(reg, ops.ExtractDeps{
		Extract:     svc,
		Jobs:        jb,
		DB:          seeded.DB,
		IsLLMRemote: func(context.Context) bool { return false },
		Bus:         bus,
		ShortWait:   30 * time.Second,
	}); err != nil {
		t.Fatalf("RegisterExtract: %v", err)
	}

	owner := localOwnerCaller()
	remoteContent := remoteReadCaller()
	remoteContent.Scopes = op.NewScopes(op.ScopeRead, op.ScopeContent)
	remoteNoContent := remoteReadCaller()

	pubPaper := seeded.Papers[0].Paper
	privPaper := seeded.Papers[1].Paper

	if _, err := reg.Invoke(ctx, owner, "extraction.run", mustMarshal(t, ops.ExtractionRunIn{
		WriteMeta: op.WriteMeta{RequestID: "cmp-ext-1"},
		Paper:     op.Selector{ID: pubPaper.ID},
	})); err != nil {
		t.Fatalf("extraction.run pub: %v", err)
	}

	// Missing armari:content must be rejected.
	if _, err := reg.Invoke(ctx, remoteNoContent, "comparison.get", []byte(`{}`)); !errors.Is(err, errs.New(errs.CodeInsufficientScope, "")) {
		t.Fatalf("expected CodeInsufficientScope for remote comparison.get without armari:content, got %v", err)
	}

	// Owner sees both public and private papers; extracted paper carries camelCase data filtered by fields.
	res, err := reg.Invoke(ctx, owner, "comparison.get", mustMarshal(t, ops.ComparisonGetIn{
		Fields: []string{"tldr", "paperType"},
	}))
	if err != nil {
		t.Fatalf("comparison.get owner: %v", err)
	}
	var out ops.ComparisonGetOut
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatalf("unmarshal ComparisonGetOut: %v", err)
	}
	if out.SchemaID != extract.BuiltinPaperCardSchemaID {
		t.Fatalf("schemaId = %q, want %q", out.SchemaID, extract.BuiltinPaperCardSchemaID)
	}
	if out.Total < 2 || out.ExtractedCount != 1 {
		t.Fatalf("unexpected totals: total=%d extracted=%d items=%d", out.Total, out.ExtractedCount, len(out.Data))
	}
	if np, ok := findWarning(out.Warnings, errs.CodeNotProcessed); !ok || int(np.Details["papers"].(float64)) != out.Total-out.ExtractedCount {
		t.Fatalf("comparison.get warnings = %v, want notProcessed for %d papers without an extraction", out.Warnings, out.Total-out.ExtractedCount)
	}
	var foundPub, foundPriv bool
	for _, row := range out.Data {
		if row.PaperID == pubPaper.ID {
			foundPub = true
			if !row.Extracted || row.Data["tldr"] == nil || row.Data["paperType"] == nil {
				t.Fatalf("expected extracted tldr+paperType on pub row, got %+v", row)
			}
			if _, hasMethods := row.Data["methods"]; hasMethods {
				t.Fatalf("expected methods filtered out when fields=[tldr,paperType], got %+v", row.Data)
			}
		}
		if row.PaperID == privPaper.ID {
			foundPriv = true
		}
	}
	if !foundPub || !foundPriv {
		t.Fatalf("expected both pub and priv papers for owner, foundPub=%v foundPriv=%v", foundPub, foundPriv)
	}

	// Remote caller must never see private paper in comparison table.
	resRemote, err := reg.Invoke(ctx, remoteContent, "comparison.get", []byte(`{}`))
	if err != nil {
		t.Fatalf("comparison.get remote: %v", err)
	}
	var remoteOut ops.ComparisonGetOut
	if err := json.Unmarshal(resRemote.JSON, &remoteOut); err != nil {
		t.Fatalf("unmarshal remote ComparisonGetOut: %v", err)
	}
	for _, row := range remoteOut.Data {
		if row.PaperID == privPaper.ID {
			t.Fatalf("remote comparison.get leaked private paper %s", privPaper.ID)
		}
	}

	// Regression camelCase field filters keep snake_case evidence, budget rejects tiny budgets on empty scope,
	// unknown schemaId returns notFound, and cursor rejects cross-visibility replay.
	resPage1, err := reg.Invoke(ctx, owner, "comparison.get", mustMarshal(t, ops.ComparisonGetIn{
		Fields: []string{"paperType"},
		Page:   op.Page{Limit: 1},
	}))
	if err != nil {
		t.Fatalf("comparison.get page 1: %v", err)
	}
	var page1 ops.ComparisonGetOut
	_ = json.Unmarshal(resPage1.JSON, &page1)
	if page1.NextCursor == "" || page1.ExtractedCount != 1 {
		t.Fatalf("expected nextCursor and full-scope extractedCount=1 on page1, got %+v", page1)
	}
	// Replay owner cursor as remote caller -> staleCursor.
	if _, err := reg.Invoke(ctx, remoteContent, "comparison.get", mustMarshal(t, ops.ComparisonGetIn{
		Fields: []string{"paperType"},
		Page:   op.Page{Limit: 1, Cursor: page1.NextCursor},
	})); !errors.Is(err, errs.New(errs.CodeStaleCursor, "")) {
		t.Fatalf("expected CodeStaleCursor on visibility change, got %v", err)
	}
	// Unknown schemaId -> notFound.
	if _, err := reg.Invoke(ctx, owner, "comparison.get", mustMarshal(t, ops.ComparisonGetIn{
		SchemaID: "missing-schema",
	})); !errors.Is(err, errs.New(errs.CodeNotFound, "")) {
		t.Fatalf("expected CodeNotFound on missing schemaId, got %v", err)
	}
	// Tiny budget on empty scope -> budgetTooSmall.
	if _, err := reg.Invoke(ctx, owner, "comparison.get", mustMarshal(t, ops.ComparisonGetIn{
		Scope:  op.Scope{IDs: []string{"nonexistent-paper"}},
		Budget: op.Budget{MaxBytes: 8},
	})); !errors.Is(err, errs.New(errs.CodeBudgetTooSmall, "")) {
		t.Fatalf("expected CodeBudgetTooSmall on tiny budget, got %v", err)
	}
}

func TestPaperSearchSnippetHitIDChunkIDAndSupplementFileRef(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	ctx := context.Background()

	pubPaper := seeded.Papers[0].Paper
	suppPath := filepath.Join("papers", pubPaper.ID, "supplement.pdf")
	fullSuppPath := filepath.Join(seeded.LibraryDir, suppPath)
	if err := os.MkdirAll(filepath.Dir(fullSuppPath), 0o755); err != nil {
		t.Fatalf("mkdir supp dir: %v", err)
	}
	if err := os.WriteFile(fullSuppPath, []byte("%PDF-1.4\n%supplement\n"), 0o600); err != nil {
		t.Fatalf("write supp pdf: %v", err)
	}

	suppAttID := "att-supp-" + pubPaper.ID
	suppSHA := strings.Repeat("b", 64)

	if err := seeded.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, has_text_layer, state, added_at)
			VALUES (?, ?, 'supplement', 'managed', ?, 'application/pdf', ?, 24, 1000, 3, 1, 'ok', 1000)
		`, suppAttID, pubPaper.ID, suppPath, suppSHA); err != nil {
			return err
		}
		suppDoc := &docjson.Document{
			Parser:           "test",
			ParserVersion:    "2.0.0",
			ConfigHash:       "cfg-supp",
			AttachmentSHA256: suppSHA,
			Pages: []docjson.Page{
				{Index: 0, Width: 612, Height: 792},
				{Index: 1, Width: 612, Height: 792},
				{Index: 2, Width: 612, Height: 792},
			},
			Blocks: []docjson.Block{
				{ID: "sh1", Type: docjson.BlockHeading, SectionPath: []string{"Appendix A"}, Text: "Appendix A", Spans: []docjson.Span{{Page: 2}}},
				{ID: "sp1", Type: docjson.BlockParagraph, SectionPath: []string{"Appendix A"}, Text: "Appendix ablation introduces HyperbolicSparseProof verification across benchmarks.", Spans: []docjson.Span{{Page: 2, Rect: &model.Rect{0.1, 0.2, 0.8, 0.4}}}},
			},
		}
		prep, err := paperdoc.PrepareFromDoc(pubPaper.ID, suppAttID, suppSHA, suppDoc, 1000)
		if err != nil {
			return err
		}
		_, _, err = paperdoc.UpsertTx(ctx, tx, prep)
		return err
	}); err != nil {
		t.Fatalf("seed supplement paper_doc: %v", err)
	}

	reg := newSearchTestRegistry(t, seeded)
	owner := localOwnerCaller()
	remoteWithContent := remoteReadCaller()
	remoteWithContent.Scopes = op.NewScopes(op.ScopeRead, op.ScopeContent)

	res, err := reg.Invoke(ctx, owner, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "HyperbolicSparseProof",
	}))
	if err != nil {
		t.Fatalf("paper.search owner: %v", err)
	}
	var out ops.PaperSearchOut
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatalf("unmarshal PaperSearchOut: %v", err)
	}
	if len(out.Data) != 1 || len(out.Data[0].Snippets) == 0 {
		t.Fatalf("expected 1 hit with snippet, got %+v", out.Data)
	}
	sn := out.Data[0].Snippets[0]
	if sn.AttachmentID != suppAttID || sn.SectionID == "" || sn.HitID == "" {
		t.Fatalf("expected snippet attachmentId=%q, non-empty sectionId and hitId, got %+v", suppAttID, sn)
	}
	if sn.File == nil || sn.File.AttachmentID != suppAttID || sn.File.SHA256 != suppSHA || sn.File.Path == "" {
		t.Fatalf("expected supplement FileRef with path and sha256 on snippet, got %+v", sn.File)
	}

	// Remote caller gets supplement FileRef with path stripped.
	resRem, err := reg.Invoke(ctx, remoteWithContent, "paper.search", mustMarshal(t, ops.PaperSearchIn{
		Query: "HyperbolicSparseProof",
	}))
	if err != nil {
		t.Fatalf("paper.search remote: %v", err)
	}
	var outRem ops.PaperSearchOut
	if err := json.Unmarshal(resRem.JSON, &outRem); err != nil {
		t.Fatalf("unmarshal remote PaperSearchOut: %v", err)
	}
	if len(outRem.Data) != 1 || len(outRem.Data[0].Snippets) == 0 {
		t.Fatalf("expected 1 remote hit with snippet, got %+v", outRem.Data)
	}
	remSn := outRem.Data[0].Snippets[0]
	if remSn.File == nil || remSn.File.AttachmentID != suppAttID || remSn.File.Path != "" {
		t.Fatalf("expected remote supplement FileRef with empty path, got %+v", remSn.File)
	}
}

func TestDefaultPrivateFolderAutoMarksImportsPrivate(t *testing.T) {
	ctx := context.Background()
	seeded := testkit.NewLibrary(t, testkit.LibraryConfig{})
	bus := event.NewBus(event.Options{})

	schedObj, jb := newTestSchedBackend(t, seeded.DB, false, testSchedWorkers{})
	reg := op.NewRegistry()
	common := ops.CommonDeps{
		DB:         seeded.DB,
		LibraryDir: seeded.LibraryDir,
		Queue:      testSchedJobEnqueuer{s: schedObj, jb: jb},
		Events:     bus,
	}
	if err := ops.RegisterCollection(reg, ops.CollectionDeps{CommonDeps: common}); err != nil {
		t.Fatalf("RegisterCollection: %v", err)
	}
	if err := ops.RegisterImport(reg, ops.ImportDeps{
		CommonDeps: common,
		Papers:     seeded.Library,
	}); err != nil {
		t.Fatalf("RegisterImport: %v", err)
	}
	if err := ops.RegisterPaper(reg, ops.PaperDeps{
		CommonDeps: ops.CommonDeps{
			DB:         seeded.DB,
			LibraryDir: seeded.LibraryDir,
			Events:     bus,
		},
		Papers: seeded.Library,
	}); err != nil {
		t.Fatalf("RegisterPaper: %v", err)
	}

	owner := localOwnerCaller()
	colRes, err := reg.Invoke(ctx, owner, "collection.create", mustMarshal(t, ops.CollectionCreateIn{
		WriteOpts:      ops.WriteOpts{RequestID: "col-priv-1"},
		Name:           "Confidential Drafts",
		DefaultPrivate: true,
	}))
	if err != nil {
		t.Fatalf("collection.create: %v", err)
	}
	var col ops.CollectionView
	if err := json.Unmarshal(colRes.JSON, &col); err != nil {
		t.Fatalf("unmarshal CollectionView: %v", err)
	}
	if !col.DefaultPrivate {
		t.Fatalf("expected defaultPrivate=true on created collection, got %+v", col)
	}
	if col.Revision != 1 {
		t.Fatalf("expected initial revision=1 after collection.create, got %d", col.Revision)
	}

	// Import identifier into the default-private folder without explicit private=true.
	impRes, err := reg.Invoke(ctx, owner, "import.identifier", mustMarshal(t, ops.ImportIdentifierIn{
		WriteOpts:    ops.WriteOpts{RequestID: "imp-priv-id-1"},
		Identifier:   "10.1000/priv-folder-test",
		CollectionID: col.ID,
	}))
	if err != nil {
		t.Fatalf("import.identifier: %v", err)
	}
	var impOut ops.ImportIdentifierOut
	if err := json.Unmarshal(impRes.JSON, &impOut); err != nil {
		t.Fatalf("unmarshal ImportIdentifierOut: %v", err)
	}
	if !impOut.Paper.Private {
		t.Fatalf("expected paper imported into default-private folder to be private=true")
	}

	// Toggle defaultPrivate off via collection.update.
	updRes, err := reg.Invoke(ctx, owner, "collection.update", mustMarshal(t, ops.CollectionUpdateIn{
		WriteMeta:      op.WriteMeta{RequestID: "col-priv-upd-1", ExpectedRevision: &col.Revision},
		ID:             col.ID,
		DefaultPrivate: op.PatchField[bool]{Set: true, Value: false},
	}))
	if err != nil {
		t.Fatalf("collection.update: %v", err)
	}
	var updCol ops.CollectionView
	if err := json.Unmarshal(updRes.JSON, &updCol); err != nil {
		t.Fatalf("unmarshal updated CollectionView: %v", err)
	}
	if updCol.DefaultPrivate {
		t.Fatalf("expected defaultPrivate=false after update, got %+v", updCol)
	}
	if updCol.Revision != col.Revision+1 {
		t.Fatalf("expected single revision bump from %d to %d, got %d", col.Revision, col.Revision+1, updCol.Revision)
	}
}

func TestMCPClientListPinsLibraryAndUsesEnvVar(t *testing.T) {
	ctx := context.Background()
	seeded := testkit.NewLibrary(t, testkit.LibraryConfig{})
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	reg := op.NewRegistry()
	if err := ops.RegisterSettings(reg, ops.SettingDeps{
		Config:       cfgMgr,
		DB:           seeded.DB,
		LibraryDir:   seeded.LibraryDir,
		DataDir:      filepath.Join(filepath.Dir(seeded.LibraryDir), "Dir With Spaces"),
		MCPConfigGen: ops.GenerateMCPClientSnippets,
		LibraryNameFn: func(_ context.Context, libID string) string {
			if libID == "lib-uuid-123" {
				return "research lab"
			}
			return libID
		},
	}); err != nil {
		t.Fatalf("RegisterSettings: %v", err)
	}

	caller := localOwnerCaller()
	caller.LibraryID = "lib-uuid-123"
	res, err := reg.Invoke(ctx, caller, "mcp-client.list", []byte(`{}`))
	if err != nil {
		t.Fatalf("mcp-client.list: %v", err)
	}
	var out ops.MCPClientListOut
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatalf("unmarshal MCPClientListOut: %v", err)
	}

	var sawStdioPin, sawClaudeHTTP bool
	for _, s := range out.Items {
		if s.Transport == "stdio" {
			if !strings.Contains(s.Content, "research lab") || (!strings.Contains(s.Content, "-L") && !strings.Contains(s.Content, "--library")) {
				t.Fatalf("stdio snippet %s did not pin library: %s", s.Client, s.Content)
			}
			if s.Client == "Claude Code (CLI)" && (!strings.Contains(s.Content, "'research lab'") || !strings.Contains(s.Content, "Dir With Spaces'")) {
				t.Fatalf("Claude Code (CLI) snippet must shell-quote paths/names with spaces, got:\n%s", s.Content)
			}
			sawStdioPin = true
		}
		if strings.Contains(s.Client, "Claude Code") && s.Transport == "http" {
			sawClaudeHTTP = true
			if !strings.Contains(s.Content, "${ARMARI_MCP_TOKEN}") {
				t.Fatalf("Claude Code HTTP snippet should use ${ARMARI_MCP_TOKEN} env var, got:\n%s", s.Content)
			}
			if strings.Contains(s.Content, "<YOUR_ARMARI_MCP_TOKEN>") {
				t.Fatalf("Claude Code HTTP snippet leaked placeholder token instead of env var:\n%s", s.Content)
			}
		}
	}
	if !sawStdioPin || !sawClaudeHTTP {
		t.Fatalf("missing expected snippets: stdio=%v claudeHTTP=%v", sawStdioPin, sawClaudeHTTP)
	}
}

// TestGenerateMCPClientSnippetsPinsLibraryPerTransport covers the regression:
// the default and second libraries must yield different snippets, stdio must
// carry the device root plus the library name (no per-library --library-dir),
// and HTTP snippets must pin ?library=.
func TestGenerateMCPClientSnippetsPinsLibraryPerTransport(t *testing.T) {
	gen := func(lib string) []ops.MCPClientSnippetDTO {
		return ops.GenerateMCPClientSnippets(ops.MCPClientGenOptions{
			BinaryPath: "armari",
			DataDir:    "/dev/root",
			Library:    lib,
			HTTPURL:    "http://127.0.0.1:43115/mcp",
		})
	}
	def, second := gen("default"), gen("second lib")
	if len(def) == 0 || len(def) != len(second) {
		t.Fatalf("unexpected snippet counts: %d vs %d", len(def), len(second))
	}
	for i := range def {
		d, s := def[i], second[i]
		if d.Content == s.Content {
			t.Fatalf("%s: default and second snippets are identical:\n%s", d.Client, d.Content)
		}
		if strings.Contains(s.Content, "--library-dir") {
			t.Fatalf("%s: snippet must not carry --library-dir:\n%s", s.Client, s.Content)
		}
		switch s.Transport {
		case "stdio":
			if !strings.Contains(s.Content, "/dev/root") || !strings.Contains(s.Content, "second lib") {
				t.Fatalf("%s: stdio snippet lacks data root or library:\n%s", s.Client, s.Content)
			}
		case "http":
			if !strings.Contains(s.Content, "library=second+lib") {
				t.Fatalf("%s: HTTP snippet does not pin the library:\n%s", s.Client, s.Content)
			}
			if !strings.Contains(d.Content, "library=default") {
				t.Fatalf("%s: default HTTP snippet does not pin the library:\n%s", d.Client, d.Content)
			}
		}
	}
}

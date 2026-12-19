package extract

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/platform/store"
)

func openTestService(t *testing.T) (*store.DB, *Service) {
	t.Helper()
	db, err := store.Open(context.Background(), t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	svc, err := NewService(db, ServiceConfig{})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if err := svc.EnsureBuiltinSchemas(context.Background()); err != nil {
		t.Fatalf("EnsureBuiltinSchemas: %v", err)
	}
	return db, svc
}

func upsertTestPaperDoc(t *testing.T, db *store.DB, paperID, attID, sha, parser, version string, blocks []docjson.Block) {
	t.Helper()
	ctx := context.Background()
	maxPage := 0
	for _, b := range blocks {
		for _, sp := range b.Spans {
			if sp.Page > maxPage {
				maxPage = sp.Page
			}
		}
	}
	pages := make([]docjson.Page, maxPage+1)
	for i := range pages {
		pages[i] = docjson.Page{Index: i, Width: 612, Height: 792}
	}
	doc := &docjson.Document{
		Parser:           parser,
		ParserVersion:    version,
		ConfigHash:       "cfg-" + version,
		AttachmentSHA256: sha,
		Pages:            pages,
		Blocks:           blocks,
	}
	prep, err := paperdoc.PrepareFromDoc(paperID, attID, sha, doc, 1700000000000)
	if err != nil {
		t.Fatalf("PrepareFromDoc: %v", err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, _, err := paperdoc.UpsertTx(ctx, tx, prep)
		return err
	}); err != nil {
		t.Fatalf("UpsertTx: %v", err)
	}
}

func seedTestPaperWithChunks(t *testing.T, db *store.DB, private bool) (paperID, attID, sha string) {
	t.Helper()
	ctx := context.Background()
	paperID = uuid.Must(uuid.NewV7()).String()
	attID = uuid.Must(uuid.NewV7()).String()
	sha = "a1b2c3d4e5f60123456789abcdef0123456789abcdef0123456789abcdef0123"
	now := int64(1700000000000)

	privInt := 0
	if private {
		privInt = 1
	}

	_, err := db.Writer().ExecContext(ctx, `
		INSERT INTO papers (id, seq, status, type, title, abstract, private, added_at, updated_at)
		VALUES (?, 1, 'ok', 'conference', 'SCARF: Self-Supervised Contrastive Learning', 'SCARF learns representations via contrastive learning on tabular data.', ?, ?, ?)
	`, paperID, privInt, now, now)
	if err != nil {
		t.Fatalf("insert paper: %v", err)
	}

	_, err = db.Writer().ExecContext(ctx, `
		INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, has_text_layer, state, added_at)
		VALUES (?, ?, 'main', 'managed', 'papers/01/scarf.pdf', 'application/pdf', ?, 1024, ?, 10, 1, 'ok', ?)
	`, attID, paperID, sha, now, now)
	if err != nil {
		t.Fatalf("insert attachment: %v", err)
	}

	upsertTestPaperDoc(t, db, paperID, attID, sha, "builtin", "2.0.0", []docjson.Block{
		{
			ID:          "h1",
			Type:        docjson.BlockHeading,
			Level:       1,
			SectionPath: []string{"4 Experiments"},
			Text:        "4 Experiments",
			Spans:       []docjson.Span{docjson.RectSpan(4, model.Rect{72, 380, 300, 400})},
		},
		{
			ID:          "p1",
			Type:        docjson.BlockParagraph,
			SectionPath: []string{"4 Experiments"},
			Text:        "On OpenML-CC18, SCARF achieves 89.5% Accuracy compared to 84.1% Accuracy for MLP.",
			Spans:       []docjson.Span{docjson.RectSpan(4, model.Rect{72, 410, 540, 468})},
		},
	})

	return paperID, attID, sha
}

func TestExtractEndToEndAndGetExtractionNotExtracted(t *testing.T) {
	t.Parallel()
	db, svc := openTestService(t)
	paperID, attID, sha := seedTestPaperWithChunks(t, db, false)
	ctx := context.Background()

	// Before extraction: GetExtraction must return Extracted=false and "尚未抽取".
	before, err := svc.GetExtraction(ctx, paperID, "")
	if err != nil {
		t.Fatalf("GetExtraction before: %v", err)
	}
	if before.Extracted || before.Message != NotExtractedMessage {
		t.Fatalf("unexpected pre-extraction view: %+v", before)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// Return invalid paper_type on attempt 1 to verify JSON Schema retry with error feedback.
			_, _ = w.Write([]byte(`{
				"model": "qwen3:8b",
				"message": {
					"role": "assistant",
					"content": "{\"data\":{\"tldr\":\"Self-supervised tabular learning.\",\"paper_type\":\"INVALID_ENUM\"},\"evidence\":[]}"
				}
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"model": "qwen3:8b",
			"message": {
				"role": "assistant",
				"content": "{\"data\":{\"tldr\":\"Self-supervised tabular learning.\",\"paper_type\":\"method\",\"methods\":[{\"name\":\"SCARF\",\"description\":\"Random feature corruption contrastive learning\"}],\"datasets\":[{\"name\":\"OpenML-CC18\",\"role\":\"eval\"}],\"results\":[{\"task\":\"tabular classification\",\"dataset\":\"OpenML-CC18\",\"metric\":\"Accuracy\",\"system\":\"SCARF\",\"value\":\"89.5%\",\"unit\":\"%\",\"is_proposed\":true},{\"task\":\"tabular classification\",\"dataset\":\"OpenML-CC18\",\"metric\":\"Accuracy\",\"system\":\"MLP\",\"value\":\"84.1%\",\"unit\":\"%\",\"is_proposed\":false}],\"keywords\":[\"contrastive learning\",\"tabular\"]},\"evidence\":[{\"path\":\"tldr\",\"quote\":\"SCARF learns representations via contrastive learning on tabular data.\"},{\"path\":\"results[0]\",\"quote\":\"On OpenML-CC18, SCARF achieves 89.5% Accuracy compared to 84.1% Accuracy for MLP.\"},{\"path\":\"results[1]\",\"quote\":\"Hallucinated quote not in paper.\"}]}"
			}
		}`))
	}))
	defer srv.Close()

	modelClient, err := llm.NewClient(llm.ClientConfig{
		Provider: "ollama",
		BaseURL:  srv.URL,
		Model:    "qwen3:8b",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	view, err := svc.ExtractPaper(ctx, paperID, "", modelClient, ExtractOptions{})
	if err != nil {
		t.Fatalf("ExtractPaper: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 LLM calls (1 schema retry), got %d", calls.Load())
	}
	if !view.Extracted || view.Card == nil {
		t.Fatalf("expected extracted view with Card, got %+v", view)
	}
	if len(view.Card.Results) != 2 {
		t.Fatalf("results len = %d, want 2", len(view.Card.Results))
	}

	// Verify stable keys populated and deterministic.
	wantKey0 := ComputeStableKey("tabular classification", "OpenML-CC18", "Accuracy", "SCARF")
	if view.Card.Results[0].K != wantKey0 {
		t.Fatalf("result[0].K = %q, want %q", view.Card.Results[0].K, wantKey0)
	}

	// Verify evidence checks and locators.
	evByPath := map[string]Evidence{}
	for _, ev := range view.Evidence {
		evByPath[ev.Path] = ev
	}
	if evByPath["tldr"].Check != CheckQuoteFound || evByPath["tldr"].Locator != nil {
		t.Fatalf("abstract tldr evidence = %+v, want quote_found with nil locator", evByPath["tldr"])
	}
	res0Path := FormatKeyPath("results", wantKey0, "")
	if evByPath[res0Path].Check != CheckValueInQuote {
		t.Fatalf("results[0] check = %q, want value_in_quote", evByPath[res0Path].Check)
	}
	if evByPath[res0Path].Locator == nil || evByPath[res0Path].Locator.AttachmentID != attID || evByPath[res0Path].Locator.SHA256 != sha || evByPath[res0Path].Locator.PageIndex != 4 {
		t.Fatalf("results[0] locator = %+v", evByPath[res0Path].Locator)
	}
	res1Key := view.Card.Results[1].K
	res1Path := FormatKeyPath("results", res1Key, "")
	if evByPath[res1Path].Check != CheckNoQuote {
		t.Fatalf("results[1] check = %q, want no_quote", evByPath[res1Path].Check)
	}

	// Cache hit check: calling ExtractPaper again with identical chunks should not call LLM.
	_, err = svc.ExtractPaper(ctx, paperID, "", modelClient, ExtractOptions{})
	if err != nil {
		t.Fatalf("cached ExtractPaper: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected cache hit with calls remaining 2, got %d", calls.Load())
	}
}

func TestUserEditOverlayAndPersistenceAcrossReExtraction(t *testing.T) {
	t.Parallel()
	db, svc := openTestService(t)
	paperID, attID, sha := seedTestPaperWithChunks(t, db, false)
	ctx := context.Background()

	// Step 1: initial extraction.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "qwen3:8b",
			"message": {
				"role": "assistant",
				"content": "{\"data\":{\"tldr\":\"Initial TLDR\",\"results\":[{\"task\":\"cls\",\"dataset\":\"OpenML-CC18\",\"metric\":\"Accuracy\",\"system\":\"SCARF\",\"value\":\"89.5%\",\"is_proposed\":true},{\"task\":\"cls\",\"dataset\":\"OpenML-CC18\",\"metric\":\"Accuracy\",\"system\":\"Baseline\",\"value\":\"80.0%\",\"is_proposed\":false}]},\"evidence\":[{\"path\":\"results[0]\",\"quote\":\"On OpenML-CC18, SCARF achieves 89.5% Accuracy compared to 84.1% Accuracy for MLP.\"}]}"
			}
		}`))
	}))
	defer srv.Close()

	modelClient, err := llm.NewClient(llm.ClientConfig{Provider: "ollama", BaseURL: srv.URL, Model: "qwen3:8b"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	view, err := svc.ExtractPaper(ctx, paperID, "", modelClient, ExtractOptions{})
	if err != nil {
		t.Fatalf("ExtractPaper: %v", err)
	}
	scarfKey := view.Card.Results[0].K
	baseKey := view.Card.Results[1].K

	// Step 2: user edits SCARF value, confirms its evidence, removes Baseline, adds a new result.
	if err := svc.SetEdit(ctx, paperID, "", FormatKeyPath("results", scarfKey, "value"), json.RawMessage(`"89.7%"`), 1, nil); err != nil {
		t.Fatalf("SetEdit: %v", err)
	}
	if err := svc.ConfirmEvidence(ctx, paperID, "", FormatKeyPath("results", scarfKey, ""), 1, &model.Locator{
		AttachmentID: attID,
		SHA256:       sha,
		PageIndex:    4,
		Quote:        "On OpenML-CC18, SCARF achieves 89.5% Accuracy",
	}); err != nil {
		t.Fatalf("ConfirmEvidence: %v", err)
	}
	if err := svc.RemoveEdit(ctx, paperID, "", FormatKeyPath("results", baseKey, ""), 1); err != nil {
		t.Fatalf("RemoveEdit: %v", err)
	}
	if err := svc.AddEdit(ctx, paperID, "", "results[k=user_custom_1]", json.RawMessage(`{"task":"cls","dataset":"OpenML-CC18","metric":"F1","system":"SCARF","value":"0.88","is_proposed":true}`), 1, nil); err != nil {
		t.Fatalf("AddEdit: %v", err)
	}

	// Step 3: force re-extraction (simulating re-parse/re-extract).
	// Also test that missing key in re-extraction surfaces as from_previous_version.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "qwen3:8b",
			"message": {
				"role": "assistant",
				"content": "{\"data\":{\"tldr\":\"New TLDR\",\"results\":[{\"task\":\"cls\",\"dataset\":\"OpenML-CC18\",\"metric\":\"Accuracy\",\"system\":\"SCARF\",\"value\":\"89.5%\",\"is_proposed\":true}]},\"evidence\":[{\"path\":\"results[0]\",\"quote\":\"On OpenML-CC18, SCARF achieves 89.5% Accuracy compared to 84.1% Accuracy for MLP.\"}]}"
			}
		}`))
	}))
	defer srv2.Close()

	modelClient2, err := llm.NewClient(llm.ClientConfig{Provider: "ollama", BaseURL: srv2.URL, Model: "qwen3:8b"})
	if err != nil {
		t.Fatalf("NewClient 2: %v", err)
	}
	reView, err := svc.ExtractPaper(ctx, paperID, "", modelClient2, ExtractOptions{Force: true})
	if err != nil {
		t.Fatalf("re-ExtractPaper: %v", err)
	}

	if len(reView.Card.Results) != 2 {
		t.Fatalf("expected 2 results (SCARF + user_custom_1), got %d: %+v", len(reView.Card.Results), reView.Card.Results)
	}
	if reView.Card.Results[0].Value != "89.7%" {
		t.Fatalf("expected user edit 89.7%% preserved after re-extract, got %q", reView.Card.Results[0].Value)
	}

	var confirmedFound bool
	for _, ev := range reView.Evidence {
		if ev.Path == FormatKeyPath("results", scarfKey, "") && ev.Check == CheckConfirmed {
			confirmedFound = true
		}
	}
	if !confirmedFound {
		t.Fatalf("expected confirmed status preserved after re-extract, got %+v", reView.Evidence)
	}
}

func TestPrivatePaperBlockedFromNonLoopbackLLM(t *testing.T) {
	t.Parallel()
	db, svc := openTestService(t)
	paperID, _, _ := seedTestPaperWithChunks(t, db, true)
	ctx := context.Background()

	remoteClient, err := llm.NewClient(llm.ClientConfig{
		Provider:         "openai-compatible",
		BaseURL:          "https://api.example.com",
		Model:            "gpt-4o-mini",
		AllowNonLoopback: true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, err = svc.ExtractPaper(ctx, paperID, "", remoteClient, ExtractOptions{})
	if !errors.Is(err, ErrPrivatePaperRemote) {
		t.Fatalf("err = %v, want ErrPrivatePaperRemote", err)
	}
}

func TestResultMatchesQuoteNormalizationAndGuards(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		result map[string]any
		quote  string
		want   bool
	}{
		{
			name:   "percent_in_caption_bare_number_in_cell",
			result: map[string]any{"dataset": "C-EVAL (test)", "metric": "Five-shot AO Accuracy", "value": "68.7%", "unit": "%"},
			quote:  "C-EVAL benchmark: GPT-4 67.1 77.6 64.5 67.8 68.7. Table 4: Five-shot average accuracy (%) in answer-only setting.",
			want:   true,
		},
		{
			name:   "abbrev_metric_and_parenthetical_dataset",
			result: map[string]any{"dataset": "MIRACL (dev)", "metric": "Recall@100 (Avg)", "value": "92.4", "unit": ""},
			quote:  "nDCG@10 R@100 mE5small 60.8 92.4 Table 4: Multilingual retrieval on the development set of MIRACL.",
			want:   true,
		},
		{
			name:   "parenthetical_dataset_in_prose",
			result: map[string]any{"dataset": "LitSearch (Avg. Specific)", "metric": "Recall@5", "value": "74.8", "unit": "%"},
			quote:  "On LitSearch, the best dense retrieval model, GritLM, achieves an average recall@5 of 74.8%.",
			want:   true,
		},
		{
			name:   "unit_in_header_and_number_in_body",
			result: map[string]any{"dataset": "A100 80GB (GPT-style)", "metric": "Training throughput", "value": "225 TFLOPs/s", "unit": "TFLOPs/s"},
			quote:  "On A100 80GB, training throughput reaches 225 TFLOPs/s.",
			want:   true,
		},
		{
			name:   "cutoff_number_mismatch_rejected",
			result: map[string]any{"dataset": "LitSearch", "metric": "Recall@20", "value": "74.8%", "unit": "%"},
			quote:  "On LitSearch, GritLM achieves an average recall@5 of 74.8%.",
			want:   false,
		},
		{
			name:   "numeric_boundary_trap_rejected",
			result: map[string]any{"dataset": "CIFAR-100", "metric": "Top-1 Accuracy", "value": "78.4%", "unit": "%"},
			quote:  "On CIFAR-100 it obtains 78.45% Top-1 Accuracy.",
			want:   false,
		},
		{
			name:   "missing_metric_rejected",
			result: map[string]any{"dataset": "OpenML-CC18", "metric": "F1", "value": "89.5%", "unit": "%"},
			quote:  "On OpenML-CC18, SCARF achieves 89.5% Accuracy.",
			want:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResultMatchesQuote(tc.result, tc.quote); got != tc.want {
				t.Fatalf("ResultMatchesQuote(%v, %q) = %v, want %v", tc.result, tc.quote, got, tc.want)
			}
		})
	}
}

func TestLiveShapedExtractionSetsAndPersistsValueInQuote(t *testing.T) {
	t.Parallel()
	db, svc := openTestService(t)
	paperID, attID, sha := seedTestPaperWithChunks(t, db, false)
	ctx := context.Background()

	// Keep SCARF benchmark block and add real-paper-like block containing PDFium U+FFFE
	// soft-hyphen markers plus overlapping sub-field facts and missing-metric guard.
	upsertTestPaperDoc(t, db, paperID, attID, sha, "builtin", "2.0.1", []docjson.Block{
		{
			ID:          "h0",
			Type:        docjson.BlockHeading,
			Level:       1,
			SectionPath: []string{"4 Experiments"},
			Text:        "4 Experiments",
			Spans:       []docjson.Span{docjson.RectSpan(4, model.Rect{72, 380, 300, 400})},
		},
		{
			ID:          "p0",
			Type:        docjson.BlockParagraph,
			SectionPath: []string{"4 Experiments"},
			Text:        "On OpenML-CC18, SCARF achieves 89.5% Accuracy compared to 84.1% Accuracy for MLP.",
			Spans:       []docjson.Span{docjson.RectSpan(4, model.Rect{72, 410, 540, 468})},
		},
		{
			ID:          "h1",
			Type:        docjson.BlockHeading,
			Level:       1,
			SectionPath: []string{"Experiments"},
			Text:        "Experiments",
			Spans:       []docjson.Span{docjson.RectSpan(5, model.Rect{72, 90, 300, 110})},
		},
		{
			ID:          "p1",
			Type:        docjson.BlockParagraph,
			SectionPath: []string{"Experiments"},
			Text:        "On LitSearch, the best dense retrieval model, GritLM-7B, achieves an author\ufffewritten average recall@5 of 74.8%. On STS, cl-nagoya/sup-simcse-ja-base achieves 80.49% Spearman's rank correlation coefficient.",
			Spans:       []docjson.Span{docjson.RectSpan(5, model.Rect{72, 120, 540, 320})},
		},
	})

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// First response emits corrupted whitespace/punctuation value ("  ") matching
			// observed live failure -> validateResultContents must reject and trigger retry.
			_, _ = w.Write([]byte(`{
				"model": "deepseek-v4.1-flash",
				"message": {
					"role": "assistant",
					"content": "{\"data\":{\"tldr\":\"Retry test\",\"results\":[{\"dataset\":\"LitSearch\",\"metric\":\"R@5\",\"system\":\"GritLM-7B\",\"value\":\"  \",\"unit\":\"%\",\"is_proposed\":false}]},\"evidence\":[]}"
				}
			}`))
			return
		}
		// Second response mimics live-shaped extraction:
		// - results[0]: whole-item quote containing U+FFFE soft hyphen folded by LLM ("author-written") + metric + value + dataset
		// - results[1]: sub-field split quotes overlapping the same contiguous span in chunk 99
		// - results[2]: quote without metric/dataset (must stay quote_found, never value_in_quote)
		_, _ = w.Write([]byte(`{
			"model": "deepseek-v4.1-flash",
			"message": {
				"role": "assistant",
				"content": "{\"data\":{\"tldr\":\"GritLM evaluation\",\"results\":[{\"dataset\":\"LitSearch (Avg. Specific)\",\"metric\":\"Recall@5\",\"system\":\"GritLM-7B\",\"value\":\"74.8\",\"unit\":\"%\",\"is_proposed\":false},{\"dataset\":\"STS\",\"metric\":\"Spearman's rank correlation coefficient\",\"system\":\"cl-nagoya/sup-simcse-ja-base\",\"value\":\"80.49%\",\"unit\":\"%\",\"is_proposed\":true},{\"dataset\":\"OpenML-CC18\",\"metric\":\"Recall@99\",\"system\":\"SCARF\",\"value\":\"89.5%\",\"unit\":\"%\",\"is_proposed\":true}]},\"evidence\":[{\"path\":\"results[0]\",\"quote\":\"On LitSearch, the best dense retrieval model, GritLM-7B, achieves an author-written average recall@5 of 74.8%.\"},{\"path\":\"results[1].dataset\",\"quote\":\"On STS, cl-nagoya/sup-simcse-ja-base achieves 80.49%\"},{\"path\":\"results[1].value\",\"quote\":\"80.49%\"},{\"path\":\"results[1].metric\",\"quote\":\"80.49% Spearman's rank correlation coefficient.\"},{\"path\":\"results[2]\",\"quote\":\"On OpenML-CC18, SCARF achieves 89.5% Accuracy\"}]}"
			}
		}`))
	}))
	defer srv.Close()

	modelClient, err := llm.NewClient(llm.ClientConfig{Provider: "ollama", BaseURL: srv.URL, Model: "deepseek-v4.1-flash"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := svc.ExtractPaper(ctx, paperID, "", modelClient, ExtractOptions{Force: true}); err != nil {
		t.Fatalf("ExtractPaper: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected whitespace result value to trigger retry (2 calls), got %d", got)
	}

	// Re-read from SQLite via GetExtraction to prove value_in_quote persisted in DB.
	persisted, err := svc.GetExtraction(ctx, paperID, BuiltinPaperCardSchemaID)
	if err != nil {
		t.Fatalf("GetExtraction: %v", err)
	}
	byPath := map[string]Evidence{}
	for _, ev := range persisted.Evidence {
		byPath[ev.Path] = ev
	}

	k0 := persisted.Card.Results[0].K
	if got := byPath[FormatKeyPath("results", k0, "")].Check; got != CheckValueInQuote {
		t.Fatalf("results[0] (soft-hyphen + parenthetical dataset) check = %q, want value_in_quote", got)
	}
	k1 := persisted.Card.Results[1].K
	if got := byPath[FormatKeyPath("results", k1, "value")].Check; got != CheckValueInQuote {
		t.Fatalf("results[1].value (sub-field split evidence) check = %q, want value_in_quote", got)
	}
	k2 := persisted.Card.Results[2].K
	if got := byPath[FormatKeyPath("results", k2, "")].Check; got != CheckQuoteFound {
		t.Fatalf("results[2] (missing metric in quote) check = %q, want quote_found", got)
	}
}

func TestResultMatchesQuote_AdversarialNegativeCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		result map[string]any
		quote  string
		want   bool
	}{
		{
			name:   "unit_mismatch_seconds_vs_milliseconds_in_separate_unit_field",
			result: map[string]any{"dataset": "LongBench", "metric": "Latency", "value": "38.5", "unit": "s"},
			quote:  "On LongBench, Latency is 38.5 ms.",
			want:   false,
		},
		{
			name:   "rate_unit_per_sec_stripped_matches_static_count",
			result: map[string]any{"dataset": "WikiText", "metric": "Throughput", "value": "225 tokens/s", "unit": "tokens/s"},
			quote:  "On WikiText, Throughput prompt length is 225 tokens.",
			want:   false,
		},
		{
			name:   "percent_vs_unitless_decimal_ratio_100x_error",
			result: map[string]any{"dataset": "JaFIn", "metric": "Accuracy", "value": "0.4265%", "unit": "%"},
			quote:  "On JaFIn, our fine-tuned model achieves 0.4265 Accuracy.",
			want:   false,
		},
		{
			name:   "percent_unit_field_matches_absolute_count",
			result: map[string]any{"dataset": "MMLU", "metric": "Solved", "value": "42", "unit": "%"},
			quote:  "On MMLU, Solved problems is 42 out of 500.",
			want:   false,
		},
		{
			name:   "wrong_unit_ms_matches_percentage_in_quote",
			result: map[string]any{"dataset": "CIFAR-10", "metric": "Error", "value": "5.8", "unit": "ms"},
			quote:  "On CIFAR-10, Error is 5.8%.",
			want:   false,
		},
		{
			name:   "numeric_sign_flip_positive_matches_negative",
			result: map[string]any{"dataset": "ImageNet", "metric": "Accuracy", "value": "5.2%", "unit": "%"},
			quote:  "On ImageNet, Accuracy changes by -5.2%.",
			want:   false,
		},
		{
			name:   "explicit_plus_sign_matches_negative_value",
			result: map[string]any{"dataset": "ImageNet", "metric": "Accuracy", "value": "+5.2%", "unit": "%"},
			quote:  "On ImageNet, Accuracy delta is -5.2%.",
			want:   false,
		},
		{
			name:   "prose_negation_does_not_reach",
			result: map[string]any{"dataset": "ImageNet", "metric": "Accuracy", "value": "80.0%", "unit": "%"},
			quote:  "On ImageNet, our model does not reach 80.0% Accuracy.",
			want:   false,
		},
		{
			name:   "leading_dot_decimal_matches_suffix_of_larger_number",
			result: map[string]any{"dataset": "ImageNet", "metric": "Latency", "value": ".5", "unit": "ms"},
			quote:  "On ImageNet, Latency is 12.5 ms.",
			want:   false,
		},
		{
			name:   "scientific_notation_exponent_ignored",
			result: map[string]any{"dataset": "WikiText", "metric": "MSE", "value": "1.5", "unit": ""},
			quote:  "On WikiText, MSE is 1.5e-5.",
			want:   false,
		},
		{
			name:   "metric_recall10_matches_mrr10_via_unbounded_r_at",
			result: map[string]any{"dataset": "MS MARCO", "metric": "Recall@10", "value": "39.4%", "unit": "%"},
			quote:  "On MS MARCO, our model achieves MRR@10 of 39.4%.",
			want:   false,
		},
		{
			name:   "metric_recall10_matches_table10_plus_recall5",
			result: map[string]any{"dataset": "LitSearch", "metric": "Recall@10", "value": "74.8%", "unit": "%"},
			quote:  "In Table 10, on LitSearch, GritLM achieves Recall@5 of 74.8%.",
			want:   false,
		},
		{
			name:   "parenthetical_r_at_100_stripped_matches_recall5",
			result: map[string]any{"dataset": "LitSearch", "metric": "Recall (R@100)", "value": "74.8%", "unit": "%"},
			quote:  "On LitSearch, GritLM achieves Recall@5 of 74.8%.",
			want:   false,
		},
		{
			name:   "hyphenated_dataset_imagenet_a_stopword_stripped_matches_imagenet",
			result: map[string]any{"dataset": "ImageNet-A", "metric": "Accuracy", "value": "76.1%", "unit": "%"},
			quote:  "On ImageNet, ResNet-50 gets 76.1% Accuracy.",
			want:   false,
		},
		{
			name:   "two_thirds_token_threshold_matches_micro_f1_as_macro_f1",
			result: map[string]any{"dataset": "SQuAD", "metric": "Macro F1 Score", "value": "85.2%", "unit": "%"},
			quote:  "On SQuAD, our model achieves a Micro F1 score of 85.2%.",
			want:   false,
		},
		{
			name:   "two_thirds_token_threshold_matches_en_de_as_en_fr",
			result: map[string]any{"dataset": "WMT14 English-French", "metric": "BLEU", "value": "28.4", "unit": ""},
			quote:  "On WMT14 English-German, Transformer achieves 28.4 BLEU.",
			want:   false,
		},
		{
			name:   "percentage_point_unit_distinct_from_percent",
			result: map[string]any{"dataset": "SQuAD", "metric": "F1 gain", "value": "3.2", "unit": "%pt"},
			quote:  "On SQuAD, F1 gain is 3.2%.",
			want:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResultMatchesQuote(tc.result, tc.quote); got != tc.want {
				t.Fatalf("ResultMatchesQuote(%v, %q) = %v, want %v", tc.result, tc.quote, got, tc.want)
			}
		})
	}
}

func TestVerifyEvidence_SoftHyphenAndSubfieldFalseVerificationGuards(t *testing.T) {
	t.Parallel()

	t.Run("letter_only_hyphen_folding_preserves_minus_sign", func(t *testing.T) {
		chunks := []ChunkInput{{
			ID: 1, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text",
			Text: "On ImageNet, ResNet-50 gets -78.4% Accuracy.",
		}}
		k := ComputeStableKey("", "ImageNet", "Accuracy", "ResNet-50")
		data := map[string]any{
			"results": []any{
				map[string]any{"k": k, "dataset": "ImageNet", "metric": "Accuracy", "system": "ResNet-50", "value": "78.4%", "unit": "%"},
			},
		}
		evs := VerifyEvidence(data, []RawEvidence{{
			Path:  FormatKeyPath("results", k, ""),
			Quote: "On ImageNet, ResNet-50 gets 78.4% Accuracy.",
		}}, chunks)
		if len(evs) == 1 && evs[0].Check == CheckValueInQuote {
			t.Fatalf("must not erase minus sign in -78.4%%: %+v", evs[0])
		}
	})

	t.Run("en_dash_range_7_to_8_4_not_collapsed_into_78_4", func(t *testing.T) {
		chunks := []ChunkInput{{
			ID: 1, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text",
			Text: "On CIFAR-10, error rate is 7–8.4%.",
		}}
		k := ComputeStableKey("", "CIFAR-10", "error rate", "Ours")
		data := map[string]any{
			"results": []any{
				map[string]any{"k": k, "dataset": "CIFAR-10", "metric": "error rate", "system": "Ours", "value": "78.4%", "unit": "%"},
			},
		}
		evs := VerifyEvidence(data, []RawEvidence{{
			Path:  FormatKeyPath("results", k, ""),
			Quote: "On CIFAR-10, error rate is 78.4%.",
		}}, chunks)
		if len(evs) == 1 && evs[0].Check == CheckValueInQuote {
			t.Fatalf("must not collapse 7–8.4%% into 78.4%%: %+v", evs[0])
		}
	})

	t.Run("subfield_combination_rejects_distant_pages", func(t *testing.T) {
		p1, p3, p7 := 0, 2, 6
		chunks := []ChunkInput{
			{ID: 1, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text", PageStart: &p1, Text: "We introduce SCARF and mention ImageNet in related work."},
			{ID: 2, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text", PageStart: &p3, Text: "We report Accuracy on tabular benchmarks."},
			{ID: 3, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text", PageStart: &p7, Text: "On OpenML-CC18, SCARF achieves 89.5%."},
		}
		k := ComputeStableKey("", "ImageNet", "Accuracy", "SCARF")
		data := map[string]any{
			"results": []any{
				map[string]any{"k": k, "dataset": "ImageNet", "metric": "Accuracy", "system": "SCARF", "value": "89.5%", "unit": "%"},
			},
		}
		evs := VerifyEvidence(data, []RawEvidence{
			{Path: FormatKeyPath("results", k, "dataset"), Quote: "We introduce SCARF and mention ImageNet in related work."},
			{Path: FormatKeyPath("results", k, "metric"), Quote: "We report Accuracy on tabular benchmarks."},
			{Path: FormatKeyPath("results", k, "value"), Quote: "On OpenML-CC18, SCARF achieves 89.5%."},
		}, chunks)
		for _, ev := range evs {
			if ev.Check == CheckValueInQuote {
				t.Fatalf("must not stitch distant pages 1, 3, 7 into value_in_quote: %+v", ev)
			}
		}
	})

	t.Run("subfield_combination_never_promotes_dataset_when_value_is_no_quote", func(t *testing.T) {
		chunks := []ChunkInput{
			{ID: 1, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text", Text: "We evaluate on CIFAR-100 across 100 classes."},
			{ID: 2, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text", Text: "Table 1 reports Top-1 Accuracy for all models."},
		}
		k := ComputeStableKey("", "CIFAR-100", "Top-1 Accuracy", "Ours")
		data := map[string]any{
			"results": []any{
				map[string]any{"k": k, "dataset": "CIFAR-100", "metric": "Top-1 Accuracy", "system": "Ours", "value": "100"},
			},
		}
		evs := VerifyEvidence(data, []RawEvidence{
			{Path: FormatKeyPath("results", k, "value"), Quote: "Ours achieves 100 Top-1 Accuracy"},
			{Path: FormatKeyPath("results", k, "dataset"), Quote: "We evaluate on CIFAR-100 across 100 classes."},
			{Path: FormatKeyPath("results", k, "metric"), Quote: "Table 1 reports Top-1 Accuracy for all models."},
		}, chunks)
		for _, ev := range evs {
			if ev.Check == CheckValueInQuote {
				t.Fatalf("must not promote %s when .value is no_quote: %+v", ev.Path, ev)
			}
		}
	})

	t.Run("subfield_combination_does_not_borrow_percent_across_quotes", func(t *testing.T) {
		chunks := []ChunkInput{
			{ID: 1, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text", Text: "The total sample count is 78.4 thousand."},
			{ID: 2, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text", Text: "Accuracy (%) on ImageNet is shown in Table 2."},
		}
		k := ComputeStableKey("", "ImageNet", "Accuracy", "Ours")
		data := map[string]any{
			"results": []any{
				map[string]any{"k": k, "dataset": "ImageNet", "metric": "Accuracy", "system": "Ours", "value": "78.4%", "unit": "%"},
			},
		}
		evs := VerifyEvidence(data, []RawEvidence{
			{Path: FormatKeyPath("results", k, "value"), Quote: "The total sample count is 78.4 thousand."},
			{Path: FormatKeyPath("results", k, "metric"), Quote: "Accuracy (%) on ImageNet is shown in Table 2."},
		}, chunks)
		for _, ev := range evs {
			if ev.Check == CheckValueInQuote {
				t.Fatalf("must not let '78.4 thousand' borrow (%%) from another quote: %+v", ev)
			}
		}
	})

	t.Run("edge_inputs_no_panic", func(t *testing.T) {
		huge := strings.Repeat("中文日本語テスト transformer accuracy 99.1% ", 20_000)
		malformed := "bad\xff\xfeutf8 On C-EVAL, 准确率 is 68.7%."
		for _, q := range []string{"", "   ", huge, malformed} {
			_ = ResultMatchesQuote(nil, q)
			_ = ResultMatchesQuote(map[string]any{}, q)
			_ = ResultMatchesQuote(map[string]any{"dataset": "C-EVAL", "metric": "准确率", "value": "68.7%", "unit": "%"}, q)
		}
	})
}

func TestRealPipelineTableRowsPunctuationRetryOrphansAndSchemaUpgrade(t *testing.T) {
	t.Parallel()
	db, svc := openTestService(t)
	paperID, attID, _ := seedTestPaperWithChunks(t, db, false)
	ctx := t.Context()

	// Verify EnsureBuiltinSchemas upgrades existing v1 DBs when schema/instructions change.
	if _, err := db.Writer().ExecContext(ctx, `UPDATE extraction_schemas SET instructions = 'OLD_V1_INSTRUCTIONS' WHERE id = ?`, BuiltinPaperCardSchemaID); err != nil {
		t.Fatal(err)
	}
	if err := EnsureBuiltinSchemas(ctx, db.Writer()); err != nil {
		t.Fatal(err)
	}
	sch, err := GetSchema(ctx, db.Reader(), BuiltinPaperCardSchemaID)
	if err != nil {
		t.Fatal(err)
	}
	if sch.Instructions == "OLD_V1_INSTRUCTIONS" {
		t.Fatalf("EnsureBuiltinSchemas failed to upgrade existing v1 instructions")
	}

	litSearchTableChunk := "Table 2: Retrieval results on LitSearch (%).\nModel Broad R@20 Avg. Specific R@5\nBM25 39.9 50.0\nGritLM-7B 69.7 67.7 77.9 74.3 82.5 89.1 70.8 74.8"
	simCSEChunk := "the average performance on three datasets: JSICK (test), JSTS (train), and JSTS (val). Values in the table represent the Spearman’s rank correlation coefficient multiplied by 100. cl-nagoya/sup-simcse-ja-large 81.91"
	upsertTestPaperDoc(t, db, paperID, attID, "a1b2c3d4e5f60123456789abcdef0123456789abcdef0123456789abcdef0123", "builtin", "2.0.1", []docjson.Block{
		{ID: "h1", Type: docjson.BlockHeading, Level: 1, SectionPath: []string{"4 Experiments"}, Text: "4 Experiments", Spans: []docjson.Span{docjson.PageSpan(5)}},
		{ID: "t1", Type: docjson.BlockTable, SectionPath: []string{"4 Experiments"}, Text: litSearchTableChunk, Markdown: litSearchTableChunk, Spans: []docjson.Span{docjson.PageSpan(5)}},
		{ID: "p1", Type: docjson.BlockParagraph, SectionPath: []string{"4 Experiments"}, Text: simCSEChunk, Spans: []docjson.Span{docjson.PageSpan(5)}},
	})

	// Attempt 1 returns "،81.91" (leading Arabic comma glitch observed in live v2 run) -> must trigger retry.
	// Attempt 2 returns clean "81.91", full table-plus-header quote (reaches value_in_quote),
	// bare headerless table row & disjoint sub-fields (both stay quote_found), and orphan results[9] (dropped).
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		content := `{
			"data": {
				"tldr": "Real PDF table extraction.",
				"paper_type": "benchmark",
				"results": [
					{"task": "retrieval", "dataset": "LitSearch", "metric": "Avg. Specific R@5", "system": "GritLM-7B", "value": "74.8", "unit": "%", "is_proposed": false},
					{"task": "retrieval", "dataset": "LitSearch", "metric": "Broad R@20", "system": "BM25", "value": "50.0", "unit": "%", "is_proposed": false},
					{"task": "STS", "dataset": "JSICK", "metric": "Spearman's rank correlation coefficient", "system": "cl-nagoya/sup-simcse-ja-large", "value": "،81.91", "unit": "×100", "is_proposed": true}
				]
			},
			"evidence": []
		}`
		if n >= 2 {
			content = `{
				"data": {
					"tldr": "Real PDF table extraction.",
					"paper_type": "benchmark",
					"results": [
						{"task": "retrieval", "dataset": "LitSearch", "metric": "Avg. Specific R@5", "system": "GritLM-7B", "value": "74.8", "unit": "%", "is_proposed": false},
						{"task": "retrieval", "dataset": "LitSearch", "metric": "Broad R@20", "system": "BM25", "value": "50.0", "unit": "%", "is_proposed": false},
						{"task": "STS", "dataset": "JSICK", "metric": "Spearman's rank correlation coefficient", "system": "cl-nagoya/sup-simcse-ja-large", "value": "81.91", "unit": "×100", "is_proposed": true}
					]
				},
				"evidence": [
					{"path": "results[0]", "quote": "Table 2: Retrieval results on LitSearch (%).\nModel Broad R@20 Avg. Specific R@5\nBM25 39.9 50.0\nGritLM-7B 69.7 67.7 77.9 74.3 82.5 89.1 70.8 74.8"},
					{"path": "results[1]", "quote": "BM25 39.9 50.0"},
					{"path": "results[2].system", "quote": "cl-nagoya/sup-simcse-ja-large"},
					{"path": "results[2].value", "quote": "81.91"},
					{"path": "results[2].metric", "quote": "Values in the table represent the Spearman’s rank correlation coefficient multiplied by 100."},
					{"path": "results[2].dataset", "quote": "the average performance on three datasets: JSICK (test), JSTS (train), and JSTS (val)."},
					{"path": "results[9]", "quote": "BM25 39.9 50.0"}
				]
			}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "deepseek-v4.1-flash",
			"message": map[string]string{"role": "assistant", "content": content},
		})
	}))
	defer srv.Close()

	client, err := llm.NewClient(llm.ClientConfig{Provider: "ollama", BaseURL: srv.URL, Model: "deepseek-v4.1-flash"})
	if err != nil {
		t.Fatal(err)
	}
	view, err := svc.ExtractPaper(ctx, paperID, BuiltinPaperCardSchemaID, client, ExtractOptions{Force: true})
	if err != nil {
		t.Fatalf("ExtractPaper: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected leading '،81.91' glitch to trigger schema retry (2 calls), got %d", calls.Load())
	}

	evByPath := map[string]Evidence{}
	for _, ev := range view.Evidence {
		evByPath[ev.Path] = ev
		if ev.Path == "results[9]" {
			t.Fatalf("orphan out-of-range evidence results[9] must be dropped, got %+v", view.Evidence)
		}
	}
	if got := evByPath[FormatKeyPath("results", view.Card.Results[0].K, "")].Check; got != CheckValueInQuote {
		t.Fatalf("table+header quote should verify as value_in_quote, got %q", got)
	}
	if got := evByPath[FormatKeyPath("results", view.Card.Results[1].K, "")].Check; got != CheckQuoteFound {
		t.Fatalf("bare headerless table row must stay quote_found (no header borrowing), got %q", got)
	}
	if got := evByPath[FormatKeyPath("results", view.Card.Results[2].K, "value")].Check; got != CheckQuoteFound {
		t.Fatalf("disjoint sub-field quotes must stay quote_found (no stitching), got %q", got)
	}
}

func TestConservativeVerifier_AllAdversarialAndPositives(t *testing.T) {
	t.Parallel()

	t.Run("adversarial_result_matches_quote_must_not_verify", func(t *testing.T) {
		cases := []struct {
			name   string
			result map[string]any
			quote  string
		}{
			{
				name:   "unit_mismatch_borrowed_from_unrelated_number_in_quote",
				result: map[string]any{"dataset": "Bench", "metric": "Batch size", "value": "64", "unit": "GB"},
				quote:  "On Bench using an 80 GB GPU, Batch size is 64.",
			},
			{
				name:   "unit_mismatch_value_string_unit_contradicts_unit_field",
				result: map[string]any{"dataset": "LongBench", "metric": "Latency", "value": "38.5 s", "unit": "ms"},
				quote:  "On LongBench, Latency is 38.5 s.",
			},
			{
				name:   "pct_vs_ratio_100x_with_unrelated_percent_in_dataset_qualifier",
				result: map[string]any{"dataset": "OpenML-CC18 (100% labeled)", "metric": "Accuracy", "value": "0.895%", "unit": "%"},
				quote:  "On OpenML-CC18 (100% labeled), SCARF achieves 0.895 Accuracy.",
			},
			{
				name:   "pct_vs_ratio_100x_unitless_decimal_ratio_matches_percent_in_quote",
				result: map[string]any{"dataset": "JaFIn", "metric": "Accuracy", "value": "0.4265", "unit": ""},
				quote:  "On JaFIn, Accuracy delta is 0.4265%.",
			},
			{
				name:   "negative_value_matches_hyphenated_benchmark_or_model_number",
				result: map[string]any{"dataset": "CIFAR-10", "metric": "Accuracy", "system": "ResNet-50", "value": "-50", "unit": ""},
				quote:  "On CIFAR-10, ResNet-50 achieves 92.4% Accuracy.",
			},
			{
				name:   "prose_negation_comma_not",
				result: map[string]any{"dataset": "ImageNet", "metric": "Accuracy", "value": "80.0%", "unit": "%"},
				quote:  "On ImageNet, Accuracy is 72.0%, not 80.0%.",
			},
			{
				name:   "prose_negation_rather_than",
				result: map[string]any{"dataset": "ImageNet", "metric": "Accuracy", "value": "80.0%", "unit": "%"},
				quote:  "On ImageNet, Accuracy is rather than 80.0%, reaching 72.0%.",
			},
			{
				name:   "prose_negation_instead_of",
				result: map[string]any{"dataset": "ImageNet", "metric": "Accuracy", "value": "80.0%", "unit": "%"},
				quote:  "On ImageNet, Accuracy improves to 72.0%, instead of 80.0%.",
			},
			{
				name:   "prose_negation_without",
				result: map[string]any{"dataset": "ImageNet", "metric": "Accuracy", "value": "80.0%", "unit": "%"},
				quote:  "On ImageNet, Accuracy reaches 72.0%, without 80.0% accuracy.",
			},
			{
				name:   "prose_negation_unlike",
				result: map[string]any{"dataset": "ImageNet", "metric": "Accuracy", "value": "80.0%", "unit": "%"},
				quote:  "On ImageNet, Accuracy is 72.0%, unlike 80.0% reported earlier.",
			},
			{
				name:   "prose_negation_compared_to_baseline",
				result: map[string]any{"dataset": "ImageNet", "metric": "Accuracy", "value": "80.0%", "unit": "%"},
				quote:  "On ImageNet, Accuracy is 72.0%, compared to baseline 80.0%.",
			},
			{
				name:   "sci_notation_unicode_times_10_exponent",
				result: map[string]any{"dataset": "WikiText", "metric": "MSE", "value": "1.5", "unit": ""},
				quote:  "On WikiText, MSE is 1.5 × 10^-5.",
			},
			{
				name:   "sci_notation_ascii_x_10_exponent",
				result: map[string]any{"dataset": "WikiText", "metric": "MSE", "value": "1.5", "unit": ""},
				quote:  "On WikiText, MSE is 1.5 x 10^-5.",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if ResultMatchesQuote(tc.result, tc.quote) {
					t.Fatalf("ResultMatchesQuote falsely verified %s: result=%v quote=%q", tc.name, tc.result, tc.quote)
				}
			})
		}
	})

	t.Run("adversarial_verify_evidence_must_not_verify", func(t *testing.T) {
		t.Run("linebreak_hyphen_erases_minus_or_range_across_pdf_linewrap", func(t *testing.T) {
			chunks := []ChunkInput{{
				ID: 1, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text",
				Text: "On ImageNet, ResNet-50 gets -\n78.4% Accuracy, and CIFAR-10 error rate is 7-\n8.4%.",
			}}
			k1 := ComputeStableKey("", "ImageNet", "Accuracy", "ResNet-50")
			k2 := ComputeStableKey("", "CIFAR-10", "error rate", "Ours")
			data := map[string]any{
				"results": []any{
					map[string]any{"k": k1, "dataset": "ImageNet", "metric": "Accuracy", "system": "ResNet-50", "value": "78.4%", "unit": "%"},
					map[string]any{"k": k2, "dataset": "CIFAR-10", "metric": "error rate", "system": "Ours", "value": "78.4%", "unit": "%"},
				},
			}
			evs := VerifyEvidence(data, []RawEvidence{
				{Path: FormatKeyPath("results", k1, ""), Quote: "On ImageNet, ResNet-50 gets 78.4% Accuracy"},
				{Path: FormatKeyPath("results", k2, ""), Quote: "CIFAR-10 error rate is 78.4%."},
			}, chunks)
			for _, ev := range evs {
				if ev.Check == CheckValueInQuote {
					t.Fatalf("hyphenNewlineRE stripped non-letter '-\\n': %+v", ev)
				}
			}
		})

		t.Run("prior_prose_paragraph_not_borrowed_as_table_header", func(t *testing.T) {
			chunks := []ChunkInput{{
				ID: 1, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text",
				Text: "Unlike prior work on ImageNet where models report Top-1 Accuracy (%) above 90%, we study tabular benchmarks.\n\nOn OpenML-CC18, SCARF achieves 89.5.",
			}}
			k := ComputeStableKey("", "ImageNet", "Top-1 Accuracy", "SCARF")
			data := map[string]any{
				"results": []any{
					map[string]any{"k": k, "dataset": "ImageNet", "metric": "Top-1 Accuracy", "system": "SCARF", "value": "89.5%", "unit": "%"},
				},
			}
			evs := VerifyEvidence(data, []RawEvidence{{
				Path:  FormatKeyPath("results", k, ""),
				Quote: "On OpenML-CC18, SCARF achieves 89.5.",
			}}, chunks)
			if len(evs) == 1 && evs[0].Check == CheckValueInQuote {
				t.Fatalf("borrowed preceding prose paragraph: %+v", evs[0])
			}
		})

		t.Run("subfield_combination_rejects_adjacent_chunks_across_sections", func(t *testing.T) {
			p2, p6 := 1, 5
			chunks := []ChunkInput{
				{ID: 1, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text", SectionPath: "2 Related Work", PageStart: &p2, Text: "Prior vision baselines evaluate Top-1 Accuracy on ImageNet."},
				{ID: 2, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text", SectionPath: "4 Experiments", PageStart: &p6, Text: "On OpenML-CC18, SCARF achieves 89.5%."},
			}
			k := ComputeStableKey("", "ImageNet", "Top-1 Accuracy", "SCARF")
			data := map[string]any{
				"results": []any{
					map[string]any{"k": k, "dataset": "ImageNet", "metric": "Top-1 Accuracy", "system": "SCARF", "value": "89.5%", "unit": "%"},
				},
			}
			evs := VerifyEvidence(data, []RawEvidence{
				{Path: FormatKeyPath("results", k, "dataset"), Quote: "Prior vision baselines evaluate Top-1 Accuracy on ImageNet."},
				{Path: FormatKeyPath("results", k, "metric"), Quote: "Prior vision baselines evaluate Top-1 Accuracy on ImageNet."},
				{Path: FormatKeyPath("results", k, "value"), Quote: "On OpenML-CC18, SCARF achieves 89.5%."},
			}, chunks)
			for _, ev := range evs {
				if ev.Check == CheckValueInQuote {
					t.Fatalf("stitched adjacent chunks across sections: %+v", ev)
				}
			}
		})

		t.Run("subfield_combination_rejects_no_quote_on_dataset", func(t *testing.T) {
			chunks := []ChunkInput{{
				ID: 1, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text",
				Text: "Unlike ImageNet studies, we focus on tabular learning.\n\nTable 1 reports Accuracy (%): SCARF 89.5%.",
			}}
			k := ComputeStableKey("", "ImageNet", "Accuracy", "SCARF")
			data := map[string]any{
				"results": []any{
					map[string]any{"k": k, "dataset": "ImageNet", "metric": "Accuracy", "system": "SCARF", "value": "89.5%", "unit": "%"},
				},
			}
			evs := VerifyEvidence(data, []RawEvidence{
				{Path: FormatKeyPath("results", k, "dataset"), Quote: "FABRICATED QUOTE NOT IN PAPER"},
				{Path: FormatKeyPath("results", k, "metric"), Quote: "Table 1 reports Accuracy (%): SCARF 89.5%."},
				{Path: FormatKeyPath("results", k, "value"), Quote: "SCARF 89.5%"},
			}, chunks)
			for _, ev := range evs {
				if ev.Check == CheckValueInQuote {
					t.Fatalf("promoted .value despite no_quote .dataset: %+v", ev)
				}
			}
		})

		t.Run("subfield_combination_rejects_disjoint_offsets_in_same_chunk", func(t *testing.T) {
			chunks := []ChunkInput{{
				ID: 1, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text",
				Text: "Prior baselines evaluate Top-1 Accuracy on ImageNet. Meanwhile, on Covertype SCARF achieves 89.5%.",
			}}
			k := ComputeStableKey("", "ImageNet", "Top-1 Accuracy", "SCARF")
			data := map[string]any{
				"results": []any{
					map[string]any{"k": k, "dataset": "ImageNet", "metric": "Top-1 Accuracy", "system": "SCARF", "value": "89.5%", "unit": "%"},
				},
			}
			evs := VerifyEvidence(data, []RawEvidence{
				{Path: FormatKeyPath("results", k, "dataset"), Quote: "on ImageNet"},
				{Path: FormatKeyPath("results", k, "metric"), Quote: "Top-1 Accuracy"},
				{Path: FormatKeyPath("results", k, "value"), Quote: "89.5%"},
			}, chunks)
			for _, ev := range evs {
				if ev.Check == CheckValueInQuote {
					t.Fatalf("stitched disjoint sentences within same chunk: %+v", ev)
				}
			}
		})

		t.Run("bare_table_row_without_header_stays_quote_found", func(t *testing.T) {
			realNougatChunk := "Nougat Blecher et al. Method Modality Edit distance BLEU METEOR Precision Recall F1 PDF All 0.255 65.8 82.1 77.1 81.4 79.2 Table 1: Results on arXiv test set."
			chunks := []ChunkInput{{
				ID: 19, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text",
				Text: realNougatChunk,
			}}
			k := "3e51da598bf6"
			data := map[string]any{
				"results": []any{
					map[string]any{"k": k, "task": "OCR", "dataset": "arXiv", "metric": "Edit distance", "system": "PDF", "value": "0.255", "is_proposed": false},
				},
			}
			evs := VerifyEvidence(data, []RawEvidence{{
				Path:  FormatKeyPath("results", k, ""),
				Quote: "PDF All 0.255 65.8 82.1 77.1 81.4 79.2",
			}}, chunks)
			if len(evs) != 1 || evs[0].Check != CheckQuoteFound {
				t.Fatalf("bare table row without metric/dataset in quote must stay quote_found, got %+v", evs)
			}
		})
	})

	t.Run("genuine_positives_verify", func(t *testing.T) {
		chunks := []ChunkInput{{
			ID: 1, AttachmentID: "att-1", AttachmentSHA256: "sha1", Kind: "text",
			Text: "Nougat Method Modality Edit distance BLEU PDF All 0.255 65.8 Table 1: Results on arXiv test set.\n" +
				"On OpenML-CC18, SCARF achieves ８９．５％ Accuracy over 10,000 samples via self-\nsupervised tuning.",
		}}
		kTable := ComputeStableKey("OCR", "arXiv", "Edit distance", "PDF")
		kNFKC := ComputeStableKey("", "OpenML-CC18", "Accuracy", "SCARF")
		kNeg := ComputeStableKey("", "CIFAR-10", "Delta", "Ours")
		data := map[string]any{
			"results": []any{
				map[string]any{"k": kTable, "dataset": "arXiv", "metric": "Edit distance", "system": "PDF", "value": "0.255"},
				map[string]any{"k": kNFKC, "dataset": "OpenML-CC18", "metric": "Accuracy", "system": "SCARF", "value": "89.5%", "unit": "%"},
				map[string]any{"k": kNeg, "dataset": "CIFAR-10", "metric": "Delta", "system": "Ours", "value": "-1.5e-5"},
			},
		}
		if !ResultMatchesQuote(map[string]any{"dataset": "CIFAR-10", "metric": "Delta", "value": "-1.5e-5"}, "On CIFAR-10, Delta is -1.5e-5.") {
			t.Fatal("genuine negative sci-notation result failed ResultMatchesQuote")
		}
		evs := VerifyEvidence(data, []RawEvidence{
			{
				Path:  FormatKeyPath("results", kTable, ""),
				Quote: "Edit distance BLEU PDF All 0.255 65.8 Table 1: Results on arXiv test set.",
			},
			{
				Path:  FormatKeyPath("results", kNFKC, ""),
				Quote: "On OpenML-CC18, SCARF achieves 89.5% Accuracy over 10,000 samples via self-supervised tuning.",
			},
		}, chunks)
		for _, ev := range evs {
			if ev.Path != FormatKeyPath("results", kNeg, "") && ev.Check != CheckValueInQuote {
				t.Fatalf("genuine positive %s got %q, want value_in_quote", ev.Path, ev.Check)
			}
		}
	})
}

func TestOpenCodeGoStrictNullsMultiSegmentAndSchemaRetry(t *testing.T) {
	t.Parallel()
	db, svc := openTestService(t)
	ctx := context.Background()

	// Part 1: Strict-mode schema retry must strip optional nulls and fences from RawText
	// so retry feedback reports only the real violation (no false-positive "got null" errors).
	paperRetryID := "paper-ocg-retry"
	if _, err := db.Writer().ExecContext(ctx, `
		INSERT INTO papers (id, seq, title, abstract, type, private, added_at, updated_at)
		VALUES (?, 10, 'MicroSDF', 'MicroSDF reconstructs reflective and diffuse surfaces with 94.2% PSNR on DTU.', 'article', 0, 1700000000000, 1700000000000)
	`, paperRetryID); err != nil {
		t.Fatalf("insert retry paper: %v", err)
	}

	var retryBodies []string
	var retryCalls atomic.Int32
	retrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		retryBodies = append(retryBodies, string(rawBody))
		w.Header().Set("Content-Type", "application/json")
		if retryCalls.Add(1) == 1 {
			// Fenced strict-mode payload with valid optional nulls and a single invalid enum.
			content := "```json\n" + `{
				"data": {
					"tldr": "MicroSDF models mixed-reflectance surfaces.",
					"paper_type": "INVALID_TYPE",
					"research_problem": null,
					"contributions": null,
					"methods": [{"k": null, "name": "MicroSDF", "description": null}],
					"datasets": null,
					"results": null,
					"limitations": null,
					"future_work": null,
					"code_url": null,
					"keywords": null
				},
				"evidence": [{"path": "tldr", "quote": "MicroSDF reconstructs reflective and diffuse surfaces"}]
			}` + "\n```"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "chatcmpl-1",
				"object":  "chat.completion",
				"model":   "deepseek-v4.1-flash",
				"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": content}}},
			})
			return
		}
		content := `{
			"data": {
				"tldr": "MicroSDF models mixed-reflectance surfaces.",
				"paper_type": "method",
				"research_problem": "Accurate 3D reconstruction of mixed reflective and diffuse surfaces.",
				"contributions": [{"k": null, "text": "Combines microfacet theory with neural SDFs."}],
				"methods": [{"k": null, "name": "MicroSDF", "description": "Hybrid microfacet neural SDF."}],
				"datasets": [{"k": null, "name": "DTU", "role": "eval"}],
				"results": [{"k": null, "task": null, "dataset": "DTU", "metric": "PSNR", "system": "MicroSDF", "value": "94.2%", "unit": null, "is_proposed": true}],
				"limitations": [{"k": null, "text": "Requires dense multi-view images."}],
				"future_work": [{"k": null, "text": "Extend to dynamic scenes."}],
				"code_url": "https://example.com/microsdf",
				"keywords": ["neural SDF", "microfacet"]
			},
			"evidence": [
				{"path": "tldr", "quote": "MicroSDF reconstructs reflective and diffuse surfaces"},
				{"path": "results[0]", "quote": "MicroSDF reconstructs reflective and diffuse surfaces with 94.2% PSNR on DTU."}
			]
		}`
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-2",
			"object":  "chat.completion",
			"model":   "deepseek-v4.1-flash",
			"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": content}}},
		})
	}))
	defer retrySrv.Close()

	retryClient, err := llm.NewClient(llm.ClientConfig{
		Provider:  "openai-compatible",
		Preset:    "opencodego",
		BaseURL:   retrySrv.URL + "/v1",
		Model:     "deepseek-v4.1-flash",
		SecretRef: "opencodego",
		Secrets:   llm.SecretFunc(func(context.Context, string) (string, error) { return "ocg-test", nil }),
		Retry:     llm.RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("NewClient(opencodego retry): %v", err)
	}
	retryView, err := svc.ExtractPaper(ctx, paperRetryID, BuiltinPaperCardSchemaID, retryClient, ExtractOptions{})
	if err != nil {
		t.Fatalf("ExtractPaper(opencodego retry): %v", err)
	}
	if retryCalls.Load() != 2 || len(retryBodies) != 2 {
		t.Fatalf("expected 2 OpenCode Go calls, got %d", retryCalls.Load())
	}
	if strings.Contains(retryBodies[1], "got null") {
		t.Fatalf("retry feedback leaked false-positive strict-mode null errors: %s", retryBodies[1])
	}
	if strings.Contains(retryBodies[1], "```json") {
		t.Fatalf("retry assistant turn retained markdown code fences: %s", retryBodies[1])
	}
	if retryView.Card == nil || retryView.Card.PaperType != "method" || retryView.Card.ResearchProblem == "" {
		t.Fatalf("expected populated retry card, got %+v", retryView.Card)
	}

	// Part 2: Multi-segment OpenCode Go strict-mode response populates every PaperCard section.
	paperMultiID := "paper-ocg-multi"
	attMultiID := "att-ocg-multi"
	if _, err := db.Writer().ExecContext(ctx, `
		INSERT INTO papers (id, seq, title, abstract, type, private, added_at, updated_at)
		VALUES (?, 11, 'MicroSDF Multi', 'MicroSDF reconstructs reflective and non-reflective surfaces cleanly.', 'article', 0, 1700000000000, 1700000000000)
	`, paperMultiID); err != nil {
		t.Fatalf("insert multi paper: %v", err)
	}
	if _, err := db.Writer().ExecContext(ctx, `
		INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
		VALUES (?, ?, 'main', 'managed', 'multi.pdf', 'application/pdf', 'sha-multi', 100, 1700000000000, 'ok', 1700000000000)
	`, attMultiID, paperMultiID); err != nil {
		t.Fatalf("insert multi attachment: %v", err)
	}
	upsertTestPaperDoc(t, db, paperMultiID, attMultiID, "sha-multi", "builtin", "2.0.0", []docjson.Block{
		{ID: "p1", Type: docjson.BlockParagraph, SectionPath: []string{"Method"}, Text: "MicroSDF uses a microfacet-guided geometry model and dual-branch color blending for high-fidelity neural surface reconstruction across specular and diffuse scenes.", Spans: []docjson.Span{docjson.PageSpan(0)}},
		{ID: "p2", Type: docjson.BlockParagraph, SectionPath: []string{"Experiments"}, Text: "On DTU, MicroSDF achieves 31.4 dB PSNR despite slow per-scene optimization across diverse benchmark lighting conditions and camera viewpoints. Code: https://example.com/microsdf", Spans: []docjson.Span{docjson.PageSpan(1)}},
	})

	var segCalls atomic.Int32
	multiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var content string
		switch segCalls.Add(1) {
		case 1:
			content = `{
				"data": {
					"tldr": "MicroSDF reconstructs mixed-reflectance 3D scenes.",
					"paper_type": "method",
					"research_problem": null,
					"contributions": null,
					"methods": null,
					"datasets": null,
					"results": null,
					"limitations": null,
					"future_work": null,
					"code_url": null,
					"keywords": null
				},
				"evidence": [{"path": "tldr", "quote": "MicroSDF reconstructs reflective and non-reflective surfaces cleanly."}]
			}`
		case 2:
			content = `{
				"data": {
					"tldr": null,
					"paper_type": null,
					"research_problem": "Handling coexisting reflective and non-reflective surfaces in 3D reconstruction.",
					"contributions": [{"k": null, "text": "Proposes microfacet-guided SDF geometry modeling."}],
					"methods": [{"k": null, "name": "MicroSDF", "description": "Dual-branch microfacet neural SDF."}],
					"datasets": null,
					"results": null,
					"limitations": null,
					"future_work": null,
					"code_url": null,
					"keywords": null
				},
				"evidence": [{"path": "methods[0]", "quote": "MicroSDF uses a microfacet-guided geometry model and dual-branch color blending."}]
			}`
		default:
			content = `{
				"data": {
					"tldr": null,
					"paper_type": null,
					"research_problem": null,
					"contributions": null,
					"methods": null,
					"datasets": [{"k": null, "name": "DTU", "role": null}],
					"results": [{"k": null, "task": null, "dataset": "DTU", "metric": "PSNR", "system": "MicroSDF", "value": "31.4", "unit": "dB", "is_proposed": true}],
					"limitations": [{"k": null, "text": "Slow per-scene optimization."}],
					"future_work": [{"k": null, "text": "Accelerate training with hash grids."}],
					"code_url": "https://example.com/microsdf",
					"keywords": ["Microfacet Theory", "Neural SDF"]
				},
				"evidence": [{"path": "results[0]", "quote": "On DTU, MicroSDF achieves 31.4 dB PSNR despite slow per-scene optimization."}]
			}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-seg",
			"object":  "chat.completion",
			"model":   "deepseek-v4.1-flash",
			"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": content}}},
		})
	}))
	defer multiSrv.Close()

	multiClient, err := llm.NewClient(llm.ClientConfig{
		Provider:  "openai-compatible",
		Preset:    "opencodego",
		BaseURL:   multiSrv.URL + "/v1",
		Model:     "deepseek-v4.1-flash",
		SecretRef: "opencodego",
		Secrets:   llm.SecretFunc(func(context.Context, string) (string, error) { return "ocg-test", nil }),
		Retry:     llm.RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("NewClient(opencodego multi): %v", err)
	}
	multiView, err := svc.ExtractPaper(ctx, paperMultiID, BuiltinPaperCardSchemaID, multiClient, ExtractOptions{MaxInputTokens: 30})
	if err != nil {
		t.Fatalf("ExtractPaper(opencodego multi): %v", err)
	}
	if segCalls.Load() != 3 {
		t.Fatalf("expected 3 segment calls, got %d", segCalls.Load())
	}
	c := multiView.Card
	if c == nil || c.TLDR == "" || c.PaperType != "method" || c.ResearchProblem == "" ||
		len(c.Contributions) != 1 || len(c.Methods) != 1 || len(c.Datasets) != 1 ||
		len(c.Results) != 1 || len(c.Limitations) != 1 || len(c.FutureWork) != 1 ||
		c.CodeURL == "" || len(c.Keywords) != 2 {
		t.Fatalf("expected all PaperCard sections populated across multi-segment strict response, got %+v", c)
	}
}

func TestLoadPaperInputs_TitleAbstractFallbackWhenNoPaperDocs(t *testing.T) {
	t.Parallel()
	db, svc := openTestService(t)
	ctx := context.Background()
	now := int64(1700000000000)

	// Paper A: no paper_docs and empty abstract (bare title only) -> stays empty (ErrNoFulltext / SkippedNoChunks).
	const paperTitleOnly = "01950000-0000-7000-8000-00000000e101"
	if _, err := db.Writer().ExecContext(ctx, `
		INSERT INTO papers (id, seq, status, type, title, abstract, private, added_at, updated_at)
		VALUES (?, 101, 'ok', 'conference', 'Bitwise Speech Codec with Residual Refinement', '', 0, ?, ?)
	`, paperTitleOnly, now, now); err != nil {
		t.Fatalf("insert title-only paper: %v", err)
	}
	chunks, _, _, err := svc.loadPaperInputs(ctx, paperTitleOnly)
	if err != nil {
		t.Fatalf("loadPaperInputs title-only: %v", err)
	}
	if len(chunks) != 0 {
		t.Fatalf("expected 0 chunks for unparsed paper with empty abstract (SkippedNoChunks contract), got %+v", chunks)
	}

	// Paper B: no paper_docs, has both title and abstract -> both must be provided to extraction.
	const paperTitleAbs = "01950000-0000-7000-8000-00000000e102"
	if _, err := db.Writer().ExecContext(ctx, `
		INSERT INTO papers (id, seq, status, type, title, abstract, private, added_at, updated_at)
		VALUES (?, 102, 'ok', 'conference', 'Unified Spacetime Generation', 'We unify spatial and temporal autoregressive modeling.', 0, ?, ?)
	`, paperTitleAbs, now, now); err != nil {
		t.Fatalf("insert title+abstract paper: %v", err)
	}
	chunks2, _, _, err := svc.loadPaperInputs(ctx, paperTitleAbs)
	if err != nil {
		t.Fatalf("loadPaperInputs title+abstract: %v", err)
	}
	joined := ""
	for _, ch := range chunks2 {
		joined += ch.Text + "\n"
	}
	if !strings.Contains(joined, "Unified Spacetime Generation") || !strings.Contains(joined, "spatial and temporal") {
		t.Fatalf("expected both title and abstract in fallback chunks when no paper_docs, got %+v", chunks2)
	}
}

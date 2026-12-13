package extract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/model"
)

// TestSpec10_7_PersistenceAcrossReparseReextractRebuildAndExport implements the
// persistence acceptance test from spec.md §10.7:
// edit result -> re-parse -> re-extract -> rebuild all derived data -> export.
func TestSpec10_7_PersistenceAcrossReparseReextractRebuildAndExport(t *testing.T) {
	t.Parallel()
	db, svc := openTestService(t)
	paperID, attID, sha := seedTestPaperWithChunks(t, db, false)
	ctx := context.Background()

	var payload atomic.Value
	payload.Store(`{
		"data": {
			"tldr": "Initial summary",
			"paper_type": "method",
			"results": [
				{"task": "cls", "dataset": "OpenML-CC18", "metric": "Accuracy", "system": "SCARF", "value": "89.5%", "unit": "%", "is_proposed": true}
			]
		},
		"evidence": [
			{"path": "results[0]", "quote": "On OpenML-CC18, SCARF achieves 89.5% Accuracy compared to 84.1% Accuracy for MLP."}
		]
	}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"model": "qwen3:8b",
			"message": map[string]string{
				"role":    "assistant",
				"content": payload.Load().(string),
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	modelClient, err := llm.NewClient(llm.ClientConfig{Provider: "ollama", BaseURL: srv.URL, Model: "qwen3:8b"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// 1. Initial extraction.
	view, err := svc.ExtractPaper(ctx, paperID, "", modelClient, ExtractOptions{})
	if err != nil {
		t.Fatalf("initial ExtractPaper: %v", err)
	}
	resKey := view.Card.Results[0].K

	// 2. User edits result value and confirms evidence.
	if err := svc.SetEdit(ctx, paperID, "", FormatKeyPath("results", resKey, "value"), json.RawMessage(`"89.9%"`), 1, nil); err != nil {
		t.Fatalf("SetEdit: %v", err)
	}
	if err := svc.ConfirmEvidence(ctx, paperID, "", FormatKeyPath("results", resKey, ""), 1, &model.Locator{
		AttachmentID: attID,
		SHA256:       sha,
		PageIndex:    4,
		Rects:        []model.Rect{{72, 410, 540, 468}},
		Quote:        "On OpenML-CC18, SCARF achieves 89.5% Accuracy",
	}); err != nil {
		t.Fatalf("ConfirmEvidence: %v", err)
	}

	// 3. Re-parse: mark old parsed_doc non-current, insert new parsed_doc + chunks.
	newDocID := uuid.Must(uuid.NewV7()).String()
	_, err = db.Writer().ExecContext(ctx, `UPDATE parsed_docs SET is_current = 0 WHERE attachment_id = ?`, attID)
	if err != nil {
		t.Fatalf("clear is_current: %v", err)
	}
	_, err = db.Writer().ExecContext(ctx, `
		INSERT INTO parsed_docs (id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at)
		VALUES (?, ?, ?, 'grobid', '0.8.0', 'cfg2', 'ok', 1, 'derived/y', 1700000001000)
	`, newDocID, attID, sha)
	if err != nil {
		t.Fatalf("insert new parsed_doc: %v", err)
	}
	_, err = db.Writer().ExecContext(ctx, `
		INSERT INTO chunks (paper_id, attachment_id, doc_id, kind, section_path, ordinal, text, page_start, page_end, token_count)
		VALUES (?, ?, ?, 'text', 'Experiments', 10, 'On OpenML-CC18, SCARF achieves 89.5% Accuracy compared to 84.1% Accuracy for MLP (grobid v2).', 4, 4, 26)
	`, paperID, attID, newDocID)
	if err != nil {
		t.Fatalf("insert new chunk: %v", err)
	}

	// 4. Re-extract after re-parse (input_hash changed because chunks changed).
	viewAfterReparse, err := svc.ExtractPaper(ctx, paperID, "", modelClient, ExtractOptions{})
	if err != nil {
		t.Fatalf("re-extract after reparse: %v", err)
	}
	if viewAfterReparse.InputHash == view.InputHash {
		t.Fatalf("expected input_hash to change after re-parse")
	}
	if viewAfterReparse.Card.Results[0].Value != "89.9%" {
		t.Fatalf("edit lost after re-parse/re-extract: %+v", viewAfterReparse.Card.Results)
	}

	// 5. Rebuild ALL derived data (delete extractions, chunks, parsed_docs) and re-ingest chunks + re-extract.
	for _, stmt := range []string{
		`DELETE FROM extractions WHERE paper_id = ?`,
		`DELETE FROM chunks WHERE paper_id = ?`,
		`DELETE FROM parsed_docs WHERE attachment_id = ?`,
	} {
		arg := paperID
		if strings.Contains(stmt, "parsed_docs") {
			arg = attID
		}
		if _, err := db.Writer().ExecContext(ctx, stmt, arg); err != nil {
			t.Fatalf("rebuild delete %s: %v", stmt, err)
		}
	}

	// Verify GetExtraction reports "尚未抽取" while edits are still safely stored.
	midView, err := svc.GetExtraction(ctx, paperID, "")
	if err != nil {
		t.Fatalf("GetExtraction after derived wipe: %v", err)
	}
	if midView.Extracted || midView.Message != NotExtractedMessage || len(midView.Edits) != 2 {
		t.Fatalf("unexpected midView after wipe: %+v", midView)
	}

	rebuiltDocID := uuid.Must(uuid.NewV7()).String()
	_, err = db.Writer().ExecContext(ctx, `
		INSERT INTO parsed_docs (id, attachment_id, attachment_sha256, parser, parser_version, config_hash, status, is_current, artifact_dir, created_at)
		VALUES (?, ?, ?, 'grobid', '0.8.1', 'cfg3', 'ok', 1, 'derived/z', 1700000002000)
	`, rebuiltDocID, attID, sha)
	if err != nil {
		t.Fatalf("reinsert parsed_doc: %v", err)
	}
	_, err = db.Writer().ExecContext(ctx, `
		INSERT INTO chunks (paper_id, attachment_id, doc_id, kind, section_path, ordinal, text, page_start, page_end, token_count)
		VALUES (?, ?, ?, 'text', 'Experiments', 0, 'On OpenML-CC18, SCARF achieves 89.5% Accuracy compared to 84.1% Accuracy for MLP.', 4, 4, 24)
	`, paperID, attID, rebuiltDocID)
	if err != nil {
		t.Fatalf("reinsert chunk: %v", err)
	}

	rebuiltView, err := svc.ExtractPaper(ctx, paperID, "", modelClient, ExtractOptions{})
	if err != nil {
		t.Fatalf("re-extract after rebuild: %v", err)
	}
	if rebuiltView.Card.Results[0].Value != "89.9%" {
		t.Fatalf("edit lost after full rebuild: got %q, want 89.9%%", rebuiltView.Card.Results[0].Value)
	}

	// 6. Export Markdown and JSON: verify overlaid value and confirmed status appear.
	md := ExportMarkdown(rebuiltView)
	if !strings.Contains(md, "89.9%") || !strings.Contains(md, CheckConfirmed) {
		t.Fatalf("ExportMarkdown missing overlaid edit or confirmed check:\n%s", md)
	}
	jsonBytes, err := ExportJSON(rebuiltView)
	if err != nil {
		t.Fatalf("ExportJSON: %v", err)
	}
	if !strings.Contains(string(jsonBytes), `"89.9%"`) || !strings.Contains(string(jsonBytes), CheckConfirmed) {
		t.Fatalf("ExportJSON missing overlaid edit or confirmed check:\n%s", jsonBytes)
	}
}

// TestSpec10_7_SwappedBaselineAndProposedCounterExamples verifies spec.md §10.7:
// 10 cases where the quote contains both baseline and proposed values and the
// extracted output swaps them; automatic check MUST NOT exceed value_in_quote
// and MUST NEVER become confirmed.
func TestSpec10_7_SwappedBaselineAndProposedCounterExamples(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		quote        string
		dataset      string
		metric       string
		proposedSys  string
		baselineSys  string
		swappedValue string // baseline's number mistakenly attributed to proposedSys
	}{
		{"imagenet_acc", "On ImageNet, ResNet-50 gets 76.1% Accuracy while OurNet achieves 79.4% Accuracy.", "ImageNet", "Accuracy", "OurNet", "ResNet-50", "76.1%"},
		{"cifar10_err", "Evaluated on CIFAR-10, Error Rate drops from 5.8% (VGG-16) to 3.2% (Ours).", "CIFAR-10", "Error Rate", "Ours", "VGG-16", "5.8%"},
		{"squad_f1", "On SQuAD v2, BERT-base reaches 76.3 F1 and RoBERTa-ours reaches 83.1 F1.", "SQuAD v2", "F1", "RoBERTa-ours", "BERT-base", "76.3"},
		{"wmt_bleu", "WMT14 En-De BLEU improves from 28.4 (Transformer) to 30.1 (FlowTrans).", "WMT14 En-De", "BLEU", "FlowTrans", "Transformer", "28.4"},
		{"coco_map", "On COCO val2017, Faster R-CNN obtains 40.2 mAP vs 44.8 mAP for SwinDet.", "COCO val2017", "mAP", "SwinDet", "Faster R-CNN", "40.2"},
		{"sst2_acc", "SST-2 Accuracy: LSTM baseline 87.5%, ProposedModel 93.8%.", "SST-2", "Accuracy", "ProposedModel", "LSTM", "87.5%"},
		{"mmlu_score", "On MMLU, Llama-7B scores 35.1% Accuracy and Ours-7B scores 48.6% Accuracy.", "MMLU", "Accuracy", "Ours-7B", "Llama-7B", "35.1%"},
		{"latency_ms", "On LongBench, Latency is 142.0 ms for Vanilla and 38.5 ms for FlashSparse.", "LongBench", "Latency", "FlashSparse", "Vanilla", "142.0"},
		{"perplexity", "WikiText-103 Perplexity: GPT2-small 29.4, AdaptiveLM 21.7.", "WikiText-103", "Perplexity", "AdaptiveLM", "GPT2-small", "29.4"},
		{"auc_thousands", "On MIMIC-IV (1,200 patients), AUROC is 0.812 for XGBoost and 0.874 for MedGraph.", "MIMIC-IV", "AUROC", "MedGraph", "XGBoost", "0.812"},
	}

	for i, tc := range cases {
		tc := tc
		t.Run(fmt.Sprintf("%02d_%s", i+1, tc.name), func(t *testing.T) {
			t.Parallel()
			chunks := []ChunkInput{{
				ID:               int64(i + 1),
				AttachmentID:     "att-1",
				AttachmentSHA256: "deadbeef",
				Kind:             "text",
				Text:             tc.quote,
			}}
			k := ComputeStableKey("benchmark", tc.dataset, tc.metric, tc.proposedSys)
			data := map[string]any{
				"results": []any{
					map[string]any{
						"k":           k,
						"task":        "benchmark",
						"dataset":     tc.dataset,
						"metric":      tc.metric,
						"system":      tc.proposedSys,
						"value":       tc.swappedValue,
						"is_proposed": true,
					},
				},
			}
			verified := VerifyEvidence(data, []RawEvidence{{
				Path:  FormatKeyPath("results", k, ""),
				Quote: tc.quote,
			}}, chunks)
			if len(verified) != 1 {
				t.Fatalf("expected 1 evidence item, got %d", len(verified))
			}
			got := verified[0].Check
			if got == CheckConfirmed {
				t.Fatalf("counter-example %s must NEVER be automatically marked confirmed", tc.name)
			}
			if got != CheckValueInQuote {
				t.Fatalf("counter-example %s check = %q, want %q (never confirmed)", tc.name, got, CheckValueInQuote)
			}
		})
	}
}

func TestEvidenceVerificationEdgeCases(t *testing.T) {
	t.Parallel()

	chunks := []ChunkInput{
		{
			ID:               1,
			AttachmentID:     "att-1",
			AttachmentSHA256: "sha1",
			Kind:             "text",
			PageStart:        intPtr(2),
			Text:             "We introduce Contrast-\niveNet on CIFAR-100. It obtains 78.45% Top-1 Accuracy, while “ResNet” gets 74.0%.",
		},
		{
			ID:               2,
			AttachmentID:     "att-1",
			AttachmentSHA256: "sha1",
			Kind:             "text",
			PageStart:        intPtr(3),
			Text:             "Across 1,234 runs on ImageNet, Latency drops to 12.5 ms.",
		},
	}

	// Case 1: Line-break hyphenation + curly quotes normalized; numeric prefix trap (78.4 must NOT match 78.45).
	kTrap := ComputeStableKey("", "CIFAR-100", "Top-1 Accuracy", "ContrastiveNet")
	kMissingMetric := ComputeStableKey("", "CIFAR-100", "F1", "ContrastiveNet")
	kComma := ComputeStableKey("", "ImageNet", "Latency", "ContrastiveNet")
	kOmitted := ComputeStableKey("", "ImageNet", "Accuracy", "OmittedSys")
	kMethod := ComputeStableKey("ContrastiveNet")

	data := map[string]any{
		"methods": []any{
			map[string]any{"k": kMethod, "name": "ContrastiveNet"},
		},
		"results": []any{
			map[string]any{"k": kTrap, "dataset": "CIFAR-100", "metric": "Top-1 Accuracy", "system": "ContrastiveNet", "value": "78.4%"},
			map[string]any{"k": kMissingMetric, "dataset": "CIFAR-100", "metric": "F1", "system": "ContrastiveNet", "value": "78.45%"},
			map[string]any{"k": kComma, "dataset": "ImageNet", "metric": "Latency", "system": "ContrastiveNet", "value": "12.5"},
			map[string]any{"k": kOmitted, "dataset": "ImageNet", "metric": "Accuracy", "system": "OmittedSys", "value": "80.0%"},
		},
	}

	verified := VerifyEvidence(data, []RawEvidence{
		{
			Path:  FormatKeyPath("methods", kMethod, ""),
			Quote: `We introduce ContrastiveNet on CIFAR-100. It obtains 78.45% Top-1 Accuracy, while "ResNet" gets 74.0%.`,
		},
		{
			Path:  FormatKeyPath("results", kTrap, ""),
			Quote: `We introduce ContrastiveNet on CIFAR-100. It obtains 78.45% Top-1 Accuracy, while "ResNet" gets 74.0%.`,
		},
		{
			Path:  FormatKeyPath("results", kMissingMetric, ""),
			Quote: `We introduce ContrastiveNet on CIFAR-100. It obtains 78.45% Top-1 Accuracy, while "ResNet" gets 74.0%.`,
		},
		{
			Path:  FormatKeyPath("results", kComma, ""),
			Quote: `Across 1,234 runs on ImageNet, Latency drops to 12.5 ms.`,
		},
	}, chunks)

	byPath := map[string]Evidence{}
	for _, ev := range verified {
		byPath[ev.Path] = ev
	}

	// Non-results field never exceeds quote_found even if quote contains value/metric/dataset.
	if got := byPath[FormatKeyPath("methods", kMethod, "")].Check; got != CheckQuoteFound {
		t.Fatalf("method check = %q, want quote_found", got)
	}
	// Numeric boundary trap: 78.4% must NOT match 78.45% -> quote_found, not value_in_quote.
	if got := byPath[FormatKeyPath("results", kTrap, "")].Check; got != CheckQuoteFound {
		t.Fatalf("numeric trap check = %q, want quote_found", got)
	}
	// Missing metric in quote -> quote_found.
	if got := byPath[FormatKeyPath("results", kMissingMetric, "")].Check; got != CheckQuoteFound {
		t.Fatalf("missing metric check = %q, want quote_found", got)
	}
	// Valid value_in_quote.
	if got := byPath[FormatKeyPath("results", kComma, "")].Check; got != CheckValueInQuote {
		t.Fatalf("valid result check = %q, want value_in_quote", got)
	}
	// Omitted evidence synthesized as no_quote.
	if got := byPath[FormatKeyPath("results", kOmitted, "")].Check; got != CheckNoQuote {
		t.Fatalf("omitted result check = %q, want no_quote", got)
	}
}

func TestSchemaUpgradeOrphanEditsAndKeepDiscard(t *testing.T) {
	t.Parallel()
	db, svc := openTestService(t)
	paperID, _, _ := seedTestPaperWithChunks(t, db, false)
	ctx := context.Background()

	var respContent atomic.Value
	respContent.Store(`{
		"data": {
			"tldr": "v1 summary",
			"results": [
				{"task": "cls", "dataset": "OpenML-CC18", "metric": "Accuracy", "system": "OldSystem", "value": "82.0%", "is_proposed": false},
				{"task": "cls", "dataset": "OpenML-CC18", "metric": "Accuracy", "system": "SCARF", "value": "89.5%", "is_proposed": true}
			]
		},
		"evidence": []
	}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "qwen3:8b",
			"message": map[string]string{
				"role":    "assistant",
				"content": respContent.Load().(string),
			},
		})
	}))
	defer srv.Close()

	modelClient, err := llm.NewClient(llm.ClientConfig{Provider: "ollama", BaseURL: srv.URL, Model: "qwen3:8b"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	v1View, err := svc.ExtractPaper(ctx, paperID, "", modelClient, ExtractOptions{})
	if err != nil {
		t.Fatalf("v1 ExtractPaper: %v", err)
	}
	oldKey := v1View.Card.Results[0].K
	scarfKey := v1View.Card.Results[1].K

	// User edits both OldSystem (which will disappear in v2) and SCARF (which stays in v2) under schema v1.
	if err := svc.SetEdit(ctx, paperID, "", FormatKeyPath("results", oldKey, "value"), json.RawMessage(`"82.5%"`), 1, nil); err != nil {
		t.Fatalf("SetEdit old: %v", err)
	}
	if err := svc.SetEdit(ctx, paperID, "", FormatKeyPath("results", scarfKey, "value"), json.RawMessage(`"89.8%"`), 1, nil); err != nil {
		t.Fatalf("SetEdit scarf: %v", err)
	}

	// Upgrade schema to version 2 and re-extract without OldSystem.
	s2 := BuiltinPaperCardSchema()
	s2.Version = 2
	if err := SaveSchema(ctx, db.Writer(), s2); err != nil {
		t.Fatalf("SaveSchema v2: %v", err)
	}
	respContent.Store(`{
		"data": {
			"tldr": "v2 summary",
			"results": [
				{"task": "cls", "dataset": "OpenML-CC18", "metric": "Accuracy", "system": "SCARF", "value": "89.5%", "is_proposed": true}
			]
		},
		"evidence": []
	}`)

	v2View, err := svc.ExtractPaper(ctx, paperID, "", modelClient, ExtractOptions{})
	if err != nil {
		t.Fatalf("v2 ExtractPaper: %v", err)
	}
	if v2View.SchemaVersion != 2 {
		t.Fatalf("SchemaVersion = %d, want 2", v2View.SchemaVersion)
	}
	if len(v2View.Card.Results) != 2 {
		t.Fatalf("expected SCARF + orphan oldKey item, got %d: %+v", len(v2View.Card.Results), v2View.Card.Results)
	}

	annByPath := map[string]ItemAnnotation{}
	for _, a := range v2View.ItemAnnotations {
		annByPath[a.Path] = a
	}

	oldAnn := annByPath[FormatKeyPath("results", oldKey, "")]
	if !oldAnn.FromPreviousVersion || !oldAnn.SchemaVersionMismatch || oldAnn.EditSchemaVersion != 1 {
		t.Fatalf("unexpected oldKey annotation: %+v", oldAnn)
	}
	scarfAnn := annByPath[FormatKeyPath("results", scarfKey, "")]
	if scarfAnn.FromPreviousVersion || !scarfAnn.SchemaVersionMismatch || scarfAnn.EditSchemaVersion != 1 {
		t.Fatalf("unexpected scarfKey annotation: %+v", scarfAnn)
	}

	// Keep SCARF edit at v2, discard oldKey edit.
	if err := svc.KeepEdit(ctx, paperID, "", FormatKeyPath("results", scarfKey, "value"), 2); err != nil {
		t.Fatalf("KeepEdit: %v", err)
	}
	if err := svc.DiscardEdit(ctx, paperID, "", FormatKeyPath("results", oldKey, "value")); err != nil {
		t.Fatalf("DiscardEdit: %v", err)
	}

	finalView, err := svc.GetExtraction(ctx, paperID, "")
	if err != nil {
		t.Fatalf("GetExtraction final: %v", err)
	}
	if len(finalView.Card.Results) != 1 || finalView.Card.Results[0].Value != "89.8%" {
		t.Fatalf("unexpected final results: %+v", finalView.Card.Results)
	}
	if len(finalView.ItemAnnotations) != 1 || finalView.ItemAnnotations[0].SchemaVersionMismatch {
		t.Fatalf("expected mismatch cleared after KeepEdit: %+v", finalView.ItemAnnotations)
	}
}

func TestLongPaperSegmentationMergesAndDeduplicatesByStableKey(t *testing.T) {
	t.Parallel()
	db, svc := openTestService(t)
	paperID, _, _ := seedTestPaperWithChunks(t, db, false)
	ctx := context.Background()

	// Add a 3rd chunk so MaxInputTokens=30 forces 3 segments.
	_, err := db.Writer().ExecContext(ctx, `
		INSERT INTO chunks (paper_id, attachment_id, doc_id, kind, section_path, ordinal, text, token_count)
		VALUES (?, NULL, NULL, 'text', '5 Conclusion', 2, 'SCARF achieves 89.5% Accuracy on OpenML-CC18.', 20)
	`, paperID)
	if err != nil {
		t.Fatalf("insert 3rd chunk: %v", err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		var content string
		switch n {
		case 1:
			content = `{"data":{"tldr":"Contrastive tabular learning","methods":[{"name":"SCARF","description":""}],"keywords":["Contrastive","Tabular"]},"evidence":[{"path":"tldr","quote":"SCARF learns representations via contrastive learning on tabular data."}]}`
		case 2:
			content = `{"data":{"methods":[{"name":"SCARF","description":"Corrupts random features"}],"results":[{"task":"cls","dataset":"OpenML-CC18","metric":"Accuracy","system":"SCARF","value":"89.5%","is_proposed":true}],"keywords":["tabular","Self-Supervised"]},"evidence":[{"path":"results[0]","quote":"On OpenML-CC18, SCARF achieves 89.5% Accuracy compared to 84.1% Accuracy for MLP."}]}`
		default:
			content = `{"data":{"results":[{"task":"cls","dataset":"OpenML-CC18","metric":"Accuracy","system":"SCARF","value":"89.5%","is_proposed":true}],"limitations":[{"text":"Tested only on tabular datasets."}]},"evidence":[]}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "qwen3:8b",
			"message": map[string]string{"role": "assistant", "content": content},
		})
	}))
	defer srv.Close()

	modelClient, err := llm.NewClient(llm.ClientConfig{Provider: "ollama", BaseURL: srv.URL, Model: "qwen3:8b"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	view, err := svc.ExtractPaper(ctx, paperID, "", modelClient, ExtractOptions{MaxInputTokens: 30})
	if err != nil {
		t.Fatalf("ExtractPaper segmented: %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 segment LLM calls, got %d", calls.Load())
	}
	// Duplicate SCARF method and duplicate SCARF result must merge cleanly by k.
	if len(view.Card.Methods) != 1 || view.Card.Methods[0].Description != "Corrupts random features" {
		t.Fatalf("expected merged SCARF method, got %+v", view.Card.Methods)
	}
	if len(view.Card.Results) != 1 {
		t.Fatalf("expected deduplicated 1 result, got %d", len(view.Card.Results))
	}
	if len(view.Card.Keywords) != 3 {
		t.Fatalf("expected 3 deduplicated keywords, got %v", view.Card.Keywords)
	}
	if len(view.Card.Limitations) != 1 {
		t.Fatalf("expected 1 limitation, got %+v", view.Card.Limitations)
	}
}

func TestSchemaValidationRetryExhaustion(t *testing.T) {
	t.Parallel()
	db, svc := openTestService(t)
	paperID, _, _ := seedTestPaperWithChunks(t, db, false)
	ctx := context.Background()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"qwen3:8b","message":{"role":"assistant","content":"{\"data\":{\"paper_type\":\"BAD_TYPE\"},\"evidence\":[]}"}}`))
	}))
	defer srv.Close()

	modelClient, err := llm.NewClient(llm.ClientConfig{Provider: "ollama", BaseURL: srv.URL, Model: "qwen3:8b"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, err = svc.ExtractPaper(ctx, paperID, "", modelClient, ExtractOptions{})
	if !errors.Is(err, ErrSchemaValidation) {
		t.Fatalf("err = %v, want ErrSchemaValidation", err)
	}
	// Initial attempt + 2 retries = 3 calls (spec.md §10.3 step 3).
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
}

func TestConcurrentExtractAndReadRaceSafe(t *testing.T) {
	t.Parallel()
	db, svc := openTestService(t)
	paperID, _, _ := seedTestPaperWithChunks(t, db, false)
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"qwen3:8b","message":{"role":"assistant","content":"{\"data\":{\"tldr\":\"Concurrent test\"},\"evidence\":[]}"}}`))
	}))
	defer srv.Close()

	modelClient, err := llm.NewClient(llm.ClientConfig{Provider: "ollama", BaseURL: srv.URL, Model: "qwen3:8b"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				if _, err := svc.ExtractPaper(ctx, paperID, "", modelClient, ExtractOptions{}); err != nil {
					t.Errorf("concurrent ExtractPaper: %v", err)
				}
			} else {
				if _, err := svc.GetExtraction(ctx, paperID, ""); err != nil {
					t.Errorf("concurrent GetExtraction: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()
}

func intPtr(v int) *int { return &v }

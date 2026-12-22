package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/signalridge/armari/internal/domain/extract"
	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestSpec10_7_TwentyPaperBaselineReplay(t *testing.T) {
	ds, err := LoadDataset(DefaultDatasetPath())
	if err != nil {
		t.Fatalf("LoadDataset: %v", err)
	}
	if len(ds.Papers) != 20 {
		t.Fatalf("expected 20 annotated papers per §10.7, got %d", len(ds.Papers))
	}

	rep, err := EvaluateDataset(context.Background(), ds, EvalOptions{Provider: "replay"})
	if err != nil {
		t.Fatalf("EvaluateDataset: %v", err)
	}
	if rep.Papers != 20 {
		t.Fatalf("report papers = %d, want 20", rep.Papers)
	}
	if len(rep.Fields) != len(fieldOrder) {
		t.Fatalf("expected %d field metrics, got %d", len(fieldOrder), len(rep.Fields))
	}

	// Verify automatic checks never promote to confirmed (§10.4).
	if rep.EvidenceAll.Confirmed != 0 || rep.EvidenceResults.Confirmed != 0 {
		t.Fatalf("automatic extraction must never produce confirmed evidence: all=%+v results=%+v",
			rep.EvidenceAll, rep.EvidenceResults)
	}

	// Verify evidence proportions sum to 100%.
	sumAll := rep.EvidenceAll.NoQuotePct + rep.EvidenceAll.QuoteFoundPct + rep.EvidenceAll.ValueInQuotePct + rep.EvidenceAll.ConfirmedPct
	if math.Abs(sumAll-100.0) > 0.01 {
		t.Fatalf("all evidence percentages sum to %.3f, want 100.0", sumAll)
	}
	if rep.EvidenceAll.ValueInQuote == 0 || rep.EvidenceAll.QuoteFound == 0 || rep.EvidenceAll.NoQuote == 0 {
		t.Fatalf("expected baseline dataset to exercise all 3 automatic evidence tiers (no_quote, quote_found, value_in_quote), got %+v", rep.EvidenceAll)
	}

	// Verify baseline quality is realistic (non-trivial and well above random).
	if rep.MacroAccuracy < 0.75 || rep.MacroAccuracy >= 1.0 {
		t.Fatalf("unexpected macro accuracy %.3f (expected realistic baseline in [0.75, 1.0))", rep.MacroAccuracy)
	}
	if rep.Model != "replay/synthetic-fixture" {
		t.Fatalf("unexpected replay model label %q, want replay/synthetic-fixture", rep.Model)
	}
}

func TestResolveAPIKeyEnvFallback(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-openai-env")
	t.Setenv("ANTHROPIC_API_KEY", "sk-anthropic-env")

	if got := resolveAPIKey("openai", ""); got != "sk-openai-env" {
		t.Fatalf("openai env fallback = %q, want sk-openai-env", got)
	}
	if got := resolveAPIKey("openai", "explicit-key"); got != "explicit-key" {
		t.Fatalf("explicit openai key = %q, want explicit-key", got)
	}
	if got := resolveAPIKey("anthropic", ""); got != "sk-anthropic-env" {
		t.Fatalf("anthropic env fallback = %q, want sk-anthropic-env", got)
	}
}

func TestScoringHelpers(t *testing.T) {
	gold := extract.PaperCard{
		TLDR:            "SCARF uses random feature corruption for tabular learning.",
		PaperType:       "method",
		ResearchProblem: "Tabular self-supervised learning.",
		Methods:         []extract.MethodItem{{Name: "SCARF"}},
		Datasets:        []extract.DatasetItem{{Name: "OpenML-CC18", Role: "eval"}},
		Results: []extract.ResultItem{
			{Dataset: "OpenML-CC18", Metric: "Accuracy", System: "SCARF", Value: "89.5%", IsProposed: true},
		},
		CodeURL:  "https://github.com/example/scarf/",
		Keywords: []string{"tabular", "contrastive"},
	}

	swapped := gold
	swapped.Results = []extract.ResultItem{
		{Dataset: "OpenML-CC18", Metric: "Accuracy", System: "SCARF", Value: "89.5%", IsProposed: false},
	}
	scores := scorePaperCard(gold, swapped)
	if scores["results"] != 0.0 {
		t.Fatalf("swapped is_proposed must score 0.0, got %v", scores["results"])
	}
	if scores["code_url"] != 1.0 {
		t.Fatalf("code_url normalized match failed: %v", scores["code_url"])
	}
}

func TestCJKTokenF1AndOpenCodeGoClientConfig(t *testing.T) {
	// CJK sentences without spaces must be segmented at rune granularity so
	// partial Chinese/Japanese overlap does not collapse to 0.0.
	scoreZH := tokenF1("使用随机特征掩码提升表格对比学习效果", "通过随机特征掩码改进表格对比学习")
	if scoreZH <= 0.4 {
		t.Fatalf("expected CJK tokenF1 > 0.4 for overlapping Chinese phrases, got %v", scoreZH)
	}
	scoreJA := tokenF1("日本語大規模言語モデルの事前学習", "日本語言語モデルの事前学習と評価")
	if scoreJA <= 0.4 {
		t.Fatalf("expected CJK tokenF1 > 0.4 for overlapping Japanese phrases, got %v", scoreJA)
	}

	t.Setenv("OPENCODE_API_KEY", "sk-opencode-test")
	if got := resolveAPIKey("opencodego", ""); got != "sk-opencode-test" {
		t.Fatalf("resolveAPIKey(opencodego) = %q, want sk-opencode-test", got)
	}

	client, modelName, err := buildLLMClient("opencodego", EvalOptions{
		Provider: "opencodego",
		APIKey:   "sk-opencode-test",
	}, nil)
	if err != nil {
		t.Fatalf("buildLLMClient(opencodego): %v", err)
	}
	if modelName != "deepseek-v4.1-flash" {
		t.Fatalf("default opencodego model = %q, want deepseek-v4.1-flash", modelName)
	}
	if client.ModelID() != "opencodego:deepseek-v4.1-flash" {
		t.Fatalf("client.ModelID() = %q, want opencodego:deepseek-v4.1-flash", client.ModelID())
	}
}

func TestBilingualArXivGoldCardsLoadAndMockServerEval(t *testing.T) {
	requireBilingualPapers(t)
	goldPath := "../datasets/bilingual_arxiv/gold_cards.json"
	ds, err := LoadDataset(goldPath)
	if err != nil {
		t.Fatalf("LoadDataset(%s): %v", goldPath, err)
	}
	if len(ds.Papers) != 10 {
		t.Fatalf("expected 10 gold papers, got %d", len(ds.Papers))
	}

	// Serve each paper's gold card as an OpenAI-compatible chat completion response
	// so we validate the full extraction, schema, evidence, and scoring pipeline.
	var idx atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(idx.Add(1) - 1)
		p := ds.Papers[i%len(ds.Papers)]
		envelope := map[string]any{
			"data": p.Gold,
			"evidence": []map[string]string{
				{"path": "tldr", "quote": firstNRunes(p.Chunks[0].Text, 80)},
			},
		}
		payload, _ := json.Marshal(envelope)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-test",
			"object":  "chat.completion",
			"model":   "deepseek-v4.1-flash",
			"choices": []map[string]any{{"index": 0, "message": map[string]string{"role": "assistant", "content": string(payload)}, "finish_reason": "stop"}},
		})
	}))
	defer srv.Close()

	rep, err := EvaluateDataset(context.Background(), ds, EvalOptions{
		Provider: "openai-compatible",
		BaseURL:  srv.URL,
		Model:    "deepseek-v4.1-flash",
		APIKey:   "test-key",
	})
	if err != nil {
		t.Fatalf("EvaluateDataset: %v", err)
	}
	if rep.Papers != 10 || rep.MacroAccuracy < 0.99 {
		t.Fatalf("expected 10 papers with ~1.0 self-eval score, got papers=%d macro=%.4f", rep.Papers, rep.MacroAccuracy)
	}
}

func firstNRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

func testCompletionPayloadForPaper(p AnnotatedPaper) string {
	quote := ""
	if len(p.Chunks) > 0 {
		quote = firstNRunes(p.Chunks[0].Text, 80)
	}
	envelope := map[string]any{
		"data": p.Gold,
		"evidence": []map[string]string{
			{"path": "tldr", "quote": quote},
		},
	}
	b, _ := json.Marshal(envelope)
	return string(b)
}

func smallTestDataset(t *testing.T, n int) *Dataset {
	t.Helper()
	ds, err := LoadDataset(DefaultDatasetPath())
	if err != nil {
		t.Fatalf("LoadDataset: %v", err)
	}
	if len(ds.Papers) < n {
		t.Fatalf("expected >= %d papers, got %d", n, len(ds.Papers))
	}
	return &Dataset{Papers: append([]AnnotatedPaper(nil), ds.Papers[:n]...)}
}

func TestPaperTimeoutTransientRetryAndContinueOnError(t *testing.T) {
	if DefaultPaperTimeout != 300*time.Second {
		t.Fatalf("DefaultPaperTimeout = %v, want 300s", DefaultPaperTimeout)
	}
	ds := smallTestDataset(t, 3)

	// Request sequence across 3 papers:
	// - Req 1 (paper 0 attempt 1): sleeps > PaperTimeout -> deadline exceeded (transient)
	// - Req 2 (paper 0 attempt 2 retry): succeeds
	// - Req 3 & 4 (paper 1 attempt 1 & retry): both sleep > PaperTimeout -> recorded as failed, run continues
	// - Req 5 (paper 2 attempt 1): succeeds immediately
	var call atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := call.Add(1)
		switch n {
		case 1, 3, 4:
			// Read the body so the server notices when the client gives up.
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Second):
			}
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		paperIdx := 0
		if n >= 5 {
			paperIdx = 2
		}
		payload := testCompletionPayloadForPaper(ds.Papers[paperIdx])
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-test",
			"object":  "chat.completion",
			"model":   "test-model",
			"choices": []map[string]any{{"index": 0, "message": map[string]string{"role": "assistant", "content": payload}, "finish_reason": "stop"}},
		})
	}))
	defer srv.Close()

	outPath := filepath.Join(t.TempDir(), "nested", "partial.json")
	rep, err := EvaluateDataset(context.Background(), ds, EvalOptions{
		Provider: "openai-compatible",
		BaseURL:  srv.URL,
		Model:    "test-model",
		APIKey:   "test-key",
		// Long enough for a healthy request on a loaded runner.
		PaperTimeout: time.Second,
		RetryBackoff: 15 * time.Millisecond,
		JSONOutPath:  outPath,
	})
	if err != nil {
		t.Fatalf("EvaluateDataset should continue on per-paper failure, got err: %v", err)
	}
	if got := call.Load(); got != 5 {
		t.Fatalf("expected 5 HTTP calls (paper0=2, paper1=2, paper2=1), got %d", got)
	}
	if rep.Papers != 3 || rep.SucceededPapers != 2 || rep.FailedPapers != 1 {
		t.Fatalf("counts = (papers=%d, succeeded=%d, failed=%d), want (3, 2, 1)", rep.Papers, rep.SucceededPapers, rep.FailedPapers)
	}
	if rep.Results[0].Error != "" {
		t.Fatalf("paper 0 should recover on retry, got error: %q", rep.Results[0].Error)
	}
	if rep.Results[1].Error == "" {
		t.Fatalf("paper 1 should be recorded with non-empty Error")
	}
	if rep.Results[2].Error != "" {
		t.Fatalf("paper 2 should still run and succeed after paper 1 failed, got error: %q", rep.Results[2].Error)
	}
	if rep.Fields[0].Evaluated != 2 || rep.MacroAccuracy < 0.7 {
		t.Fatalf("unexpected field metrics after partial failure: evaluated=%d macro=%.4f", rep.Fields[0].Evaluated, rep.MacroAccuracy)
	}
	if _, err := os.Stat(outPath); err != nil {
		t.Fatalf("expected JSONOutPath %s to be written: %v", outPath, err)
	}
}

func TestPermanentErrorNoRetryAndRecordsFailure(t *testing.T) {
	ds := smallTestDataset(t, 2)

	var call atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := call.Add(1)
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid schema input","type":"invalid_request_error"}}`))
			return
		}
		payload := testCompletionPayloadForPaper(ds.Papers[1])
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-test",
			"object":  "chat.completion",
			"model":   "test-model",
			"choices": []map[string]any{{"index": 0, "message": map[string]string{"role": "assistant", "content": payload}, "finish_reason": "stop"}},
		})
	}))
	defer srv.Close()

	rep, err := EvaluateDataset(context.Background(), ds, EvalOptions{
		Provider:     "openai-compatible",
		BaseURL:      srv.URL,
		Model:        "test-model",
		APIKey:       "test-key",
		PaperTimeout: 5 * time.Second,
		RetryBackoff: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("EvaluateDataset: %v", err)
	}
	if got := call.Load(); got != 2 {
		t.Fatalf("expected 2 total HTTP calls (no retry on 400 permanent error), got %d", got)
	}
	if rep.SucceededPapers != 1 || rep.FailedPapers != 1 || rep.Results[0].Error == "" || rep.Results[1].Error != "" {
		t.Fatalf("unexpected report: %+v", rep)
	}
}

func TestIncrementalWriteAndResume(t *testing.T) {
	ds := smallTestDataset(t, 3)

	if _, err := EvaluateDataset(context.Background(), ds, EvalOptions{
		Provider: "replay",
		Resume:   true,
	}); err == nil {
		t.Fatalf("expected error when Resume is true without JSONOutPath")
	}

	outPath := filepath.Join(t.TempDir(), "resume", "report.json")

	// Simulate an interrupted run with limit=2 where paper 0 succeeded and paper 1 failed.
	var firstCalls atomic.Int32
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := firstCalls.Add(1)
		if n >= 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"simulated failure","type":"invalid_request_error"}}`))
			return
		}
		payload := testCompletionPayloadForPaper(ds.Papers[0])
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-test",
			"object":  "chat.completion",
			"model":   "test-model",
			"choices": []map[string]any{{"index": 0, "message": map[string]string{"role": "assistant", "content": payload}, "finish_reason": "stop"}},
		})
	}))
	defer srv1.Close()

	rep1, err := EvaluateDataset(context.Background(), ds, EvalOptions{
		Provider:     "openai-compatible",
		BaseURL:      srv1.URL,
		Model:        "test-model",
		APIKey:       "test-key",
		Limit:        2,
		PaperTimeout: 5 * time.Second,
		RetryBackoff: 10 * time.Millisecond,
		JSONOutPath:  outPath,
		Resume:       true, // safe even when outPath does not exist yet
	})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if rep1.Papers != 2 || rep1.SucceededPapers != 1 || rep1.FailedPapers != 1 {
		t.Fatalf("unexpected first run report: papers=%d ok=%d err=%d", rep1.Papers, rep1.SucceededPapers, rep1.FailedPapers)
	}

	// Resume on all 3 papers: paper 0 must be skipped, paper 1 (previously failed)
	// must be retried, and paper 2 (new) must run.
	var resumeCalls atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := resumeCalls.Add(1)
		paperIdx := 1
		if n == 2 {
			paperIdx = 2
		}
		payload := testCompletionPayloadForPaper(ds.Papers[paperIdx])
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-test",
			"object":  "chat.completion",
			"model":   "test-model",
			"choices": []map[string]any{{"index": 0, "message": map[string]string{"role": "assistant", "content": payload}, "finish_reason": "stop"}},
		})
	}))
	defer srv2.Close()

	rep2, err := EvaluateDataset(context.Background(), ds, EvalOptions{
		Provider:     "openai-compatible",
		BaseURL:      srv2.URL,
		Model:        "test-model",
		APIKey:       "test-key",
		PaperTimeout: 5 * time.Second,
		RetryBackoff: 10 * time.Millisecond,
		JSONOutPath:  outPath,
		Resume:       true,
	})
	if err != nil {
		t.Fatalf("resume run: %v", err)
	}
	if got := resumeCalls.Load(); got != 2 {
		t.Fatalf("expected exactly 2 LLM calls on resume (skip paper 0, retry paper 1, run paper 2), got %d", got)
	}
	if rep2.Papers != 3 || rep2.SucceededPapers != 3 || rep2.FailedPapers != 0 {
		t.Fatalf("unexpected resumed report: papers=%d ok=%d err=%d", rep2.Papers, rep2.SucceededPapers, rep2.FailedPapers)
	}
	for i, p := range ds.Papers {
		if rep2.Results[i].ID != p.ID || rep2.Results[i].Error != "" {
			t.Fatalf("resumed result[%d] = %+v, want ID=%s with empty Error", i, rep2.Results[i], p.ID)
		}
	}
}

func TestScoreResultsNormalizationAndGuards(t *testing.T) {
	gold := []extract.ResultItem{
		{Dataset: "C-EVAL (test)", Metric: "Five-shot AO Accuracy", System: "GPT-4", Value: "68.7%", Unit: "%", IsProposed: false},
		{Dataset: "MIRACL", Metric: "Recall@100 (Avg)", System: "mE5-small", Value: "92.4", IsProposed: true},
		{Dataset: "A100 80GB (GPT-style)", Metric: "Training throughput", System: "FlashAttention-2", Value: "225 TFLOPs/s", Unit: "TFLOPs/s", IsProposed: true},
		{Dataset: "ImageNet", Metric: "Latency", System: "ModelA", Value: "1 s", Unit: "s", IsProposed: true},
	}

	// Normalized values (% vs bare, decimal ratio vs %, 1000 ms vs 1 s, trailing unit),
	// parenthetical qualifiers, R@100 vs Recall@100, mE5small vs mE5-small must match.
	gotNormalized := []extract.ResultItem{
		{Dataset: "C-EVAL", Metric: "5-shot average accuracy", System: "GPT4", Value: "0.6870", IsProposed: false},
		{Dataset: "MIRACL (dev)", Metric: "R@100", System: "mE5small", Value: "92.40%", Unit: "%", IsProposed: true},
		{Dataset: "A100 80GB", Metric: "throughput", System: "FlashAttention-2", Value: "225", Unit: "TFLOPs/s", IsProposed: true},
		{Dataset: "ImageNet", Metric: "Latency", System: "ModelA", Value: "1,000 ms", IsProposed: true},
	}
	if s := scoreResults(gold, gotNormalized); s != 1.0 {
		t.Fatalf("scoreResults(gold, gotNormalized) = %.4f, want 1.0", s)
	}

	// Strict negative controls: wrong value, cutoff @5 vs @20, boundary 78.4 vs 78.45, wrong is_proposed.
	gotWrong := []extract.ResultItem{
		{Dataset: "C-EVAL", Metric: "Five-shot AO Accuracy", System: "GPT-4", Value: "54.4%", IsProposed: false},
		{Dataset: "MIRACL", Metric: "Recall@5", System: "mE5-small", Value: "92.4", IsProposed: true},
		{Dataset: "A100 80GB", Metric: "Training throughput", System: "FlashAttention-2", Value: "225 TFLOPs/s", IsProposed: false},
		{Dataset: "ImageNet", Metric: "Latency", System: "ModelA", Value: "1.05 s", IsProposed: true},
	}
	if s := scoreResults(gold, gotWrong); s != 0.0 {
		t.Fatalf("scoreResults(gold, gotWrong) = %.4f, want 0.0", s)
	}
}

func TestRescoreReportOfflineAndLegacyGuard(t *testing.T) {
	requireBilingualPapers(t)
	ds, err := LoadDataset("../datasets/bilingual_arxiv/gold_cards.json")
	if err != nil {
		t.Fatalf("LoadDataset: %v", err)
	}
	// paper 5 is arxiv-2407.18940 (LitSearch) whose chunk prose explicitly mentions LitSearch, recall@5, and 74.8%.
	sub := &Dataset{Papers: []AnnotatedPaper{ds.Papers[5]}}

	savedPath := filepath.Join(t.TempDir(), "saved.json")
	outPath := filepath.Join(t.TempDir(), "rescored.json")
	card := sub.Papers[0].Gold
	card.Results = []extract.ResultItem{
		{
			Task:       "scientific paper retrieval",
			Dataset:    "LitSearch",
			Metric:     "R@5",
			System:     "GritLM-7B",
			Value:      "74.8%",
			Unit:       "%",
			IsProposed: false,
		},
	}
	resKey := extract.ComputeStableKey(card.Results[0].Task, card.Results[0].Dataset, card.Results[0].Metric, card.Results[0].System)
	card.Results[0].K = resKey

	var quoteFromPaper string
	for _, c := range sub.Papers[0].Chunks {
		low := strings.ToLower(c.Text)
		if strings.Contains(low, "litsearch") && strings.Contains(low, "recall@5") && strings.Contains(c.Text, "74.8%") {
			quoteFromPaper = c.Text
			break
		}
	}
	if quoteFromPaper == "" {
		t.Fatalf("expected LitSearch paper chunks to contain GritLM recall@5 74.8%% quote")
	}

	initial := &EvalReport{
		Provider: "opencodego",
		Model:    "deepseek-v4.1-flash",
		Results: []PaperEvalResult{
			{
				ID:            sub.Papers[0].ID,
				Title:         sub.Papers[0].Title,
				DurationMS:    12345,
				ExtractedCard: &card,
				Evidence: []extract.Evidence{
					{
						Path:  extract.FormatKeyPath("results", resKey, ""),
						Quote: quoteFromPaper,
						Check: extract.CheckNoQuote, // stale tier; rescore should verify quote against paper chunks
					},
				},
			},
		},
	}
	if err := writeEvalReportAtomic(savedPath, initial); err != nil {
		t.Fatalf("writeEvalReportAtomic: %v", err)
	}

	rep, err := RescoreReport(sub, savedPath, outPath)
	if err != nil {
		t.Fatalf("RescoreReport: %v", err)
	}
	if rep.Papers != 1 || rep.Results[0].DurationMS != 12345 {
		t.Fatalf("unexpected rescored metadata: %+v", rep)
	}
	if got := rep.Results[0].FieldScores["results"]; got <= 0.0 {
		t.Fatalf("expected normalized results score > 0, got %v", got)
	}
	if rep.EvidenceResults.ValueInQuote != 1 || rep.EvidenceAll.Confirmed != 0 {
		t.Fatalf("expected offline rescore to promote result to value_in_quote without confirmed, got results=%+v all=%+v", rep.EvidenceResults, rep.EvidenceAll)
	}
	if _, err := os.Stat(outPath); err != nil {
		t.Fatalf("expected rescored file %s: %v", outPath, err)
	}

	// Legacy report without extractedCard must return a clear error rather than zeros.
	legacyPath := filepath.Join(t.TempDir(), "legacy.json")
	legacy := &EvalReport{
		Provider: "opencodego",
		Model:    "deepseek-v4.1-flash",
		Results: []PaperEvalResult{
			{ID: sub.Papers[0].ID, Title: sub.Papers[0].Title, FieldScores: map[string]float64{"results": 0}},
		},
	}
	if err := writeEvalReportAtomic(legacyPath, legacy); err != nil {
		t.Fatalf("write legacy: %v", err)
	}
	if _, err := RescoreReport(sub, legacyPath, ""); err == nil {
		t.Fatalf("expected error rescoring legacy report without extractedCard")
	}
}

func TestListFieldScoringPartialCreditAndOrderIndependence(t *testing.T) {
	gold := extract.PaperCard{
		Contributions: []extract.ContributionItem{
			{Text: "Proposes Self-Knowledge Distillation across dense and sparse retrieval heads."},
			{Text: "Constructs large multilingual training pairs across 100 languages."},
		},
		Methods: []extract.MethodItem{
			{Name: "Supervised SimCSE", Description: "Contrastive learning with Japanese NLI pairs."},
			{Name: "M3-Embedding (Dense)", Description: "Dense retrieval embedding vector."},
		},
		Datasets: []extract.DatasetItem{
			{Name: "MIRACL", Role: "both"},
			{Name: "MultiLongDoc", Role: "eval"},
		},
		Keywords: []string{"sentence embeddings", "multilingual retrieval"},
	}

	// Reordered, abbreviated, role-adjacent ("eval" vs "both"), and near-paraphrase items
	// must receive smooth partial credit instead of collapsing at binary cliffs.
	gotReordered := extract.PaperCard{
		Contributions: []extract.ContributionItem{
			{Text: "Trains models on multilingual corpora covering over 100 languages."},
			{Text: "Applies self-knowledge distillation to unify dense and sparse retrieval."},
		},
		Methods: []extract.MethodItem{
			{Name: "M3-Embedding", Description: "Unified embedding model."},
			{Name: "sup-simcse-ja-base", Description: "Contrastive learning on Japanese NLI pairs."},
		},
		Datasets: []extract.DatasetItem{
			{Name: "MLDR", Role: "eval"},
			{Name: "MIRACL", Role: "eval"},
		},
		Keywords: []string{"japanese sentence embeddings", "retrieval"},
	}

	scores := scorePaperCard(gold, gotReordered)
	if scores["contributions"] <= 0.45 {
		t.Fatalf("expected contributions partial credit > 0.45 for reordered paraphrases, got %.3f", scores["contributions"])
	}
	if scores["methods"] <= 0.50 {
		t.Fatalf("expected methods partial credit > 0.50 for M3-Embedding + sup-simcse, got %.3f", scores["methods"])
	}
	if scores["datasets"] < 0.85 {
		t.Fatalf("expected datasets >= 0.85 for MLDR alias + MIRACL eval/both, got %.3f", scores["datasets"])
	}
	if scores["keywords"] <= 0.40 {
		t.Fatalf("expected keywords partial credit > 0.40, got %.3f", scores["keywords"])
	}

	// Unrelated items must still score 0.0.
	gotUnrelated := extract.PaperCard{
		Contributions: []extract.ContributionItem{{Text: "Quantum cryptography hardware acceleration."}},
		Methods:       []extract.MethodItem{{Name: "Kalman Filter"}},
		Datasets:      []extract.DatasetItem{{Name: "ImageNet", Role: "train"}},
		Keywords:      []string{"robotics"},
	}
	zeroScores := scorePaperCard(gold, gotUnrelated)
	for _, f := range []string{"contributions", "methods", "datasets", "keywords"} {
		if zeroScores[f] != 0.0 {
			t.Fatalf("unrelated %s = %.3f, want 0.0", f, zeroScores[f])
		}
	}
}

func TestScoreResultsAdversarialFalsePositives(t *testing.T) {
	cases := []struct {
		name string
		gold []extract.ResultItem
		got  []extract.ResultItem
		want float64
	}{
		{
			name: "wrong_dataset_same_system_and_value",
			gold: []extract.ResultItem{{Dataset: "ImageNet", Metric: "Accuracy", System: "OurModel", Value: "89.5%", IsProposed: true}},
			got:  []extract.ResultItem{{Dataset: "MSCOCO", Metric: "Accuracy", System: "OurModel", Value: "89.5%", IsProposed: true}},
			want: 0.0,
		},
		{
			name: "ratio_0_4265_vs_0_4265_percent",
			gold: []extract.ResultItem{{Dataset: "JaFIn", Metric: "Weighted Accuracy", System: "LLM-jp", Value: "0.4265", Unit: "", IsProposed: true}},
			got:  []extract.ResultItem{{Dataset: "JaFIn", Metric: "Weighted Accuracy", System: "LLM-jp", Value: "0.4265%", Unit: "%", IsProposed: true}},
			want: 0.0,
		},
		{
			name: "unitless_vs_concrete_unit_gb",
			gold: []extract.ResultItem{{Dataset: "Bench", Metric: "Peak Memory", System: "SysA", Value: "100", Unit: "GB", IsProposed: true}},
			got:  []extract.ResultItem{{Dataset: "Bench", Metric: "Peak Memory", System: "SysA", Value: "100", Unit: "", IsProposed: true}},
			want: 0.0,
		},
		{
			name: "conflicting_split_fraction_in_parens",
			gold: []extract.ResultItem{{Dataset: "OpenML-CC18 (100% labeled, control)", Metric: "Error", System: "SCARF", Value: "12.0", IsProposed: true}},
			got:  []extract.ResultItem{{Dataset: "OpenML-CC18 (25% labeled, control)", Metric: "Error", System: "SCARF", Value: "12.0", IsProposed: true}},
			want: 0.0,
		},
		{
			name: "valid_ratio_0_895_vs_89_5_percent",
			gold: []extract.ResultItem{{Dataset: "OpenML-CC18", Metric: "Accuracy", System: "SCARF", Value: "89.5%", Unit: "%", IsProposed: true}},
			got:  []extract.ResultItem{{Dataset: "OpenML-CC18", Metric: "Accuracy", System: "SCARF", Value: "0.895", Unit: "", IsProposed: true}},
			want: 1.0,
		},
		{
			name: "valid_omitted_percent_above_1",
			gold: []extract.ResultItem{{Dataset: "NQ", Metric: "Recall@5", System: "GritLM", Value: "74.8%", Unit: "%", IsProposed: true}},
			got:  []extract.ResultItem{{Dataset: "NQ", Metric: "Recall@5", System: "GritLM", Value: "74.8", Unit: "", IsProposed: true}},
			want: 1.0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := scoreResults(tc.gold, tc.got); got != tc.want {
				t.Fatalf("scoreResults(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestDatasetRoleConflictPenalty(t *testing.T) {
	gold := []extract.DatasetItem{{Name: "ImageNet", Role: "train"}}
	gotMismatch := []extract.DatasetItem{{Name: "ImageNet", Role: "eval"}}
	if s := scoreDatasets(gold, gotMismatch); s != 0.0 {
		t.Fatalf("train vs eval dataset role must score 0.0 (below threshold), got %v", s)
	}
	gotBoth := []extract.DatasetItem{{Name: "ImageNet", Role: "both"}}
	if s := scoreDatasets(gold, gotBoth); s <= 0.5 || s >= 1.0 {
		t.Fatalf("train vs both dataset role should receive partial credit in (0.5, 1.0), got %v", s)
	}
}

func TestCJKFirstChunkUTF8MidRuneSlice(t *testing.T) {
	p := AnnotatedPaper{
		ID:    "cjk-1",
		Title: "中文论文测试",
		Chunks: []AnnotatedChunk{{
			SectionPath: "Abstract",
			Text:        "本研究は日本語の大規模言語モデルに対して金融特化型の指示チューニングを行い、評価データセット上で従来手法を大きく上回る性能を確認した。",
		}},
	}
	raw := testCompletionPayloadForPaper(p)
	var decoded struct {
		Evidence []struct {
			Path  string `json:"path"`
			Quote string `json:"quote"`
		} `json:"evidence"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if len(decoded.Evidence) != 1 || !utf8.ValidString(decoded.Evidence[0].Quote) || strings.ContainsRune(decoded.Evidence[0].Quote, '\ufffd') {
		t.Fatalf("invalid UTF-8 quote from testCompletionPayloadForPaper: %+v", decoded.Evidence)
	}
}

func TestResultEvidenceRollupPerItem(t *testing.T) {
	ev := []extract.Evidence{
		{Path: "tldr", Check: extract.CheckQuoteFound},
		{Path: "results[k=ds|acc|sys|90%|1].dataset", Check: extract.CheckQuoteFound},
		{Path: "results[k=ds|acc|sys|90%|1].metric", Check: extract.CheckQuoteFound},
		{Path: "results[k=ds|acc|sys|90%|1].system", Check: extract.CheckQuoteFound},
		{Path: "results[k=ds|acc|sys|90%|1].value", Check: extract.CheckValueInQuote},
	}
	allChecks, resultChecks := summarizeEvidenceChecks(ev)
	if allChecks[extract.CheckQuoteFound] != 4 || allChecks[extract.CheckValueInQuote] != 1 {
		t.Fatalf("unexpected allChecks rollup: %+v", allChecks)
	}
	if resultChecks[extract.CheckValueInQuote] != 1 || resultChecks[extract.CheckQuoteFound] != 0 {
		t.Fatalf("expected 1 rolled-up value_in_quote and 0 quote_found in resultChecks, got %+v", resultChecks)
	}
}

func TestEvalExtractPrivacyGatesAndPrivatePaper(t *testing.T) {
	// Non-loopback ollama / openai-compatible must fail without AllowNonLoopback.
	for _, tc := range []struct {
		provider string
		baseURL  string
	}{
		{"ollama", "https://ollama.example.com"},
		{"openai-compatible", "https://llm.example.com/v1"},
	} {
		_, _, err := buildLLMClient(tc.provider, EvalOptions{
			Provider:         tc.provider,
			BaseURL:          tc.baseURL,
			APIKey:           "test-key",
			AllowNonLoopback: false,
		}, nil)
		if err == nil || !errors.Is(err, privacy.ErrNonLoopbackUnconfirmed) {
			t.Fatalf("provider=%s expected ErrNonLoopbackUnconfirmed, got %v", tc.provider, err)
		}
	}

	// Private paper with non-loopback endpoint must fail with privacy.ErrPrivatePaper
	// before making any remote network call.
	ds := smallTestDataset(t, 1)
	ds.Papers[0].Private = true
	rep, err := EvaluateDataset(context.Background(), ds, EvalOptions{
		Provider:         "openai-compatible",
		BaseURL:          "https://llm.example.com/v1",
		Model:            "test-model",
		APIKey:           "test-key",
		AllowNonLoopback: true,
		PaperTimeout:     5 * time.Second,
		RetryBackoff:     time.Millisecond,
	})
	if err != nil {
		t.Fatalf("EvaluateDataset should record paper error, got %v", err)
	}
	if rep.FailedPapers != 1 || len(rep.Results) != 1 || !strings.Contains(rep.Results[0].Error, extract.ErrPrivatePaperRemote.Error()) {
		t.Fatalf("expected failed private paper with ErrPrivatePaperRemote, got rep=%+v", rep)
	}
}

// requireBilingualPapers skips tests that need the local-only parsed paper
// texts behind gold_cards.json (not committed; rebuild with
// eval/datasets/bilingual_arxiv/fetch_pdfs.py then parse_pdfs.go).
func requireBilingualPapers(t *testing.T) {
	t.Helper()
	files, _ := filepath.Glob("../datasets/bilingual_arxiv/papers/*.json")
	if len(files) == 0 {
		t.Skip("bilingual_arxiv papers/ not present (local-only third-party texts); see eval/datasets/bilingual_arxiv/README.md to rebuild")
	}
}

package main

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

const realDatasetPath = "testdata/papers_real.json"

var realWS = regexp.MustCompile(`\s+`)

func normWS(s string) string { return strings.TrimSpace(realWS.ReplaceAllString(s, " ")) }

// TestRealDatasetShapeAndGoldProvenance checks the 20 real-paper dataset loads
// through paper_file, has real-length chunks, and that every non-empty gold
// item cites a quote that occurs verbatim (whitespace-normalised) in the
// parsed text on the recorded page.
func TestRealDatasetShapeAndGoldProvenance(t *testing.T) {
	requireRealDataset(t)
	ds, err := LoadDataset(realDatasetPath)
	if err != nil {
		t.Fatalf("LoadDataset: %v", err)
	}
	if len(ds.Papers) != 20 {
		t.Fatalf("papers = %d, want 20 (spec 10.7)", len(ds.Papers))
	}
	seenArxiv := map[string]bool{}
	for _, p := range ds.Papers {
		if p.ArXivID == "" || seenArxiv[p.ArXivID] {
			t.Fatalf("%s: missing or duplicate arxiv_id %q", p.ID, p.ArXivID)
		}
		seenArxiv[p.ArXivID] = true

		var chars int
		for _, c := range p.Chunks {
			chars += len(c.Text)
		}
		if chars < 15000 {
			t.Fatalf("%s: only %d chars of text, expected real paper length", p.ID, chars)
		}

		have := map[string]bool{}
		for _, g := range p.GoldEvidence {
			have[g.Path] = true
			if !quoteOnPage(p, g) {
				t.Errorf("%s %s: gold quote not found on page %d: %.80q", p.ID, g.Path, g.PageStart, g.Quote)
			}
		}
		need := []string{}
		if p.Gold.TLDR != "" {
			need = append(need, "tldr")
		}
		if p.Gold.ResearchProblem != "" {
			need = append(need, "research_problem")
		}
		if p.Gold.CodeURL != "" {
			need = append(need, "code_url")
		}
		for i := range p.Gold.Contributions {
			need = append(need, fmt.Sprintf("contributions[%d]", i))
		}
		for i := range p.Gold.Methods {
			need = append(need, fmt.Sprintf("methods[%d]", i))
		}
		for i := range p.Gold.Datasets {
			need = append(need, fmt.Sprintf("datasets[%d]", i))
		}
		for i := range p.Gold.Results {
			need = append(need, fmt.Sprintf("results[%d]", i))
		}
		for i := range p.Gold.Limitations {
			need = append(need, fmt.Sprintf("limitations[%d]", i))
		}
		for i := range p.Gold.FutureWork {
			need = append(need, fmt.Sprintf("future_work[%d]", i))
		}
		for _, path := range need {
			if !have[path] {
				t.Errorf("%s: gold item %s has no gold_evidence", p.ID, path)
			}
		}
	}
}

func quoteOnPage(p AnnotatedPaper, g GoldEvidence) bool {
	q := normWS(g.Quote)
	var window []string
	for _, c := range p.Chunks {
		if c.PageStart == g.PageStart || c.PageEnd == g.PageStart {
			window = append(window, normWS(c.Text))
		}
	}
	return strings.Contains(strings.Join(window, " "), q)
}

// TestRealDatasetOracleReplay runs the whole harness (seed real-length chunks,
// multi-segment splitting, schema validation, evidence anchoring, scoring) in
// replay mode with the gold oracle. A perfect model must score ~1.0 on every
// field and never reach "confirmed".
func TestRealDatasetOracleReplay(t *testing.T) {
	requireRealDataset(t)
	ds, err := LoadDataset(realDatasetPath)
	if err != nil {
		t.Fatalf("LoadDataset: %v", err)
	}
	rep, err := EvaluateDataset(context.Background(), ds, EvalOptions{Provider: "replay"})
	if err != nil {
		t.Fatalf("EvaluateDataset: %v", err)
	}
	if rep.FailedPapers != 0 || rep.SucceededPapers != 20 {
		for _, r := range rep.Results {
			if r.Error != "" {
				t.Logf("%s failed: %s", r.ID, r.Error)
			}
		}
		t.Fatalf("succeeded=%d failed=%d, want 20/0", rep.SucceededPapers, rep.FailedPapers)
	}
	if rep.MacroAccuracy < 0.99 {
		for _, f := range rep.Fields {
			t.Logf("field %-16s %.3f", f.Field, f.Score)
		}
		for _, r := range rep.Results {
			if r.MeanScore < 0.99 {
				t.Logf("%s mean %.3f scores=%v", r.ID, r.MeanScore, r.FieldScores)
			}
		}
		t.Fatalf("oracle macro accuracy %.3f, want >= 0.99", rep.MacroAccuracy)
	}
	if rep.EvidenceAll.Confirmed != 0 {
		t.Fatalf("automatic checks must not confirm: %+v", rep.EvidenceAll)
	}
	if rep.EvidenceAll.NoQuote != 0 {
		t.Fatalf("oracle evidence should always anchor, got no_quote=%d (%+v)", rep.EvidenceAll.NoQuote, rep.EvidenceAll)
	}
	var wantResults int
	for _, p := range ds.Papers {
		wantResults += len(p.Gold.Results)
	}
	if rep.EvidenceResults.Total != wantResults {
		t.Fatalf("result evidence items = %d, want %d", rep.EvidenceResults.Total, wantResults)
	}
	// value_in_quote needs the value AND the metric and dataset phrases inside one
	// quote, so table-row citations often stay at quote_found even for a perfect
	// model. Every result quote must still anchor, and at least some must promote.
	if got := rep.EvidenceResults.QuoteFound + rep.EvidenceResults.ValueInQuote; got != wantResults {
		t.Fatalf("results anchored (quote_found+value_in_quote) = %d/%d (%+v)", got, wantResults, rep.EvidenceResults)
	}
	if rep.EvidenceResults.ValueInQuote == 0 {
		t.Fatalf("expected some result rows to reach value_in_quote on real-length text: %+v", rep.EvidenceResults)
	}
}

// TestOracleResponseRequiresEvidence keeps replay mode honest: a paper with no
// recorded response and no gold evidence must fail, not silently score 1.0.
func TestOracleResponseRequiresEvidence(t *testing.T) {
	if _, err := OracleResponse(AnnotatedPaper{ID: "x"}); err == nil {
		t.Fatal("OracleResponse without gold_evidence must error")
	}
}

// requireRealDataset skips tests that need the local-only 20-paper dataset
// (parsed third-party text, not committed). Rebuild it from the PDFs of the
// arXiv ids listed in the dataset with eval/datasets/bilingual_arxiv/parse_pdfs.go.
func requireRealDataset(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(realDatasetPath); err != nil {
		t.Skip("testdata/papers_real.json not present (local-only third-party texts)")
	}
}

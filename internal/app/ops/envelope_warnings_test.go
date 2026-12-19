package ops_test

import (
	"context"
	"encoding/json/v2"
	"os"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/discover"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/testkit"
)

func warningCodes(ws []errs.Warning) []errs.Code {
	out := make([]errs.Code, 0, len(ws))
	for _, w := range ws {
		out = append(out, w.Code)
	}
	return out
}

func findWarning(ws []errs.Warning, code errs.Code) (errs.Warning, bool) {
	for _, w := range ws {
		if w.Code == code {
			return w, true
		}
	}
	return errs.Warning{}, false
}

// Without an embedder, paper.search and passage.search fall back to keyword search and say so with a
// semanticUnavailable warning that carries the reason (spec 11.3 M-I-20).
func TestSearchEmitsSemanticUnavailable(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	reg := newSearchTestRegistry(t, seeded)
	ctx := context.Background()
	owner := localOwnerCaller()

	res, err := reg.Invoke(ctx, owner, "paper.search", mustMarshal(t, ops.PaperSearchIn{Query: "Transformer"}))
	if err != nil {
		t.Fatalf("paper.search: %v", err)
	}
	var out ops.PaperSearchOut
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatal(err)
	}
	w, ok := findWarning(out.Warnings, errs.CodeSemanticUnavailable)
	if !ok {
		t.Fatalf("paper.search warnings = %v, want semanticUnavailable", warningCodes(out.Warnings))
	}
	if r, _ := w.Details["reason"].(string); r == "" {
		t.Fatalf("semanticUnavailable details = %v, want a reason", w.Details)
	}
	if _, ok := findWarning(out.Warnings, errs.CodeIndexBuilding); ok {
		t.Fatalf("indexBuilding without a re-embedding run: %v", warningCodes(out.Warnings))
	}

	// When per-library indexing.semantic_enabled is false, paper.search must not emit semanticUnavailable.
	if _, err := seeded.DB.Writer().ExecContext(ctx, `
		INSERT INTO settings(key, value) VALUES ('indexing.semantic_enabled', 'false')
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`); err != nil {
		t.Fatalf("disable indexing.semantic_enabled: %v", err)
	}
	resNoSem, err := reg.Invoke(ctx, owner, "paper.search", mustMarshal(t, ops.PaperSearchIn{Query: "Transformer"}))
	if err != nil {
		t.Fatalf("paper.search semantic_enabled=false: %v", err)
	}
	var outNoSem ops.PaperSearchOut
	if err := json.Unmarshal(resNoSem.JSON, &outNoSem); err != nil {
		t.Fatal(err)
	}
	if _, ok := findWarning(outNoSem.Warnings, errs.CodeSemanticUnavailable); ok {
		t.Fatalf("indexing.semantic_enabled=false must not emit semanticUnavailable: %v", warningCodes(outNoSem.Warnings))
	}
	if _, err := seeded.DB.Writer().ExecContext(ctx, `
		INSERT INTO settings(key, value) VALUES ('indexing.semantic_enabled', 'true')
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`); err != nil {
		t.Fatalf("restore indexing.semantic_enabled: %v", err)
	}

	res, err = reg.Invoke(ctx, owner, "paper.related", mustMarshal(t, ops.PaperRelatedIn{Paper: op.Selector{ID: seeded.Papers[0].Paper.ID}}))
	if err != nil {
		t.Fatalf("paper.related: %v", err)
	}
	var rout ops.PaperRelatedOut
	if err := json.Unmarshal(res.JSON, &rout); err != nil {
		t.Fatal(err)
	}
	if _, ok := findWarning(rout.Warnings, errs.CodeSemanticUnavailable); !ok {
		t.Fatalf("paper.related warnings = %v, want semanticUnavailable", warningCodes(rout.Warnings))
	}
}

// While a re-embedding run for a new model is in progress the fallback is reported as indexBuilding
// with the progress, not as semanticUnavailable.
func TestSearchEmitsIndexBuilding(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	srch, err := search.New(seeded.DB.Reader(), search.Options{LibraryDir: seeded.LibraryDir})
	if err != nil {
		t.Fatalf("search.New: %v", err)
	}
	reg := op.NewRegistry()
	if err := ops.RegisterSearch(reg, ops.SearchDeps{
		Searcher:      srch,
		DB:            seeded.DB,
		LibraryDir:    seeded.LibraryDir,
		IndexBuilding: func(context.Context) (bool, int) { return true, 42 },
	}); err != nil {
		t.Fatalf("RegisterSearch: %v", err)
	}
	res, err := reg.Invoke(context.Background(), localOwnerCaller(), "paper.search", mustMarshal(t, ops.PaperSearchIn{Query: "Transformer"}))
	if err != nil {
		t.Fatalf("paper.search: %v", err)
	}
	var out ops.PaperSearchOut
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatal(err)
	}
	w, ok := findWarning(out.Warnings, errs.CodeIndexBuilding)
	if !ok {
		t.Fatalf("warnings = %v, want indexBuilding", warningCodes(out.Warnings))
	}
	if pct, _ := w.Details["percent"].(float64); pct != 42 {
		t.Fatalf("indexBuilding details = %v, want percent 42", w.Details)
	}
	if _, ok := findWarning(out.Warnings, errs.CodeSemanticUnavailable); ok {
		t.Fatalf("both indexBuilding and semanticUnavailable emitted: %v", warningCodes(out.Warnings))
	}

	// An explicit keyword-only request is not a degradation caused by an index run, and the page
	// still uses the single {data, nextCursor, total, warnings} envelope.
	var raw map[string]any
	if err := json.Unmarshal(res.JSON, &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"data", "warnings"} {
		if _, ok := raw[k]; !ok {
			t.Fatalf("paper.search output lacks %q: %s", k, res.JSON)
		}
	}
	for _, k := range []string{"items", "semanticAvailable", "degradedReason", "hasMore", "truncated"} {
		if _, ok := raw[k]; ok {
			t.Fatalf("paper.search output still has legacy %q: %s", k, res.JSON)
		}
	}
}

type partialDiscoverBackend struct{}

func (partialDiscoverBackend) ListSources() []ops.DiscoverSourceInfo {
	return []ops.DiscoverSourceInfo{{Name: model.DiscoverSourceArXiv, Enabled: true}}
}

func (partialDiscoverBackend) Search(context.Context, discover.Query, []string) (discover.Response, error) {
	return discover.Response{
		Results: []discover.Result{{Title: "Survivor", DOI: "10.1/survivor", Sources: []string{model.DiscoverSourceArXiv}}},
		Providers: []model.DiscoverProviderStatus{
			{Source: model.DiscoverSourceArXiv, Status: model.ProviderStatusOK, Count: 1},
			{Source: "openalex", Status: model.ProviderStatusRateLimited, ErrorClass: model.ErrTransient, Error: "429"},
			{Source: "dblp", Status: model.ProviderStatusDisabled},
		},
	}, nil
}

// A failed or rate-limited source yields partialResults with per-source detail; a disabled one does not.
func TestDiscoverSearchEmitsPartialResults(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	cache := ops.NewDiscoverCache(1024, 15*time.Minute, time.Now)
	reg := op.NewRegistry()
	if err := ops.RegisterDiscover(reg, ops.DiscoverDeps{Discover: partialDiscoverBackend{}, DB: seeded.DB, Cache: cache}); err != nil {
		t.Fatalf("RegisterDiscover: %v", err)
	}
	res, err := reg.Invoke(context.Background(), onlineOwnerCaller(), "discover.search", mustMarshal(t, ops.DiscoverSearchIn{Keywords: "x"}))
	if err != nil {
		t.Fatalf("discover.search: %v", err)
	}
	var out ops.DiscoverSearchOut
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Data) != 1 {
		t.Fatalf("data = %d rows, want 1", len(out.Data))
	}
	w, ok := findWarning(out.Warnings, errs.CodePartialResults)
	if !ok {
		t.Fatalf("warnings = %v, want partialResults", warningCodes(out.Warnings))
	}
	srcs, _ := w.Details["sources"].([]any)
	if len(srcs) != 1 {
		t.Fatalf("partialResults sources = %v, want exactly the rate-limited one", w.Details["sources"])
	}
	first, _ := srcs[0].(map[string]any)
	if first["source"] != "openalex" || first["status"] != model.ProviderStatusRateLimited {
		t.Fatalf("partialResults source detail = %v", first)
	}
}

// paper.get-content joins the spec 11.3 envelope: a token/budget cap reports
// truncatedByBudget in warnings when truncated, and an untruncated response carries none.
func TestPaperGetContentEmitsTruncatedByBudget(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	reg := newSearchTestRegistry(t, seeded)
	ctx := context.Background()
	owner := localOwnerCaller()
	paperID := seeded.Papers[0].Paper.ID

	var fullSize int
	get := func(in ops.PaperGetContentIn) ops.PaperGetContentOut {
		t.Helper()
		res, err := reg.Invoke(ctx, owner, "paper.get-content", mustMarshal(t, in))
		if err != nil {
			t.Fatalf("paper.get-content: %v", err)
		}
		fullSize = len(res.JSON)
		var out ops.PaperGetContentOut
		if err := json.Unmarshal(res.JSON, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	full := get(ops.PaperGetContentIn{Paper: op.Selector{ID: paperID}, Pages: "1-3"})
	if len(full.Warnings) != 0 || full.Truncated {
		t.Fatalf("untruncated paper.get-content warnings = %v truncated=%v, want none", warningCodes(full.Warnings), full.Truncated)
	}

	cut := get(ops.PaperGetContentIn{Paper: op.Selector{ID: paperID}, Pages: "1-3", Budget: op.Budget{MaxBytes: fullSize - 40}})
	if !cut.Truncated {
		t.Fatalf("a budget just under the full page did not truncate: len=%d", len(cut.Text))
	}
	if _, ok := findWarning(cut.Warnings, errs.CodeTruncatedByBudget); !ok {
		t.Fatalf("truncated paper.get-content warnings = %v, want truncatedByBudget", warningCodes(cut.Warnings))
	}
}

// The list operations declare the envelope warnings slot in the published contract (spec 11.3).
func TestListOpContractsDeclareWarnings(t *testing.T) {
	raw, err := os.ReadFile("../../../contracts/ops.lock.json")
	if err != nil {
		t.Fatal(err)
	}
	var lock struct {
		Operations []struct {
			Name         string `json:"name"`
			OutputSchema struct {
				Properties map[string]any `json:"properties"`
			} `json:"outputSchema"`
		} `json:"operations"`
	}
	if err := json.Unmarshal(raw, &lock); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"sync-conflict.list": false, "extraction.list": false}
	for _, o := range lock.Operations {
		if _, ok := want[o.Name]; !ok {
			continue
		}
		if _, has := o.OutputSchema.Properties["warnings"]; !has {
			t.Errorf("%s output schema has no warnings property", o.Name)
		}
		want[o.Name] = true
	}
	for name, seen := range want {
		if !seen {
			t.Errorf("%s missing from contracts/ops.lock.json", name)
		}
	}
}

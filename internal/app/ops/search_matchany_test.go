package ops_test

import (
	"context"
	"encoding/json/v2"
	"reflect"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/testkit"
)

// A plain multi-word keyword query with no hits offers "match any word"; asking for it reruns the
// query with OR and names the terms each result matched. Default semantics stay untouched.
func TestSearchMatchAny(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	reg := newSearchTestRegistry(t, seeded)
	ctx := context.Background()
	owner := localOwnerCaller()

	paper := func(in ops.PaperSearchIn) ops.PaperSearchOut {
		t.Helper()
		in.DisableSemantic = true
		res, err := reg.Invoke(ctx, owner, "paper.search", mustMarshal(t, in))
		if err != nil {
			t.Fatalf("paper.search: %v", err)
		}
		var out ops.PaperSearchOut
		if err := json.Unmarshal(res.JSON, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// Default path: zero hits, and the offer names the words.
	out := paper(ops.PaperSearchIn{Query: "Transformer zebrafish"})
	if len(out.Data) != 0 {
		t.Fatalf("default AND search returned %d hits, want 0", len(out.Data))
	}
	if want := []string{"Transformer", "zebrafish"}; !reflect.DeepEqual(out.MatchAnyTerms, want) {
		t.Fatalf("MatchAnyTerms = %v, want %v", out.MatchAnyTerms, want)
	}

	// No word matches anywhere: relaxing would find nothing, so it is not offered.
	out = paper(ops.PaperSearchIn{Query: "qqxvnotword wwzkunknown"})
	if len(out.Data) != 0 || len(out.MatchAnyTerms) != 0 {
		t.Fatalf("zero-hit OR offered anyway: items=%d terms=%v", len(out.Data), out.MatchAnyTerms)
	}

	// Asked for: OR semantics, each hit lists only the terms it matched.
	out = paper(ops.PaperSearchIn{Query: "Transformer zebrafish", MatchAny: true})
	if len(out.Data) == 0 {
		t.Fatal("match-any search returned no hits")
	}
	for _, it := range out.Data {
		if !reflect.DeepEqual(it.MatchedTerms, []string{"Transformer"}) {
			t.Fatalf("MatchedTerms = %v, want [Transformer]", it.MatchedTerms)
		}
	}
	if len(out.MatchAnyTerms) != 0 {
		t.Fatalf("a relaxed answer must not offer relaxing again: %v", out.MatchAnyTerms)
	}

	// Phrases, explicit boolean and a single word are never offered or relaxed.
	for _, q := range []string{`"Transformer zebrafish"`, "Transformer -attention", "zebrafish"} {
		out = paper(ops.PaperSearchIn{Query: q, MatchAny: true})
		if len(out.MatchAnyTerms) != 0 {
			t.Errorf("%q: offered %v", q, out.MatchAnyTerms)
		}
		for _, it := range out.Data {
			if len(it.MatchedTerms) != 0 {
				t.Errorf("%q: unexpectedly relaxed, matched %v", q, it.MatchedTerms)
			}
		}
	}
}

// The match-any suggestion is part of the response, so it counts toward budget.maxBytes.
func TestSearchMatchAnySuggestionCountsTowardBudget(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	seedSearchFulltext(t, seeded)
	reg := newSearchTestRegistry(t, seeded)
	ctx := context.Background()
	owner := localOwnerCaller()

	invoke := func(maxBytes int) ([]byte, error) {
		res, err := reg.Invoke(ctx, owner, "paper.search", mustMarshal(t, ops.PaperSearchIn{
			Query: "Transformer zebrafish", DisableSemantic: true, Budget: op.Budget{MaxBytes: maxBytes},
		}))
		if err != nil {
			return nil, err
		}
		return res.JSON, nil
	}
	full, err := invoke(0)
	if err != nil {
		t.Fatalf("unbudgeted search: %v", err)
	}
	if _, err := invoke(len(full)); err != nil {
		t.Fatalf("budget equal to the full response must fit: %v", err)
	}
	if out, err := invoke(len(full) - 1); err == nil {
		t.Fatalf("budget below the suggestion-inclusive size returned %d bytes instead of budget_too_small", len(out))
	}
}

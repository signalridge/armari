package ops_test

import (
	"sort"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/testkit"
)

// TestLibraryBrowseOpsOn10kPapers is the §13.1 / G2 regression guard for the
// ops the library window runs on every sort, filter and sidebar refresh. The
// bound is deliberately generous (a loaded CI machine must not flake); the log
// lines carry the real numbers and the benchmark below gives profile-grade ones.
func TestLibraryBrowseOpsOn10kPapers(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 10,000 papers")
	}
	if raceEnabled {
		t.Skip("latency bounds are meaningless under the race detector")
	}
	seeded := testkit.NewLibrary(t, testkit.LibraryConfig{
		NumPapers:           10_000,
		AttachmentsPerPaper: 1,
		WithTags:            true,
		WithCollections:     true,
	})
	reg := newTestRegistry(t, seeded)
	owner := localOwnerCaller()
	colID := seeded.Collections[0].ID

	cases := []struct {
		name string
		op   string
		in   any
	}{
		{"list/all/added", "paper.list", ops.PaperListIn{Page: op.Page{Limit: 50}}},
		{"list/all/title", "paper.list", ops.PaperListIn{Sort: "titleAsc", Page: op.Page{Limit: 50}}},
		{"list/all/year", "paper.list", ops.PaperListIn{Sort: "yearDesc", Page: op.Page{Limit: 50}}},
		{"list/all/rating", "paper.list", ops.PaperListIn{Sort: "ratingDesc", Page: op.Page{Limit: 50}}},
		{"list/tag", "paper.list", ops.PaperListIn{Scope: op.Scope{Filter: `tag:"ml"`}, Page: op.Page{Limit: 50}}},
		{"list/collection", "paper.list", ops.PaperListIn{Scope: op.Scope{Collection: &op.CollectionScope{ID: colID}, Recursive: true}, Page: op.Page{Limit: 50}}},
		{"list/unread", "paper.list", ops.PaperListIn{Scope: op.Scope{Filter: "is:unread"}, Page: op.Page{Limit: 50}}},
		{"list/filter-rating-pdf", "paper.list", ops.PaperListIn{Scope: op.Scope{Filter: "rating:>=4 has:pdf"}, Page: op.Page{Limit: 50}}},
		{"counts", "paper.counts", ops.PaperCountsIn{}},
	}
	const runs = 15
	const bound = 400 * time.Millisecond
	for _, c := range cases {
		durs := make([]time.Duration, 0, runs)
		for i := 0; i < runs; i++ {
			t0 := time.Now()
			if _, err := invokeOp[map[string]any](t, reg, owner, c.op, c.in); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			durs = append(durs, time.Since(t0))
		}
		sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
		p50, p95 := durs[runs/2], durs[runs*95/100]
		t.Logf("%-24s p50=%-10s p95=%s", c.name, p50.Round(10*time.Microsecond), p95.Round(10*time.Microsecond))
		if p95 > bound {
			t.Errorf("%s p95 %s exceeds %s on 10,000 papers", c.name, p95, bound)
		}
	}
}

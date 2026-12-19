package search

import (
	"math"
	"testing"
)

func TestFuseWeightedPaperRRF_ConsensusBeatsSingleLegTop1(t *testing.T) {
	// Without artificial top-1 bonus, a 4-leg consensus paper ranked #4 across
	// meta/body/vec/L2 MUST beat a noisy single-leg #1 body hit.
	lists := []weightedPaperList{
		{weight: rrfWeightMeta, ids: []string{"p-m1", "p-m2", "p-m3", "p-consensus"}},
		{weight: rrfWeightBody, ids: []string{"p-noisy-body", "p-b2", "p-b3", "p-consensus", "p-consensus"}}, // dup ignored
		{weight: rrfWeightVec, ids: []string{"p-v1", "p-v2", "p-v3", "p-consensus"}},
		{weight: rrfWeightL2, ids: []string{"p-l1", "p-l2", "p-l3", "p-consensus"}},
	}
	scores, order := fuseWeightedPaperRRF(lists...)
	wantConsensus := (rrfWeightMeta + rrfWeightBody + rrfWeightVec + rrfWeightL2) / (rrfK + 4)
	if math.Abs(scores["p-consensus"]-wantConsensus) > 1e-12 {
		t.Fatalf("score(p-consensus) = %v, want %v", scores["p-consensus"], wantConsensus)
	}
	wantNoisy := rrfWeightBody / (rrfK + 1)
	if math.Abs(scores["p-noisy-body"]-wantNoisy) > 1e-12 {
		t.Fatalf("score(p-noisy-body) = %v, want %v", scores["p-noisy-body"], wantNoisy)
	}
	if scores["p-consensus"] <= scores["p-noisy-body"] {
		t.Fatalf("4-leg consensus (%v) failed to beat single-leg body #1 (%v)", scores["p-consensus"], scores["p-noisy-body"])
	}
	if len(order) == 0 || order[0] != "p-m1" {
		t.Fatalf("unexpected first-seen order: %v", order)
	}
}

func TestMergeBodyRankHits_DedupAndTieBreak(t *testing.T) {
	andHits := []paperRankHit{{paperID: "p1"}, {paperID: "p2"}}
	nearHits := []paperRankHit{{paperID: "p2"}, {paperID: "p3"}}
	merged := mergeBodyRankHits(andHits, nearHits)
	// Both p1 and p2 have bestRank=1; p2 appears in BOTH AND and NEAR so p2 wins tie-break.
	if len(merged) != 3 || merged[0] != "p2" || merged[1] != "p1" || merged[2] != "p3" {
		t.Fatalf("mergeBodyRankHits = %v, want [p2 p1 p3]", merged)
	}
}

package ops_test

import (
	"testing"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/event"
)

// idlessPaperEvents drains sub without coalescing and counts ID-less paper
// envelopes: the public "refresh" hints remote viewers rely on.
func idlessPaperEvents(sub *event.Subscription) int {
	n := 0
	for {
		select {
		case env := <-sub.C():
			if env.Domain == event.DomainPaper && len(env.IDs) == 0 && !env.Private {
				n++
			}
		default:
			return n
		}
	}
}

// A paper that turns private (or a public paper that is purged) classifies as
// private once committed, so its own event never reaches remote viewers; they
// must still get a refresh hint. An ordinary edit of a private paper must not.
func TestPrivacyToggleAndPurgeSendRemoteRefreshHint(t *testing.T) {
	h := newFullHarness(t, harnessOpts{})
	owner := localOwnerCaller()
	sub := h.Events.Subscribe(64)
	defer sub.Close()

	p, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Toggle Me", DOI: "10.5555/toggle", Status: "ok"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	idlessPaperEvents(sub) // discard creation noise

	if _, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.update", map[string]any{
		"selector": map[string]any{"id": p.ID}, "private": true, "expectedRevision": p.Revision,
	}); err != nil {
		t.Fatalf("make private: %v", err)
	}
	if got := idlessPaperEvents(sub); got != 1 {
		t.Fatalf("public->private produced %d ID-less public hints, want 1", got)
	}

	cur, gerr := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.get", map[string]any{"selector": map[string]any{"id": p.ID}})
	if gerr != nil {
		t.Fatalf("get: %v", gerr)
	}
	if _, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.update", map[string]any{
		"selector": map[string]any{"id": p.ID}, "title": "Edited while private", "expectedRevision": cur.Revision,
	}); err != nil {
		t.Fatalf("edit private: %v", err)
	}
	if got := idlessPaperEvents(sub); got != 0 {
		t.Fatalf("editing a private paper produced %d ID-less public hints, want 0", got)
	}

	// Purge: a public paper vs a private one.
	pub, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: "Purge Public", DOI: "10.5555/pp", Status: "ok"})
	if err != nil {
		t.Fatalf("create public: %v", err)
	}
	for _, id := range []string{pub.ID, p.ID} {
		if _, err := invokeOp[ops.PaperDeleteOut](t, h.Reg, owner, "paper.delete", map[string]any{"scope": map[string]any{"ids": []string{id}}}); err != nil {
			t.Fatalf("delete %s: %v", id, err)
		}
	}
	idlessPaperEvents(sub)
	if _, err := invokeOp[ops.PaperPurgeOut](t, h.Reg, owner, "paper.purge", map[string]any{"selector": map[string]any{"id": p.ID}}); err != nil {
		t.Fatalf("purge private: %v", err)
	}
	if got := idlessPaperEvents(sub); got != 0 {
		t.Fatalf("purging a private paper produced %d hints, want 0", got)
	}
	if _, err := invokeOp[ops.PaperPurgeOut](t, h.Reg, owner, "paper.purge", map[string]any{"selector": map[string]any{"id": pub.ID}}); err != nil {
		t.Fatalf("purge public: %v", err)
	}
	if got := idlessPaperEvents(sub); got != 1 {
		t.Fatalf("purging a public paper produced %d hints, want 1", got)
	}
}

// paper.merge removes the source and may leave a private survivor. When any
// public paper vanishes from remote view that way, no public event says so
// (both ids classify private afterwards), so a refresh hint goes out; merges
// among private papers, and merges with a public survivor, send none.
func TestPaperMergeSendsRemoteRefreshHintWhenSurvivorIsPrivate(t *testing.T) {
	cases := []struct {
		name                 string
		keepPrivate, srcPriv bool
		take                 []string
		wantHint             int
	}{
		{"public into public", false, false, nil, 0},
		{"public source into private keep", true, false, nil, 1},
		{"private source into public keep", false, true, nil, 0},
		{"private into private", true, true, nil, 0},
		{"public keep inherits private from source", false, true, []string{"private"}, 1},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newFullHarness(t, harnessOpts{})
			owner := localOwnerCaller()
			mk := func(title, doi string, private bool) ops.PaperGetOut {
				p, err := invokeOp[ops.PaperGetOut](t, h.Reg, owner, "paper.create", ops.PaperCreateIn{Title: title, DOI: doi, Status: "ok"})
				if err != nil {
					t.Fatalf("create %s: %v", title, err)
				}
				if private {
					if _, err := h.DB.Writer().ExecContext(t.Context(), `UPDATE papers SET private = 1 WHERE id = ?`, p.ID); err != nil {
						t.Fatalf("set private: %v", err)
					}
				}
				return p
			}
			keep := mk("Keep", "10.5555/keep"+string(rune('a'+i)), tc.keepPrivate)
			src := mk("Source", "10.5555/src"+string(rune('a'+i)), tc.srcPriv)
			sub := h.Events.Subscribe(64)
			defer sub.Close()
			plan, err := invokeOp[ops.PaperMergeOut](t, h.Reg, owner, "paper.merge", ops.PaperMergeIn{
				WriteOpts: ops.WriteOpts{DryRun: true}, KeepID: keep.ID, SourceID: src.ID, TakeFromSource: tc.take,
			})
			if err != nil {
				t.Fatalf("merge dry run: %v", err)
			}
			idlessPaperEvents(sub)
			if _, err := invokeOp[ops.PaperMergeOut](t, h.Reg, owner, "paper.merge", ops.PaperMergeIn{
				WriteOpts: ops.WriteOpts{PlanToken: plan.PlanToken}, KeepID: keep.ID, SourceID: src.ID, TakeFromSource: tc.take,
			}); err != nil {
				t.Fatalf("merge: %v", err)
			}
			if got := idlessPaperEvents(sub); got != tc.wantHint {
				t.Fatalf("merge produced %d ID-less public hints, want %d", got, tc.wantHint)
			}
		})
	}
}

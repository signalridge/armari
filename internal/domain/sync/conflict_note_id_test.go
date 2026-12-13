package sync

import (
	"testing"
)

// TestSync_DeterministicConflictNoteIDIdempotent verifies that re-running
// mergeNotes on the same conflicting note inputs (e.g. after a post-push,
// pre-Import crash) produces the exact same conflict-copy note ID and never
// duplicates the conflict-copy note.
func TestSync_DeterministicConflictNoteIDIdempotent(t *testing.T) {
	t.Parallel()
	base := map[string]SyncNote{
		"n1": {ID: "n1", PaperID: "p1", BodyMD: "base body", CreatedAt: 100, UpdatedAt: 100},
	}
	local := map[string]SyncNote{
		"n1": {ID: "n1", PaperID: "p1", BodyMD: "local edit", CreatedAt: 100, UpdatedAt: 200},
	}
	remote := map[string]SyncNote{
		"n1": {ID: "n1", PaperID: "p1", BodyMD: "remote edit", CreatedAt: 100, UpdatedAt: 300},
	}

	first, _, err := mergeNotes("p1", base, local, remote, "devB", "devA", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 {
		t.Fatalf("expected 2 notes after first merge, got %d: %+v", len(first), first)
	}

	// Simulate post-push pre-Import crash: remote now has `first` (winner + conflict copy),
	// while local still has `local` and base is still `base`.
	second, _, err := mergeNotes("p1", base, local, first, "devB", "devA", 2000)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 2 {
		t.Fatalf("re-merging against already-committed conflict copy duplicated notes: got %d, want 2 (%+v)", len(second), second)
	}
	for id, n1 := range first {
		n2, ok := second[id]
		if !ok || n1.BodyMD != n2.BodyMD || n1.UpdatedAt != n2.UpdatedAt {
			t.Fatalf("note %s differed across idempotent re-merge: first=%+v second=%+v", id, n1, n2)
		}
	}
}

package files

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/model"
)

// TestApplyCheckUpdatesSkipsRelinkedAttachment interleaves a relink between
// collecting check updates (which see the file gone, so missing) and applying
// them: the guarded UPDATE must not flip the relinked row back to missing.
func TestApplyCheckUpdatesSkipsRelinkedAttachment(t *testing.T) {
	ctx := context.Background()
	db, libDir := openTestDB(t)
	u, _ := uuid.NewV7()
	pid := u.String()
	insertTestPaper(t, db, pid, 1, nil)
	srcDir := t.TempDir()
	att, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    pid,
		Role:       RoleMain,
		SourcePath: writeSampleFile(t, srcDir, "a.pdf", []byte("%PDF-1.7\nold\n")),
		Meta:       NameMeta{Title: "Cas Paper"},
	})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	abs, _ := ResolvePath(*att, libDir)
	if err := os.Remove(abs); err != nil {
		t.Fatalf("remove: %v", err)
	}

	// The slow phase: the check reads the row and decides "missing".
	results, updates, err := CollectCheckUpdates(ctx, db, libDir)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if len(updates) != 1 || updates[0].NewState != model.StateMissing {
		t.Fatalf("updates = %+v, want one missing update", updates)
	}

	// Meanwhile the user relinks the attachment to a new file.
	relinked, err := RelinkAttachment(ctx, db, libDir, att.ID, writeSampleFile(t, srcDir, "b.pdf", []byte("%PDF-1.7\nnew\n")))
	if err != nil {
		t.Fatalf("relink: %v", err)
	}
	if relinked.SHA256 == att.SHA256 {
		t.Fatal("relink did not change sha256")
	}

	var applied []int
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		var e error
		applied, e = ApplyCheckUpdatesTx(ctx, tx, updates)
		return e
	}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(applied) != 0 {
		t.Fatalf("applied = %v, want none", applied)
	}
	_ = results
	got, err := GetAttachment(ctx, db, att.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != model.StateOK || got.Path != relinked.Path || got.SHA256 != relinked.SHA256 {
		t.Fatalf("relinked row clobbered: %+v want path %q sha %q state ok", got, relinked.Path, relinked.SHA256)
	}
}

// TestResetUnappliedAndCheckOneGuard covers the skipped-result reset (which keeps
// PapersChanged accurate) and the compare-and-set guard in the single-row path.
func TestResetUnappliedAndCheckOneGuard(t *testing.T) {
	ctx := context.Background()
	db, libDir := openTestDB(t)
	u, _ := uuid.NewV7()
	pid := u.String()
	insertTestPaper(t, db, pid, 1, nil)
	srcDir := t.TempDir()
	att, err := Import(ctx, db, libDir, ImportOptions{
		PaperID:    pid,
		Role:       RoleMain,
		SourcePath: writeSampleFile(t, srcDir, "a.pdf", []byte("%PDF-1.7\nold\n")),
		Meta:       NameMeta{Title: "Cas Paper"},
	})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	abs, _ := ResolvePath(*att, libDir)
	if err := os.Remove(abs); err != nil {
		t.Fatal(err)
	}

	results, updates, err := CollectCheckUpdates(ctx, db, libDir)
	if err != nil || len(updates) != 1 {
		t.Fatalf("collect = %v, %+v", err, updates)
	}
	if results[0].NewState != model.StateMissing {
		t.Fatalf("pre-reset NewState = %q", results[0].NewState)
	}
	ResetUnapplied(results, updates, nil)
	if results[0].NewState != results[0].OldState {
		t.Fatalf("skipped result not reset: %+v", results[0])
	}
	results[0].NewState = model.StateMissing
	ResetUnapplied(results, updates, []int{0})
	if results[0].NewState != model.StateMissing {
		t.Fatalf("applied result must keep NewState: %+v", results[0])
	}

	// Single-row path: stale snapshot (att) vs a relinked row.
	relinked, err := RelinkAttachment(ctx, db, libDir, att.ID, writeSampleFile(t, srcDir, "b.pdf", []byte("%PDF-1.7\nnew\n")))
	if err != nil {
		t.Fatalf("relink: %v", err)
	}
	res := checkOneWithTx(ctx, db, libDir, *att)
	if res.Error != nil {
		t.Fatalf("checkOneWithTx: %v", res.Error)
	}
	if res.NewState != res.OldState {
		t.Fatalf("skipped single-row result not reset: %+v", res)
	}
	got, err := GetAttachment(ctx, db, att.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != model.StateOK || got.Path != relinked.Path || got.SHA256 != relinked.SHA256 {
		t.Fatalf("relinked row clobbered: %+v", got)
	}
}

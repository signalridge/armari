package files

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/model"
)

func stageTestOpts(paperID, src string) ImportOptions {
	return ImportOptions{PaperID: paperID, SourcePath: src, Meta: NameMeta{Title: "Staged", Fallback: "staged"}}
}

func pendingFilesUnder(t *testing.T, libDir string) (pending, final []string) {
	t.Helper()
	_ = filepath.WalkDir(filepath.Join(libDir, "papers"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if strings.HasSuffix(p, PendingSuffix) {
				pending = append(pending, p)
			} else {
				final = append(final, p)
			}
		}
		return nil
	})
	return pending, final
}

// A staged attachment keeps its final path absent until Publish, and the
// pending file reserves the name so a second stage gets a different one.
func TestStageAttachmentPublishAndReservation(t *testing.T) {
	_, libDir := openTestDB(t)
	src := writeSampleFile(t, t.TempDir(), "a.pdf", []byte("%PDF-1.4\nstage"))
	paperID := uuid.NewString()

	s1, err := StageAttachment(libDir, stageTestOpts(paperID, src), nil)
	if err != nil {
		t.Fatalf("stage 1: %v", err)
	}
	s2, err := StageAttachment(libDir, stageTestOpts(paperID, src), nil)
	if err != nil {
		t.Fatalf("stage 2: %v", err)
	}
	if s1.Att.Path == s2.Att.Path {
		t.Fatalf("pending file did not reserve its name: both got %q", s1.Att.Path)
	}
	pending, final := pendingFilesUnder(t, libDir)
	if len(pending) != 2 || len(final) != 0 {
		t.Fatalf("before publish: pending=%v final=%v", pending, final)
	}
	if err := s1.Publish(); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if err := s1.Publish(); err != nil {
		t.Fatalf("second publish must be a no-op: %v", err)
	}
	s2.Discard(libDir)
	pending, final = pendingFilesUnder(t, libDir)
	if len(pending) != 0 || len(final) != 1 {
		t.Fatalf("after publish+discard: pending=%v final=%v", pending, final)
	}
}

func TestStageHooksFailureLeavesNothing(t *testing.T) {
	_, libDir := openTestDB(t)
	src := writeSampleFile(t, t.TempDir(), "a.pdf", []byte("%PDF-1.4\nhook"))
	boom := errors.New("boom")
	for name, hooks := range map[string]*StageHooks{
		"after-copy":     {AfterCopy: func() error { return boom }},
		"after-readback": {AfterReadback: func() error { return boom }},
	} {
		if _, err := StageAttachment(libDir, stageTestOpts(uuid.NewString(), src), hooks); !errors.Is(err, boom) {
			t.Fatalf("%s: err=%v, want boom", name, err)
		}
		pending, final := pendingFilesUnder(t, libDir)
		if len(pending)+len(final) != 0 {
			t.Fatalf("%s: leftover files pending=%v final=%v", name, pending, final)
		}
		if _, err := os.Stat(src); err != nil {
			t.Fatalf("%s: source lost: %v", name, err)
		}
	}
}

// A committed row whose publish never happened is completed by the file check;
// a pending file with the wrong hash is not published.
func TestCheckCompletesPendingPublishAndSweepRemovesOrphans(t *testing.T) {
	db, libDir := openTestDB(t)
	ctx := context.Background()
	src := writeSampleFile(t, t.TempDir(), "a.pdf", []byte("%PDF-1.4\nrecover"))
	paperID := uuid.NewString()
	insertTestPaper(t, db, paperID, 1, nil)

	staged, err := StageAttachment(libDir, stageTestOpts(paperID, src), nil)
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if err := CreateAttachment(ctx, db, *staged.Att); err != nil {
		t.Fatalf("create attachment: %v", err)
	}
	// Orphan: staged by an import that never committed.
	orphan, err := StageAttachment(libDir, stageTestOpts(paperID, src), nil)
	if err != nil {
		t.Fatalf("stage orphan: %v", err)
	}
	orphanAbs := filepath.Join(libDir, filepath.FromSlash(orphan.Att.Path)) + PendingSuffix

	// A young orphan survives the grace period (a live import may own it).
	if n, err := SweepOrphanPending(ctx, db, libDir, time.Hour); err != nil || n != 0 {
		t.Fatalf("sweep within grace removed %d (err=%v)", n, err)
	}

	res, err := CheckAllStates(ctx, db, libDir)
	if err != nil {
		t.Fatalf("CheckAllStates: %v", err)
	}
	if len(res) != 1 || res[0].NewState != model.StateOK {
		t.Fatalf("check result=%+v, want ok", res)
	}
	finalAbs := filepath.Join(libDir, filepath.FromSlash(staged.Att.Path))
	if _, err := os.Stat(finalAbs); err != nil {
		t.Fatalf("pending copy not published: %v", err)
	}
	if _, err := os.Stat(finalAbs + PendingSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending file still present: %v", err)
	}

	// Simulate the crash of the importing process: it no longer owns the file.
	unmarkLivePending(orphanAbs)
	// Past the grace period the orphan (no row) is removed, the row's file stays.
	n, err := SweepOrphanPending(ctx, db, libDir, 0)
	if err != nil || n != 1 {
		t.Fatalf("sweep removed %d (err=%v), want 1", n, err)
	}
	if _, err := os.Stat(orphanAbs); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan pending still present: %v", err)
	}
	if _, err := os.Stat(finalAbs); err != nil {
		t.Fatalf("published file removed by sweep: %v", err)
	}
}

func TestRecoverPendingPublishRejectsHashMismatch(t *testing.T) {
	dir := t.TempDir()
	final := filepath.Join(dir, "x.pdf")
	if err := os.WriteFile(final+PendingSuffix, []byte("%PDF-1.4\ncorrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if recoverPendingPublish(final, "00") {
		t.Fatal("published a pending file whose hash does not match the row")
	}
	if _, err := os.Stat(final); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("final must stay absent: %v", err)
	}
}

// The sweep must not remove the pending file of an in-flight import even when it
// is older than the grace period (clock jump, sleeping laptop).
func TestSweepSkipsLivePendingPath(t *testing.T) {
	db, libDir := openTestDB(t)
	ctx := context.Background()
	src := writeSampleFile(t, t.TempDir(), "a.pdf", []byte("%PDF-1.4\nlive"))
	staged, err := StageAttachment(libDir, stageTestOpts(uuid.NewString(), src), nil)
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if n, err := SweepOrphanPending(ctx, db, libDir, 0); err != nil || n != 0 {
		t.Fatalf("sweep removed a live pending file: n=%d err=%v", n, err)
	}
	staged.Discard(libDir)
	if pending, _ := pendingFilesUnder(t, libDir); len(pending) != 0 {
		t.Fatalf("discard left %v", pending)
	}
	// Discard also prunes the now-empty paper and shard directories (N2).
	if entries, _ := os.ReadDir(filepath.Join(libDir, "papers")); len(entries) != 0 {
		t.Fatalf("empty shard directories not pruned: %v", entries)
	}
}

// Publish treats "pending already renamed to final by a concurrent check" as
// success, and the check re-stats after a lost recovery race (N1).
func TestPublishAfterConcurrentRecoveryAndRestat(t *testing.T) {
	_, libDir := openTestDB(t)
	src := writeSampleFile(t, t.TempDir(), "a.pdf", []byte("%PDF-1.4\nrace"))
	staged, err := StageAttachment(libDir, stageTestOpts(uuid.NewString(), src), nil)
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	finalAbs := filepath.Join(libDir, filepath.FromSlash(staged.Att.Path))
	if !recoverPendingPublish(finalAbs, staged.Att.SHA256) {
		t.Fatal("recovery should publish the verified pending copy")
	}
	if recoverPendingPublish(finalAbs, staged.Att.SHA256) {
		t.Fatal("second recovery has nothing to publish")
	}
	if err := staged.Publish(); err != nil {
		t.Fatalf("publish after concurrent recovery must succeed: %v", err)
	}
	state, _, _, err := CheckAttachmentState(context.Background(), *staged.Att, libDir)
	if err != nil || state != model.StateOK {
		t.Fatalf("state=%q err=%v, want ok", state, err)
	}
}

package sync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestReplayMaterializationJournal_FailsClosedOnUnreadableFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0000 readability semantics are Unix-specific")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses chmod 0000 read checks")
	}
	t.Parallel()
	ctx := context.Background()

	shaHex := func(data []byte) string {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}

	seedJournal := func(t *testing.T, db interface {
		WithTx(context.Context, func(*sql.Tx) error) error
	}, remoteID, stageDir string, plan MaterializationPlan) {
		t.Helper()
		raw, err := json.Marshal(plan)
		if err != nil {
			t.Fatalf("marshal plan: %v", err)
		}
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO sync_materialization_journal (remote_id, revision, stage_dir, plan_json, created_at)
				VALUES (?, ?, ?, ?, ?)
				ON CONFLICT(remote_id) DO UPDATE SET plan_json = excluded.plan_json, stage_dir = excluded.stage_dir
			`, remoteID, plan.Revision, stageDir, string(raw), time.Now().UnixMilli())
			return err
		}); err != nil {
			t.Fatalf("seed journal: %v", err)
		}
	}

	journalRowCount := func(t *testing.T, r *sql.DB, remoteID string) int {
		t.Helper()
		var n int
		if err := r.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_materialization_journal WHERE remote_id = ?`, remoteID).Scan(&n); err != nil {
			t.Fatalf("count journal rows: %v", err)
		}
		return n
	}

	t.Run("unreadable local target file is not overwritten and journal is retained", func(t *testing.T) {
		t.Parallel()
		db, libDir := openSyncTestDB(t)
		paperID := newUUIDv7(t)
		relPath := path.Join(PaperRelDir(paperID), "paper.pdf")
		dstPath := filepath.Join(libDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			t.Fatalf("mkdir target dir: %v", err)
		}

		// Use >1024 bytes as well to ensure both pointer probe and hash probe fail closed.
		localEdited := append([]byte("%PDF-1.4\nexternally-edited-unreadable-file\n"), bytes.Repeat([]byte("x"), 2048)...)
		if err := os.WriteFile(dstPath, localEdited, 0o600); err != nil {
			t.Fatalf("write local target: %v", err)
		}
		if err := os.Chmod(dstPath, 0o000); err != nil {
			t.Fatalf("chmod 0000 target: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(dstPath, 0o600) })

		stageDir := t.TempDir()
		stagedBytes := []byte("%PDF-1.4\nremote-replacement\n%%EOF\n")
		stagedPath := filepath.Join(stageDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(stagedPath), 0o755); err != nil {
			t.Fatalf("mkdir staged dir: %v", err)
		}
		if err := os.WriteFile(stagedPath, stagedBytes, 0o600); err != nil {
			t.Fatalf("write staged: %v", err)
		}

		seedJournal(t, db, "rem-unreadable-dst", stageDir, MaterializationPlan{
			Revision: "rev-unreadable-dst",
			Copies: []MaterializationCopy{{
				TargetRel:      relPath,
				StagedRel:      relPath,
				ExpectedSHA256: shaHex(stagedBytes),
			}},
		})

		if err := ReplayMaterializationJournal(ctx, db, "rem-unreadable-dst", libDir); err == nil {
			t.Fatal("ReplayMaterializationJournal succeeded on unreadable target file, want error")
		}
		if n := journalRowCount(t, db.Reader(), "rem-unreadable-dst"); n != 1 {
			t.Fatalf("journal row count = %d, want 1 (retained for retry)", n)
		}

		if err := os.Chmod(dstPath, 0o600); err != nil {
			t.Fatalf("restore perms: %v", err)
		}
		got, err := os.ReadFile(dstPath)
		if err != nil {
			t.Fatalf("read restored target: %v", err)
		}
		if !bytes.Equal(got, localEdited) {
			t.Fatalf("unreadable local target file was overwritten!")
		}
	})

	t.Run("unreadable existing conflict copy is not overwritten and journal is retained", func(t *testing.T) {
		t.Parallel()
		db, libDir := openSyncTestDB(t)
		paperID := newUUIDv7(t)
		relPath := path.Join(PaperRelDir(paperID), "paper.pdf")
		dstPath := filepath.Join(libDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			t.Fatalf("mkdir target dir: %v", err)
		}

		localEdited := []byte("%PDF-1.4\nexternally-edited-readable\n%%EOF\n")
		localSHA := shaHex(localEdited)
		if err := os.WriteFile(dstPath, localEdited, 0o600); err != nil {
			t.Fatalf("write local target: %v", err)
		}

		conflictRel := ConflictPathForExternalFile(relPath, localSHA)
		conflictPath := filepath.Join(libDir, filepath.FromSlash(conflictRel))
		existingConflict := []byte("%PDF-1.4\nprecious-earlier-conflict-copy\n%%EOF\n")
		if err := os.WriteFile(conflictPath, existingConflict, 0o600); err != nil {
			t.Fatalf("write existing conflict copy: %v", err)
		}
		if err := os.Chmod(conflictPath, 0o000); err != nil {
			t.Fatalf("chmod 0000 conflict copy: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(conflictPath, 0o600) })

		stageDir := t.TempDir()
		stagedBytes := []byte("%PDF-1.4\nremote-update\n%%EOF\n")
		stagedPath := filepath.Join(stageDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(stagedPath), 0o755); err != nil {
			t.Fatalf("mkdir staged dir: %v", err)
		}
		if err := os.WriteFile(stagedPath, stagedBytes, 0o600); err != nil {
			t.Fatalf("write staged: %v", err)
		}

		seedJournal(t, db, "rem-unreadable-conflict", stageDir, MaterializationPlan{
			Revision: "rev-unreadable-conflict",
			Copies: []MaterializationCopy{{
				TargetRel:      relPath,
				StagedRel:      relPath,
				ExpectedSHA256: shaHex(stagedBytes),
			}},
		})

		if err := ReplayMaterializationJournal(ctx, db, "rem-unreadable-conflict", libDir); err == nil {
			t.Fatal("ReplayMaterializationJournal succeeded over unreadable conflict copy, want error")
		}
		if n := journalRowCount(t, db.Reader(), "rem-unreadable-conflict"); n != 1 {
			t.Fatalf("journal row count = %d, want 1 (retained for retry)", n)
		}

		if err := os.Chmod(conflictPath, 0o600); err != nil {
			t.Fatalf("restore conflict perms: %v", err)
		}
		gotConflict, err := os.ReadFile(conflictPath)
		if err != nil {
			t.Fatalf("read conflict copy: %v", err)
		}
		if !bytes.Equal(gotConflict, existingConflict) {
			t.Fatalf("existing unreadable conflict copy was overwritten!")
		}
		gotTarget, err := os.ReadFile(dstPath)
		if err != nil {
			t.Fatalf("read target: %v", err)
		}
		if !bytes.Equal(gotTarget, localEdited) {
			t.Fatalf("original target file was overwritten despite failed conflict preservation!")
		}
	})

	t.Run("unreadable file in RemoveFiles fails closed and retains journal", func(t *testing.T) {
		t.Parallel()
		db, libDir := openSyncTestDB(t)
		paperID := newUUIDv7(t)
		relPath := path.Join(PaperRelDir(paperID), "paper.pdf")
		dstPath := filepath.Join(libDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			t.Fatalf("mkdir target dir: %v", err)
		}

		localBytes := []byte("%PDF-1.4\nunreadable-file-to-remove\n%%EOF\n")
		if err := os.WriteFile(dstPath, localBytes, 0o600); err != nil {
			t.Fatalf("write target: %v", err)
		}
		if err := os.Chmod(dstPath, 0o000); err != nil {
			t.Fatalf("chmod 0000: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(dstPath, 0o600) })

		seedJournal(t, db, "rem-unreadable-rm", "", MaterializationPlan{
			Revision: "rev-unreadable-rm",
			RemoveFiles: []MaterializationRemoveFile{{
				Rel:            relPath,
				ExpectedSHA256: shaHex(localBytes),
			}},
		})

		if err := ReplayMaterializationJournal(ctx, db, "rem-unreadable-rm", libDir); err == nil {
			t.Fatal("ReplayMaterializationJournal succeeded on unreadable RemoveFiles entry, want error")
		}
		if n := journalRowCount(t, db.Reader(), "rem-unreadable-rm"); n != 1 {
			t.Fatalf("journal row count = %d, want 1 (retained for retry)", n)
		}
		if err := os.Chmod(dstPath, 0o600); err != nil {
			t.Fatalf("restore perms: %v", err)
		}
		got, err := os.ReadFile(dstPath)
		if err != nil || !bytes.Equal(got, localBytes) {
			t.Fatalf("unreadable file was removed or altered: err=%v", err)
		}
	})
}

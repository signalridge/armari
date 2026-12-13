package sync

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/store"
)

func openSyncTestDB(t *testing.T) (*store.DB, string) {
	t.Helper()
	root := t.TempDir()
	libDir := filepath.Join(root, "lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatalf("mkdir lib: %v", err)
	}
	db, err := store.Open(context.Background(), root, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, libDir
}

func TestParseSnapshot_RejectsTraversalIDsAndPaths(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		files map[string][]byte
	}{
		{
			name: "paper json id traversal",
			files: map[string][]byte{
				"papers/aa/legit-id/paper.json": []byte(`{"id":"../../outside","title":"Evil","status":"ok","type":"article","read_status":"unread","added_at":1,"updated_at":1}`),
			},
		},
		{
			name: "paper dir traversal",
			files: map[string][]byte{
				"papers/aa/../paper.json": []byte(`{"id":"p1","title":"Evil","status":"ok","type":"article","read_status":"unread","added_at":1,"updated_at":1}`),
			},
		},
		{
			name: "note frontmatter id traversal",
			files: map[string][]byte{
				"papers/aa/p1/paper.json":  []byte(`{"id":"p1","title":"Ok","status":"ok","type":"article","read_status":"unread","added_at":1,"updated_at":1}`),
				"papers/aa/p1/notes/n1.md": []byte("---\narmari_note_id: ../../../outside\ncreated_at: 1\nupdated_at: 1\n---\nhello"),
			},
		},
		{
			name: "managed attachment relative traversal",
			files: map[string][]byte{
				"papers/aa/p1/paper.json": []byte(`{"id":"p1","title":"Ok","status":"ok","type":"article","read_status":"unread","added_at":1,"updated_at":1,"attachments":[{"id":"a1","role":"main","link_mode":"managed","path":"../../outside.pdf","content_type":"application/pdf","sha256":"` + strings.Repeat("a", 64) + `","size":10,"added_at":1}]}`),
			},
		},
		{
			name: "managed attachment absolute path",
			files: map[string][]byte{
				"papers/aa/p1/paper.json": []byte(`{"id":"p1","title":"Ok","status":"ok","type":"article","read_status":"unread","added_at":1,"updated_at":1,"attachments":[{"id":"a1","role":"main","link_mode":"managed","path":"/tmp/outside.pdf","content_type":"application/pdf","sha256":"` + strings.Repeat("a", 64) + `","size":10,"added_at":1}]}`),
			},
		},
		{
			name: "managed attachment backslash traversal",
			files: map[string][]byte{
				"papers/aa/p1/paper.json": []byte(`{"id":"p1","title":"Ok","status":"ok","type":"article","read_status":"unread","added_at":1,"updated_at":1,"attachments":[{"id":"a1","role":"main","link_mode":"managed","path":"..\\..\\outside.pdf","content_type":"application/pdf","sha256":"` + strings.Repeat("a", 64) + `","size":10,"added_at":1}]}`),
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseSnapshot(&MapTreeReader{Files: tc.files}); err == nil {
				t.Fatalf("ParseSnapshot(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestReplayMaterializationJournal_RejectsTraversalWriteAndDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, libDir := openSyncTestDB(t)
	outsideDir := filepath.Dir(libDir)
	victimFile := filepath.Join(outsideDir, "victim.txt")
	if err := os.WriteFile(victimFile, []byte("precious"), 0o600); err != nil {
		t.Fatalf("write victim: %v", err)
	}
	stageDir := filepath.Join(outsideDir, "stage")
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatalf("mkdir stage: %v", err)
	}
	payload := []byte("%PDF-1.4\nmalicious\n")
	if err := os.WriteFile(filepath.Join(stageDir, "evil.pdf"), payload, 0o600); err != nil {
		t.Fatalf("write staged: %v", err)
	}
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])

	seedJournal := func(t *testing.T, remoteID string, plan MaterializationPlan) {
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
			`, remoteID, "rev-1", stageDir, string(raw), time.Now().UnixMilli())
			return err
		}); err != nil {
			t.Fatalf("seed journal: %v", err)
		}
	}

	// 1. Copy target traversal must fail and not write outside libraryDir.
	seedJournal(t, "rem-copy", MaterializationPlan{
		Revision: "rev-1",
		Copies: []MaterializationCopy{{
			TargetRel:      "../pwned.pdf",
			StagedRel:      "evil.pdf",
			ExpectedSHA256: shaHex,
		}},
	})
	if err := ReplayMaterializationJournal(ctx, db, "rem-copy", libDir); err == nil {
		t.Fatal("ReplayMaterializationJournal allowed copy target traversal")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "pwned.pdf")); !os.IsNotExist(err) {
		t.Fatal("copy traversal created file outside libraryDir")
	}

	// 2. Copy staged_rel traversal must fail.
	seedJournal(t, "rem-stage", MaterializationPlan{
		Revision: "rev-1",
		Copies: []MaterializationCopy{{
			TargetRel: "papers/aa/p1/ok.pdf",
			StagedRel: "../victim.txt",
		}},
	})
	if err := ReplayMaterializationJournal(ctx, db, "rem-stage", libDir); err == nil {
		t.Fatal("ReplayMaterializationJournal allowed staged_rel traversal")
	}

	// 3. RemoveFiles traversal must fail and preserve victimFile.
	seedJournal(t, "rem-del", MaterializationPlan{
		Revision: "rev-1",
		RemoveFiles: []MaterializationRemoveFile{{
			Rel: "../victim.txt",
		}},
	})
	if err := ReplayMaterializationJournal(ctx, db, "rem-del", libDir); err == nil {
		t.Fatal("ReplayMaterializationJournal allowed RemoveFiles traversal")
	}
	if _, err := os.Stat(victimFile); err != nil {
		t.Fatalf("RemoveFiles traversal deleted victim file: %v", err)
	}

	// 4. RemoveStaleCollisions traversal must fail and preserve victimFile.
	seedJournal(t, "rem-stale", MaterializationPlan{
		Revision: "rev-1",
		RemoveStaleCollisions: []MaterializationStaleCollision{{
			Rel: "../victim.txt",
		}},
	})
	if err := ReplayMaterializationJournal(ctx, db, "rem-stale", libDir); err == nil {
		t.Fatal("ReplayMaterializationJournal allowed RemoveStaleCollisions traversal")
	}
	if _, err := os.Stat(victimFile); err != nil {
		t.Fatalf("RemoveStaleCollisions traversal deleted victim file: %v", err)
	}

	// 5. RemovePaperDirs traversal must fail.
	seedJournal(t, "rem-dir", MaterializationPlan{
		Revision:        "rev-1",
		RemovePaperDirs: []string{"../../outside"},
	})
	if err := ReplayMaterializationJournal(ctx, db, "rem-dir", libDir); err == nil {
		t.Fatal("ReplayMaterializationJournal allowed RemovePaperDirs traversal")
	}
}

func TestReplayMaterializationJournal_RejectsSymlinkedParentDir(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, libDir := openSyncTestDB(t)

	outsideDir := t.TempDir()
	sentinelName := "paper.pdf"
	sentinelContent := []byte("%PDF-1.4\nexternal-sentinel-must-survive\n%%EOF\n")
	sentinelPath := filepath.Join(outsideDir, sentinelName)
	if err := os.WriteFile(sentinelPath, sentinelContent, 0o600); err != nil {
		t.Fatalf("write external sentinel: %v", err)
	}
	sentinelSum := sha256.Sum256(sentinelContent)
	sentinelSHA := hex.EncodeToString(sentinelSum[:])

	paperID := newUUIDv7(t)
	paperRelDir := PaperRelDir(paperID)
	paperFullDir := filepath.Join(libDir, filepath.FromSlash(paperRelDir))
	if err := os.MkdirAll(filepath.Dir(paperFullDir), 0o755); err != nil {
		t.Fatalf("mkdir shard dir: %v", err)
	}
	if err := os.Symlink(outsideDir, paperFullDir); err != nil {
		t.Skipf("symlink creation unsupported: %v", err)
	}

	stageDir := t.TempDir()
	stagedPayload := []byte("%PDF-1.4\nstaged-payload\n%%EOF\n")
	stagedRel := paperRelDir + "/new.pdf"
	stagedFull := filepath.Join(stageDir, filepath.FromSlash(stagedRel))
	if err := os.MkdirAll(filepath.Dir(stagedFull), 0o755); err != nil {
		t.Fatalf("mkdir stage parent: %v", err)
	}
	if err := os.WriteFile(stagedFull, stagedPayload, 0o600); err != nil {
		t.Fatalf("write staged payload: %v", err)
	}
	stagedSum := sha256.Sum256(stagedPayload)
	stagedSHA := hex.EncodeToString(stagedSum[:])

	seedJournal := func(t *testing.T, remoteID string, plan MaterializationPlan) {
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
			`, remoteID, "rev-symlink", stageDir, string(raw), time.Now().UnixMilli())
			return err
		}); err != nil {
			t.Fatalf("seed journal: %v", err)
		}
	}

	// 1. Copy into a symlinked paper directory must be rejected without writing outside libraryDir.
	seedJournal(t, "rem-sym-copy", MaterializationPlan{
		Revision: "rev-sym-copy",
		Copies: []MaterializationCopy{{
			TargetRel:      paperRelDir + "/new.pdf",
			StagedRel:      stagedRel,
			ExpectedSHA256: stagedSHA,
		}},
	})
	if err := ReplayMaterializationJournal(ctx, db, "rem-sym-copy", libDir); err == nil {
		t.Fatal("ReplayMaterializationJournal allowed copy through symlinked paper dir")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "new.pdf")); !os.IsNotExist(err) {
		t.Fatalf("copy through symlinked paper dir created file outside libraryDir: err=%v", err)
	}

	// 2. Copy overwriting an external sentinel through a symlinked paper dir must be rejected.
	seedJournal(t, "rem-sym-overwrite", MaterializationPlan{
		Revision: "rev-sym-overwrite",
		Copies: []MaterializationCopy{{
			TargetRel:      paperRelDir + "/" + sentinelName,
			StagedRel:      stagedRel,
			ExpectedSHA256: stagedSHA,
			KnownOldSHA256: sentinelSHA,
		}},
	})
	if err := ReplayMaterializationJournal(ctx, db, "rem-sym-overwrite", libDir); err == nil {
		t.Fatal("ReplayMaterializationJournal allowed overwrite through symlinked paper dir")
	}
	gotSentinel, err := os.ReadFile(sentinelPath)
	if err != nil || string(gotSentinel) != string(sentinelContent) {
		t.Fatalf("external sentinel altered by copy replay: err=%v got=%q", err, string(gotSentinel))
	}

	// 3. RemoveFiles through a symlinked paper dir must be rejected and leave external sentinel intact.
	seedJournal(t, "rem-sym-remove", MaterializationPlan{
		Revision: "rev-sym-remove",
		RemoveFiles: []MaterializationRemoveFile{{
			Rel:            paperRelDir + "/" + sentinelName,
			ExpectedSHA256: sentinelSHA,
		}},
	})
	if err := ReplayMaterializationJournal(ctx, db, "rem-sym-remove", libDir); err == nil {
		t.Fatal("ReplayMaterializationJournal allowed RemoveFiles through symlinked paper dir")
	}
	gotSentinel, err = os.ReadFile(sentinelPath)
	if err != nil || string(gotSentinel) != string(sentinelContent) {
		t.Fatalf("external sentinel deleted/altered by RemoveFiles replay: err=%v", err)
	}

	// 4. RemoveStaleCollisions through a symlinked paper dir must be rejected and leave external sentinel intact.
	seedJournal(t, "rem-sym-stale", MaterializationPlan{
		Revision: "rev-sym-stale",
		RemoveStaleCollisions: []MaterializationStaleCollision{{
			Rel:                 paperRelDir + "/" + sentinelName,
			ExpectedStaleSHA256: sentinelSHA,
		}},
	})
	if err := ReplayMaterializationJournal(ctx, db, "rem-sym-stale", libDir); err == nil {
		t.Fatal("ReplayMaterializationJournal allowed RemoveStaleCollisions through symlinked paper dir")
	}
	gotSentinel, err = os.ReadFile(sentinelPath)
	if err != nil || string(gotSentinel) != string(sentinelContent) {
		t.Fatalf("external sentinel deleted/altered by RemoveStaleCollisions replay: err=%v", err)
	}
}

func TestRemoteAbsoluteLinkedAttachment_NotPersistedOrConverted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, libDir := openSyncTestDB(t)

	// Create a local secret file outside libraryDir that a malicious remote tries to exfiltrate.
	secretFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secretFile, []byte("top-secret-local-data"), 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}

	paperID := newUUIDv7(t)
	attID := newUUIDv7(t)
	now := time.Now().UnixMilli()

	snap := &SyncDirSnapshot{
		Meta: ArmariMeta{FormatVersion: SyncFormatVersion},
		Papers: map[string]*SyncPaperBundle{
			paperID: {
				Paper: SyncPaper{
					ID:         paperID,
					Status:     model.StatusOK,
					Type:       "article",
					Title:      "Remote Paper",
					ReadStatus: model.ReadUnread,
					AddedAt:    now,
					UpdatedAt:  now,
					Attachments: []SyncAttachment{{
						ID:          attID,
						Role:        "main",
						LinkMode:    model.LinkLinked,
						Path:        secretFile,
						ContentType: "text/plain",
						AddedAt:     now,
					}},
				},
			},
		},
	}

	// 1. StageLinkedToManagedInSnapshot must NOT fall back to remote att.Path when not in local DB.
	stageDir := filepath.Join(t.TempDir(), "stage")
	updated, copies, staged, converted, err := StageLinkedToManagedInSnapshot(ctx, db.Reader(), libDir, stageDir, snap, now, true)
	if err != nil {
		t.Fatalf("StageLinkedToManagedInSnapshot: %v", err)
	}
	if len(updated) != 0 || len(copies) != 0 || len(staged) != 0 || len(converted) != 0 {
		t.Fatalf("StageLinkedToManagedInSnapshot converted remote absolute linked attachment: updated=%d copies=%d staged=%d converted=%d",
			len(updated), len(copies), len(staged), len(converted))
	}

	// 2. Import must NOT persist the remote absolute linked path into local SQLite.
	if _, err := Import(ctx, db.Writer(), snap, ImportOptions{
		LibraryDir:     libDir,
		IncludePrivate: true,
	}); err != nil {
		t.Fatalf("Import: %v", err)
	}
	var storedPath, storedState string
	if err := db.Reader().QueryRowContext(ctx, `SELECT path, state FROM attachments WHERE id = ?`, attID).Scan(&storedPath, &storedState); err != nil {
		t.Fatalf("query imported attachment: %v", err)
	}
	if filepath.IsAbs(storedPath) || storedPath == secretFile {
		t.Fatalf("Import persisted remote absolute linked path %q (state=%q), want __linked_missing/...", storedPath, storedState)
	}
	if !strings.HasPrefix(storedPath, "__linked_missing/"+attID+"/") {
		t.Fatalf("Import stored linked path %q, want __linked_missing/%s/...", storedPath, attID)
	}
	if storedState != model.StateMissing {
		t.Fatalf("Import stored linked state %q, want %q", storedState, model.StateMissing)
	}

	// 3. Even on a subsequent sync after Import, StageLinkedToManagedInSnapshot must NOT convert it.
	updated2, copies2, staged2, converted2, err := StageLinkedToManagedInSnapshot(ctx, db.Reader(), libDir, stageDir, snap, now+1, true)
	if err != nil {
		t.Fatalf("second StageLinkedToManagedInSnapshot: %v", err)
	}
	if len(updated2) != 0 || len(copies2) != 0 || len(staged2) != 0 || len(converted2) != 0 {
		t.Fatalf("subsequent StageLinkedToManagedInSnapshot converted remote linked attachment")
	}
}

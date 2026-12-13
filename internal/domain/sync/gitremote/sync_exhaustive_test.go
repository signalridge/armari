package gitremote

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
	"github.com/signalridge/armari/internal/platform/store"
)

func TestTombstone30DayRetentionAndPurgePropagation(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()
	remoteURL := synctest.NewBareGitRemote(t)

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clockA := baseTime
	clockB := baseTime

	devA := newTestDevice(t, "tomb-a")
	devB := newTestDevice(t, "tomb-b")
	devA.Engine.SetClockForTest(func() time.Time { return clockA })
	devB.Engine.SetClockForTest(func() time.Time { return clockB })

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true}, "")
	if err != nil {
		t.Fatalf("AddRemote A: %v", err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true}, "")
	if err != nil {
		t.Fatalf("AddRemote B: %v", err)
	}

	p1 := synctest.NewUUIDv7(t)
	p2 := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devA, p1, "Will Be Purged", baseTime.UnixMilli(), false, []byte("%PDF-1.4\np1\n%%EOF\n"))
	synctest.SeedPaperWithPDF(t, devA, p2, "Modified While Purged", baseTime.UnixMilli(), false, []byte("%PDF-1.4\np2\n%%EOF\n"))

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A1: %v", err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B1: %v", err)
	}

	// Device A soft-deletes both papers at day 0; syncs to B.
	delTS := baseTime.Add(1 * time.Minute).UnixMilli()
	clockA = baseTime.Add(2 * time.Minute)
	clockB = baseTime.Add(2 * time.Minute)
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = ?, updated_at = ? WHERE id IN (?, ?)`, delTS, delTS, p1, p2)
		return err
	}); err != nil {
		t.Fatalf("soft delete on A: %v", err)
	}
	resA2, err := devA.Engine.Sync(ctx, remA.ID)
	if err != nil {
		t.Fatalf("Sync A2: %v", err)
	}
	if resA2.PurgedTombstones != 0 {
		t.Fatalf("expected 0 purged tombstones on day 0, got %d", resA2.PurgedTombstones)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B2: %v", err)
	}

	// Confirm both papers still exist as tombstones on B.
	var tombCnt int
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE deleted_at IS NOT NULL`).Scan(&tombCnt); err != nil || tombCnt != 2 {
		t.Fatalf("expected 2 tombstones on B, got %d (err=%v)", tombCnt, err)
	}

	// Advance 31 days on Device A so tombstones expire; meanwhile on Device B (day 29),
	// user restores & edits p2 offline before syncing.
	clockA = baseTime.Add(31 * 24 * time.Hour)
	clockB = baseTime.Add(29 * 24 * time.Hour)

	restoreTS := clockB.UnixMilli()
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = NULL, title = 'Restored On B', updated_at = ? WHERE id = ?`, restoreTS, p2)
		return err
	}); err != nil {
		t.Fatalf("restore p2 on B: %v", err)
	}

	// A syncs on day 31 -> purges p1 and p2 from A and pushes deletion.
	resA3, err := devA.Engine.Sync(ctx, remA.ID)
	if err != nil {
		t.Fatalf("Sync A3: %v", err)
	}
	if resA3.PurgedTombstones != 2 {
		t.Fatalf("expected 2 purged tombstones on A day 31, got %d", resA3.PurgedTombstones)
	}
	if _, err := os.Stat(filepath.Join(devA.LibDir, filepath.FromSlash(armsync.PaperRelDir(p1)), "paper.json")); !os.IsNotExist(err) {
		t.Fatalf("expected p1 paper.json removed on A after tombstone purge, err=%v", err)
	}

	// B syncs: p1 (unchanged tombstone on B, purged on A) is deleted from B;
	// p2 (restored/modified on B, purged on A) survives via delete-vs-modify rule!
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B3: %v", err)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A4: %v", err)
	}

	for _, dev := range []*testDevice{devA, devB} {
		var p1Cnt int
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, p1).Scan(&p1Cnt); err != nil || p1Cnt != 0 {
			t.Fatalf("%s: expected p1 purged, got count=%d err=%v", dev.Name, p1Cnt, err)
		}
		var title string
		var delAt sql.NullInt64
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT title, deleted_at FROM papers WHERE id = ?`, p2).Scan(&title, &delAt); err != nil {
			t.Fatalf("%s: expected p2 restored and alive, err=%v", dev.Name, err)
		}
		if title != "Restored On B" || delAt.Valid {
			t.Fatalf("%s: p2 got (title=%q, deleted=%v), want ('Restored On B', false)", dev.Name, title, delAt.Valid)
		}
	}
}

func TestFlipPaperToPrivateRemovesRemoteTrackingButKeepsLocalPDF(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()
	remoteURL := synctest.NewBareGitRemote(t)

	devA := newTestDevice(t, "priv-a")
	devB := newTestDevice(t, "priv-b")
	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true}, "")
	if err != nil {
		t.Fatalf("AddRemote A: %v", err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true}, "")
	if err != nil {
		t.Fatalf("AddRemote B: %v", err)
	}

	pID := synctest.NewUUIDv7(t)
	t1 := time.Now().UTC().UnixMilli()
	synctest.SeedPaperWithPDF(t, devA, pID, "Initially Public", t1, false, []byte("%PDF-1.4\nsecret-later\n%%EOF\n"))
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A1: %v", err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B1: %v", err)
	}

	// Record PDF disk path on A before flipping private.
	var attRelPath string
	if err := devA.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id = ?`, pID).Scan(&attRelPath); err != nil {
		t.Fatalf("query att path: %v", err)
	}
	pdfDiskA := filepath.Join(devA.LibDir, filepath.FromSlash(attRelPath))

	// Flip paper to private = 1 on A and sync.
	t2 := time.Now().UTC().UnixMilli() + 100
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t2, pID)
		return err
	}); err != nil {
		t.Fatalf("mark private: %v", err)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A2: %v", err)
	}

	// Local PDF MUST still exist on A's disk.
	if _, err := os.Stat(pdfDiskA); err != nil {
		t.Fatalf("local PDF on A was unexpectedly deleted when marked private: %v", err)
	}
	// Latest commit on A must NOT track paper.json or the PDF anymore.
	bareDir := strings.TrimPrefix(remoteURL, "file://")
	out, err := exec.Command("git", "-C", bareDir, "ls-tree", "-r", "--name-only", armsync.DefaultBranch).CombinedOutput()
	if err != nil {
		t.Fatalf("git ls-tree bare: %v (%s)", err, out)
	}
	if strings.Contains(string(out), pID) {
		t.Fatalf("remote HEAD still tracks flipped-private paper %s:\n%s", pID, out)
	}

	// Device B syncs -> flipped-private paper is removed from B.
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B2: %v", err)
	}
	var cntB int
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pID).Scan(&cntB); err != nil || cntB != 0 {
		t.Fatalf("expected paper removed from B, got count=%d err=%v", cntB, err)
	}
}

func TestGitMergeBaseFallbackWithoutLastSyncRev(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()
	remoteURL := synctest.NewBareGitRemote(t)

	devA := newTestDevice(t, "mb-a")
	devB := newTestDevice(t, "mb-b")
	remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true}, "")
	remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true}, "")

	pID := synctest.NewUUIDv7(t)
	t1 := time.Now().UTC().UnixMilli()
	synctest.SeedPaperWithPDF(t, devA, pID, "Merge Base Title", t1, false, []byte("%PDF-1.4\nmb\n%%EOF\n"))
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A1: %v", err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B1: %v", err)
	}

	// Simulate lost last_sync_rev cursor on B while git still has history.
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE remotes SET last_sync_rev = NULL WHERE id = ?`, remB.ID)
		return err
	}); err != nil {
		t.Fatalf("clear last_sync_rev: %v", err)
	}

	// Disjoint edits on A (venue) and B (year): 3-way merge via git merge-base must
	// cleanly keep BOTH edits with ZERO conflicts.
	t2 := time.Now().UTC().UnixMilli() + 200
	_ = devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'SOSP', updated_at = ? WHERE id = ?`, t2, pID)
		return err
	})
	_ = devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET year = 2025, updated_at = ? WHERE id = ?`, t2+50, pID)
		return err
	})

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A2: %v", err)
	}
	resB, err := devB.Engine.Sync(ctx, remB.ID)
	if err != nil {
		t.Fatalf("Sync B2: %v", err)
	}
	if resB.ConflictsRecorded != 0 {
		t.Fatalf("expected 0 conflicts via merge-base fallback, got %d", resB.ConflictsRecorded)
	}
	var venue string
	var year int
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT venue, year FROM papers WHERE id = ?`, pID).Scan(&venue, &year); err != nil {
		t.Fatal(err)
	}
	if venue != "SOSP" || year != 2025 {
		t.Fatalf("got (venue=%q, year=%d), want (SOSP, 2025)", venue, year)
	}
}

func TestResolveConflictAttachmentSchemaAndPaperScopedExtractionEdit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()
	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	eng, err := armsync.NewEngine(armsync.EngineOptions{Backends: testBackends(), DB: db, LibraryDir: libDir})
	if err != nil {
		t.Fatal(err)
	}
	rem, err := eng.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: "https://example.org/u/r.git", Enabled: true}, "")
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().UnixMilli()
	p1 := synctest.NewUUIDv7(t)
	p2 := synctest.NewUUIDv7(t)
	att1 := synctest.NewUUIDv7(t)
	att2 := synctest.NewUUIDv7(t)
	schemaID := "schema-custom"

	var cInstrID, cBuiltinID, cAttRoleID, cEditID int64
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		for idx, pid := range []string{p1, p2} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
				VALUES (?, ?, 'ok', 'article', ?, '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
			`, pid, idx+1, fmt.Sprintf("Paper %d", idx+1), now, now); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', 'p1/a.pdf', 'application/pdf', ?, 10, ?, 'ok', ?),
			       (?, ?, 'other', 'managed', 'p1/b.pdf', 'application/pdf', ?, 10, ?, 'ok', ?)
		`, att1, p1, strings.Repeat("1", 64), now, now, att2, p1, strings.Repeat("2", 64), now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO extraction_schemas (id, name, version, json_schema, instructions, builtin)
			VALUES (?, 'Custom', 1, '{}', 'Local Prompt', 0)
		`, schemaID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO extraction_edits (paper_id, schema_id, path, op, value, schema_version, updated_at)
			VALUES (?, ?, 'method', 'set', '"Paper1 Local"', 1, ?),
			       (?, ?, 'method', 'set', '"Paper2 Untouched"', 1, ?)
		`, p1, schemaID, now, p2, schemaID, now); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES (?, 'extraction_schema', ?, 'instructions', '"Local Prompt"', '"Remote Prompt"', 'other', ?)
		`, rem.ID, schemaID, now)
		if err != nil {
			return err
		}
		cInstrID, _ = res.LastInsertId()

		res, err = tx.ExecContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES (?, 'extraction_schema', ?, 'builtin', 'false', 'true', 'other', ?)
		`, rem.ID, schemaID, now)
		if err != nil {
			return err
		}
		cBuiltinID, _ = res.LastInsertId()

		res, err = tx.ExecContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES (?, 'attachment', ?, 'role', '"other"', '"main"', 'other', ?)
		`, rem.ID, att2, now)
		if err != nil {
			return err
		}
		cAttRoleID, _ = res.LastInsertId()

		res, err = tx.ExecContext(ctx, `
			INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
			VALUES (?, 'extraction_edit', ?, 'value', '"Paper1 Local"', '"Paper1 Remote"', 'other', ?)
		`, rem.ID, p1+":"+schemaID+":method", now)
		if err != nil {
			return err
		}
		cEditID, _ = res.LastInsertId()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, cid := range []int64{cInstrID, cBuiltinID, cAttRoleID, cEditID} {
		if err := eng.ResolveConflict(ctx, cid, "discarded"); err != nil {
			t.Fatalf("ResolveConflict(%d, discarded): %v", cid, err)
		}
	}

	var gotInstr string
	var gotBuiltin int
	if err := db.Reader().QueryRowContext(ctx, `SELECT instructions, builtin FROM extraction_schemas WHERE id = ?`, schemaID).Scan(&gotInstr, &gotBuiltin); err != nil {
		t.Fatal(err)
	}
	if gotInstr != "Remote Prompt" || gotBuiltin != 1 {
		t.Fatalf("schema after resolve = (%q, %d), want ('Remote Prompt', 1)", gotInstr, gotBuiltin)
	}

	var role1, role2 string
	_ = db.Reader().QueryRowContext(ctx, `SELECT role FROM attachments WHERE id = ?`, att1).Scan(&role1)
	_ = db.Reader().QueryRowContext(ctx, `SELECT role FROM attachments WHERE id = ?`, att2).Scan(&role2)
	if role1 != "other" || role2 != "main" {
		t.Fatalf("attachment roles after resolve = (%q, %q), want (other, main)", role1, role2)
	}

	var val1, val2 string
	_ = db.Reader().QueryRowContext(ctx, `SELECT value FROM extraction_edits WHERE paper_id = ? AND schema_id = ? AND path = 'method'`, p1, schemaID).Scan(&val1)
	_ = db.Reader().QueryRowContext(ctx, `SELECT value FROM extraction_edits WHERE paper_id = ? AND schema_id = ? AND path = 'method'`, p2, schemaID).Scan(&val2)
	if val1 != `"Paper1 Remote"` || val2 != `"Paper2 Untouched"` {
		t.Fatalf("extraction edits after resolve = (%q, %q), want paper-scoped update only on p1", val1, val2)
	}
}

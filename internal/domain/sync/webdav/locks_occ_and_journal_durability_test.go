package webdav

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_WebDAVResticLocksAndDailyPrune verifies restic-style WebDAV
// locking, mutual exclusion between Sync and PruneWebDAV, post-create lock
// re-listing, stale lock expiry, daily rate limit, idle-sync sweep removal,
// and fail-closed behavior on corrupt locks.
func TestSync_WebDAVResticLocksAndDailyPrune(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("gc_aborts_when_sync_lock_active_and_on_relist_race", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("u", "p")
		srv := httptest.NewServer(dav)
		defer srv.Close()

		t0 := time.Now().UTC().Truncate(time.Second)
		now := t0
		devA := newTestDevice(t, "r6-g1-A")
		devB := newTestDevice(t, "r6-g1-B")
		devC := newTestDevice(t, "r6-g1-C")
		devA.Engine.SetClockForTest(func() time.Time { return now })
		devB.Engine.SetClockForTest(func() time.Time { return now })
		devC.Engine.SetClockForTest(func() time.Time { return now })

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		if err != nil {
			t.Fatal(err)
		}
		remC, err := devC.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		if err != nil {
			t.Fatal(err)
		}

		// Peer A adds p0 (pdfX), syncs M0, deletes p0, syncs M1 (shaX enters gc_candidates).
		p0 := synctest.NewUUIDv7(t)
		pdfX := []byte("%PDF-1.4\nr6-g1-readd-payload\n%%EOF\n")
		sumX := sha256.Sum256(pdfX)
		shaX := hex.EncodeToString(sumX[:])
		objX, _ := webdavObjectPath(shaX)

		synctest.SeedPaperWithPDF(t, devA, p0, "G1 Paper", t0.UnixMilli(), false, pdfX)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Advance clock past 7-day grace window (zero clock skew across peers).
		now = t0.Add(armsync.WebDAVGCGracePeriod + time.Hour)

		// Scenario 1: Peer B starts Sync re-adding pdfX;
		// while Peer B holds its non-exclusive sync lock at after_export, Peer A
		// attempts PruneWebDAV -> MUST abort with ErrWebDAVLocked and ZERO deletes!
		pNew := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devB, pNew, "G1 Re-added Paper", now.UnixMilli(), false, pdfX)

		var pruneErr error
		var pruneDeleted int
		hookFired := false
		devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_export" && !hookFired {
				hookFired = true
				pruneDeleted, pruneErr = pruneWebDAV(ctx, devA, remA.ID)
			}
			return nil
		})
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("Peer B Sync failed: %v", err)
		}
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)

		if !hookFired {
			t.Fatalf("expected Peer B after_export hook to fire")
		}
		if !errors.Is(pruneErr, armsync.ErrWebDAVLocked) {
			t.Fatalf("expected PruneWebDAV to abort with ErrWebDAVLocked while Sync holds lock, got deleted=%d err=%v", pruneDeleted, pruneErr)
		}
		if pruneDeleted != 0 {
			t.Fatalf("expected 0 deletes while Sync held lock, got %d", pruneDeleted)
		}

		// After Peer B commits M2 referencing shaX, Peer A runs PruneWebDAV:
		// re-reads M2, sees shaX is live again, deletes ZERO objects, and Peer C syncs cleanly.
		if deleted, err := pruneWebDAV(ctx, devA, remA.ID); err != nil {
			t.Fatalf("Peer A PruneWebDAV after B finished: %v", err)
		} else if deleted != 0 {
			t.Fatalf("expected 0 deletes for re-referenced shaX, got %d", deleted)
		}
		dav.Mu.Lock()
		_, hasObjX := dav.Files[objX]
		dav.Mu.Unlock()
		if !hasObjX {
			t.Fatalf("expected %s to remain intact after re-add + PruneWebDAV", objX)
		}
		if _, err := devC.Engine.Sync(ctx, remC.ID); err != nil {
			t.Fatalf("Peer C Sync M2 failed: %v", err)
		}
	})

	t.Run("relist_aborts_gc_and_exclusive_lock_blocks_sync", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("u", "p")
		srv := httptest.NewServer(dav)
		defer srv.Close()

		t0 := time.Now().UTC().Truncate(time.Second)
		now := t0
		devA := newTestDevice(t, "r6-g1-race-A")
		devB := newTestDevice(t, "r6-g1-race-B")
		devA.Engine.SetClockForTest(func() time.Time { return now })
		devB.Engine.SetClockForTest(func() time.Time { return now })

		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")

		p0 := synctest.NewUUIDv7(t)
		pdf0 := []byte("%PDF-1.4\nr6-g1-relist-pdf\n%%EOF\n")
		sum0 := sha256.Sum256(pdf0)
		obj0, _ := webdavObjectPath(hex.EncodeToString(sum0[:]))
		synctest.SeedPaperWithPDF(t, devA, p0, "Relist Paper", t0.UnixMilli(), false, pdf0)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		now = t0.Add(armsync.WebDAVGCGracePeriod + time.Hour)

		// Inject a concurrent non-exclusive lock right after GC writes its
		// exclusive lock and BEFORE GC re-lists locks.
		otherLockPath := "locks/peer-other-lock.json"
		devA.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_gc_lock_before_relist" {
				lkBytes, _ := json.Marshal(webdavLock{
					ID:          "peer-other-id",
					DeviceID:    "peer-other",
					Exclusive:   false,
					CreatedAt:   now.UnixMilli(),
					RefreshedAt: now.UnixMilli(),
				})
				dav.Mu.Lock()
				dav.Dirs["locks"] = true
				dav.Files[otherLockPath] = lkBytes
				dav.Etags[otherLockPath] = `"lk-1"`
				dav.Mu.Unlock()
			}
			return nil
		})
		deleted, err := pruneWebDAV(ctx, devA, remA.ID)
		devA.Engine.SetWebDAVSyncPhaseHookForTest(nil)
		if !errors.Is(err, armsync.ErrWebDAVLocked) || deleted != 0 {
			t.Fatalf("expected relist race to abort PruneWebDAV with ErrWebDAVLocked and 0 deletes, got deleted=%d err=%v", deleted, err)
		}
		dav.Mu.Lock()
		_, stillObj0 := dav.Files[obj0]
		delete(dav.Files, otherLockPath)
		delete(dav.Etags, otherLockPath)
		dav.Mu.Unlock()
		if !stillObj0 {
			t.Fatalf("expected %s to survive aborted PruneWebDAV", obj0)
		}

		// Place an active exclusive lock -> Peer B Sync MUST abort with ErrWebDAVLocked and ZERO writes.
		exclPath := "locks/gc-holder.json"
		exclBytes, _ := json.Marshal(webdavLock{
			ID:          "excl-1",
			DeviceID:    "gc-holder",
			Exclusive:   true,
			CreatedAt:   now.UnixMilli(),
			RefreshedAt: now.UnixMilli(),
		})
		dav.Mu.Lock()
		dav.Dirs["locks"] = true
		dav.Files[exclPath] = exclBytes
		dav.Etags[exclPath] = `"excl-1"`
		manifestBefore := append([]byte(nil), dav.Files[ManifestName]...)
		dav.Mu.Unlock()

		pB := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devB, pB, "Blocked By Excl Lock", now.UnixMilli(), false, []byte("%PDF-1.4\nblocked\n%%EOF\n"))
		if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, armsync.ErrWebDAVLocked) {
			t.Fatalf("expected Sync to fail with ErrWebDAVLocked when exclusive lock is active, got %v", err)
		}
		dav.Mu.Lock()
		manifestAfter := append([]byte(nil), dav.Files[ManifestName]...)
		dav.Mu.Unlock()
		if !bytes.Equal(manifestBefore, manifestAfter) {
			t.Fatalf("expected zero manifest writes while exclusive lock is active")
		}

		// Corrupt lock file -> fail closed on both Sync and PruneWebDAV.
		dav.Mu.Lock()
		dav.Files[exclPath] = []byte("{not-valid-json")
		dav.Mu.Unlock()
		if _, err := devB.Engine.Sync(ctx, remB.ID); err == nil {
			t.Fatalf("expected Sync to fail closed on corrupt lock JSON")
		}
		if _, err := pruneWebDAV(ctx, devA, remA.ID); err == nil {
			t.Fatalf("expected PruneWebDAV to fail closed on corrupt lock JSON")
		}

		// Stale exclusive lock (> 30 min old) -> ignored; Sync and PruneWebDAV proceed!
		staleBytes, _ := json.Marshal(webdavLock{
			ID:          "stale-1",
			DeviceID:    "dead-device",
			Exclusive:   true,
			CreatedAt:   now.Add(-armsync.WebDAVLockStaleTimeout - armsync.WebDAVLockSafetyMargin - time.Minute).UnixMilli(),
			RefreshedAt: now.Add(-armsync.WebDAVLockStaleTimeout - armsync.WebDAVLockSafetyMargin - time.Minute).UnixMilli(),
		})
		dav.Mu.Lock()
		dav.Files[exclPath] = staleBytes
		dav.Mu.Unlock()

		// PruneWebDAV deletes obj0, and a second call within 24h is rate-limited (daily max).
		deleted, err = pruneWebDAV(ctx, devA, remA.ID)
		if err != nil || deleted == 0 {
			t.Fatalf("expected PruneWebDAV to ignore stale lock and delete expired candidate, got deleted=%d err=%v", deleted, err)
		}
		dav.Mu.Lock()
		_, obj0AfterPrune := dav.Files[obj0]
		dav.Mu.Unlock()
		if obj0AfterPrune {
			t.Fatalf("expected %s to be deleted by PruneWebDAV", obj0)
		}

		// Sync proceeds with stale lock present, then delete pB and advance 8d ->
		// verify daily rate limit blocks prune within 24h of lastGCAt.
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("expected Sync to ignore stale exclusive lock, got %v", err)
		}
		// Inject a fake already-expired candidate and verify PruneWebDAV within 1h is rate-limited.
		now = now.Add(time.Hour)
		pDeadObj := "objects/aa/" + strings.Repeat("a", 64)
		dav.Mu.Lock()
		dav.Files[pDeadObj] = []byte("dummy")
		dav.Etags[pDeadObj] = `"d1"`
		var curM Manifest
		_ = json.Unmarshal(dav.Files[ManifestName], &curM)
		if curM.GCCandidates == nil {
			curM.GCCandidates = make(map[string]int64)
		}
		curM.GCCandidates[strings.Repeat("a", 64)] = t0.UnixMilli()
		bM, _ := armsync.MarshalDeterministicJSON(curM)
		dav.Files[ManifestName] = bM
		dav.Mu.Unlock()

		if d2, err := pruneWebDAV(ctx, devA, remA.ID); err != nil || d2 != 0 {
			t.Fatalf("expected daily rate limit to skip second PruneWebDAV within 24h, got deleted=%d err=%v", d2, err)
		}
		dav.Mu.Lock()
		_, stillDummy := dav.Files[pDeadObj]
		dav.Mu.Unlock()
		if !stillDummy {
			t.Fatalf("expected daily rate limit to keep %s until 24h elapsed", pDeadObj)
		}

		now = now.Add(armsync.WebDAVGCMinInterval)
		if d3, err := pruneWebDAV(ctx, devA, remA.ID); err != nil || d3 != 1 {
			t.Fatalf("expected PruneWebDAV after 24h to delete dummy candidate, got deleted=%d err=%v", d3, err)
		}
	})
}

// TestSync_WebDAVPrivateUndownloadedPDFRetained verifies that an active
// private=1 paper with an undownloaded state='remote' PDF keeps its SHA
// referenced in Manifest.Retained[deviceName] (protected from peer GC
// beyond the 7-day grace window) until downloaded locally or deleted.
func TestSync_WebDAVPrivateUndownloadedPDFRetained(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dav := synctest.NewFakeWebDAVServer("u", "p")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	t0 := time.Now().UTC().Truncate(time.Second)
	now := t0
	devA := newTestDevice(t, "r6-g6-A")
	devB := newTestDevice(t, "r6-g6-B")
	devA.Engine.SetClockForTest(func() time.Time { return now })
	devB.Engine.SetClockForTest(func() time.Time { return now })

	remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
		Options: armsync.RemoteOptions{Username: "u"},
	}, "p")
	remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
		Options: armsync.RemoteOptions{Username: "u", OnDemandPDF: true, IncludePrivate: false},
	}, "p")

	// Device A uploads p0 (pdf0), Device B syncs it as state='remote'.
	p0 := synctest.NewUUIDv7(t)
	pdf0 := []byte("%PDF-1.4\nr6-g6-private-placeholder\n%%EOF\n")
	sum0 := sha256.Sum256(pdf0)
	sha0 := hex.EncodeToString(sum0[:])
	obj0, _ := webdavObjectPath(sha0)

	synctest.SeedPaperWithPDF(t, devA, p0, "G6 Private Paper", t0.UnixMilli(), false, pdf0)
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	var att0ID string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT id FROM attachments WHERE paper_id = ?`, p0).Scan(&att0ID); err != nil {
		t.Fatal(err)
	}

	// Device B marks p0 private=1 BEFORE downloading, and syncs M1.
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t0.Add(time.Minute).UnixMilli(), p0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Device B Sync after marking private: %v", err)
	}

	// Verify M1.Retained[devB.DeviceID()] holds sha0 and sha0 is NOT in GCCandidates.
	dav.Mu.Lock()
	var m1 Manifest
	_ = json.Unmarshal(dav.Files[ManifestName], &m1)
	dav.Mu.Unlock()
	if len(m1.Retained[devB.Engine.DeviceID()]) != 1 || m1.Retained[devB.Engine.DeviceID()][0] != sha0 {
		t.Fatalf("expected M1.Retained[%s] to contain %s, got %+v", devB.Engine.DeviceID(), sha0, m1.Retained)
	}
	if _, inGC := m1.GCCandidates[sha0]; inGC {
		t.Fatalf("expected retained sha0 NOT to be in GCCandidates")
	}

	// Device A syncs M1 (prunes p0 locally), advances clock 8 days, and runs PruneWebDAV.
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	now = t0.Add(8 * 24 * time.Hour)
	if _, err := pruneWebDAV(ctx, devA, remA.ID); err != nil {
		t.Fatalf("Peer A PruneWebDAV: %v", err)
	}
	dav.Mu.Lock()
	_, obj0Alive := dav.Files[obj0]
	dav.Mu.Unlock()
	if !obj0Alive {
		t.Fatalf("GC deleted retained private placeholder object %s!", obj0)
	}

	// Device B enables IncludePrivate and downloads att0 -> succeeds with verified bytes!
	incPriv := true
	if _, err := devB.Engine.UpdateRemote(ctx, remB.ID, armsync.RemoteUpdatePatch{IncludePrivate: &incPriv}); err != nil {
		t.Fatal(err)
	}
	if err := devB.Engine.DownloadAttachment(ctx, remB.ID, att0ID); err != nil {
		t.Fatalf("DownloadAttachment on retained private paper failed: %v", err)
	}

	// Under H6, B keeps sha0 in Retained[deviceID] until p0 is deleted locally on B.
	// Disable IncludePrivate, delete p0 locally on B, and sync -> Retained[devB]
	// releases sha0 into GCCandidates, and 8 days later PruneWebDAV cleans up obj0!
	incPriv = false
	if _, err := devB.Engine.UpdateRemote(ctx, remB.ID, armsync.RemoteUpdatePatch{IncludePrivate: &incPriv}); err != nil {
		t.Fatal(err)
	}
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, p0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}
	dav.Mu.Lock()
	var m2 Manifest
	_ = json.Unmarshal(dav.Files[ManifestName], &m2)
	dav.Mu.Unlock()
	if len(m2.Retained[devB.Engine.DeviceID()]) != 0 {
		t.Fatalf("expected Retained[%s] to be empty after local delete, got %+v", devB.Engine.DeviceID(), m2.Retained)
	}
	if _, inGC := m2.GCCandidates[sha0]; !inGC {
		t.Fatalf("expected sha0 to enter GCCandidates once deleted and released from Retained")
	}

	now = now.Add(8 * 24 * time.Hour)
	if deleted, err := pruneWebDAV(ctx, devA, remA.ID); err != nil || deleted == 0 {
		t.Fatalf("expected PruneWebDAV to reclaim released sha0 after grace period, got deleted=%d err=%v", deleted, err)
	}
	dav.Mu.Lock()
	_, obj0AfterRelease := dav.Files[obj0]
	dav.Mu.Unlock()
	if obj0AfterRelease {
		t.Fatalf("expected %s to be deleted after release + grace period", obj0)
	}
}

// TestSync_JournalSurvivesDeleteRemoteAndCrossRemoteReplay verifies that:
// (a) sync_materialization_journal has no ON DELETE CASCADE, DeleteRemoteTx
//
//	refuses deletion while a pending journal exists, and DeleteRemote replays
//	the pending journal before deleting the remote;
//
// (b) Sync(rem2) replays any pending journal left by a crashed Sync(rem1).
func TestSync_JournalSurvivesDeleteRemoteAndCrossRemoteReplay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dav1 := synctest.NewFakeWebDAVServer("u", "p")
	srv1 := httptest.NewServer(dav1)
	defer srv1.Close()

	dav2 := synctest.NewFakeWebDAVServer("u", "p")
	srv2 := httptest.NewServer(dav2)
	defer srv2.Close()

	devA := newTestDevice(t, "r6-g7-A")
	devB := newTestDevice(t, "r6-g7-B")
	remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv1.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
	remB1, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv1.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
	remB2, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv2.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")

	t0 := time.Now().UTC().UnixMilli()
	p1 := synctest.NewUUIDv7(t)
	pdf1 := []byte("%PDF-1.4\nr6-g7-journal-pdf1\n%%EOF\n")
	synctest.SeedPaperWithPDF(t, devA, p1, "G7 Journal Paper 1", t0, false, pdf1)
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}

	// Crash devB Sync(remB1) right AFTER SQLite Import commits and BEFORE ReplayMaterializationJournal!
	crashErr := errors.New("injected crash after_import_before_materialize")
	devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
		if phase == "after_import_before_materialize" {
			return crashErr
		}
		return nil
	})
	if _, err := devB.Engine.Sync(ctx, remB1.ID); !errors.Is(err, crashErr) {
		t.Fatalf("expected crash at after_import_before_materialize, got %v", err)
	}
	devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)

	var rel1 string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id = ?`, p1).Scan(&rel1); err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(devB.LibDir, filepath.FromSlash(rel1))) {
		t.Fatalf("expected %s NOT to be materialized yet after crash", rel1)
	}

	// 1. Direct DeleteRemoteTx MUST refuse with ErrPendingMaterializationJournal
	//    and leave the journal row intact!
	err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		return devB.Engine.DeleteRemoteTx(ctx, tx, remB1.ID)
	})
	if !errors.Is(err, armsync.ErrPendingMaterializationJournal) {
		t.Fatalf("expected DeleteRemoteTx to return ErrPendingMaterializationJournal, got %v", err)
	}
	var jCount int
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_materialization_journal WHERE remote_id = ?`, remB1.ID).Scan(&jCount)
	if jCount != 1 {
		t.Fatalf("expected pending journal row to survive refused DeleteRemoteTx, got count=%d", jCount)
	}

	// 2. Sync(remB2) replays ALL pending journals (including remB1's!) before exporting!
	if _, err := devB.Engine.Sync(ctx, remB2.ID); err != nil {
		t.Fatalf("Sync(remB2) failed: %v", err)
	}
	gotPDF1, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(rel1)))
	if err != nil || !bytes.Equal(gotPDF1, pdf1) {
		t.Fatalf("expected Sync(remB2) to replay remB1 journal and materialize %s: err=%v len=%d", rel1, err, len(gotPDF1))
	}

	// 3. Now trigger a second crash on remB1, and verify DeleteRemote(remB1)
	//    replays remB1's journal FIRST and then deletes remB1 cleanly!
	p2 := synctest.NewUUIDv7(t)
	pdf2 := []byte("%PDF-1.4\nr6-g7-journal-pdf2\n%%EOF\n")
	synctest.SeedPaperWithPDF(t, devA, p2, "G7 Journal Paper 2", t0+5000, false, pdf2)
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
		if phase == "after_import_before_materialize" {
			return crashErr
		}
		return nil
	})
	if _, err := devB.Engine.Sync(ctx, remB1.ID); !errors.Is(err, crashErr) {
		t.Fatalf("expected second crash at after_import_before_materialize, got %v", err)
	}
	devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)

	var rel2 string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id = ?`, p2).Scan(&rel2); err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(devB.LibDir, filepath.FromSlash(rel2))) {
		t.Fatalf("expected %s NOT to be materialized yet before DeleteRemote", rel2)
	}
	if err := devB.Engine.DeleteRemote(ctx, remB1.ID); err != nil {
		t.Fatalf("DeleteRemote(remB1) failed: %v", err)
	}
	gotPDF2, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(rel2)))
	if err != nil || !bytes.Equal(gotPDF2, pdf2) {
		t.Fatalf("expected DeleteRemote(remB1) to replay pending journal and materialize %s: err=%v len=%d", rel2, err, len(gotPDF2))
	}
}

// TestSync_WebDAVLocalPrivateAttachmentFingerprintNotPublished verifies that a
// local private paper's PDF digest, which never existed on the remote, is not
// listed in the manifest Retained set when private papers are excluded.
func TestSync_WebDAVLocalPrivateAttachmentFingerprintNotPublished(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dav := synctest.NewFakeWebDAVServer("u", "p")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	dev := newTestDevice(t, "fp-priv-A")
	rem, err := dev.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
		Options: armsync.RemoteOptions{Username: "u"},
	}, "p")
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Now().UTC().Truncate(time.Second).UnixMilli()

	pubPDF := []byte("%PDF-1.4\npublic-fingerprint\n%%EOF\n")
	privPDF := []byte("%PDF-1.4\nprivate-fingerprint\n%%EOF\n")
	pubSum := sha256.Sum256(pubPDF)
	privSum := sha256.Sum256(privPDF)
	pubSHA, privSHA := hex.EncodeToString(pubSum[:]), hex.EncodeToString(privSum[:])
	synctest.SeedPaperWithPDF(t, dev, synctest.NewUUIDv7(t), "Public", ts, false, pubPDF)
	synctest.SeedPaperWithPDF(t, dev, synctest.NewUUIDv7(t), "Private", ts, true, privPDF)

	// Two syncs: the follow-up reconcile path must not add it either.
	for i := 0; i < 2; i++ {
		if _, err := dev.Engine.Sync(ctx, rem.ID); err != nil {
			t.Fatal(err)
		}
	}
	dav.Mu.Lock()
	raw := append([]byte(nil), dav.Files[ManifestName]...)
	dav.Mu.Unlock()
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(privSHA)) {
		t.Fatalf("manifest leaks private attachment sha %s: %s", privSHA, raw)
	}
	if !bytes.Contains(raw, []byte(pubSHA)) {
		t.Fatalf("manifest should still list the public attachment sha %s", pubSHA)
	}
}

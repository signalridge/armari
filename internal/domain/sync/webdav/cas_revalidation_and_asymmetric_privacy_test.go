package webdav

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_WebDAVRetainedAfterOCCAndLeaseSafetyMargin covers:
// (a) when an in-app edit at after_export causes Import to skip pruning a
//
//	remotely deleted paper, Retained[deviceID] on WebDAV MUST still protect
//	that paper's undownloaded state='remote' SHA against peer GC;
//
// (b) writer checkValid stops starting PUTs at staleTimeout - safetyMargin
//
//	(>= 5m) and GC treats locks stale only after staleTimeout + safetyMargin.
func TestSync_WebDAVRetainedAfterOCCAndLeaseSafetyMargin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runOCCRetained := func(t *testing.T, editPhase string) {
		dav := synctest.NewFakeWebDAVServer("u", "p")
		srv := httptest.NewServer(dav)
		defer srv.Close()

		t0 := time.Now().UTC().Truncate(time.Second)
		var nowMS atomic.Int64
		nowMS.Store(t0.UnixMilli())
		clock := func() time.Time { return time.UnixMilli(nowMS.Load()).UTC() }

		devA := newTestDevice(t, "r8-j4-A-"+editPhase)
		devB := newTestDevice(t, "r8-j4-B-"+editPhase)
		devA.Engine.SetClockForTest(clock)
		devB.Engine.SetClockForTest(clock)

		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u", OnDemandPDF: true}}, "p")

		p0 := synctest.NewUUIDv7(t)
		pdf0 := []byte("%PDF-1.4\nr8-j4-occ-retained-pdf\n%%EOF\n")
		sum0 := sha256.Sum256(pdf0)
		sha0 := hex.EncodeToString(sum0[:])
		obj0, _ := webdavObjectPath(sha0)

		synctest.SeedPaperWithPDF(t, devA, p0, "J4 OCC Paper", t0.UnixMilli(), false, pdf0)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Peer A deletes p0 and pushes M2.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Peer B starts Sync; at editPhase, user edits p0 in-app!
		edited := false
		devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == editPhase && !edited {
				edited = true
				return devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Edited In App', updated_at = ? WHERE id = ?`, t0.Add(time.Minute).UnixMilli(), p0)
					return err
				})
			}
			return nil
		})
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB Sync failed: %v", err)
		}
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)
		if !edited {
			t.Fatalf("expected %s hook to fire", editPhase)
		}

		// Eight days later, Peer A runs PruneWebDAV -> sha0 MUST NOT be deleted because
		// Peer B still has p0 (att0 state='remote', sha0) locally!
		nowMS.Store(t0.Add(8 * 24 * time.Hour).UnixMilli())
		if _, err := pruneWebDAV(ctx, devA, remA.ID); err != nil {
			t.Fatalf("Peer A PruneWebDAV: %v", err)
		}
		dav.Mu.Lock()
		_, alive := dav.Files[obj0]
		dav.Mu.Unlock()
		if !alive {
			t.Fatalf("GC DELETED %s while OCC-skipped paper p0 still holds state='remote' placeholder on Peer B!", obj0)
		}

		var att0 string
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT id FROM attachments WHERE paper_id = ?`, p0).Scan(&att0)
		if err := devB.Engine.DownloadAttachment(ctx, remB.ID, att0); err != nil {
			t.Fatalf("DownloadAttachment on OCC-kept paper failed (404?): %v", err)
		}
	}

	t.Run("occ_skipped_paper_at_after_export", func(t *testing.T) {
		runOCCRetained(t, "after_export")
	})
	t.Run("occ_skipped_paper_at_after_manifest_put_before_import", func(t *testing.T) {
		runOCCRetained(t, "after_manifest_put_before_import")
	})

	runCrashAfterManifestPut := func(t *testing.T, editBeforeNextSync bool) {
		dav := synctest.NewFakeWebDAVServer("u", "p")
		srv := httptest.NewServer(dav)
		defer srv.Close()

		t0 := time.Now().UTC().Truncate(time.Second)
		var nowMS atomic.Int64
		nowMS.Store(t0.UnixMilli())
		clock := func() time.Time { return time.UnixMilli(nowMS.Load()).UTC() }

		devA := newTestDevice(t, "l2-crash-A")
		devB := newTestDevice(t, "l2-crash-B")
		devA.Engine.SetClockForTest(clock)
		devB.Engine.SetClockForTest(clock)

		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u", OnDemandPDF: true}}, "p")

		p0 := synctest.NewUUIDv7(t)
		pdf0 := []byte("%PDF-1.4\nl2-crash-over-retain-pdf\n%%EOF\n")
		sum0 := sha256.Sum256(pdf0)
		sha0 := hex.EncodeToString(sum0[:])
		obj0, _ := webdavObjectPath(sha0)

		synctest.SeedPaperWithPDF(t, devA, p0, "L2 Paper", t0.UnixMilli(), false, pdf0)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Peer A deletes p0 and pushes.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Peer B crashes immediately after manifest PUT, before Import commits.
		crashErr := errors.New("injected crash after manifest PUT")
		devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_manifest_put_before_import" {
				return crashErr
			}
			return nil
		})
		if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, crashErr) {
			t.Fatalf("expected crash after manifest PUT, got %v", err)
		}
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)

		// Inspect server manifest: sha0 MUST still be retained under B's deviceID and NOT in gc_candidates!
		readManifest := func() Manifest {
			dav.Mu.Lock()
			raw := dav.Files[ManifestName]
			dav.Mu.Unlock()
			var m Manifest
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatalf("unmarshal server manifest: %v", err)
			}
			return m
		}
		mAfterCrash := readManifest()
		if !slices.Contains(mAfterCrash.Retained[devB.Engine.DeviceID()], sha0) {
			t.Fatalf("expected sha0 %s to stay over-retained in Retained[%s] after crash before Import", sha0, devB.Engine.DeviceID())
		}
		if _, armed := mAfterCrash.GCCandidates[sha0]; armed {
			t.Fatalf("expected sha0 %s NOT to be armed in gc_candidates before Import commits", sha0)
		}

		if editBeforeNextSync {
			// User edits p0 on B while offline after the crash!
			if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Edited After Crash', updated_at = ? WHERE id = ?`, t0.Add(time.Hour).UnixMilli(), p0)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}

		// Advance clock 8 days (> 7-day grace) and run Peer A PruneWebDAV -> sha0 MUST survive!
		nowMS.Store(t0.Add(8 * 24 * time.Hour).UnixMilli())
		if _, err := pruneWebDAV(ctx, devA, remA.ID); err != nil {
			t.Fatalf("Peer A PruneWebDAV: %v", err)
		}
		dav.Mu.Lock()
		_, alive := dav.Files[obj0]
		dav.Mu.Unlock()
		if !alive {
			t.Fatalf("GC deleted %s during crash window between manifest PUT and Import!", obj0)
		}

		var att0 string
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT id FROM attachments WHERE paper_id = ?`, p0).Scan(&att0)
		if !editBeforeNextSync {
			if err := devB.Engine.DownloadAttachment(ctx, remB.ID, att0); err != nil {
				t.Fatalf("DownloadAttachment after crash+prune failed: %v", err)
			}
		}

		// Peer B runs next Sync to completion.
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("Peer B recovery Sync failed (edit=%v): %v", editBeforeNextSync, err)
		}
		mAfterSync := readManifest()
		if editBeforeNextSync {
			// Delete-vs-modify resurrected p0 cleanly and DownloadAttachment still succeeds!
			if err := devB.Engine.DownloadAttachment(ctx, remB.ID, att0); err != nil {
				t.Fatalf("DownloadAttachment on resurrected p0 failed: %v", err)
			}
		} else {
			// Without local edit, B accepted deletion and trimmed sha0 from Retained into gc_candidates!
			if slices.Contains(mAfterSync.Retained[devB.Engine.DeviceID()], sha0) {
				t.Fatalf("expected sha0 to be trimmed from Retained[%s] after completed Import", devB.Engine.DeviceID())
			}
			if _, armed := mAfterSync.GCCandidates[sha0]; !armed {
				t.Fatalf("expected sha0 to enter gc_candidates after completed post-Import Retained trim")
			}
		}
	}

	t.Run("crash_after_manifest_put_over_retains_then_trims", func(t *testing.T) {
		runCrashAfterManifestPut(t, false)
	})
	t.Run("crash_after_manifest_put_then_local_edit_survives_prune", func(t *testing.T) {
		runCrashAfterManifestPut(t, true)
	})

	t.Run("lease_safety_margin_between_writer_and_gc", func(t *testing.T) {
		t0 := time.Now().UTC().UnixMilli()
		stale := armsync.WebDAVLockStaleTimeout // 30m
		lk := webdavLock{CreatedAt: t0, RefreshedAt: t0}
		h := &webdavLockHandle{lastRefreshedAt: t0}

		// At stale - 5m (25m): writer MUST already refuse starting new remote PUTs!
		at25m := t0 + (stale - 5*time.Minute).Milliseconds()
		if err := h.checkValid(at25m, stale); !errors.Is(err, armsync.ErrWebDAVLocked) {
			t.Fatalf("expected writer checkValid to fail at staleTimeout - 5m (safety margin), got %v", err)
		}
		// At stale + 1m (31m): GC MUST NOT treat the lock as stale yet (needs >= staleTimeout + safetyMargin)!
		at31m := t0 + (stale + time.Minute).Milliseconds()
		if lk.isStale(at31m, stale) {
			t.Fatalf("expected GC isStale to be false at staleTimeout + 1m (within safety margin)")
		}
		// At stale + 6m (36m): GC MAY treat the lock as stale.
		at36m := t0 + (stale + 6*time.Minute).Milliseconds()
		if !lk.isStale(at36m, stale) {
			t.Fatalf("expected GC isStale to be true after staleTimeout + safetyMargin")
		}
	})
}

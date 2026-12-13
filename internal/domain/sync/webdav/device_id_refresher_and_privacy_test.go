package webdav

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_PersistentUUIDv7DeviceIDSharedHostname verifies that each installation gets a persistent UUIDv7 device ID
// stored in the library DB so two peers sharing the same hostname/DeviceName
// never collide on WebDAV locks or overwrite each other's Retained SHAs.
func TestSync_PersistentUUIDv7DeviceIDSharedHostname(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dav := synctest.NewFakeWebDAVServer("u", "p")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	t0 := time.Now().UTC().Truncate(time.Second)
	var nowMS atomic.Int64
	nowMS.Store(t0.UnixMilli())
	clock := func() time.Time { return time.UnixMilli(nowMS.Load()).UTC() }

	// Both devices intentionally share the EXACT same DeviceName ("MacBook-Pro").
	devA := newTestDevice(t, "MacBook-Pro")
	devB := newTestDevice(t, "MacBook-Pro")
	devA.Engine.SetClockForTest(clock)
	devB.Engine.SetClockForTest(clock)

	idA := devA.Engine.DeviceID()
	idB := devB.Engine.DeviceID()
	if _, err := uuid.Parse(idA); err != nil {
		t.Fatalf("devA DeviceID %q is not a valid UUID: %v", idA, err)
	}
	if _, err := uuid.Parse(idB); err != nil {
		t.Fatalf("devB DeviceID %q is not a valid UUID: %v", idB, err)
	}
	if idA == idB {
		t.Fatalf("expected distinct UUIDv7 device IDs for separate installations, both=%q", idA)
	}

	// Verify persistence across Engine restart on the same DB.
	engARestart, err := armsync.NewEngine(armsync.EngineOptions{Backends: testBackends(), DB: devA.DB, LibraryDir: devA.LibDir, DeviceName: "MacBook-Pro"})
	if err != nil {
		t.Fatalf("NewEngine restart: %v", err)
	}
	if engARestart.DeviceID() != idA {
		t.Fatalf("device ID did not persist across restart: got %q, want %q", engARestart.DeviceID(), idA)
	}

	remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
		Options: armsync.RemoteOptions{Username: "u"},
	}, "p")
	remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
		Options: armsync.RemoteOptions{Username: "u", OnDemandPDF: true, IncludePrivate: false},
	}, "p")

	// Peer A uploads p0 (pdf0); Peer B syncs as state='remote', marks p0 private=1, and syncs M1.
	p0 := synctest.NewUUIDv7(t)
	pdf0 := []byte("%PDF-1.4\nr7-h1-shared-hostname\n%%EOF\n")
	sum0 := sha256.Sum256(pdf0)
	sha0 := hex.EncodeToString(sum0[:])
	obj0, _ := webdavObjectPath(sha0)

	synctest.SeedPaperWithPDF(t, devA, p0, "Shared Hostname Paper", t0.UnixMilli(), false, pdf0)
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t0.Add(time.Minute).UnixMilli(), p0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	// Peer A (same hostname "MacBook-Pro"!) syncs M2 -> MUST NOT wipe Peer B's Retained[idB]!
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	dav.Mu.Lock()
	var m2 Manifest
	_ = json.Unmarshal(dav.Files[ManifestName], &m2)
	dav.Mu.Unlock()
	if len(m2.Retained[idB]) != 1 || m2.Retained[idB][0] != sha0 {
		t.Fatalf("Peer A wiped Peer B's Retained[%s] despite distinct UUIDv7 device IDs: %+v", idB, m2.Retained)
	}

	// Advance 8 days and run PruneWebDAV on Peer A -> obj0 MUST survive!
	nowMS.Store(t0.Add(8 * 24 * time.Hour).UnixMilli())
	if _, err := pruneWebDAV(ctx, devA, remA.ID); err != nil {
		t.Fatal(err)
	}
	dav.Mu.Lock()
	_, alive := dav.Files[obj0]
	dav.Mu.Unlock()
	if !alive {
		t.Fatalf("GC deleted %s retained by Peer B (%s) sharing hostname with Peer A", obj0, idB)
	}
}

// TestSync_LockRefresherNoDataRace_204WithoutETag_AndExpiryAbort verifies:
// (a) fast lock refresher firing concurrently with WebDAV object uploads has
//
//	ZERO data races under -race (no shared mutable mkcolCache);
//
// (b) a server returning 204 No Content without an ETag header on lock overwrite
//
//	PUTs causes the refresher to re-read the new ETag via GET (never reusing
//	the stale ETag or silently failing 412);
//
// (c) if refresh fails or the lock expires past staleTimeout before a remote
//
//	write, Sync aborts with ErrWebDAVLocked without writing the manifest.
func TestSync_LockRefresherNoDataRace_204WithoutETag_AndExpiryAbort(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("fast_refresher_under_race_with_204_no_etag", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("u", "p")
		var lockRefreshPuts atomic.Int32
		var lockRefresh412s atomic.Int32
		var lockReReads atomic.Int32
		var lockDeleted atomic.Bool

		// Wrap fakeWebDAVServer to omit ETag on 204 overwrite PUTs to locks/*.json
		// (matching real RFC 4918 WebDAV servers like Apache/Nextcloud).
		wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rel := strings.Trim(r.URL.Path, "/")
			if strings.HasPrefix(rel, "locks/") && r.Method == http.MethodDelete {
				lockDeleted.Store(true)
			}
			if strings.HasPrefix(rel, "locks/") && r.Method == http.MethodPut && r.Header.Get("If-Match") != "" {
				lockRefreshPuts.Add(1)
				rec := httptest.NewRecorder()
				dav.ServeHTTP(rec, r)
				if rec.Code == http.StatusPreconditionFailed && !lockDeleted.Load() {
					lockRefresh412s.Add(1)
				}
				// Strip ETag header on 204 No Content to force H2 re-read!
				for k, vals := range rec.Header() {
					if strings.EqualFold(k, "ETag") && rec.Code == http.StatusNoContent {
						continue
					}
					for _, v := range vals {
						w.Header().Add(k, v)
					}
				}
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
				return
			}
			if strings.HasPrefix(rel, "locks/") && r.Method == http.MethodGet {
				lockReReads.Add(1)
			}
			dav.ServeHTTP(w, r)
		})
		srv := httptest.NewServer(wrapped)
		defer srv.Close()

		devA := newTestDevice(t, "r7-h2-fast")
		// Very fast refresh interval so refresher fires concurrently with MKCOL & PUT uploads!
		devA.Engine.SetLockRefreshIntervalForTest(5 * time.Millisecond)
		devA.Engine.SetLockStaleTimeoutForTest(30 * time.Second)

		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true,
			Options: armsync.RemoteOptions{Username: "u"},
		}, "p")

		t0 := time.Now().UTC().UnixMilli()
		for i := 0; i < 6; i++ {
			pid := synctest.NewUUIDv7(t)
			synctest.SeedPaperWithPDF(t, devA, pid, "Race Paper", t0+int64(i), false, []byte("%PDF-1.4\nrace-blob-"+pid+"\n%%EOF\n"))
		}

		// Wait deterministically for at least 3 background refreshes to complete
		// concurrently with Sync (no wall-clock sleeps).
		var refreshCompleted atomic.Int32
		var refreshErrors atomic.Int32
		threeRefreshesDone := make(chan struct{})
		devA.Engine.SetLockRefreshEventHookForTest(func(rErr error) {
			if rErr != nil {
				refreshErrors.Add(1)
				return
			}
			if refreshCompleted.Add(1) == 3 {
				close(threeRefreshesDone)
			}
		})
		devA.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_upload_objects_before_manifest" {
				select {
				case <-threeRefreshesDone:
				case <-time.After(10 * time.Second):
					return errors.New("timed out waiting for 3 lock refreshes")
				}
			}
			return nil
		})
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("Sync with fast lock refresher & 204-no-ETag failed: %v", err)
		}
		devA.Engine.SetWebDAVSyncPhaseHookForTest(nil)
		devA.Engine.SetLockRefreshEventHookForTest(nil)

		if got := lockRefreshPuts.Load(); got < 3 {
			t.Fatalf("expected >= 3 lock refresh PUTs during Sync, got %d", got)
		}
		if got := lockRefresh412s.Load(); got != 0 {
			t.Fatalf("expected 0 lock refresh 412 errors after ETag re-read, got %d", got)
		}
		if got := refreshErrors.Load(); got != 0 {
			t.Fatalf("expected 0 lock refresher client errors, got %d", got)
		}
		if got := lockReReads.Load(); got < 3 {
			t.Fatalf("expected refresher to re-read lock ETag on 204-no-ETag (>= 3 GETs), got %d", got)
		}
	})

	t.Run("sync_aborts_before_manifest_put_when_lock_expires_or_refresh_fails", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("u", "p")
		var forceRefreshFail atomic.Bool
		wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rel := strings.Trim(r.URL.Path, "/")
			if forceRefreshFail.Load() && strings.HasPrefix(rel, "locks/") && r.Method == http.MethodPut && r.Header.Get("If-Match") != "" {
				http.Error(w, "simulated lock refresh failure", http.StatusPreconditionFailed)
				return
			}
			dav.ServeHTTP(w, r)
		})
		srv := httptest.NewServer(wrapped)
		defer srv.Close()

		t0 := time.Now().UTC().Truncate(time.Second)
		var nowMS atomic.Int64
		nowMS.Store(t0.UnixMilli())
		clock := func() time.Time { return time.UnixMilli(nowMS.Load()).UTC() }

		devA := newTestDevice(t, "r7-h2-exp-A")
		devB := newTestDevice(t, "r7-h2-exp-B")
		devA.Engine.SetClockForTest(clock)
		devB.Engine.SetClockForTest(clock)

		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")

		// Peer A creates p0 (shaX), syncs M0, Peer B syncs M0; Peer A deletes p0, syncs M1, Peer B syncs M1 -> shaX in GCCandidates.
		p0 := synctest.NewUUIDv7(t)
		pdfX := []byte("%PDF-1.4\nr7-h2-expiry-abort\n%%EOF\n")
		sumX := sha256.Sum256(pdfX)
		shaX := hex.EncodeToString(sumX[:])
		synctest.SeedPaperWithPDF(t, devA, p0, "Expiry Paper", t0.UnixMilli(), false, pdfX)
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

		// Advance 8 days; Peer B re-adds pdfX and starts Sync, stalling > 30m at
		// after_upload_objects_before_manifest while Peer A runs PruneWebDAV!
		t8d := t0.Add(8 * 24 * time.Hour)
		nowMS.Store(t8d.UnixMilli())
		pNew := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devB, pNew, "Re-added After Stall", t8d.UnixMilli(), false, pdfX)

		dav.Mu.Lock()
		manifestBeforeStall := append([]byte(nil), dav.Files[ManifestName]...)
		dav.Mu.Unlock()

		devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_upload_objects_before_manifest" {
				// Simulate laptop sleep past 30m stale threshold -> Peer A PruneWebDAV deletes shaX!
				nowMS.Store(t8d.Add(armsync.WebDAVLockStaleTimeout + time.Minute).UnixMilli())
				_, _ = pruneWebDAV(ctx, devA, remA.ID)
			}
			return nil
		})
		_, err := devB.Engine.Sync(ctx, remB.ID)
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)
		if !errors.Is(err, armsync.ErrWebDAVLocked) {
			t.Fatalf("expected stalled Sync with expired lock to abort with ErrWebDAVLocked before manifest PUT, got %v", err)
		}
		// Verify Peer B did NOT write a dangling manifest referencing deleted shaX!
		dav.Mu.Lock()
		var curM Manifest
		_ = json.Unmarshal(dav.Files[ManifestName], &curM)
		dav.Mu.Unlock()
		for rel, entry := range curM.Files {
			if strings.EqualFold(entry.SHA256, shaX) {
				t.Fatalf("dangling manifest entry %s references GC-deleted shaX!", rel)
			}
		}
		_ = manifestBeforeStall

		// Also verify immediate abort when background refresh fails (412)!
		forceRefreshFail.Store(true)
		devB.Engine.SetLockRefreshIntervalForTest(5 * time.Millisecond)
		refreshFailedCh := make(chan struct{})
		var failNotified atomic.Bool
		devB.Engine.SetLockRefreshEventHookForTest(func(rErr error) {
			if rErr != nil && failNotified.CompareAndSwap(false, true) {
				close(refreshFailedCh)
			}
		})
		devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_upload_objects_before_manifest" {
				select {
				case <-refreshFailedCh:
				case <-time.After(10 * time.Second):
					return errors.New("timed out waiting for lock refresh failure")
				}
			}
			return nil
		})
		if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, armsync.ErrWebDAVLocked) {
			t.Fatalf("expected Sync to abort with ErrWebDAVLocked when lock refresh fails, got %v", err)
		}
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)
		devB.Engine.SetLockRefreshEventHookForTest(nil)
	})
}

// TestSync_StartupJournalReplayAndLastSyncAtOrdering verifies that crashing at after_import_before_materialize
// does NOT bump remotes.last_sync_at, and restarting the Engine immediately
// replays the pending journal before subsequent in-app edits or Sync runs.
func TestSync_StartupJournalReplayAndLastSyncAtOrdering(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dav := synctest.NewFakeWebDAVServer("u", "p")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	devA := newTestDevice(t, "r7-h3-A")
	devB := newTestDevice(t, "r7-h3-B")
	remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
	remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")

	t0 := time.Now().UTC().UnixMilli()
	p0 := synctest.NewUUIDv7(t)
	pdf0 := []byte("%PDF-1.4\nr7-h3-pdf0\n%%EOF\n")
	synctest.SeedPaperWithPDF(t, devA, p0, "H3 Paper", t0, false, pdf0)
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	remBBefore, err := devB.Engine.GetRemote(ctx, remB.ID)
	if err != nil || remBBefore.LastSyncAt == nil {
		t.Fatalf("expected last_sync_at set after completed Sync: %+v err=%v", remBBefore, err)
	}
	lastSyncBefore := *remBBefore.LastSyncAt

	// Peer A updates p0/paper.pdf to pdfA (M1).
	var rel0 string
	_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id = ?`, p0).Scan(&rel0)
	pdfA := []byte("%PDF-1.4\nr7-h3-pdfA-updated\n%%EOF\n")
	sumA := sha256.Sum256(pdfA)
	shaA := hex.EncodeToString(sumA[:])
	if err := os.WriteFile(filepath.Join(devA.LibDir, filepath.FromSlash(rel0)), pdfA, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE attachments SET sha256 = ?, size = ? WHERE paper_id = ?`, shaA, len(pdfA), p0); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, t0+5000, p0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}

	// Peer B advances clock, syncs, and crashes at after_import_before_materialize!
	devB.Engine.SetClockForTest(func() time.Time { return time.UnixMilli(t0 + 60000).UTC() })
	crashErr := errors.New("crash after_import_before_materialize")
	devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
		if phase == "after_import_before_materialize" {
			return crashErr
		}
		return nil
	})
	if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, crashErr) {
		t.Fatalf("expected crash at after_import_before_materialize, got %v", err)
	}
	devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)

	// H3 check 1: remotes.last_sync_at MUST NOT have been bumped before materialization!
	remBAfterCrash, err := devB.Engine.GetRemote(ctx, remB.ID)
	if err != nil {
		t.Fatal(err)
	}
	if remBAfterCrash.LastSyncAt == nil || *remBAfterCrash.LastSyncAt != lastSyncBefore {
		t.Fatalf("last_sync_at bumped before materialization: got %v, want %d", remBAfterCrash.LastSyncAt, lastSyncBefore)
	}

	// H3 check 2: Restarting the Engine immediately replays the pending journal BEFORE
	// any user action touches libraryDir!
	restarted, err := armsync.NewEngine(armsync.EngineOptions{
		Backends:   testBackends(),
		DB:         devB.DB,
		LibraryDir: devB.LibDir,
		DeviceName: "r7-h3-B",
		Secrets:    devB.Secrets,
	})
	if err != nil {
		t.Fatalf("NewEngine restart: %v", err)
	}
	gotAfterRestart, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(rel0)))
	if err != nil || !bytes.Equal(gotAfterRestart, pdfA) {
		t.Fatalf("expected startup journal replay to materialize pdfA immediately: err=%v len=%d", err, len(gotAfterRestart))
	}

	// Now user replaces p0/paper.pdf in-app with pdfUser and runs Sync -> MUST succeed cleanly!
	pdfUser := []byte("%PDF-1.4\nr7-h3-pdfUser-after-restart\n%%EOF\n")
	sumU := sha256.Sum256(pdfUser)
	shaU := hex.EncodeToString(sumU[:])
	if err := os.WriteFile(filepath.Join(devB.LibDir, filepath.FromSlash(rel0)), pdfUser, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE attachments SET sha256 = ?, size = ? WHERE paper_id = ?`, shaU, len(pdfUser), p0); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, t0+70000, p0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync after restart + in-app edit failed: %v", err)
	}
	gotFinal, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(rel0)))
	if err != nil || !bytes.Equal(gotFinal, pdfUser) {
		t.Fatalf("pdfUser was clobbered after restart Sync: err=%v len=%d", err, len(gotFinal))
	}
}

// TestSync_TrashedPrivatePlaceholderRetainedUntilLocalPurge verifies that a soft-deleted (Trash) private=1 paper with
// a state='remote' placeholder keeps its SHA in Retained[deviceID] across the
// 30-day Trash retention window so peer GC cannot delete it before local purge.
func TestSync_TrashedPrivatePlaceholderRetainedUntilLocalPurge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dav := synctest.NewFakeWebDAVServer("u", "p")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	t0 := time.Now().UTC().Truncate(time.Second)
	var nowMS atomic.Int64
	nowMS.Store(t0.UnixMilli())
	clock := func() time.Time { return time.UnixMilli(nowMS.Load()).UTC() }

	devA := newTestDevice(t, "r7-h6-A")
	devB := newTestDevice(t, "r7-h6-B")
	devA.Engine.SetClockForTest(clock)
	devB.Engine.SetClockForTest(clock)

	remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
	remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u", OnDemandPDF: true, IncludePrivate: false}}, "p")

	p0 := synctest.NewUUIDv7(t)
	pdf0 := []byte("%PDF-1.4\nr7-h6-trashed-private-placeholder\n%%EOF\n")
	sum0 := sha256.Sum256(pdf0)
	sha0 := hex.EncodeToString(sum0[:])
	obj0, _ := webdavObjectPath(sha0)

	synctest.SeedPaperWithPDF(t, devA, p0, "H6 Trashed Private Paper", t0.UnixMilli(), false, pdf0)
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	var att0ID string
	_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT id FROM attachments WHERE paper_id = ?`, p0).Scan(&att0ID)

	// Peer B marks p0 private=1 AND moves p0 to Trash (deleted_at = t1), then syncs M1.
	t1 := t0.Add(time.Hour)
	nowMS.Store(t1.UnixMilli())
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, deleted_at = ?, updated_at = ? WHERE id = ?`, t1.UnixMilli(), t1.UnixMilli(), p0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	// Peer A syncs M1, advances 8 days (22 days before Trash expiry), and runs PruneWebDAV.
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	nowMS.Store(t1.Add(8 * 24 * time.Hour).UnixMilli())
	if _, err := pruneWebDAV(ctx, devA, remA.ID); err != nil {
		t.Fatal(err)
	}
	dav.Mu.Lock()
	_, alive := dav.Files[obj0]
	dav.Mu.Unlock()
	if !alive {
		t.Fatalf("GC deleted %s for trashed private=1 paper before local purge!", obj0)
	}

	// At t1+9d, user on B restores p0 from Trash, enables IncludePrivate, and downloads att0 -> succeeds!
	nowMS.Store(t1.Add(9 * 24 * time.Hour).UnixMilli())
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = NULL, updated_at = ? WHERE id = ?`, nowMS.Load(), p0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	incPriv := true
	if _, err := devB.Engine.UpdateRemote(ctx, remB.ID, armsync.RemoteUpdatePatch{IncludePrivate: &incPriv}); err != nil {
		t.Fatal(err)
	}
	if err := devB.Engine.DownloadAttachment(ctx, remB.ID, att0ID); err != nil {
		t.Fatalf("DownloadAttachment after restoring trashed private paper failed: %v", err)
	}
}

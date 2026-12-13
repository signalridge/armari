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
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_WebDAV_CrashAfterImportBeforeMaterializeReplaysStaleCollisionAndPeerDeletes verifies:
// the durable sync_materialization_journal records copies, conflict renames,
// stale-collision removals, peer deletions, and purged paper directories inside
// the SQLite Import transaction and replays ALL of them idempotently on recovery.
func TestSync_WebDAV_CrashAfterImportBeforeMaterializeReplaysStaleCollisionAndPeerDeletes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("stale_collision_replayed_on_recovery_prevents_changed_corruption", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("u", "p")
		srv := httptest.NewServer(dav)
		defer srv.Close()

		devA := newTestDevice(t, "r5-dav-coll-A")
		devB := newTestDevice(t, "r5-dav-coll-B")

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u", OnDemandPDF: true}}, "p")
		if err != nil {
			t.Fatal(err)
		}

		// Baseline M0 with shared paper p0.
		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, p0, "Shared Paper", t0, false, []byte("%PDF-1.4\nmain-r5\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Offline: A adds earlier supp.pdf (attA, pdfA); OnDemandPDF=true B adds later supp.pdf (attB, pdfB).
		t1 := max(t0+2000, time.Now().UTC().UnixMilli()+1000)
		attA := synctest.NewUUIDv7(t)
		attB := synctest.NewUUIDv7(t)
		pdfA := []byte("%PDF-1.4\nr5-earlier-A\n%%EOF\n")
		pdfB := []byte("%PDF-1.4\nr5-later-B\n%%EOF\n")
		suppRel := path.Join(armsync.PaperRelDir(p0), "supp.pdf")

		addSupp := func(dev *testDevice, attID string, data []byte, addedAt int64) {
			full := filepath.Join(dev.LibDir, filepath.FromSlash(suppRel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, data, 0o644); err != nil {
				t.Fatal(err)
			}
			sha, sz, err := armsync.FileSHA256AndSize(full)
			if err != nil {
				t.Fatal(err)
			}
			if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `
					INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
					VALUES (?, ?, 'supplement', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
				`, attID, p0, suppRel, sha, sz, addedAt, addedAt)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}

		addSupp(devA, attA, pdfA, t1)
		addSupp(devB, attB, pdfB, t1+500)

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Crash B right after SQLite Import commits M2 + journal, BEFORE materialization.
		crashErr := errors.New("simulated crash at after_import_before_materialize")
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

		// Recovery sync on B (remoteChanged == false): MUST replay the ENTIRE journal
		// including stale-collision removal of pdfB at supp.pdf!
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("recovery sync B: %v", err)
		}
		if _, err := os.Stat(filepath.Join(devB.LibDir, filepath.FromSlash(suppRel))); !os.IsNotExist(err) {
			t.Fatalf("stale colliding pdfB still present at %s after journal replay (err=%v)", suppRel, err)
		}

		// Device A edits p0's title (M3) and pushes; B syncs M3.
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Edited Title M3', updated_at = ? WHERE id = ?`, t1+4000, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("B sync M3: %v", err)
		}

		// attA.state MUST still be 'remote' (NOT corrupted to 'changed'), and DownloadAttachment succeeds!
		var stateA, pathB, stateB string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, attA).Scan(&stateA); err != nil {
			t.Fatal(err)
		}
		if stateA != "remote" {
			t.Fatalf("CORRUPTION — attA.state = %q after M3, want remote", stateA)
		}
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT path, state FROM attachments WHERE id = ?`, attB).Scan(&pathB, &stateB); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(pathB, "-conflict-") || stateB != "ok" {
			t.Fatalf("attB = (%q, %q), want conflict path and ok", pathB, stateB)
		}
		gotB, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(pathB)))
		if err != nil || !bytes.Equal(gotB, pdfB) {
			t.Fatalf("attB bytes mismatch on B: err=%v len=%d", err, len(gotB))
		}
		if err := devB.Engine.DownloadAttachment(ctx, remB.ID, attA); err != nil {
			t.Fatalf("DownloadAttachment attA: %v", err)
		}
		gotA, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(suppRel)))
		if err != nil || !bytes.Equal(gotA, pdfA) {
			t.Fatalf("attA downloaded bytes mismatch on B: err=%v len=%d", err, len(gotA))
		}
		synctest.AssertSQLiteIntegrityOK(t, ctx, devA)
		synctest.AssertSQLiteIntegrityOK(t, ctx, devB)
	})

	t.Run("peer_deleted_pdf_and_purged_paper_dir_replayed_without_orphans", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("u", "p")
		srv := httptest.NewServer(dav)
		defer srv.Close()

		devA := newTestDevice(t, "r5-dav-orphan-A")
		devB := newTestDevice(t, "r5-dav-orphan-B")

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		pKeep := synctest.NewUUIDv7(t)
		pPurge := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pKeep, "Surviving Paper", t0, false, []byte("%PDF-1.4\nkeep\n%%EOF\n"))
		synctest.SeedPaperWithPDF(t, devA, pPurge, "Purged Paper", t0, false, []byte("%PDF-1.4\npurge\n%%EOF\n"))

		// Add supplement PDF to pKeep.
		suppID := synctest.NewUUIDv7(t)
		suppRel := path.Join(armsync.PaperRelDir(pKeep), "supp.pdf")
		suppFullA := filepath.Join(devA.LibDir, filepath.FromSlash(suppRel))
		if err := os.WriteFile(suppFullA, []byte("%PDF-1.4\nsupp-to-delete\n%%EOF\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		suppSHA, suppSz, _ := armsync.FileSHA256AndSize(suppFullA)
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
				VALUES (?, ?, 'supplement', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
			`, suppID, pKeep, suppRel, suppSHA, suppSz, t0, t0)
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

		// Peer A deletes supp.pdf from pKeep and purges pPurge completely.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE id = ?`, suppID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, pPurge)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(suppFullA)
		_ = os.RemoveAll(filepath.Join(devA.LibDir, filepath.FromSlash(armsync.PaperRelDir(pPurge))))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Device B crashes right after SQLite Import commits (before journal replay!).
		crashErr := errors.New("simulated crash before cleanup")
		devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_import_before_materialize" {
				return crashErr
			}
			return nil
		})
		if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, crashErr) {
			t.Fatalf("expected crash before materialize, got %v", err)
		}
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)

		// Recovery sync on B MUST replay peer deletion & purged paper dir removal cleanly!
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("recovery sync B: %v", err)
		}
		if _, err := os.Stat(filepath.Join(devB.LibDir, filepath.FromSlash(suppRel))); !os.IsNotExist(err) {
			t.Fatalf("ORPHAN — deleted supp.pdf still exists in B libraryDir after recovery (err=%v)", err)
		}
		if _, err := os.Stat(filepath.Join(devB.LibDir, filepath.FromSlash(armsync.PaperRelDir(pPurge)))); !os.IsNotExist(err) {
			t.Fatalf("ORPHAN — purged paper dir still exists in B libraryDir after recovery (err=%v)", err)
		}
		synctest.AssertSQLiteIntegrityOK(t, ctx, devB)
	})
}

// TestSync_WebDAV_TwoPeerGCRaceWithObjectReuseAndGracePeriod verifies:
// when Peer A marks shaX in gc_candidates, Peer B reusing shaX MUST upload it
// with an unconditional PUT (no If-None-Match) and remove it from gc_candidates
// in the same conditional manifest PUT; Peer A re-reading the current manifest
// right before sweeping never deletes shaX even if Peer A's clock passed the
// 7-day grace period.
func TestSync_WebDAV_TwoPeerGCRaceWithObjectReuseAndGracePeriod(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dav := synctest.NewFakeWebDAVServer("u", "p")
	var mu sync.Mutex
	putIfNoneMatchOnSHA := make(map[string][]string) // objPath -> observed If-None-Match headers

	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			rel := strings.Trim(r.URL.Path, "/")
			mu.Lock()
			putIfNoneMatchOnSHA[rel] = append(putIfNoneMatchOnSHA[rel], r.Header.Get("If-None-Match"))
			mu.Unlock()
		}
		dav.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(wrapped)
	defer srv.Close()

	devA := newTestDevice(t, "r5-gc-race-A")
	devB := newTestDevice(t, "r5-gc-race-B")
	devC := newTestDevice(t, "r5-gc-race-C")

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

	baseTime := time.Now().UTC()
	devA.Engine.SetClockForTest(func() time.Time { return baseTime })
	devB.Engine.SetClockForTest(func() time.Time { return baseTime })

	// M0: p0 has pdfX (shaX), synced to A and B.
	p0 := synctest.NewUUIDv7(t)
	pdfX := []byte("%PDF-1.4\nreused-content-addressed-blob-r5\n%%EOF\n")
	sumX := sha256.Sum256(pdfX)
	shaX := hex.EncodeToString(sumX[:])
	objPathX, err := webdavObjectPath(shaX)
	if err != nil {
		t.Fatal(err)
	}
	synctest.SeedPaperWithPDF(t, devA, p0, "Original Paper", baseTime.UnixMilli(), false, pdfX)
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	// M1: Peer A deletes p0 -> shaX enters gc_candidates; Peer B syncs M1.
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

	// Verify shaX is in M1.GCCandidates.
	dav.Mu.Lock()
	var mf1 Manifest
	_ = json.Unmarshal(dav.Files[ManifestName], &mf1)
	dav.Mu.Unlock()
	if _, isCand := mf1.GCCandidates[shaX]; !isCand {
		t.Fatalf("expected shaX %s in M1 gc_candidates, got %+v", shaX, mf1.GCCandidates)
	}

	// M2: Peer A adds p99 with clock advanced past 7-day grace window; right BEFORE
	// A's Step 6 GC sweep runs, Peer B adds pNew with identical pdfX (shaX) and commits M3!
	p99 := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devA, p99, "Unrelated Paper 99", baseTime.UnixMilli()+1000, false, []byte("%PDF-1.4\np99\n%%EOF\n"))
	pNew := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devB, pNew, "Reused PDF Paper", baseTime.UnixMilli()+2000, false, pdfX)

	// Advance A's clock past 7-day grace so A WOULD sweep shaX if it did not re-read M3!
	afterGrace := baseTime.Add(armsync.WebDAVGCGracePeriod + time.Hour)
	devA.Engine.SetClockForTest(func() time.Time { return afterGrace })
	devB.Engine.SetClockForTest(func() time.Time { return afterGrace })

	mu.Lock()
	putIfNoneMatchOnSHA[objPathX] = nil // reset to observe Peer B's PUT header specifically
	mu.Unlock()

	raced := false
	devA.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
		if phase == "after_cache_write_before_gc" && !raced {
			raced = true
			// Peer B syncs M3 referencing candidate shaX right before Peer A's sweep!
			_, err := devB.Engine.Sync(ctx, remB.ID)
			return err
		}
		return nil
	})
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("devA sync M2 + race sweep: %v", err)
	}
	devA.Engine.SetWebDAVSyncPhaseHookForTest(nil)
	if !raced {
		t.Fatalf("expected race hook to fire before GC sweep")
	}

	// Verify Peer B issued an UNCONDITIONAL PUT (If-None-Match == "") for candidate shaX!
	mu.Lock()
	headers := append([]string(nil), putIfNoneMatchOnSHA[objPathX]...)
	mu.Unlock()
	sawUnconditional := false
	for _, h := range headers {
		if h == "" {
			sawUnconditional = true
		}
	}
	if !sawUnconditional {
		t.Fatalf("expected unconditional PUT (no If-None-Match) for candidate %s, observed headers=%v", objPathX, headers)
	}

	// Verify shaX is STILL on the WebDAV server and NOT in current gc_candidates,
	// and a fresh Peer C syncs M3 cleanly with zero 404!
	dav.Mu.Lock()
	_, stillOnServer := dav.Files[objPathX]
	var mfCur Manifest
	_ = json.Unmarshal(dav.Files[ManifestName], &mfCur)
	dav.Mu.Unlock()
	if !stillOnServer {
		t.Fatalf("GC RACE DATA LOSS — %s was deleted while referenced by M3!", objPathX)
	}
	if _, stillCand := mfCur.GCCandidates[shaX]; stillCand {
		t.Fatalf("expected shaX removed from gc_candidates after Peer B referenced it, got %+v", mfCur.GCCandidates)
	}

	if _, err := devC.Engine.Sync(ctx, remC.ID); err != nil {
		t.Fatalf("fresh Peer C sync M3 failed (404?): %v", err)
	}
	gotOnC, err := os.ReadFile(filepath.Join(devC.LibDir, filepath.FromSlash(path.Join(armsync.PaperRelDir(pNew), "paper.pdf"))))
	if err != nil || !bytes.Equal(gotOnC, pdfX) {
		t.Fatalf("Peer C pNew PDF mismatch: err=%v len=%d", err, len(gotOnC))
	}
	synctest.AssertSQLiteIntegrityOK(t, ctx, devC)
}

// TestSync_WebDAV_RestoreAfterPurgeProtectedDuringGraceWindow verifies:
// after Peer A purges an expired tombstone paper (moving sha0 into gc_candidates),
// unrelated syncs by Peer A within the 7-day grace period do NOT delete sha0, so
// an OnDemandPDF=true Peer B restoring the paper succeeds and removes sha0 from
// gc_candidates without 404.
func TestSync_WebDAV_RestoreAfterPurgeProtectedDuringGraceWindow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dav := synctest.NewFakeWebDAVServer("u", "p")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	devA := newTestDevice(t, "r5-restore-A")
	devB := newTestDevice(t, "r5-restore-B")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
	if err != nil {
		t.Fatal(err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u", OnDemandPDF: true}}, "p")
	if err != nil {
		t.Fatal(err)
	}

	baseTime := time.Now().UTC()
	devA.Engine.SetClockForTest(func() time.Time { return baseTime })
	devB.Engine.SetClockForTest(func() time.Time { return baseTime })

	// M0: 29-day soft-deleted paper p0 synced to A and OnDemandPDF=true B.
	p0 := synctest.NewUUIDv7(t)
	pdf0 := []byte("%PDF-1.4\nrestore-after-purge-grace-r5\n%%EOF\n")
	synctest.SeedPaperWithPDF(t, devA, p0, "Purged Then Restored", baseTime.UnixMilli()-31*24*3600*1000, false, pdf0)
	delAt := baseTime.UnixMilli() - 29*24*3600*1000
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = ?, updated_at = ? WHERE id = ?`, delAt, delAt, p0)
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

	// M1: Peer A's clock passes 30 days -> A purges p0 (sha0 enters gc_candidates).
	purgeTime := baseTime.Add(3 * 24 * time.Hour)
	devA.Engine.SetClockForTest(func() time.Time { return purgeTime })
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}

	// M2: Peer A syncs an unrelated edit 2 days later (still within 7-day grace!).
	// Previously (1-gen grace), M2 immediately GC-deleted sha0 and broke Peer B!
	devA.Engine.SetClockForTest(func() time.Time { return purgeTime.Add(2 * 24 * time.Hour) })
	pOther := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devA, pOther, "Unrelated Edit M2", purgeTime.UnixMilli()+1000, false, []byte("%PDF-1.4\nother\n%%EOF\n"))
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}

	// Peer B (OnDemandPDF=true) restores p0 locally and syncs against M2!
	devB.Engine.SetClockForTest(func() time.Time { return purgeTime.Add(2*24*time.Hour + time.Minute) })
	if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = NULL, venue = 'RestoredDuringGrace', updated_at = ? WHERE id = ?`, purgeTime.UnixMilli()+2000, p0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Peer B restore sync failed against M2: %v", err)
	}

	// B downloads p0's PDF -> MUST succeed (zero 404)!
	var att0 string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT id FROM attachments WHERE paper_id = ?`, p0).Scan(&att0); err != nil {
		t.Fatal(err)
	}
	if err := devB.Engine.DownloadAttachment(ctx, remB.ID, att0); err != nil {
		t.Fatalf("DownloadAttachment failed after restore-during-grace: %v", err)
	}
	gotPDF, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(path.Join(armsync.PaperRelDir(p0), "paper.pdf"))))
	if err != nil || !bytes.Equal(gotPDF, pdf0) {
		t.Fatalf("restored p0 PDF mismatch: err=%v len=%d", err, len(gotPDF))
	}
	synctest.AssertSQLiteIntegrityOK(t, ctx, devB)
}

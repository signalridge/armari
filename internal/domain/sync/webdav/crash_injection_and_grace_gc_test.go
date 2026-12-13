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
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_WebDAVReal412RacePreservesPeerEditsAndRestoredPDFs verifies:
// because WebDAV objects are immutable and content-addressed under objects/<aa>/<sha256>
// and deletions happen only as post-commit GC, a real concurrent 412 race never
// mutates or deletes live remote data before the manifest CAS succeeds.
func TestSync_WebDAVReal412RacePreservesPeerEditsAndRestoredPDFs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("concurrent_412_race_preserves_peer_committed_edits", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("u", "p")
		srv := httptest.NewServer(dav)
		defer srv.Close()

		devA := newTestDevice(t, "r3-dav412-A")
		devB := newTestDevice(t, "r3-dav412-B")

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, p0, "Shared Paper", t0, false, []byte("%PDF-1.4\nshared-dav\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		t1 := max(t0+2000, time.Now().UTC().UnixMilli()+1000)
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET abstract = 'B abstract', updated_at = ? WHERE id = ?`, t1, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// Right after B fetches M0 + ETag0, A edits p0.venue='OSDI' and commits M1!
		raced := false
		devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_fetch_manifest" && !raced {
				raced = true
				if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'OSDI', updated_at = ? WHERE id = ?`, t1+100, p0)
					return err
				}); err != nil {
					return err
				}
				_, err := devA.Engine.Sync(ctx, remA.ID)
				return err
			}
			return nil
		})

		resB, err := devB.Engine.Sync(ctx, remB.ID)
		if err != nil {
			t.Fatalf("devB Sync during 412 race: %v", err)
		}
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)
		if !raced || resB.Retries < 1 {
			t.Fatalf("expected real 412 retry on B, got raced=%v retries=%d", raced, resB.Retries)
		}

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA post-race Sync: %v", err)
		}

		for _, dev := range []*testDevice{devA, devB} {
			synctest.AssertSQLiteIntegrityOK(t, ctx, dev)
			var venue, abstract string
			if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT COALESCE(venue,''), COALESCE(abstract,'') FROM papers WHERE id = ?`, p0).Scan(&venue, &abstract); err != nil {
				t.Fatal(err)
			}
			if venue != "OSDI" || abstract != "B abstract" {
				t.Fatalf("%s: DATA LOSS after WebDAV 412 race: got (venue=%q, abstract=%q), want (OSDI, 'B abstract')", dev.Name, venue, abstract)
			}
		}
	})

	t.Run("concurrent_412_race_purge_vs_restore_preserves_pdf", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("u", "p")
		srv := httptest.NewServer(dav)
		defer srv.Close()

		devA := newTestDevice(t, "r3-davpurge-A")
		devB := newTestDevice(t, "r3-davpurge-B")

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		if err != nil {
			t.Fatal(err)
		}

		// Seed paper p2 already soft-deleted 29 days ago (not yet expired).
		now := time.Now().UTC().UnixMilli()
		p2 := synctest.NewUUIDv7(t)
		pdfP2 := []byte("%PDF-1.4\nrestored-under-412-race\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p2, "Trash Paper", now-31*24*3600*1000, false, pdfP2)
		delAt := now - 29*24*3600*1000
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = ?, updated_at = ? WHERE id = ?`, delAt, delAt, p2)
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

		// Advance B's clock past 30-day retention so B purges p2 during its sync.
		devB.Engine.SetClockForTest(func() time.Time { return time.UnixMilli(now + 3*24*3600*1000).UTC() })

		// After B fetches M0 (with p2 still soft-deleted), A restores p2 and commits M1!
		raced := false
		devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_fetch_manifest" && !raced {
				raced = true
				restoreTS := now + 1000
				if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = NULL, venue = 'Restored', updated_at = ? WHERE id = ?`, restoreTS, p2)
					return err
				}); err != nil {
					return err
				}
				_, err := devA.Engine.Sync(ctx, remA.ID)
				return err
			}
			return nil
		})

		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB Sync during purge-vs-restore 412 race: %v", err)
		}
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)
		if !raced {
			t.Fatalf("expected race hook to fire")
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA post-race Sync: %v", err)
		}

		pdfRel := path.Join(armsync.PaperRelDir(p2), "paper.pdf")
		for _, dev := range []*testDevice{devA, devB} {
			synctest.AssertSQLiteIntegrityOK(t, ctx, dev)
			var venue string
			if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT COALESCE(venue,'') FROM papers WHERE id = ? AND deleted_at IS NULL`, p2).Scan(&venue); err != nil {
				t.Fatalf("%s: restored paper p2 missing: %v", dev.Name, err)
			}
			if venue != "Restored" {
				t.Fatalf("%s: p2.venue = %q, want Restored", dev.Name, venue)
			}
			gotPDF, err := os.ReadFile(filepath.Join(dev.LibDir, filepath.FromSlash(pdfRel)))
			if err != nil || !bytes.Equal(gotPDF, pdfP2) {
				t.Fatalf("%s: DATA LOSS — p2 PDF missing/corrupt after 412 race: err=%v len=%d", dev.Name, err, len(gotPDF))
			}
		}
	})
}

// TestSync_WebDAVCrashInjectionEveryBoundary verifies:
// injecting crashes at EVERY WebDAV step boundary with two devices and concurrent
// edits (including a conflicting note and post-Import peer deletes/purges) must:
//   - leave the WebDAV server consistent for peers at all times,
//   - never duplicate "# 冲突副本" notes on recovery after post-manifest pre-Import crashes,
//   - never resurrect purged papers or deleted collections after post-Import crashes,
//   - converge to identical state on both devices with PRAGMA integrity_check == ok.
func TestSync_WebDAVCrashInjectionEveryBoundary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	phases := []string{
		"after_export",
		"after_fetch_manifest",
		"after_upload_objects_before_manifest",
		"after_manifest_put_before_import",
		"after_stage_before_import",
		"after_import_before_materialize",
		"after_import_before_cache_write",
		"after_cache_write_before_gc",
	}

	for _, crashPhase := range phases {
		crashPhase := crashPhase
		t.Run("webdav_crash_"+crashPhase, func(t *testing.T) {
			dav := synctest.NewFakeWebDAVServer("u", "p")
			srv := httptest.NewServer(dav)
			defer srv.Close()

			devA := newTestDevice(t, "r3-dav-A-"+crashPhase)
			devB := newTestDevice(t, "r3-dav-B-"+crashPhase)

			remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
			if err != nil {
				t.Fatal(err)
			}
			remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
			if err != nil {
				t.Fatal(err)
			}

			// Shared baseline M0: p0 (with PDF + note n0), pDel, collection cDel.
			t0 := time.Now().UTC().UnixMilli()
			p0 := synctest.NewUUIDv7(t)
			pDel := synctest.NewUUIDv7(t)
			cDel := synctest.NewUUIDv7(t)
			n0 := synctest.NewUUIDv7(t)
			pdf0 := []byte("%PDF-1.4\ndav-base-p0\n%%EOF\n")
			synctest.SeedPaperWithPDF(t, devA, p0, "Shared Paper", t0, false, pdf0)
			synctest.SeedPaperWithPDF(t, devA, pDel, "To Be Purged", t0, false, []byte("%PDF-1.4\nto-purge\n%%EOF\n"))
			if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO collections (id, name, position) VALUES (?, 'Temp Collection', 0)`, cDel); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `
					INSERT INTO notes (id, paper_id, body_md, created_at, updated_at)
					VALUES (?, ?, 'base body', ?, ?)
				`, n0, p0, t0, t0)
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

			// Concurrent edits on A and B (including concurrent note conflict on n0).
			t1 := max(t0+2000, time.Now().UTC().UnixMilli()+1000)
			pA := synctest.NewUUIDv7(t)
			pB := synctest.NewUUIDv7(t)
			pdfA := []byte("%PDF-1.4\ndav-from-A\n%%EOF\n")
			pdfB := []byte("%PDF-1.4\ndav-from-B\n%%EOF\n")
			synctest.SeedPaperWithPDF(t, devA, pA, "Paper A", t1, false, pdfA)
			synctest.SeedPaperWithPDF(t, devB, pB, "Paper B", t1+50, false, pdfB)
			if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'OSDI', updated_at = ? WHERE id = ?`, t1+200, p0); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `UPDATE notes SET body_md = 'remote note edit', updated_at = ? WHERE id = ?`, t1+200, n0)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `UPDATE papers SET abstract = 'B abstract', updated_at = ? WHERE id = ?`, t1+100, p0); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `UPDATE notes SET body_md = 'local note edit', updated_at = ? WHERE id = ?`, t1+100, n0)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			// Device A pushes M1 first.
			if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
				t.Fatal(err)
			}

			// Inject crash on Device B at crashPhase.
			injectedErr := errors.New("simulated webdav crash at " + crashPhase)
			hit := false
			devB.Engine.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
				if phase == crashPhase {
					hit = true
					return injectedErr
				}
				return nil
			})
			if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, injectedErr) {
				t.Fatalf("phase %s: expected injected crash error, got %v (hit=%v)", crashPhase, err, hit)
			}
			devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)

			// Peer A MUST still be able to sync cleanly against the server while B is crashed,
			// AND we test peer purging pDel + deleting cDel to verify zero resurrection when
			// B recovers from post-Import crashes!
			if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
				t.Fatalf("phase %s: peer A sync broken while B crashed: %v", crashPhase, err)
			}
			if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, pDel); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `DELETE FROM collections WHERE id = ?`, cDel)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
				t.Fatalf("phase %s: peer A delete sync failed: %v", crashPhase, err)
			}

			// Recovery sync on B, then sync on A so both converge.
			if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
				t.Fatalf("phase %s: recovery sync B failed: %v", crashPhase, err)
			}
			if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
				t.Fatalf("phase %s: post-recovery sync A failed: %v", crashPhase, err)
			}

			for _, dev := range []*testDevice{devA, devB} {
				synctest.AssertSQLiteIntegrityOK(t, ctx, dev)

				for _, want := range []struct {
					pid string
					pdf []byte
				}{
					{p0, pdf0},
					{pA, pdfA},
					{pB, pdfB},
				} {
					var cnt int
					_ = dev.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM papers WHERE id = ? AND deleted_at IS NULL`, want.pid).Scan(&cnt)
					if cnt != 1 {
						t.Fatalf("phase %s (%s): DATA LOSS paper %s count=%d, want 1", crashPhase, dev.Name, want.pid, cnt)
					}
					var rel string
					if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id = ?`, want.pid).Scan(&rel); err != nil {
						t.Fatalf("phase %s (%s): missing attachment row for %s: %v", crashPhase, dev.Name, want.pid, err)
					}
					gotPDF, err := os.ReadFile(filepath.Join(dev.LibDir, filepath.FromSlash(rel)))
					if err != nil || !bytes.Equal(gotPDF, want.pdf) {
						t.Fatalf("phase %s (%s): PDF missing/corrupt for %s: err=%v len=%d", crashPhase, dev.Name, want.pid, err, len(gotPDF))
					}
				}

				var venue, abstract string
				_ = dev.DB.Reader().QueryRowContext(ctx, `SELECT COALESCE(venue,''), COALESCE(abstract,'') FROM papers WHERE id = ?`, p0).Scan(&venue, &abstract)
				if venue != "OSDI" || abstract != "B abstract" {
					t.Fatalf("phase %s (%s): p0 got (venue=%q, abstract=%q), want (OSDI, 'B abstract')", crashPhase, dev.Name, venue, abstract)
				}

				// Verify ZERO duplicate conflict-copy notes (must be exactly 2: winner + 1 deterministic copy).
				var noteCount int
				_ = dev.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM notes WHERE paper_id = ?`, p0).Scan(&noteCount)
				if noteCount != 2 {
					t.Fatalf("phase %s (%s): expected exactly 2 notes on p0 (no duplicate 冲突副本), got %d", crashPhase, dev.Name, noteCount)
				}

				// Verify ZERO resurrection of purged paper pDel and deleted collection cDel.
				var delPaperCnt, delCollCnt int
				_ = dev.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM papers WHERE id = ?`, pDel).Scan(&delPaperCnt)
				_ = dev.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM collections WHERE id = ?`, cDel).Scan(&delCollCnt)
				if delPaperCnt != 0 || delCollCnt != 0 {
					t.Fatalf("phase %s (%s): RESURRECTION detected: pDel=%d cDel=%d, want 0, 0", crashPhase, dev.Name, delPaperCnt, delCollCnt)
				}
			}
		})
	}
}

// TestSync_WebDAVOnDemandCollisionAndGraceGCAndCorruptObject verifies:
//   - OnDemandPDF=true same-filename attachment collision preserves
//     the remote PDF at its conflict-renamed path without 404 or data loss.
//   - 1-generation grace GC: removed objects stay readable on WebDAV for 1
//     manifest generation after removal and are deleted on the following commit.
//   - Missing or SHA-corrupted WebDAV objects referenced by manifest fail closed.
func TestSync_WebDAVOnDemandCollisionAndGraceGCAndCorruptObject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("ondemand_same_filename_collision_preserves_remote_pdf", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("u", "p")
		srv := httptest.NewServer(dav)
		defer srv.Close()

		devA := newTestDevice(t, "r3-odcoll-A")
		devB := newTestDevice(t, "r3-odcoll-B")

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u", OnDemandPDF: true}}, "p")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, p0, "Collision Paper", t0, false, []byte("%PDF-1.4\nmain\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Both devices offline-add supp.pdf with different content; B has earlier added_at
		// so B keeps supp.pdf and A's remote attachment is renamed to supp-conflict-<sha8>.pdf.
		t1 := max(t0+2000, time.Now().UTC().UnixMilli()+1000)
		attB := synctest.NewUUIDv7(t)
		attA := synctest.NewUUIDv7(t)
		pdfB := []byte("%PDF-1.4\nlocal-supp-B\n%%EOF\n")
		pdfA := []byte("%PDF-1.4\nremote-supp-A\n%%EOF\n")
		suppRel := path.Join(armsync.PaperRelDir(p0), "supp.pdf")

		writeManagedAtt := func(dev *testDevice, attID string, data []byte, addedAt int64) {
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

		writeManagedAtt(devB, attB, pdfB, t1)
		writeManagedAtt(devA, attA, pdfA, t1+500)

		// A pushes first; OnDemandPDF=true B merges and pushes.
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("OnDemandPDF B sync with same-filename collision: %v", err)
		}

		// B MUST be able to download A's renamed remote PDF without 404!
		if err := devB.Engine.DownloadAttachment(ctx, remB.ID, attA); err != nil {
			t.Fatalf("DATA LOSS — DownloadAttachment for renamed remote attA failed: %v", err)
		}
		var pathAOnB string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE id = ?`, attA).Scan(&pathAOnB); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(pathAOnB, "-conflict-") {
			t.Fatalf("expected conflict-renamed path for attA, got %q", pathAOnB)
		}
		gotAOnB, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(pathAOnB)))
		if err != nil || !bytes.Equal(gotAOnB, pdfA) {
			t.Fatalf("attA bytes mismatch on B: err=%v len=%d", err, len(gotAOnB))
		}

		// A pulls and must have both supp.pdf (pdfB) and renamed supp-conflict-*.pdf (pdfA).
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA sync after collision: %v", err)
		}
		synctest.AssertSQLiteIntegrityOK(t, ctx, devA)
		synctest.AssertSQLiteIntegrityOK(t, ctx, devB)

		gotBOnA, err := os.ReadFile(filepath.Join(devA.LibDir, filepath.FromSlash(suppRel)))
		if err != nil || !bytes.Equal(gotBOnA, pdfB) {
			t.Fatalf("attB bytes mismatch on A: err=%v len=%d", err, len(gotBOnA))
		}
		gotAOnA, err := os.ReadFile(filepath.Join(devA.LibDir, filepath.FromSlash(pathAOnB)))
		if err != nil || !bytes.Equal(gotAOnA, pdfA) {
			t.Fatalf("attA bytes mismatch on A: err=%v len=%d", err, len(gotAOnA))
		}
	})

	t.Run("grace_one_generation_gc", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("u", "p")
		srv := httptest.NewServer(dav)
		defer srv.Close()

		devA := newTestDevice(t, "r3-gc-A")
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		p1 := synctest.NewUUIDv7(t)
		pdf1 := []byte("%PDF-1.4\ngc-tracked-pdf-1\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p1, "GC Paper 1", t0, false, pdf1)
		pdf1Sum := sha256.Sum256(pdf1)
		pdf1ObjPath, err := webdavObjectPath(hex.EncodeToString(pdf1Sum[:]))
		if err != nil {
			t.Fatal(err)
		}

		// M1: p1 uploaded.
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		dav.Mu.Lock()
		_, hasM1 := dav.Files[pdf1ObjPath]
		dav.Mu.Unlock()
		if !hasM1 {
			t.Fatalf("expected %s to exist after M1", pdf1ObjPath)
		}

		// M2: purge p1 -> pdf1ObjPath enters gc_candidates and stays alive during the 7-day grace window.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, p1)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		dav.Mu.Lock()
		_, hasM2 := dav.Files[pdf1ObjPath]
		dav.Mu.Unlock()
		if !hasM2 {
			t.Fatalf("expected 7-day grace period to retain %s during M2", pdf1ObjPath)
		}

		// M3 (before 7-day grace expires): still retained on server!
		p2 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, p2, "GC Paper 2", t0+3000, false, []byte("%PDF-1.4\ngc-paper-2\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		dav.Mu.Lock()
		_, hasM3 := dav.Files[pdf1ObjPath]
		dav.Mu.Unlock()
		if !hasM3 {
			t.Fatalf("expected %s to remain protected before 7-day grace period elapses", pdf1ObjPath)
		}

		// M4 (after 7-day grace period elapses): an idle Sync does NOT sweep (G1),
		// and the separate exclusive-lock PruneWebDAV step deletes pdf1ObjPath
		// and removes it from gc_candidates.
		devA.Engine.SetClockForTest(func() time.Time { return time.UnixMilli(t0).UTC().Add(armsync.WebDAVGCGracePeriod + time.Hour) })
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		dav.Mu.Lock()
		_, stillAfterIdle := dav.Files[pdf1ObjPath]
		dav.Mu.Unlock()
		if !stillAfterIdle {
			t.Fatalf("expected idle Sync NOT to delete %s (G1 removes idle-sync sweep)", pdf1ObjPath)
		}
		deletedCount, err := pruneWebDAV(ctx, devA, remA.ID)
		if err != nil {
			t.Fatalf("PruneWebDAV: %v", err)
		}
		if deletedCount == 0 {
			t.Fatalf("expected PruneWebDAV to delete expired candidate %s", pdf1ObjPath)
		}
		dav.Mu.Lock()
		_, hasM4 := dav.Files[pdf1ObjPath]
		dav.Mu.Unlock()
		if hasM4 {
			t.Fatalf("expected %s to be garbage-collected by PruneWebDAV after 7-day grace period elapsed", pdf1ObjPath)
		}
	})

	t.Run("missing_or_corrupt_object_fails_closed", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("u", "p")
		srv := httptest.NewServer(dav)
		defer srv.Close()

		devA := newTestDevice(t, "r3-corrupt-A")
		devB := newTestDevice(t, "r3-corrupt-B")
		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Now().UTC().UnixMilli()
		p1 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, p1, "Integrity Paper", t0, false, []byte("%PDF-1.4\nintegrity\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Locate p1/paper.json object path from manifest.
		dav.Mu.Lock()
		var mf Manifest
		if err := json.Unmarshal(dav.Files[ManifestName], &mf); err != nil {
			dav.Mu.Unlock()
			t.Fatal(err)
		}
		paperJSONRel := path.Join(armsync.PaperRelDir(p1), "paper.json")
		objPath, err := webdavObjectPath(mf.Files[paperJSONRel].SHA256)
		if err != nil {
			dav.Mu.Unlock()
			t.Fatal(err)
		}
		origBytes := append([]byte(nil), dav.Files[objPath]...)
		// Case 1: Delete object referenced by manifest.
		delete(dav.Files, objPath)
		delete(dav.Etags, objPath)
		dav.Mu.Unlock()

		if _, err := devB.Engine.Sync(ctx, remB.ID); err == nil {
			t.Fatalf("expected Sync to fail closed when manifest-referenced object %s is missing", objPath)
		}

		// Case 2: Corrupt object bytes so SHA-256 no longer matches manifest entry.
		dav.Mu.Lock()
		dav.Files[objPath] = []byte(`{"id":"corrupted"}`)
		dav.Etags[objPath] = `"corrupt"`
		dav.Mu.Unlock()

		if _, err := devB.Engine.Sync(ctx, remB.ID); err == nil {
			t.Fatalf("expected Sync to fail closed when object %s SHA-256 mismatches manifest", objPath)
		}

		// Restore object -> Sync succeeds cleanly.
		dav.Mu.Lock()
		dav.Files[objPath] = origBytes
		dav.Etags[objPath] = `"restored"`
		dav.Mu.Unlock()
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("Sync after restoring object: %v", err)
		}
	})
}

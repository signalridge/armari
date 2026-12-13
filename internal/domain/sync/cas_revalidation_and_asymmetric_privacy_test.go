package sync_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/gitremote"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_DownloadAttachmentCASAndExportRevalidationBeforePublish
// covers:
// (a) DownloadAttachment must use compare-and-swap inside WithTx so concurrent
//
//	in-app edits, deletes, or privacy toggles abort cleanly with 0 rows
//	affected, discarding the staged file and never overwriting libraryDir;
//
// (b) Sync must re-validate PaperVersions + private flags before Git push /
//
//	WebDAV manifest PUT, retrying from fresh Export on mismatch so a paper
//	marked private=1 at after_export is never uploaded.
func TestSync_DownloadAttachmentCASAndExportRevalidationBeforePublish(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runDownloadCAS := func(t *testing.T, kind string) {
		t.Helper()
		var remoteURL, user, tok string
		if kind == armsync.KindGit {
			if !gitremote.ProbeTools(ctx).GitAvailable || !gitremote.ProbeTools(ctx).LFSAvailable {
				t.Skip("git or git-lfs unavailable")
			}
			remoteURL = synctest.NewBareGitRemote(t)
		} else {
			dav := synctest.NewFakeWebDAVServer("u", "p")
			srv := httptest.NewServer(dav)
			defer srv.Close()
			remoteURL = srv.URL
			user, tok = "u", "p"
		}

		devA := newTestDevice(t, "r8-j1-dl-A")
		devB := newTestDevice(t, "r8-j1-dl-B")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true},
		}, tok)
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, OnDemandPDF: true, IncludePrivate: false},
		}, tok)

		t0 := time.Now().UTC().UnixMilli()
		p1 := synctest.NewUUIDv7(t)
		pdf1 := []byte("%PDF-1.4\nr8-j1-remote-pdf1\n%%EOF\n")
		p2 := synctest.NewUUIDv7(t)
		pdf2 := []byte("%PDF-1.4\nr8-j1-remote-pdf2\n%%EOF\n")
		p3 := synctest.NewUUIDv7(t)
		pdf3 := []byte("%PDF-1.4\nr8-j1-remote-pdf3\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p1, "J1 DL Edit Paper", t0, false, pdf1)
		synctest.SeedPaperWithPDF(t, devA, p2, "J1 DL Delete Paper", t0+100, false, pdf2)
		synctest.SeedPaperWithPDF(t, devA, p3, "J1 DL Private Paper", t0+200, false, pdf3)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		var att1, rel1, att2, rel2, att3, rel3 string
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT id, path FROM attachments WHERE paper_id = ?`, p1).Scan(&att1, &rel1)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT id, path FROM attachments WHERE paper_id = ?`, p2).Scan(&att2, &rel2)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT id, path FROM attachments WHERE paper_id = ?`, p3).Scan(&att3, &rel3)

		// Case A: User replaces att1 in-app with pdfUser (state='ok', shaUser) right before DownloadAttachment commits.
		pdfUser := []byte("%PDF-1.4\nr8-j1-inapp-user-pdf\n%%EOF\n")
		sumU := sha256.Sum256(pdfUser)
		shaU := hex.EncodeToString(sumU[:])
		disk1 := filepath.Join(devB.LibDir, filepath.FromSlash(rel1))
		devB.Engine.SetDownloadPhaseHookForTest(func(phase string) error {
			if phase == "before_download_commit" {
				if err := os.MkdirAll(filepath.Dir(disk1), 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(disk1, pdfUser, 0o644); err != nil {
					return err
				}
				return devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE attachments SET sha256 = ?, size = ?, state = 'ok' WHERE id = ?`, shaU, len(pdfUser), att1)
					return err
				})
			}
			return nil
		})
		dlErr1 := devB.Engine.DownloadAttachment(ctx, remB.ID, att1)
		devB.Engine.SetDownloadPhaseHookForTest(nil)
		if dlErr1 == nil {
			t.Fatalf("expected DownloadAttachment CAS to abort when att1 was replaced in-app")
		}
		got1, err := os.ReadFile(disk1)
		if err != nil || !bytes.Equal(got1, pdfUser) {
			t.Fatalf("in-app pdfUser was overwritten by stale DownloadAttachment: err=%v len=%d", err, len(got1))
		}
		var jCount1 int
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_materialization_journal`).Scan(&jCount1)
		if jCount1 != 0 {
			t.Fatalf("expected 0 journal rows after aborted DownloadAttachment CAS, got %d", jCount1)
		}

		// Case B: User deletes p2 in-app right before DownloadAttachment commits.
		disk2 := filepath.Join(devB.LibDir, filepath.FromSlash(rel2))
		devB.Engine.SetDownloadPhaseHookForTest(func(phase string) error {
			if phase == "before_download_commit" {
				return devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, p2)
					return err
				})
			}
			return nil
		})
		dlErr2 := devB.Engine.DownloadAttachment(ctx, remB.ID, att2)
		devB.Engine.SetDownloadPhaseHookForTest(nil)
		if dlErr2 == nil {
			t.Fatalf("expected DownloadAttachment CAS to abort when p2 was deleted in-app")
		}
		if fileExists(disk2) {
			t.Fatalf("DownloadAttachment materialized %s into libraryDir for deleted paper p2", rel2)
		}

		// Case C: User marks p3 private=1 in-app right before DownloadAttachment commits (IncludePrivate=false).
		disk3 := filepath.Join(devB.LibDir, filepath.FromSlash(rel3))
		devB.Engine.SetDownloadPhaseHookForTest(func(phase string) error {
			if phase == "before_download_commit" {
				return devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1 WHERE id = ?`, p3)
					return err
				})
			}
			return nil
		})
		dlErr3 := devB.Engine.DownloadAttachment(ctx, remB.ID, att3)
		devB.Engine.SetDownloadPhaseHookForTest(nil)
		if dlErr3 == nil {
			t.Fatalf("expected DownloadAttachment CAS to abort when p3 was marked private=1 in-app")
		}
		if fileExists(disk3) {
			t.Fatalf("DownloadAttachment materialized %s for newly privatized paper p3", rel3)
		}
	}

	t.Run("download_cas_git", func(t *testing.T) { runDownloadCAS(t, armsync.KindGit) })
	t.Run("download_cas_webdav", func(t *testing.T) { runDownloadCAS(t, armsync.KindWebDAV) })

	runPrivateAfterExport := func(t *testing.T, kind string) {
		t.Helper()
		var remoteURL, user, tok string
		if kind == armsync.KindGit {
			if !gitremote.ProbeTools(ctx).GitAvailable || !gitremote.ProbeTools(ctx).LFSAvailable {
				t.Skip("git or git-lfs unavailable")
			}
			remoteURL = synctest.NewBareGitRemote(t)
		} else {
			dav := synctest.NewFakeWebDAVServer("u", "p")
			srv := httptest.NewServer(dav)
			defer srv.Close()
			remoteURL = srv.URL
			user, tok = "u", "p"
		}

		devA := newTestDevice(t, "r8-j1-priv-A")
		devC := newTestDevice(t, "r8-j1-priv-C")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, IncludePrivate: false},
		}, tok)
		remC, _ := devC.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, IncludePrivate: true},
		}, tok)

		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		pdf0 := []byte("%PDF-1.4\nr8-j1-privatized-mid-sync\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p0, "Privatized After Export", t0, false, pdf0)

		toggled := false
		hook := func(phase string) error {
			if phase == "after_export" && !toggled {
				toggled = true
				return devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t0+5000, p0)
					return err
				})
			}
			return nil
		}
		if kind == armsync.KindGit {
			devA.Engine.SetGitSyncPhaseHookForTest(hook)
		} else {
			devA.Engine.SetWebDAVSyncPhaseHookForTest(hook)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA Sync with mid-sync private toggle failed: %v", err)
		}
		devA.Engine.SetGitSyncPhaseHookForTest(nil)
		devA.Engine.SetWebDAVSyncPhaseHookForTest(nil)

		// Peer C (even with IncludePrivate=true!) pulls from remote: p0 MUST NEVER have been uploaded!
		if _, err := devC.Engine.Sync(ctx, remC.ID); err != nil {
			t.Fatalf("devC Sync failed: %v", err)
		}
		var countOnC int
		_ = devC.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, p0).Scan(&countOnC)
		if countOnC != 0 {
			t.Fatalf("PRIVACY BREACH: paper %s marked private=1 at after_export was uploaded to %s remote!", p0, kind)
		}
	}

	t.Run("private_toggle_after_export_git", func(t *testing.T) { runPrivateAfterExport(t, armsync.KindGit) })
	t.Run("private_toggle_after_export_webdav", func(t *testing.T) { runPrivateAfterExport(t, armsync.KindWebDAV) })
}

// TestSync_AsymmetricIncludePrivatePreservesPeerPrivatePaper reproduces
// a peer with IncludePrivate=false
// NEVER imports an incoming private=true paper from an IncludePrivate=true peer,
// and its subsequent syncs NEVER delete that private paper from the remote or
// from the IncludePrivate=true peer across any number of syncs.
func TestSync_AsymmetricIncludePrivatePreservesPeerPrivatePaper(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(t *testing.T, kind string) {
		t.Helper()
		var remoteURL, user, tok string
		if kind == armsync.KindGit {
			if !gitremote.ProbeTools(ctx).GitAvailable || !gitremote.ProbeTools(ctx).LFSAvailable {
				t.Skip("git or git-lfs unavailable")
			}
			remoteURL = synctest.NewBareGitRemote(t)
		} else {
			dav := synctest.NewFakeWebDAVServer("u", "p")
			srv := httptest.NewServer(dav)
			defer srv.Close()
			remoteURL = srv.URL
			user, tok = "u", "p"
		}

		devA := newTestDevice(t, "r8-j3-A-incpriv")
		devB := newTestDevice(t, "r8-j3-B-nopriv")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, IncludePrivate: true},
		}, tok)
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, IncludePrivate: false},
		}, tok)

		t0 := time.Now().UTC().UnixMilli()
		pPriv := synctest.NewUUIDv7(t)
		pdfPriv := []byte("%PDF-1.4\nr8-j3-secret-private-pdf\n%%EOF\n")
		pPub := synctest.NewUUIDv7(t)
		pdfPub := []byte("%PDF-1.4\nr8-j3-public-pdf\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, pPriv, "Secret Private Paper", t0, true, pdfPriv)
		synctest.SeedPaperWithPDF(t, devA, pPub, "Shared Public Paper", t0+100, false, pdfPub)

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		var privRelA string
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id = ?`, pPriv).Scan(&privRelA)

		// Peer B (IncludePrivate=false) runs Sync 3 times (including mutating pPub & adding pB)!
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB Sync #1 failed: %v", err)
		}
		var privCountOnB int
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pPriv).Scan(&privCountOnB)
		if privCountOnB != 0 {
			t.Fatalf("IncludePrivate=false Peer B imported incoming private paper %s!", pPriv)
		}
		if fileExists(filepath.Join(devB.LibDir, filepath.FromSlash(privRelA))) {
			t.Fatalf("IncludePrivate=false Peer B materialized private PDF %s into libraryDir!", privRelA)
		}

		// Sync #2 on Peer B (with local edit to pPub + new paper pB).
		pB := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devB, pB, "Peer B Public Paper", t0+2000, false, []byte("%PDF-1.4\nr8-j3-pb\n%%EOF\n"))
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Shared Public Edited By B', updated_at = ? WHERE id = ?`, t0+2000, pPub)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB Sync #2 failed: %v", err)
		}
		// Sync #3 on Peer B.
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB Sync #3 failed: %v", err)
		}

		// Peer A (IncludePrivate=true) syncs -> pPriv AND pdfPriv MUST survive intact, AND pB/pPub edit arrive!
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA Sync after B's 3 syncs failed: %v", err)
		}
		var privCountOnA int
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ? AND private = 1`, pPriv).Scan(&privCountOnA)
		if privCountOnA != 1 {
			t.Fatalf("Peer A's private paper %s was DELETED by IncludePrivate=false Peer B!", pPriv)
		}
		gotPrivA, err := os.ReadFile(filepath.Join(devA.LibDir, filepath.FromSlash(privRelA)))
		if err != nil || !bytes.Equal(gotPrivA, pdfPriv) {
			t.Fatalf("Peer A's private PDF %s was deleted/corrupted: err=%v len=%d", privRelA, err, len(gotPrivA))
		}
		var pBCountOnA int
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pB).Scan(&pBCountOnA)
		if pBCountOnA != 1 {
			t.Fatalf("expected Peer A to receive Peer B's public paper %s", pB)
		}
	}

	t.Run("git", func(t *testing.T) { runCase(t, armsync.KindGit) })
	t.Run("webdav", func(t *testing.T) { runCase(t, armsync.KindWebDAV) })
}

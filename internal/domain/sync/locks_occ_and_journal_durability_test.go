package sync_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/gitremote"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_PostMergeTombstoneAndLinkedConversion verifies that tombstone
// purge and linked->managed conversion NEVER mutate libraryDir before fetch/merge
// and SQLite Import commit, and that a peer-restored tombstone keeps its
// verified state='ok' PDF intact even on OnDemandPDF=true clients.
func TestSync_PostMergeTombstoneAndLinkedConversion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(t *testing.T, kind string, onDemandB bool) {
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

		t0 := time.Now().UTC().Truncate(time.Second)
		now := t0
		devA := newTestDevice(t, "r6-g2-A")
		devB := newTestDevice(t, "r6-g2-B")
		devA.Engine.SetClockForTest(func() time.Time { return now })
		devB.Engine.SetClockForTest(func() time.Time { return now })

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true},
		}, tok)
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{
				Username:               user,
				ConfirmedNotPublic:     true,
				OnDemandPDF:            onDemandB,
				ConvertLinkedToManaged: true,
			},
		}, tok)
		if err != nil {
			t.Fatal(err)
		}

		// Seed p0 (to be soft-deleted then restored by A) and pDead (to stay deleted and be purged).
		p0 := synctest.NewUUIDv7(t)
		pdf0 := []byte("%PDF-1.4\nr6-g2-restored-pdf0\n%%EOF\n")
		pDead := synctest.NewUUIDv7(t)
		pdfDead := []byte("%PDF-1.4\nr6-g2-dead-pdf\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p0, "Paper Restored", t0.UnixMilli(), false, pdf0)
		synctest.SeedPaperWithPDF(t, devA, pDead, "Paper Dead", t0.UnixMilli(), false, pdfDead)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// On OnDemandPDF=true Device B, download p0 so it is verified state='ok' on disk.
		var att0ID, att0Rel string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT id, path FROM attachments WHERE paper_id = ?`, p0).Scan(&att0ID, &att0Rel); err != nil {
			t.Fatal(err)
		}
		if onDemandB {
			if err := devB.Engine.DownloadAttachment(ctx, remB.ID, att0ID); err != nil {
				t.Fatalf("DownloadAttachment p0 on B: %v", err)
			}
		}

		// Soft-delete p0 and pDead at t1 on Device A and sync to Device B.
		t1 := t0.Add(time.Hour)
		now = t1
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = ?, updated_at = ? WHERE id IN (?, ?)`, t1.UnixMilli(), t1.UnixMilli(), p0, pDead)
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

		// At t1 + 29d, Device A restores p0 and pushes.
		tRestore := t1.Add(29 * 24 * time.Hour)
		now = tRestore
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = NULL, title = 'Restored', updated_at = ? WHERE id = ?`, tRestore.UnixMilli(), p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// On Device B, also add pLink with a linked attachment (ConvertLinkedToManaged=true).
		tExpire := t1.Add(31 * 24 * time.Hour)
		now = tExpire
		pLink := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devB, pLink, "Linked Paper", tExpire.UnixMilli(), false, []byte("%PDF-1.4\nbase-main\n%%EOF\n"))
		extDir := t.TempDir()
		extPDFPath := filepath.Join(extDir, "external-linked.pdf")
		extPDFBytes := []byte("%PDF-1.4\nexternal-linked-payload\n%%EOF\n")
		if err := os.WriteFile(extPDFPath, extPDFBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		linkAttID := synctest.NewUUIDv7(t)
		synctest.SeedLinkedAttachment(t, devB, pLink, linkAttID, extPDFPath, tExpire.UnixMilli())

		// Crash Device B at after_export (before fetch / merge / Import)!
		crashErr := errors.New("injected crash at after_export")
		setHook := func(fn func(string) error) {
			if kind == armsync.KindGit {
				devB.Engine.SetGitSyncPhaseHookForTest(fn)
			} else {
				devB.Engine.SetWebDAVSyncPhaseHookForTest(fn)
			}
		}
		setHook(func(phase string) error {
			if phase == "after_export" {
				return crashErr
			}
			return nil
		})
		if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, crashErr) {
			t.Fatalf("expected crash at after_export, got %v", err)
		}
		setHook(nil)

		// Verify ZERO pre-Import libraryDir mutations happened on crash:
		// 1. p0/paper.pdf is STILL intact on disk!
		gotPDF0AfterCrash, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(att0Rel)))
		if err != nil || !bytes.Equal(gotPDF0AfterCrash, pdf0) {
			t.Fatalf("p0/paper.pdf was prematurely mutated/deleted before Import: err=%v len=%d", err, len(gotPDF0AfterCrash))
		}
		// 2. external-linked.pdf was NOT copied into libraryDir before Import!
		convertedTarget := filepath.Join(devB.LibDir, filepath.FromSlash(path.Join(armsync.PaperRelDir(pLink), "external-linked.pdf")))
		if fileExists(convertedTarget) {
			t.Fatalf("external-linked.pdf was copied into libraryDir before Import commit")
		}

		// Now recover and run Sync on Device B to completion!
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("recovery Sync on B failed: %v", err)
		}

		// Verify p0 is restored, state='ok' (even on OnDemandPDF=true!), and PDF bytes intact!
		var title string
		var delAt sql.NullInt64
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT title, deleted_at FROM papers WHERE id = ?`, p0).Scan(&title, &delAt); err != nil {
			t.Fatalf("p0 missing on B after recovery Sync: %v", err)
		}
		if delAt.Valid || title != "Restored" {
			t.Fatalf("p0 on B = (title=%q, delAt=%v), want ('Restored', NULL)", title, delAt)
		}
		var att0State string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, att0ID).Scan(&att0State); err != nil {
			t.Fatal(err)
		}
		if att0State != model.StateOK {
			t.Fatalf("p0 attachment state on B = %q, want ok (must not downgrade verified PDF to remote)", att0State)
		}
		gotPDF0, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(att0Rel)))
		if err != nil || !bytes.Equal(gotPDF0, pdf0) {
			t.Fatalf("p0/paper.pdf mismatch on B after recovery Sync: err=%v len=%d", err, len(gotPDF0))
		}

		// Verify genuinely expired pDead WAS purged from SQLite and libraryDir.
		var deadCount int
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pDead).Scan(&deadCount)
		if deadCount != 0 {
			t.Fatalf("expected expired un-restored tombstone pDead to be purged, got count=%d", deadCount)
		}

		// Verify linked attachment was converted to managed and materialized AFTER Import!
		var linkMode, linkPath, linkState string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT link_mode, path, state FROM attachments WHERE id = ?`, linkAttID).Scan(&linkMode, &linkPath, &linkState); err != nil {
			t.Fatal(err)
		}
		if linkMode != model.LinkManaged || linkState != model.StateOK {
			t.Fatalf("linked attachment after Sync = (%q, %q, %q), want (managed, ..., ok)", linkMode, linkPath, linkState)
		}
		gotExt, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(linkPath)))
		if err != nil || !bytes.Equal(gotExt, extPDFBytes) {
			t.Fatalf("converted managed PDF mismatch on B: err=%v len=%d", err, len(gotExt))
		}

		// Device A pulls and receives the converted managed PDF!
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("Device A Sync after conversion failed: %v", err)
		}
		gotExtOnA, err := os.ReadFile(filepath.Join(devA.LibDir, filepath.FromSlash(linkPath)))
		if err != nil || !bytes.Equal(gotExtOnA, extPDFBytes) {
			t.Fatalf("converted managed PDF missing/mismatch on A: err=%v len=%d", err, len(gotExtOnA))
		}
	}

	t.Run("git_full", func(t *testing.T) { runCase(t, armsync.KindGit, false) })
	t.Run("git_ondemand", func(t *testing.T) { runCase(t, armsync.KindGit, true) })
	t.Run("webdav_full", func(t *testing.T) { runCase(t, armsync.KindWebDAV, false) })
	t.Run("webdav_ondemand", func(t *testing.T) { runCase(t, armsync.KindWebDAV, true) })
}

// TestSync_OptimisticConcurrencyAndExternalFilePreservation verifies:
// (a) an in-app attachment/paper added between Export and Import is never
//
//	overwritten or deleted (G3 optimistic concurrency) and merges cleanly on
//	the next Sync;
//
// (b) externally edited or unindexed files in libraryDir are conflict-renamed
//
//	instead of overwritten or deleted.
func TestSync_OptimisticConcurrencyAndExternalFilePreservation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runOCC := func(t *testing.T, kind string, onDemandB bool) {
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

		devA := newTestDevice(t, "r6-g3-A")
		devB := newTestDevice(t, "r6-g3-B")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true},
		}, tok)
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, OnDemandPDF: onDemandB},
		}, tok)

		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, p0, "OCC Base Paper", t0, false, []byte("%PDF-1.4\nbase-occ\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Device A adds supp.pdf (pdfA) to p0 and pushes R1.
		attA := synctest.NewUUIDv7(t)
		pdfA := []byte("%PDF-1.4\nremote-supp-pdf-A\n%%EOF\n")
		suppRel := synctest.SeedAdditionalManagedAttachment(t, devA, p0, attA, "supp.pdf", pdfA, t0+1000)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// On Device B, right after Export finishes (while Sync is in flight!),
		// simulate an in-app writer adding local supp.pdf (attB, pdfB) to p0 AND
		// adding a brand-new local paper pInApp!
		attB := synctest.NewUUIDv7(t)
		pdfB := []byte("%PDF-1.4\nlocal-inapp-supp-pdf-B\n%%EOF\n")
		pInApp := synctest.NewUUIDv7(t)
		pdfInApp := []byte("%PDF-1.4\nlocal-inapp-new-paper\n%%EOF\n")
		inAppFired := false
		hook := func(phase string) error {
			if phase == "after_export" && !inAppFired {
				inAppFired = true
				synctest.SeedAdditionalManagedAttachment(t, devB, p0, attB, "supp.pdf", pdfB, t0+2000)
				synctest.SeedPaperWithPDF(t, devB, pInApp, "In-App New Paper", t0+2000, false, pdfInApp)
			}
			return nil
		}
		if kind == armsync.KindGit {
			devB.Engine.SetGitSyncPhaseHookForTest(hook)
		} else {
			devB.Engine.SetWebDAVSyncPhaseHookForTest(hook)
		}

		// Sync 1 on B: MUST NOT delete attB, MUST NOT overwrite/delete pdfB, and MUST NOT prune pInApp!
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("Sync 1 on B failed: %v", err)
		}
		devB.Engine.SetGitSyncPhaseHookForTest(nil)
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)
		if !inAppFired {
			t.Fatalf("expected after_export hook to fire")
		}

		var attBPathAfter1 string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE id = ?`, attB).Scan(&attBPathAfter1); err != nil {
			t.Fatalf("in-app attachment attB was deleted during Sync 1: %v", err)
		}
		gotSuppAfter1, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(attBPathAfter1)))
		if err != nil || !bytes.Equal(gotSuppAfter1, pdfB) {
			t.Fatalf("in-app supp.pdf (pdfB) at %s was overwritten or deleted during Sync 1: err=%v len=%d", attBPathAfter1, err, len(gotSuppAfter1))
		}
		_ = suppRel
		var inAppPaperCount int
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM papers WHERE id = ?`, pInApp).Scan(&inAppPaperCount)
		if inAppPaperCount != 1 {
			t.Fatalf("in-app paper pInApp was pruned during Sync 1")
		}

		// Sync 2 on B: cleanly 3-way merges attA + attB (conflict-renamed) and pushes pInApp!
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("Sync 2 on B failed: %v", err)
		}
		var attAPath, attBPath string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE id = ?`, attA).Scan(&attAPath); err != nil {
			t.Fatalf("attA missing on B after Sync 2: %v", err)
		}
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE id = ?`, attB).Scan(&attBPath); err != nil {
			t.Fatalf("attB missing on B after Sync 2: %v", err)
		}
		if attAPath == attBPath {
			t.Fatalf("expected attA and attB to have distinct conflict paths, both=%q", attAPath)
		}
		gotB, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(attBPath)))
		if err != nil || !bytes.Equal(gotB, pdfB) {
			t.Fatalf("pdfB missing/corrupted at %s after Sync 2: err=%v len=%d", attBPath, err, len(gotB))
		}
		if !onDemandB {
			gotA, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(attAPath)))
			if err != nil || !bytes.Equal(gotA, pdfA) {
				t.Fatalf("pdfA missing/corrupted at %s after Sync 2: err=%v len=%d", attAPath, err, len(gotA))
			}
		}

		// Device A syncs and receives BOTH pdfB and pInApp!
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("Device A Sync after Sync 2 failed: %v", err)
		}
		gotBOnA, err := os.ReadFile(filepath.Join(devA.LibDir, filepath.FromSlash(attBPath)))
		if err != nil || !bytes.Equal(gotBOnA, pdfB) {
			t.Fatalf("pdfB missing/corrupted on A at %s: err=%v len=%d", attBPath, err, len(gotBOnA))
		}
	}

	t.Run("occ_git_full", func(t *testing.T) { runOCC(t, armsync.KindGit, false) })
	t.Run("occ_git_ondemand", func(t *testing.T) { runOCC(t, armsync.KindGit, true) })
	t.Run("occ_webdav_full", func(t *testing.T) { runOCC(t, armsync.KindWebDAV, false) })
	t.Run("occ_webdav_ondemand", func(t *testing.T) { runOCC(t, armsync.KindWebDAV, true) })

	t.Run("external_edit_and_unindexed_file_preserved_on_overwrite_and_delete", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("u", "p")
		srv := httptest.NewServer(dav)
		defer srv.Close()

		devA := newTestDevice(t, "r6-g3-ext-A")
		devB := newTestDevice(t, "r6-g3-ext-B")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")

		t0 := time.Now().UTC().UnixMilli()
		p1 := synctest.NewUUIDv7(t)
		pdf1 := []byte("%PDF-1.4\noriginal-pdf-1\n%%EOF\n")
		p2 := synctest.NewUUIDv7(t)
		pdf2 := []byte("%PDF-1.4\noriginal-pdf-2\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p1, "Ext Overwrite Paper", t0, false, pdf1)
		synctest.SeedPaperWithPDF(t, devA, p2, "Ext Delete Paper", t0, false, pdf2)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// On Device B, an external PDF viewer modifies p1/paper.pdf AND p2/paper.pdf
		// in place (without updating SQLite), AND the user drops an unindexed
		// scratch.pdf inside p2's directory!
		var p1Rel, p2Rel string
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id = ?`, p1).Scan(&p1Rel)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id = ?`, p2).Scan(&p2Rel)

		extEdit1 := []byte("%PDF-1.4\nexternally-annotated-pdf-1\n%%EOF\n")
		extSum1 := sha256.Sum256(extEdit1)
		extSHA1 := hex.EncodeToString(extSum1[:])
		if err := os.WriteFile(filepath.Join(devB.LibDir, filepath.FromSlash(p1Rel)), extEdit1, 0o644); err != nil {
			t.Fatal(err)
		}

		extEdit2 := []byte("%PDF-1.4\nexternally-annotated-pdf-2\n%%EOF\n")
		extSum2 := sha256.Sum256(extEdit2)
		extSHA2 := hex.EncodeToString(extSum2[:])
		if err := os.WriteFile(filepath.Join(devB.LibDir, filepath.FromSlash(p2Rel)), extEdit2, 0o644); err != nil {
			t.Fatal(err)
		}
		unindexedRel := path.Join(armsync.PaperRelDir(p2), "scratch.pdf")
		unindexedBytes := []byte("%PDF-1.4\nunindexed-scratch\n%%EOF\n")
		if err := os.WriteFile(filepath.Join(devB.LibDir, filepath.FromSlash(unindexedRel)), unindexedBytes, 0o644); err != nil {
			t.Fatal(err)
		}

		// On Device A: replace p1/paper.pdf with new version pdf1New, AND delete p2!
		pdf1New := []byte("%PDF-1.4\npeer-updated-pdf-1\n%%EOF\n")
		sum1New := sha256.Sum256(pdf1New)
		sha1New := hex.EncodeToString(sum1New[:])
		if err := os.WriteFile(filepath.Join(devA.LibDir, filepath.FromSlash(p1Rel)), pdf1New, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE attachments SET sha256 = ?, size = ? WHERE paper_id = ?`, sha1New, len(pdf1New), p1); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, t0+5000, p1); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ?`, p2)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Device B syncs:
		// - p1/paper.pdf becomes pdf1New, AND extEdit1 is conflict-renamed to paper-conflict-<extSHA1[:8]>.pdf!
		// - p2 is pruned from SQLite, extEdit2 is conflict-renamed (NOT deleted!), AND scratch.pdf survives!
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("Device B Sync failed: %v", err)
		}

		gotP1Main, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(p1Rel)))
		if err != nil || !bytes.Equal(gotP1Main, pdf1New) {
			t.Fatalf("p1/paper.pdf = (err=%v, len=%d), want peer pdf1New", err, len(gotP1Main))
		}
		wantConflict1 := armsync.ConflictPathForExternalFile(p1Rel, extSHA1)
		gotExt1, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(wantConflict1)))
		if err != nil || !bytes.Equal(gotExt1, extEdit1) {
			t.Fatalf("expected externally edited p1 preserved at %s, err=%v len=%d", wantConflict1, err, len(gotExt1))
		}

		wantConflict2 := armsync.ConflictPathForExternalFile(p2Rel, extSHA2)
		gotExt2, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(wantConflict2)))
		if err != nil || !bytes.Equal(gotExt2, extEdit2) {
			t.Fatalf("expected externally edited p2 preserved at %s, err=%v len=%d", wantConflict2, err, len(gotExt2))
		}
		gotScratch, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(unindexedRel)))
		if err != nil || !bytes.Equal(gotScratch, unindexedBytes) {
			t.Fatalf("expected unindexed scratch.pdf to survive p2 purge, err=%v len=%d", err, len(gotScratch))
		}
	})
}

// TestSync_DualSideSameAttachmentIDEditKeepsBoth verifies that when both
// peers offline-replace the PDF on the SAME attachment ID with different SHAs,
// mergeAttachments keeps both (loser becomes deterministic -conflict-<sha8>
// attachment) and records a sync_conflicts row rather than silently dropping.
func TestSync_DualSideSameAttachmentIDEditKeepsBoth(t *testing.T) {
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

		devA := newTestDevice(t, "r6-g4-A")
		devB := newTestDevice(t, "r6-g4-B")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true},
		}, tok)
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true},
		}, tok)

		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		pdfBase := []byte("%PDF-1.4\ng4-base\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p0, "G4 Paper", t0, false, pdfBase)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		var att0ID, att0Rel string
		if err := devA.DB.Reader().QueryRowContext(ctx, `SELECT id, path FROM attachments WHERE paper_id = ?`, p0).Scan(&att0ID, &att0Rel); err != nil {
			t.Fatal(err)
		}

		// Offline: Device A replaces att0 with pdfA (later timestamp t0+5000);
		// Device B replaces the SAME att0 ID with pdfB (earlier timestamp t0+2000).
		pdfA := []byte("%PDF-1.4\ng4-edit-from-A\n%%EOF\n")
		sumA := sha256.Sum256(pdfA)
		shaA := hex.EncodeToString(sumA[:])
		if err := os.WriteFile(filepath.Join(devA.LibDir, filepath.FromSlash(att0Rel)), pdfA, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE attachments SET sha256 = ?, size = ? WHERE id = ?`, shaA, len(pdfA), att0ID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, t0+5000, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		pdfB := []byte("%PDF-1.4\ng4-edit-from-B\n%%EOF\n")
		sumB := sha256.Sum256(pdfB)
		shaB := hex.EncodeToString(sumB[:])
		if err := os.WriteFile(filepath.Join(devB.LibDir, filepath.FromSlash(att0Rel)), pdfB, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE attachments SET sha256 = ?, size = ? WHERE id = ?`, shaB, len(pdfB), att0ID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, t0+2000, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		resB, err := devB.Engine.Sync(ctx, remB.ID)
		if err != nil {
			t.Fatalf("Device B Sync failed: %v", err)
		}
		if resB.ConflictsRecorded == 0 {
			t.Fatalf("expected sync_conflicts row recorded for dual-side same-ID attachment edit")
		}

		// Device B must hold BOTH pdfA (at att0Rel) and pdfB (at -conflict-<shaB8>).
		rows, err := devB.DB.Reader().QueryContext(ctx, `SELECT id, role, path, sha256, state FROM attachments WHERE paper_id = ? ORDER BY path`, p0)
		if err != nil {
			t.Fatal(err)
		}
		foundA, foundB := false, false
		for rows.Next() {
			var id, role, rel, sha, st string
			if err := rows.Scan(&id, &role, &rel, &sha, &st); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			data, rErr := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(rel)))
			if rErr != nil {
				rows.Close()
				t.Fatalf("read %s on B: %v", rel, rErr)
			}
			if sha == shaA && bytes.Equal(data, pdfA) && id == att0ID {
				foundA = true
			}
			if sha == shaB && bytes.Equal(data, pdfB) && strings.Contains(rel, "-conflict-"+shaB[:8]) && role == "other" {
				foundB = true
			}
		}
		rows.Close()
		if !foundA || !foundB {
			t.Fatalf("expected both pdfA (found=%v) and conflict-renamed pdfB (found=%v) on Device B", foundA, foundB)
		}

		// Device A syncs and also receives both attachments intact!
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("Device A Sync failed: %v", err)
		}
		var countOnA int
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE paper_id = ?`, p0).Scan(&countOnA)
		if countOnA != 2 {
			t.Fatalf("expected 2 attachments on Device A after merge sync, got %d", countOnA)
		}
	}

	t.Run("git", func(t *testing.T) { runCase(t, armsync.KindGit) })
	t.Run("webdav", func(t *testing.T) { runCase(t, armsync.KindWebDAV) })
}

// TestSync_ConcurrentDownloadAndSyncNeverDowngradesOK verifies both the
// per-remote lock between DownloadAttachment and Sync AND the Import guard that
// never downgrades a verified on-disk file (state='ok') to 'remote'.
func TestSync_ConcurrentDownloadAndSyncNeverDowngradesOK(t *testing.T) {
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

		devA := newTestDevice(t, "r6-g5-A")
		devB := newTestDevice(t, "r6-g5-B")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true},
		}, tok)
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, OnDemandPDF: true},
		}, tok)

		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		pdf0 := []byte("%PDF-1.4\nr6-g5-pdf0\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p0, "G5 Paper 0", t0, false, pdf0)
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		var att0ID, att0Rel string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT id, path FROM attachments WHERE paper_id = ?`, p0).Scan(&att0ID, &att0Rel); err != nil {
			t.Fatal(err)
		}

		// Device A adds p1 and pushes R1.
		p1 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, p1, "G5 Paper 1", t0+2000, false, []byte("%PDF-1.4\nr6-g5-pdf1\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Launch DownloadAttachment(att0) concurrently while Sync is in flight on OnDemandPDF=true B!
		var wg sync.WaitGroup
		var dlErr error
		triggered := false
		hook := func(phase string) error {
			if (phase == "after_ff_before_import" || phase == "after_stage_before_import") && !triggered {
				triggered = true
				wg.Add(1)
				go func() {
					defer wg.Done()
					dlErr = devB.Engine.DownloadAttachment(ctx, remB.ID, att0ID)
				}()
			}
			return nil
		}
		if kind == armsync.KindGit {
			devB.Engine.SetGitSyncPhaseHookForTest(hook)
		} else {
			devB.Engine.SetWebDAVSyncPhaseHookForTest(hook)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			wg.Wait()
			t.Fatalf("Sync on B failed: %v", err)
		}
		wg.Wait()
		devB.Engine.SetGitSyncPhaseHookForTest(nil)
		devB.Engine.SetWebDAVSyncPhaseHookForTest(nil)

		if !triggered {
			t.Fatalf("expected pre-import hook to fire")
		}
		if dlErr != nil {
			t.Fatalf("concurrent DownloadAttachment failed: %v", dlErr)
		}

		var st string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, att0ID).Scan(&st); err != nil {
			t.Fatal(err)
		}
		if st != model.StateOK {
			t.Fatalf("att0 state = %q after concurrent DownloadAttachment + Sync, want ok", st)
		}
		got, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(att0Rel)))
		if err != nil || !bytes.Equal(got, pdf0) {
			t.Fatalf("att0 bytes mismatch: err=%v len=%d", err, len(got))
		}
	}

	t.Run("git", func(t *testing.T) { runCase(t, armsync.KindGit) })
	t.Run("webdav", func(t *testing.T) { runCase(t, armsync.KindWebDAV) })

	// Direct unit check on Import guard: even if RemoteOnlyManaged[rel] is true,
	// Import NEVER downgrades a verified on-disk file to state='remote'.
	t.Run("import_never_downgrades_verified_disk_file_to_remote", func(t *testing.T) {
		dev := newTestDevice(t, "r6-g5-direct")
		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		pdf0 := []byte("%PDF-1.4\nverified-disk-pdf\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, dev, p0, "Direct Guard Paper", t0, false, pdf0)

		var att0ID, att0Rel, att0SHA string
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT id, path, sha256 FROM attachments WHERE paper_id = ?`, p0).Scan(&att0ID, &att0Rel, &att0SHA); err != nil {
			t.Fatal(err)
		}

		snap := &armsync.SyncDirSnapshot{
			Papers: map[string]*armsync.SyncPaperBundle{
				p0: {
					Paper: armsync.SyncPaper{
						ID:        p0,
						Title:     "Direct Guard Paper Updated",
						AddedAt:   t0,
						UpdatedAt: t0 + 1000,
						Attachments: []armsync.SyncAttachment{{
							ID:          att0ID,
							Role:        "main",
							LinkMode:    model.LinkManaged,
							Path:        att0Rel,
							ContentType: "application/pdf",
							SHA256:      att0SHA,
							Size:        int64(len(pdf0)),
							AddedAt:     t0,
						}},
					},
				},
			},
		}
		if _, err := armsync.Import(ctx, dev.DB.Writer(), snap, armsync.ImportOptions{
			LibraryDir:        dev.LibDir,
			RemoteOnlyManaged: map[string]bool{filepath.ToSlash(att0Rel): true},
		}); err != nil {
			t.Fatalf("Import: %v", err)
		}
		var st string
		if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, att0ID).Scan(&st); err != nil {
			t.Fatal(err)
		}
		if st != model.StateOK {
			t.Fatalf("Import downgraded verified on-disk file to %q, want ok", st)
		}
	})
}

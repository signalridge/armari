package sync_test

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

	"github.com/signalridge/armari/internal/domain/model"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/gitremote"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
	"github.com/signalridge/armari/internal/domain/sync/webdav"
)

// TestSync_DownloadAttachmentStagedJournalAndCollisionPreservation verifies that DownloadAttachment writes to staging, commits
// SQLite + journal before touching libraryDir, and preserves any pre-existing
// colliding local file at the target path via conflict-rename.
func TestSync_DownloadAttachmentStagedJournalAndCollisionPreservation(t *testing.T) {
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

		devA := newTestDevice(t, "r7-h4-A")
		devB := newTestDevice(t, "r7-h4-B")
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
		pdfRemote := []byte("%PDF-1.4\nr7-h4-remote-payload\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p0, "H4 Download Paper", t0, false, pdfRemote)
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

		// Place an unindexed colliding local file at libraryDir/.../p0/paper.pdf!
		pdfLocal := []byte("%PDF-1.4\nr7-h4-unindexed-local-collision\n%%EOF\n")
		sumLocal := sha256.Sum256(pdfLocal)
		shaLocal := hex.EncodeToString(sumLocal[:])
		targetFull := filepath.Join(devB.LibDir, filepath.FromSlash(att0Rel))
		if err := os.MkdirAll(filepath.Dir(targetFull), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetFull, pdfLocal, 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. Crash BEFORE SQLite commit -> libraryDir MUST remain untouched (old state: pdfLocal),
		//    and SQLite MUST remain state='remote'!
		crashPre := errors.New("crash before_download_commit")
		devB.Engine.SetDownloadPhaseHookForTest(func(phase string) error {
			if phase == "before_download_commit" {
				return crashPre
			}
			return nil
		})
		if err := devB.Engine.DownloadAttachment(ctx, remB.ID, att0ID); !errors.Is(err, crashPre) {
			t.Fatalf("expected crash before_download_commit, got %v", err)
		}
		gotPre, err := os.ReadFile(targetFull)
		if err != nil || !bytes.Equal(gotPre, pdfLocal) {
			t.Fatalf("libraryDir mutated before DownloadAttachment SQLite commit: err=%v len=%d", err, len(gotPre))
		}
		var stPre string
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, att0ID).Scan(&stPre)
		if stPre != model.StateRemote {
			t.Fatalf("expected state='remote' after pre-commit crash, got %q", stPre)
		}

		// 2. Crash AFTER SQLite commit and BEFORE materialization -> restart replays
		//    journal, installs pdfRemote at att0Rel, AND preserves pdfLocal as conflict copy!
		crashPost := errors.New("crash after_download_commit_before_materialize")
		devB.Engine.SetDownloadPhaseHookForTest(func(phase string) error {
			if phase == "after_download_commit_before_materialize" {
				return crashPost
			}
			return nil
		})
		if err := devB.Engine.DownloadAttachment(ctx, remB.ID, att0ID); !errors.Is(err, crashPost) {
			t.Fatalf("expected crash after_download_commit_before_materialize, got %v", err)
		}
		devB.Engine.SetDownloadPhaseHookForTest(nil)

		// Startup replay via NewEngine materializes pdfRemote AND preserves pdfLocal!
		if _, err := armsync.NewEngine(armsync.EngineOptions{Backends: testBackends(), DB: devB.DB, LibraryDir: devB.LibDir, DeviceName: "r7-h4-B", Secrets: devB.Secrets}); err != nil {
			t.Fatalf("restart NewEngine: %v", err)
		}
		gotFinal, err := os.ReadFile(targetFull)
		if err != nil || !bytes.Equal(gotFinal, pdfRemote) {
			t.Fatalf("expected pdfRemote at %s after journal replay: err=%v len=%d", att0Rel, err, len(gotFinal))
		}
		wantConflictRel := armsync.ConflictPathForExternalFile(att0Rel, shaLocal)
		gotConflict, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(wantConflictRel)))
		if err != nil || !bytes.Equal(gotConflict, pdfLocal) {
			t.Fatalf("expected unindexed local collision preserved at %s: err=%v len=%d", wantConflictRel, err, len(gotConflict))
		}
	}

	t.Run("git", func(t *testing.T) { runCase(t, armsync.KindGit) })
	t.Run("webdav", func(t *testing.T) { runCase(t, armsync.KindWebDAV) })
}

// TestSync_LocalPrivatePaperNeverMutatedOrReLeaked verifies that when IncludePrivate=false and a locally private=1
// paper is edited by a peer, Sync ignores remote edits locally (never overwrites
// or deletes the private PDF in libraryDir) and never re-adds the private paper
// back into the remote manifest/tree (local-wins while private).
func TestSync_LocalPrivatePaperNeverMutatedOrReLeaked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(t *testing.T, kind string, onDemandB bool) {
		t.Helper()
		var remoteURL, user, tok string
		var dav *synctest.FakeWebDAVServer
		if kind == armsync.KindGit {
			if !gitremote.ProbeTools(ctx).GitAvailable || !gitremote.ProbeTools(ctx).LFSAvailable {
				t.Skip("git or git-lfs unavailable")
			}
			remoteURL = synctest.NewBareGitRemote(t)
		} else {
			dav = synctest.NewFakeWebDAVServer("u", "p")
			srv := httptest.NewServer(dav)
			defer srv.Close()
			remoteURL = srv.URL
			user, tok = "u", "p"
		}

		devA := newTestDevice(t, "r7-h5-A")
		devB := newTestDevice(t, "r7-h5-B")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true},
		}, tok)
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{
			Kind: kind, URL: remoteURL, Branch: "main", Enabled: true,
			Options: armsync.RemoteOptions{Username: user, ConfirmedNotPublic: true, OnDemandPDF: onDemandB, IncludePrivate: false},
		}, tok)

		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		pdf0 := []byte("%PDF-1.4\nr7-h5-base\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p0, "H5 Paper", t0, false, pdf0)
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

		// On Device B: mark p0 private=1 and replace paper.pdf with pdfB (state='ok').
		pdfB := []byte("%PDF-1.4\nr7-h5-private-local-B\n%%EOF\n")
		sumB := sha256.Sum256(pdfB)
		shaB := hex.EncodeToString(sumB[:])
		diskB := filepath.Join(devB.LibDir, filepath.FromSlash(att0Rel))
		if err := os.MkdirAll(filepath.Dir(diskB), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(diskB, pdfB, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE attachments SET sha256 = ?, size = ?, state = 'ok' WHERE id = ?`, shaB, len(pdfB), att0ID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE papers SET private = 1, updated_at = ? WHERE id = ?`, t0+2000, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// On Device A: update p0/paper.pdf to pdfA and push R1/M1.
		pdfA := []byte("%PDF-1.4\nr7-h5-remote-update-A\n%%EOF\n")
		sumA := sha256.Sum256(pdfA)
		shaA := hex.EncodeToString(sumA[:])
		if err := os.WriteFile(filepath.Join(devA.LibDir, filepath.FromSlash(att0Rel)), pdfA, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE attachments SET sha256 = ?, size = ? WHERE paper_id = ?`, shaA, len(pdfA), p0); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Peer Edited Title', updated_at = ? WHERE id = ?`, t0+5000, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Device B syncs -> MUST keep p0 private=1, shaB, state='ok', AND libraryDir pdfB untouched!
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("Device B Sync failed: %v", err)
		}
		var priv int
		var gotSHA, gotState string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT p.private, a.sha256, a.state FROM papers p JOIN attachments a ON a.paper_id = p.id WHERE p.id = ?`, p0).Scan(&priv, &gotSHA, &gotState); err != nil {
			t.Fatal(err)
		}
		if priv != 1 || gotSHA != shaB || gotState != model.StateOK {
			t.Fatalf("SQLite state mutated for private paper: private=%d sha=%s state=%s", priv, gotSHA, gotState)
		}
		gotDiskB, err := os.ReadFile(diskB)
		if err != nil || !bytes.Equal(gotDiskB, pdfB) {
			t.Fatalf("private paper PDF in libraryDir was overwritten or deleted: err=%v len=%d", err, len(gotDiskB))
		}

		// On WebDAV: verify p0 was NOT re-added to manifest Files (local-wins while private)!
		if dav != nil {
			dav.Mu.Lock()
			var mf webdav.Manifest
			_ = json.Unmarshal(dav.Files[webdav.ManifestName], &mf)
			dav.Mu.Unlock()
			pfx := armsync.PaperRelDir(p0) + "/"
			for rel := range mf.Files {
				if strings.HasPrefix(rel, pfx) {
					t.Fatalf("private paper %s was re-added to WebDAV manifest Files (%s)!", p0, rel)
				}
			}
		}
	}

	t.Run("git_full", func(t *testing.T) { runCase(t, armsync.KindGit, false) })
	t.Run("git_ondemand", func(t *testing.T) { runCase(t, armsync.KindGit, true) })
	t.Run("webdav_full", func(t *testing.T) { runCase(t, armsync.KindWebDAV, false) })
	t.Run("webdav_ondemand", func(t *testing.T) { runCase(t, armsync.KindWebDAV, true) })
}

// TestSync_PeerMergedConflictCopyKeepsLocalVerifiedPDFAsOK verifies that when Peer A merges Peer B's
// verified PDF into a new -conflict-<shaB8> attachment (on Git fast-forward OR
// WebDAV merge), OnDemandPDF=true Peer B imports the conflict copy as state='ok'
// by matching its verified SHA on disk rather than downgrading it to 'remote'.
func TestSync_PeerMergedConflictCopyKeepsLocalVerifiedPDFAsOK(t *testing.T) {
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

		devA := newTestDevice(t, "r7-h7-A")
		devB := newTestDevice(t, "r7-h7-B")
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
		pdf0 := []byte("%PDF-1.4\nr7-h7-base\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p0, "H7 Peer Merge Paper", t0, false, pdf0)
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
		// B downloads att0 (verified state='ok'), replaces att0 with pdfB (t0+2000), and syncs R1/M1 FIRST.
		if err := devB.Engine.DownloadAttachment(ctx, remB.ID, att0ID); err != nil {
			t.Fatal(err)
		}
		pdfB := []byte("%PDF-1.4\nr7-h7-local-B-verified\n%%EOF\n")
		sumB := sha256.Sum256(pdfB)
		shaB := hex.EncodeToString(sumB[:])
		if err := os.WriteFile(filepath.Join(devB.LibDir, filepath.FromSlash(att0Rel)), pdfB, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE attachments SET sha256 = ?, size = ?, state = 'ok' WHERE id = ?`, shaB, len(pdfB), att0ID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = ? WHERE id = ?`, t0+2000, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB push R1/M1 failed: %v", err)
		}

		// Peer A (from R0/M0) replaces att0 with pdfA (t0+5000) and syncs -> Peer A performs the G4 merge,
		// keeping att0 (shaA at paper.pdf) and creating attConflictB (shaB at paper-conflict-<shaB8>.pdf)!
		pdfA := []byte("%PDF-1.4\nr7-h7-remote-A-winner\n%%EOF\n")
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
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("devA merge push R2/M2 failed: %v", err)
		}

		// Now OnDemandPDF=true Device B pulls R2/M2 (Git fast-forward OR WebDAV merge)!
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("devB pull R2/M2 failed: %v", err)
		}

		// Verify B's verified pdfB conflict copy is state='ok' AND materialized on disk!
		rows, err := devB.DB.Reader().QueryContext(ctx, `SELECT id, path, sha256, state FROM attachments WHERE paper_id = ?`, p0)
		if err != nil {
			t.Fatal(err)
		}
		foundConflictBOK := false
		foundWinnerARemote := false
		for rows.Next() {
			var id, rel, sha, st string
			if err := rows.Scan(&id, &rel, &sha, &st); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			if sha == shaB {
				if st != model.StateOK {
					rows.Close()
					t.Fatalf("peer-merged conflict copy for local verified pdfB downgraded to state=%q, want ok (path=%s)", st, rel)
				}
				data, rErr := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(rel)))
				if rErr != nil || !bytes.Equal(data, pdfB) {
					rows.Close()
					t.Fatalf("conflict copy %s missing/mismatch on disk: err=%v len=%d", rel, rErr, len(data))
				}
				foundConflictBOK = true
			}
			if sha == shaA && id == att0ID {
				if st != model.StateRemote {
					rows.Close()
					t.Fatalf("expected peer winner att0 on OnDemandPDF=true B to be remote, got %q", st)
				}
				foundWinnerARemote = true
			}
		}
		rows.Close()
		if !foundConflictBOK || !foundWinnerARemote {
			t.Fatalf("unexpected attachment states on B: foundConflictBOK=%v foundWinnerARemote=%v", foundConflictBOK, foundWinnerARemote)
		}
	}

	t.Run("git_fast_forward", func(t *testing.T) { runCase(t, armsync.KindGit) })
	t.Run("webdav_merge", func(t *testing.T) { runCase(t, armsync.KindWebDAV) })
}

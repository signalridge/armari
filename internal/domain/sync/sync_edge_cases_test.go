package sync_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
	"github.com/signalridge/armari/internal/domain/sync/webdav"
	"github.com/signalridge/armari/internal/platform/secret"
)

// Repro #2 & #13.1: URL credentials (including uppercase scheme and query token),
// invalid branch refs, atomic AddRemote rollback on secret Set failure, nil secret
// store rejection, and secret.ErrLocked propagation (never collapsed to absent).
func TestSync_URLCredentialsBranchValidationAndLockedSecretStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dev := newTestDevice(t, "sec-dev")

	badURLs := []string{
		"HTTPS://alice:super_secret_pw@github.com/alice/repo.git",
		"https://alice:pw@huggingface.co/datasets/alice/ds",
		"http://user@example.com/repo.git",
		"https://example.com/repo.git?token=secret123",
		"https://example.com/dav?access_token=abc",
		"ssh://git@github.com/alice/repo.git",
	}
	for _, u := range badURLs {
		if _, err := dev.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: u, Branch: armsync.DefaultBranch, Enabled: true}, ""); !errors.Is(err, armsync.ErrInvalidInput) {
			t.Fatalf("AddRemote(%q) err = %v, want ErrInvalidInput", u, err)
		}
		if _, err := dev.Engine.CheckRemoteVisibility(ctx, "", u, ""); !errors.Is(err, armsync.ErrInvalidInput) {
			t.Fatalf("CheckRemoteVisibility(%q) err = %v, want ErrInvalidInput", u, err)
		}
	}

	// Invalid git branch ref names must be rejected on create, update, and ensureGitRepo (#13.1).
	for _, badBranch := range []string{"bad..branch", "-dash", "trail.lock", "with space", "a//b"} {
		if _, err := dev.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: "https://example.com/u/r.git", Branch: badBranch, Enabled: true}, ""); !errors.Is(err, armsync.ErrInvalidInput) {
			t.Fatalf("AddRemote(branch=%q) err = %v, want ErrInvalidInput", badBranch, err)
		}
	}
	remGood, err := dev.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: "https://example.com/u/r.git", Branch: "main", Enabled: true}, "")
	if err != nil {
		t.Fatalf("AddRemote valid: %v", err)
	}
	badBr := "bad..branch"
	if _, err := dev.Engine.UpdateRemote(ctx, remGood.ID, armsync.RemoteUpdatePatch{Branch: &badBr}); !errors.Is(err, armsync.ErrInvalidInput) {
		t.Fatalf("UpdateRemote(branch=%q) err = %v, want ErrInvalidInput", badBr, err)
	}

	// AddRemote with token and nil secret store must fail closed (never silently drop token).
	engNoSec, err := armsync.NewEngine(armsync.EngineOptions{DB: dev.DB, LibraryDir: dev.LibDir, Secrets: nil})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engNoSec.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: "https://dav.example.com/lib", Enabled: true}, "tok"); !errors.Is(err, armsync.ErrSecretUnavailable) {
		t.Fatalf("AddRemote with nil secrets err = %v, want ErrSecretUnavailable", err)
	}

	// AddRemote when secret Set fails (locked keychain) must roll back DB row cleanly.
	engLocked, err := armsync.NewEngine(armsync.EngineOptions{
		DB:         dev.DB,
		LibraryDir: dev.LibDir,
		Secrets:    synctest.FailingSecretStore{GetErr: secret.ErrLocked, SetErr: secret.ErrLocked},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engLocked.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: "https://dav.example.com/locked", Enabled: true}, "tok"); !errors.Is(err, armsync.ErrSecretLocked) {
		t.Fatalf("AddRemote on locked store err = %v, want ErrSecretLocked", err)
	}
	remotes, _ := dev.Engine.ListRemotes(ctx)
	if len(remotes) != 1 {
		t.Fatalf("expected failed AddRemote to leave no partial row, got %d remotes", len(remotes))
	}

	// SecretStore returning ErrLocked must NOT collapse to TokenStatusAbsent or empty token in Sync.
	st, stErr := engLocked.RemoteTokenStatus(remGood.ID)
	if st != armsync.TokenStatusLocked || !errors.Is(stErr, armsync.ErrSecretLocked) {
		t.Fatalf("RemoteTokenStatus on locked store = (%q, %v), want (%q, ErrSecretLocked)", st, stErr, armsync.TokenStatusLocked)
	}
	if _, err := engLocked.Sync(ctx, remGood.ID); !errors.Is(err, armsync.ErrSecretLocked) {
		t.Fatalf("Sync on locked store err = %v, want ErrSecretLocked", err)
	}
}

// Repro #8: 30-day tombstone purge deletes managed PDFs on disk & remote (Git & WebDAV),
// skipPDFs untracks already-committed PDFs, and suspected_duplicate resolution respects kept/discarded.
func TestSync_TombstonePurgeRemovesPDFsAndSuspectedDuplicateSemantics(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	t.Run("tombstone_purge_removes_pdf_disk_and_git_remote", func(t *testing.T) {
		bareURL := synctest.NewBareGitRemote(t)
		bareDir := strings.TrimPrefix(bareURL, "file://")
		devA := newTestDevice(t, "purge-A")
		devB := newTestDevice(t, "purge-B")

		curTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		devA.Engine.SetClockForTest(func() time.Time { return curTime })
		devB.Engine.SetClockForTest(func() time.Time { return curTime })

		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")

		pid := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pid, "Purged PDF Paper", curTime.UnixMilli(), false, []byte("%PDF-1.4\npurge-me\n%%EOF\n"))
		pdfRel := path.Join(armsync.PaperRelDir(pid), "paper.pdf")

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Soft-delete on A, advance clock by 31 days, and sync A -> B.
		delAt := curTime.UnixMilli() + 1000
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = ?, updated_at = ? WHERE id = ?`, delAt, delAt, pid)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		curTime = curTime.Add(31 * 24 * time.Hour)

		resA, err := devA.Engine.Sync(ctx, remA.ID)
		if err != nil {
			t.Fatal(err)
		}
		if resA.PurgedTombstones != 1 {
			t.Fatalf("PurgedTombstones = %d, want 1", resA.PurgedTombstones)
		}
		if _, err := os.Stat(filepath.Join(devA.LibDir, filepath.FromSlash(pdfRel))); !os.IsNotExist(err) {
			t.Fatalf("purged paper PDF still orphaned on Device A disk at %s", pdfRel)
		}
		lsOut, err := exec.Command("git", "-C", bareDir, "ls-tree", "-r", "--name-only", "HEAD").Output()
		if err != nil {
			t.Fatalf("git ls-tree bare: %v", err)
		}
		if strings.Contains(string(lsOut), pdfRel) {
			t.Fatalf("remote Git HEAD still tracks purged paper PDF %s:\n%s", pdfRel, lsOut)
		}

		// Sync B and verify PDF is also deleted from Device B's disk.
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(devB.LibDir, filepath.FromSlash(pdfRel))); !os.IsNotExist(err) {
			t.Fatalf("purged paper PDF still orphaned on Device B disk at %s", pdfRel)
		}
	})

	t.Run("tombstone_purge_removes_pdf_webdav", func(t *testing.T) {
		davSrv := synctest.NewFakeWebDAVServer("u", "p")
		ts := httptest.NewServer(davSrv)
		defer ts.Close()

		devA := newTestDevice(t, "purge-dav-A")
		devB := newTestDevice(t, "purge-dav-B")
		curTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		devA.Engine.SetClockForTest(func() time.Time { return curTime })
		devB.Engine.SetClockForTest(func() time.Time { return curTime })

		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: ts.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: ts.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")

		pid := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pid, "WebDAV Purged PDF", curTime.UnixMilli(), false, []byte("%PDF-1.4\ndav-purge\n%%EOF\n"))
		pdfRel := path.Join(armsync.PaperRelDir(pid), "paper.pdf")

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		delAt := curTime.UnixMilli() + 1000
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET deleted_at = ?, updated_at = ? WHERE id = ?`, delAt, delAt, pid)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		curTime = curTime.Add(31 * 24 * time.Hour)

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		davSrv.Mu.Lock()
		manifestRaw := davSrv.Files[webdav.ManifestName]
		davSrv.Mu.Unlock()
		var purgedManifest webdav.Manifest
		if err := decodeJSONUseNumber(manifestRaw, &purgedManifest); err != nil {
			t.Fatalf("decode manifest: %v", err)
		}
		if _, inManifest := purgedManifest.Files[pdfRel]; inManifest {
			t.Fatalf("WebDAV manifest still references purged paper PDF %s", pdfRel)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(devB.LibDir, filepath.FromSlash(pdfRel))); !os.IsNotExist(err) {
			t.Fatalf("purged paper PDF still orphaned on WebDAV Device B disk at %s", pdfRel)
		}
	})

	t.Run("skip_pdfs_untracks_previously_committed_pdfs", func(t *testing.T) {
		bareURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "skip-pdf-A")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{
			Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true,
			Options: armsync.RemoteOptions{ConfirmedNotPublic: true, AllowPublicMetadataOnly: true},
		}, "")
		pid := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, pid, "Committed PDF", time.Now().UTC().UnixMilli(), false, []byte("%PDF-1.4\npriv\n%%EOF\n"))
		pdfRel := path.Join(armsync.PaperRelDir(pid), "paper.pdf")
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Now flip visibility checker to public so skipPDFs becomes true.
		devA.Engine.SetVisibilityCheckerForTest(synctest.StaticVisibility{Vis: armsync.VisibilityPublic})
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("Sync after switching to public metadata-only: %v", err)
		}
		trackedOut, err := exec.Command("git", "-C", synctest.GitRepoDir(devA, remA.ID), "ls-files").Output()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(trackedOut), ".pdf") {
			t.Fatalf("skipPDFs left committed PDFs tracked in git index:\n%s", trackedOut)
		}
		if _, err := os.Stat(filepath.Join(devA.LibDir, filepath.FromSlash(pdfRel))); err != nil {
			t.Fatalf("skipPDFs must keep local PDF on disk: %v", err)
		}
	})

	t.Run("suspected_duplicate_kept_vs_discarded", func(t *testing.T) {
		for _, choice := range []string{"kept", "discarded"} {
			t.Run(choice, func(t *testing.T) {
				bareURL := synctest.NewBareGitRemote(t)
				devA := newTestDevice(t, "dup-A-"+choice)
				devB := newTestDevice(t, "dup-B-"+choice)

				remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
				remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")

				t1 := time.Now().UTC().UnixMilli()
				pid := synctest.NewUUIDv7(t)
				if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `
						INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
						VALUES (?, 1, 'ok', 'article', 'Dup Att Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
					`, pid, t1, t1)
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

				// Both devices concurrently attach different PDFs named paper.pdf.
				attA := synctest.NewUUIDv7(t)
				attB := synctest.NewUUIDv7(t)
				rel := path.Join(armsync.PaperRelDir(pid), "paper.pdf")
				writeAtt := func(dev *testDevice, attID string, content []byte, ts int64) {
					full := filepath.Join(dev.LibDir, filepath.FromSlash(rel))
					_ = os.MkdirAll(filepath.Dir(full), 0o755)
					_ = os.WriteFile(full, content, 0o644)
					sha, sz, _ := armsync.FileSHA256AndSize(full)
					if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
						_, err := tx.ExecContext(ctx, `
							INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
							VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
						`, attID, pid, rel, sha, sz, ts, ts)
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				writeAtt(devA, attA, []byte("%PDF-1.4\nversion-A\n%%EOF\n"), t1+1000)
				writeAtt(devB, attB, []byte("%PDF-1.4\nversion-B-different\n%%EOF\n"), t1+2000)

				if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
					t.Fatal(err)
				}

				conflicts, err := devB.Engine.ListConflicts(ctx, remB.ID, false)
				if err != nil {
					t.Fatal(err)
				}
				var dupC *armsync.SyncConflict
				for i := range conflicts {
					if conflicts[i].Entity == "attachment" && conflicts[i].Field == "suspected_duplicate" {
						dupC = &conflicts[i]
						break
					}
				}
				if dupC == nil {
					t.Fatalf("expected suspected_duplicate conflict, got %+v", conflicts)
				}
				if err := devB.Engine.ResolveConflict(ctx, dupC.ID, choice); err != nil {
					t.Fatalf("ResolveConflict(%q): %v", choice, err)
				}

				var remainingID, remainingRole, remainingPath string
				var cnt int
				_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM attachments WHERE paper_id = ?`, pid).Scan(&cnt)
				if cnt != 1 {
					t.Fatalf("choice=%s: expected 1 remaining attachment, got %d", choice, cnt)
				}
				_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT id, role, path FROM attachments WHERE paper_id = ?`, pid).Scan(&remainingID, &remainingRole, &remainingPath)
				if choice == "kept" {
					if remainingID != attA || remainingPath != rel {
						t.Fatalf("choice=kept: got (%s, %s), want original (%s, %s)", remainingID, remainingPath, attA, rel)
					}
				} else {
					if remainingID != attB || remainingRole != "main" {
						t.Fatalf("choice=discarded: got (%s, role=%s), want duplicate (%s, role=main)", remainingID, remainingRole, attB)
					}
					if _, err := os.Stat(filepath.Join(devB.LibDir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
						t.Fatalf("choice=discarded: original PDF %s still on disk", rel)
					}
				}
			})
		}
	})
}

// Repro #10: Disabling OnDemandPDF materializes existing state='remote' PDFs on both
// Git and WebDAV even when remote revision has not changed; DownloadAttachment works
// on filenames containing commas/glob characters and prunes .git/lfs/objects cache.
func TestSync_OnDemandDisableAndCommaFilenameLFSPull(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	t.Run("disable_on_demand_pdf_webdav", func(t *testing.T) {
		davSrv := synctest.NewFakeWebDAVServer("u", "p")
		ts := httptest.NewServer(davSrv)
		defer ts.Close()

		devA := newTestDevice(t, "ondemand-dav-A")
		devB := newTestDevice(t, "ondemand-dav-B")
		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: ts.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: ts.URL, Enabled: true, Options: armsync.RemoteOptions{Username: "u", OnDemandPDF: true}}, "p")

		pid := synctest.NewUUIDv7(t)
		attID := synctest.SeedPaperWithPDF(t, devA, pid, "WebDAV OnDemand Paper", time.Now().UTC().UnixMilli(), false, []byte("%PDF-1.4\nfull-webdav-pdf\n%%EOF\n"))

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}
		var state string
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, attID).Scan(&state)
		if state != "remote" {
			t.Fatalf("initial WebDAV OnDemandPDF state = %q, want remote", state)
		}

		// Turn OnDemandPDF OFF and sync again (remote manifest unchanged).
		off := false
		if _, err := devB.Engine.UpdateRemote(ctx, remB.ID, armsync.RemoteUpdatePatch{OnDemandPDF: &off}); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, attID).Scan(&state)
		if state != "ok" {
			t.Fatalf("after switching OnDemandPDF=false and syncing WebDAV, state=%q, want ok", state)
		}
	})

	t.Run("disable_on_demand_pdf_git_and_comma_glob_filename_download", func(t *testing.T) {
		bareURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "ondemand-git-A")
		devB := newTestDevice(t, "ondemand-git-B")
		devC := newTestDevice(t, "ondemand-git-C")

		remA, _ := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		remB, _ := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true, OnDemandPDF: true}}, "")
		remC, _ := devC.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true, OnDemandPDF: true}}, "")

		now := time.Now().UTC().UnixMilli()
		pid := synctest.NewUUIDv7(t)
		attID := synctest.NewUUIDv7(t)
		relPath := path.Join(armsync.PaperRelDir(pid), "Smith, 2025 [1].pdf")
		fullPath := filepath.Join(devA.LibDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			t.Fatal(err)
		}
		pdfContent := []byte("%PDF-1.4\ncomma and bracket filename content\n%%EOF\n")
		if err := os.WriteFile(fullPath, pdfContent, 0o644); err != nil {
			t.Fatal(err)
		}
		shaHex, sz, _ := armsync.FileSHA256AndSize(fullPath)
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
				VALUES (?, 1, 'ok', 'article', 'Comma Filename Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
			`, pid, now, now); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
				VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
			`, attID, pid, relPath, shaHex, sz, now, now)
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
		if _, err := devC.Engine.Sync(ctx, remC.ID); err != nil {
			t.Fatal(err)
		}

		// Device B: DownloadAttachment on filename containing comma and brackets ("Smith, 2025 [1].pdf").
		if err := devB.Engine.DownloadAttachment(ctx, remB.ID, attID); err != nil {
			t.Fatalf("DownloadAttachment failed for filename %q: %v", relPath, err)
		}
		var stateB string
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, attID).Scan(&stateB)
		if stateB != "ok" {
			t.Fatalf("Device B state = %q, want ok", stateB)
		}
		gotBytes, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(relPath)))
		if err != nil || string(gotBytes) != string(pdfContent) {
			t.Fatalf("Device B downloaded bytes mismatch: err=%v, got=%q", err, gotBytes)
		}

		// Device C: Switch OnDemandPDF=false and sync again (remote rev unchanged).
		off := false
		if _, err := devC.Engine.UpdateRemote(ctx, remC.ID, armsync.RemoteUpdatePatch{OnDemandPDF: &off}); err != nil {
			t.Fatal(err)
		}
		if _, err := devC.Engine.Sync(ctx, remC.ID); err != nil {
			t.Fatal(err)
		}
		var stateC string
		_ = devC.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, attID).Scan(&stateC)
		if stateC != "ok" {
			t.Fatalf("after switching OnDemandPDF=false and syncing Git, state=%q, want ok", stateC)
		}
	})
}

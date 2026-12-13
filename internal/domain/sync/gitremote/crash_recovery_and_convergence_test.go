package gitremote

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_CrashInjectionEveryGitBoundaryAndStaleLocks verifies:
// injecting a crash (plus stale .git/index.lock) at EVERY Git sync step boundary
// (export, commit before/after meta, fast-forward before import, 3-way merge
// before import, import before push, push before cursor) must recover cleanly
// on the next Sync with PRAGMA integrity_check == ok and zero data loss across
// both devices.
func TestSync_CrashInjectionEveryGitBoundaryAndStaleLocks(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	checkIntegrity := func(t *testing.T, dev *testDevice) {
		t.Helper()
		var res string
		if err := dev.DB.Reader().QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&res); err != nil {
			t.Fatalf("%s integrity_check query: %v", dev.Name, err)
		}
		if res != "ok" {
			t.Fatalf("%s integrity_check = %q, want ok", dev.Name, res)
		}
	}

	// Subtest A: Fast-forward crash right after applyMergeResultToGit before Import commits
	// (+ stale .git/index.lock) must NOT wipe Device A's papers/PDFs on recovery.
	t.Run("fast_forward_crash_before_import", func(t *testing.T) {
		t.Parallel()
		bareURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "ff-crash-A")
		devB := newTestDevice(t, "ff-crash-B")

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}

		// Initial common baseline R0 with paper p0.
		t0 := time.Now().UTC().UnixMilli()
		p0 := synctest.NewUUIDv7(t)
		synctest.SeedPaperWithPDF(t, devA, p0, "Baseline Paper", t0, false, []byte("%PDF-1.4\nbase\n%%EOF\n"))
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		// Device A adds p1 with managed PDF and updates p0.venue, then pushes R1.
		t1 := max(t0+2000, time.Now().UTC().UnixMilli()+1000)
		p1 := synctest.NewUUIDv7(t)
		pdfBytes := []byte("%PDF-1.4\nremote-added-pdf\n%%EOF\n")
		synctest.SeedPaperWithPDF(t, devA, p1, "Remote Added Paper", t1, false, pdfBytes)
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'SOSP', updated_at = ? WHERE id = ?`, t1, p0)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		// Device B (no local changes -> fast-forward) crashes after applyMergeResultToGit before Import,
		// AND leaves a stale .git/index.lock behind.
		injectedErr := errors.New("simulated SIGKILL after fast-forward before import")
		devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
			if phase == "after_ff_before_import" {
				_ = os.WriteFile(filepath.Join(synctest.GitRepoDir(devB, remB.ID), ".git", "index.lock"), []byte("stale"), 0o600)
				return injectedErr
			}
			return nil
		})
		if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, injectedErr) {
			t.Fatalf("expected injected ff crash, got %v", err)
		}
		devB.Engine.SetGitSyncPhaseHookForTest(nil)

		// Recovery sync on B, then sync on A: neither device loses p1, its PDF, or p0.venue!
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("recovery sync B: %v", err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("post-recovery sync A: %v", err)
		}

		for _, dev := range []*testDevice{devA, devB} {
			checkIntegrity(t, dev)
			var cnt int
			_ = dev.DB.Reader().QueryRowContext(ctx, `SELECT count(*) FROM papers WHERE id = ? AND deleted_at IS NULL`, p1).Scan(&cnt)
			if cnt != 1 {
				t.Fatalf("%s: DATA LOSS after ff crash recovery: p1 count=%d, want 1", dev.Name, cnt)
			}
			var venue string
			_ = dev.DB.Reader().QueryRowContext(ctx, `SELECT COALESCE(venue, '') FROM papers WHERE id = ?`, p0).Scan(&venue)
			if venue != "SOSP" {
				t.Fatalf("%s: DATA LOSS after ff crash recovery: p0.venue=%q, want SOSP", dev.Name, venue)
			}
			var relPath string
			if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id = ?`, p1).Scan(&relPath); err != nil {
				t.Fatalf("%s: missing attachment row for p1: %v", dev.Name, err)
			}
			gotPDF, err := os.ReadFile(filepath.Join(dev.LibDir, filepath.FromSlash(relPath)))
			if err != nil || string(gotPDF) != string(pdfBytes) {
				t.Fatalf("%s: missing/corrupt PDF for p1 after recovery: err=%v len=%d", dev.Name, err, len(gotPDF))
			}
		}
	})

	// Subtest B: Crash injection at EVERY step boundary during a divergent 3-way merge
	// (where Device A adds pA + edits p0.venue='OSDI', and Device B adds pB with local PDF + edits p0.abstract).
	phases := []string{
		"after_export",
		"after_commit_before_meta",
		"after_commit",
		"after_merge_tree_before_ref",
		"after_merge_before_import",
		"after_import_before_checkout",
		"after_import_before_push",
		"after_push_before_cursor",
	}
	for _, crashPhase := range phases {
		crashPhase := crashPhase
		t.Run("divergent_crash_"+crashPhase, func(t *testing.T) {
			t.Parallel()
			bareURL := synctest.NewBareGitRemote(t)
			devA := newTestDevice(t, "div-A-"+crashPhase)
			devB := newTestDevice(t, "div-B-"+crashPhase)

			remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
			if err != nil {
				t.Fatal(err)
			}
			remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
			if err != nil {
				t.Fatal(err)
			}

			// Shared baseline R0 with p0.
			t0 := time.Now().UTC().UnixMilli()
			p0 := synctest.NewUUIDv7(t)
			synctest.SeedPaperWithPDF(t, devA, p0, "Shared Paper", t0, false, []byte("%PDF-1.4\nshared\n%%EOF\n"))
			if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
				t.Fatal(err)
			}

			// Divergent offline edits on A and B.
			t1 := max(t0+2000, time.Now().UTC().UnixMilli()+1000)
			pA := synctest.NewUUIDv7(t)
			pB := synctest.NewUUIDv7(t)
			pdfA := []byte("%PDF-1.4\nfrom-A\n%%EOF\n")
			pdfB := []byte("%PDF-1.4\nfrom-B\n%%EOF\n")
			synctest.SeedPaperWithPDF(t, devA, pA, "Paper From A", t1, false, pdfA)
			synctest.SeedPaperWithPDF(t, devB, pB, "Paper From B", t1+100, false, pdfB)
			if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE papers SET venue = 'OSDI', updated_at = ? WHERE id = ?`, t1, p0)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE papers SET abstract = 'B abstract', updated_at = ? WHERE id = ?`, t1+100, p0)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			// Device A pushes R1 first.
			if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
				t.Fatal(err)
			}

			// Inject crash + stale .git/index.lock on Device B at crashPhase.
			injectedErr := errors.New("simulated crash at " + crashPhase)
			hit := false
			devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
				if phase == crashPhase {
					hit = true
					_ = os.WriteFile(filepath.Join(synctest.GitRepoDir(devB, remB.ID), ".git", "index.lock"), []byte("stale"), 0o600)
					return injectedErr
				}
				return nil
			})
			if _, err := devB.Engine.Sync(ctx, remB.ID); !errors.Is(err, injectedErr) {
				t.Fatalf("phase %s: expected injected crash error, got %v (hit=%v)", crashPhase, err, hit)
			}
			if !hit {
				t.Fatalf("phase %s was never reached", crashPhase)
			}
			devB.Engine.SetGitSyncPhaseHookForTest(nil)

			// Recovery sync on B, then sync on A.
			if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
				t.Fatalf("phase %s recovery sync B: %v", crashPhase, err)
			}
			if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
				t.Fatalf("phase %s post-recovery sync A: %v", crashPhase, err)
			}

			// Verify both A and B are identical with p0 (venue=OSDI, abstract=B abstract), pA+pdfA, pB+pdfB.
			for _, dev := range []*testDevice{devA, devB} {
				checkIntegrity(t, dev)
				var venue, abstract string
				if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT COALESCE(venue,''), COALESCE(abstract,'') FROM papers WHERE id = ?`, p0).Scan(&venue, &abstract); err != nil {
					t.Fatalf("phase %s %s read p0: %v", crashPhase, dev.Name, err)
				}
				if venue != "OSDI" || abstract != "B abstract" {
					t.Fatalf("phase %s %s p0 diverged: venue=%q abstract=%q, want OSDI / 'B abstract'", crashPhase, dev.Name, venue, abstract)
				}
				for _, tc := range []struct {
					pid  string
					want []byte
				}{{pA, pdfA}, {pB, pdfB}} {
					var relPath string
					if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT path FROM attachments WHERE paper_id = ?`, tc.pid).Scan(&relPath); err != nil {
						t.Fatalf("phase %s %s missing paper/attachment %s: %v", crashPhase, dev.Name, tc.pid, err)
					}
					got, err := os.ReadFile(filepath.Join(dev.LibDir, filepath.FromSlash(relPath)))
					if err != nil || string(got) != string(tc.want) {
						t.Fatalf("phase %s %s PDF %s lost/corrupt: err=%v got=%q", crashPhase, dev.Name, tc.pid, err, string(got))
					}
				}
			}
		})
	}
}

// TestSync_CitationKeyReassignmentAndConcurrentConvergence verifies:
//  1. Valid reassignment/swap of citation_key from p2 -> p1 (where p1.id < p2.id)
//     must NOT silently wipe p1.citation_key on import.
//  2. Concurrent assignment of the same citation_key on two distinct papers across
//     devices must converge deterministically (no blanking, no divergence, and a
//     sync_conflict recorded on citation_key).
func TestSync_CitationKeyReassignmentAndConcurrentConvergence(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	t.Run("citation_key_reassignment_from_p2_to_p1_preserved", func(t *testing.T) {
		bareURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "ck-reassign-A")
		devB := newTestDevice(t, "ck-reassign-B")

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}

		// Ensure p1 < p2 lexicographically.
		p1 := "01900000-0000-7000-8000-000000000001"
		p2 := "01900000-0000-7000-8000-000000000002"
		t0 := time.Now().UTC().UnixMilli()
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO papers (id, seq, status, type, title, citation_key, added_at, updated_at)
				VALUES (?, 1, 'ok', 'article', 'Paper One', 'other2024', ?, ?)
			`, p1, t0, t0); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO papers (id, seq, status, type, title, citation_key, added_at, updated_at)
				VALUES (?, 2, 'ok', 'article', 'Paper Two', 'smith2024', ?, ?)
			`, p2, t0, t0)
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

		// On Device B: rename p2 to smith2024b and assign smith2024 to p1 (and swap test).
		t1 := max(t0+2000, time.Now().UTC().UnixMilli()+1000)
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE papers SET citation_key = 'smith2024b', updated_at = ? WHERE id = ?`, t1, p2); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE papers SET citation_key = 'smith2024', updated_at = ? WHERE id = ?`, t1, p1)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		for _, dev := range []*testDevice{devA, devB} {
			var ck1, ck2 sql.NullString
			if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT citation_key FROM papers WHERE id = ?`, p1).Scan(&ck1); err != nil {
				t.Fatal(err)
			}
			if err := dev.DB.Reader().QueryRowContext(ctx, `SELECT citation_key FROM papers WHERE id = ?`, p2).Scan(&ck2); err != nil {
				t.Fatal(err)
			}
			if !ck1.Valid || ck1.String != "smith2024" || !ck2.Valid || ck2.String != "smith2024b" {
				t.Fatalf("%s: citation_key reassignment corrupted: p1=%+v p2=%+v, want smith2024 / smith2024b", dev.Name, ck1, ck2)
			}
		}
	})

	t.Run("concurrent_same_citation_key_converges_deterministically", func(t *testing.T) {
		bareURL := synctest.NewBareGitRemote(t)
		devA := newTestDevice(t, "ck-dup-A")
		devB := newTestDevice(t, "ck-dup-B")

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
		if err != nil {
			t.Fatal(err)
		}

		// Sync empty baseline first so both devices share history.
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatal(err)
		}

		t1 := time.Now().UTC().UnixMilli() + 1000
		pEarly := "01900000-0000-7000-8000-000000000010"
		pLate := "01900000-0000-7000-8000-000000000020"
		// Device A creates pLate with vaswani2017; Device B creates pEarly (earlier added_at) with vaswani2017.
		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO papers (id, seq, status, type, title, citation_key, added_at, updated_at)
				VALUES (?, 1, 'ok', 'article', 'Late Paper', 'vaswani2017', ?, ?)
			`, pLate, t1+500, t1+500)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := devB.DB.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO papers (id, seq, status, type, title, citation_key, added_at, updated_at)
				VALUES (?, 1, 'ok', 'article', 'Early Paper', 'vaswani2017', ?, ?)
			`, pEarly, t1, t1)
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
		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatal(err)
		}

		var aEarly, aLate, bEarly, bLate sql.NullString
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT citation_key FROM papers WHERE id = ?`, pEarly).Scan(&aEarly)
		_ = devA.DB.Reader().QueryRowContext(ctx, `SELECT citation_key FROM papers WHERE id = ?`, pLate).Scan(&aLate)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT citation_key FROM papers WHERE id = ?`, pEarly).Scan(&bEarly)
		_ = devB.DB.Reader().QueryRowContext(ctx, `SELECT citation_key FROM papers WHERE id = ?`, pLate).Scan(&bLate)

		if !aEarly.Valid || !aLate.Valid || !bEarly.Valid || !bLate.Valid {
			t.Fatalf("citation_key was blanked: A=(%v,%v) B=(%v,%v)", aEarly, aLate, bEarly, bLate)
		}
		if aEarly.String != "vaswani2017" || aLate.String != "vaswani2017b" || bEarly.String != aEarly.String || bLate.String != aLate.String {
			t.Fatalf("devices diverged on concurrent duplicate citation_key: A=(%q,%q) B=(%q,%q)", aEarly.String, aLate.String, bEarly.String, bLate.String)
		}

		conflicts, err := devB.Engine.ListConflicts(ctx, remB.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		foundCKConflict := false
		for _, c := range conflicts {
			if c.Entity == "paper" && c.EntityID == pLate && c.Field == "citation_key" {
				foundCKConflict = true
			}
		}
		if !foundCKConflict {
			t.Fatalf("expected citation_key conflict recorded on B for %s, got %+v", pLate, conflicts)
		}
	})
}

// TestSync_ToggleConvertLinkedToManagedConvertsExistingSyncedLinkedAttachment verifies:
// enabling ConvertLinkedToManaged=true on an existing remote must select, convert,
// and upload linked attachments belonging to already-synced papers during incremental Export.
func TestSync_ToggleConvertLinkedToManagedConvertsExistingSyncedLinkedAttachment(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	bareURL := synctest.NewBareGitRemote(t)
	devA := newTestDevice(t, "toggle-conv-A")
	devB := newTestDevice(t, "toggle-conv-B")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true, ConvertLinkedToManaged: false},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{
		Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
	}, "")
	if err != nil {
		t.Fatal(err)
	}

	extDir := t.TempDir()
	extPDF := filepath.Join(extDir, "external.pdf")
	pdfBytes := []byte("%PDF-1.4\nexternal-linked-body\n%%EOF\n")
	if err := os.WriteFile(extPDF, pdfBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	sha, sz, err := armsync.FileSHA256AndSize(extPDF)
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Now().UTC().UnixMilli()
	pid := synctest.NewUUIDv7(t)
	attID := synctest.NewUUIDv7(t)
	if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Linked Conversion Paper', ?, ?)
		`, pid, t0, t0); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'linked', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
		`, attID, pid, extPDF, sha, sz, t0, t0)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Sync 1 with ConvertLinkedToManaged=false: peer B sees linked/missing.
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}
	var mode1, state1 string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT link_mode, state FROM attachments WHERE id = ?`, attID).Scan(&mode1, &state1); err != nil {
		t.Fatal(err)
	}
	if mode1 != "linked" || state1 != "missing" {
		t.Fatalf("before toggle expected (linked, missing) on B, got (%q, %q)", mode1, state1)
	}

	// Toggle ConvertLinkedToManaged=true on A without touching the paper row, then sync A -> B.
	convTrue := true
	if _, err := devA.Engine.UpdateRemote(ctx, remA.ID, armsync.RemoteUpdatePatch{ConvertLinkedToManaged: &convTrue}); err != nil {
		t.Fatal(err)
	}
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync A after toggling ConvertLinkedToManaged: %v", err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync B after toggling ConvertLinkedToManaged: %v", err)
	}

	var mode2, state2, path2 string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT link_mode, state, path FROM attachments WHERE id = ?`, attID).Scan(&mode2, &state2, &path2); err != nil {
		t.Fatal(err)
	}
	if mode2 != "managed" || state2 != "ok" {
		t.Fatalf("toggling ConvertLinkedToManaged=true failed to convert existing linked attachment: got (%q, %q), want (managed, ok)", mode2, state2)
	}
	gotPDF, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(path2)))
	if err != nil || string(gotPDF) != string(pdfBytes) {
		t.Fatalf("converted PDF missing/corrupt on B: err=%v len=%d", err, len(gotPDF))
	}
}

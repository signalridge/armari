package gitremote

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

// TestSync_Git_DownloadedPDFNeverOverwrittenByLFSPointerAcrossCrashes verifies:
// Git runs exclusively inside the sync state dir (<dataDir>/sync/<remoteID>/git-repo),
// NEVER inside libraryDir. A downloaded, verified state='ok' PDF in libraryDir is
// never replaced by a 130-byte LFS pointer across Sync runs, crashes at any phase,
// or subsequent remote commits.
func TestSync_Git_DownloadedPDFNeverOverwrittenByLFSPointerAcrossCrashes(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	bareURL := synctest.NewBareGitRemote(t)
	devA := newTestDevice(t, "r5-git-ptr-A")
	devB := newTestDevice(t, "r5-git-ptr-B")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
	if err != nil {
		t.Fatal(err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true, OnDemandPDF: true}}, "")
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Now().UTC().UnixMilli()
	p0 := synctest.NewUUIDv7(t)
	pdfP0 := []byte("%PDF-1.4\nverified-downloaded-pdf-never-pointer-r5\n%%EOF\n")
	synctest.SeedPaperWithPDF(t, devA, p0, "Verified Paper", t0, false, pdfP0)
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	// Assert R1: no .git directory and no LFS pointer file exist inside libraryDir.
	if _, err := os.Stat(filepath.Join(devB.LibDir, ".git")); !os.IsNotExist(err) {
		t.Fatalf("libraryDir must NOT contain .git (R1), stat err=%v", err)
	}
	pdfRel := path.Join(armsync.PaperRelDir(p0), "paper.pdf")
	pdfFullB := filepath.Join(devB.LibDir, filepath.FromSlash(pdfRel))
	if _, err := os.Stat(pdfFullB); !os.IsNotExist(err) {
		t.Fatalf("undownloaded OnDemandPDF attachment must not write pointer into libraryDir, stat err=%v", err)
	}

	// Download p0/paper.pdf on B -> verified real PDF, state='ok'.
	var att0 string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT id FROM attachments WHERE paper_id = ?`, p0).Scan(&att0); err != nil {
		t.Fatal(err)
	}
	if err := devB.Engine.DownloadAttachment(ctx, remB.ID, att0); err != nil {
		t.Fatalf("DownloadAttachment p0: %v", err)
	}

	assertP0IntactOnB := func(label string) {
		t.Helper()
		isPtr, err := armsync.FileIsLFSPointer(pdfFullB)
		if err != nil || isPtr {
			t.Fatalf("%s: verified PDF replaced by LFS pointer or missing (isPtr=%v, err=%v)", label, isPtr, err)
		}
		got, err := os.ReadFile(pdfFullB)
		if err != nil || !bytes.Equal(got, pdfP0) {
			t.Fatalf("%s: verified PDF bytes altered (err=%v, len=%d)", label, err, len(got))
		}
		var state string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, att0).Scan(&state); err != nil {
			t.Fatalf("%s: query att0 state: %v", label, err)
		}
		if state != "ok" {
			t.Fatalf("%s: att0 state = %q, want ok", label, state)
		}
	}

	assertP0IntactOnB("after DownloadAttachment")

	// Device A pushes a new paper p1 (R1).
	p1 := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, devA, p1, "Second Paper", t0+2000, false, []byte("%PDF-1.4\npaper-1\n%%EOF\n"))
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}

	// Inject crashes at every Git sync boundary on B while pulling R1 and assert
	// p0/paper.pdf is NEVER turned into an LFS pointer at any point.
	for _, crashPhase := range []string{"after_export", "after_commit", "after_ff_before_import", "after_import_before_materialize"} {
		injectedErr := errors.New("simulated crash at " + crashPhase)
		devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
			if phase == crashPhase {
				// Assert right inside the phase hook before returning!
				assertP0IntactOnB("inside hook " + crashPhase)
				return injectedErr
			}
			return nil
		})
		_, err := devB.Engine.Sync(ctx, remB.ID)
		devB.Engine.SetGitSyncPhaseHookForTest(nil)
		if err != nil && !errors.Is(err, injectedErr) {
			t.Fatalf("phase %s unexpected error: %v", crashPhase, err)
		}
		assertP0IntactOnB("after crash " + crashPhase)
	}

	// Final clean recovery sync on B.
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("final recovery sync B: %v", err)
	}
	assertP0IntactOnB("after final recovery sync")
	synctest.AssertSQLiteIntegrityOK(t, ctx, devB)
}

// TestSync_Git_ConcurrentDownloadAttachmentAndSyncUnderRace verifies:
// running DownloadAttachment concurrently with Sync (including while Sync is
// between lfs fetch and smudge/import) never prunes Sync's staged LFS objects,
// never races under -race, and leaves all PDFs verified with state='ok'.
func TestSync_Git_ConcurrentDownloadAttachmentAndSyncUnderRace(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	bareURL := synctest.NewBareGitRemote(t)
	devA := newTestDevice(t, "r5-conc-A")
	devB := newTestDevice(t, "r5-conc-B")

	remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true}}, "")
	if err != nil {
		t.Fatal(err)
	}
	remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: bareURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{ConfirmedNotPublic: true, OnDemandPDF: true}}, "")
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Now().UTC().UnixMilli()
	p0 := synctest.NewUUIDv7(t)
	p1 := synctest.NewUUIDv7(t)
	pdf0 := []byte("%PDF-1.4\nconc-paper-0\n%%EOF\n")
	pdf1 := []byte("%PDF-1.4\nconc-paper-1\n%%EOF\n")
	synctest.SeedPaperWithPDF(t, devA, p0, "Conc Paper 0", t0, false, pdf0)
	synctest.SeedPaperWithPDF(t, devA, p1, "Conc Paper 1", t0+10, false, pdf1)

	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatal(err)
	}

	var att0, att1 string
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT id FROM attachments WHERE paper_id = ?`, p0).Scan(&att0); err != nil {
		t.Fatal(err)
	}
	if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT id FROM attachments WHERE paper_id = ?`, p1).Scan(&att1); err != nil {
		t.Fatal(err)
	}

	// A adds p2 and pushes R1.
	p2 := synctest.NewUUIDv7(t)
	pdf2 := []byte("%PDF-1.4\nconc-paper-2\n%%EOF\n")
	synctest.SeedPaperWithPDF(t, devA, p2, "Conc Paper 2", t0+2000, false, pdf2)
	if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatal(err)
	}

	// Switch B to OnDemandPDF=false and run Sync concurrently with DownloadAttachment(att0) & DownloadAttachment(att1).
	off := false
	if _, err := devB.Engine.UpdateRemote(ctx, remB.ID, armsync.RemoteUpdatePatch{OnDemandPDF: &off}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	dlErrs := make([]error, 2)
	triggered := false
	devB.Engine.SetGitSyncPhaseHookForTest(func(phase string) error {
		if phase == "after_ff_before_import" && !triggered {
			triggered = true
			// Launch both DownloadAttachment(att0) and DownloadAttachment(att1)
			// concurrently in separate goroutines while Sync is in flight; G5
			// serializes them with Sync via the per-remote lock so neither can
			// race with Import or downgrade state='ok'.
			wg.Add(2)
			go func() {
				defer wg.Done()
				dlErrs[0] = devB.Engine.DownloadAttachment(ctx, remB.ID, att0)
			}()
			go func() {
				defer wg.Done()
				dlErrs[1] = devB.Engine.DownloadAttachment(ctx, remB.ID, att1)
			}()
		}
		return nil
	})

	if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
		wg.Wait()
		t.Fatalf("devB Sync with concurrent DownloadAttachment failed: %v", err)
	}
	wg.Wait()
	devB.Engine.SetGitSyncPhaseHookForTest(nil)

	if !triggered {
		t.Fatalf("expected after_ff_before_import hook to fire")
	}
	for i, dErr := range dlErrs {
		if dErr != nil {
			t.Fatalf("concurrent DownloadAttachment[%d] failed: %v", i, dErr)
		}
	}

	synctest.AssertSQLiteIntegrityOK(t, ctx, devB)
	for _, want := range []struct {
		pid string
		pdf []byte
	}{
		{p0, pdf0},
		{p1, pdf1},
		{p2, pdf2},
	} {
		var state, rel string
		if err := devB.DB.Reader().QueryRowContext(ctx, `SELECT state, path FROM attachments WHERE paper_id = ?`, want.pid).Scan(&state, &rel); err != nil {
			t.Fatalf("query %s on B: %v", want.pid, err)
		}
		if state != "ok" {
			t.Fatalf("paper %s attachment state = %q, want ok", want.pid, state)
		}
		got, err := os.ReadFile(filepath.Join(devB.LibDir, filepath.FromSlash(rel)))
		if err != nil || !bytes.Equal(got, want.pdf) {
			t.Fatalf("paper %s PDF mismatch on B: err=%v len=%d", want.pid, err, len(got))
		}
	}
}

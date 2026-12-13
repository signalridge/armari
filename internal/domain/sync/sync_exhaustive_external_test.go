package sync_test

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

func TestConflictDeviceAttributionGitAndWebDAV(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	// 1. Git: verify discarded_from records real remote device name.
	remoteURL := synctest.NewBareGitRemote(t)
	devAlpha := newTestDevice(t, "laptop-alpha")
	devBeta := newTestDevice(t, "desktop-beta")
	remA, _ := devAlpha.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true}, "")
	remB, _ := devBeta.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindGit, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true}, "")

	pID := synctest.NewUUIDv7(t)
	t1 := time.Now().UTC().UnixMilli()
	synctest.SeedPaperWithPDF(t, devAlpha, pID, "Base Title", t1, false, []byte("%PDF-1.4\nattr\n%%EOF\n"))
	if _, err := devAlpha.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync alpha 1: %v", err)
	}
	if _, err := devBeta.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync beta 1: %v", err)
	}

	// Alpha edits earlier (loses), Beta edits later (wins).
	tEarly := time.Now().UTC().UnixMilli() + 200
	tLate := tEarly + 5000
	_ = devAlpha.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Alpha Title', updated_at = ? WHERE id = ?`, tEarly, pID)
		return err
	})
	_ = devBeta.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'Beta Title', updated_at = ? WHERE id = ?`, tLate, pID)
		return err
	})

	if _, err := devAlpha.Engine.Sync(ctx, remA.ID); err != nil {
		t.Fatalf("Sync alpha 2: %v", err)
	}
	if _, err := devBeta.Engine.Sync(ctx, remB.ID); err != nil {
		t.Fatalf("Sync beta 2: %v", err)
	}

	conflicts, err := devBeta.Engine.ListConflicts(ctx, remB.ID, false)
	if err != nil || len(conflicts) != 1 {
		t.Fatalf("expected 1 Git conflict on beta, got %+v (err=%v)", conflicts, err)
	}
	if conflicts[0].DiscardedFrom != "laptop-alpha" {
		t.Fatalf("Git conflict DiscardedFrom = %q, want %q", conflicts[0].DiscardedFrom, "laptop-alpha")
	}

	// 2. WebDAV: verify discarded_from records real remote device name from manifest.
	dav := synctest.NewFakeWebDAVServer("u", "p")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	wA := newTestDevice(t, "dav-alpha")
	wB := newTestDevice(t, "dav-beta")
	wRemA, _ := wA.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL + "/lib", Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")
	wRemB, _ := wB.Engine.AddRemote(ctx, armsync.Remote{Kind: armsync.KindWebDAV, URL: srv.URL + "/lib", Enabled: true, Options: armsync.RemoteOptions{Username: "u"}}, "p")

	wpID := synctest.NewUUIDv7(t)
	synctest.SeedPaperWithPDF(t, wA, wpID, "DAV Base", t1, false, []byte("%PDF-1.4\ndav-attr\n%%EOF\n"))
	if _, err := wA.Engine.Sync(ctx, wRemA.ID); err != nil {
		t.Fatalf("DAV sync A1: %v", err)
	}
	if _, err := wB.Engine.Sync(ctx, wRemB.ID); err != nil {
		t.Fatalf("DAV sync B1: %v", err)
	}
	tEarlyDAV := time.Now().UTC().UnixMilli() + 200
	tLateDAV := tEarlyDAV + 5000
	_ = wA.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'DAV Alpha', updated_at = ? WHERE id = ?`, tEarlyDAV, wpID)
		return err
	})
	_ = wB.DB.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE papers SET title = 'DAV Beta', updated_at = ? WHERE id = ?`, tLateDAV, wpID)
		return err
	})
	if _, err := wA.Engine.Sync(ctx, wRemA.ID); err != nil {
		t.Fatalf("DAV sync A2: %v", err)
	}
	if _, err := wB.Engine.Sync(ctx, wRemB.ID); err != nil {
		t.Fatalf("DAV sync B2: %v", err)
	}
	wConflicts, err := wB.Engine.ListConflicts(ctx, wRemB.ID, false)
	if err != nil || len(wConflicts) != 1 {
		t.Fatalf("expected 1 WebDAV conflict on beta, got %+v (err=%v)", wConflicts, err)
	}
	if wConflicts[0].DiscardedFrom != "dav-alpha" {
		t.Fatalf("WebDAV conflict DiscardedFrom = %q, want %q", wConflicts[0].DiscardedFrom, "dav-alpha")
	}
}

func TestDownloadCollectionAttachmentsGitAndWebDAV(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()

	runScenario := func(t *testing.T, kind string, remoteURL string, username, token string) {
		t.Helper()
		devA := newTestDevice(t, kind+"-col-a")
		devB := newTestDevice(t, kind+"-col-b")
		enqB := &synctest.RecordingEnqueuer{}
		devB.Engine.SetEnqueuerForTest(enqB)

		remA, err := devA.Engine.AddRemote(ctx, armsync.Remote{Kind: kind, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{Username: username}}, token)
		if err != nil {
			t.Fatal(err)
		}
		remB, err := devB.Engine.AddRemote(ctx, armsync.Remote{Kind: kind, URL: remoteURL, Branch: armsync.DefaultBranch, Enabled: true, Options: armsync.RemoteOptions{Username: username, OnDemandPDF: true}}, token)
		if err != nil {
			t.Fatal(err)
		}

		now := time.Now().UTC().UnixMilli()
		parentCol := synctest.NewUUIDv7(t)
		childCol := synctest.NewUUIDv7(t)
		pParent := synctest.NewUUIDv7(t)
		pChild := synctest.NewUUIDv7(t)
		attParent := synctest.SeedPaperWithPDF(t, devA, pParent, "Parent Folder Paper", now, false, []byte("%PDF-1.4\nparent-folder-pdf\n%%EOF\n"))
		attChild := synctest.SeedPaperWithPDF(t, devA, pChild, "Child Folder Paper", now, false, []byte("%PDF-1.4\nchild-folder-pdf\n%%EOF\n"))

		if err := devA.DB.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO collections (id, parent_id, name, position) VALUES (?, NULL, 'Parent', 0), (?, ?, 'Child', 0)`, parentCol, childCol, parentCol); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO collection_papers (collection_id, paper_id) VALUES (?, ?), (?, ?)`, parentCol, pParent, childCol, pChild)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := devA.Engine.Sync(ctx, remA.ID); err != nil {
			t.Fatalf("Sync A: %v", err)
		}
		if _, err := devB.Engine.Sync(ctx, remB.ID); err != nil {
			t.Fatalf("Sync B: %v", err)
		}

		// Non-recursive download on parentCol fetches only attParent.
		dl1, err := devB.Engine.DownloadCollectionAttachments(ctx, remB.ID, parentCol, false)
		if err != nil {
			t.Fatalf("DownloadCollectionAttachments non-recursive: %v", err)
		}
		if dl1.Downloaded != 1 || dl1.Failed != 0 || len(dl1.AttachmentIDs) != 1 || dl1.AttachmentIDs[0] != attParent {
			t.Fatalf("unexpected non-recursive result: %+v", dl1)
		}

		// Recursive download on parentCol skips attParent (already ok) and downloads attChild.
		dl2, err := devB.Engine.DownloadCollectionAttachments(ctx, remB.ID, parentCol, true)
		if err != nil {
			t.Fatalf("DownloadCollectionAttachments recursive: %v", err)
		}
		if dl2.Downloaded != 1 || dl2.Skipped != 1 || dl2.Failed != 0 || len(dl2.AttachmentIDs) != 1 || dl2.AttachmentIDs[0] != attChild {
			t.Fatalf("unexpected recursive result: %+v", dl2)
		}
		if enqB.Count() != 2 {
			t.Fatalf("expected 2 enqueued attachments, got %d", enqB.Count())
		}
	}

	t.Run("git", func(t *testing.T) {
		runScenario(t, armsync.KindGit, synctest.NewBareGitRemote(t), "", "")
	})
	t.Run("webdav", func(t *testing.T) {
		dav := synctest.NewFakeWebDAVServer("u", "tok")
		srv := httptest.NewServer(dav)
		defer srv.Close()
		runScenario(t, armsync.KindWebDAV, srv.URL+"/coltest", "u", "tok")
	})
}

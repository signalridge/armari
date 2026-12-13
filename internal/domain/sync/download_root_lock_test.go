package sync

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
)

type blockingFetchBackend struct {
	payload   []byte
	onFetch   func()
	fetchDone chan struct{}
}

func (b *blockingFetchBackend) Sync(context.Context, *Host, Remote, Credentials) (*SyncResult, error) {
	return &SyncResult{}, nil
}

func (b *blockingFetchBackend) FetchAttachment(_ context.Context, _ *Host, _ Remote, _ Credentials, _, _, dst string) error {
	if b.onFetch != nil {
		b.onFetch()
	}
	if err := os.WriteFile(dst, b.payload, 0o600); err != nil {
		return err
	}
	if b.fetchDone != nil {
		close(b.fetchDone)
	}
	return nil
}

func TestDownloadAttachment_BlocksWhileLibraryRootLocked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, libDirA := openSyncTestDB(t)

	paperID := newUUIDv7(t)
	attID := newUUIDv7(t)
	remoteID := "rem-root-lock"
	now := time.Now().UnixMilli()
	payload := []byte("%PDF-1.4\ndownload-under-root-lock\n%%EOF\n")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])
	relPath := path.Join(PaperRelDir(paperID), "paper.pdf")

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO remotes (id, kind, url, branch, options, enabled, created_at)
			VALUES (?, 'webdav', 'https://example.invalid/dav', 'main', '{}', 1, ?)
		`, remoteID, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Root Lock Test Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, paperID, now, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, ?, 'remote', ?)
		`, attID, paperID, relPath, shaHex, int64(len(payload)), now, now)
		return err
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	inFetch := make(chan struct{})
	releaseFetch := make(chan struct{})
	be := &blockingFetchBackend{
		payload: payload,
		onFetch: func() {
			close(inFetch)
			<-releaseFetch
		},
	}

	eng, err := NewEngine(EngineOptions{
		DB:                       db,
		LibraryDir:               libDirA,
		SkipStartupJournalReplay: true,
		Backends: map[string]Backend{
			KindWebDAV: be,
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- eng.DownloadAttachment(ctx, remoteID, attID)
	}()

	<-inFetch
	// Acquire the exclusive library root lock (as library.move does) while
	// FetchAttachment is in flight.
	unlockRoot := db.LockLibraryRoot()
	close(releaseFetch)

	select {
	case err := <-done:
		unlockRoot()
		t.Fatalf("DownloadAttachment completed while LockLibraryRoot was held (err=%v)", err)
	case <-time.After(150 * time.Millisecond):
		// Expected: blocked waiting for RLockLibraryRoot before commit & replay.
	}

	unlockRoot()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("DownloadAttachment failed after LockLibraryRoot released: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DownloadAttachment did not complete after LockLibraryRoot released")
	}

	fullPath := filepath.Join(libDirA, filepath.FromSlash(relPath))
	if _, err := os.Stat(fullPath); err != nil {
		t.Fatalf("expected downloaded file at %s: %v", fullPath, err)
	}
}

func TestDownloadAttachment_RejectsPublishIntoRetiredLibraryRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, libDirA := openSyncTestDB(t)
	libDirB := filepath.Join(t.TempDir(), "lib-b")
	if err := os.MkdirAll(libDirB, 0o755); err != nil {
		t.Fatalf("mkdir libDirB: %v", err)
	}

	paperID := newUUIDv7(t)
	attID := newUUIDv7(t)
	remoteID := "rem-root-moved"
	now := time.Now().UnixMilli()
	payload := []byte("%PDF-1.4\nin-flight-download-during-move\n%%EOF\n")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])
	relPath := path.Join(PaperRelDir(paperID), "paper.pdf")

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO remotes (id, kind, url, branch, options, enabled, created_at)
			VALUES (?, 'webdav', 'https://example.invalid/dav', 'main', '{}', 1, ?)
		`, remoteID, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, 1, 'ok', 'article', 'Root Move Test Paper', '', '', '', 0, 0, 0, 'unread', '{}', '{}', ?, ?)
		`, paperID, now, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, ?, 'remote', ?)
		`, attID, paperID, relPath, shaHex, int64(len(payload)), now, now)
		return err
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	var dirMu sync.RWMutex
	activeDir := libDirA
	resolveDir := func(context.Context) (string, error) {
		dirMu.RLock()
		defer dirMu.RUnlock()
		return activeDir, nil
	}

	inFetch := make(chan struct{})
	releaseFetch := make(chan struct{})
	be := &blockingFetchBackend{
		payload: payload,
		onFetch: func() {
			close(inFetch)
			<-releaseFetch
		},
	}

	eng, err := NewEngine(EngineOptions{
		DB:                       db,
		LibraryDir:               libDirA,
		ResolveLibraryDir:        resolveDir,
		SkipStartupJournalReplay: true,
		Backends: map[string]Backend{
			KindWebDAV: be,
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- eng.DownloadAttachment(ctx, remoteID, attID)
	}()

	<-inFetch
	// Simulate library.move switching the active library root from A to B under LockLibraryRoot.
	unlockRoot := db.LockLibraryRoot()
	dirMu.Lock()
	activeDir = libDirB
	dirMu.Unlock()
	unlockRoot()
	close(releaseFetch)

	err = <-done
	if !errors.Is(err, ErrLibraryRootChanged) {
		t.Fatalf("DownloadAttachment err = %v, want ErrLibraryRootChanged", err)
	}

	// Old retired root A must NOT receive the file.
	if _, statErr := os.Stat(filepath.Join(libDirA, filepath.FromSlash(relPath))); !os.IsNotExist(statErr) {
		t.Fatalf("retired library root A unexpectedly received downloaded file: err=%v", statErr)
	}
	// DB row must remain 'remote' (never falsely marked 'ok').
	var state string
	if err := db.Reader().QueryRowContext(ctx, `SELECT state FROM attachments WHERE id = ?`, attID).Scan(&state); err != nil {
		t.Fatalf("query attachment state: %v", err)
	}
	if state != model.StateRemote {
		t.Fatalf("attachment state = %q, want %q", state, model.StateRemote)
	}
	// Journal must remain empty (no stale journal pointing to retired root).
	var jCount int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_materialization_journal WHERE remote_id = ?`, remoteID).Scan(&jCount); err != nil {
		t.Fatalf("count journal: %v", err)
	}
	if jCount != 0 {
		t.Fatalf("expected 0 journal rows after root-change abort, got %d", jCount)
	}
}

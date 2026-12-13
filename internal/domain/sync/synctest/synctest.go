// Package synctest holds the fixtures shared by the scenario tests of the sync
// engine and its transports: two-device libraries on temporary SQLite files, a
// bare git remote, an in-memory WebDAV server, and small fakes. It is imported
// by tests only (archtest keeps production code from importing it).
package synctest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/platform/store"
)

// Device is one simulated installation: its own data dir, library dir,
// SQLite database, secret store, and sync Engine.
type Device struct {
	T       *testing.T
	Name    string
	DataDir string
	LibDir  string
	DB      *store.DB
	Secrets *MemSecretStore
	Engine  *armsync.Engine
}

// NewDevice opens a fresh library for name and builds its Engine with the
// given transports registered by remote kind.
func NewDevice(t *testing.T, name string, backends map[string]armsync.Backend) *Device {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	libDir := filepath.Join(root, "lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatalf("mkdir libDir: %v", err)
	}
	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open (%s): %v", name, err)
	}
	t.Cleanup(func() { _ = db.Close() })

	tr := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(tr.CloseIdleConnections)

	secrets := NewMemSecretStore()
	eng, err := armsync.NewEngine(armsync.EngineOptions{
		DB:         db,
		LibraryDir: libDir,
		DeviceName: name,
		Secrets:    secrets,
		Backends:   backends,
		HTTPClient: &http.Client{Timeout: 30 * time.Second, Transport: tr},
	})
	if err != nil {
		t.Fatalf("NewEngine (%s): %v", name, err)
	}
	return &Device{
		T:       t,
		Name:    name,
		DataDir: dataDir,
		LibDir:  libDir,
		DB:      db,
		Secrets: secrets,
		Engine:  eng,
	}
}

// GitRepoDir returns the internal state-dir git repository the git transport
// keeps for remoteID on dev.
func GitRepoDir(dev *Device, remoteID string) string {
	return filepath.Join(dev.DataDir, "sync", remoteID, "git-repo")
}

// StaticVisibility is a VisibilityChecker that always answers Vis.
type StaticVisibility struct {
	Vis armsync.Visibility
}

// Check implements armsync.VisibilityChecker.
func (s StaticVisibility) Check(context.Context, string, string) (armsync.Visibility, error) {
	return s.Vis, nil
}

// MemSecretStore is an in-memory SecretStore for tests.
type MemSecretStore struct {
	mu   sync.Mutex
	data map[string]string
}

// NewMemSecretStore returns an empty MemSecretStore.
func NewMemSecretStore() *MemSecretStore {
	return &MemSecretStore{data: make(map[string]string)}
}

// Get implements SecretStore; a missing key yields os.ErrNotExist.
func (m *MemSecretStore) Get(key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[key]
	if !ok {
		return "", os.ErrNotExist
	}
	return v, nil
}

// Set implements SecretStore.
func (m *MemSecretStore) Set(key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = value
	return nil
}

// Delete implements SecretStore.
func (m *MemSecretStore) Delete(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
	return nil
}

// NewBareGitRemote creates an empty bare git repository in a temp dir and returns its file:// URL.
func NewBareGitRemote(t *testing.T) string {
	t.Helper()
	bareDir := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "--bare", "-b", armsync.DefaultBranch, bareDir).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v (%s)", err, out)
	}
	return "file://" + bareDir
}

// NewUUIDv7 returns a fresh UUIDv7 string.
func NewUUIDv7(t *testing.T) string {
	t.Helper()
	u, err := uuid.NewV7()
	if err != nil {
		t.Fatalf("uuid.NewV7: %v", err)
	}
	return u.String()
}

// SeedPaperWithPDF inserts a paper with one managed PDF attachment (file written under dev.LibDir) and returns the attachment ID.
func SeedPaperWithPDF(t *testing.T, dev *Device, paperID, title string, ts int64, private bool, pdfBytes []byte) (attID string) {
	t.Helper()
	ctx := context.Background()
	relDir := armsync.PaperRelDir(paperID)
	relPath := relDir + "/paper.pdf"
	fullPath := filepath.Join(dev.LibDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("mkdir paper dir: %v", err)
	}
	if err := os.WriteFile(fullPath, pdfBytes, 0o644); err != nil {
		t.Fatalf("write pdf: %v", err)
	}
	sum := sha256.Sum256(pdfBytes)
	shaHex := hex.EncodeToString(sum[:])

	attID = NewUUIDv7(t)
	err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
		var nextSeq int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM papers`).Scan(&nextSeq); err != nil {
			return err
		}
		priv := 0
		if private {
			priv = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO papers (id, seq, status, type, title, abstract, venue, venue_short, rating, flagged, private, read_status, extra, field_sources, added_at, updated_at)
			VALUES (?, ?, 'ok', 'article', ?, '', '', '', 0, 0, ?, 'unread', '{}', '{}', ?, ?)
		`, paperID, nextSeq, title, priv, ts, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'main', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
		`, attID, paperID, relPath, shaHex, len(pdfBytes), ts, ts); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("SeedPaperWithPDF: %v", err)
	}
	return attID
}

// MustMarshalJSON marshals v with the engine's deterministic JSON encoder.
func MustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := armsync.MarshalDeterministicJSON(v)
	if err != nil {
		t.Fatalf("MarshalDeterministicJSON: %v", err)
	}
	return b
}

// SeedAdditionalManagedAttachment adds a second managed PDF attachment to paperID and returns its library-relative path.
func SeedAdditionalManagedAttachment(t *testing.T, dev *Device, paperID, attID, filename string, pdf []byte, nowMS int64) string {
	t.Helper()
	rel := path.Join(armsync.PaperRelDir(paperID), filename)
	full := filepath.Join(dev.LibDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, pdf, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(pdf)
	shaHex := hex.EncodeToString(sum[:])
	ctx := context.Background()
	if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'other', 'managed', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
		`, attID, paperID, rel, shaHex, len(pdf), nowMS, nowMS); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = CASE WHEN updated_at < ? THEN ? ELSE updated_at + 1 END WHERE id = ?`, nowMS, nowMS, paperID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return rel
}

// SeedLinkedAttachment adds a linked (external-file) attachment to paperID.
func SeedLinkedAttachment(t *testing.T, dev *Device, paperID, attID, absSrcPath string, nowMS int64) {
	t.Helper()
	shaHex, sz, err := armsync.FileSHA256AndSize(absSrcPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := dev.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at)
			VALUES (?, ?, 'other', 'linked', ?, 'application/pdf', ?, ?, ?, 'ok', ?)
		`, attID, paperID, absSrcPath, shaHex, sz, nowMS, nowMS); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE papers SET updated_at = CASE WHEN updated_at < ? THEN ? ELSE updated_at + 1 END WHERE id = ?`, nowMS, nowMS, paperID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// AssertSQLiteIntegrityOK fails the test unless PRAGMA integrity_check on dev reports ok.
func AssertSQLiteIntegrityOK(t *testing.T, ctx context.Context, dev *Device) {
	t.Helper()
	var res string
	if err := dev.DB.Reader().QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&res); err != nil {
		t.Fatalf("%s integrity_check query: %v", dev.Name, err)
	}
	if res != "ok" {
		t.Fatalf("%s integrity_check = %q, want ok", dev.Name, res)
	}
}

// FailingSecretStore is a SecretStore whose Get, Set, and Delete return fixed errors.
type FailingSecretStore struct {
	// GetErr and SetErr are returned by Get and by Set and Delete.
	GetErr error
	SetErr error
}

// Get implements SecretStore.
func (f FailingSecretStore) Get(string) (string, error) { return "", f.GetErr }

// Set implements SecretStore.
func (f FailingSecretStore) Set(string, string) error { return f.SetErr }

// Delete implements SecretStore.
func (f FailingSecretStore) Delete(string) error { return f.SetErr }

// RecordingEnqueuer is a PipelineEnqueuer that records every enqueued attachment.
type RecordingEnqueuer struct {
	mu    sync.Mutex
	calls []string
}

// EnqueueAttachment implements PipelineEnqueuer.
func (r *RecordingEnqueuer) EnqueueAttachment(_ context.Context, _ *sql.Tx, paperID, attachmentID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, paperID+":"+attachmentID)
	return nil
}

// Count returns how many attachments were enqueued.
func (r *RecordingEnqueuer) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

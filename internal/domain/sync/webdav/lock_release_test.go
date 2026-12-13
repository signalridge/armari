package webdav

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
	"github.com/signalridge/armari/internal/platform/store"
)

type reqMetaKey struct{}

type requirePreparedTransport struct {
	base             http.RoundTripper
	rejectedDeletes  atomic.Int32
	permittedDeletes atomic.Int32
}

func (t *requirePreparedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Context().Value(reqMetaKey{}) == nil {
		if req.Method == http.MethodDelete {
			t.rejectedDeletes.Add(1)
		}
		return nil, errors.New("outbound request missing RequestMeta")
	}
	if req.Method == http.MethodDelete {
		t.permittedDeletes.Add(1)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func TestWebDAVLock_ReleaseAndAbortUsePrepareHTTP(t *testing.T) {
	ctx := context.Background()
	dav := synctest.NewFakeWebDAVServer("alice", "tok")
	srv := httptest.NewServer(dav)
	defer srv.Close()

	rt := &requirePreparedTransport{base: srv.Client().Transport}
	root := t.TempDir()
	libDir := filepath.Join(root, "lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatalf("mkdir lib: %v", err)
	}
	db, err := store.Open(ctx, root, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	eng, err := armsync.NewEngine(armsync.EngineOptions{
		DB:         db,
		LibraryDir: libDir,
		DeviceName: "dev-a",
		Secrets:    synctest.NewMemSecretStore(),
		Backends:   testBackends(),
		HTTPClient: &http.Client{Transport: rt},
		PrepareHTTPContext: func(hctx context.Context) context.Context {
			return context.WithValue(hctx, reqMetaKey{}, true)
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	rem, err := eng.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindWebDAV,
		URL:     srv.URL + "/armari",
		Enabled: true,
		Options: armsync.RemoteOptions{Username: "alice"},
	}, "tok")
	if err != nil {
		t.Fatalf("AddRemote: %v", err)
	}

	// 1. Normal sync must release its lock via PrepareHTTP so the DELETE succeeds.
	if _, err := eng.Sync(ctx, rem.ID); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if got := rt.rejectedDeletes.Load(); got != 0 {
		t.Fatalf("release DELETE rejected for missing PrepareHTTP: rejected=%d", got)
	}
	if got := rt.permittedDeletes.Load(); got == 0 {
		t.Fatal("expected at least one prepared DELETE to release lock")
	}
	dav.Mu.Lock()
	for k := range dav.Files {
		if strings.Contains(k, "/locks/") || strings.HasPrefix(k, "locks/") {
			dav.Mu.Unlock()
			t.Fatalf("stale lock file remained on server after Sync: %s", k)
		}
	}
	dav.Mu.Unlock()

	// 2. Abort during lock acquisition (after_create_lock hook) must clean up via deleteOnAbort with PrepareHTTP.
	beforePermitted := rt.permittedDeletes.Load()
	eng.SetWebDAVSyncPhaseHookForTest(func(phase string) error {
		if phase == "after_sync_lock_before_relist" {
			return errors.New("abort after lock create")
		}
		return nil
	})
	if _, err := eng.Sync(ctx, rem.ID); err == nil {
		t.Fatal("expected Sync to abort on after_sync_lock_before_relist hook")
	}
	eng.SetWebDAVSyncPhaseHookForTest(nil)

	if got := rt.rejectedDeletes.Load(); got != 0 {
		t.Fatalf("deleteOnAbort DELETE rejected for missing PrepareHTTP: rejected=%d", got)
	}
	if got := rt.permittedDeletes.Load(); got <= beforePermitted {
		t.Fatalf("expected deleteOnAbort to send prepared DELETE (before=%d, after=%d)", beforePermitted, got)
	}
	dav.Mu.Lock()
	for k := range dav.Files {
		if strings.Contains(k, "/locks/") || strings.HasPrefix(k, "locks/") {
			dav.Mu.Unlock()
			t.Fatalf("stale lock file remained on server after deleteOnAbort: %s", k)
		}
	}
	dav.Mu.Unlock()

	// 3. When release DELETE fails, log the error rather than silently discarding it.
	var logBuf bytes.Buffer
	oldDefault := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(oldDefault)

	badClient := &webdavClient{
		baseURL:    srv.URL + "/armari",
		httpClient: &http.Client{Transport: &requirePreparedTransport{}}, // no prepareHTTP on handle -> error
	}
	h := &webdavLockHandle{
		client: badClient,
		path:   "locks/test-fail.json",
	}
	h.release()
	if !strings.Contains(logBuf.String(), "webdav lock release failed") {
		t.Fatalf("expected warning log when lock release fails, got %q", logBuf.String())
	}
}

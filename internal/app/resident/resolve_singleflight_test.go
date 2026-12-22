package resident

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

func newResolveSingleflightHost(t *testing.T) (*Host, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(""), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open default: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close default db: %v", err)
	}

	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })
	secStore, err := secret.Open(secret.OpenOptions{Backend: secret.BackendMemory})
	if err != nil {
		t.Fatalf("secret.Open: %v", err)
	}

	h, err := NewHost(ctx, dataDir, libDir, "1.0.0-test", HostOptions{
		CfgMgr:       cfgMgr,
		SecStore:     secStore,
		Headless:     true,
		StartRuntime: false,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	t.Cleanup(h.CloseAll)

	// Bind a second library after NewHost so it is NOT yet open in h.byID.
	second, err := InitLibrary(ctx, h.DeviceStore(), InitLibraryInput{
		Name:       "second",
		DataDir:    dataDir,
		AppVersion: "1.0.0-test",
	})
	if err != nil {
		t.Fatalf("InitLibrary second: %v", err)
	}
	return h, second.ID
}

func TestHostResolveSingleflightDoesNotBlockOtherLibrariesAndHonorsCtx(t *testing.T) {
	ctx := context.Background()
	h, secondID := newResolveSingleflightHost(t)

	var opens atomic.Int32
	openStarted := make(chan struct{})
	releaseOpen := make(chan struct{})
	h.testOpenHook = func(id string) {
		if id == secondID {
			if opens.Add(1) == 1 {
				close(openStarted)
			}
			<-releaseOpen
		}
	}

	// Start leader Resolve(secondID); wait until it is inside openLibraryAt.
	leaderRes := make(chan struct {
		lib *Library
		err error
	}, 1)
	go func() {
		lib, err := h.Resolve(ctx, secondID)
		leaderRes <- struct {
			lib *Library
			err error
		}{lib, err}
	}()

	select {
	case <-openStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second library open to start")
	}

	// 1. Already-open default library and ExternalStatus must NOT be blocked by
	// the slow open of secondID.
	doneOther := make(chan error, 1)
	go func() {
		if _, err := h.Resolve(ctx, ""); err != nil {
			doneOther <- err
			return
		}
		_ = h.ExternalStatus(ctx)
		doneOther <- nil
	}()
	select {
	case err := <-doneOther:
		if err != nil {
			t.Fatalf("Resolve(default) while second is opening failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(releaseOpen)
		t.Fatal("Resolve(default) / ExternalStatus stalled while another library was opening")
	}

	// 2. A waiter whose ctx expires must return promptly without waiting for
	// the in-flight open to finish.
	waitCtx, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
	defer cancel()
	_, waitErr := h.Resolve(waitCtx, secondID)
	if !errors.Is(waitErr, context.DeadlineExceeded) {
		close(releaseOpen)
		t.Fatalf("cancelled waiter err = %v, want context.DeadlineExceeded", waitErr)
	}

	// 3. Multiple live concurrent waiters join the same singleflight open.
	const waiters = 3
	waiterLibs := make([]*Library, waiters)
	waiterErrs := make([]error, waiters)
	var wg sync.WaitGroup
	for i := range waiters {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			waiterLibs[idx], waiterErrs[idx] = h.Resolve(ctx, secondID)
		}(i)
	}
	// Give waiters a brief moment to join h.opening[secondID].
	time.Sleep(30 * time.Millisecond)

	close(releaseOpen)
	wg.Wait()

	lead := <-leaderRes
	if lead.err != nil {
		t.Fatalf("leader Resolve(secondID): %v", lead.err)
	}
	if lead.lib == nil {
		t.Fatal("leader Resolve(secondID) returned nil library")
	}
	for i := range waiters {
		if waiterErrs[i] != nil {
			t.Fatalf("waiter %d Resolve(secondID): %v", i, waiterErrs[i])
		}
		if waiterLibs[i] != lead.lib {
			t.Fatalf("waiter %d got different *Library pointer than leader", i)
		}
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("openLibraryAt called %d times for concurrent Resolve, want 1", got)
	}
}

func TestHostResolveRechecksDeletingOnPublish(t *testing.T) {
	ctx := context.Background()
	h, secondID := newResolveSingleflightHost(t)

	openStarted := make(chan struct{})
	releaseOpen := make(chan struct{})
	h.testOpenHook = func(id string) {
		if id == secondID {
			close(openStarted)
			<-releaseOpen
		}
	}

	resolveDone := make(chan error, 1)
	go func() {
		_, err := h.Resolve(ctx, secondID)
		resolveDone <- err
	}()

	select {
	case <-openStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second library open to start")
	}

	deleteDone := make(chan error, 1)
	go func() {
		_, err := h.DeleteLibrary(ctx, secondID, ops.LibraryDeleteOptions{
			PurgeFiles: false,
		})
		deleteDone <- err
	}()

	// Wait until DeleteLibrary has marked secondID in h.deleting.
	deadline := time.Now().Add(5 * time.Second)
	for !h.isDeleting(secondID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !h.isDeleting(secondID) {
		close(releaseOpen)
		t.Fatal("DeleteLibrary did not mark secondID as deleting")
	}

	close(releaseOpen)

	if err := <-deleteDone; err != nil {
		t.Fatalf("DeleteLibrary: %v", err)
	}
	rerr := <-resolveDone
	coded, ok := errs.As(rerr)
	if !ok || coded.Code != errs.CodeConflict {
		t.Fatalf("Resolve(secondID) during delete = %v, want CodeConflict", rerr)
	}
	if lib, _, known := h.cachedLibraryState(secondID); known && lib != nil {
		t.Fatalf("deleted library was published into h.byID: %+v", lib)
	}
}

// TestHostResolveDoesNotReopenDeletedLibrary covers a delete that completes
// between the binding lookup of Resolve and its open.
func TestHostResolveDoesNotReopenDeletedLibrary(t *testing.T) {
	ctx := context.Background()
	h, secondID := newResolveSingleflightHost(t)
	second, err := h.LookupBinding(ctx, secondID)
	if err != nil {
		t.Fatal(err)
	}
	h.testOpenHook = func(string) {
		if err := h.DeviceStore().DeleteLibrary(ctx, secondID); err != nil {
			t.Error(err)
		}
		if err := os.RemoveAll(filepath.Dir(second.DBPath)); err != nil {
			t.Error(err)
		}
	}

	_, rerr := h.Resolve(ctx, secondID)
	if coded, ok := errs.As(rerr); !ok || coded.Code != errs.CodeNotFound {
		t.Fatalf("Resolve = %v, want CodeNotFound", rerr)
	}
	if _, err := os.Stat(second.DBPath); !os.IsNotExist(err) {
		t.Errorf("deleted library database was recreated: %v", err)
	}
	if lib, skipped, known := h.cachedLibraryState(secondID); known {
		t.Errorf("deleted library still listed: %v %v", lib, skipped)
	}
}

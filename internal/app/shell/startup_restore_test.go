package shell

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

// Issue 2: After backing up a database that has recent scheduler.state.* entries
// (next_due_ms in the future) and restoring it, starting the desktop runtime
// must immediately enqueue and run derived-data rebuild so chunks > 0 and
// full-text search hits within seconds (without waiting 5 minutes).
func TestIssue2RestoreWithFutureSchedulerStateRebuildsImmediately(t *testing.T) {
	t.Setenv("ARMARI_LIBRARY_DIR", "")
	t.Setenv("ARMARI_DATA_DIR", "")

	ctx := context.Background()
	srcData := t.TempDir()
	srcLib := filepath.Join(t.TempDir(), "src-lib")

	srcDB, err := store.Open(ctx, srcData, store.Options{})
	if err != nil {
		t.Fatalf("store.Open src: %v", err)
	}
	libStore, err := library.New(srcDB)
	if err != nil {
		t.Fatalf("library.New: %v", err)
	}
	p := model.Paper{
		Status:   model.StatusOK,
		Title:    "Issue2RestorePaperTitle",
		Abstract: "Issue2RestoreAbstractNeedle",
	}
	if err := libStore.CreatePaper(ctx, &p); err != nil {
		t.Fatalf("CreatePaper: %v", err)
	}
	if _, err := files.Import(ctx, srcDB, srcLib, files.ImportOptions{
		PaperID:    p.ID,
		Role:       files.RoleMain,
		LinkMode:   model.LinkManaged,
		SourcePath: filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf"),
	}); err != nil {
		t.Fatalf("files.Import: %v", err)
	}

	// Simulate an active desktop session that recently ran check_restore_rebuild
	// so scheduler.state.check_restore_rebuild has next_due_ms ~5 minutes in the future.
	nowMS := time.Now().UnixMilli()
	rawState, _ := json.Marshal(resident.SchedulerTaskState{
		LastRunMS: nowMS,
		NextDueMS: nowMS + int64((5*time.Minute)/time.Millisecond),
	})
	if _, err := srcDB.Writer().ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		resident.SchedulerStateKeyPrefix+"check_restore_rebuild", string(rawState),
	); err != nil {
		t.Fatalf("seed future scheduler state: %v", err)
	}

	bakDir := filepath.Join(t.TempDir(), "bak")
	m, err := srcDB.Backup(ctx, store.BackupOptions{
		DestDir:    bakDir,
		LibraryDir: srcLib,
	})
	if err != nil || !m.Verification.OK {
		t.Fatalf("Backup: %+v, err=%v", m, err)
	}
	_ = srcDB.Close()

	restoredData := filepath.Join(t.TempDir(), "restored-data")
	restoredLib := filepath.Join(t.TempDir(), "restored-lib")
	if err := store.Restore(ctx, bakDir, restoredData, store.RestoreOptions{LibraryDir: restoredLib}); err != nil {
		t.Fatalf("store.Restore: %v", err)
	}

	t.Setenv("ARMARI_DATA_DIR", restoredData)
	t.Setenv("ARMARI_LIBRARY_DIR", restoredLib)

	rt := NewDesktopRuntime()
	rt.configPath = filepath.Join(t.TempDir(), "config.toml")
	rt.secrets = secret.NewStore(secret.NewMemoryBackend())
	if err := rt.Start(ctx, "0.1.0-test", false); err != nil {
		t.Fatalf("DesktopRuntime.Start: %v", err)
	}
	completeSetupForTest(t, rt)
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	}()

	c := rt.Container()
	if c == nil {
		t.Fatal("expected non-nil Container")
	}

	// 1. Immediate startup rebuild (not waiting 5m): Scheduler.Start runs
	// check_restore_rebuild synchronously, so restore.needs_rebuild is already
	// cleared and rebuild_index is already enqueued before Start returns.
	if needs, err := c.DB.NeedsRebuild(ctx); err != nil || needs {
		t.Fatalf("expected restore.needs_rebuild cleared immediately at Start, got needs=%v err=%v", needs, err)
	}
	rebuildJobs, err := c.Sched.ListJobs(ctx, sched.ListFilter{Kinds: []string{model.JobRebuildIndex}, Limit: 5})
	if err != nil || len(rebuildJobs) == 0 {
		t.Fatalf("expected rebuild_index job enqueued synchronously at Start, got jobs=%+v err=%v", rebuildJobs, err)
	}

	// Wait for the enqueued rebuild_index job to index the abstract chunk and hit FTS
	// (generous headroom for CPU load; still far below the 5m next_due_ms).
	immediateDeadline := time.Now().Add(15 * time.Second)
	immediateOK := false
	for time.Now().Before(immediateDeadline) {
		var chunks int
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks`).Scan(&chunks)
		if chunks > 0 {
			absHits, aErr := c.SearcherInstance().SearchPassages(ctx, search.PassageSearchRequest{
				Query: "Issue2RestoreAbstractNeedle",
				Limit: 10,
			})
			if aErr == nil && len(absHits.Hits) > 0 {
				immediateOK = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !immediateOK {
		var chunks int
		_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks`).Scan(&chunks)
		needs, _ := c.DB.NeedsRebuild(ctx)
		jobs, _ := c.Sched.ListJobs(ctx, sched.ListFilter{Limit: 20})
		t.Fatalf("restored container did not run immediate rebuild within 15s: chunks=%d needs_rebuild=%v jobs=%+v", chunks, needs, jobs)
	}

	// 2. Derived PDF parse + chunk pipeline completes and makes body text searchable
	// (generous headroom for PDFium WASM compilation under -race).
	pdfDeadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(pdfDeadline) {
		bodyHits, bErr := c.SearcherInstance().SearchPassages(ctx, search.PassageSearchRequest{
			Query: "Page two body text",
			Limit: 10,
		})
		if bErr == nil && len(bodyHits.Hits) > 0 {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}

	var chunks int
	_ = c.DB.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks`).Scan(&chunks)
	needs, _ := c.DB.NeedsRebuild(ctx)
	jobs, _ := c.Sched.ListJobs(ctx, sched.ListFilter{Limit: 20})
	t.Fatalf("restored container did not rebuild promptly: chunks=%d needs_rebuild=%v jobs=%+v", chunks, needs, jobs)
}

type blockingKeychainClient struct {
	unblock chan struct{}
}

func (b *blockingKeychainClient) Get(string) ([]byte, error) {
	<-b.unblock
	return nil, errors.New("keychain blocked")
}

func (b *blockingKeychainClient) Set(string, []byte) error {
	return nil
}

func (b *blockingKeychainClient) Delete(string) error {
	return nil
}

// Issue 3 (startup side): DesktopRuntime.Start must never block on OS credential
// reads even when embedding and LLM are configured, and a timed-out on-demand
// keychain read must return secret.ErrLocked without hanging.
func TestIssue3DesktopStartupDoesNotBlockOnSecretStore(t *testing.T) {
	dataDir := t.TempDir()
	libDir := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ARMARI_DATA_DIR", dataDir)
	t.Setenv("ARMARI_LIBRARY_DIR", libDir)

	ctx := context.Background()
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	if _, err := cfgMgr.Apply(ctx, map[string]any{
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      "http://127.0.0.1:8080",
		"services.embedding.model":    "text-embedding-3-small",
		"services.llm.provider":       "openai-compatible",
		"services.llm.url":            "http://127.0.0.1:8081",
		"services.llm.model":          "gpt-4o-mini",
	}, cfgMgr.Snapshot().Revision); err != nil {
		_ = cfgMgr.Close()
		t.Fatalf("Apply services config: %v", err)
	}
	_ = cfgMgr.Close()

	unblock := make(chan struct{})
	kc := secret.NewKeychainBackend(secret.KeychainOptions{
		Client:      &blockingKeychainClient{unblock: unblock},
		ReadTimeout: 80 * time.Millisecond,
	})
	t.Cleanup(func() {
		close(unblock)
		kc.Wait()
	})

	rt := NewDesktopRuntime()
	rt.configPath = cfgPath
	rt.secrets = secret.NewStore(kc)

	startDone := make(chan error, 1)
	go func() {
		startDone <- rt.Start(ctx, "0.1.0-test", false)
	}()

	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("DesktopRuntime.Start failed: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("DesktopRuntime.Start blocked >15s on SecretStore")
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	})

	completeSetupForTest(t, rt)

	// On-demand secret read times out cleanly with secret.ErrLocked.
	c := rt.Container()
	if _, err := c.Secrets.Get(ctx, secret.SlotMCPHTTPToken); !errors.Is(err, secret.ErrLocked) {
		t.Fatalf("Secrets.Get err = %v, want secret.ErrLocked", err)
	}
}

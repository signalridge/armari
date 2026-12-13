package shell

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/store"
)

// I1: After a real store.Backup + store.Restore, default scheduler must detect
// store.SettingNeedsRebuild, atomically consume it via ConsumeRebuildFlag,
// enqueue JobRebuildIndex once (not twice on restart), and leave papers searchable.
func TestI1RealRestoreTriggersDefaultSchedulerRebuildOnce(t *testing.T) {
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
		Title:    "UniqueRestoreSearchTitleXYZ",
		Abstract: "UniqueRestoreAbstractTokenABC",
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

	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    restoredData,
		LibraryDir: restoredLib,
	})
	if err != nil {
		t.Fatalf("Open restored: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	needsDB, err := c.DB.NeedsRebuild(ctx)
	if err != nil || !needsDB {
		t.Fatalf("expected DB.NeedsRebuild() == true, got %v, err=%v", needsDB, err)
	}
	if !resident.IsRestoreRebuildPending(ctx, c) {
		t.Fatal("expected app.IsRestoreRebuildPending == true immediately after store.Restore")
	}

	sched1, err := resident.NewScheduler(c.DB, c.Sched, resident.WithScanInterval(50*time.Millisecond))
	if err != nil {
		t.Fatalf("NewScheduler #1: %v", err)
	}
	if err := resident.RegisterDefaultTasks(sched1, c); err != nil {
		t.Fatalf("RegisterDefaultTasks #1: %v", err)
	}
	if err := sched1.Start(ctx); err != nil {
		t.Fatalf("sched1.Start: %v", err)
	}
	stopCtx1, cancel1 := context.WithTimeout(context.Background(), 2*time.Second)
	_ = sched1.Stop(stopCtx1)
	cancel1()

	jobs, err := c.Sched.ListJobs(ctx, sched.ListFilter{Kinds: []string{model.JobRebuildIndex}, Limit: 20})
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("expected 1 rebuild_index job after first startup, got %d", len(jobs))
	}
	needsAfter, err := c.DB.NeedsRebuild(ctx)
	if err != nil || needsAfter {
		t.Fatalf("expected DB.NeedsRebuild() == false after ConsumeRebuildFlag, got %v, err=%v", needsAfter, err)
	}
	if resident.IsRestoreRebuildPending(ctx, c) {
		t.Fatal("expected app.IsRestoreRebuildPending == false after ConsumeRebuildFlag")
	}

	// Second startup must NOT enqueue another rebuild_index job.
	sched2, err := resident.NewScheduler(c.DB, c.Sched, resident.WithScanInterval(50*time.Millisecond))
	if err != nil {
		t.Fatalf("NewScheduler #2: %v", err)
	}
	if err := resident.RegisterDefaultTasks(sched2, c); err != nil {
		t.Fatalf("RegisterDefaultTasks #2: %v", err)
	}
	if err := sched2.Start(ctx); err != nil {
		t.Fatalf("sched2.Start: %v", err)
	}
	stopCtx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	_ = sched2.Stop(stopCtx2)
	cancel2()

	jobs2, err := c.Sched.ListJobs(ctx, sched.ListFilter{Kinds: []string{model.JobRebuildIndex}, Limit: 20})
	if err != nil {
		t.Fatalf("ListJobs #2: %v", err)
	}
	if len(jobs2) != 1 {
		t.Fatalf("expected still 1 rebuild_index job after second startup, got %d", len(jobs2))
	}

	// Start Sched and verify the restored paper becomes searchable by title & PDF body!
	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.Sched.Stop(stopCtx)
	}()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		hits, sErr := c.SearcherInstance().SearchPapers(ctx, search.PaperSearchRequest{
			Query: "UniqueRestoreSearchTitleXYZ",
			Limit: 10,
		})
		if sErr == nil && len(hits.Hits) == 1 {
			passages, pErr := c.SearcherInstance().SearchPassages(ctx, search.PassageSearchRequest{
				Query: "UniqueRestoreAbstractTokenABC",
				Limit: 10,
			})
			if pErr == nil && len(passages.Hits) > 0 {
				return
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatal("restored paper and abstract passage did not become searchable after rebuild")
}

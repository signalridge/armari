package resident_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

func TestSchedulerWallClockCatchUpBackupAndRestoreRebuild(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	s, err := sched.Open(ctx, sched.Config{
		Writer: db.Writer(),
		Reader: db.Reader(),
		WithTx: db.WithTx,
	})
	if err != nil {
		t.Fatalf("sched.Open: %v", err)
	}
	defer func() { _ = s.Stop(context.Background()) }()
	if err := sched.Register(s, river.WorkFunc(func(context.Context, *river.Job[pipeline.CheckFilesJobArgs]) error { return nil })); err != nil {
		t.Fatalf("Register check_files: %v", err)
	}
	if err := sched.Register(s, river.WorkFunc(func(context.Context, *river.Job[pipeline.TrashPurgeJobArgs]) error { return nil })); err != nil {
		t.Fatalf("Register trash_purge: %v", err)
	}
	if err := sched.Register(s, river.WorkFunc(func(context.Context, *river.Job[pipeline.RebuildIndexJobArgs]) error { return nil })); err != nil {
		t.Fatalf("Register rebuild_index: %v", err)
	}

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	// Pre-seed an overdue state from 2 hours ago (simulating laptop sleep or closed app).
	staleTime := now.Add(-2 * time.Hour).UnixMilli()
	staleJSON, err := json.Marshal(resident.SchedulerTaskState{
		LastRunMS: staleTime,
		NextDueMS: staleTime + int64((15*time.Minute)/time.Millisecond),
	})
	if err != nil {
		t.Fatalf("marshal scheduler state: %v", err)
	}
	if _, err := db.Writer().ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		resident.SchedulerStateKeyPrefix+"check_files", string(staleJSON),
	); err != nil {
		t.Fatalf("seed scheduler state: %v", err)
	}

	// Seed post-restore rebuild flag in the canonical store format.
	if _, err := db.Writer().ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES (?, '1') ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		store.SettingNeedsRebuild,
	); err != nil {
		t.Fatalf("seed restore rebuild flag: %v", err)
	}

	var backupMu sync.Mutex
	backupActive := true

	scheduler, err := resident.NewScheduler(
		db,
		s,
		resident.WithScanInterval(25*time.Millisecond),
		resident.WithSchedulerClock(nowFn),
	)
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}

	if err := scheduler.Register(resident.ScheduledTask{
		Name:     "check_files",
		Interval: 15 * time.Minute,
		Jitter:   5 * time.Second,
		JobKind:  model.JobCheckFiles,
	}); err != nil {
		t.Fatalf("register check_files: %v", err)
	}
	if err := scheduler.Register(resident.ScheduledTask{
		Name:     "trash_purge",
		Interval: 1 * time.Hour,
		Jitter:   0,
		JobKind:  model.JobTrashPurge,
		CanRun: func(context.Context) bool {
			backupMu.Lock()
			defer backupMu.Unlock()
			return !backupActive
		},
	}); err != nil {
		t.Fatalf("register trash_purge: %v", err)
	}
	if err := scheduler.Register(resident.ScheduledTask{
		Name:     "check_restore_rebuild",
		Interval: 5 * time.Minute,
		Action: func(ctx context.Context) error {
			if needs, err := db.NeedsRebuild(ctx); err == nil && needs {
				args := pipeline.RebuildIndexJobArgs{RebuildAllDerived: true, RunTag: "restore-rebuild"}
				_, err := sched.Enqueue(ctx, s, args, sched.JobMeta{
					DocKey:    args.GetDocKey(),
					DedupeKey: sched.DedupeKey(pipeline.KindRebuildIndex, "restore-rebuild"),
				}, (*river.InsertOpts)(nil))
				return err
			}
			return nil
		},
	}); err != nil {
		t.Fatalf("register check_restore_rebuild: %v", err)
	}

	if err := scheduler.Start(ctx); err != nil {
		t.Fatalf("scheduler.Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = scheduler.Stop(stopCtx)
	}()

	// Startup catch-up should have enqueued check_files ONCE and rebuild_index ONCE,
	// while trash_purge is paused because backupActive is true.
	jobs, err := s.ListJobs(ctx, sched.ListFilter{Limit: 20})
	if err != nil {
		t.Fatalf("s.ListJobs: %v", err)
	}
	counts := map[string]int{}
	for _, j := range jobs {
		counts[j.Kind]++
	}
	if counts[model.JobCheckFiles] != 1 {
		t.Fatalf("expected 1 check_files catch-up job, got %d", counts[model.JobCheckFiles])
	}
	if counts[model.JobRebuildIndex] != 1 {
		t.Fatalf("expected 1 rebuild_index job, got %d", counts[model.JobRebuildIndex])
	}
	if counts[model.JobTrashPurge] != 0 {
		t.Fatalf("expected 0 trash_purge jobs while backup is active, got %d", counts[model.JobTrashPurge])
	}

	// Second pass within interval must NOT re-enqueue check_files.
	if err := scheduler.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	jobs, _ = s.ListJobs(ctx, sched.ListFilter{Kinds: []string{model.JobCheckFiles}})
	if len(jobs) != 1 {
		t.Fatalf("expected catch-up to run only once, got %d check_files jobs", len(jobs))
	}

	// End backup and simulate wall-clock jump (sleep for 20 minutes).
	backupMu.Lock()
	backupActive = false
	backupMu.Unlock()
	advance(20 * time.Minute)

	if err := scheduler.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce after sleep: %v", err)
	}
	jobs, _ = s.ListJobs(ctx, sched.ListFilter{Limit: 20})
	counts = map[string]int{}
	for _, j := range jobs {
		counts[j.Kind]++
	}
	if counts[model.JobCheckFiles] != 2 {
		t.Fatalf("expected check_files to run again after 20m wall-clock jump, got %d", counts[model.JobCheckFiles])
	}
	if counts[model.JobTrashPurge] != 1 {
		t.Fatalf("expected trash_purge to run once backup ended, got %d", counts[model.JobTrashPurge])
	}
}

func TestSchedulerSkipsProbeServicesOnStartup(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	s, err := sched.Open(ctx, sched.Config{
		Writer: db.Writer(),
		Reader: db.Reader(),
		WithTx: db.WithTx,
	})
	if err != nil {
		t.Fatalf("sched.Open: %v", err)
	}
	defer func() { _ = s.Stop(context.Background()) }()
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	scheduler, err := resident.NewScheduler(db, s, resident.WithSchedulerClock(func() time.Time { return now }), resident.WithScanInterval(time.Hour))
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}

	var ran atomic.Int32
	if err := scheduler.Register(resident.ScheduledTask{
		Name:          "probe_services",
		Interval:      5 * time.Minute,
		SkipOnStartup: true,
		Action: func(context.Context) error {
			ran.Add(1)
			return nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	if err := scheduler.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = scheduler.Stop(context.Background()) }()

	if ran.Load() != 0 {
		t.Fatalf("SkipOnStartup task ran %d times during Start, want 0", ran.Load())
	}

	// Advancing the clock past the task interval triggers it on the next pass.
	now = now.Add(6 * time.Minute)
	if err := scheduler.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if ran.Load() != 1 {
		t.Fatalf("SkipOnStartup task ran %d times after RunOnce, want 1", ran.Load())
	}
}

func TestRegisterDefaultTasksPurgesExpiredIdempotencyReceipts(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgMgr, err := config.Open(config.Options{ConfigPath: filepath.Join(tmp, "config.toml")})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	defer func() { _ = cfgMgr.Close() }()
	secStore, err := secret.Open(secret.OpenOptions{Backend: secret.BackendMemory})
	if err != nil {
		t.Fatalf("secret.Open: %v", err)
	}
	devStore, err := device.Open(ctx, dataDir, device.Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	defer func() { _ = devStore.Close() }()

	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		Config:     cfgMgr,
		Secrets:    secStore,
		Device:     devStore,
	})
	if err != nil {
		t.Fatalf("wire.Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	nowMS := now.UnixMilli()
	receipts := op.NewSQLiteReceiptStore(c.DB)
	seedReceipt := func(reqID string, expiresAt int64) {
		t.Helper()
		err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
			return receipts.SaveTx(ctx, tx, op.Receipt{
				Key: op.ReceiptKey{
					LibraryID: c.LibraryID,
					OpName:    "paper.update",
					Principal: "local-owner",
					RequestID: reqID,
				},
				InputHash:  "hash-" + reqID,
				ResultJSON: []byte(`{"ok":true}`),
				CreatedAt:  nowMS - 1000,
				ExpiresAt:  expiresAt,
			})
		})
		if err != nil {
			t.Fatalf("SaveTx %s: %v", reqID, err)
		}
	}

	// Expired before now, expired right at now, expires in 2h, expires in 12h.
	seedReceipt("expired-old", nowMS-1000)
	seedReceipt("expired-boundary", nowMS)
	seedReceipt("active-2h", nowMS+int64((2*time.Hour)/time.Millisecond))
	seedReceipt("active-12h", nowMS+int64((12*time.Hour)/time.Millisecond))

	scheduler, err := resident.NewScheduler(
		c.DB,
		c.Sched,
		resident.WithSchedulerClock(nowFn),
		resident.WithScanInterval(time.Hour),
	)
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	if err := resident.RegisterDefaultTasks(scheduler, c); err != nil {
		t.Fatalf("RegisterDefaultTasks: %v", err)
	}
	if err := scheduler.Start(ctx); err != nil {
		t.Fatalf("scheduler.Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = scheduler.Stop(stopCtx)
	}()

	hasReceipt := func(reqID string) bool {
		t.Helper()
		var cnt int
		if err := c.DB.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM idempotency_receipts WHERE request_id = ?`, reqID,
		).Scan(&cnt); err != nil {
			t.Fatalf("query receipt %s: %v", reqID, err)
		}
		return cnt > 0
	}

	if hasReceipt("expired-old") || hasReceipt("expired-boundary") {
		t.Fatalf("expected expired receipts to be purged on startup maintenance pass")
	}
	if !hasReceipt("active-2h") || !hasReceipt("active-12h") {
		t.Fatalf("expected unexpired receipts to be preserved on startup maintenance pass")
	}

	// Advance past the 6h+jitter maintenance interval so active-2h expires too.
	advance(7 * time.Hour)
	if err := scheduler.RunOnce(ctx); err != nil {
		t.Fatalf("scheduler.RunOnce: %v", err)
	}
	if hasReceipt("active-2h") {
		t.Fatalf("expected active-2h receipt to be purged after expiry and maintenance run")
	}
	if !hasReceipt("active-12h") {
		t.Fatalf("expected active-12h receipt to remain preserved")
	}
}

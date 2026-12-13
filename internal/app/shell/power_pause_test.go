package shell_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/signalridge/armari/internal/app/shell"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/platform/sched"
)

// Repro #10 (power policy): Restoring AC power must NOT unpause queues that
// the user explicitly paused via Sched.PauseAll.
func TestRepro10_ACPowerDoesNotUndoUserPause(t *testing.T) {
	ctx := context.Background()
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		_ = c.Close(context.Background())
	}()

	if err := c.StartSched(ctx); err != nil {
		t.Fatalf("StartSched: %v", err)
	}

	var batteryPaused bool
	// Simulate battery kick-in, then user clicking PauseAll, then AC power restored.
	shell.ApplyBatteryPausePolicy(ctx, c, true, &batteryPaused)
	if !batteryPaused {
		t.Fatal("expected batteryPaused = true")
	}

	if err := c.Sched.PauseAllQueues(ctx); err != nil {
		t.Fatalf("PauseAllQueues: %v", err)
	}
	userPaused, err := c.Sched.IsUserPaused(ctx)
	if err != nil || !userPaused {
		t.Fatalf("expected c.Sched.IsUserPaused() = true after PauseAll (err=%v)", err)
	}

	// AC power returns: must NOT resume Sched's embed queue or clear user pause.
	shell.ApplyBatteryPausePolicy(ctx, c, false, &batteryPaused)

	var pausedAt sql.NullString
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT paused_at FROM river_queue WHERE name = ?`, sched.QueueEmbed).Scan(&pausedAt); err != nil {
		t.Fatalf("query river_queue: %v", err)
	}
	if !pausedAt.Valid {
		t.Fatalf("AC power refresh overrode user manual PauseAll and resumed %q queue", sched.QueueEmbed)
	}
	stPaused, err := c.Sched.Stats(ctx)
	if err != nil || !stPaused.Paused {
		t.Fatalf("scheduler Stats().Paused = %v (err=%v), want true", stPaused.Paused, err)
	}

	// Explicit ResumeAll clears user pause and resumes all queues.
	if err := c.Sched.ResumeAllQueues(ctx); err != nil {
		t.Fatalf("ResumeAllQueues: %v", err)
	}
	if err := c.DB.Reader().QueryRowContext(ctx, `SELECT paused_at FROM river_queue WHERE name = ?`, sched.QueueEmbed).Scan(&pausedAt); err != nil {
		t.Fatalf("query river_queue after resume: %v", err)
	}
	if pausedAt.Valid {
		t.Fatalf("expected %q queue resumed after explicit ResumeAll, still paused_at=%q", sched.QueueEmbed, pausedAt.String)
	}
}

// Repro C7: battery pause must not leave parse/embed queues stuck paused across restart on AC power,
// while user-initiated PauseAll remains persisted in settings across restart.
func TestBatteryPauseSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()

	// Session 1: battery kicks in (not user-paused), pausing QueueParse/QueueEmbed; app stops before AC returns.
	c1, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
	})
	if err != nil {
		t.Fatalf("Open c1: %v", err)
	}
	if err := c1.StartSched(ctx); err != nil {
		t.Fatalf("StartSched c1: %v", err)
	}
	var batteryPaused bool
	shell.ApplyBatteryPausePolicy(ctx, c1, true, &batteryPaused)
	st1, err := c1.Sched.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats c1: %v", err)
	}
	if st1.Paused {
		t.Fatalf("battery pause must NOT set Stats.Paused (user pause only)")
	}
	if err := c1.Close(context.Background()); err != nil {
		t.Fatalf("Close c1: %v", err)
	}

	// Session 2: app restarts on AC power; startup resumes queues because !IsUserPaused, then applies battery policy.
	c2, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
	})
	if err != nil {
		t.Fatalf("Open c2: %v", err)
	}
	defer func() {
		_ = c2.Close(context.Background())
	}()
	if err := c2.StartSched(ctx); err != nil {
		t.Fatalf("StartSched c2: %v", err)
	}
	var batteryPaused2 bool
	shell.ApplyBatteryPausePolicy(ctx, c2, false, &batteryPaused2)

	for _, q := range []string{sched.QueueParse, sched.QueueEmbed} {
		var pausedAt sql.NullString
		if err := c2.DB.Reader().QueryRowContext(ctx, `SELECT paused_at FROM river_queue WHERE name = ?`, q).Scan(&pausedAt); err != nil {
			t.Fatalf("query river_queue %q: %v", q, err)
		}
		if pausedAt.Valid {
			t.Fatalf("queue %q stayed paused across restart on AC power: paused_at=%q", q, pausedAt.String)
		}
	}
}

package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// StartDaemon starts the background resident daemon if it is not already
// running and returns its StatusReport (for `armari daemon start`).
func StartDaemon(ctx context.Context, rawOpts ClientOptions) (StatusReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	opts, err := rawOpts.withDefaults()
	if err != nil {
		return StatusReport{}, err
	}
	client, err := EnsureRunning(ctx, opts)
	if err != nil {
		return StatusReport{}, err
	}
	defer client.Close()
	return client.Status(ctx)
}

// StopDaemon asks the running resident daemon to drain and stop, waiting until
// that identified instance relinquishes ownership (for `armari daemon stop`).
// Missing daemons return nil; cancellation and indeterminate errors are preserved.
func StopDaemon(ctx context.Context, rawOpts ClientOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	opts, err := rawOpts.withDefaults()
	if err != nil {
		return err
	}
	client, info, _, err := discoverWithTimeout(ctx, opts.RuntimeDir, opts.HTTPTimeout)
	if err != nil {
		if errors.Is(err, ErrNotRunning) {
			return nil
		}
		return err
	}
	if serr := client.Shutdown(ctx); serr != nil {
		_ = client.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, _, _, derr := discoverWithTimeout(ctx, opts.RuntimeDir, opts.HTTPTimeout); errors.Is(derr, ErrNotRunning) {
			return nil
		}
		return fmt.Errorf("stop daemon: %w", serr)
	}
	_ = client.Close()

	deadline := time.Now().Add(opts.StartTimeout)
	for time.Now().Before(deadline) {
		c, cur, _, derr := discoverWithTimeout(ctx, opts.RuntimeDir, opts.HTTPTimeout)
		if derr == nil {
			_ = c.Close()
			// If a standby daemon with a new InstanceID took over, the original
			// instance has stopped cleanly.
			if cur.InstanceID != info.InstanceID {
				return nil
			}
		} else if errors.Is(derr, ErrNotRunning) {
			if !processAlive(info.PID) {
				return nil
			}
			if _, rerr := ReadRuntime(opts.RuntimeDir); errors.Is(rerr, os.ErrNotExist) {
				return nil
			}
		} else if ctx.Err() != nil {
			return ctx.Err()
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
	return fmt.Errorf("timed out waiting for daemon pid %d to stop", info.PID)
}

// RestartDaemon stops any currently running daemon and starts a fresh instance
// (for `armari daemon restart`).
func RestartDaemon(ctx context.Context, rawOpts ClientOptions) (StatusReport, error) {
	if err := StopDaemon(ctx, rawOpts); err != nil {
		return StatusReport{}, err
	}
	return StartDaemon(ctx, rawOpts)
}

// DaemonStatus combines runtime discovery info and /healthz + /readyz probes.
// When no daemon is running it returns StatusReport{Running: false} with nil
// error so `armari daemon status --json` can exit 0 (M-I-24). Cancellation and
// indeterminate read/probe errors are returned to the caller.
func DaemonStatus(ctx context.Context, rawOpts ClientOptions) (StatusReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	opts, err := rawOpts.withDefaults()
	if err != nil {
		return StatusReport{}, err
	}
	report := StatusReport{
		Running:     false,
		RuntimeFile: RuntimePath(opts.RuntimeDir),
		LogFile:     opts.LogPath,
	}
	if opts.LogPath == "" {
		report.LogFile = filepath.Join(opts.RuntimeDir, "logs", "daemon.log")
	}

	client, info, health, err := discoverWithTimeout(ctx, opts.RuntimeDir, opts.HTTPTimeout)
	if err != nil {
		if errors.Is(err, ErrNotRunning) {
			return report, nil
		}
		return StatusReport{}, err
	}
	defer client.Close()

	st, serr := client.Status(ctx)
	if serr == nil {
		return st, nil
	}
	if ctx.Err() != nil {
		return StatusReport{}, ctx.Err()
	}
	if isLocalDialGone(serr) {
		return report, nil
	}

	_, rerr := client.Ready(ctx)
	report.Running = true
	report.Ready = rerr == nil
	report.Draining = health.Draining
	report.Role = health.Role
	report.PID = health.PID
	report.Version = health.Version
	report.InstanceID = health.InstanceID
	report.Started = health.Started
	report.Socket = info.Socket
	report.Busy = health.Busy
	return report, nil
}

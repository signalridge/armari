package daemon

import (
	"errors"
	"fmt"

	"github.com/signalridge/armari/internal/platform/errs"
)

var (
	// ErrUnavailable indicates that the daemon is unavailable or failed to auto-start
	// (maps to CLI exit code 6 via internal/platform/errs).
	ErrUnavailable = errs.New(errs.CodeUnavailable, "daemon unavailable")
	// ErrVersionMismatch indicates an incompatible daemon version.
	ErrVersionMismatch = errors.New("daemon version mismatch")
	// ErrAlreadyRunning indicates another daemon already holds the runtime socket.
	ErrAlreadyRunning = errors.New("daemon already running")
	// ErrNotRunning indicates no daemon is currently running.
	ErrNotRunning = errors.New("daemon not running")
)

func unavailableError(logPath, msg string, cause error) *errs.Error {
	if logPath != "" {
		msg = fmt.Sprintf("%s (log: %s)", msg, logPath)
	}
	e := errs.Wrap(errs.CodeUnavailable, msg, cause)
	if logPath != "" {
		e = e.WithDetail("logPath", logPath)
	}
	return e
}

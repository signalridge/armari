package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/errs"
)

// TestEnsureRunningRejectsMismatchedLibraryDir covers M-I-34: --library-dir
// cannot be applied to a running daemon, so a differing value is an error and a
// matching one is accepted.
func TestEnsureRunningRejectsMismatchedLibraryDir(t *testing.T) {
	dir := t.TempDir()
	attDir := filepath.Join(t.TempDir(), "files")
	otherDir := filepath.Join(t.TempDir(), "second-files")
	srv := startFakeInvokerServer(t, ServerOptions{
		RuntimeDir:          dir,
		Version:             "1.0.0",
		Role:                RoleServe,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		Invoker: InvokerFunc(func(context.Context, Caller, string, []byte) ([]byte, error) {
			return []byte(`{}`), nil
		}),
		ExternalStatus: func(context.Context) map[string]any {
			return map[string]any{"attachmentDirs": map[string]string{"": attDir, "default": attDir, "second": otherDir}}
		},
	})
	// Wait for the startup status snapshot.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c, err := srv.Client()
		if err == nil {
			rep, serr := c.Status(context.Background())
			_ = c.Close()
			if serr == nil && rep.External["attachmentDirs"] != nil {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	base := ClientOptions{RuntimeDir: dir, Version: "1.0.0", SpawnFunc: inProcessSpawn(t)}

	bad := base
	bad.LibraryDir = filepath.Join(t.TempDir(), "elsewhere")
	if _, err := EnsureRunning(context.Background(), bad); err == nil {
		t.Fatal("EnsureRunning accepted a --library-dir that differs from the running daemon")
	} else if e, ok := errs.As(err); !ok || e.Code != errs.CodeInvalidArgument {
		t.Fatalf("mismatch err = %v, want CodeInvalidArgument", err)
	}

	good := base
	good.LibraryDir = attDir
	c, err := EnsureRunning(context.Background(), good)
	if err != nil {
		t.Fatalf("matching --library-dir rejected: %v", err)
	}
	_ = c.Close()

	// The check targets the -L library, not any open library.
	wrongLib := base
	wrongLib.LibraryDir = attDir
	wrongLib.Library = "second"
	if _, err := EnsureRunning(context.Background(), wrongLib); err == nil {
		t.Fatal("--library-dir of the default library accepted for -L second")
	}
	rightLib := wrongLib
	rightLib.LibraryDir = otherDir
	c2, err := EnsureRunning(context.Background(), rightLib)
	if err != nil {
		t.Fatalf("second's own dir rejected: %v", err)
	}
	_ = c2.Close()

	none, err := EnsureRunning(context.Background(), base)
	if err != nil {
		t.Fatalf("no --library-dir rejected: %v", err)
	}
	_ = none.Close()
}

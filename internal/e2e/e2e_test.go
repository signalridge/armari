package e2e_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/procguard"
	"github.com/signalridge/armari/internal/platform/secret"
)

var (
	sharedBinaryOnce sync.Once
	sharedBinaryDir  string
	sharedBinaryPath string
	sharedBinaryErr  error
)

func TestMain(m *testing.M) {
	procguard.ExportParent()
	code := m.Run()
	if sharedBinaryDir != "" {
		_ = os.RemoveAll(sharedBinaryDir)
	}
	os.Exit(code)
}

func findRepoRootDir() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not locate go.mod from %s", dir)
		}
		dir = parent
	}
}

func buildTestBinary(t *testing.T) string {
	t.Helper()
	sharedBinaryOnce.Do(func() {
		root, err := findRepoRootDir()
		if err != nil {
			sharedBinaryErr = err
			return
		}
		tmpDir, err := os.MkdirTemp("", "armari-e2e-bin-*")
		if err != nil {
			sharedBinaryErr = fmt.Errorf("mktemp: %w", err)
			return
		}
		binName := "armari"
		if runtime.GOOS == "windows" {
			binName = "armari.exe"
		}
		binPath := filepath.Join(tmpDir, binName)
		cmd := exec.Command("go", "build", "-o", binPath, ".")
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			_ = os.RemoveAll(tmpDir)
			sharedBinaryErr = fmt.Errorf("build armari: %w\n%s", err, out)
			return
		}
		sharedBinaryDir = tmpDir
		sharedBinaryPath = binPath
	})
	if sharedBinaryErr != nil {
		t.Fatalf("e2e buildTestBinary: %v", sharedBinaryErr)
	}
	return sharedBinaryPath
}

func reserveLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func waitDaemonReady(t *testing.T, rtDir string) {
	t.Helper()
	deadline := time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline) {
		if c, _, derr := daemon.Discover(context.Background(), rtDir); derr == nil {
			if _, rerr := c.Ready(context.Background()); rerr == nil {
				_ = c.Close()
				return
			}
			_ = c.Close()
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("daemon in %s did not become ready in time", rtDir)
}

func openTestLibraryRouter(t *testing.T, ctx context.Context, dataDir, libDir string, headless bool) *resident.Host {
	t.Helper()
	cfgMgr, err := config.Open(config.Options{ConfigPath: filepath.Join(t.TempDir(), "config.toml")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })
	secStore, err := secret.Open(secret.OpenOptions{Backend: secret.BackendMemory})
	if err != nil {
		t.Fatal(err)
	}
	libRouter, err := resident.NewHost(ctx, dataDir, libDir, "1.0.0", resident.HostOptions{
		CfgMgr:   cfgMgr,
		SecStore: secStore,
		Headless: headless,
	})
	if err != nil {
		t.Fatal(err)
	}
	return libRouter
}

type e2eRoundTripFunc func(*http.Request) (*http.Response, error)

func (f e2eRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

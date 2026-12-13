package daemon

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

const (
	// RuntimeFileName is the discovery file written atomically by the running daemon.
	RuntimeFileName = "daemon.json"
	// SocketFileName is the default Unix domain socket name inside RuntimeDir.
	SocketFileName = "daemon.sock"
)

// Role identifies how the resident daemon was started.
type Role string

const (
	// RoleDesktop indicates the daemon is embedded in the desktop application.
	RoleDesktop Role = "desktop"
	// RoleServe indicates the daemon is running headlessly via `armari serve`.
	RoleServe Role = "serve"
	// RoleAuto indicates a windowless daemon auto-started by a thin client.
	RoleAuto Role = "auto"
)

// RuntimeInfo is the "here I am" discovery record written atomically to daemon.json.
type RuntimeInfo struct {
	PID        int    `json:"pid"`
	Version    string `json:"version"`
	Role       Role   `json:"role"`
	InstanceID string `json:"instanceId"`
	Socket     string `json:"socket"`
	Started    string `json:"started"`
	Host       string `json:"host,omitempty"`
}

var currentHost = func() string {
	h, _ := os.Hostname()
	return h
}()

// RuntimePath returns the path to daemon.json inside dir.
func RuntimePath(dir string) string {
	return filepath.Join(dir, RuntimeFileName)
}

// ReadRuntime reads and validates daemon.json from dir. Missing files return a
// wrapped os.ErrNotExist; unreadable or malformed files return the underlying error.
func ReadRuntime(dir string) (RuntimeInfo, error) {
	p := RuntimePath(dir)
	b, err := os.ReadFile(p)
	if err != nil {
		return RuntimeInfo{}, fmt.Errorf("read runtime file %s: %w", p, err)
	}
	var info RuntimeInfo
	if err := json.Unmarshal(b, &info); err != nil {
		return RuntimeInfo{}, fmt.Errorf("parse runtime file %s: %w", p, err)
	}
	if info.PID <= 0 || info.Socket == "" {
		return RuntimeInfo{}, fmt.Errorf("invalid runtime file %s: missing pid or socket", p)
	}
	return info, nil
}

func writeRuntimeAtomic(dir string, info RuntimeInfo) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create runtime dir: %w", err)
	}
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return fmt.Errorf("encode runtime info: %w", err)
	}
	b = append(b, '\n')

	target := RuntimePath(dir)
	f, err := os.CreateTemp(dir, RuntimeFileName+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp runtime file: %w", err)
	}
	tmp := f.Name()
	_, werr := f.Write(b)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmp)
		if werr != nil {
			return fmt.Errorf("write runtime file: %w", werr)
		}
		return fmt.Errorf("close runtime file: %w", cerr)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("chmod runtime file: %w", err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename runtime file: %w", err)
	}
	return nil
}

func (r RuntimeInfo) mine(instanceID string) bool {
	if r.PID != os.Getpid() || r.InstanceID != instanceID {
		return false
	}
	return r.Host == "" || currentHost == "" || r.Host == currentHost
}

func forgetRuntimeIfMine(dir, instanceID string) {
	if info, err := ReadRuntime(dir); err == nil && info.mine(instanceID) {
		if err := os.Remove(RuntimePath(dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return
		}
	}
}

func newRandomHex(bytesLen int) (string, error) {
	buf := make([]byte, bytesLen)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random id: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func shortDirHash(dir string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(dir)))
	return hex.EncodeToString(sum[:8])
}

func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

// CompareVersions compares two semantic version strings (accepting an optional
// missing leading 'v') using golang.org/x/mod/semver. If both parse as valid
// semver it returns (-1/0/1, true); otherwise it returns (0, false) so callers
// handle non-release build IDs explicitly.
func CompareVersions(a, b string) (int, bool) {
	na, okA := normalizeSemver(a)
	nb, okB := normalizeSemver(b)
	if !okA || !okB {
		return 0, false
	}
	return semver.Compare(na, nb), true
}

func normalizeSemver(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if !strings.HasPrefix(s, "v") {
		s = "v" + s
	}
	if !semver.IsValid(s) {
		return "", false
	}
	return s, true
}

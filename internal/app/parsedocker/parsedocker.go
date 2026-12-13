// Package parsedocker detects a local Docker installation and starts the
// bundled GROBID and docling-serve compose project (spec.md §8.5, P1). It
// only runs the docker CLI with an argument vector; there is no shell and no
// string interpolation. It does not import any transport package.
package parsedocker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/signalridge/armari/deploy"
)

// ProjectName is the compose project name, so `docker compose -p armari-parse
// down` stops exactly what this package started.
const ProjectName = "armari-parse"

// DockerState is the outcome of a detection or start request. The page localizes it.
type DockerState string

// Possible states.
const (
	// StateNotInstalled means no docker CLI was found.
	StateNotInstalled DockerState = "not_installed"
	// StateNotRunning means the docker CLI exists but the daemon does not answer.
	StateNotRunning DockerState = "not_running"
	// StateReady means the docker daemon answered `docker info`.
	StateReady DockerState = "ready"
	// StateStarted means `docker compose up -d` succeeded.
	StateStarted DockerState = "started"
	// StateFailed means `docker compose up -d` failed; Output has its tail.
	StateFailed DockerState = "failed"
)

// DockerResult describes a detection or start outcome.
type DockerResult struct {
	State DockerState `json:"state"`
	// Version is the docker server version when the daemon answered.
	Version string `json:"version,omitempty"`
	// ComposeFile is the file written for the start, when one was.
	ComposeFile string `json:"composeFile,omitempty"`
	// Output is the tail of the docker output after a failure.
	Output string `json:"output,omitempty"`
}

const maxOutput = 2048

// Docker runs the docker CLI. The zero value uses the usual install locations
// and timeouts.
type Docker struct {
	// ExtraDirs are searched after PATH. Nil means the platform defaults; an
	// empty non-nil slice means none (tests).
	ExtraDirs []string
	// InfoTimeout bounds `docker info`. Zero means 8 seconds.
	InfoTimeout time.Duration
	// UpTimeout bounds `docker compose up -d`, which may pull several GB of
	// images. Zero means 30 minutes.
	UpTimeout time.Duration
}

// DefaultExtraDirs lists where Docker Desktop and Homebrew put the CLI, which
// a GUI app launched from Finder often does not have on PATH.
func DefaultExtraDirs() []string {
	if runtime.GOOS == "windows" {
		return []string{`C:\Program Files\Docker\Docker\resources\bin`}
	}
	dirs := []string{"/usr/local/bin", "/opt/homebrew/bin", "/Applications/Docker.app/Contents/Resources/bin"}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".docker", "bin"))
	}
	return dirs
}

// find returns the docker CLI path, or "" when there is none.
func (d Docker) find() string {
	if p, err := exec.LookPath("docker"); err == nil {
		return p
	}
	dirs := d.ExtraDirs
	if dirs == nil {
		dirs = DefaultExtraDirs()
	}
	name := "docker"
	if runtime.GOOS == "windows" {
		name = "docker.exe"
	}
	for _, dir := range dirs {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// command builds an exec.Cmd whose PATH includes the docker binary's own
// directory, so helpers such as docker-credential-desktop resolve even when
// the app was not started from a terminal.
func command(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	env := os.Environ()
	sep := string(os.PathListSeparator)
	dir := filepath.Dir(bin)
	found := false
	for i, kv := range env {
		if strings.HasPrefix(strings.ToUpper(kv), "PATH=") {
			env[i] = kv[:5] + dir + sep + kv[5:]
			found = true
			break
		}
	}
	if !found {
		env = append(env, "PATH="+dir)
	}
	cmd.Env = env
	// Kill the whole process group on cancel and do not wait forever on pipes a surviving
	// grandchild (the compose plugin) still holds open.
	configureGroup(cmd)
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// Detect reports whether Docker is installed and its daemon answers.
func (d Docker) Detect(ctx context.Context) DockerResult {
	bin := d.find()
	if bin == "" {
		return DockerResult{State: StateNotInstalled}
	}
	return d.probe(ctx, bin)
}

func (d Docker) probe(ctx context.Context, bin string) DockerResult {
	timeout := d.InfoTimeout
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	ictx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var out bytes.Buffer
	cmd := command(ictx, bin, "info", "--format", "{{.ServerVersion}}")
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return DockerResult{State: StateNotRunning}
	}
	version := strings.TrimSpace(out.String())
	if version == "" || version == "<no value>" {
		// Some CLIs exit 0 without a server section while the daemon is down.
		return DockerResult{State: StateNotRunning}
	}
	return DockerResult{State: StateReady, Version: version}
}

// Start writes the embedded compose file into dir and runs
// `docker compose -f <file> -p armari-parse up -d`. Docker problems are
// reported as a DockerResult state; the error is only for local failures such as an
// unwritable dir.
func (d Docker) Start(ctx context.Context, dir string) (DockerResult, error) {
	bin := d.find()
	if bin == "" {
		return DockerResult{State: StateNotInstalled}, nil
	}
	if r := d.probe(ctx, bin); r.State != StateReady {
		return r, nil
	}
	file, err := writeCompose(dir)
	if err != nil {
		return DockerResult{}, err
	}
	timeout := d.UpTimeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	uctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var out bytes.Buffer
	cmd := command(uctx, bin, "compose", "-f", file, "-p", ProjectName, "up", "-d")
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		msg := tail(out.String())
		if msg == "" {
			msg = err.Error()
		}
		return DockerResult{State: StateFailed, ComposeFile: file, Output: msg}, nil
	}
	return DockerResult{State: StateStarted, ComposeFile: file}, nil
}

// writeCompose writes the embedded compose.yaml to dir/compose.yaml
// atomically and returns its path.
func writeCompose(dir string) (string, error) {
	if dir == "" {
		return "", errors.New("parsedocker: empty target directory")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("parsedocker: create %s: %w", dir, err)
	}
	final := filepath.Join(dir, "compose.yaml")
	tmp, err := os.CreateTemp(dir, "compose-*.yaml.tmp")
	if err != nil {
		return "", fmt.Errorf("parsedocker: write compose file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(deploy.ComposeYAML); err != nil {
		tmp.Close()
		return "", fmt.Errorf("parsedocker: write compose file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("parsedocker: write compose file: %w", err)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return "", fmt.Errorf("parsedocker: chmod compose file: %w", err)
	}
	if err := os.Rename(tmp.Name(), final); err != nil {
		return "", fmt.Errorf("parsedocker: install compose file: %w", err)
	}
	return final, nil
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxOutput {
		return s
	}
	return "…" + s[len(s)-maxOutput:]
}

package parsedocker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/deploy"
)

// fakeDocker installs a docker script on PATH that logs its argv and behaves
// according to mode: "ok", "down" (info fails) or "composefail".
func fakeDocker(t *testing.T, mode string) (logFile string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fake docker")
	}
	bin := t.TempDir()
	logFile = filepath.Join(t.TempDir(), "argv.log")
	script := `#!/bin/sh
echo "$@" >> "` + logFile + `"
case "$1" in
info)
  if [ "` + mode + `" = down ]; then echo "Cannot connect to the Docker daemon" >&2; exit 1; fi
  echo 27.4.0; exit 0;;
compose)
  if [ "` + mode + `" = hang ]; then /bin/sleep 30; exit 0; fi
  if [ "` + mode + `" = composefail ]; then echo "pull access denied for grobid" >&2; exit 1; fi
  echo started; exit 0;;
esac
exit 2
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	return logFile
}

func isolated() Docker { return Docker{ExtraDirs: []string{}} }

func TestDetectNotInstalled(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	r := isolated().Detect(context.Background())
	if r.State != StateNotInstalled {
		t.Fatalf("state = %q, want not_installed", r.State)
	}
}

func TestDetectFindsExtraDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip()
	}
	t.Setenv("PATH", t.TempDir())
	extra := t.TempDir()
	if err := os.WriteFile(filepath.Join(extra, "docker"), []byte("#!/bin/sh\necho 1.2.3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := Docker{ExtraDirs: []string{extra}}.Detect(context.Background())
	if r.State != StateReady || r.Version != "1.2.3" {
		t.Fatalf("got %+v, want ready 1.2.3", r)
	}
}

func TestDetectReadyAndNotRunning(t *testing.T) {
	fakeDocker(t, "ok")
	if r := isolated().Detect(context.Background()); r.State != StateReady || r.Version != "27.4.0" {
		t.Fatalf("got %+v", r)
	}
	fakeDocker(t, "down")
	if r := isolated().Detect(context.Background()); r.State != StateNotRunning {
		t.Fatalf("got %+v, want not_running", r)
	}
}

func TestStartWritesEmbeddedComposeAndRunsArgv(t *testing.T) {
	logFile := fakeDocker(t, "ok")
	dir := filepath.Join(t.TempDir(), "parse-services")
	r, err := isolated().Start(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != StateStarted {
		t.Fatalf("got %+v", r)
	}
	got, err := os.ReadFile(filepath.Join(dir, "compose.yaml"))
	if err != nil || string(got) != string(deploy.ComposeYAML) {
		t.Fatalf("compose file differs from the embedded deploy/compose.yaml (err=%v)", err)
	}
	log, _ := os.ReadFile(logFile)
	want := "compose -f " + filepath.Join(dir, "compose.yaml") + " -p armari-parse up -d"
	if !strings.Contains(string(log), want) {
		t.Fatalf("argv log %q lacks %q", log, want)
	}
}

func TestStartComposeFailureKeepsOutput(t *testing.T) {
	fakeDocker(t, "composefail")
	r, err := isolated().Start(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if r.State != StateFailed || !strings.Contains(r.Output, "pull access denied") {
		t.Fatalf("got %+v", r)
	}
}

func TestStartDaemonDownDoesNotWriteOrCompose(t *testing.T) {
	logFile := fakeDocker(t, "down")
	dir := filepath.Join(t.TempDir(), "p")
	r, err := isolated().Start(context.Background(), dir)
	if err != nil || r.State != StateNotRunning {
		t.Fatalf("got %+v, %v", r, err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("compose dir must not be created when the daemon is down")
	}
	if log, _ := os.ReadFile(logFile); strings.Contains(string(log), "compose") {
		t.Fatalf("compose must not run: %s", log)
	}
}

func TestStartNotInstalled(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	r, err := isolated().Start(context.Background(), t.TempDir())
	if err != nil || r.State != StateNotInstalled {
		t.Fatalf("got %+v, %v", r, err)
	}
}

func TestStartUnwritableDirIsAnError(t *testing.T) {
	fakeDocker(t, "ok")
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := isolated().Start(context.Background(), filepath.Join(f, "sub")); err == nil {
		t.Fatal("want an error when the target directory cannot be created")
	}
}

func TestStartTimeoutStopsHungCompose(t *testing.T) {
	fakeDocker(t, "hang")
	d := Docker{ExtraDirs: []string{}, UpTimeout: 300 * time.Millisecond}
	began := time.Now()
	r, err := d.Start(context.Background(), filepath.Join(t.TempDir(), "parse-services"))
	if err != nil {
		t.Fatal(err)
	}
	if r.State != StateFailed {
		t.Fatalf("state = %q, want failed", r.State)
	}
	if el := time.Since(began); el > 10*time.Second {
		t.Fatalf("Start took %v; the timeout did not stop the hung compose", el)
	}
}

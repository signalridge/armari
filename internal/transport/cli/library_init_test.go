package cli_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/transport/cli"
)

// A failed library binding (attachment directory already used by another
// library) must not leave the new database behind to block a retry.
func TestCLILibraryInitFailedBindingLeavesNoDatabase(t *testing.T) {
	data := t.TempDir()
	libA := filepath.Join(t.TempDir(), "a")
	libB := filepath.Join(t.TempDir(), "b")
	run := func(args ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), cli.Options{
			Registry:   op.NewRegistry(),
			Stdout:     &stdout,
			Stderr:     &stderr,
			IsTerminal: func(io.Writer) bool { return false },
		}, append(args, "--data", data, "--json"))
		return code, stdout.String() + stderr.String()
	}

	if code, out := run("library", "init", "--library-dir", libA); code != 0 {
		t.Fatalf("init default: code=%d out=%s", code, out)
	}
	code, out := run("library", "init", "-L", "second", "--library-dir", libA)
	if code == 0 {
		t.Fatalf("init with a shared attachment dir should fail, out=%s", out)
	}
	if !strings.Contains(out, "register library binding:") {
		t.Fatalf("error should carry the cause, got %s", out)
	}
	if _, err := os.Stat(filepath.Join(data, "libraries", "second")); !os.IsNotExist(err) {
		ents, _ := os.ReadDir(filepath.Join(data, "libraries", "second"))
		t.Fatalf("left behind %v (stat err=%v)", ents, err)
	}
	if code, out := run("library", "init", "-L", "second", "--library-dir", libB); code != 0 {
		t.Fatalf("retry with its own attachment dir: code=%d out=%s", code, out)
	}
}

// Without --library-dir or the env var, every library defaults to a directory
// next to its own database, so two libraries never share attachments.
func TestCLILibraryInitDefaultsToPerLibraryDirs(t *testing.T) {
	t.Setenv("ARMARI_LIBRARY_DIR", "")
	data := t.TempDir()
	run := func(args ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), cli.Options{
			Registry:   op.NewRegistry(),
			Stdout:     &stdout,
			Stderr:     &stderr,
			IsTerminal: func(io.Writer) bool { return false },
		}, append(args, "--data", data, "--json"))
		return code, stdout.String() + stderr.String()
	}
	if code, out := run("library", "init"); code != 0 {
		t.Fatalf("init default: code=%d out=%s", code, out)
	}
	if code, out := run("library", "init", "-L", "work"); code != 0 {
		t.Fatalf("init work: code=%d out=%s", code, out)
	}
	for _, d := range []string{filepath.Join(data, "library"), filepath.Join(data, "libraries", "work", "library")} {
		if st, err := os.Stat(d); err != nil || !st.IsDir() {
			t.Fatalf("expected attachment dir %s: %v", d, err)
		}
	}
}

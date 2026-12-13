package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/transport/cli"
)

// TestCLIDoctorConfigVersionStatus covers M-C-19 in `armari doctor`: a newer file is a
// warning (the app still runs, the file is never rewritten), an invalid file fails with
// the file untouched.
func TestCLIDoctorConfigVersionStatus(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARMARI_SECRET_STORE", "memory")
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(cfgBody string) (int, string, string) {
		cfgPath := filepath.Join(tmp, "config.toml")
		if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), cli.Options{Registry: reg, Stdout: &stdout, Stderr: &stderr, Version: "1.0.0"},
			[]string{"--data", dataDir, "--runtime-dir", filepath.Join(tmp, "rt"), "--config", cfgPath, "--library-dir", filepath.Join(tmp, "lib"), "doctor", "--json"})
		if got, _ := os.ReadFile(cfgPath); string(got) != cfgBody {
			t.Fatalf("doctor modified config.toml:\n%s", got)
		}
		if _, err := os.Stat(cfgPath + ".bak"); err == nil {
			t.Fatal("doctor created a backup")
		}
		return code, stdout.String(), stderr.String()
	}
	configCheck := func(out string) (status, msg string) {
		var rep struct {
			Checks []struct {
				Name    string `json:"name"`
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"checks"`
		}
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("doctor JSON: %v\n%s", err, out)
		}
		for _, c := range rep.Checks {
			if c.Name == "config" {
				return c.Status, c.Message
			}
		}
		t.Fatal("no config check")
		return "", ""
	}

	code, out, errOut := run("config_version = 99\n[ui]\ntheme = \"dark\"\n")
	if st, msg := configCheck(out); code != 0 || st != "warn" || !strings.Contains(msg, "99") {
		t.Fatalf("newer config: code=%d check = %s %q (err=%s)", code, st, msg, errOut)
	}
	code, out, errOut = run("config_version = 1\n[ui]\ntheme = \"neon\"\n")
	if code != 2 || out != "" || !strings.Contains(errOut, "untouched") {
		t.Fatalf("invalid config: code=%d out=%q err=%q", code, out, errOut)
	}
}

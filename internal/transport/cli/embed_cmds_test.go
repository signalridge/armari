package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"github.com/signalridge/armari/internal/transport/cli"
)

type roundTripErrFunc func(*http.Request) (*http.Response, error)

func (f roundTripErrFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestEmbedCLIProfilesStatusVerifyAndFailClosedFetch(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cfgPath := filepath.Join(dataDir, "config.toml")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}

	invoke := func(withCfg bool, args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		full := []string{"--data", dataDir}
		if withCfg {
			full = append(full, "--config", cfgPath)
		}
		full = append(full, args...)
		code := cli.Run(context.Background(), cli.Options{
			Registry: reg,
			Stdout:   &stdout,
			Stderr:   &stderr,
			Stdin:    strings.NewReader(""),
			Version:  "0.1.0-test",
		}, full)
		return code, stdout.String(), stderr.String()
	}

	// 1. profiles --json returns all 3 profiles with F-12 fast default.
	code, out, stderr := invoke(false, "--json", "embed", "profiles")
	if code != 0 {
		t.Fatalf("embed profiles failed (code=%d): stderr=%s", code, stderr)
	}
	var profResp struct {
		ActiveProvider string `json:"activeProvider"`
		ActiveProfile  string `json:"activeProfile"`
		RerankEnabled  bool   `json:"rerankEnabled"`
		RerankTopK     int    `json:"rerankTopK"`
		Profiles       []struct {
			Profile     string `json:"profile"`
			Model       string `json:"model"`
			Dimension   int    `json:"dimension"`
			LowPriority bool   `json:"lowPriority"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(out), &profResp); err != nil {
		t.Fatalf("decode profiles JSON: %v\nraw=%s", err, out)
	}
	if profResp.ActiveProvider != "builtin" || profResp.ActiveProfile != "fast" || profResp.RerankEnabled || profResp.RerankTopK != 10 {
		t.Fatalf("unexpected active embedding defaults: %+v", profResp)
	}
	if len(profResp.Profiles) != 3 {
		t.Fatalf("expected 3 builtin profiles, got %d", len(profResp.Profiles))
	}

	// 2. status --json lists catalog models cleanly before installation.
	code, out, stderr = invoke(false, "--json", "embed", "status")
	if code != 0 {
		t.Fatalf("embed status failed (code=%d): stderr=%s", code, stderr)
	}
	var statusResp struct {
		Models []struct {
			Model     string `json:"model"`
			Installed bool   `json:"installed"`
			Verified  bool   `json:"verified"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(out), &statusResp); err != nil {
		t.Fatalf("decode status JSON: %v", err)
	}
	if len(statusResp.Models) != 4 {
		t.Fatalf("expected 4 catalog models, got %d", len(statusResp.Models))
	}

	// 3. fetch fails closed with CodePolicyDenied (exit code 3) when no ModelDownloadClient is provided
	//    or when ModelDownloadClient returns ErrDownloadUnavailable.
	code, out, stderr = invoke(false, "embed", "fetch", "fast")
	if code != errs.CLIExitCode(errs.New(errs.CodePolicyDenied, "denied")) {
		t.Fatalf("expected exit code %d (CodePolicyDenied) without ModelDownloadClient, got %d (stderr=%s)",
			errs.CLIExitCode(errs.New(errs.CodePolicyDenied, "denied")), code, stderr)
	}
	if out != "" {
		t.Fatalf("M-I-33 violation: expected empty stdout on failed fetch, got %q", out)
	}

	// Simulate privacy transport error wrapped inside *url.Error by http.Client.Do:
	var stdoutBuf, stderrBuf bytes.Buffer
	offlineDeniedCode := cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Version:  "0.1.0-test",
		Stdin:    strings.NewReader(""),
		Stdout:   &stdoutBuf,
		Stderr:   &stderrBuf,
		ModelDownloadClient: func(ctx context.Context, _ *cli.GlobalFlags) (context.Context, *http.Client, error) {
			return ctx, &http.Client{
				Transport: roundTripErrFunc(func(_ *http.Request) (*http.Response, error) {
					return nil, modelstore.ErrDownloadUnavailable
				}),
			}, nil
		},
	}, []string{"--data", dataDir, "embed", "fetch", "fast"})
	if offlineDeniedCode != errs.CLIExitCode(errs.New(errs.CodePolicyDenied, "offline")) {
		t.Fatalf("expected offline fetch exit code 3 (CodePolicyDenied), got %d (stderr=%s)", offlineDeniedCode, stderrBuf.String())
	}

	// 4. M-I-33: verify --json on missing/corrupt model must fail non-zero with EMPTY stdout and JSON error on stderr.
	code, out, stderr = invoke(false, "--json", "embed", "verify", "fast")
	if code == 0 {
		t.Fatalf("expected embed verify to return non-zero when model not installed")
	}
	if out != "" {
		t.Fatalf("M-I-33 violation: failed `armari --json embed verify` wrote to stdout (%q)", out)
	}
	if !strings.Contains(stderr, `"reports"`) {
		t.Fatalf("expected structured error details on stderr for --json embed verify, got %s", stderr)
	}

	// 5. doctor reports structured "embedding" check in JSON details even when databases fail/warn,
	//    and reports integrity failure if corrupt model.toml is on disk.
	if err := os.WriteFile(cfgPath, []byte("config_version = 1\n[services.embedding]\nprovider = \"builtin\"\nprofile = \"fast\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	corruptRecPath := modelstore.PreparedModelRecordPath(modelstore.VaultRootFromDataDir(dataDir), modelstore.KindEmbedding, modelstore.DefaultFastModel)
	if err := os.MkdirAll(filepath.Dir(corruptRecPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptRecPath, []byte("corrupt = [[["), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, stderr = invoke(true, "--json", "doctor")
	if code == 0 {
		t.Fatalf("expected doctor to fail on corrupt model.toml")
	}
	if out != "" {
		t.Fatalf("M-I-33 violation: failed `doctor --json` wrote to stdout: %q", out)
	}
	var docErr struct {
		Error struct {
			Details struct {
				Checks []struct {
					Name   string `json:"name"`
					Status string `json:"status"`
				} `json:"checks"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(stderr), &docErr); err != nil {
		t.Fatalf("decode doctor stderr error JSON: %v\nstderr=%s", err, stderr)
	}
	var foundFailEmbed bool
	for _, ch := range docErr.Error.Details.Checks {
		if ch.Name == "embedding" && ch.Status == "fail" {
			foundFailEmbed = true
		}
	}
	if !foundFailEmbed {
		t.Fatalf("expected doctor embedding check status=fail on corrupt model.toml, got checks=%+v", docErr.Error.Details.Checks)
	}
}

func TestEmbedFetchHelpHasNoInternalSpecRef(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Version:  "0.1.0-test",
	}, []string{"embed", "fetch", "--help"})
	if code != 0 {
		t.Fatalf("embed fetch --help exited %d: stderr=%s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "§") {
		t.Fatalf("user-facing help leaked internal section reference: %s", stdout.String())
	}
}

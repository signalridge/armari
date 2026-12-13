package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/cli"
)

func TestCLIConfigListGetSetUnset(t *testing.T) {
	ctx := context.Background()
	seeded := testkit.VisibilityFixture(t)
	bus := event.NewBus(event.Options{})
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	cfgMgr, err := config.Open(config.Options{
		ConfigPath: cfgPath,
		EventBus:   bus,
		MCPToolDefaults: map[string]bool{
			"get_paper":    true,
			"create_paper": false,
		},
	})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	reg := op.NewRegistry()
	if err := ops.RegisterSettings(reg, ops.SettingDeps{
		Config: cfgMgr,
		DB:     seeded.DB,
		Bus:    bus,
	}); err != nil {
		t.Fatalf("RegisterSettings: %v", err)
	}

	exec := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(ctx, cli.Options{
			Registry: reg,
			Stdout:   &stdout,
			Stderr:   &stderr,
			Invoker: cli.InvokerFunc(func(c context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
				res, err := reg.Invoke(c, caller, name, raw)
				if err != nil {
					return nil, err
				}
				return res.JSON, nil
			}),
		}, args)
		return code, stdout.String(), stderr.String()
	}

	// 1. config list --section ui
	code, out, errOut := exec("config", "list", "--section", "ui", "--json")
	if code != 0 {
		t.Fatalf("config list exited %d: %s", code, errOut)
	}
	var listOut ops.SettingListOut
	if err := json.Unmarshal([]byte(out), &listOut); err != nil || len(listOut.Items) == 0 {
		t.Fatalf("config list JSON invalid: %s (%v)", out, err)
	}

	// 2. config set multiple keys (int + bool + string) via key=val and verify per-key outcome.
	code, out, errOut = exec("config", "set", "ui.theme=dark", "logging.max_files=16", "mcp.http_enabled=true", "--json")
	if code != 0 {
		t.Fatalf("config set exited %d: %s", code, errOut)
	}
	var applyOut ops.SettingApplyOut
	if err := json.Unmarshal([]byte(out), &applyOut); err != nil {
		t.Fatalf("unmarshal SettingApplyOut: %v\n%s", err, out)
	}
	if !applyOut.Results["ui.theme"].Applied || applyOut.Results["ui.theme"].Reload != config.ReloadLive {
		t.Fatalf("unexpected ui.theme outcome: %+v", applyOut.Results["ui.theme"])
	}
	if !applyOut.Results["mcp.http_enabled"].Applied || applyOut.Results["mcp.http_enabled"].Reload != config.ReloadRestart || !applyOut.RestartRequired {
		t.Fatalf("expected restartRequired=true and ReloadRestart for mcp.http_enabled, got %+v", applyOut)
	}

	// 3. config get <key> reflects updated value.
	code, out, errOut = exec("config", "get", "logging.max_files", "--json")
	if code != 0 {
		t.Fatalf("config get exited %d: %s", code, errOut)
	}
	var getOut ops.SettingGetOut
	if err := json.Unmarshal([]byte(out), &getOut); err != nil || getOut.Value != float64(16) {
		t.Fatalf("config get logging.max_files got %s (%v)", out, err)
	}

	// 4. config set unknown key suggests nearest key and exits 2 (invalidArgument).
	code, out, errOut = exec("config", "set", "ui.them", "light")
	if code != 2 || out != "" || !strings.Contains(errOut, "ui.theme") {
		t.Fatalf("expected exit 2 with nearest key ui.theme suggestion, got code=%d out=%q err=%q", code, out, errOut)
	}

	// 5. config set with stale --expected-revision returns exit 5 (revisionConflict).
	code, out, errOut = exec("config", "set", "ui.theme", "light", "--expected-revision", "deadbeef")
	if code != 5 || out != "" || !strings.Contains(errOut, "revisionConflict") {
		t.Fatalf("expected exit 5 revisionConflict, got code=%d out=%q err=%q", code, out, errOut)
	}

	// 6. config unset removes key from config.toml and reverts effective value to default.
	code, out, errOut = exec("config", "unset", "ui.theme", "logging.max_files", "--json")
	if code != 0 {
		t.Fatalf("config unset exited %d: %s", code, errOut)
	}
	var unsetOut ops.SettingApplyOut
	if err := json.Unmarshal([]byte(out), &unsetOut); err != nil || !unsetOut.Results["ui.theme"].Applied {
		t.Fatalf("config unset outcome invalid: %s (%v)", out, err)
	}
	rawTOML, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	if strings.Contains(string(rawTOML), "theme") || strings.Contains(string(rawTOML), "max_files") {
		t.Fatalf("expected unset keys removed from config.toml, got:\n%s", string(rawTOML))
	}
	code, out, errOut = exec("config", "get", "ui.theme", "--json")
	if code != 0 || !strings.Contains(out, `"system"`) {
		t.Fatalf("expected ui.theme reverted to default system, got code=%d out=%s err=%s", code, out, errOut)
	}

	// 7. Human-readable config set output prints per-key outcomes.
	code, out, errOut = exec("config", "set", "ui.theme", "light")
	if code != 0 || !strings.Contains(out, "ui.theme") || !strings.Contains(out, "applied") || !strings.Contains(out, "live") {
		t.Fatalf("human config set output invalid: code=%d out=%q err=%q", code, out, errOut)
	}

	// 8. Spec §20.5 TOML SecretRef syntax ({env = "..."}, {file = "..."}, {store = "..."}) works cleanly.
	code, out, errOut = exec("config", "set", "services.llm.api_key", `{env = "OPENAI_API_KEY"}`, "--json")
	if code != 0 {
		t.Fatalf("config set SecretRef TOML syntax failed (%d): out=%s err=%s", code, out, errOut)
	}
	rawTOML, err = os.ReadFile(cfgPath)
	if err != nil || !strings.Contains(string(rawTOML), `OPENAI_API_KEY`) {
		t.Fatalf("expected OPENAI_API_KEY persisted in config.toml, err=%v got:\n%s", err, string(rawTOML))
	}

	// 9. Repairing a hand-edited invalid ordinary value works without revisionConflict.
	badTOML := "[ui]\ntheme = \"light\"\n\n[logging]\nmax_files = -1\n"
	if err := os.WriteFile(cfgPath, []byte(badTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, rerr := cfgMgr.Reload(ctx); rerr == nil {
		t.Fatalf("expected cfgMgr.Reload to report validation error on max_files = -1")
	}
	code, out, errOut = exec("config", "set", "logging.max_files", "14", "--json")
	if code != 0 {
		t.Fatalf("config set repair of invalid max_files failed (%d): out=%s err=%s", code, out, errOut)
	}
	if val, ok := cfgMgr.Get("logging.max_files"); !ok || val != 14 {
		t.Fatalf("expected repaired logging.max_files=14 in config manager, got %v (ok=%v)", val, ok)
	}
}

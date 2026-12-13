package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/cli"
)

func TestCLIDoctorHealthyBrokenAndLiveDaemon(t *testing.T) {
	ctx := context.Background()
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	rtDir := filepath.Join(tmp, "rt")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("config_version = 1\n[ui]\ntheme = \"dark\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ARMARI_SECRET_STORE", "memory")

	execDoctor := func(extraReg *op.Registry, args ...string) (int, string, string) {
		r := reg
		if extraReg != nil {
			r = extraReg
		}
		var stdout, stderr bytes.Buffer
		full := append([]string{"--data", dataDir, "--runtime-dir", rtDir, "--config", cfgPath, "--library-dir", libDir, "doctor"}, args...)
		code := cli.Run(ctx, cli.Options{
			Registry: r,
			Stdout:   &stdout,
			Stderr:   &stderr,
			Version:  "1.0.0",
		}, full)
		return code, stdout.String(), stderr.String()
	}

	// 1. Healthy offline environment (daemon stopped -> ok=true with warn, exit 0, never starts daemon).
	code, out, errOut := execDoctor(nil, "--json")
	if code != 0 {
		t.Fatalf("doctor healthy stopped exited %d: out=%s err=%s", code, out, errOut)
	}
	var docRep struct {
		OK     bool `json:"ok"`
		Checks []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"checks"`
	}
	if err := json.Unmarshal([]byte(out), &docRep); err != nil || !docRep.OK || len(docRep.Checks) < 5 {
		t.Fatalf("unexpected doctor JSON: %s (%v)", out, err)
	}
	if _, statErr := os.Stat(filepath.Join(rtDir, "daemon.json")); !os.IsNotExist(statErr) {
		t.Fatalf("doctor must not auto-start daemon")
	}

	// 2. Broken config.toml syntax -> exit non-zero, empty stdout, structured checks in error details.
	badCfg := filepath.Join(tmp, "bad.toml")
	if err := os.WriteFile(badCfg, []byte("this is not valid toml = = =\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code = cli.Run(ctx, cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Version:  "1.0.0",
	}, []string{"--data", dataDir, "--runtime-dir", rtDir, "--config", badCfg, "doctor", "--json"})
	if code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), `"config"`) {
		t.Fatalf("doctor on broken config expected exit 2, empty stdout, checks in stderr; got code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	// 3. Running daemon + real registry checks live library binding and attachment dir.
	seeded := testkit.VisibilityFixture(t)
	bus := event.NewBus(event.Options{})
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	liveReg := op.NewRegistry()
	if err := ops.RegisterAll(liveReg, ops.Deps{
		Common: ops.CommonDeps{
			DB:         seeded.DB,
			LibraryDir: seeded.LibraryDir,
			Events:     bus,
		},
		App: ops.AppDeps{
			Version:    "1.0.0",
			DataDir:    seeded.DataDir,
			LibraryDir: seeded.LibraryDir,
			Config:     cfgMgr,
			HasQueue:   true,
		},
		Privacy:  ops.PrivacyDeps{Config: cfgMgr, DB: seeded.DB, Bus: bus},
		Settings: ops.SettingDeps{Config: cfgMgr, DB: seeded.DB, Bus: bus, LibraryDir: seeded.LibraryDir, DataDir: seeded.DataDir},
	}); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}

	liveRt := t.TempDir()
	srv, err := daemon.NewServer(daemon.ServerOptions{
		RuntimeDir:          liveRt,
		Version:             "1.0.0",
		Role:                daemon.RoleServe,
		DrainLinger:         -1,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		Invoker: daemon.InvokerFunc(func(c context.Context, dc daemon.Caller, name string, input []byte) ([]byte, error) {
			res, err := liveReg.Invoke(c, op.Caller{
				Transport:    op.Transport(dc.Transport),
				Locality:     op.LocalityLocal,
				LibraryID:    "default",
				Principal:    dc.Subject,
				ClientID:     dc.ClientID,
				Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite),
				Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true},
				AllowPrivate: true,
				AllowTrash:   true,
			}, name, input)
			if err != nil {
				return nil, err
			}
			return res.JSON, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })

	stdout.Reset()
	stderr.Reset()
	code = cli.Run(ctx, cli.Options{
		Registry: liveReg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Version:  "1.0.0",
	}, []string{"--data", seeded.DataDir, "--runtime-dir", liveRt, "--config", cfgPath, "doctor", "--json"})
	if code != 0 {
		t.Fatalf("doctor with live daemon exited %d: out=%s err=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `"libraryId":"default"`) || !strings.Contains(stdout.String(), seeded.LibraryDir) {
		t.Fatalf("expected live binding details in doctor output, got %s", stdout.String())
	}

	// 4. Default invocation without --runtime-dir / --data / ARMARI_DATA_DIR populates non-empty paths.runtimeDir.
	homeTmp := t.TempDir()
	t.Setenv("HOME", homeTmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(homeTmp, "xdg-cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(homeTmp, "xdg-data"))
	t.Setenv("ARMARI_DATA_DIR", "")
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(ctx, cli.Options{
		Registry: liveReg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Version:  "1.0.0",
	}, []string{"--config", cfgPath, "doctor", "--json"})
	if code != 0 {
		t.Fatalf("default doctor exited %d: out=%s err=%s", code, stdout.String(), stderr.String())
	}
	var repDefault struct {
		Paths map[string]string `json:"paths"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &repDefault); err != nil {
		t.Fatalf("unmarshal default doctor report: %v (out=%s)", err, stdout.String())
	}
	if strings.TrimSpace(repDefault.Paths["runtimeDir"]) == "" {
		t.Fatalf("expected non-empty default paths.runtimeDir, got %+v", repDefault.Paths)
	}

	// 5. Keymap conflict / unknown action in config.toml fails doctor config check via actions.ValidateConfig.
	badKeymapCfg := filepath.Join(t.TempDir(), "bad-keymap.toml")
	if err := os.WriteFile(badKeymapCfg, []byte("[ui.keymap]\n\"bogus.action\" = \"Ctrl+K\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(ctx, cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Version:  "1.0.0",
	}, []string{"--data", seeded.DataDir, "--runtime-dir", liveRt, "--config", badKeymapCfg, "doctor", "--json"})
	if code == 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "bogus.action") {
		t.Fatalf("expected doctor failure on invalid keymap action, got code=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}

	// 6. device.db present without armari.db (or libraries/*/armari.db) fails databases check.
	onlyDeviceData := t.TempDir()
	if err := os.WriteFile(filepath.Join(onlyDeviceData, "device.db"), []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(ctx, cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Version:  "1.0.0",
	}, []string{"--data", onlyDeviceData, "--runtime-dir", liveRt, "--config", cfgPath, "doctor", "--json"})
	if code == 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "device.db exists without") {
		t.Fatalf("expected doctor failure when device.db lacks library DB, got code=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}

	// 7. Permission error (EACCES) on database stat must fail rather than reporting ok.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		permData := t.TempDir()
		if err := os.WriteFile(filepath.Join(permData, "armari.db"), []byte("sqlite"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(permData, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(permData, 0o700) })

		stdout.Reset()
		stderr.Reset()
		code = cli.Run(ctx, cli.Options{
			Registry: reg,
			Stdout:   &stdout,
			Stderr:   &stderr,
			Version:  "1.0.0",
		}, []string{"--data", permData, "--runtime-dir", liveRt, "--config", cfgPath, "doctor", "--json"})
		if code == 0 || stdout.Len() != 0 {
			t.Fatalf("expected doctor failure on unreadable dataDir, got code=%d out=%s err=%s", code, stdout.String(), stderr.String())
		}
	}

	// 8. AI services checks report resolved presets, endpoints, and rerank config without network calls.
	aiCfgPath := filepath.Join(t.TempDir(), "ai-config.toml")
	aiTOML := `config_version = 1

[services.llm]
provider = "openai-compatible"
preset = "opencodego"
model = "glm-5.3"

[services.embedding]
provider = "openai"
model = "text-embedding-3-small"

[services.rerank]
provider = "cohere"
model = "rerank-v3.5"
top_n = 10
`
	if err := os.WriteFile(aiCfgPath, []byte(aiTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(ctx, cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Version:  "1.0.0",
	}, []string{"--data", dataDir, "--runtime-dir", rtDir, "--config", aiCfgPath, "--library-dir", libDir, "doctor", "--json"})
	if code != 0 {
		t.Fatalf("doctor with AI config exited %d: out=%s err=%s", code, stdout.String(), stderr.String())
	}
	aiOut := stdout.String()
	for _, want := range []string{"ai_llm", "opencodego", "https://opencode.ai/zen/go/v1", "ai_embedding", "https://api.openai.com/v1", "ai_rerank", "https://api.cohere.com"} {
		if !strings.Contains(aiOut, want) {
			t.Fatalf("expected %q in doctor AI output, got: %s", want, aiOut)
		}
	}

	// 9. RFC 6761 *.localhost and trailing-dot localhost. are recognized as loopback without false HTTPS warnings.
	lbCfgPath := filepath.Join(t.TempDir(), "localhost-sub-config.toml")
	lbTOML := `config_version = 1

[services.llm]
provider = "ollama"
url = "http://ollama.localhost:11434"
model = "qwen3:8b"

[services.embedding]
provider = "ollama"
url = "http://localhost.:11434"
model = "nomic-embed-text"
`
	if err := os.WriteFile(lbCfgPath, []byte(lbTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(ctx, cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Version:  "1.0.0",
	}, []string{"--data", dataDir, "--runtime-dir", rtDir, "--config", lbCfgPath, "--library-dir", libDir, "doctor", "--json"})
	if code != 0 {
		t.Fatalf("doctor with *.localhost exited %d: out=%s err=%s", code, stdout.String(), stderr.String())
	}
	lbOut := stdout.String()
	if strings.Contains(lbOut, "requires https") {
		t.Fatalf("*.localhost / localhost. triggered false HTTPS warning: %s", lbOut)
	}
	if !strings.Contains(lbOut, "(loopback)") {
		t.Fatalf("expected (loopback) in doctor output for *.localhost, got: %s", lbOut)
	}
}

func TestCLIDoctorWarnsOnUnsupportedSecretStoreEnv(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	rtDir := filepath.Join(tmp, "rt")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("config_version = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ARMARI_SECRET_STORE", "headless_readonly")
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Version:  "1.0.0",
	}, []string{"--data", dataDir, "--runtime-dir", rtDir, "--config", cfgPath, "--library-dir", libDir, "doctor", "--json"})
	if code != 0 {
		t.Fatalf("doctor exited %d: out=%s err=%s", code, stdout.String(), stderr.String())
	}

	var docRep struct {
		Checks []struct {
			Name    string `json:"name"`
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &docRep); err != nil {
		t.Fatalf("decode doctor JSON: %v\nraw=%s", err, stdout.String())
	}
	for _, chk := range docRep.Checks {
		if chk.Name == "secrets" {
			if chk.Status != "warn" || !strings.Contains(chk.Message, "memory") {
				t.Fatalf("expected secrets check to warn that only memory is supported, got status=%q message=%q", chk.Status, chk.Message)
			}
			return
		}
	}
	t.Fatal("missing secrets check in doctor output")
}

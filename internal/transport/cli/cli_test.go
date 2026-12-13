package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/cli"
	"github.com/signalridge/armari/internal/transport/serve"
)

type testUpdateIn struct {
	op.WriteMeta
	ID    string                `json:"id"`
	Title op.PatchField[string] `json:"title,omitzero"`
}

type testUpdateOut struct {
	ID    string `json:"id"`
	Title string `json:"title,omitzero"`
}

func TestCLIHelpWalkNeverStartsDaemonOrWritesDisk(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	tmpBase := t.TempDir()
	dataDir := filepath.Join(tmpBase, "data-must-not-exist")
	rtDir := filepath.Join(tmpBase, "rt-must-not-exist")
	cfgPath := filepath.Join(tmpBase, "cfg-must-not-exist.toml")

	t.Setenv("ARMARI_DATA_DIR", dataDir)
	t.Setenv("ARMARI_CONFIG", cfgPath)

	var invoked atomic.Int32
	opts := cli.Options{
		Registry: reg,
		Invoker: cli.InvokerFunc(func(context.Context, op.Caller, string, []byte) ([]byte, error) {
			invoked.Add(1)
			return nil, errs.New(errs.CodeInternal, "daemon must never be invoked during --help")
		}),
		// main.go registers `serve` as an extra command; walk it like the real binary (M-I-31).
		ExtraCommands: func(root *cobra.Command, flags *cli.GlobalFlags) {
			root.AddCommand(serve.NewCommand(reg, flags, "test", ""))
		},
	}

	root, _, err := cli.NewRootCommand(opts)
	if err != nil {
		t.Fatalf("NewRootCommand: %v", err)
	}

	var paths [][]string
	var walk func(cmd *cobra.Command, prefix []string)
	walk = func(cmd *cobra.Command, prefix []string) {
		paths = append(paths, append([]string(nil), prefix...))
		// Hidden commands are walked too: they must be side-effect free as well.
		for _, sub := range cmd.Commands() {
			walk(sub, append(append([]string(nil), prefix...), sub.Name()))
		}
	}
	walk(root, nil)

	if len(paths) < 5 {
		t.Fatalf("expected at least 5 commands in tree, got %d", len(paths))
	}

	for _, cmdPath := range paths {
		var stdout, stderr bytes.Buffer
		runOpts := opts
		runOpts.Stdout = &stdout
		runOpts.Stderr = &stderr
		args := append(append([]string(nil), cmdPath...), "--runtime-dir", rtDir, "--help")
		code := cli.Run(context.Background(), runOpts, args)
		if code != 0 {
			t.Fatalf("--help on %v exited %d, stderr=%s", cmdPath, code, stderr.String())
		}
		if stdout.Len() == 0 {
			t.Fatalf("--help on %v produced empty help output", cmdPath)
		}
	}

	if invoked.Load() != 0 {
		t.Fatalf("invoker was called %d times during --help walk", invoked.Load())
	}
	for _, p := range []string{dataDir, rtDir, cfgPath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("--help created unexpected path %s", p)
		}
	}
}

func TestCLISchemaFlagsForwardingToResidentDaemon(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	reg := op.NewRegistry()
	if err := ops.RegisterAll(reg, ops.Deps{
		Paper: ops.PaperDeps{
			Papers:     seeded.Library,
			DB:         seeded.DB,
			LibraryDir: seeded.LibraryDir,
		},
	}); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	if err := op.Register(reg, op.Spec{
		Name: "paper.synthetic-update",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool: "synthetic_update_paper",
		Effect:  op.EffectWrite,
	}, func(_ context.Context, _ op.Caller, in testUpdateIn) (testUpdateOut, error) {
		title := "(unchanged)"
		if in.Title.Set {
			if in.Title.Clear {
				title = "(cleared)"
			} else {
				title = in.Title.Value
			}
		}
		return testUpdateOut{ID: in.ID, Title: title}, nil
	}); err != nil {
		t.Fatalf("register paper.update: %v", err)
	}
	if err := op.Register(reg, op.Spec{
		Name: "paper.hidden",
		Surfaces: op.Surfaces{
			CLI:     op.Off(op.ReasonDesktopOnly),
			MCP:     op.Off(op.ReasonDesktopOnly),
			Desktop: op.On(),
			HTTP:    op.Off(op.ReasonDesktopOnly),
		},
		Effect: op.EffectRead,
	}, func(_ context.Context, _ op.Caller, _ struct{}) (map[string]bool, error) {
		return map[string]bool{"ok": true}, nil
	}); err != nil {
		t.Fatalf("register paper.hidden: %v", err)
	}

	rtDir := t.TempDir()
	srv, err := daemon.NewServer(daemon.ServerOptions{
		RuntimeDir:          rtDir,
		Version:             "1.0.0",
		Role:                daemon.RoleServe,
		DrainLinger:         -1,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		Invoker: daemon.InvokerFunc(func(ctx context.Context, dc daemon.Caller, name string, input []byte) ([]byte, error) {
			res, err := reg.Invoke(ctx, op.Caller{
				Transport:    op.Transport(dc.Transport),
				Locality:     op.LocalityLocal,
				LibraryID:    dc.LibraryID,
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
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start daemon: %v", err)
	}
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })

	execCLI := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		fullArgs := append([]string{"--runtime-dir", rtDir}, args...)
		code := cli.Run(context.Background(), cli.Options{
			Registry: reg,
			Stdout:   &stdout,
			Stderr:   &stderr,
			Version:  "1.0.0",
		}, fullArgs)
		return code, stdout.String(), stderr.String()
	}

	pub := seeded.Papers[0].Paper
	priv := seeded.Papers[1].Paper

	// 1. paper get via positional DOI shorthand + --json.
	code, out, errOut := execCLI("paper", "get", "doi:"+pub.DOI, "--json")
	if code != 0 {
		t.Fatalf("paper get doi exited %d, stderr=%s", code, errOut)
	}
	var got ops.PaperGetOut
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.ID != pub.ID {
		t.Fatalf("paper get doi output=%s err=%v", out, err)
	}

	// 2. paper get private paper via @citationKey (local owner sees it).
	code, out, errOut = execCLI("paper", "get", "@"+priv.CitationKey, "--json")
	if code != 0 || !strings.Contains(out, priv.ID) {
		t.Fatalf("paper get @key exited %d out=%s err=%s", code, out, errOut)
	}

	// 3. paper list with --filter, --limit, --sort, and human table mode.
	code, out, errOut = execCLI("paper", "list", "--filter", "tag:ml", "--limit", "2", "--sort", "addedDesc")
	if code != 0 || !strings.Contains(out, pub.Title) {
		t.Fatalf("paper list human exited %d out=%s err=%s", code, out, errOut)
	}

	// 4. --clear flag emits JSON Merge Patch null for title.
	code, out, errOut = execCLI("paper", "synthetic-update", "--id", pub.ID, "--clear", "title", "--json")
	if code != 0 || !strings.Contains(out, `"title":"(cleared)"`) {
		t.Fatalf("paper update --clear exited %d out=%s err=%s", code, out, errOut)
	}

	// 5. CLI-off operation must not appear in tree.
	code, out, _ = execCLI("paper", "hidden")
	if code != 2 || out != "" {
		t.Fatalf("CLI-off op expected exit 2 and empty stdout, got code=%d out=%q", code, out)
	}

	// 6. --dry-run on op without DryRun support -> exit 2 (CodeUnsupported) and empty stdout.
	code, out, errOut = execCLI("paper", "get", pub.ID, "--dry-run", "--json")
	if code != 2 || out != "" || !strings.Contains(errOut, "unsupported") {
		t.Fatalf("--dry-run unsupported expected exit 2, empty stdout, got code=%d out=%q err=%q", code, out, errOut)
	}

	// 7. Unknown flag -> exit 2 and empty stdout.
	code, out, _ = execCLI("paper", "get", pub.ID, "--nonexistent-flag")
	if code != 2 || out != "" {
		t.Fatalf("unknown flag expected exit 2 and empty stdout, got code=%d out=%q", code, out)
	}

	// 8. Missing paper -> exit 4 (CodeNotFound) and empty stdout.
	code, out, errOut = execCLI("paper", "get", "00000000-0000-0000-0000-000000000000")
	if code != 4 || out != "" || !strings.Contains(errOut, "notFound") {
		t.Fatalf("notFound expected exit 4 and empty stdout, got code=%d out=%q err=%q", code, out, errOut)
	}

	// 9. healthcheck succeeds while daemon is running.
	code, out, errOut = execCLI("healthcheck", "--json")
	if code != 0 || !strings.Contains(out, `"ready":true`) {
		t.Fatalf("healthcheck expected exit 0 ready=true, got code=%d out=%s err=%s", code, out, errOut)
	}
}

func TestCLIExitCodesDaemonStatusStoppedAndWaitNDJSON(t *testing.T) {
	reg := op.NewRegistry()
	var polls atomic.Int32
	if err := op.Register(reg, op.Spec{
		Name: "job.run",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool:     "run_job",
		Effect:      op.EffectWrite,
		LongRunning: true,
		ShortWait:   5 * time.Millisecond,
	}, func(_ context.Context, _ op.Caller, _ struct{}) (op.JobRef, error) {
		return op.JobRef{JobID: "job-77", Status: "running"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := op.Register(reg, op.Spec{
		Name: "job.get",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool: "get_job",
		Effect:  op.EffectRead,
	}, func(_ context.Context, _ op.Caller, _ struct {
		ID string `json:"id"`
	}) (map[string]any, error) {
		n := polls.Add(1)
		st := "running"
		if n >= 2 {
			st = "done"
		}
		return map[string]any{"id": "job-77", "status": st}, nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. daemon status --json exits 0 with running:false when no daemon is running (M-I-24).
	emptyRt := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
	}, []string{"--runtime-dir", emptyRt, "daemon", "status", "--json"})
	if code != 0 || !strings.Contains(stdout.String(), `"running":false`) {
		t.Fatalf("daemon status when stopped: code=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}

	// 2. healthcheck when stopped exits non-zero without starting daemon.
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
	}, []string{"--runtime-dir", emptyRt, "healthcheck"})
	if code == 0 || stdout.Len() != 0 {
		t.Fatalf("healthcheck when stopped expected non-zero and empty stdout, got code=%d out=%q", code, stdout.String())
	}

	// 3. --wait streams NDJSON ending with _end record.
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Invoker: cli.InvokerFunc(func(ctx context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
			res, err := reg.Invoke(ctx, caller, name, raw)
			if err != nil {
				return nil, err
			}
			return res.JSON, nil
		}),
	}, []string{"job", "run", "--wait", "--json"})
	if code != 0 {
		t.Fatalf("job run --wait exited %d, stderr=%s", code, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) < 3 || !strings.Contains(lines[len(lines)-1], `"_end"`) || !strings.Contains(lines[len(lines)-1], `"done"`) {
		t.Fatalf("expected NDJSON with _end:done, got lines=%v", lines)
	}

	// 4. Error exit code table + CommitNotCommitted notice.
	for _, tc := range []struct {
		code     errs.Code
		wantExit int
	}{
		{errs.CodeInvalidArgument, 2},
		{errs.CodePolicyDenied, 3},
		{errs.CodeNotFound, 4},
		{errs.CodeConflict, 5},
		{errs.CodeUnavailable, 6},
		{errs.CodeCanceled, 130},
		{errs.CodeInternal, 1},
	} {
		stdout.Reset()
		stderr.Reset()
		gotCode := cli.Run(context.Background(), cli.Options{
			Registry: reg,
			Stdout:   &stdout,
			Stderr:   &stderr,
			Invoker: cli.InvokerFunc(func(context.Context, op.Caller, string, []byte) ([]byte, error) {
				return nil, errs.New(tc.code, "boom").WithCommitState(errs.CommitNotCommitted)
			}),
		}, []string{"job", "get", "--id", "1"})
		if gotCode != tc.wantExit || stdout.Len() != 0 {
			t.Fatalf("code %s exit=%d want %d (stdout=%q)", tc.code, gotCode, tc.wantExit, stdout.String())
		}
		if !strings.Contains(stderr.String(), "nothing was changed") {
			t.Fatalf("expected CommitNotCommitted notice in stderr, got %q", stderr.String())
		}
	}
}

func TestCLIRawJSONPrecisionAndIntegerBounds(t *testing.T) {
	reg := op.NewRegistry()
	type intTestIn struct {
		Count    int64 `json:"count" jsonschema:"bounded count"`
		LargeID  int64 `json:"largeId,omitzero"`
		Optional int   `json:"optional,omitzero"`
	}
	var lastPayload string
	if err := op.Register(reg, op.Spec{
		Name: "item.check",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool: "check_item",
		Effect:  op.EffectRead,
	}, func(_ context.Context, _ op.Caller, in intTestIn) (intTestIn, error) {
		return in, nil
	}); err != nil {
		t.Fatal(err)
	}
	entry, _ := reg.Get("item.check")
	minV, maxV := 1.0, 100.0
	entry.InputSchema().Properties["count"].Minimum = &minV
	entry.InputSchema().Properties["count"].Maximum = &maxV

	exec := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), cli.Options{
			Registry: reg,
			Stdout:   &stdout,
			Stderr:   &stderr,
			Invoker: cli.InvokerFunc(func(ctx context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
				lastPayload = string(raw)
				res, err := reg.Invoke(ctx, caller, name, raw)
				if err != nil {
					return nil, err
				}
				return res.JSON, nil
			}),
		}, args)
		return code, stdout.String(), stderr.String()
	}

	// 1. Large integer > 2^53 is preserved with flag merge AND pass-through.
	code, out, errOut := exec("item", "check", "--input", `{"count":10,"largeId":9007199254740993}`, "--optional", "3", "--json")
	if code != 0 || !strings.Contains(out, "9007199254740993") {
		t.Fatalf("large int lost precision: code=%d out=%s err=%s payload=%s", code, out, errOut, lastPayload)
	}

	// 2. Pass-through preserves raw input bytes without float rounding when no overrides set.
	raw := `{"count":5,"largeId":9007199254740993}`
	code, out, errOut = exec("item", "check", "--input", raw, "--json")
	if code != 0 || !strings.Contains(out, "9007199254740993") || lastPayload != raw {
		t.Fatalf("raw pass-through failed: code=%d out=%s err=%s payload=%s", code, out, errOut, lastPayload)
	}

	// 3. JSON null --input must be rejected cleanly without nil-map panic.
	code, out, errOut = exec("item", "check", "--input", "null", "--optional", "1", "--json")
	if code != 2 || out != "" || !strings.Contains(errOut, "invalidArgument") {
		t.Fatalf("--input null expected exit 2 invalidArgument, got code=%d out=%q err=%q", code, out, errOut)
	}

	// 4. Integer out of schema range is rejected cleanly before dispatch.
	code, out, errOut = exec("item", "check", "--input", `{"count":500}`, "--json")
	if code != 2 || out != "" || !strings.Contains(errOut, "invalidArgument") {
		t.Fatalf("out-of-range --input expected exit 2, got code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut = exec("item", "check", "--count", "0", "--json")
	if code != 2 || out != "" || !strings.Contains(errOut, "invalidArgument") {
		t.Fatalf("out-of-range flag expected exit 2, got code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestCLIWaitMissingJobGetAndPollErrorEndTerminator(t *testing.T) {
	reg := op.NewRegistry()
	if err := op.Register(reg, op.Spec{
		Name: "task.run",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool:     "run_task",
		Effect:      op.EffectWrite,
		LongRunning: true,
		ShortWait:   5 * time.Millisecond,
	}, func(_ context.Context, _ op.Caller, _ struct{}) (op.JobRef, error) {
		return op.JobRef{JobID: "job-99", Status: "queued"}, nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. --wait when job.get is NOT registered -> error (exit 6 unavailable) + _end in NDJSON stream.
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Invoker: cli.InvokerFunc(func(ctx context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
			res, err := reg.Invoke(ctx, caller, name, raw)
			if err != nil {
				return nil, err
			}
			return res.JSON, nil
		}),
	}, []string{"task", "run", "--wait", "--json"})
	if code != 6 {
		t.Fatalf("--wait without job.get expected exit 6, got %d stderr=%s", code, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) < 2 || !strings.Contains(lines[len(lines)-1], `"_end"`) {
		t.Fatalf("expected _end terminator on NDJSON stream without job.get, got %q", stdout.String())
	}

	// 2. Poll failure during --wait emits _end before returning error.
	if err := op.Register(reg, op.Spec{
		Name: "job.get",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool: "get_job",
		Effect:  op.EffectRead,
	}, func(_ context.Context, _ op.Caller, _ struct {
		ID string `json:"id"`
	}) (map[string]any, error) {
		return nil, errs.New(errs.CodeUnavailable, "daemon lost")
	}); err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Invoker: cli.InvokerFunc(func(ctx context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
			res, err := reg.Invoke(ctx, caller, name, raw)
			if err != nil {
				return nil, err
			}
			return res.JSON, nil
		}),
	}, []string{"task", "run", "--wait", "--json"})
	if code != 6 {
		t.Fatalf("--wait poll error expected exit 6, got %d stderr=%s", code, stderr.String())
	}
	lines = strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) < 2 || !strings.Contains(lines[len(lines)-1], `"_end"`) {
		t.Fatalf("expected _end terminator after poll error, got %q", stdout.String())
	}
}

func TestCLIDeclarativeCommandMappingsAndDestructiveSpec(t *testing.T) {
	reg := op.NewRegistry()
	type tagApplyIn struct {
		op.WriteMeta
		Scope  op.Scope `json:"scope"`
		Add    []string `json:"add,omitzero"`
		Remove []string `json:"remove,omitzero"`
	}
	var calls []tagApplyIn
	if err := op.Register(reg, op.Spec{
		Name: "tag.apply",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.On(),
			Desktop: op.On(),
			HTTP:    op.On(),
		},
		MCPTool: "apply_tags",
		Effect:  op.EffectWrite,
		CLICommands: []op.CLICommandMapping{
			{Noun: "tag", Verb: "add", Short: "Add tags", PositionalArgs: "add"},
			{Noun: "tag", Verb: "remove", Short: "Remove tags", PositionalArgs: "remove"},
		},
	}, func(_ context.Context, _ op.Caller, in tagApplyIn) (map[string]any, error) {
		calls = append(calls, in)
		return map[string]any{"added": len(in.Add), "removed": len(in.Remove)}, nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := op.Register(reg, op.Spec{
		Name: "library.wipe",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonCLIOnly),
			Desktop: op.On(),
			HTTP:    op.Off(op.ReasonCLIOnly),
		},
		Effect:      op.EffectWrite,
		Destructive: true,
	}, func(_ context.Context, _ op.Caller, _ struct{}) (map[string]bool, error) {
		return map[string]bool{"wiped": true}, nil
	}); err != nil {
		t.Fatal(err)
	}

	invoke := cli.InvokerFunc(func(ctx context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
		res, err := reg.Invoke(ctx, caller, name, raw)
		if err != nil {
			return nil, err
		}
		return res.JSON, nil
	})

	// 1. `tag add ml nlp --all` invokes `tag.apply` with Add=["ml","nlp"].
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Options{
		Registry:   reg,
		Stdout:     &stdout,
		Stderr:     &stderr,
		Invoker:    invoke,
		IsTerminal: func(io.Writer) bool { return false },
	}, []string{"tag", "add", "ml", "nlp", "--all", "--json"})
	if code != 0 || len(calls) != 1 || len(calls[0].Add) != 2 || calls[0].Add[0] != "ml" {
		t.Fatalf("tag add failed: code=%d calls=%+v stderr=%s", code, calls, stderr.String())
	}

	// 2. `tag remove old --all` invokes `tag.apply` with Remove=["old"].
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry:   reg,
		Stdout:     &stdout,
		Stderr:     &stderr,
		Invoker:    invoke,
		IsTerminal: func(io.Writer) bool { return false },
	}, []string{"tag", "remove", "old", "--all", "--json"})
	if code != 0 || len(calls) != 2 || len(calls[1].Remove) != 1 || calls[1].Remove[0] != "old" {
		t.Fatalf("tag remove failed: code=%d calls=%+v stderr=%s", code, calls, stderr.String())
	}

	// 3. Destructive op (verb "wipe") requires --yes in non-interactive mode.
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry:   reg,
		Stdout:     &stdout,
		Stderr:     &stderr,
		Invoker:    invoke,
		IsTerminal: func(io.Writer) bool { return false },
	}, []string{"library", "wipe", "--json"})
	if code != 3 || !strings.Contains(stderr.String(), "confirmationRequired") {
		t.Fatalf("destructive wipe without --yes expected exit 3 confirmationRequired, got code=%d stderr=%s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry:   reg,
		Stdout:     &stdout,
		Stderr:     &stderr,
		Invoker:    invoke,
		IsTerminal: func(io.Writer) bool { return false },
	}, []string{"library", "wipe", "--yes", "--json"})
	if code != 0 {
		t.Fatalf("destructive wipe with --yes failed: code=%d stderr=%s", code, stderr.String())
	}

	// 4. `tag add --all` with no tags returns invalidArgument (exit 2).
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry:   reg,
		Stdout:     &stdout,
		Stderr:     &stderr,
		Invoker:    invoke,
		IsTerminal: func(io.Writer) bool { return false },
	}, []string{"tag", "add", "--all", "--json"})
	if code != 2 || !strings.Contains(stderr.String(), "invalidArgument") {
		t.Fatalf("tag add --all without tags expected exit 2 invalidArgument, got code=%d stderr=%s", code, stderr.String())
	}

	// 5. Verb name "delete" alone without Spec.Destructive=true does not require --yes.
	reg2 := op.NewRegistry()
	if err := op.Register(reg2, op.Spec{
		Name: "note.delete",
		Surfaces: op.Surfaces{
			CLI:     op.On(),
			MCP:     op.Off(op.ReasonCLIOnly),
			Desktop: op.On(),
			HTTP:    op.Off(op.ReasonCLIOnly),
		},
		Effect:      op.EffectWrite,
		Destructive: false,
	}, func(_ context.Context, _ op.Caller, _ struct{}) (map[string]bool, error) {
		return map[string]bool{"ok": true}, nil
	}); err != nil {
		t.Fatal(err)
	}
	invoke2 := cli.InvokerFunc(func(ctx context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
		res, err := reg2.Invoke(ctx, caller, name, raw)
		if err != nil {
			return nil, err
		}
		return res.JSON, nil
	})
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry:   reg2,
		Stdout:     &stdout,
		Stderr:     &stderr,
		Invoker:    invoke2,
		IsTerminal: func(io.Writer) bool { return false },
	}, []string{"note", "delete", "--json"})
	if code != 0 {
		t.Fatalf("non-destructive verb \"delete\" expected exit 0 without --yes, got code=%d stderr=%s", code, stderr.String())
	}
}

type stubCLILibraryMover struct {
	dir       string
	lastMove  bool
	moveCalls int
	err       error
}

func (m *stubCLILibraryMover) ChangeLibraryDir(_ context.Context, newDir string, moveFiles bool) error {
	m.moveCalls++
	m.lastMove = moveFiles
	if m.err != nil {
		return m.err
	}
	m.dir = newDir
	return nil
}

func TestCLILibraryMovePositionalArgAndFlags(t *testing.T) {
	reg := op.NewRegistry()
	mover := &stubCLILibraryMover{dir: t.TempDir()}
	if err := ops.RegisterLibrary(reg, ops.LibraryDeps{
		CommonDeps: ops.CommonDeps{LibraryDir: mover.dir},
		Mover:      mover,
	}); err != nil {
		t.Fatal(err)
	}
	invoke := cli.InvokerFunc(func(ctx context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
		res, err := reg.Invoke(ctx, caller, name, raw)
		if err != nil {
			return nil, err
		}
		return res.JSON, nil
	})
	run := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), cli.Options{
			Registry:   reg,
			Stdout:     &stdout,
			Stderr:     &stderr,
			Invoker:    invoke,
			IsTerminal: func(io.Writer) bool { return false },
		}, args)
		return code, stdout.String(), stderr.String()
	}

	// 1. Positional <targetDir> moves files by default.
	dst1 := filepath.Join(t.TempDir(), "moved")
	code, out, errOut := run("library", "move", dst1, "--json")
	if code != 0 {
		t.Fatalf("library move positional exited %d: out=%s err=%s", code, out, errOut)
	}
	if !mover.lastMove || mover.dir != dst1 {
		t.Fatalf("expected moveFiles=true dir=%q, got moveFiles=%v dir=%q", dst1, mover.lastMove, mover.dir)
	}
	var mvOut ops.LibraryMoveOut
	if err := json.Unmarshal([]byte(out), &mvOut); err != nil {
		t.Fatalf("decode LibraryMoveOut: %v (raw=%s)", err, out)
	}
	if !mvOut.MovedFiles || mvOut.LibraryDir == "" {
		t.Fatalf("unexpected LibraryMoveOut: %+v", mvOut)
	}

	// 2. --switch-only sets moveFiles=false.
	dst2 := filepath.Join(t.TempDir(), "switched")
	code, out, errOut = run("library", "move", dst2, "--switch-only", "--json")
	if code != 0 {
		t.Fatalf("library move --switch-only exited %d: out=%s err=%s", code, out, errOut)
	}
	if mover.lastMove || mover.dir != dst2 {
		t.Fatalf("expected moveFiles=false dir=%q, got moveFiles=%v dir=%q", dst2, mover.lastMove, mover.dir)
	}

	// 3. Missing targetDir returns exit 2 invalidArgument without invoking mover.
	prevCalls := mover.moveCalls
	code, _, errOut = run("library", "move", "--json")
	if code != 2 || !strings.Contains(errOut, "invalidArgument") {
		t.Fatalf("library move without targetDir expected exit 2 invalidArgument, got %d stderr=%s", code, errOut)
	}
	if mover.moveCalls != prevCalls {
		t.Fatalf("mover should not be called when targetDir is missing")
	}

	// 4. Mover conflict (e.g. ARMARI_LIBRARY_DIR active) surfaces error on stderr cleanly.
	mover.err = errs.New(errs.CodeConflict, "ARMARI_LIBRARY_DIR overrides config library.dir").WithCommitState(errs.CommitNotCommitted)
	code, out, errOut = run("library", "move", filepath.Join(t.TempDir(), "blocked"), "--json")
	if code == 0 || out != "" || !strings.Contains(errOut, "ARMARI_LIBRARY_DIR") {
		t.Fatalf("library move conflict expected non-zero with empty stdout and conflict stderr, got code=%d out=%q err=%s", code, out, errOut)
	}
}

func TestCLISchemaResolvesRelativeLocalPathsFromCallerCWD(t *testing.T) {
	reg := op.NewRegistry()
	mover := &stubCLILibraryMover{dir: t.TempDir()}
	if err := ops.RegisterLibrary(reg, ops.LibraryDeps{
		CommonDeps: ops.CommonDeps{LibraryDir: mover.dir},
		Mover:      mover,
	}); err != nil {
		t.Fatal(err)
	}

	type testImportPathIn struct {
		Path  string   `json:"path,omitzero" armari:"localPath"`
		Paths []string `json:"paths,omitzero" armari:"localPath"`
	}
	var gotImport testImportPathIn
	if err := op.Register(reg, op.Spec{
		Name:     "paper.import-test",
		Surfaces: op.Surfaces{CLI: op.On(), MCP: op.Off(op.ReasonCLIOnly), Desktop: op.Off(op.ReasonCLIOnly), HTTP: op.Off(op.ReasonCLIOnly)},
		Effect:   op.EffectWrite,
	}, func(_ context.Context, _ op.Caller, in testImportPathIn) (map[string]bool, error) {
		gotImport = in
		return map[string]bool{"ok": true}, nil
	}); err != nil {
		t.Fatal(err)
	}

	cliCWD := t.TempDir()
	t.Chdir(cliCWD)
	actualWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	exec := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), cli.Options{
			Registry:   reg,
			Stdout:     &stdout,
			Stderr:     &stderr,
			IsTerminal: func(io.Writer) bool { return false },
			Invoker: cli.InvokerFunc(func(ctx context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
				res, ierr := reg.Invoke(ctx, caller, name, raw)
				if ierr != nil {
					return nil, ierr
				}
				return res.JSON, nil
			}),
		}, args)
		return code, stdout.String(), stderr.String()
	}

	// 1. library move ./moved-here resolves relative to CLI CWD before hitting daemon.
	code, out, errOut := exec("library", "move", "./moved-here", "--json")
	if code != 0 {
		t.Fatalf("library move ./moved-here exited %d: out=%s err=%s", code, out, errOut)
	}
	wantMoved := filepath.Join(actualWD, "moved-here")
	if mover.dir != wantMoved {
		t.Fatalf("library.move resolved dir = %q, want %q", mover.dir, wantMoved)
	}

	// 2. General schema path resolution handles both string and []string fields marked armari:"localPath" (including via --input).
	code, out, errOut = exec("paper", "import-test", "--input", `{"path":"./one.pdf","paths":["sub/two.pdf","/abs/three.pdf"]}`, "--json")
	if code != 0 {
		t.Fatalf("paper import-test exited %d: out=%s err=%s", code, out, errOut)
	}
	if gotImport.Path != filepath.Join(actualWD, "one.pdf") {
		t.Fatalf("path = %q, want %q", gotImport.Path, filepath.Join(actualWD, "one.pdf"))
	}
	if len(gotImport.Paths) != 2 || gotImport.Paths[0] != filepath.Join(actualWD, "sub/two.pdf") || gotImport.Paths[1] != "/abs/three.pdf" {
		t.Fatalf("paths = %#v", gotImport.Paths)
	}
}

func TestCLIVersionIncludesLicenseAndSourceURL(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	tmp := t.TempDir()
	nonExistentCfg := filepath.Join(tmp, "absent.toml")

	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Version:  "0.1.0-test",
		Stdout:   &stdout,
		Stderr:   &stderr,
		Invoker: cli.InvokerFunc(func(context.Context, op.Caller, string, []byte) ([]byte, error) {
			return nil, errs.New(errs.CodeInternal, "daemon must not be invoked for --version")
		}),
	}, []string{"--config", nonExistentCfg, "--version"})
	if code != 0 {
		t.Fatalf("--version exited %d: stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"armari 0.1.0-test", "AGPL-3.0-or-later", "https://github.com/signalridge/armari"} {
		if !strings.Contains(out, want) {
			t.Fatalf("--version output %q missing %q", out, want)
		}
	}

	forkCfg := filepath.Join(tmp, "fork.toml")
	if err := os.WriteFile(forkCfg, []byte("config_version = 1\n[runtime]\nsource_url = \"https://fork.example.org/armari\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Version:  "0.1.0-fork",
		Stdout:   &stdout,
		Stderr:   &stderr,
	}, []string{"--config", forkCfg, "--version"})
	if code != 0 {
		t.Fatalf("--version with fork config exited %d: stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "https://fork.example.org/armari") {
		t.Fatalf("--version output %q did not use configured runtime.source_url", stdout.String())
	}
}

// TestCLIBackupRestoreLibraryDirIsPayloadWithRunningDaemon: for backup and
// restore --library-dir is request payload (the restore target must differ from
// every bound library), so a running daemon must not reject it as a mismatch
// (M-I-34 only applies to commands that would reconfigure the daemon).
func TestCLIBackupRestoreLibraryDirIsPayloadWithRunningDaemon(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}
	rtDir := t.TempDir()
	var gotLibDir atomic.Value
	srv, err := daemon.NewServer(daemon.ServerOptions{
		RuntimeDir:          rtDir,
		Version:             "1.0.0",
		Role:                daemon.RoleServe,
		DrainLinger:         -1,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		ExternalStatus: func(context.Context) map[string]any {
			return map[string]any{"attachmentDirs": map[string]string{"": filepath.Join(rtDir, "bound-files")}}
		},
		Invoker: daemon.InvokerFunc(func(_ context.Context, _ daemon.Caller, name string, input []byte) ([]byte, error) {
			var req daemon.ResidentRestoreRequest
			_ = json.Unmarshal(input, &req)
			gotLibDir.Store(name + ":" + req.LibraryDir)
			return []byte(`{"ok":true}`), nil
		}),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start daemon: %v", err)
	}
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })

	fresh := filepath.Join(t.TempDir(), "fresh-files")
	var stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Options{Registry: reg, Stdout: io.Discard, Stderr: &stderr, Version: "1.0.0"},
		[]string{"--runtime-dir", rtDir, "--data", t.TempDir(), "restore", t.TempDir(), filepath.Join(t.TempDir(), "new"), "--library-dir", fresh})
	if code != 0 {
		t.Fatalf("restore --library-dir with running daemon exited %d: %s", code, stderr.String())
	}
	if got, _ := gotLibDir.Load().(string); got != "resident.restore:"+fresh {
		t.Fatalf("daemon received %q, want the fresh library dir payload", got)
	}
}

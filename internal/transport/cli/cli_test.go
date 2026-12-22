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

func TestCLIAuditUX_SearchAliasSelectorsTablesAndAllLibraries(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	var lastOp string
	var lastCaller op.Caller
	var lastPayload map[string]any
	inv := cli.InvokerFunc(func(_ context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
		lastOp = name
		lastCaller = caller
		lastPayload = nil
		_ = json.Unmarshal(raw, &lastPayload)
		switch name {
		case "library.list":
			return []byte(`{"libraries":[{"id":"lib-1","name":"default","current":true,"available":true,"paperCount":10},{"id":"lib-2","name":"top-conferences","current":false,"available":true,"paperCount":156773}]}`), nil
		case "paper.search":
			if caller.LibraryID == "lib-1" {
				return []byte(`{"data":[{"paperId":"p1","title":"Default Paper","score":0.5}],"total":1}`), nil
			}
			if caller.LibraryID == "lib-2" {
				return []byte(`{"data":[{"paperId":"p2","title":"Top Conf Paper","score":0.9}],"total":42}`), nil
			}
			if m, _ := lastPayload["mode"].(string); m == "forest" {
				return []byte(`{"data":[],"forest":[{"paperId":"p2","title":"Top Conf Paper","score":0.9,"nodes":[{"id":"s0001","level":1,"kind":"section","pages":[1,2],"title":"1 Intro","score":0.8,"tokens":200}]}],"total":1}`), nil
			}
			return []byte(`{"data":[{"paperId":"p1","title":"Matched Paper","year":2025,"venue":"NeurIPS","score":0.95}],"total":1}`), nil
		case "search.suggest":
			return []byte(`{"items":[{"kind":"tag","label":"diffusion","query":"tag:diffusion"}]}`), nil
		case "paper.outline":
			return []byte(`{"paperId":"p1","title":"Sample Paper","attachments":[{"attachmentId":"a1","role":"main","status":"ok","pageCount":8,"nodes":[{"id":"s0001","level":1,"kind":"section","pages":[1,2],"title":"1 Intro","tokens":300}]}]}`), nil
		case "paper.get-content":
			return []byte(`{"paperId":"p1","attachmentId":"a1","hash":"abcd1234","text":"Hello world","tokens":2,"pages":[1,1]}`), nil
		case "paper.grep":
			return []byte(`{"matches":[{"paperId":"p1","section":"1 Intro","line":4,"text":"residual quantization"}],"scannedPapers":1}`), nil
		default:
			return []byte(`{}`), nil
		}
	})

	runCLI := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), cli.Options{
			Registry: reg,
			Invoker:  inv,
			Stdout:   &stdout,
			Stderr:   &stderr,
			Version:  "0.2.1",
		}, args)
		return code, stdout.String(), stderr.String()
	}

	// 1. Top-level `armari search "diffusion forcing"` routes to paper.search.
	code, out, errOut := runCLI("search", "diffusion forcing", "--limit", "5")
	if code != 0 || lastOp != "paper.search" || lastPayload["query"] != "diffusion forcing" {
		t.Fatalf("top-level search: code=%d op=%q payload=%v out=%q err=%q", code, lastOp, lastPayload, out, errOut)
	}
	if !strings.Contains(out, "Matched Paper") || !strings.Contains(out, "p1") {
		t.Fatalf("paper search human table missing paperId/title: %s", out)
	}

	// 2. `armari search suggest` still routes to search.suggest subcommand.
	code, out, errOut = runCLI("search", "suggest", "--prefix", "diff")
	if code != 0 || lastOp != "search.suggest" || !strings.Contains(out, "tag:diffusion") {
		t.Fatalf("search suggest: code=%d op=%q out=%q err=%q", code, lastOp, out, errOut)
	}

	// 3. `armari paper search` accepts positional query and rejects conflict with --query.
	code, _, errOut = runCLI("paper", "search", "neural", "codec")
	if code != 0 || lastPayload["query"] != "neural codec" {
		t.Fatalf("paper search positional multi-word: code=%d payload=%v err=%q", code, lastPayload, errOut)
	}
	code, _, _ = runCLI("paper", "search", "neural", "--query", "codec")
	if code != 2 {
		t.Fatalf("positional + --query conflict expected exit 2, got %d", code)
	}

	// 4. `armari paper search` does NOT expose --clear (EffectRead).
	code, _, _ = runCLI("paper", "search", "neural", "--clear", "semantic")
	if code != 2 {
		t.Fatalf("expected --clear rejected on read-only paper.search, got code=%d", code)
	}

	// 5. `armari search --all-libraries` merges libraries by score and tags library column.
	code, out, errOut = runCLI("search", "diffusion", "--all-libraries", "--json")
	if code != 0 {
		t.Fatalf("--all-libraries failed: code=%d err=%q", code, errOut)
	}
	var merged struct {
		Data  []map[string]any `json:"data"`
		Total int              `json:"total"`
	}
	if err := json.Unmarshal([]byte(out), &merged); err != nil || merged.Total != 43 || len(merged.Data) != 2 {
		t.Fatalf("--all-libraries JSON = %s err=%v", out, err)
	}
	if merged.Data[0]["paperId"] != "p2" || merged.Data[0]["library"] != "top-conferences" {
		t.Fatalf("--all-libraries ordering/annotation wrong: %+v", merged.Data)
	}
	code, _, _ = runCLI("search", "diffusion", "--all-libraries", "-L", "default")
	if code != 2 {
		t.Fatalf("--all-libraries with -L expected exit 2, got %d", code)
	}

	// 6. Unified selector flags (--id, positional @key, and backward-compatible --paper JSON) on paper outline & get-content.
	code, out, errOut = runCLI("paper", "outline", "--id", "p1")
	if code != 0 || lastOp != "paper.outline" || !strings.Contains(out, "1 Intro") {
		t.Fatalf("paper outline --id: code=%d op=%q out=%q err=%q", code, lastOp, out, errOut)
	}
	if pObj, _ := lastPayload["paper"].(map[string]any); pObj["id"] != "p1" {
		t.Fatalf("paper outline --id payload = %+v", lastPayload)
	}
	code, _, errOut = runCLI("paper", "get-content", "@smith2025", "--pages", "1")
	if code != 0 || lastOp != "paper.get-content" {
		t.Fatalf("paper get-content positional @key: code=%d op=%q err=%q", code, lastOp, errOut)
	}
	if pObj, _ := lastPayload["paper"].(map[string]any); pObj["citationKey"] != "smith2025" {
		t.Fatalf("paper get-content @key payload = %+v", lastPayload)
	}
	code, _, errOut = runCLI("paper", "outline", "--paper", `{"id":"p1"}`)
	if code != 0 {
		t.Fatalf("paper outline legacy --paper JSON: code=%d err=%q", code, errOut)
	}

	// 7. Unified multi-selector flags on paper grep (--id, --ids, positional, legacy --papers).
	code, out, errOut = runCLI("paper", "grep", "p1", "@smith2025", "--query", "residual")
	if code != 0 || lastOp != "paper.grep" || !strings.Contains(out, "residual quantization") {
		t.Fatalf("paper grep positional: code=%d op=%q out=%q err=%q", code, lastOp, out, errOut)
	}
	if arr, _ := lastPayload["papers"].([]any); len(arr) != 2 {
		t.Fatalf("paper grep positional payload = %+v", lastPayload)
	}
	code, _, errOut = runCLI("paper", "grep", "--id", "p1", "--query", "residual")
	if code != 0 {
		t.Fatalf("paper grep --id: code=%d err=%q", code, errOut)
	}

	// 8. Human table output for library list and forest mode (no opaque "[N items]").
	code, out, errOut = runCLI("library", "list")
	if code != 0 || !strings.Contains(out, "top-conferences") || !strings.Contains(out, "156773") || strings.Contains(out, "[2 items]") {
		t.Fatalf("library list human table unexpected: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut = runCLI("paper", "search", "diffusion", "--mode", "forest")
	if code != 0 || !strings.Contains(out, "Top Conf Paper") || !strings.Contains(out, "1 Intro") {
		t.Fatalf("paper search forest human output unexpected: code=%d out=%q err=%q", code, out, errOut)
	}
	_ = lastCaller
}

func TestCLIDaemonInvoker_UnknownOpOnMismatchedDesktopReturnsUnsupported(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}
	rtDir := t.TempDir()
	srv, err := daemon.NewServer(daemon.ServerOptions{
		RuntimeDir:          rtDir,
		Version:             "0.1.5",
		Role:                daemon.RoleDesktop,
		DrainLinger:         -1,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		Invoker: daemon.InvokerFunc(func(_ context.Context, _ daemon.Caller, name string, _ []byte) ([]byte, error) {
			if name == "library.list" {
				return []byte(`{"libraries":[{"id":"lib-1","name":"default","current":true,"available":true}]}`), nil
			}
			return nil, errs.New(errs.CodeNotFound, "unknown operation \""+name+"\"")
		}),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })

	// 1. Supported read-only op (library.list) succeeds against older RoleDesktop with stderr warning.
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Version:  "0.2.1",
	}, []string{"--runtime-dir", rtDir, "library", "list"})
	if code != 0 || !strings.Contains(stdout.String(), "default") || !strings.Contains(stderr.String(), "read-only compatibility mode") {
		t.Fatalf("library list across desktop version: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	// 2. Unsupported read-only op (paper.outline) translates unknown-op notFound to unsupported upgrade hint.
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Version:  "0.2.1",
	}, []string{"--runtime-dir", rtDir, "paper", "outline", "--id", "p1"})
	if code != 2 || !strings.Contains(stderr.String(), "not supported by desktop daemon 0.1.5") {
		t.Fatalf("unknown op across desktop version: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	// 3. Desktop version-mismatch warning prints at most once under --all-libraries (Fable M5).
	stdout.Reset()
	stderr.Reset()
	srv2Dir := t.TempDir()
	srv2, err := daemon.NewServer(daemon.ServerOptions{
		RuntimeDir:          srv2Dir,
		Version:             "0.1.5",
		Role:                daemon.RoleDesktop,
		DrainLinger:         -1,
		DisableFollowBinary: true,
		ReadyCheck:          func(context.Context) error { return nil },
		Invoker: daemon.InvokerFunc(func(_ context.Context, _ daemon.Caller, name string, _ []byte) ([]byte, error) {
			if name == "library.list" {
				return []byte(`{"libraries":[{"id":"l1","name":"default","current":true,"available":true},{"id":"l2","name":"second","current":false,"available":true}]}`), nil
			}
			return []byte(`{"data":[{"paperId":"p1","title":"Paper","score":1.0}],"total":1}`), nil
		}),
	})
	if err != nil {
		t.Fatalf("NewServer srv2: %v", err)
	}
	if err := srv2.Start(context.Background()); err != nil {
		t.Fatalf("srv2.Start: %v", err)
	}
	t.Cleanup(func() { _ = srv2.Stop(context.Background()) })

	code = cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Version:  "0.2.1",
	}, []string{"--runtime-dir", srv2Dir, "search", "diffusion", "--all-libraries", "--json"})
	if code != 0 {
		t.Fatalf("--all-libraries against mismatched desktop: code=%d err=%q", code, stderr.String())
	}
	if got := strings.Count(stderr.String(), "read-only compatibility mode"); got != 1 {
		t.Fatalf("expected compatibility warning once under --all-libraries, got %d: %q", got, stderr.String())
	}
}

func TestCLIAllLibrariesBudgetAndSearchFlagValidationAndWarnings(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	makeHits := func(prefix string, n int) []map[string]any {
		out := make([]map[string]any, n)
		for i := 0; i < n; i++ {
			out[i] = map[string]any{
				"paperId":  prefix + string(rune('a'+i)),
				"title":    strings.Repeat("Long Academic Paper Title ", 4),
				"score":    float64(10 - i),
				"snippets": []map[string]any{{"text": strings.Repeat("snippet text ", 15)}},
			}
		}
		return out
	}

	// Test both 1-library (reproducing Astra P1 exact scenario) and 2-library cases.
	for _, numLibs := range []int{1, 2} {
		inv := cli.InvokerFunc(func(_ context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
			if name == "library.list" {
				if numLibs == 1 {
					return []byte(`{"libraries":[{"id":"01a28f14-5ba0-73b5-98ec-4f4756a4b88b","name":"default","current":true,"available":true}]}`), nil
				}
				return []byte(`{"libraries":[{"id":"01a28f14-5ba0-73b5-98ec-4f4756a4b88b","name":"default","current":true,"available":true},{"id":"01a28f14-5ba0-73b5-98ec-4f4756a4b88c","name":"second","current":false,"available":true}]}`), nil
			}
			var in map[string]any
			_ = json.Unmarshal(raw, &in)
			if in["mode"] == "forest" {
				return json.Marshal(map[string]any{
					"data":  []any{},
					"total": 4,
					"forest": []map[string]any{
						{"paperId": caller.LibraryID + "-1", "title": strings.Repeat("Forest Paper ", 5), "score": 0.9, "nodes": []map[string]any{{"id": "s1", "title": "1 Intro", "snippet": map[string]any{"text": strings.Repeat("node text ", 20)}}}},
						{"paperId": caller.LibraryID + "-2", "title": strings.Repeat("Forest Paper ", 5), "score": 0.8, "nodes": []map[string]any{{"id": "s2", "title": "2 Method", "snippet": map[string]any{"text": strings.Repeat("node text ", 20)}}}},
					},
				})
			}
			return json.Marshal(map[string]any{
				"data":  makeHits(caller.LibraryID+"-", 4),
				"total": 4,
			})
		})

		for _, tc := range []struct {
			name     string
			args     []string
			maxBytes int
		}{
			{"papers_budget", []string{"search", "diffusion", "--all-libraries", "--max-bytes", "650", "--json"}, 650},
			{"forest_budget", []string{"search", "diffusion", "--all-libraries", "--mode", "forest", "--max-bytes", "550", "--json"}, 550},
		} {
			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), cli.Options{
				Registry: reg, Invoker: inv, Stdout: &stdout, Stderr: &stderr, Version: "0.2.1",
			}, tc.args)
			if code != 0 {
				t.Fatalf("libs=%d %s failed: code=%d err=%q", numLibs, tc.name, code, stderr.String())
			}
			trimmed := bytes.TrimSpace(stdout.Bytes())
			if len(trimmed) > tc.maxBytes {
				t.Fatalf("libs=%d %s exceeded maxBytes: got %d > %d", numLibs, tc.name, len(trimmed), tc.maxBytes)
			}
			if !strings.Contains(string(trimmed), "truncatedByBudget") {
				t.Fatalf("libs=%d %s missing truncatedByBudget warning: %s", numLibs, tc.name, trimmed)
			}
		}
	}

	// Fable M3: `armari search` with search flags but no query returns error instead of silently printing help.
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Invoker: cli.InvokerFunc(func(_ context.Context, _ op.Caller, _ string, _ []byte) ([]byte, error) {
			return nil, errs.New(errs.CodeInvalidArgument, "query or searches is required")
		}),
		Stdout: &stdout, Stderr: &stderr, Version: "0.2.1",
	}, []string{"search", "--filter", "venue:NeurIPS"})
	if code != 2 || !strings.Contains(stderr.String(), "query or searches is required") {
		t.Fatalf("search --filter without query expected exit 2, got code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	// Astra P3 + Fable M7: warning output must not print "<nil>" or Go "map[...]".
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Invoker: cli.InvokerFunc(func(_ context.Context, _ op.Caller, _ string, _ []byte) ([]byte, error) {
			return []byte(`{"matches":[],"scannedPapers":1,"truncated":true,"warnings":[{"code":"truncatedByBudget"},{"code":"semanticUnavailable","details":{"reason":"embedding disabled"}}]}`), nil
		}),
		Stdout: &stdout, Stderr: &stderr, Version: "0.2.1",
	}, []string{"paper", "grep", "p1", "--query", "x"})
	if code != 0 {
		t.Fatalf("warning render test exited %d: %s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "<nil>") || strings.Contains(stderr.String(), "map[") {
		t.Fatalf("warning stderr has raw Go formatting: %q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "warning [truncatedByBudget]\n") || !strings.Contains(stderr.String(), "warning [semanticUnavailable]: embedding disabled\n") {
		t.Fatalf("unexpected formatted warnings: %q", stderr.String())
	}
}

func TestCLIDryRunCannotBeClearedByFlag(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}
	invoked := false
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Version:  "1.0.0-test",
		Stdout:   &stdout,
		Stderr:   &stderr,
		Invoker: cli.InvokerFunc(func(context.Context, op.Caller, string, []byte) ([]byte, error) {
			invoked = true
			return []byte(`{}`), nil
		}),
	}, []string{"--no-input", "--dry-run", "library", "delete", "second", "--clear", "dryRun"})
	if code == 0 {
		t.Fatalf("expected non-zero exit when clearing dryRun, stdout=%s stderr=%s", stdout.String(), stderr.String())
	}
	if invoked {
		t.Fatal("destructive op must never be invoked when --clear dryRun is attempted")
	}
}

func TestCLIAllLibrariesPartialFailureWarnsAndContinues(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	brokenFails := true
	healthyFails := false
	inv := cli.InvokerFunc(func(_ context.Context, caller op.Caller, name string, _ []byte) ([]byte, error) {
		if name == "library.list" {
			return []byte(`{"libraries":[{"id":"lib-ok","name":"healthy","current":true,"available":true},{"id":"lib-bad","name":"broken","current":false,"available":true}]}`), nil
		}
		if caller.LibraryID == "lib-bad" && brokenFails {
			return nil, errs.New(errs.CodeSchemaMismatch, "corrupt index")
		}
		if caller.LibraryID == "lib-ok" && healthyFails {
			return nil, errs.New(errs.CodeUnavailable, "offline")
		}
		return []byte(`{"data":[{"paperId":"p-ok","title":"Healthy Paper","score":0.8}],"total":1}`), nil
	})

	// 1. One library fails -> partial results + structured warning, exit 0.
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Options{
		Registry: reg, Invoker: inv, Stdout: &stdout, Stderr: &stderr,
	}, []string{"search", "diffusion", "--all-libraries", "--json"})
	if code != 0 {
		t.Fatalf("partial failure expected exit 0, got %d: out=%s err=%s", code, stdout.String(), stderr.String())
	}
	var out struct {
		Data     []map[string]any `json:"data"`
		Warnings []struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"warnings"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode output: %v (%s)", err, stdout.String())
	}
	if len(out.Data) != 1 || out.Data[0]["paperId"] != "p-ok" {
		t.Fatalf("expected healthy library hit, got %+v", out.Data)
	}
	if len(out.Warnings) != 1 || out.Warnings[0].Code != string(errs.CodeSchemaMismatch) || out.Warnings[0].Details["library"] != "broken" {
		t.Fatalf("expected per-library schemaMismatch warning for broken, got %+v", out.Warnings)
	}

	// 2. Human mode prints warning on stderr alongside healthy result on stdout.
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry: reg, Invoker: inv, Stdout: &stdout, Stderr: &stderr,
	}, []string{"search", "diffusion", "--all-libraries"})
	if code != 0 {
		t.Fatalf("human partial failure expected exit 0, got %d: err=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Healthy Paper") {
		t.Fatalf("expected healthy paper in stdout, got %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "schemaMismatch") || !strings.Contains(stderr.String(), "broken") {
		t.Fatalf("expected broken library warning on stderr, got %q", stderr.String())
	}

	// 3. All libraries fail -> fails with non-zero exit code and empty stdout.
	healthyFails = true
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry: reg, Invoker: inv, Stdout: &stdout, Stderr: &stderr,
	}, []string{"search", "diffusion", "--all-libraries", "--json"})
	if code == 0 || stdout.Len() != 0 {
		t.Fatalf("all libraries failing expected non-zero exit and empty stdout, got code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestCLIAllLibrariesRankInterleaveIgnoresRawScoreSkew(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	inv := cli.InvokerFunc(func(_ context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
		if name == "library.list" {
			return []byte(`{"libraries":[{"id":"lib-small","name":"small","current":true,"available":true},{"id":"lib-skewed","name":"skewed","current":false,"available":true}]}`), nil
		}
		var in map[string]any
		_ = json.Unmarshal(raw, &in)
		if in["mode"] == "forest" {
			if caller.LibraryID == "lib-small" {
				return []byte(`{"data":[],"forest":[{"paperId":"s0","title":"Small Best","score":0.2,"nodes":[]},{"paperId":"s1","title":"Small Second","score":0.1,"nodes":[]}],"total":2}`), nil
			}
			return []byte(`{"data":[],"forest":[{"paperId":"k0","title":"Skewed Best","score":90.0,"nodes":[]},{"paperId":"k1","title":"Skewed Second","score":80.0,"nodes":[]},{"paperId":"k2","title":"Skewed Third","score":70.0,"nodes":[]}],"total":3}`), nil
		}
		if caller.LibraryID == "lib-small" {
			return []byte(`{"data":[{"paperId":"s0","title":"Small Best","score":0.2},{"paperId":"s1","title":"Small Second","score":0.1}],"total":2}`), nil
		}
		return []byte(`{"data":[{"paperId":"k0","title":"Skewed Best","score":90.0},{"paperId":"k1","title":"Skewed Second","score":80.0},{"paperId":"k2","title":"Skewed Third","score":70.0}],"total":3}`), nil
	})

	// Rank-0 hits from both libraries (k0, s0) must precede rank-1 hit (k1) despite raw score skew.
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Options{
		Registry: reg, Invoker: inv, Stdout: &stdout, Stderr: &stderr,
	}, []string{"search", "diffusion", "--all-libraries", "--limit", "3", "--json"})
	if code != 0 {
		t.Fatalf("search --all-libraries exited %d: %s", code, stderr.String())
	}
	var out struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if len(out.Data) != 3 {
		t.Fatalf("expected 3 hits, got %d: %+v", len(out.Data), out.Data)
	}
	topTwo := map[string]bool{
		out.Data[0]["paperId"].(string): true,
		out.Data[1]["paperId"].(string): true,
	}
	if !topTwo["k0"] || !topTwo["s0"] {
		t.Fatalf("expected rank-0 hits k0 and s0 in top 2 despite raw score skew, got %+v", out.Data)
	}
	if out.Data[2]["paperId"] != "k1" && out.Data[2]["paperId"] != "s1" {
		t.Fatalf("expected rank-1 hit at index 2, got %+v", out.Data)
	}

	// Same rank-interleave guarantee in forest mode.
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry: reg, Invoker: inv, Stdout: &stdout, Stderr: &stderr,
	}, []string{"search", "diffusion", "--all-libraries", "--mode", "forest", "--limit", "3", "--json"})
	if code != 0 {
		t.Fatalf("forest --all-libraries exited %d: %s", code, stderr.String())
	}
	var forestOut struct {
		Forest []map[string]any `json:"forest"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &forestOut); err != nil {
		t.Fatalf("decode forest output: %v", err)
	}
	if len(forestOut.Forest) != 3 {
		t.Fatalf("expected 3 forest papers, got %d", len(forestOut.Forest))
	}
	forestTopTwo := map[string]bool{
		forestOut.Forest[0]["paperId"].(string): true,
		forestOut.Forest[1]["paperId"].(string): true,
	}
	if !forestTopTwo["k0"] || !forestTopTwo["s0"] {
		t.Fatalf("expected rank-0 forest papers k0 and s0 in top 2, got %+v", forestOut.Forest)
	}
}

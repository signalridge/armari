package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/testkit"
	"github.com/signalridge/armari/internal/transport/cli"
)

func TestCLIJobWaitPositionalIDsTimeoutNDJSONAndExitCodes(t *testing.T) {
	ctx := context.Background()
	seeded := testkit.VisibilityFixture(t)
	bus := event.NewBus(event.Options{})

	s, err := sched.Open(ctx, sched.Config{
		Writer:            seeded.DB.Writer(),
		Reader:            seeded.DB.Reader(),
		WithTx:            seeded.DB.WithTx,
		FetchPollInterval: 5 * time.Millisecond,
		FetchCooldown:     2 * time.Millisecond,
		CoalesceWindow:    5 * time.Millisecond,
		TestOnly:          true,
	})
	if err != nil {
		t.Fatalf("sched.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background()) })

	var (
		mu       sync.Mutex
		failKind = map[string]bool{}
		blockCh  = make(chan struct{})
	)
	if err := sched.Register(s, river.WorkFunc(func(wctx context.Context, j *river.Job[pipeline.ExtractJobArgs]) error {
		mu.Lock()
		shouldFail := failKind[j.Args.SchemaID]
		mu.Unlock()
		if j.Args.SchemaID == "slow" {
			select {
			case <-blockCh:
			case <-wctx.Done():
				return wctx.Err()
			}
		}
		if j.Args.SchemaID == "skip" {
			return sched.SkipError("offline mode")
		}
		if j.Args.SchemaID == "fail_perm" {
			return sched.PermanentError(errs.New(errs.CodeInternal, "permanent extract failure"))
		}
		if shouldFail {
			return river.JobCancel(errs.New(errs.CodeInternal, "extract failed"))
		}
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		select {
		case <-blockCh:
		default:
			close(blockCh)
		}
	})

	jb := &ops.SchedJobBackend{Sched: s}
	reg := op.NewRegistry()
	if err := ops.RegisterJobs(reg, ops.JobDeps{
		Jobs:      jb,
		DB:        seeded.DB,
		Bus:       bus,
		ShortWait: 5 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}

	exec := func(runCtx context.Context, args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(runCtx, cli.Options{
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

	paperID := seeded.Papers[0].Paper.ID
	paper2ID := seeded.Papers[1].Paper.ID

	// 1. Multiple positional job IDs succeed (including skipped normal completion) -> exit 0, _end.status="done".
	j1, err := jb.EnqueueJob(ctx, ops.EnqueueJobInput{
		Kind: "extract", PaperID: paperID, Payload: json.RawMessage(`{"paper_id":"` + paperID + `","schema_id":"ok1"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	j2, err := jb.EnqueueJob(ctx, ops.EnqueueJobInput{
		Kind: "extract", PaperID: paperID, Payload: json.RawMessage(`{"paper_id":"` + paperID + `","schema_id":"skip"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	code, out, errOut := exec(ctx, "job", "wait", j1.ID, j2.ID, "--timeout", "30s", "--json")
	if code != 0 {
		t.Fatalf("job wait positional done+skipped exited %d: out=%s err=%s", code, out, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 3 {
		t.Fatalf("expected >=3 NDJSON lines for 2 jobs + _end, got %q", out)
	}
	var endLine struct {
		End struct {
			Status string `json:"status"`
			Count  int    `json:"count"`
			Error  string `json:"error"`
		} `json:"_end"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &endLine); err != nil || endLine.End.Status != "done" || endLine.End.Count < 2 {
		t.Fatalf("unexpected _end record: %s (%v)", lines[len(lines)-1], err)
	}

	// 1b. Standalone skipped job and `--all` before any failed jobs exit 0.
	code, out, errOut = exec(ctx, "job", "wait", j2.ID, "--timeout", "30s", "--json")
	if code != 0 || !strings.Contains(out, `"status":"skipped"`) {
		t.Fatalf("job wait on skipped job expected exit 0 with skipped line, got %d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = exec(ctx, "job", "wait", "--all", "--timeout", "30s", "--json")
	if code != 0 {
		t.Fatalf("job wait --all on done+skipped exited %d: out=%s err=%s", code, out, errOut)
	}

	// 1c. Partial stdout must remain empty when a positional job ID does not exist (exit 4 notFound).
	code, out, errOut = exec(ctx, "job", "wait", j1.ID, "river:999999", "--timeout", "30s", "--json")
	if code != 4 || out != "" || !strings.Contains(errOut, "notFound") {
		t.Fatalf("job wait with missing second ID expected exit 4 and empty stdout, got code=%d out=%q err=%s", code, out, errOut)
	}

	// 2. Permanent failed job -> exit 7, _end.status="failed"; canceled job -> exit 7, _end.status="canceled".
	jPermFail, err := jb.EnqueueJob(ctx, ops.EnqueueJobInput{
		Kind: "extract", PaperID: paper2ID, Payload: json.RawMessage(`{"paper_id":"` + paper2ID + `","schema_id":"fail_perm"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	code, out, errOut = exec(ctx, "job", "wait", jPermFail.ID, "--timeout", "30s", "--json")
	if code != 7 {
		t.Fatalf("job wait on failed job expected exit 7, got %d (out=%s err=%s)", code, out, errOut)
	}
	permLines := strings.Split(strings.TrimSpace(out), "\n")
	if len(permLines) < 2 || !strings.Contains(permLines[len(permLines)-1], `"_end"`) || !strings.Contains(permLines[len(permLines)-1], `"failed"`) {
		t.Fatalf("expected NDJSON _end failed on failed job, got %q", out)
	}

	// 2b. `--paper <id>` on already-failed job still sees failure and exits 1.
	code, out, errOut = exec(ctx, "job", "wait", "--paper", paper2ID, "--timeout", "30s", "--json")
	if code != 7 || !strings.Contains(out, jPermFail.ID) || !strings.Contains(out, `"failed"`) {
		t.Fatalf("job wait --paper on already-failed job expected exit 7 with failed record, got code=%d out=%s err=%s", code, out, errOut)
	}

	// 2. Failed job -> exit 7 (CodeInternal), NDJSON ends with _end.status="failed".
	mu.Lock()
	failKind["bad"] = true
	mu.Unlock()
	jFail, err := jb.EnqueueJob(ctx, ops.EnqueueJobInput{
		Kind: "extract", PaperID: paperID, Payload: json.RawMessage(`{"paper_id":"` + paperID + `","schema_id":"bad"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	code, out, errOut = exec(ctx, "job", "wait", jFail.ID, "--timeout", "30s", "--json")
	if code != 7 {
		t.Fatalf("job wait on failed job expected exit 7, got %d (out=%s err=%s)", code, out, errOut)
	}
	failLines := strings.Split(strings.TrimSpace(out), "\n")
	if len(failLines) < 2 || !strings.Contains(failLines[len(failLines)-1], `"_end"`) || !strings.Contains(failLines[len(failLines)-1], `"canceled"`) {
		t.Fatalf("expected NDJSON _end canceled on canceled job, got %q", out)
	}

	// 3. Timeout on slow running job -> exit 6 (CodeTimeout), NDJSON ends with _end.status="timeout".
	jSlow, err := jb.EnqueueJob(ctx, ops.EnqueueJobInput{
		Kind: "extract", PaperID: paperID, Payload: json.RawMessage(`{"paper_id":"` + paperID + `","schema_id":"slow"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	code, out, errOut = exec(ctx, "job", "wait", jSlow.ID, "--timeout", "2s", "--json")
	if code != 6 {
		t.Fatalf("job wait timeout expected exit 6, got %d (out=%s err=%s)", code, out, errOut)
	}
	toLines := strings.Split(strings.TrimSpace(out), "\n")
	if len(toLines) < 2 || !strings.Contains(toLines[len(toLines)-1], `"_end"`) || !strings.Contains(toLines[len(toLines)-1], `"timeout"`) {
		t.Fatalf("expected NDJSON _end timeout, got %q", out)
	}

	// 4. Caller cancel (Ctrl-C) -> exit 130, NDJSON _end.status="canceled", job NOT canceled on server (M-I-30).
	waitCtx, cancelWait := context.WithCancel(ctx)
	defer cancelWait()
	var (
		cOut, cErr   bytes.Buffer
		firstWritten sync.Once
	)
	sigWriter := notifyFirstWriteWriter{
		w: &cOut,
		onWrite: func() {
			firstWritten.Do(func() {
				time.AfterFunc(30*time.Millisecond, cancelWait)
			})
		},
	}
	code = cli.Run(waitCtx, cli.Options{
		Registry: reg,
		Stdout:   sigWriter,
		Stderr:   &cErr,
		Invoker: cli.InvokerFunc(func(c context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
			res, err := reg.Invoke(c, caller, name, raw)
			if err != nil {
				return nil, err
			}
			return res.JSON, nil
		}),
	}, []string{"job", "wait", jSlow.ID, "--timeout", "30s", "--json"})
	out = cOut.String()
	errOut = cErr.String()
	if code != 130 {
		t.Fatalf("job wait canceled expected exit 130, got %d (out=%s err=%s)", code, out, errOut)
	}
	cancelLines := strings.Split(strings.TrimSpace(out), "\n")
	if len(cancelLines) < 2 || !strings.Contains(cancelLines[len(cancelLines)-1], `"_end"`) || !strings.Contains(cancelLines[len(cancelLines)-1], `"canceled"`) {
		t.Fatalf("expected NDJSON _end canceled, got %q", out)
	}
	stillJob, gerr := jb.GetJob(ctx, jSlow.ID, false, false)
	if gerr != nil || stillJob.Status == "canceled" {
		t.Fatalf("Ctrl-C must not cancel background job on server, got %+v err=%v", stillJob, gerr)
	}

	// 5. Release slow job and verify `job wait --paper <paperID>` completes with exit 0.
	close(blockCh)
	code, out, errOut = exec(ctx, "job", "wait", "--paper", paperID, "--timeout", "30s", "--json")
	if code != 0 {
		t.Fatalf("job wait --paper exited %d: out=%s err=%s", code, out, errOut)
	}

	// 6. Real nested JobGetOut (`{"job":{"status":"done"}}`) works with `--wait` on LongRunning op.
	reg2 := op.NewRegistry()
	var getCalls atomic.Int32
	if err := op.Register(reg2, op.Spec{
		Name:        "task.run",
		Surfaces:    op.Surfaces{CLI: op.On(), MCP: op.On(), Desktop: op.On(), HTTP: op.On()},
		MCPTool:     "run_task",
		Effect:      op.EffectWrite,
		LongRunning: true,
		ShortWait:   5 * time.Millisecond,
	}, func(_ context.Context, _ op.Caller, _ struct{}) (op.JobRef, error) {
		return op.JobRef{JobID: "river:99", Status: "running"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := op.Register(reg2, op.Spec{
		Name:     "job.get",
		Surfaces: op.Surfaces{CLI: op.On(), MCP: op.On(), Desktop: op.On(), HTTP: op.On()},
		MCPTool:  "get_job",
		Effect:   op.EffectRead,
	}, func(_ context.Context, _ op.Caller, in ops.JobGetIn) (map[string]any, error) {
		st := "running"
		if getCalls.Add(1) >= 2 {
			st = "done"
		}
		return map[string]any{"job": map[string]any{"id": in.ID, "kind": "extract", "status": st}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	var wOut, wErr bytes.Buffer
	wCode := cli.Run(ctx, cli.Options{
		Registry: reg2,
		Stdout:   &wOut,
		Stderr:   &wErr,
		Invoker: cli.InvokerFunc(func(c context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
			res, err := reg2.Invoke(c, caller, name, raw)
			if err != nil {
				return nil, err
			}
			return res.JSON, nil
		}),
	}, []string{"task", "run", "--wait", "--json"})
	if wCode != 0 {
		t.Fatalf("--wait with nested JobGetOut exited %d: out=%s err=%s", wCode, wOut.String(), wErr.String())
	}

	// 7. --wait on a job that ends failed or canceled exits 7, like `job wait` (spec §21.4).
	for _, terminal := range []string{"failed", "canceled"} {
		regT := op.NewRegistry()
		if err := op.Register(regT, op.Spec{
			Name:        "task.run",
			Surfaces:    op.Surfaces{CLI: op.On(), MCP: op.On(), Desktop: op.On(), HTTP: op.On()},
			MCPTool:     "run_task",
			Effect:      op.EffectWrite,
			LongRunning: true,
			ShortWait:   5 * time.Millisecond,
		}, func(_ context.Context, _ op.Caller, _ struct{}) (op.JobRef, error) {
			return op.JobRef{JobID: "river:98", Status: "running"}, nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := op.Register(regT, op.Spec{
			Name:     "job.get",
			Surfaces: op.Surfaces{CLI: op.On(), MCP: op.On(), Desktop: op.On(), HTTP: op.On()},
			MCPTool:  "get_job",
			Effect:   op.EffectRead,
		}, func(_ context.Context, _ op.Caller, in ops.JobGetIn) (map[string]any, error) {
			return map[string]any{"job": map[string]any{"id": in.ID, "kind": "extract", "status": terminal}}, nil
		}); err != nil {
			t.Fatal(err)
		}
		var tOut, tErr bytes.Buffer
		tCode := cli.Run(ctx, cli.Options{
			Registry: regT,
			Stdout:   &tOut,
			Stderr:   &tErr,
			Invoker: cli.InvokerFunc(func(c context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
				res, err := regT.Invoke(c, caller, name, raw)
				if err != nil {
					return nil, err
				}
				return res.JSON, nil
			}),
		}, []string{"task", "run", "--wait", "--json"})
		if tCode != 7 {
			t.Fatalf("--wait on %s job expected exit 7, got %d: out=%s err=%s", terminal, tCode, tOut.String(), tErr.String())
		}
	}
}

type notifyFirstWriteWriter struct {
	w       io.Writer
	onWrite func()
}

func (n notifyFirstWriteWriter) Write(p []byte) (int, error) {
	if len(p) > 0 && n.onWrite != nil {
		n.onWrite()
	}
	return n.w.Write(p)
}

func TestCLIWaitFlagSharesJobWaitSemanticsAndDedups(t *testing.T) {
	reg := op.NewRegistry()
	var getCalls atomic.Int32
	var waitCalls atomic.Int32
	jobStatus := "running"
	jobErr := ""

	if err := op.Register(reg, op.Spec{
		Name:        "task.run",
		Surfaces:    op.Surfaces{CLI: op.On(), MCP: op.On(), Desktop: op.On(), HTTP: op.On()},
		MCPTool:     "run_task",
		Effect:      op.EffectWrite,
		LongRunning: true,
		ShortWait:   5 * time.Millisecond,
	}, func(_ context.Context, _ op.Caller, _ struct{}) (op.JobRef, error) {
		return op.JobRef{JobID: "river:42", Status: "running"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := op.Register(reg, op.Spec{
		Name:     "job.get",
		Surfaces: op.Surfaces{CLI: op.On(), MCP: op.On(), Desktop: op.On(), HTTP: op.On()},
		MCPTool:  "get_job",
		Effect:   op.EffectRead,
	}, func(_ context.Context, _ op.Caller, in ops.JobGetIn) (map[string]any, error) {
		n := getCalls.Add(1)
		st := jobStatus
		if st == "running" && n >= 3 {
			st = "done"
		}
		m := map[string]any{"id": in.ID, "kind": "extract", "status": st}
		if jobErr != "" {
			m["error"] = jobErr
		}
		return map[string]any{"job": m}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := op.Register(reg, op.Spec{
		Name:     "job.wait",
		Surfaces: op.Surfaces{CLI: op.On(), MCP: op.On(), Desktop: op.On(), HTTP: op.On()},
		MCPTool:  "wait_job",
		Effect:   op.EffectRead,
	}, func(_ context.Context, _ op.Caller, in ops.JobWaitIn) (map[string]any, error) {
		waitCalls.Add(1)
		return map[string]any{"jobs": []map[string]any{{"id": "river:42", "kind": "extract", "status": "running"}}}, nil
	}); err != nil {
		t.Fatal(err)
	}

	invoke := cli.InvokerFunc(func(c context.Context, caller op.Caller, name string, raw []byte) ([]byte, error) {
		res, err := reg.Invoke(c, caller, name, raw)
		if err != nil {
			return nil, err
		}
		return res.JSON, nil
	})

	// 1. --wait delegates to job.wait and deduplicates identical status polls.
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Invoker:  invoke,
		Stdout:   &stdout,
		Stderr:   &stderr,
	}, []string{"task", "run", "--wait", "--json"})
	if code != 0 {
		t.Fatalf("task run --wait --json exited %d: out=%s err=%s", code, stdout.String(), stderr.String())
	}
	if waitCalls.Load() == 0 {
		t.Fatal("expected --wait to use job.wait when registered instead of 100ms job.get polling")
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 deduplicated NDJSON lines (initial running, done, _end), got %d: %q", len(lines), stdout.String())
	}
	var endLine struct {
		End struct {
			Status string `json:"status"`
			Count  int    `json:"count"`
		} `json:"_end"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &endLine); err != nil || endLine.End.Status != "done" || endLine.End.Count != 2 {
		t.Fatalf("unexpected _end record %q (err=%v)", lines[2], err)
	}

	// 2. --wait shares job.wait failure detail formatting on failed job.
	jobStatus = "failed"
	jobErr = "boom"
	getCalls.Store(0)
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry: reg,
		Invoker:  invoke,
		Stdout:   &stdout,
		Stderr:   &stderr,
	}, []string{"task", "run", "--wait", "--json"})
	if code != 7 {
		t.Fatalf("failed job --wait expected exit 7, got %d: out=%s err=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "boom") {
		t.Fatalf("expected failure error detail in stderr, got %q", stderr.String())
	}
}

func TestCLIQuietPreservesStdoutAndSilencesDiagnostics(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}
	var polls atomic.Int32
	invoke := cli.InvokerFunc(func(_ context.Context, _ op.Caller, name string, _ []byte) ([]byte, error) {
		switch name {
		case "paper.get":
			return json.Marshal(map[string]any{
				"id":       "p1",
				"title":    "Quiet Preserves Result",
				"warnings": []map[string]any{{"code": "semanticUnavailable", "details": map[string]any{"reason": "disabled"}}},
			})
		case "job.get":
			st := "running"
			if polls.Add(1) >= 2 {
				st = "done"
			}
			return json.Marshal(map[string]any{"job": map[string]any{"id": "j1", "kind": "parse", "status": st}})
		case "job.wait":
			return json.Marshal(map[string]any{"jobs": []map[string]any{{"id": "j1", "kind": "parse", "status": "done"}}})
		case "setting.get":
			return json.Marshal(map[string]any{"revision": "rev1", "key": "ui.theme", "value": "dark"})
		default:
			return []byte(`{}`), nil
		}
	})

	// 1. paper get -q prints business data on stdout and silences stderr warnings.
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Options{
		Registry: reg, Invoker: invoke, Stdout: &stdout, Stderr: &stderr,
	}, []string{"paper", "get", "p1", "-q"})
	if code != 0 {
		t.Fatalf("paper get -q exited %d: err=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Quiet Preserves Result") {
		t.Fatalf("paper get -q discarded stdout business data: %q", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("paper get -q expected empty stderr warnings, got %q", stderr.String())
	}

	// 2. job wait j1 -q prints final job table on stdout and silences stderr progress lines.
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry: reg, Invoker: invoke, Stdout: &stdout, Stderr: &stderr,
	}, []string{"job", "wait", "j1", "-q"})
	if code != 0 {
		t.Fatalf("job wait j1 -q exited %d: err=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "j1") || !strings.Contains(stdout.String(), "done") {
		t.Fatalf("job wait j1 -q discarded final stdout table: %q", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("job wait j1 -q expected empty stderr progress, got %q", stderr.String())
	}

	// 3. config get -q prints config value on stdout.
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), cli.Options{
		Registry: reg, Invoker: invoke, Stdout: &stdout, Stderr: &stderr,
	}, []string{"config", "get", "ui.theme", "-q"})
	if code != 0 {
		t.Fatalf("config get -q exited %d: err=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "dark") {
		t.Fatalf("config get -q discarded stdout result: %q", stdout.String())
	}
}

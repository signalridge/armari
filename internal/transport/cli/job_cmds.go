package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
)

type cliJobSnapshot struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	PaperID    string `json:"paperId,omitempty"`
	Status     string `json:"status"`
	Priority   int    `json:"priority"`
	Attempts   int    `json:"attempts"`
	Error      string `json:"error,omitempty"`
	ErrorClass string `json:"errorClass,omitempty"`
	CreatedAt  int64  `json:"createdAt"`
	StartedAt  *int64 `json:"startedAt,omitempty"`
	FinishedAt *int64 `json:"finishedAt,omitempty"`
}

func buildJobWaitCommand(entry *op.Operation, opts Options, flags *GlobalFlags) *cobra.Command {
	var (
		idFlag      string
		idsFlag     []string
		paperFlag   string
		allFlag     bool
		timeoutFlag time.Duration
		timeoutMs   int64
		rawInput    string
	)

	cmd := &cobra.Command{
		Use:   "wait [id...]",
		Short: entry.Spec.Description,
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateExplicitConfigFile(flags); err != nil {
				return err
			}
			if flags.DryRun {
				return errs.New(errs.CodeUnsupported, `operation "job.wait" does not support dryRun`).
					WithCommitState(errs.CommitNotCommitted)
			}

			var in struct {
				ID        string       `json:"id,omitzero"`
				IDs       []string     `json:"ids,omitzero"`
				Paper     *op.Selector `json:"paper,omitzero"`
				All       bool         `json:"all,omitzero"`
				TimeoutMs int          `json:"timeoutMs,omitzero"`
			}
			if strings.TrimSpace(rawInput) != "" {
				rawBytes, err := readInputSpec(rawInput, opts.Stdin)
				if err != nil {
					return err
				}
				if err := op.Unmarshal(rawBytes, &in); err != nil {
					return errs.Wrap(errs.CodeInvalidArgument, "invalid --input JSON for job.wait", err)
				}
			}

			seenIDs := make(map[string]bool)
			var targetIDs []string
			addID := func(raw string) {
				if id := strings.TrimSpace(raw); id != "" && !seenIDs[id] {
					seenIDs[id] = true
					targetIDs = append(targetIDs, id)
				}
			}
			for _, a := range args {
				addID(a)
			}
			addID(in.ID)
			if cmd.Flags().Changed("id") {
				addID(idFlag)
			}
			for _, id := range in.IDs {
				addID(id)
			}
			if cmd.Flags().Changed("ids") {
				for _, id := range idsFlag {
					addID(id)
				}
			}

			paperSel := in.Paper
			if cmd.Flags().Changed("paper") {
				parsed, err := op.ParseSelectorCLI(paperFlag)
				if err != nil {
					return err
				}
				paperSel = &parsed
			}

			useAll := in.All
			if cmd.Flags().Changed("all") {
				useAll = allFlag
			}

			if len(targetIDs) == 0 && paperSel == nil && !useAll {
				return errs.New(errs.CodeInvalidArgument, "specify job <id>..., --paper, or --all")
			}

			if timeoutFlag < 0 || timeoutMs < 0 || in.TimeoutMs < 0 {
				return errs.New(errs.CodeInvalidArgument, "timeout must be >= 0")
			}
			timeout := timeoutFlag
			if timeout == 0 && cmd.Flags().Changed("timeout-ms") {
				timeout = time.Duration(timeoutMs) * time.Millisecond
			} else if timeout == 0 && in.TimeoutMs > 0 {
				timeout = time.Duration(in.TimeoutMs) * time.Millisecond
			}

			return runJobWaitStream(cmd.Context(), opts, flags, targetIDs, paperSel, useAll, timeout)
		},
	}

	f := cmd.Flags()
	f.StringVar(&rawInput, "input", "", "raw JSON input payload (or @file, or - for stdin)")
	f.StringVar(&idFlag, "id", "", "single job ID to await")
	f.StringSliceVar(&idsFlag, "ids", nil, "multiple job IDs to await")
	f.StringVar(&paperFlag, "paper", "", "paper selector shorthand (doi:, arxiv:, @key, sha256:, or id)")
	f.BoolVar(&allFlag, "all", false, "await all currently visible active jobs")
	f.DurationVar(&timeoutFlag, "timeout", 0, "maximum duration to wait (e.g. 5s, 2m)")
	f.Int64Var(&timeoutMs, "timeout-ms", 0, "maximum wait duration in milliseconds")
	return cmd
}

func runJobWaitStream(
	ctx context.Context,
	opts Options,
	flags *GlobalFlags,
	targetIDs []string,
	paperSel *op.Selector,
	useAll bool,
	timeout time.Duration,
) error {
	return runJobWaitStreamWithInitial(ctx, opts, flags, targetIDs, paperSel, useAll, timeout, nil)
}

func runJobWaitStreamWithInitial(
	ctx context.Context,
	opts Options,
	flags *GlobalFlags,
	targetIDs []string,
	paperSel *op.Selector,
	useAll bool,
	timeout time.Duration,
	initialRef *op.JobRef,
) error {
	caller := newCLICaller(flags)
	waitCtx := ctx
	var cancel context.CancelFunc
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	trackedOrder := append([]string(nil), targetIDs...)
	trackedMap := make(map[string]cliJobSnapshot)
	lastSig := make(map[string]string)
	count := 0

	emitJob := func(j cliJobSnapshot) {
		if _, ok := trackedMap[j.ID]; !ok {
			if !slices.Contains(trackedOrder, j.ID) {
				trackedOrder = append(trackedOrder, j.ID)
			}
		}
		trackedMap[j.ID] = j
		sig := fmt.Sprintf("%s|%d|%s", j.Status, j.Attempts, j.Error)
		if lastSig[j.ID] == sig {
			return
		}
		lastSig[j.ID] = sig
		count++
		if flags != nil && flags.JSON {
			b, _ := op.Marshal(j)
			_, _ = opts.Stdout.Write(append(b, '\n'))
		} else if flags == nil || !flags.Quiet {
			if j.Kind != "" {
				_, _ = fmt.Fprintf(opts.Stderr, "job %s (%s): %s\n", j.ID, j.Kind, j.Status)
			} else {
				_, _ = fmt.Fprintf(opts.Stderr, "job %s: %s\n", j.ID, j.Status)
			}
		}
	}

	emitEnd := func(status, errMsg string) {
		if flags == nil || !flags.JSON {
			return
		}
		endObj := map[string]any{
			"status": status,
			"count":  count,
		}
		if errMsg != "" {
			endObj["error"] = errMsg
		}
		endLine, _ := op.Marshal(map[string]any{"_end": endObj})
		_, _ = opts.Stdout.Write(append(endLine, '\n'))
	}

	if initialRef != nil {
		if !slices.Contains(trackedOrder, initialRef.JobID) {
			trackedOrder = append(trackedOrder, initialRef.JobID)
		}
		lastSig[initialRef.JobID] = fmt.Sprintf("%s|0|", initialRef.Status)
		count = 1
		if flags != nil && flags.JSON {
			b, _ := op.Marshal(initialRef)
			_, _ = opts.Stdout.Write(append(b, '\n'))
		} else if flags == nil || !flags.Quiet {
			_, _ = fmt.Fprintf(opts.Stderr, "job %s: %s\n", initialRef.JobID, initialRef.Status)
		}
		if _, hasJobGet := opts.Registry.Get("job.get"); !hasJobGet {
			emitEnd("error", "job.get operation is not available")
			return errs.New(errs.CodeUnavailable, "cannot wait for job: job.get operation is not registered")
		}
	}

	classifyWaitErr := func(err error) error {
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
			if count > 0 {
				emitEnd("canceled", "canceled")
			}
			return errs.Wrap(errs.CodeCanceled, "stopped waiting (jobs continue in background)", err)
		}
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			if count > 0 {
				emitEnd("timeout", "timeout")
			}
			return errs.Wrap(errs.CodeTimeout, "timed out waiting for job(s)", err)
		}
		e := errs.FromError(err)
		if count > 0 {
			emitEnd("error", e.Message)
		}
		return err
	}

	fetchExplicit := func(qCtx context.Context) (bool, error) {
		fetched := make([]cliJobSnapshot, 0, len(targetIDs))
		allTerminal := true
		for _, id := range targetIDs {
			req, _ := op.Marshal(map[string]any{"id": id})
			raw, err := opts.Invoker.Invoke(qCtx, caller, "job.get", req)
			if err != nil {
				return false, err
			}
			var out struct {
				Job cliJobSnapshot `json:"job"`
			}
			if err := json.Unmarshal(raw, &out); err != nil {
				return false, errs.Wrap(errs.CodeInternal, "decode job.get output", err)
			}
			snap := out.Job
			if snap.ID == "" && snap.Status == "" {
				if err := json.Unmarshal(raw, &snap); err != nil {
					return false, errs.Wrap(errs.CodeInternal, "decode job.get output", err)
				}
				if snap.ID == "" {
					snap.ID = id
				}
			}
			fetched = append(fetched, snap)
			if !isJobTerminal(snap.Status) {
				allTerminal = false
			}
		}
		for _, j := range fetched {
			emitJob(j)
		}
		return allTerminal, nil
	}

	fetchScope := func(qCtx context.Context) (bool, error) {
		reqMap := map[string]any{
			"statuses": []string{"queued", "running"},
			"page":     map[string]any{"limit": 200},
		}
		if paperSel != nil {
			reqMap["paper"] = paperSel
		}
		req, _ := op.Marshal(reqMap)
		raw, err := opts.Invoker.Invoke(qCtx, caller, "job.list", req)
		if err != nil {
			return false, err
		}
		var listOut struct {
			Data []cliJobSnapshot `json:"data"`
		}
		if err := json.Unmarshal(raw, &listOut); err != nil {
			return false, errs.Wrap(errs.CodeInternal, "decode job.list output", err)
		}
		toEmit := make([]cliJobSnapshot, 0, len(listOut.Data)+len(trackedOrder))
		activeSet := make(map[string]bool, len(listOut.Data))
		for _, j := range listOut.Data {
			activeSet[j.ID] = true
			toEmit = append(toEmit, j)
		}
		// Refresh any previously tracked jobs that are no longer active so their terminal states are emitted.
		for _, id := range trackedOrder {
			if activeSet[id] {
				continue
			}
			if cur, ok := trackedMap[id]; ok && isJobTerminal(cur.Status) {
				continue
			}
			getReq, _ := op.Marshal(map[string]any{"id": id})
			getRaw, gerr := opts.Invoker.Invoke(qCtx, caller, "job.get", getReq)
			if gerr != nil {
				return false, gerr
			}
			var gOut struct {
				Job cliJobSnapshot `json:"job"`
			}
			if err := json.Unmarshal(getRaw, &gOut); err != nil {
				return false, errs.Wrap(errs.CodeInternal, "decode job.get output", err)
			}
			toEmit = append(toEmit, gOut.Job)
		}
		// Match handleJobWait: if no active jobs remain and none were seen active yet, inspect
		// recent jobs in the requested scope so already-failed jobs are not reported as empty success.
		if len(listOut.Data) == 0 && len(trackedOrder) == 0 {
			histReqMap := map[string]any{
				"page": map[string]any{"limit": 50},
			}
			if paperSel != nil {
				histReqMap["paper"] = paperSel
			}
			histReq, _ := op.Marshal(histReqMap)
			histRaw, herr := opts.Invoker.Invoke(qCtx, caller, "job.list", histReq)
			if herr != nil {
				return false, herr
			}
			var histOut struct {
				Data []cliJobSnapshot `json:"data"`
			}
			if err := json.Unmarshal(histRaw, &histOut); err != nil {
				return false, errs.Wrap(errs.CodeInternal, "decode job.list output", err)
			}
			toEmit = append(toEmit, histOut.Data...)
		}
		for _, j := range toEmit {
			emitJob(j)
		}
		return len(listOut.Data) == 0, nil
	}

	snapshotAll := func(qCtx context.Context) (bool, error) {
		if len(targetIDs) > 0 {
			return fetchExplicit(qCtx)
		}
		return fetchScope(qCtx)
	}

	// Initial snapshot (before emitting anything, so immediate errors like notFound leave stdout empty).
	done, err := snapshotAll(waitCtx)
	if err != nil {
		return classifyWaitErr(err)
	}

	_, hasJobWaitOp := opts.Registry.Get("job.wait")
	for !done {
		if ctx.Err() != nil {
			return classifyWaitErr(ctx.Err())
		}
		if waitCtx.Err() != nil {
			return classifyWaitErr(waitCtx.Err())
		}

		if hasJobWaitOp {
			sliceMs := 2000
			if !deadline.IsZero() {
				rem := time.Until(deadline)
				if rem <= 0 {
					return classifyWaitErr(context.DeadlineExceeded)
				}
				if int(rem.Milliseconds()) < sliceMs {
					sliceMs = max(1, int(rem.Milliseconds()))
				}
			}
			waitReq := map[string]any{"timeoutMs": sliceMs}
			if len(targetIDs) > 0 {
				waitReq["ids"] = targetIDs
			} else if paperSel != nil {
				waitReq["paper"] = paperSel
			} else {
				waitReq["all"] = true
			}
			payload, _ := op.Marshal(waitReq)
			raw, werr := opts.Invoker.Invoke(waitCtx, caller, "job.wait", payload)
			if werr != nil {
				return classifyWaitErr(werr)
			}
			var wOut struct {
				Job       *cliJobSnapshot  `json:"job"`
				Jobs      []cliJobSnapshot `json:"jobs"`
				Completed bool             `json:"completed"`
			}
			if uerr := json.Unmarshal(raw, &wOut); uerr == nil {
				for _, j := range wOut.Jobs {
					emitJob(j)
				}
				if wOut.Job != nil {
					emitJob(*wOut.Job)
				}
			}
		} else {
			select {
			case <-ctx.Done():
				return classifyWaitErr(ctx.Err())
			case <-waitCtx.Done():
				return classifyWaitErr(waitCtx.Err())
			case <-time.After(50 * time.Millisecond):
			}
		}

		done, err = snapshotAll(waitCtx)
		if err != nil {
			return classifyWaitErr(err)
		}
	}

	// All awaited jobs are now terminal. Distinguish success vs failures (§21.4).
	type failureDetail struct {
		ID     string `json:"id"`
		Kind   string `json:"kind"`
		Status string `json:"status"`
		Error  string `json:"error,omitempty"`
	}
	var failures []failureDetail
	finalJobs := make([]any, 0, len(trackedOrder))
	for _, id := range trackedOrder {
		j, ok := trackedMap[id]
		if !ok {
			continue
		}
		rawJob, _ := op.Marshal(j)
		var m map[string]any
		_ = json.Unmarshal(rawJob, &m)
		if m != nil {
			finalJobs = append(finalJobs, m)
		}
		if !isJobSuccessStatus(j.Status) {
			failures = append(failures, failureDetail{
				ID:     j.ID,
				Kind:   j.Kind,
				Status: j.Status,
				Error:  j.Error,
			})
		}
	}

	if len(failures) > 0 {
		endStatus := "failed"
		allSame := true
		for _, f := range failures[1:] {
			if f.Status != failures[0].Status {
				allSame = false
				break
			}
		}
		if allSame && failures[0].Status == "canceled" {
			endStatus = failures[0].Status
		}
		var msg string
		if len(failures) == 1 {
			f := failures[0]
			msg = fmt.Sprintf("job %s (%s) ended with status %s", f.ID, f.Kind, f.Status)
			if f.Error != "" {
				msg += ": " + f.Error
			}
		} else {
			msg = fmt.Sprintf("%d jobs failed (first: %s %s)", len(failures), failures[0].ID, failures[0].Status)
		}
		emitEnd(endStatus, msg)
		return errs.JobNotSucceeded(errs.New(errs.CodeInternal, msg).WithDetail("failures", failures))
	}

	emitEnd("done", "")
	if flags == nil || !flags.JSON {
		return renderTable(opts.Stdout, finalJobs, nil)
	}
	return nil
}

func isJobTerminal(status string) bool {
	return status == "done" || status == "succeeded" || status == "completed" || status == "failed" || status == "canceled" || status == "skipped"
}

func isJobSuccessStatus(status string) bool {
	return status == "done" || status == "succeeded" || status == "completed" || status == "skipped"
}

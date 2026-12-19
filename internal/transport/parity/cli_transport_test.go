package parity_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/transport/cli"
)

func (h *parityHarness) invokeCLI(ctx context.Context, opName, inputJSON string, cliArgs []string) transportOutcome {
	noun, verb, ok := op.ParseName(opName)
	if !ok {
		h.t.Fatalf("invalid op name %q", opName)
	}
	args := []string{"--runtime-dir", h.rtDir, noun, verb}
	if len(cliArgs) > 0 {
		args = append(args, cliArgs...)
	} else {
		args = append(args, "--input", inputJSON)
	}
	args = append(args, "--yes", "--json")

	var stdout, stderr bytes.Buffer
	exitCode := cli.Run(ctx, cli.Options{
		Registry: h.reg,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Version:  "1.0.0",
	}, args)

	if exitCode != 0 {
		var errWrap struct {
			Error errs.Error `json:"error"`
		}
		if json.Unmarshal(stderr.Bytes(), &errWrap) == nil && errWrap.Error.Code != "" {
			return transportOutcome{
				surface:     "cli",
				errCode:     errWrap.Error.Code,
				commitState: errWrap.Error.CommitState,
				exitCode:    exitCode,
			}
		}
		return transportOutcome{
			surface:  "cli",
			errCode:  errs.CodeInternal,
			exitCode: exitCode,
		}
	}
	rawOut := stdout.Bytes()
	var binMIME string
	var binData []byte
	if entry, ok := h.reg.Get(opName); ok && entry.HasBinaryOutput() {
		var obj map[string]any
		if json.Unmarshal(rawOut, &obj) == nil && obj != nil {
			if b64, ok := obj["dataBase64"].(string); ok && b64 != "" {
				dec, decErr := base64.StdEncoding.DecodeString(b64)
				if decErr != nil {
					h.t.Fatalf("cli %s decode dataBase64: %v", opName, decErr)
				}
				binData = dec
				binMIME, _ = obj["mime"].(string)
				delete(obj, "dataBase64")
				if cleaned, mErr := json.Marshal(obj); mErr == nil {
					rawOut = cleaned
				}
			}
		}
	}
	bodyJSON := canonicalJSON(h.t, rawOut)
	if opName == "job.wait" {
		bodyJSON = normalizeCLIJobWaitNDJSON(h.t, inputJSON, stdout.Bytes())
	}
	return transportOutcome{
		surface:    "cli",
		ok:         true,
		bodyJSON:   bodyJSON,
		binaryMIME: binMIME,
		binaryData: binData,
		exitCode:   0,
	}
}

func normalizeCLIJobWaitNDJSON(t *testing.T, inputJSON string, raw []byte) string {
	t.Helper()
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) < 2 {
		t.Fatalf("cli job.wait expected NDJSON lines + _end, got %q", string(raw))
	}
	var end struct {
		End *struct {
			Status string `json:"status"`
			Count  int    `json:"count"`
			Error  string `json:"error"`
		} `json:"_end"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &end); err != nil || end.End == nil || (end.End.Status != "done" && end.End.Status != "skipped") {
		t.Fatalf("cli job.wait unexpected _end line %q (err=%v)", lines[len(lines)-1], err)
	}
	var jobs []map[string]any
	byID := map[string]int{}
	for _, line := range lines[:len(lines)-1] {
		var job map[string]any
		if err := json.Unmarshal([]byte(line), &job); err != nil {
			t.Fatalf("cli job.wait invalid NDJSON line %q: %v", line, err)
		}
		id, _ := job["id"].(string)
		if idx, exists := byID[id]; exists && id != "" {
			jobs[idx] = job
		} else {
			if id != "" {
				byID[id] = len(jobs)
			}
			jobs = append(jobs, job)
		}
	}
	var inObj struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(inputJSON), &inObj)
	out := map[string]any{
		"completed": true,
		"jobs":      jobs,
	}
	if len(jobs) == 1 && strings.TrimSpace(inObj.ID) != "" {
		out["job"] = jobs[0]
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal normalized job.wait: %v", err)
	}
	return canonicalJSON(t, b)
}

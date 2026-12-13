package errs

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestCodeTableInvariants(t *testing.T) {
	validExits := []int{0, 1, 2, 3, 4, 5, 6, 130}
	codes := AllCodes()
	if len(codes) < 25 {
		t.Fatalf("expected full code table, got %d codes", len(codes))
	}
	for _, spec := range codes {
		if spec.Code == "" {
			t.Fatal("empty code in table")
		}
		if !spec.IsError && !spec.IsWarning {
			t.Fatalf("code %q is neither error nor warning", spec.Code)
		}
		if !slices.Contains(validExits, spec.CLIExit) {
			t.Fatalf("code %q has invalid CLI exit code %d", spec.Code, spec.CLIExit)
		}
		if spec.HTTPStatus == 499 {
			t.Fatalf("code %q uses forbidden non-standard HTTP 499 (M-I-26)", spec.Code)
		}
		if spec.HTTPStatus == http.StatusUnauthorized && spec.Code != CodeUnauthenticated {
			t.Fatalf("code %q maps to 401; only unauthenticated may use 401 (M-I-25)", spec.Code)
		}
		if spec.HTTPChallenge && spec.Code != CodeUnauthenticated && spec.Code != CodeInsufficientScope {
			t.Fatalf("code %q emits HTTP challenge unexpectedly", spec.Code)
		}
	}

	// M-I-25 specific assertions.
	if st, chal := HTTPStatus(New(CodeUnauthenticated, "no token")); st != http.StatusUnauthorized || !chal {
		t.Fatalf("unauthenticated = (%d, %v), want (401, true)", st, chal)
	}
	if st, chal := HTTPStatus(New(CodeInsufficientScope, "need write")); st != http.StatusForbidden || !chal {
		t.Fatalf("insufficient_scope = (%d, %v), want (403, true)", st, chal)
	}
	if st, chal := HTTPStatus(New(CodePolicyDenied, "offline")); st != http.StatusForbidden || chal {
		t.Fatalf("policy_denied = (%d, %v), want (403, false)", st, chal)
	}
}

func TestCLIExitAndMCPMapping(t *testing.T) {
	if got := CLIExitCode(nil); got != 0 {
		t.Fatalf("CLIExitCode(nil) = %d, want 0", got)
	}
	if got := CLIExitCode(New(CodeNotFound, "missing")); got != 4 {
		t.Fatalf("not_found exit = %d, want 4", got)
	}
	if got := CLIExitCode(New(CodeAmbiguousSelector, "multiple")); got != 5 {
		t.Fatalf("ambiguous_selector exit = %d, want 5", got)
	}
	if got := CLIExitCode(New(CodeNoExecutor, "down")); got != 6 {
		t.Fatalf("no_executor exit = %d, want 6", got)
	}
	if got := CLIExitCode(context.Canceled); got != 130 {
		t.Fatalf("context.Canceled exit = %d, want 130", got)
	}
	if got := CLIExitCode(context.DeadlineExceeded); got != 6 {
		t.Fatalf("context.DeadlineExceeded exit = %d, want 6", got)
	}
	if got := CLIExitCode(errors.New("boom")); got != 1 {
		t.Fatalf("unknown error exit = %d, want 1", got)
	}
	if got := CLIExitCode(New(CodeTimeout, "timed out").WithCommitState(CommitUnknown)); got != 1 {
		t.Fatalf("timeout with commitState=unknown exit = %d, want 1 (§21.4)", got)
	}

	if code, toolErr := MCPError(New(CodeInvalidArgument, "bad")); code != MCPProtoInvalidParams || toolErr {
		t.Fatalf("invalid_argument MCP = (%d, %v), want (-32602, false)", code, toolErr)
	}
	if code, toolErr := MCPError(New(CodeNotFound, "missing")); code != 0 || !toolErr {
		t.Fatalf("not_found MCP = (%d, %v), want (0, true)", code, toolErr)
	}
}

func TestErrorJSONCamelCaseAndCommitState(t *testing.T) {
	cause := errors.New("secret sql detail")
	err := Wrap(CodeRevisionConflict, "paper changed concurrently", cause).
		WithRequestID("req-123").
		WithCommitState(CommitNotCommitted).
		WithDetail("expectedRevision", int64(10))

	if !errors.Is(err, New(CodeRevisionConflict, "")) {
		t.Fatal("errors.Is failed to match same Code")
	}
	if !errors.Is(err, cause) {
		t.Fatal("errors.Is failed to unwrap cause")
	}
	if !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("Error() = %q, want commitState notice", err.Error())
	}

	raw, merr := json.Marshal(err)
	if merr != nil {
		t.Fatalf("Marshal error: %v", merr)
	}
	s := string(raw)
	for _, want := range []string{`"code":"revisionConflict"`, `"requestId":"req-123"`, `"commitState":"notCommitted"`, `"expectedRevision":10`} {
		if !strings.Contains(s, want) {
			t.Fatalf("marshaled JSON %s missing %s", s, want)
		}
	}
	if strings.Contains(s, "secret sql detail") {
		t.Fatalf("marshaled JSON leaked Cause: %s", s)
	}
}

func TestWarningsShareCodeTable(t *testing.T) {
	w, err := NewWarning(CodeTruncatedByBudget, map[string]any{"kept": 3})
	if err != nil {
		t.Fatalf("NewWarning failed: %v", err)
	}
	if w.Code != CodeTruncatedByBudget {
		t.Fatalf("warning code = %q", w.Code)
	}
	if _, err := NewWarning(CodeNotFound, nil); err == nil {
		t.Fatal("expected error when using non-warning error code as warning")
	}
	if _, err := NewWarning(Code("not_in_table"), nil); err == nil {
		t.Fatal("expected error for unknown warning code")
	}
	// Unknown error code in Wrap falls back to CodeInternal.
	fallback := Wrap(Code("bogus"), "x", fmt.Errorf("y"))
	if fallback.Code != CodeInternal {
		t.Fatalf("Wrap unknown code = %q, want internal", fallback.Code)
	}
}

func TestGenerateTypeScriptListsEveryCodeConstant(t *testing.T) {
	src, err := os.ReadFile("errs.go")
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, m := range regexp.MustCompile(`(?m)^\s*Code\w+\s+Code\s*=\s*"(\w+)"`).FindAllStringSubmatch(string(src), -1) {
		want = append(want, m[1])
	}
	if len(want) < 20 {
		t.Fatalf("parsed only %d code constants", len(want))
	}
	got := string(GenerateTypeScript())
	for _, c := range want {
		if !strings.Contains(got, `"`+c+`",`) {
			t.Errorf("generated TS misses code constant %q (missing from codeTable?)", c)
		}
	}
	if n := strings.Count(got, "\n  \""); n != len(want) {
		t.Errorf("generated %d codes, errs.go declares %d", n, len(want))
	}
}

func TestJobNotSucceededExitCode(t *testing.T) {
	inner := New(CodeInternal, "job failed")
	if got := CLIExitCode(JobNotSucceeded(inner)); got != 7 {
		t.Fatalf("CLIExitCode(JobNotSucceeded) = %d, want 7", got)
	}
	if got := CLIExitCode(inner); got != 1 {
		t.Fatalf("unwrapped CLIExitCode = %d, want 1", got)
	}
	if JobNotSucceeded(nil) != nil {
		t.Fatal("JobNotSucceeded(nil) must be nil")
	}
}

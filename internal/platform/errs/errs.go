package errs

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
)

// Code is a fixed machine-readable English error or warning code (M-A-09, M-I-20).
type Code string

const (
	// Error codes (camelCase per spec.md v0.5 §11.3, §21.4).
	CodeInvalidArgument      Code = "invalidArgument"
	CodeBudgetTooSmall       Code = "budgetTooSmall"
	CodeUnsupported          Code = "unsupported"
	CodeUnauthenticated      Code = "unauthenticated"
	CodeForbidden            Code = "forbidden"
	CodeInsufficientScope    Code = "insufficientScope"
	CodePolicyDenied         Code = "policyDenied"
	CodeConfirmationRequired Code = "confirmationRequired"
	CodeNotFound             Code = "notFound"
	CodeConflict             Code = "conflict"
	CodeRevisionConflict     Code = "revisionConflict"
	CodeRequestIDConflict    Code = "requestIdConflict"
	CodePlanChanged          Code = "planChanged"
	CodeAlreadyExists        Code = "alreadyExists"
	CodeAmbiguousSelector    Code = "ambiguousSelector"
	CodeStaleCursor          Code = "staleCursor"
	CodeCursorExpired        Code = "cursorExpired"
	CodeSchemaMismatch       Code = "schemaMismatch"
	CodeUnavailable          Code = "unavailable"
	CodeBusy                 Code = "busy"
	CodeNoExecutor           Code = "noExecutor"
	CodeRateLimited          Code = "rateLimited"
	CodeTimeout              Code = "timeout"
	CodeCanceled             Code = "canceled"
	CodeInternal             Code = "internal"

	// Warning codes (sharing the same code table per M-I-20, spec.md §11.3).
	CodeSemanticUnavailable Code = "semanticUnavailable"
	CodeIndexBuilding       Code = "indexBuilding"
	CodeTruncatedByBudget   Code = "truncatedByBudget"
	CodeCandidateCapReached Code = "candidateCapReached"
	CodeNotProcessed        Code = "notProcessed"
	CodePartialResults      Code = "partialResults"
	CodeDeprecated          Code = "deprecated"
)

// CommitState describes whether a write operation modified persistent state before failing (M-I-23, spec.md §11.3).
type CommitState string

const (
	CommitNotCommitted CommitState = "notCommitted"
	CommitCommitted    CommitState = "committed"
	CommitUnknown      CommitState = "unknown"
)

// JSON-RPC 2.0 protocol error codes used by MCP when a call fails at protocol/dispatch level.
const (
	MCPProtoInvalidParams = -32602
	MCPProtoInternal      = -32603
)

// CodeSpec defines the single-source transport mappings for a Code (M-A-09, M-I-24, M-I-25).
type CodeSpec struct {
	Code             Code
	IsError          bool
	IsWarning        bool
	CLIExit          int
	HTTPStatus       int
	HTTPChallenge    bool // Only unauthenticated (401) and insufficient_scope (403) emit WWW-Authenticate.
	MCPProtocolCode  int  // Non-zero for JSON-RPC protocol errors; 0 means tool result with isError: true.
	DefaultRetryable bool
}

var codeTable = map[Code]CodeSpec{
	CodeInvalidArgument: {
		Code:            CodeInvalidArgument,
		IsError:         true,
		CLIExit:         2,
		HTTPStatus:      http.StatusBadRequest,
		MCPProtocolCode: MCPProtoInvalidParams,
	},
	CodeBudgetTooSmall: {
		Code:       CodeBudgetTooSmall,
		IsError:    true,
		CLIExit:    2,
		HTTPStatus: http.StatusBadRequest,
	},
	CodeUnsupported: {
		Code:            CodeUnsupported,
		IsError:         true,
		CLIExit:         2,
		HTTPStatus:      http.StatusBadRequest,
		MCPProtocolCode: MCPProtoInvalidParams,
	},
	CodeUnauthenticated: {
		Code:            CodeUnauthenticated,
		IsError:         true,
		CLIExit:         3,
		HTTPStatus:      http.StatusUnauthorized,
		HTTPChallenge:   true,
		MCPProtocolCode: MCPProtoInvalidParams,
	},
	CodeForbidden: {
		Code:            CodeForbidden,
		IsError:         true,
		CLIExit:         3,
		HTTPStatus:      http.StatusForbidden,
		MCPProtocolCode: MCPProtoInvalidParams,
	},
	CodeInsufficientScope: {
		Code:            CodeInsufficientScope,
		IsError:         true,
		CLIExit:         3,
		HTTPStatus:      http.StatusForbidden,
		HTTPChallenge:   true,
		MCPProtocolCode: MCPProtoInvalidParams,
	},
	CodePolicyDenied: {
		Code:            CodePolicyDenied,
		IsError:         true,
		CLIExit:         3,
		HTTPStatus:      http.StatusForbidden,
		HTTPChallenge:   false, // M-I-25: never 401 and never WWW-Authenticate challenge.
		MCPProtocolCode: MCPProtoInvalidParams,
	},
	CodeConfirmationRequired: {
		Code:       CodeConfirmationRequired,
		IsError:    true,
		CLIExit:    3,
		HTTPStatus: http.StatusForbidden,
	},
	CodeNotFound: {
		Code:       CodeNotFound,
		IsError:    true,
		CLIExit:    4,
		HTTPStatus: http.StatusNotFound,
	},
	CodeConflict: {
		Code:       CodeConflict,
		IsError:    true,
		CLIExit:    5,
		HTTPStatus: http.StatusConflict,
	},
	CodeRevisionConflict: {
		Code:       CodeRevisionConflict,
		IsError:    true,
		CLIExit:    5,
		HTTPStatus: http.StatusConflict,
	},
	CodeRequestIDConflict: {
		Code:       CodeRequestIDConflict,
		IsError:    true,
		CLIExit:    5,
		HTTPStatus: http.StatusConflict,
	},
	CodePlanChanged: {
		Code:       CodePlanChanged,
		IsError:    true,
		CLIExit:    5,
		HTTPStatus: http.StatusConflict,
	},
	CodeAlreadyExists: {
		Code:       CodeAlreadyExists,
		IsError:    true,
		CLIExit:    5,
		HTTPStatus: http.StatusConflict,
	},
	CodeAmbiguousSelector: {
		Code:       CodeAmbiguousSelector,
		IsError:    true,
		CLIExit:    5,
		HTTPStatus: http.StatusConflict,
	},
	CodeStaleCursor: {
		Code:       CodeStaleCursor,
		IsError:    true,
		CLIExit:    5,
		HTTPStatus: http.StatusConflict,
	},
	CodeCursorExpired: {
		Code:       CodeCursorExpired,
		IsError:    true,
		CLIExit:    5,
		HTTPStatus: http.StatusGone,
	},
	CodeSchemaMismatch: {
		Code:       CodeSchemaMismatch,
		IsError:    true,
		CLIExit:    5,
		HTTPStatus: http.StatusConflict,
	},
	CodeUnavailable: {
		Code:             CodeUnavailable,
		IsError:          true,
		CLIExit:          6,
		HTTPStatus:       http.StatusServiceUnavailable,
		DefaultRetryable: true,
	},
	CodeBusy: {
		Code:             CodeBusy,
		IsError:          true,
		CLIExit:          6,
		HTTPStatus:       http.StatusServiceUnavailable,
		DefaultRetryable: true,
	},
	CodeNoExecutor: {
		Code:             CodeNoExecutor,
		IsError:          true,
		CLIExit:          6,
		HTTPStatus:       http.StatusServiceUnavailable,
		DefaultRetryable: true,
	},
	CodeRateLimited: {
		Code:             CodeRateLimited,
		IsError:          true,
		CLIExit:          6,
		HTTPStatus:       http.StatusTooManyRequests,
		DefaultRetryable: true,
	},
	CodeTimeout: {
		Code:             CodeTimeout,
		IsError:          true,
		CLIExit:          6,
		HTTPStatus:       http.StatusGatewayTimeout,
		DefaultRetryable: true,
	},
	CodeCanceled: {
		Code:             CodeCanceled,
		IsError:          true,
		CLIExit:          130,
		HTTPStatus:       http.StatusServiceUnavailable, // M-I-26: do not invent 499.
		DefaultRetryable: true,
	},
	CodeInternal: {
		Code:            CodeInternal,
		IsError:         true,
		CLIExit:         1,
		HTTPStatus:      http.StatusInternalServerError,
		MCPProtocolCode: MCPProtoInternal,
	},

	// Warning codes.
	CodeSemanticUnavailable: {
		Code:       CodeSemanticUnavailable,
		IsWarning:  true,
		CLIExit:    0,
		HTTPStatus: http.StatusOK,
	},
	CodeIndexBuilding: {
		Code:       CodeIndexBuilding,
		IsWarning:  true,
		CLIExit:    0,
		HTTPStatus: http.StatusOK,
	},
	CodeTruncatedByBudget: {
		Code:       CodeTruncatedByBudget,
		IsWarning:  true,
		CLIExit:    0,
		HTTPStatus: http.StatusOK,
	},
	CodeCandidateCapReached: {
		Code:       CodeCandidateCapReached,
		IsWarning:  true,
		CLIExit:    0,
		HTTPStatus: http.StatusOK,
	},
	CodeNotProcessed: {
		Code:       CodeNotProcessed,
		IsWarning:  true,
		CLIExit:    0,
		HTTPStatus: http.StatusOK,
	},
	CodePartialResults: {
		Code:       CodePartialResults,
		IsWarning:  true,
		CLIExit:    0,
		HTTPStatus: http.StatusOK,
	},
	CodeDeprecated: {
		Code:       CodeDeprecated,
		IsWarning:  true,
		CLIExit:    0,
		HTTPStatus: http.StatusOK,
	},
}

// Lookup returns the CodeSpec for code if registered in the code table.
func Lookup(code Code) (CodeSpec, bool) {
	spec, ok := codeTable[code]
	return spec, ok
}

// AllCodes returns a copy of all registered CodeSpecs.
func AllCodes() []CodeSpec {
	out := make([]CodeSpec, 0, len(codeTable))
	for _, spec := range codeTable {
		out = append(out, spec)
	}
	return out
}

// Error is the unified structured error returned by armari operations (M-A-09, M-I-23).
type Error struct {
	Code        Code           `json:"code"`
	Message     string         `json:"message"`
	Details     map[string]any `json:"details,omitzero"`
	Retryable   bool           `json:"retryable"`
	RequestID   string         `json:"requestId,omitzero"`
	CommitState CommitState    `json:"commitState,omitzero"`
	Cause       error          `json:"-"`
}

// Warning represents a non-fatal degradation or truncation notice (M-I-20).
type Warning struct {
	Code    Code           `json:"code"`
	Details map[string]any `json:"details,omitzero"`
}

// NewWarning constructs a Warning validated against the shared code table.
func NewWarning(code Code, details map[string]any) (Warning, error) {
	spec, ok := Lookup(code)
	if !ok || !spec.IsWarning {
		return Warning{}, New(CodeInvalidArgument, fmt.Sprintf("unknown warning code %q", code))
	}
	return Warning{Code: code, Details: cloneDetails(details)}, nil
}

// New constructs an *Error with defaults derived from the code table.
func New(code Code, message string) *Error {
	return Wrap(code, message, nil)
}

// Wrap constructs an *Error wrapping cause. Unknown codes fall back to CodeInternal.
func Wrap(code Code, message string, cause error) *Error {
	spec, ok := Lookup(code)
	if !ok || !spec.IsError {
		code = CodeInternal
		spec = codeTable[CodeInternal]
	}
	if message == "" {
		message = string(code)
	}
	return &Error{
		Code:      code,
		Message:   message,
		Retryable: spec.DefaultRetryable,
		Cause:     cause,
	}
}

// Error implements the standard error interface.
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.CommitState == CommitNotCommitted {
		return fmt.Sprintf("[%s] %s (nothing was changed)", e.Code, e.Message)
	}
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

// Unwrap returns the wrapped underlying cause, if any.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is supports matching against another *Error with the same Code.
func (e *Error) Is(target error) bool {
	if e == nil {
		return false
	}
	if other, ok := target.(*Error); ok && other != nil {
		return e.Code == other.Code
	}
	return false
}

// WithDetail returns a shallow copy of e with k=v added to Details.
func (e *Error) WithDetail(k string, v any) *Error {
	if e == nil {
		return nil
	}
	cp := *e
	cp.Details = cloneDetails(e.Details)
	if cp.Details == nil {
		cp.Details = make(map[string]any, 1)
	}
	cp.Details[k] = v
	return &cp
}

// WithDetails returns a shallow copy of e with details merged into Details.
func (e *Error) WithDetails(details map[string]any) *Error {
	if e == nil {
		return nil
	}
	cp := *e
	cp.Details = cloneDetails(e.Details)
	if len(details) > 0 {
		if cp.Details == nil {
			cp.Details = make(map[string]any, len(details))
		}
		for k, v := range details {
			cp.Details[k] = v
		}
	}
	return &cp
}

// WithRequestID returns a shallow copy of e with RequestID set.
func (e *Error) WithRequestID(requestID string) *Error {
	if e == nil {
		return nil
	}
	cp := *e
	cp.RequestID = requestID
	return &cp
}

// WithCommitState returns a shallow copy of e with CommitState set.
func (e *Error) WithCommitState(state CommitState) *Error {
	if e == nil {
		return nil
	}
	cp := *e
	cp.CommitState = state
	return &cp
}

// WithRetryable returns a shallow copy of e with Retryable overridden.
func (e *Error) WithRetryable(retryable bool) *Error {
	if e == nil {
		return nil
	}
	cp := *e
	cp.Retryable = retryable
	return &cp
}

// MarshalJSON encodes Error using encoding/json/v2 fixed deterministic options.
func (e Error) MarshalJSON() ([]byte, error) {
	type alias Error
	return json.Marshal(alias(e), json.Deterministic(true), jsontext.EscapeForHTML(false))
}

// As extracts an *Error from err via errors.As.
func As(err error) (*Error, bool) {
	var target *Error
	if errors.As(err, &target) && target != nil {
		return target, true
	}
	return nil, false
}

// FromError converts an arbitrary error into an *Error without leaking raw internal causes in Message.
func FromError(err error) *Error {
	if err == nil {
		return nil
	}
	if e, ok := As(err); ok {
		return e
	}
	if errors.Is(err, context.Canceled) {
		return Wrap(CodeCanceled, "operation canceled", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return Wrap(CodeTimeout, "operation timed out", err)
	}
	return Wrap(CodeInternal, "internal error", err)
}

// CLIExitJobNotSucceeded is the CLI exit code of a wait command whose awaited
// job failed or was canceled (spec.md §21.4). It has no error code.
const CLIExitJobNotSucceeded = 7

type jobNotSucceededError struct{ err error }

func (e *jobNotSucceededError) Error() string { return e.err.Error() }
func (e *jobNotSucceededError) Unwrap() error { return e.err }

// JobNotSucceeded marks err as "waited normally, but the job did not succeed",
// so CLIExitCode returns CLIExitJobNotSucceeded. Only `job wait` and `--wait`
// use it.
func JobNotSucceeded(err error) error {
	if err == nil {
		return nil
	}
	return &jobNotSucceededError{err: err}
}

// CLIExitCode maps err to a CLI exit code using the single code table (M-I-24, spec.md §21.4).
func CLIExitCode(err error) int {
	if err == nil {
		return 0
	}
	var jn *jobNotSucceededError
	if errors.As(err, &jn) {
		return CLIExitJobNotSucceeded
	}
	e := FromError(err)
	if e.CommitState == CommitUnknown {
		return 1
	}
	if spec, ok := Lookup(e.Code); ok {
		return spec.CLIExit
	}
	return 1
}

// HTTPStatus maps err to an HTTP status code and whether a WWW-Authenticate challenge should be sent (M-I-25).
func HTTPStatus(err error) (status int, challenge bool) {
	if err == nil {
		return http.StatusOK, false
	}
	e := FromError(err)
	if spec, ok := Lookup(e.Code); ok {
		return spec.HTTPStatus, spec.HTTPChallenge
	}
	return http.StatusInternalServerError, false
}

// MCPError maps err to either a JSON-RPC protocol error code (protocolCode != 0)
// or a tool-level error result (toolError == true).
func MCPError(err error) (protocolCode int, toolError bool) {
	if err == nil {
		return 0, false
	}
	e := FromError(err)
	if spec, ok := Lookup(e.Code); ok {
		if spec.MCPProtocolCode != 0 {
			return spec.MCPProtocolCode, false
		}
		return 0, true
	}
	return MCPProtoInternal, false
}

func cloneDetails(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

package gen

import (
	"context"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
)

type updateIn struct {
	op.WriteMeta
	Selector op.Selector `json:"selector"`
	Scope    op.Scope    `json:"scope,omitzero"`
}

type asyncOut struct {
	OK bool `json:"ok"`
}

func TestGenerateTypeScriptUnionsAndDesktopRequiredRevision(t *testing.T) {
	reg := op.NewRegistry()
	surfaces := op.Surfaces{
		CLI:     op.On(),
		MCP:     op.On(),
		Desktop: op.On(),
		HTTP:    op.On(),
	}
	if err := op.Register(reg, op.Spec{
		Name:        "paper.update",
		Surfaces:    surfaces,
		MCPTool:     "update_paper",
		Effect:      op.EffectWrite,
		LongRunning: true,
	}, func(_ context.Context, _ op.Caller, _ updateIn) (op.AsyncOutcome[asyncOut], error) {
		return op.AsyncOutcome[asyncOut]{}, nil
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	tsBytes, err := GenerateTypeScript(reg)
	if err != nil {
		t.Fatalf("GenerateTypeScript: %v", err)
	}
	ts := string(tsBytes)
	for _, want := range []string{
		"export type WithRequiredRevision<T>",
		"in: WithRequiredRevision<UpdateIn>;",
		"out: AsyncOut | JobRef;",
		"| { collection: CollectionScope; recursive?: boolean }",
		"| { id: string }",
		"export interface OpClient {",
		"export function createDesktopOpClient(): OpClient",
		"export function createHTTPOpClient(options: OpClientOptions = {}): OpClient",
		"export function createOpClient(options: OpClientOptions = {}): OpClient",
		"readonly paper: {",
		"idempotent: true,",
		"Ops.invoke.with({ signal: opts.signal })",
		"lastEventId?: string;",
		"Accept: 'text/event-stream'",
	} {
		if !strings.Contains(ts, want) {
			t.Fatalf("generated TS missing %q:\n%s", want, ts)
		}
	}
	for _, forbid := range []string{
		"withRequestId",
		"EventSource",
		"eventSourceFactory",
	} {
		if strings.Contains(ts, forbid) {
			t.Fatalf("generated TS unexpectedly contains %q:\n%s", forbid, ts)
		}
	}
}

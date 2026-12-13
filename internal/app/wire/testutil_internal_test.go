package wire

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/model"
)

func newTestOpRegistryInternal(t *testing.T, ctx context.Context, c *Container) (*op.Registry, op.Caller) {
	t.Helper()
	reg := op.NewRegistry()
	deps, err := c.BuildOpsDeps(ctx, OpsDepsOptions{})
	if err != nil {
		t.Fatalf("BuildOpsDeps: %v", err)
	}
	if err := ops.RegisterAll(reg, deps); err != nil {
		t.Fatalf("ops.RegisterAll: %v", err)
	}
	caller := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    c.LibraryID,
		Principal:    "owner",
		ClientID:     "wire-internal-test",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}
	return reg, caller
}

func invokeTestOpInternal[In any, Out any](t *testing.T, ctx context.Context, reg *op.Registry, caller op.Caller, name string, in In) Out {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal %s input: %v", name, err)
	}
	res, err := reg.Invoke(ctx, caller, name, raw)
	if err != nil {
		t.Fatalf("invoke %s: %v", name, err)
	}
	var out Out
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatalf("unmarshal %s output: %v", name, err)
	}
	return out
}

func mustImportTestFileInternal(t *testing.T, ctx context.Context, c *Container, pdfPath string) ops.ImportItemView {
	t.Helper()
	reg, caller := newTestOpRegistryInternal(t, ctx, c)
	out := invokeTestOpInternal[ops.ImportFileIn, ops.ImportResultOut](t, ctx, reg, caller, "import.file", ops.ImportFileIn{
		Paths:    []string{pdfPath},
		LinkMode: model.LinkManaged,
	})
	if out.Imported != 1 || len(out.Items) != 1 || out.Items[0].Outcome != "created" {
		t.Fatalf("import.file(%s) unexpected: %+v", pdfPath, out)
	}
	return out.Items[0]
}

package wire_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/secret"
)

// testContext derives a context bounded by go test's own -timeout deadline
// (with a small margin for cleanup) instead of fixed short wall-clock caps
// that flake under -race or high host load.
func testContext(t *testing.T) context.Context {
	t.Helper()
	if dl, ok := t.Deadline(); ok {
		if rem := time.Until(dl); rem > 3*time.Second {
			ctx, cancel := context.WithDeadline(context.Background(), dl.Add(-2*time.Second))
			t.Cleanup(cancel)
			return ctx
		}
		ctx, cancel := context.WithDeadline(context.Background(), dl)
		t.Cleanup(cancel)
		return ctx
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return ctx
}

// jobWakeHook provides a coalesced wakeup channel driven by OnJobsProgress events.
type jobWakeHook struct {
	ch chan struct{}
}

func newJobWakeHook() *jobWakeHook {
	return &jobWakeHook{ch: make(chan struct{}, 1)}
}

func (h *jobWakeHook) Callback(_ wire.JobsProgressEvent) {
	select {
	case h.ch <- struct{}{}:
	default:
	}
}

func (h *jobWakeHook) Signal() {
	select {
	case h.ch <- struct{}{}:
	default:
	}
}

// waitUntil checks cond immediately and then re-checks whenever a job progress
// event arrives (with a gentle fallback ticker for non-event transitions),
// stopping only when cond returns done=true, err!=nil, or ctx expires.
func waitUntil(t *testing.T, ctx context.Context, wake <-chan struct{}, desc string, cond func() (bool, error)) {
	t.Helper()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		done, err := cond()
		if err != nil {
			t.Fatalf("%s: %v", desc, err)
		}
		if done {
			return
		}
		select {
		case <-ctx.Done():
			// Re-check once in case condition became true concurrently with cancellation.
			if done, err := cond(); err == nil && done {
				return
			}
			t.Fatalf("timed out waiting for %s: %v", desc, ctx.Err())
		case <-wake:
		case <-ticker.C:
		}
	}
}

func newTestSecrets() *secret.Store {
	return secret.NewStore(secret.NewMemoryBackend())
}

func applyTestConfig(t *testing.T, ctx context.Context, c *wire.Container, patch map[string]any) {
	t.Helper()
	if _, err := c.Config.Apply(ctx, patch, c.Config.Snapshot().Revision); err != nil {
		t.Fatalf("Config.Apply(%v): %v", patch, err)
	}
}

func setTestNetworkMode(t *testing.T, ctx context.Context, c *wire.Container, mode device.NetworkMode) {
	t.Helper()
	if err := c.Device.UpdateLibraryNetworkMode(ctx, c.LibraryID, mode); err != nil {
		t.Fatalf("UpdateLibraryNetworkMode(%s): %v", mode, err)
	}
}

func approveTestOutbound(t *testing.T, ctx context.Context, c *wire.Container, purpose, rawURL string) {
	t.Helper()
	if _, err := c.Device.ApproveOutbound(ctx, c.LibraryID, purpose, rawURL); err != nil {
		t.Fatalf("ApproveOutbound(%s, %s): %v", purpose, rawURL, err)
	}
}

func newTestOpRegistry(t *testing.T, ctx context.Context, c *wire.Container) (*op.Registry, op.Caller) {
	t.Helper()
	reg := op.NewRegistry()
	deps, err := c.BuildOpsDeps(ctx, wire.OpsDepsOptions{})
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
		ClientID:     "wire-test",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}
	return reg, caller
}

func invokeTestOp[In any, Out any](t *testing.T, ctx context.Context, reg *op.Registry, caller op.Caller, name string, in In) Out {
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

func importTestFilesViaOps(t *testing.T, ctx context.Context, c *wire.Container, paths []string, linkMode string) (ops.ImportResultOut, error) {
	t.Helper()
	reg, caller := newTestOpRegistry(t, ctx, c)
	if linkMode == "" {
		linkMode = model.LinkManaged
	}
	raw, err := json.Marshal(ops.ImportFileIn{
		Paths:    paths,
		LinkMode: linkMode,
	})
	if err != nil {
		t.Fatalf("marshal ImportFileIn: %v", err)
	}
	outRaw, err := reg.Invoke(ctx, caller, "import.file", raw)
	if err != nil {
		return ops.ImportResultOut{}, err
	}
	var out ops.ImportResultOut
	if err := json.Unmarshal(outRaw.JSON, &out); err != nil {
		t.Fatalf("unmarshal ImportResultOut: %v", err)
	}
	return out, nil
}

func mustImportTestFile(t *testing.T, ctx context.Context, c *wire.Container, pdfPath string) ops.ImportItemView {
	t.Helper()
	out, err := importTestFilesViaOps(t, ctx, c, []string{pdfPath}, model.LinkManaged)
	if err != nil {
		t.Fatalf("import.file(%s): %v", pdfPath, err)
	}
	if out.Imported != 1 || len(out.Items) != 1 || out.Items[0].Outcome != "created" {
		t.Fatalf("import.file(%s) unexpected: %+v", pdfPath, out)
	}
	return out.Items[0]
}

func attachTestPDF(t *testing.T, ctx context.Context, c *wire.Container, paperID, srcPath string) *model.Attachment {
	t.Helper()
	libDir, err := c.LibraryDir(ctx)
	if err != nil {
		t.Fatalf("LibraryDir: %v", err)
	}
	att, err := files.Import(ctx, c.DB, libDir, files.ImportOptions{
		PaperID:    paperID,
		Role:       files.RoleMain,
		LinkMode:   model.LinkManaged,
		SourcePath: srcPath,
	})
	if err != nil {
		t.Fatalf("files.Import: %v", err)
	}
	return att
}

// waitBudget scales a poll-until-true timeout for slow hosts. Positive waits
// (the condition is expected to become true) cost nothing when generous, so
// they get a multiple of base: 3x normally, 10x under -race (which slows the
// SQLite-heavy paths roughly 30x). Never use it for "must not happen" windows.
func waitBudget(base time.Duration) time.Duration {
	if raceEnabled {
		return base * 10
	}
	return base * 3
}

package ops_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/testkit"
)

type fakeLibraryMover struct {
	dir       string
	err       error
	calls     int
	lastDir   string
	lastMove  bool
	onSuccess func(newDir string)
}

func (f *fakeLibraryMover) ChangeLibraryDir(_ context.Context, newDir string, moveFiles bool) error {
	f.calls++
	f.lastDir = newDir
	f.lastMove = moveFiles
	if f.err != nil {
		return f.err
	}
	f.dir = newDir
	if f.onSuccess != nil {
		f.onSuccess(newDir)
	}
	return nil
}

func TestLibraryMoveOp(t *testing.T) {
	ctx := context.Background()
	seeded := testkit.VisibilityFixture(t)
	newDir := filepath.Join(t.TempDir(), "moved-lib")

	mover := &fakeLibraryMover{dir: seeded.LibraryDir}
	reg := op.NewRegistry()
	if err := ops.RegisterLibrary(reg, ops.LibraryDeps{
		CommonDeps: ops.CommonDeps{
			DB:           seeded.DB,
			LibraryDirFn: func(context.Context) string { return mover.dir },
		},
		Mover: mover,
	}); err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}

	cliCaller := localCLICaller()
	remote := remoteReadCaller()

	// Remote/MCP/Desktop/HTTP must be rejected (cliOnly).
	if _, err := reg.Invoke(ctx, remote, "library.move", mustMarshal(t, ops.LibraryMoveIn{TargetDir: newDir})); !errors.Is(err, errs.New(errs.CodePolicyDenied, "")) {
		t.Fatalf("expected CodePolicyDenied for remote caller, got %v", err)
	}

	// Empty targetDir rejected cleanly.
	if _, err := reg.Invoke(ctx, cliCaller, "library.move", mustMarshal(t, ops.LibraryMoveIn{TargetDir: "  "})); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
		t.Fatalf("expected CodeInvalidArgument for empty targetDir, got %v", err)
	}

	// Move files (default SwitchOnly=false -> moveFiles=true) with idempotent replay.
	res1, err := reg.Invoke(ctx, cliCaller, "library.move", mustMarshal(t, ops.LibraryMoveIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "lib-move-1"},
		TargetDir:      newDir,
	}))
	if err != nil {
		t.Fatalf("library.move: %v", err)
	}
	var out1 ops.LibraryMoveOut
	if err := json.Unmarshal(res1.JSON, &out1); err != nil {
		t.Fatalf("unmarshal LibraryMoveOut: %v", err)
	}
	if out1.PreviousDir != seeded.LibraryDir || out1.LibraryDir != newDir || !out1.MovedFiles {
		t.Fatalf("unexpected LibraryMoveOut: %+v", out1)
	}
	if mover.calls != 1 || !mover.lastMove {
		t.Fatalf("mover calls=%d lastMove=%v, want 1, true", mover.calls, mover.lastMove)
	}

	// Idempotent replay does not re-run mover.
	res2, err := reg.Invoke(ctx, cliCaller, "library.move", mustMarshal(t, ops.LibraryMoveIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "lib-move-1"},
		TargetDir:      newDir,
	}))
	if err != nil {
		t.Fatalf("library.move replay: %v", err)
	}
	if string(res2.JSON) != string(res1.JSON) || mover.calls != 1 {
		t.Fatalf("expected idempotent replay without second mover call, calls=%d json=%s vs %s", mover.calls, res2.JSON, res1.JSON)
	}

	// SwitchOnly=true passes moveFiles=false.
	switchDir := filepath.Join(t.TempDir(), "switched-lib")
	res3, err := reg.Invoke(ctx, cliCaller, "library.move", mustMarshal(t, ops.LibraryMoveIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "lib-move-2"},
		TargetDir:      switchDir,
		SwitchOnly:     true,
	}))
	if err != nil {
		t.Fatalf("library.move switchOnly: %v", err)
	}
	var out3 ops.LibraryMoveOut
	_ = json.Unmarshal(res3.JSON, &out3)
	if out3.MovedFiles || mover.lastMove {
		t.Fatalf("expected MovedFiles=false and moveFiles=false, got out=%+v mover.lastMove=%v", out3, mover.lastMove)
	}

	// Relative targetDir is rejected at op boundary (CLI must resolve relative paths first).
	_, relErr := reg.Invoke(ctx, cliCaller, "library.move", mustMarshal(t, ops.LibraryMoveIn{
		TargetDir: "./relative-lib",
	}))
	if coded, ok := errs.As(relErr); !ok || coded.Code != errs.CodeInvalidArgument || coded.CommitState != errs.CommitNotCommitted {
		t.Fatalf("relative targetDir expected invalidArgument + notCommitted, got %v", relErr)
	}
}

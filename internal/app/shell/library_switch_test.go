package shell

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
)

func desktopTestCaller(libraryID string) op.Caller {
	return op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    libraryID,
		Principal:    "owner",
		ClientID:     "desktop-main",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}
}

func invokeDesktopOp[T any](t *testing.T, rt *DesktopRuntime, name string, in any) (T, error) {
	t.Helper()
	var out T
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal %s: %v", name, err)
	}
	res, err := rt.invoke(context.Background(), desktopTestCaller(rt.ActiveLibraryID()), name, raw)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatalf("unmarshal %s: %v (%s)", name, err, res.JSON)
	}
	return out, nil
}

// TestLibraryListAndSwitchOpsOnDesktopHost drives library.list / library.switch
// through the desktop's own dispatch path: current flag, unavailable
// libraries, switching without restart, and library-tagged events.
func TestLibraryListAndSwitchOpsOnDesktopHost(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	shellTestEnv(t, dataDir)

	rt := startDesktopRuntimeForTest(t, dataDir)
	defaultID := rt.ActiveLibraryID()
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	second := bindLibraryForTest(t, dataDir, "second", true)
	gone := bindLibraryForTest(t, dataDir, "gone", false)
	rt = startDesktopRuntimeForTest(t, dataDir)

	list, err := invokeDesktopOp[ops.LibraryListOut](t, rt, "library.list", ops.LibraryListIn{})
	if err != nil {
		t.Fatalf("library.list: %v", err)
	}
	byID := map[string]ops.LibraryItemView{}
	for _, l := range list.Libraries {
		byID[l.ID] = l
	}
	if len(byID) != 3 {
		t.Fatalf("libraries = %+v, want default, second and gone", list.Libraries)
	}
	if !byID[defaultID].Current || byID[second.ID].Current {
		t.Fatalf("current flag wrong: %+v", list.Libraries)
	}
	if s := byID[second.ID]; !s.Available || s.PaperCount == nil || *s.PaperCount != 0 || s.AttachmentDir == "" {
		t.Fatalf("second = %+v", s)
	}
	if g := byID[gone.ID]; g.Available || g.UnavailableReason == "" {
		t.Fatalf("gone must be unavailable with a reason: %+v", g)
	}

	// Switching to an unavailable library fails cleanly and keeps the current one.
	if _, err := invokeDesktopOp[ops.LibrarySwitchOut](t, rt, "library.switch", ops.LibrarySwitchIn{Library: "gone"}); err == nil {
		t.Fatal("switching to an unavailable library must fail")
	} else if e, ok := errs.As(err); !ok || e.Code != errs.CodeUnavailable {
		t.Fatalf("switch(gone) err = %v, want unavailable", err)
	}
	if rt.ActiveLibraryID() != defaultID {
		t.Fatalf("failed switch changed the current library to %q", rt.ActiveLibraryID())
	}

	sub := rt.eventBus.Subscribe(16)
	defer sub.Close()
	out, err := invokeDesktopOp[ops.LibrarySwitchOut](t, rt, "library.switch", ops.LibrarySwitchIn{Library: "second"})
	if err != nil {
		t.Fatalf("library.switch: %v", err)
	}
	if out.LibraryID != second.ID || rt.ActiveLibraryID() != second.ID {
		t.Fatalf("out=%+v active=%q, want %q", out, rt.ActiveLibraryID(), second.ID)
	}
	// The refresh events the UI reloads on are tagged with the new library.
	select {
	case env := <-sub.C():
		if env.LibraryID != second.ID {
			t.Fatalf("switch event library = %q, want %q", env.LibraryID, second.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no refresh event after switch")
	}

	list, err = invokeDesktopOp[ops.LibraryListOut](t, rt, "library.list", ops.LibraryListIn{})
	if err != nil {
		t.Fatalf("library.list after switch: %v", err)
	}
	for _, l := range list.Libraries {
		if l.Current != (l.ID == second.ID) {
			t.Fatalf("current flag after switch wrong: %+v", list.Libraries)
		}
	}

	// Other transports can neither switch nor follow the desktop's selection.
	reg := rt.OpRegistry()
	cli := desktopTestCaller(second.ID)
	cli.Transport = op.TransportCLI
	if _, err := reg.Invoke(ctx, cli, "library.switch", []byte(`{"library":"default"}`)); err == nil {
		t.Fatal("CLI caller switched the desktop library")
	}
	if rt.ActiveLibraryID() != second.ID {
		t.Fatalf("CLI switch attempt changed the current library to %q", rt.ActiveLibraryID())
	}
}

// TestLibraryEventsCarryTheirLibraryID checks the host tags library events at
// the source: papers changed in a non-current library reach the bus tagged
// with that library so the UI can drop them.
func TestLibraryEventsCarryTheirLibraryID(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	shellTestEnv(t, dataDir)
	rt := startDesktopRuntimeForTest(t, dataDir)
	defaultID := rt.ActiveLibraryID()
	bindLibraryOnRunningHost(t, rt, "second")
	other, err := rt.Host().Resolve(ctx, "second")
	if err != nil {
		t.Fatalf("Resolve(second): %v", err)
	}

	sub := rt.eventBus.Subscribe(16)
	defer sub.Close()
	if _, err := rt.invoke(ctx, desktopTestCaller(other.ID), "paper.create", []byte(`{"title":"Tagged"}`)); err != nil {
		t.Fatalf("paper.create in second library: %v", err)
	}
	var got *event.Envelope
	deadline := time.After(3 * time.Second)
	for got == nil {
		select {
		case env := <-sub.C():
			if env.Domain == event.DomainPaper {
				got = &env
			}
		case <-deadline:
			t.Fatal("no paper event after creating a paper")
		}
	}
	if got.LibraryID != other.ID || got.LibraryID == defaultID {
		t.Fatalf("paper event library = %q, want %q", got.LibraryID, other.ID)
	}
}

// TestDesktopReopensLastLibraryOnRelaunch covers that the
// desktop reopens the library it last showed when it is still bound and opens,
// otherwise the default library, while CLI/MCP resolution keeps the default.
func TestDesktopReopensLastLibraryOnRelaunch(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	shellTestEnv(t, dataDir)

	rt := startDesktopRuntimeForTest(t, dataDir)
	defaultID := rt.ActiveLibraryID()
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	second := bindLibraryForTest(t, dataDir, "second", true)
	gone := bindLibraryForTest(t, dataDir, "gone", false)

	rt = startDesktopRuntimeForTest(t, dataDir)
	if rt.ActiveLibraryID() != defaultID {
		t.Fatalf("first launch opened %q, want default %q", rt.ActiveLibraryID(), defaultID)
	}
	if _, err := invokeDesktopOp[ops.LibrarySwitchOut](t, rt, "library.switch", ops.LibrarySwitchIn{Library: "second"}); err != nil {
		t.Fatalf("library.switch: %v", err)
	}
	// Non-interactive resolution never follows the desktop's selection.
	if lib, err := rt.Host().Resolve(ctx, ""); err != nil || lib.ID != defaultID {
		t.Fatalf("Resolve(\"\") = %v, %v; want the default library %q", lib, err, defaultID)
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	rt = startDesktopRuntimeForTest(t, dataDir)
	if rt.ActiveLibraryID() != second.ID {
		t.Fatalf("relaunch opened %q, want the last library %q", rt.ActiveLibraryID(), second.ID)
	}
	if lib, err := rt.Host().Resolve(ctx, ""); err != nil || lib.ID != defaultID {
		t.Fatalf("after relaunch Resolve(\"\") = %v, %v; want default %q", lib, err, defaultID)
	}
	if err := rt.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// A remembered library that is no longer available falls back to the default.
	dev, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	if err := dev.SetDesktopLastLibraryID(ctx, gone.ID); err != nil {
		t.Fatalf("SetDesktopLastLibraryID: %v", err)
	}
	_ = dev.Close()
	rt = startDesktopRuntimeForTest(t, dataDir)
	if rt.ActiveLibraryID() != defaultID {
		t.Fatalf("unavailable last library opened %q, want default %q", rt.ActiveLibraryID(), defaultID)
	}
}

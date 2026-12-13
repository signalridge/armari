package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/shell"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/testkit"
)

func TestDesktopOpsInvokeCancelUnknownAndEvents(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	reg := op.NewRegistry()
	if err := ops.RegisterAll(reg, ops.Deps{
		Paper: ops.PaperDeps{
			Papers:     seeded.Library,
			DB:         seeded.DB,
			LibraryDir: seeded.LibraryDir,
		},
	}); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}

	bus := event.NewBus(event.Options{})
	evCh := make(chan event.Envelope, 4)
	setOpsWithEmitter(reg, bus, func(env event.Envelope) {
		evCh <- env
	})
	t.Cleanup(func() { SetOps(nil, nil) })

	pubID := seeded.Papers[0].Paper.ID
	outStr, err := (Ops{}).Invoke(context.Background(), "paper.get", `{"selector":{"id":"`+pubID+`"}}`)
	if err != nil {
		t.Fatalf("Ops.Invoke paper.get: %v", err)
	}
	var got ops.PaperGetOut
	if err := json.Unmarshal([]byte(outStr), &got); err != nil || got.ID != pubID {
		t.Fatalf("unexpected Ops.Invoke output: %s (%v)", outStr, err)
	}

	// Unknown operation returns structured CodeNotFound with CommitNotCommitted.
	_, errUnk := (Ops{}).Invoke(context.Background(), "unknown.op", `{}`)
	eUnk, ok := errs.As(errUnk)
	if !ok || eUnk.Code != errs.CodeNotFound || eUnk.CommitState != errs.CommitNotCommitted {
		t.Fatalf("expected structured notFound for unknown.op, got %v", errUnk)
	}
	var wireErr errs.Error
	if err := json.Unmarshal([]byte(errUnk.Error()), &wireErr); err != nil || wireErr.Code != errs.CodeNotFound {
		t.Fatalf("expected JSON-encoded error string for JS client, got %q (%v)", errUnk.Error(), err)
	}

	// Canceled context returns CodeCanceled.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, errCancel := (Ops{}).Invoke(cctx, "paper.get", `{"selector":{"id":"`+pubID+`"}}`)
	if !errors.Is(errCancel, errs.New(errs.CodeCanceled, "")) {
		t.Fatalf("expected canceled error, got %v", errCancel)
	}

	// Event bus forwards envelopes to desktop emitter.
	bus.Publish(event.DomainPaper, pubID)
	select {
	case env := <-evCh:
		if env.Domain != event.DomainPaper || len(env.IDs) != 1 || env.IDs[0] != pubID {
			t.Fatalf("unexpected forwarded event: %+v", env)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for forwarded event")
	}
}

func TestDesktopOps_FreshDataDirPrivacyModeAndOutboundApproval(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	libDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_DATA_DIR", dataDir)
	t.Setenv("ARMARI_LIBRARY_DIR", libDir)
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	rt := shell.NewDesktopRuntime(NewHostBridge())
	if err := rt.Start(ctx, "0.1.0-test", false); err != nil {
		t.Fatalf("DesktopRuntime.Start: %v", err)
	}
	completeDesktopSetup(t, rt)
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	})

	c := rt.Container()
	if c == nil || c.LibraryID == "" || c.LibraryID == "default" {
		t.Fatalf("expected Container.LibraryID to be a real device.db binding ID, got %q", c.LibraryID)
	}

	// 1. app.get through desktop Ops.Invoke must report the active binding ID, not "default".
	appRaw, err := (Ops{}).Invoke(ctx, "app.get", `{}`)
	if err != nil {
		t.Fatalf("Ops.Invoke app.get: %v", err)
	}
	var appOut ops.AppGetOut
	if err := json.Unmarshal([]byte(appRaw), &appOut); err != nil {
		t.Fatalf("unmarshal app.get: %v", err)
	}
	if appOut.LibraryID != c.LibraryID {
		t.Fatalf("app.get libraryId = %q, want active device binding ID %q", appOut.LibraryID, c.LibraryID)
	}

	// 2. privacy.get reads the initial offline state.
	pGetRaw, err := (Ops{}).Invoke(ctx, "privacy.get", `{}`)
	if err != nil {
		t.Fatalf("Ops.Invoke privacy.get: %v", err)
	}
	var pGet ops.PrivacyGetOut
	if err := json.Unmarshal([]byte(pGetRaw), &pGet); err != nil {
		t.Fatalf("unmarshal privacy.get: %v", err)
	}
	if pGet.EffectiveMode != "offline" {
		t.Fatalf("initial effectiveMode = %q, want offline", pGet.EffectiveMode)
	}

	// 3. privacy.set switches libraryNetworkMode to identifiers_only using desktop default caller.
	setPayload, err := json.Marshal(map[string]any{
		"libraryNetworkMode":     "identifiers_only",
		"expectedConfigRevision": pGet.ConfigRevision,
		"expectedPolicyRevision": pGet.PolicyRevision,
	})
	if err != nil {
		t.Fatalf("marshal privacy.set: %v", err)
	}
	pSetRaw, err := (Ops{}).Invoke(ctx, "privacy.set", string(setPayload))
	if err != nil {
		t.Fatalf("Ops.Invoke privacy.set: %v", err)
	}
	var pSet ops.PrivacySetOut
	if err := json.Unmarshal([]byte(pSetRaw), &pSet); err != nil {
		t.Fatalf("unmarshal privacy.set: %v", err)
	}
	if pSet.State.LibraryNetworkMode != "identifiers_only" || pSet.State.EffectiveMode != "identifiers_only" {
		t.Fatalf("after privacy.set state = %+v, want identifiers_only", pSet.State)
	}

	// 4. approval.grant approves an outbound source for the active library.
	grantRaw, err := (Ops{}).Invoke(ctx, "approval.grant", `{"purpose":"graph","targetUrl":"https://api.openalex.org"}`)
	if err != nil {
		t.Fatalf("Ops.Invoke approval.grant: %v", err)
	}
	var grantOut ops.ApprovalGrantOut
	if err := json.Unmarshal([]byte(grantRaw), &grantOut); err != nil {
		t.Fatalf("unmarshal approval.grant: %v", err)
	}
	if grantOut.Approval == nil || grantOut.Approval.LibraryID != c.LibraryID {
		t.Fatalf("approval.grant returned %+v, want LibraryID %q", grantOut.Approval, c.LibraryID)
	}

	// 5. approval.list returns the granted approval for the active library.
	listRaw, err := (Ops{}).Invoke(ctx, "approval.list", `{}`)
	if err != nil {
		t.Fatalf("Ops.Invoke approval.list: %v", err)
	}
	var listOut ops.ApprovalListOut
	if err := json.Unmarshal([]byte(listRaw), &listOut); err != nil {
		t.Fatalf("unmarshal approval.list: %v", err)
	}
	if len(listOut.Items) != 1 || listOut.Items[0].ID != grantOut.Approval.ID {
		t.Fatalf("approval.list items = %+v, want [%s]", listOut.Items, grantOut.Approval.ID)
	}

	// 6. approval.revoke by targetUrl revokes the active library's approval.
	revokeRaw, err := (Ops{}).Invoke(ctx, "approval.revoke", `{"purpose":"graph","targetUrl":"https://api.openalex.org"}`)
	if err != nil {
		t.Fatalf("Ops.Invoke approval.revoke: %v", err)
	}
	var revokeOut ops.ApprovalRevokeOut
	if err := json.Unmarshal([]byte(revokeRaw), &revokeOut); err != nil {
		t.Fatalf("unmarshal approval.revoke: %v", err)
	}
	if !revokeOut.Revoked {
		t.Fatalf("expected approval.revoke by targetUrl to revoke active approval, got %+v", revokeOut)
	}

	// 7. Embedded daemon client calling with -L default must also resolve to the active library ID.
	dClient, err := rt.DaemonServer().Client()
	if err != nil {
		t.Fatalf("DaemonServer.Client: %v", err)
	}
	defer dClient.Close()
	dGrantRaw, err := dClient.Invoke(ctx, daemon.Caller{
		Transport: string(op.TransportCLI),
		LibraryID: "default",
		Subject:   "local-owner",
		ClientID:  "test-cli",
	}, "approval.grant", []byte(`{"purpose":"graph","targetUrl":"https://api.semanticscholar.org"}`))
	if err != nil {
		t.Fatalf("daemon Invoke approval.grant with -L default: %v", err)
	}
	var dGrant ops.ApprovalGrantOut
	if err := json.Unmarshal(dGrantRaw, &dGrant); err != nil {
		t.Fatalf("unmarshal daemon approval.grant: %v", err)
	}
	if dGrant.Approval == nil || dGrant.Approval.LibraryID != c.LibraryID {
		t.Fatalf("daemon approval.grant LibraryID = %+v, want %q", dGrant.Approval, c.LibraryID)
	}

	// 8. Bind a second library in device.db. The desktop runs on the shared
	// resident host, so it serves every bound library: the embedded daemon
	// opens it lazily for -L research-b and SwitchLibrary retargets the UI.
	libBDir := t.TempDir()
	libBAttDir := filepath.Join(libBDir, "attachments")
	dbB, err := store.Open(ctx, libBDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open(libB): %v", err)
	}
	dbBPath := dbB.DBPath()
	if err := dbB.Close(); err != nil {
		t.Fatalf("close libB seed store: %v", err)
	}
	libB, err := c.Device.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "research-b",
		DBPath:        dbBPath,
		AttachmentDir: libBAttDir,
		NetworkMode:   device.NetworkOffline,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary(research-b): %v", err)
	}

	appGetViaDaemon := func(sel string) string {
		t.Helper()
		raw, err := dClient.Invoke(ctx, daemon.Caller{
			Transport: string(op.TransportCLI),
			LibraryID: sel,
			Subject:   "local-owner",
			ClientID:  "test-cli",
		}, "app.get", []byte(`{}`))
		if err != nil {
			t.Fatalf("daemon Invoke app.get -L %q: %v", sel, err)
		}
		var out ops.AppGetOut
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal daemon app.get: %v", err)
		}
		return out.LibraryID
	}
	if got := appGetViaDaemon("research-b"); got != libB.ID {
		t.Fatalf("daemon app.get -L research-b libraryId = %q, want %q", got, libB.ID)
	}
	if got := appGetViaDaemon(""); got != c.LibraryID {
		t.Fatalf("daemon app.get without -L libraryId = %q, want current library %q", got, c.LibraryID)
	}
	if rt.ActiveLibraryID() != c.LibraryID {
		t.Fatalf("routing -L research-b must not change the current library, got %q", rt.ActiveLibraryID())
	}

	// SwitchLibrary redirects DefaultCaller and Ops.Invoke without restarting.
	if got := DefaultCaller().LibraryID; got != c.LibraryID {
		t.Fatalf("DefaultCaller().LibraryID before switch = %q, want %q", got, c.LibraryID)
	}
	if err := rt.SwitchLibrary(ctx, "research-b"); err != nil {
		t.Fatalf("SwitchLibrary(research-b): %v", err)
	}
	if got := DefaultCaller().LibraryID; got != libB.ID {
		t.Fatalf("DefaultCaller().LibraryID after switch = %q, want %q", got, libB.ID)
	}

	appBRaw, err := (Ops{}).Invoke(ctx, "app.get", `{}`)
	if err != nil {
		t.Fatalf("Ops.Invoke app.get after switch: %v", err)
	}
	var appBOut ops.AppGetOut
	if err := json.Unmarshal([]byte(appBRaw), &appBOut); err != nil {
		t.Fatalf("unmarshal app.get after switch: %v", err)
	}
	if appBOut.LibraryID != libB.ID {
		t.Fatalf("app.get libraryId after switch = %q, want %q", appBOut.LibraryID, libB.ID)
	}

	// Library B starts offline with 0 approvals (isolated from library A).
	listBRaw, err := (Ops{}).Invoke(ctx, "approval.list", `{}`)
	if err != nil {
		t.Fatalf("Ops.Invoke approval.list for libB: %v", err)
	}
	var listBOut ops.ApprovalListOut
	if err := json.Unmarshal([]byte(listBRaw), &listBOut); err != nil {
		t.Fatalf("unmarshal approval.list for libB: %v", err)
	}
	if len(listBOut.Items) != 0 {
		t.Fatalf("expected 0 approvals for libB, got %+v", listBOut.Items)
	}
	// Non-interactive callers do not follow the UI: no -L means the stable default library (M-I-35).
	if got := appGetViaDaemon(""); got != c.LibraryID {
		t.Fatalf("daemon app.get without -L after switch = %q, want default %q", got, c.LibraryID)
	}
	if got := appGetViaDaemon("research-b"); got != libB.ID {
		t.Fatalf("daemon app.get -L research-b = %q, want %q", got, libB.ID)
	}

	// Switching back reuses the open library A; both stay open under one host.
	if err := rt.SwitchLibrary(ctx, c.LibraryID); err != nil {
		t.Fatalf("SwitchLibrary(back): %v", err)
	}
	if got := DefaultCaller().LibraryID; got != c.LibraryID {
		t.Fatalf("DefaultCaller().LibraryID after switching back = %q, want %q", got, c.LibraryID)
	}
	if rt.Container() != c {
		t.Fatal("switching back must reuse library A's container, not reopen it")
	}
	if err := rt.SwitchLibrary(ctx, "no-such-library"); err == nil {
		t.Fatal("SwitchLibrary(unknown) must fail")
	} else if e, ok := errs.As(err); !ok || e.Code != errs.CodeNotFound {
		t.Fatalf("SwitchLibrary(unknown) err = %v, want CodeNotFound", err)
	}
	if got := rt.ActiveLibraryID(); got != c.LibraryID {
		t.Fatalf("failed switch must keep the current library, got %q", got)
	}

	// Static SetLibraryID also switches active library cleanly.
	if err := rt.SwitchLibrary(ctx, "research-b"); err != nil {
		t.Fatalf("SwitchLibrary(research-b) again: %v", err)
	}
	SetLibraryID(libB.ID)
	grantBRaw, err := (Ops{}).Invoke(ctx, "approval.grant", `{"purpose":"graph","targetUrl":"https://api.crossref.org"}`)
	if err != nil {
		t.Fatalf("Ops.Invoke approval.grant for libB: %v", err)
	}
	var grantBOut ops.ApprovalGrantOut
	if err := json.Unmarshal([]byte(grantBRaw), &grantBOut); err != nil {
		t.Fatalf("unmarshal approval.grant for libB: %v", err)
	}
	if grantBOut.Approval == nil || grantBOut.Approval.LibraryID != libB.ID {
		t.Fatalf("libB approval.grant = %+v, want LibraryID %q", grantBOut.Approval, libB.ID)
	}

	// Clearing runtime clears ActiveLibraryID (never falls back to "default").
	SetOps(nil, nil)
	if got := DefaultCaller().LibraryID; got != "" {
		t.Fatalf("DefaultCaller().LibraryID after SetOps(nil, nil) = %q, want empty", got)
	}
}

// completeDesktopSetup finishes the first-run wizard on a runtime that started
// over a fresh data directory, the way the UI does.
func completeDesktopSetup(t *testing.T, rt *shell.DesktopRuntime) {
	t.Helper()
	ctx := context.Background()
	st, err := rt.SetupStatus(ctx)
	if err != nil {
		t.Fatalf("SetupStatus: %v", err)
	}
	if !st.Needed {
		return
	}
	if _, err := rt.CompleteSetup(ctx, shell.SetupInput{}); err != nil {
		t.Fatalf("CompleteSetup: %v", err)
	}
}

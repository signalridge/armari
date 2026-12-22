package ops_test

import (
	"context"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/errs"
)

type stubCatalog struct{ entries []ops.LibraryEntry }

func (s stubCatalog) Libraries(context.Context, bool) ([]ops.LibraryEntry, error) {
	return s.entries, nil
}

type stubSwitcher struct{ got []string }

func (s *stubSwitcher) SwitchLibrary(_ context.Context, sel string) error {
	s.got = append(s.got, sel)
	return nil
}

func newSwitchRegistry(t *testing.T, sw ops.LibrarySwitcher) *op.Registry {
	t.Helper()
	reg := op.NewRegistry()
	err := ops.RegisterLibrarySwitch(reg, ops.LibraryDeps{
		CommonDeps: ops.CommonDeps{BoundLibraryID: "lib-b"},
		Catalog: stubCatalog{entries: []ops.LibraryEntry{
			{ID: "lib-a", Name: "default", AttachmentDir: "/data/a/library", Available: true, PaperCount: 3},
			{ID: "lib-b", Name: "second", AttachmentDir: "/data/b/att", Available: true, PaperCount: 0},
			{ID: "lib-c", Name: "gone", AttachmentDir: "/mnt/gone/att", Reason: "library database does not exist at /mnt/gone/armari.db", PaperCount: -1},
		}},
		Switcher: sw,
	})
	if err != nil {
		t.Fatalf("RegisterLibrarySwitch: %v", err)
	}
	return reg
}

func desktopCaller() op.Caller {
	c := localOwnerCaller()
	c.Transport = op.TransportDesktop
	c.Host = op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true}
	return c
}

func TestLibraryListReportsCurrentAvailabilityAndCounts(t *testing.T) {
	reg := newSwitchRegistry(t, &stubSwitcher{})
	out, err := invokeOp[ops.LibraryListOut](t, reg, desktopCaller(), "library.list", ops.LibraryListIn{})
	if err != nil {
		t.Fatalf("library.list: %v", err)
	}
	if len(out.Libraries) != 3 {
		t.Fatalf("libraries = %+v, want 3", out.Libraries)
	}
	byID := map[string]ops.LibraryItemView{}
	for _, l := range out.Libraries {
		byID[l.ID] = l
	}
	if !byID["lib-b"].Current || byID["lib-a"].Current || byID["lib-c"].Current {
		t.Fatalf("current flag must follow the registry's bound library: %+v", out.Libraries)
	}
	if a := byID["lib-a"]; !a.Available || a.PaperCount == nil || *a.PaperCount != 3 || a.AttachmentDir != "/data/a/library" {
		t.Fatalf("lib-a = %+v", a)
	}
	if b := byID["lib-b"]; b.PaperCount == nil || *b.PaperCount != 0 {
		t.Fatalf("an empty library must report paperCount 0, got %+v", b)
	}
	c := byID["lib-c"]
	if c.Available || c.PaperCount != nil || c.UnavailableReason == "" {
		t.Fatalf("unavailable library must carry a reason and no count: %+v", c)
	}
}

func TestLibraryListHidesPathsFromCallersWithoutPathAccess(t *testing.T) {
	reg := newSwitchRegistry(t, &stubSwitcher{})
	c := desktopCaller()
	c.Host.Paths = false
	out, err := invokeOp[ops.LibraryListOut](t, reg, c, "library.list", ops.LibraryListIn{})
	if err != nil {
		t.Fatalf("library.list: %v", err)
	}
	for _, l := range out.Libraries {
		if l.AttachmentDir != "" {
			t.Fatalf("%s leaked attachment dir %q", l.ID, l.AttachmentDir)
		}
		if l.ID == "lib-c" && l.UnavailableReason != "library is unavailable" {
			t.Fatalf("unavailable reason must not embed local paths, got %q", l.UnavailableReason)
		}
	}
}

func TestLibrarySwitchIsDesktopOnly(t *testing.T) {
	sw := &stubSwitcher{}
	reg := newSwitchRegistry(t, sw)

	out, err := invokeOp[ops.LibrarySwitchOut](t, reg, desktopCaller(), "library.switch", ops.LibrarySwitchIn{Library: "second"})
	if err != nil {
		t.Fatalf("desktop library.switch: %v", err)
	}
	if out.LibraryID != "lib-b" || len(sw.got) != 1 || sw.got[0] != "lib-b" {
		t.Fatalf("out=%+v switched=%v", out, sw.got)
	}

	for name, caller := range map[string]op.Caller{
		"cli":        localCLICaller(),
		"mcp-stdio":  {Transport: op.TransportMCPStdio, Locality: op.LocalityLocal, LibraryID: "lib-b", Scopes: op.NewScopes(op.ScopeRead, op.ScopeWrite)},
		"http":       remoteReadCaller(),
		"mcp-remote": {Transport: op.TransportMCPHTTP, Locality: op.LocalityRemote, LibraryID: "lib-b", Scopes: op.NewScopes(op.ScopeRead, op.ScopeWrite)},
	} {
		if _, err := invokeOp[ops.LibrarySwitchOut](t, reg, caller, "library.switch", ops.LibrarySwitchIn{Library: "default"}); err == nil {
			t.Fatalf("%s caller switched library", name)
		}
	}
	if len(sw.got) != 1 {
		t.Fatalf("non-desktop callers reached the switcher: %v", sw.got)
	}

	// Remote tokens must not enumerate sibling libraries either.
	if _, err := invokeOp[ops.LibraryListOut](t, reg, remoteReadCaller(), "library.list", ops.LibraryListIn{}); err == nil {
		t.Fatal("remote caller listed libraries")
	}
}

func TestLibrarySwitchPropagatesUnavailable(t *testing.T) {
	reg := op.NewRegistry()
	err := ops.RegisterLibrarySwitch(reg, ops.LibraryDeps{
		Catalog:  stubCatalog{entries: []ops.LibraryEntry{{ID: "lib-c", Name: "gone", Reason: "missing", PaperCount: -1}}},
		Switcher: failingSwitcher{},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, ierr := invokeOp[ops.LibrarySwitchOut](t, reg, desktopCaller(), "library.switch", ops.LibrarySwitchIn{Library: "gone"})
	if ierr == nil || ierr.Code != errs.CodeUnavailable {
		t.Fatalf("err = %v, want unavailable", ierr)
	}
	// Only a binding id or name selects a library; anything else is not found.
	if _, ierr := invokeOp[ops.LibrarySwitchOut](t, reg, desktopCaller(), "library.switch", ops.LibrarySwitchIn{Library: "some-library-uuid"}); ierr == nil || ierr.Code != errs.CodeNotFound {
		t.Fatalf("unknown selector err = %v, want notFound", ierr)
	}
	if _, ierr := invokeOp[ops.LibrarySwitchOut](t, reg, desktopCaller(), "library.switch", ops.LibrarySwitchIn{Library: "  "}); ierr == nil || ierr.Code != errs.CodeInvalidArgument {
		t.Fatalf("blank selector err = %v, want invalidArgument", ierr)
	}
}

type failingSwitcher struct{}

func (failingSwitcher) SwitchLibrary(context.Context, string) error {
	return errs.New(errs.CodeUnavailable, `library "gone" is unavailable`)
}

type stubLibraryManager struct {
	renamed     []string
	deleted     []string
	singleLib   bool
	rejectDup   bool
	lastDelOpts ops.LibraryDeleteOptions
}

func (m *stubLibraryManager) RenameLibrary(_ context.Context, sel, name string, dryRun bool) (ops.LibraryRenameResult, error) {
	if m.rejectDup && name == "default" {
		return ops.LibraryRenameResult{}, errs.New(errs.CodeAlreadyExists, `library "default" already exists`).
			WithCommitState(errs.CommitNotCommitted)
	}
	if !dryRun {
		m.renamed = append(m.renamed, sel+"->"+name)
	}
	return ops.LibraryRenameResult{ID: "lib-b", PreviousName: "second", Name: name}, nil
}

func (m *stubLibraryManager) DeleteLibrary(_ context.Context, sel string, opts ops.LibraryDeleteOptions) (ops.LibraryDeleteResult, error) {
	m.lastDelOpts = opts
	if m.singleLib {
		return ops.LibraryDeleteResult{}, errs.New(errs.CodeConflict, "cannot delete the only library on this device").
			WithCommitState(errs.CommitNotCommitted)
	}
	if !opts.DryRun {
		m.deleted = append(m.deleted, sel)
	}
	return ops.LibraryDeleteResult{
		DeletedID:       "lib-b",
		DeletedName:     "second",
		ActiveLibraryID: "lib-a",
		AttachmentDir:   "/data/b/att",
		PurgedFiles:     opts.PurgeFiles,
	}, nil
}

func TestLibraryRenameAndDeleteOps(t *testing.T) {
	mgr := &stubLibraryManager{rejectDup: true}
	reg := op.NewRegistry()
	err := ops.RegisterLibrarySwitch(reg, ops.LibraryDeps{
		CommonDeps: ops.CommonDeps{BoundLibraryID: "lib-a"},
		Catalog: stubCatalog{entries: []ops.LibraryEntry{
			{ID: "lib-a", Name: "default", AttachmentDir: "/data/a/library", Available: true, PaperCount: 3},
			{ID: "lib-b", Name: "second", AttachmentDir: "/data/b/att", Available: true, PaperCount: 1},
		}},
		Switcher: &stubSwitcher{},
		Manager:  mgr,
	})
	if err != nil {
		t.Fatalf("RegisterLibrarySwitch: %v", err)
	}

	// Dry-run rename does not mutate manager.
	renDry, ierr := invokeOp[ops.LibraryRenameOut](t, reg, desktopCaller(), "library.rename", ops.LibraryRenameIn{
		IdempotentMeta: ops.IdempotentMeta{DryRun: true},
		Library:        "second",
		Name:           "papers",
	})
	if ierr != nil || !renDry.DryRun || renDry.Name != "papers" || len(mgr.renamed) != 0 {
		t.Fatalf("dry-run rename = (%+v, %v), calls=%v", renDry, ierr, mgr.renamed)
	}

	// Real rename via CLI succeeds and replays idempotently on same requestId.
	ren, ierr := invokeOp[ops.LibraryRenameOut](t, reg, localCLICaller(), "library.rename", ops.LibraryRenameIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "req-rename-1"},
		Library:        "second",
		Name:           "papers",
	})
	if ierr != nil || ren.LibraryID != "lib-b" || ren.Name != "papers" || len(mgr.renamed) != 1 {
		t.Fatalf("cli rename = (%+v, %v), calls=%v", ren, ierr, mgr.renamed)
	}
	renReplay, ierr := invokeOp[ops.LibraryRenameOut](t, reg, localCLICaller(), "library.rename", ops.LibraryRenameIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "req-rename-1"},
		Library:        "second",
		Name:           "papers",
	})
	if ierr != nil || renReplay.Name != "papers" || len(mgr.renamed) != 1 {
		t.Fatalf("replayed rename = (%+v, %v), calls=%v", renReplay, ierr, mgr.renamed)
	}

	// Duplicate name is rejected.
	if _, ierr := invokeOp[ops.LibraryRenameOut](t, reg, desktopCaller(), "library.rename", ops.LibraryRenameIn{
		Library: "second",
		Name:    "default",
	}); ierr == nil || ierr.Code != errs.CodeAlreadyExists {
		t.Fatalf("duplicate rename err = %v, want alreadyExists", ierr)
	}

	// Dry-run delete previews without mutating.
	delDry, ierr := invokeOp[ops.LibraryDeleteOut](t, reg, desktopCaller(), "library.delete", ops.LibraryDeleteIn{
		IdempotentMeta: ops.IdempotentMeta{DryRun: true},
		Library:        "second",
		PurgeFiles:     true,
	})
	if ierr != nil || !delDry.DryRun || delDry.Deleted || !delDry.PurgedFiles || len(mgr.deleted) != 0 {
		t.Fatalf("dry-run delete = (%+v, %v), calls=%v", delDry, ierr, mgr.deleted)
	}

	// Real delete via desktop succeeds and replays idempotently on same requestId.
	del, ierr := invokeOp[ops.LibraryDeleteOut](t, reg, desktopCaller(), "library.delete", ops.LibraryDeleteIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "req-delete-1"},
		Library:        "second",
		PurgeFiles:     true,
	})
	if ierr != nil || !del.Deleted || del.LibraryID != "lib-b" || del.ActiveLibraryID != "lib-a" || !del.PurgedFiles || len(mgr.deleted) != 1 || !mgr.lastDelOpts.CallerIsDesktop {
		t.Fatalf("desktop delete = (%+v, %v), calls=%v, opts=%+v", del, ierr, mgr.deleted, mgr.lastDelOpts)
	}
	// The retry may come from a session bound to another library by now, for
	// example because the deleted one was active.
	retry := desktopCaller()
	retry.LibraryID = "lib-other"
	delReplay, ierr := invokeOp[ops.LibraryDeleteOut](t, reg, retry, "library.delete", ops.LibraryDeleteIn{
		IdempotentMeta: ops.IdempotentMeta{RequestID: "req-delete-1"},
		Library:        "second",
		PurgeFiles:     true,
	})
	if ierr != nil || !delReplay.Deleted || len(mgr.deleted) != 1 {
		t.Fatalf("replayed delete = (%+v, %v), calls=%v", delReplay, ierr, mgr.deleted)
	}

	// Remote / MCP callers are denied.
	if _, ierr := invokeOp[ops.LibraryDeleteOut](t, reg, remoteReadCaller(), "library.delete", ops.LibraryDeleteIn{Library: "second"}); ierr == nil {
		t.Fatal("remote caller deleted library")
	}
	if _, ierr := invokeOp[ops.LibraryRenameOut](t, reg, remoteReadCaller(), "library.rename", ops.LibraryRenameIn{Library: "second", Name: "x"}); ierr == nil {
		t.Fatal("remote caller renamed library")
	}

	// Single-library catalog refuses delete.
	singleReg := op.NewRegistry()
	if err := ops.RegisterLibrarySwitch(singleReg, ops.LibraryDeps{
		Catalog: stubCatalog{entries: []ops.LibraryEntry{{ID: "lib-a", Name: "default", Available: true}}},
		Manager: &stubLibraryManager{singleLib: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, ierr := invokeOp[ops.LibraryDeleteOut](t, singleReg, desktopCaller(), "library.delete", ops.LibraryDeleteIn{Library: "default"}); ierr == nil || ierr.Code != errs.CodeConflict {
		t.Fatalf("delete only library err = %v, want conflict", ierr)
	}
}

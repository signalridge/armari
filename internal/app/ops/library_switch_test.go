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

package resident_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

func firstRunHost(t *testing.T, dataDir string) *resident.Host {
	t.Helper()
	cfgMgr, secStore := newHostEnv(t)
	h, err := resident.NewHost(context.Background(), dataDir, "", "1.0.0-test", resident.HostOptions{
		CfgMgr: cfgMgr, SecStore: secStore, FirstRun: true,
	})
	if err != nil {
		t.Fatalf("NewHost(FirstRun) %s: %v", dataDir, err)
	}
	t.Cleanup(h.CloseAll)
	return h
}

func TestClassifyDataDir(t *testing.T) {
	root := t.TempDir()
	mk := func(name string, files ...string) string {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			p := filepath.Join(dir, f)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	cases := []struct {
		name string
		dir  string
		want resident.DataDirState
		fail bool
	}{
		{"absent with parent", filepath.Join(root, "absent"), resident.DataDirFresh, false},
		{"empty", mk("empty"), resident.DataDirFresh, false},
		{"only config", mk("cfg", "config.toml"), resident.DataDirFresh, false},
		{"device.db", mk("dev", "device.db"), resident.DataDirInitialized, false},
		{"armari.db", mk("legacy", "armari.db"), resident.DataDirInitialized, false},
		{"libraries dir", mk("multi", "libraries/x/armari.db"), resident.DataDirInitialized, false},
		{"missing volume", filepath.Join(root, "no-such-volume", "armari"), resident.DataDirInitialized, true},
	}
	for _, tc := range cases {
		got, err := resident.ClassifyDataDir(tc.dir)
		if tc.fail {
			if e, ok := errs.As(err); !ok || e.Code != errs.CodeUnavailable {
				t.Errorf("%s: err = %v, want CodeUnavailable", tc.name, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: got %v err=%v, want %v", tc.name, got, err, tc.want)
		}
	}
}

// A fresh data directory opens without a library: nothing but device.db exists,
// and it is not bound to anything (M-H-05, the wizard decides).
func TestFirstRunFreshDirWaitsForWizard(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	h := firstRunHost(t, dataDir)
	if !h.NeedsSetup() {
		t.Fatal("fresh data dir must need setup")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "armari.db")); !os.IsNotExist(err) {
		t.Fatalf("armari.db must not exist before the wizard completes (stat err=%v)", err)
	}
	bindings, err := h.Bindings(context.Background())
	if err != nil || len(bindings) != 0 {
		t.Fatalf("Bindings = %+v err=%v, want none", bindings, err)
	}
}

func TestFirstRunCreateFirstLibraryAppliesChoices(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	attDir := filepath.Join(t.TempDir(), "papers")
	h := firstRunHost(t, dataDir)

	lib, err := h.CreateFirstLibrary(ctx, resident.InitLibraryInput{
		Name: "Reading list", LibraryDir: attDir, NetworkMode: device.NetworkIdentifiersOnly,
	})
	if err != nil {
		t.Fatalf("CreateFirstLibrary: %v", err)
	}
	if h.NeedsSetup() {
		t.Fatal("setup must be done after the library exists")
	}
	b, err := h.LookupBinding(ctx, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b.Name != "Reading list" || b.NetworkMode != device.NetworkIdentifiersOnly {
		t.Fatalf("binding = %+v, want chosen name and network mode", b)
	}
	if want := filepath.Join(dataDir, "armari.db"); filepath.Clean(b.DBPath) != resolved(t, want) {
		t.Fatalf("db path = %s, want %s (first library lives in the data dir)", b.DBPath, want)
	}
	if fi, err := os.Stat(attDir); err != nil || !fi.IsDir() {
		t.Fatalf("attachment dir %s not created: %v", attDir, err)
	}
	// The library in the data directory is the default whatever its name.
	if got, err := h.Resolve(ctx, ""); err != nil || got.ID != lib.ID {
		t.Fatalf("Resolve(\"\") = %v err=%v, want the lone library", got, err)
	}
	if _, err := h.CreateFirstLibrary(ctx, resident.InitLibraryInput{}); err == nil {
		t.Fatal("a second CreateFirstLibrary must be refused")
	}
}

func resolved(t *testing.T, p string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, filepath.Base(p))
}

// After the wizard the next launch goes straight to the library, and a wizard
// that never finished (no binding) shows again.
func TestFirstRunRelaunch(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	h := firstRunHost(t, dataDir)
	lib, err := h.CreateFirstLibrary(ctx, resident.InitLibraryInput{})
	if err != nil {
		t.Fatal(err)
	}
	if lib.Name != resident.DefaultLibraryName {
		t.Fatalf("empty name must keep %q, got %q", resident.DefaultLibraryName, lib.Name)
	}
	h.CloseAll()

	h2 := firstRunHost(t, dataDir)
	if h2.NeedsSetup() {
		t.Fatal("relaunch after the wizard must not need setup")
	}
	if got, err := h2.Resolve(ctx, ""); err != nil || got.ID != lib.ID {
		t.Fatalf("relaunch Resolve = %v err=%v, want %s", got, err, lib.ID)
	}
}

// A crash between creating the database and registering the binding leaves an
// unbound database; the wizard shows again and adopts it instead of failing.
func TestFirstRunAdoptsInterruptedInit(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	dev, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatal(err)
	}
	_ = dev.Close()
	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	h2 := firstRunHost(t, dataDir)
	if !h2.NeedsSetup() {
		t.Fatal("device.db without a binding must show the wizard again")
	}
	lib, err := h2.CreateFirstLibrary(ctx, resident.InitLibraryInput{Name: "Lab"})
	if err != nil {
		t.Fatalf("CreateFirstLibrary over leftover database: %v", err)
	}
	b, err := h2.LookupBinding(ctx, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := resolved(t, filepath.Join(dataDir, "armari.db")); filepath.Clean(b.DBPath) != want {
		t.Fatalf("leftover database must be adopted in place: db path = %s, want %s", b.DBPath, want)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "libraries")); !os.IsNotExist(err) {
		t.Fatalf("adoption must not create libraries/ (stat err=%v)", err)
	}
}

// Nothing is written, not even device.db, until the user confirms the wizard.
func TestFirstRunFreshDirWritesNothingBeforeConfirm(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	h := firstRunHost(t, dataDir)
	if !h.NeedsSetup() {
		t.Fatal("fresh data dir must need setup")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "device.db")); !os.IsNotExist(err) {
		t.Fatalf("device.db exists before the wizard completes (stat err=%v)", err)
	}
	if _, err := h.CreateFirstLibrary(context.Background(), resident.InitLibraryInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "device.db")); err != nil {
		t.Fatalf("device.db missing after the wizard: %v", err)
	}
}

// An attachment folder that cannot be created fails cleanly: the wizard can retry
// with another folder, with nothing registered in between.
func TestFirstRunUnusableAttachmentDirRetriesCleanly(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	h := firstRunHost(t, dataDir)
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.CreateFirstLibrary(ctx, resident.InitLibraryInput{LibraryDir: filepath.Join(blocker, "papers")}); err == nil {
		t.Fatal("a folder under a regular file must be refused")
	}
	if !h.NeedsSetup() {
		t.Fatal("a failed attempt must keep the wizard open")
	}
	if bs, _ := h.Bindings(ctx); len(bs) != 0 {
		t.Fatalf("bindings after a failed attempt = %+v, want none", bs)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "armari.db")); !os.IsNotExist(err) {
		t.Fatalf("armari.db left behind (stat err=%v)", err)
	}
	if _, err := h.CreateFirstLibrary(ctx, resident.InitLibraryInput{LibraryDir: filepath.Join(t.TempDir(), "papers")}); err != nil {
		t.Fatalf("retry with a valid folder: %v", err)
	}
}

// The library whose database sits in the data directory is the default: a bare
// resolve stays on it, and `library init` without -L refuses to add a second one.
func TestFirstLibraryIsTheStableDefault(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	h := firstRunHost(t, dataDir)
	lib, err := h.CreateFirstLibrary(ctx, resident.InitLibraryInput{Name: "Lab"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resident.InitLibrary(ctx, h.DeviceStore(), resident.InitLibraryInput{
		DataDir: dataDir, AppVersion: "1.0.0-test",
	}); err == nil {
		t.Fatal(`init without -L must refuse while the data-dir library "Lab" exists`)
	}
	if _, err := resident.InitLibrary(ctx, h.DeviceStore(), resident.InitLibraryInput{
		DataDir: dataDir, Name: "other", AppVersion: "1.0.0-test",
	}); err != nil {
		t.Fatalf("a named second library is fine: %v", err)
	}
	h.CloseAll()

	h2 := firstRunHost(t, dataDir)
	if got, err := h2.Resolve(ctx, ""); err != nil || got.ID != lib.ID {
		t.Fatalf("after restart Resolve(\"\") = %v err=%v, want %s (the data-dir library)", got, err, lib.ID)
	}
}

// An initialized data directory whose library is gone is a fault, not a fresh
// install: the wizard must not paper over a missing volume (M-H-05).
func TestFirstRunDoesNotCoverMissingLibrary(t *testing.T) {
	cfgMgr, secStore := newHostEnv(t)
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	h := firstRunHost(t, dataDir)
	if _, err := h.CreateFirstLibrary(ctx, resident.InitLibraryInput{}); err != nil {
		t.Fatal(err)
	}
	h.CloseAll()
	if err := os.Remove(filepath.Join(dataDir, "armari.db")); err != nil {
		t.Fatal(err)
	}
	_, err := resident.NewHost(ctx, dataDir, "", "1.0.0-test", resident.HostOptions{CfgMgr: cfgMgr, SecStore: secStore, FirstRun: true})
	if err == nil {
		t.Fatal("a bound library with a missing database must fail closed, not reopen the wizard")
	}

	// Same for a data directory under a volume that is not mounted.
	_, err = resident.NewHost(ctx, filepath.Join(t.TempDir(), "gone", "armari"), "", "1.0.0-test",
		resident.HostOptions{CfgMgr: cfgMgr, SecStore: secStore, FirstRun: true})
	if err == nil {
		t.Fatal("a data directory without a parent must fail closed")
	}
}

// Headless hosts never create a library on their own.
func TestHeadlessStillFailsClosedOnFreshDir(t *testing.T) {
	cfgMgr, secStore := newHostEnv(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	if _, err := resident.NewHost(context.Background(), dataDir, "", "1.0.0-test", resident.HostOptions{
		CfgMgr: cfgMgr, SecStore: secStore, Headless: true,
	}); err == nil {
		t.Fatal("headless NewHost on a fresh dir must fail closed")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "device.db")); !os.IsNotExist(err) {
		t.Fatalf("headless NewHost created device.db (stat err=%v)", err)
	}
}

func TestInitLibraryValidatesAndCleansUp(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dev, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()

	for _, in := range []resident.InitLibraryInput{
		{DataDir: dataDir, Name: "bad\x00name"},
		{DataDir: dataDir, Name: "../escape"},
		{DataDir: dataDir, Name: `a\b`},
		{DataDir: dataDir, Name: ".."},
		{DataDir: dataDir, NetworkMode: "carrier-pigeon"},
	} {
		in.AppVersion = "1.0.0-test"
		if _, err := resident.InitLibrary(ctx, dev, in); err == nil {
			t.Errorf("InitLibrary(%+v) must be refused", in)
		}
	}

	shared := filepath.Join(t.TempDir(), "shared")
	if _, err := resident.InitLibrary(ctx, dev, resident.InitLibraryInput{
		DataDir: dataDir, Name: "a", LibraryDir: shared, AppVersion: "1.0.0-test",
	}); err != nil {
		t.Fatalf("first InitLibrary: %v", err)
	}
	// A second library on the same attachment folder fails at registration and
	// must leave no database behind.
	_, err = resident.InitLibrary(ctx, dev, resident.InitLibraryInput{
		DataDir: dataDir, Name: "b", LibraryDir: shared, AppVersion: "1.0.0-test",
	})
	if err == nil {
		t.Fatal("two libraries sharing one attachment dir must be refused")
	}
	if _, serr := os.Stat(filepath.Join(dataDir, "libraries", "b")); !os.IsNotExist(serr) {
		t.Fatalf("failed init left %s behind (stat err=%v)", filepath.Join(dataDir, "libraries", "b"), serr)
	}
	bindings, _ := dev.ListLibraries(ctx)
	if len(bindings) != 1 {
		t.Fatalf("bindings = %+v, want only the first library", bindings)
	}
	if _, err := resident.InitLibrary(ctx, dev, resident.InitLibraryInput{DataDir: dataDir, Name: "a", AppVersion: "1.0.0-test"}); err == nil {
		t.Fatal("re-initializing an existing library name must be refused")
	}
}

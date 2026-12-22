package resident_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
)

func TestHostRenameAndDeleteLibraryLifecycle(t *testing.T) {
	cfgMgr, secStore := newHostEnv(t)
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	dev, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	// Use the real production layout: root DB in dataDir + named DB in dataDir/libraries/<name>.
	defBind, err := resident.InitLibrary(ctx, dev, resident.InitLibraryInput{
		DataDir:        dataDir,
		Name:           "default",
		AppVersion:     "1.0.0-test",
		PlaceInDataDir: true,
	})
	if err != nil {
		t.Fatalf("InitLibrary(default): %v", err)
	}
	secBind, err := resident.InitLibrary(ctx, dev, resident.InitLibraryInput{
		DataDir:    dataDir,
		Name:       "second",
		AppVersion: "1.0.0-test",
	})
	if err != nil {
		t.Fatalf("InitLibrary(second): %v", err)
	}
	_ = dev.Close()

	// Seed files + a pre-migration backup on default to verify cleanup.
	defFile := filepath.Join(defBind.AttachmentDir, "papers", "aa", "keep-def.pdf")
	secFile := filepath.Join(secBind.AttachmentDir, "papers", "bb", "keep-sec.pdf")
	preMigBak := defBind.DBPath + ".pre-v1-to-v2.bak"
	for _, p := range []string{defFile, secFile, preMigBak} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte("%PDF-1.7\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	var handoffs []string
	var deletedIDs []string
	h, err := resident.NewHost(ctx, dataDir, "", "1.0.0-test", resident.HostOptions{
		CfgMgr:       cfgMgr,
		SecStore:     secStore,
		Headless:     true,
		StartRuntime: true,
		OnLibraryDeleted: func(id string) {
			deletedIDs = append(deletedIDs, id)
		},
		OnBeforeLibraryDelete: func(_ context.Context, deletingID, fallbackID string, callerIsDesktop, dryRun bool) (string, error) {
			if !callerIsDesktop && deletingID == defBind.ID {
				return "", errs.New(errs.CodeConflict, "cannot delete active desktop library").WithCommitState(errs.CommitNotCommitted)
			}
			if !dryRun {
				handoffs = append(handoffs, deletingID+"->"+fallbackID)
			}
			return fallbackID, nil
		},
	})
	if err != nil {
		t.Fatalf("resident.NewHost: %v", err)
	}
	defer h.CloseAll()

	// 1. Rename dry-run catches invalid names and duplicate/ID collisions identically to real rename.
	if _, err := h.RenameLibrary(ctx, "second", "a/b", true); err == nil {
		t.Fatal("rename dry-run should reject path separators")
	}
	if _, err := h.RenameLibrary(ctx, "second", defBind.ID, false); err == nil {
		t.Fatal("rename should reject sibling binding ID")
	}

	// Rename "second" -> "papers"
	ren, err := h.RenameLibrary(ctx, "second", "papers", false)
	if err != nil {
		t.Fatalf("RenameLibrary: %v", err)
	}
	if ren.ID != secBind.ID || ren.PreviousName != "second" || ren.Name != "papers" {
		t.Fatalf("rename result = %+v", ren)
	}
	if _, err := h.Resolve(ctx, "papers"); err != nil {
		t.Fatalf("Resolve(papers) after rename: %v", err)
	}
	if _, err := h.RenameLibrary(ctx, "papers", "default", false); err == nil {
		t.Fatal("renaming to existing library name should fail")
	} else if coded, ok := errs.As(err); !ok || coded.Code != errs.CodeAlreadyExists {
		t.Fatalf("duplicate rename err = %v, want alreadyExists", err)
	}

	// 2. Non-desktop (CLI) delete of active desktop library is refused on both dry-run and real run.
	if _, err := h.DeleteLibrary(ctx, "default", ops.LibraryDeleteOptions{CallerIsDesktop: false, DryRun: true}); err == nil {
		t.Fatal("non-desktop dry-run delete of active desktop library should fail")
	}
	if _, err := h.DeleteLibrary(ctx, "default", ops.LibraryDeleteOptions{CallerIsDesktop: false}); err == nil {
		t.Fatal("non-desktop delete of active desktop library should fail")
	}

	// 3. Desktop delete of "default" with purgeFiles=true succeeds; only "papers" remains.
	del, err := h.DeleteLibrary(ctx, "default", ops.LibraryDeleteOptions{
		PurgeFiles:      true,
		CallerIsDesktop: true,
		ExposePaths:     true,
	})
	if err != nil {
		t.Fatalf("DeleteLibrary(default, purge=true): %v", err)
	}
	if del.DeletedID != defBind.ID || del.DeletedName != "default" || !del.PurgedFiles || del.ActiveLibraryID != secBind.ID {
		t.Fatalf("delete result = %+v", del)
	}
	if len(handoffs) != 1 || handoffs[0] != defBind.ID+"->"+secBind.ID {
		t.Fatalf("handoffs = %v", handoffs)
	}
	if len(deletedIDs) != 1 || deletedIDs[0] != defBind.ID {
		t.Fatalf("OnLibraryDeleted = %v", deletedIDs)
	}
	for _, gone := range []string{defFile, defBind.DBPath, preMigBak} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be deleted, stat err = %v", gone, err)
		}
	}
	// Sibling files and device.db must remain untouched.
	if _, err := os.Stat(secFile); err != nil {
		t.Fatalf("sibling attachment file vanished: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "device.db")); err != nil {
		t.Fatalf("device.db vanished: %v", err)
	}

	// 4. With only one library remaining, Resolve("") resolves it without ambiguity.
	sole, err := h.Resolve(ctx, "")
	if err != nil {
		t.Fatalf("Resolve('') with single remaining library: %v", err)
	}
	if sole.ID != secBind.ID || sole.Name != "papers" {
		t.Fatalf("sole library = %s (%s), want %s (papers)", sole.ID, sole.Name, secBind.ID)
	}

	// 5. Adding a second non-default library invalidates single-library fallback immediately.
	if _, err := resident.InitLibrary(ctx, h.DeviceStore(), resident.InitLibraryInput{
		DataDir:    dataDir,
		Name:       "third",
		AppVersion: "1.0.0-test",
	}); err != nil {
		t.Fatalf("InitLibrary(third): %v", err)
	}
	if _, err := h.Resolve(ctx, ""); err == nil {
		t.Fatal("Resolve('') must become ambiguous when two non-default libraries exist")
	}

	// Delete "third" with purge=true to verify libraries/third subdir cleanup, then verify last-library refusal.
	if _, err := h.DeleteLibrary(ctx, "third", ops.LibraryDeleteOptions{PurgeFiles: true, CallerIsDesktop: true}); err != nil {
		t.Fatalf("DeleteLibrary(third): %v", err)
	}
	if entries, err := os.ReadDir(filepath.Join(dataDir, "libraries", "third")); err == nil {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected libraries/third subdir removed, leftover entries = %v", names)
	} else if !os.IsNotExist(err) {
		t.Fatalf("expected libraries/third subdir removed, err = %v", err)
	}
	if _, err := h.DeleteLibrary(ctx, "papers", ops.LibraryDeleteOptions{CallerIsDesktop: true}); err == nil {
		t.Fatal("deleting the only library should fail")
	} else if coded, ok := errs.As(err); !ok || coded.Code != errs.CodeConflict {
		t.Fatalf("delete last library err = %v, want conflict", err)
	}

	// 6. Restarting a fresh Host opens cleanly with only "papers".
	h.CloseAll()
	h2, err := resident.NewHost(ctx, dataDir, "", "1.0.0-test", resident.HostOptions{
		CfgMgr:       cfgMgr,
		SecStore:     secStore,
		Headless:     true,
		StartRuntime: false,
	})
	if err != nil {
		t.Fatalf("second NewHost after deleting default: %v", err)
	}
	defer h2.CloseAll()
	reopened, err := h2.Resolve(ctx, "")
	if err != nil {
		t.Fatalf("reopened Resolve(''): %v", err)
	}
	if reopened.ID != secBind.ID || reopened.Name != "papers" {
		t.Fatalf("reopened = %s (%s), want %s (papers)", reopened.ID, reopened.Name, secBind.ID)
	}
}

func TestHostPurgeExternalAttachmentDirPreservesUnrelatedFiles(t *testing.T) {
	cfgMgr, secStore := newHostEnv(t)
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	extDir := filepath.Join(tmp, "user-docs")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Unrelated personal file in the user-chosen folder must NEVER be deleted.
	personalFile := filepath.Join(extDir, "taxes.txt")
	if err := os.WriteFile(personalFile, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}

	dev, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resident.InitLibrary(ctx, dev, resident.InitLibraryInput{
		DataDir:        dataDir,
		Name:           "default",
		AppVersion:     "1.0.0-test",
		PlaceInDataDir: true,
	}); err != nil {
		t.Fatal(err)
	}
	extBind, err := resident.InitLibrary(ctx, dev, resident.InitLibraryInput{
		DataDir:    dataDir,
		Name:       "ext",
		LibraryDir: extDir,
		AppVersion: "1.0.0-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = dev.Close()

	h, err := resident.NewHost(ctx, dataDir, "", "1.0.0-test", resident.HostOptions{
		CfgMgr:       cfgMgr,
		SecStore:     secStore,
		Headless:     true,
		StartRuntime: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.CloseAll()

	// Seed one managed attachment row + file inside extDir/papers/aa/p1/paper.pdf.
	extLib, err := h.Resolve(ctx, extBind.ID)
	if err != nil {
		t.Fatal(err)
	}
	managedRel := "papers/aa/p1/paper.pdf"
	managedFull := filepath.Join(extDir, filepath.FromSlash(managedRel))
	if err := os.MkdirAll(filepath.Dir(managedFull), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managedFull, []byte("%PDF-1.7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := extLib.DB.Writer().ExecContext(ctx,
		`INSERT INTO papers(id, seq, title, type, added_at, updated_at, private) VALUES ('p1', 1, 'T', 'article', 1, 1, 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := extLib.DB.Writer().ExecContext(ctx,
		`INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, added_at)
		 VALUES ('a1', 'p1', 'main', 'managed', ?, 'application/pdf', 'abc', 9, 1, 1)`, managedRel); err != nil {
		t.Fatal(err)
	}

	// Text extracted from the purged PDFs goes too; other folders named derived stay.
	derived := filepath.Join(extDir, "derived", strings.Repeat("ab", 32))
	ownNotes := filepath.Join(extDir, "derived", "my-notes")
	for _, d := range []string{derived, ownNotes} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := h.DeleteLibrary(ctx, "ext", ops.LibraryDeleteOptions{PurgeFiles: true, CallerIsDesktop: true}); err != nil {
		t.Fatalf("DeleteLibrary(ext, purge=true): %v", err)
	}
	if _, err := os.Stat(derived); !os.IsNotExist(err) {
		t.Fatalf("derived text should have been purged, err = %v", err)
	}
	if _, err := os.Stat(ownNotes); err != nil {
		t.Fatalf("unrelated folder under derived/ must survive: %v", err)
	}
	// Managed PDF and empty papers/ tree are removed; unrelated personal file survives!
	if _, err := os.Stat(managedFull); !os.IsNotExist(err) {
		t.Fatalf("managed PDF should have been purged, err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(extDir, "papers")); !os.IsNotExist(err) {
		t.Fatalf("empty papers/ dir should have been pruned, err = %v", err)
	}
	if _, err := os.Stat(personalFile); err != nil {
		t.Fatalf("unrelated user file must survive purge: %v", err)
	}
}

func TestHostPurgeRefusesUnavailableNestedAndSecondDefaultRename(t *testing.T) {
	cfgMgr, secStore := newHostEnv(t)
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	storageRoot := filepath.Join(tmp, "storage")
	nestedDir := filepath.Join(storageRoot, "papers")

	dev, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatal(err)
	}
	// Root library named "research" (not "default") with attachment dir at storageRoot.
	if _, err := resident.InitLibrary(ctx, dev, resident.InitLibraryInput{
		DataDir:        dataDir,
		Name:           "research",
		LibraryDir:     storageRoot,
		AppVersion:     "1.0.0-test",
		PlaceInDataDir: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Sibling library nested inside storageRoot/papers.
	nestedBind, err := resident.InitLibrary(ctx, dev, resident.InitLibraryInput{
		DataDir:    dataDir,
		Name:       "nested",
		LibraryDir: nestedDir,
		AppVersion: "1.0.0-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Third library whose DB we will delete to make it unavailable.
	goneBind, err := resident.InitLibrary(ctx, dev, resident.InitLibraryInput{
		DataDir:    dataDir,
		Name:       "gone",
		AppVersion: "1.0.0-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = dev.Close()
	_ = os.Remove(goneBind.DBPath)

	h, err := resident.NewHost(ctx, dataDir, "", "1.0.0-test", resident.HostOptions{
		CfgMgr:       cfgMgr,
		SecStore:     secStore,
		Headless:     true,
		StartRuntime: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.CloseAll()

	// 1. Renaming a secondary library to "default" next to root library "research" must be rejected.
	if _, err := h.RenameLibrary(ctx, "nested", "Default", false); err == nil {
		t.Fatal("renaming to default next to a root library must fail")
	} else if coded, ok := errs.As(err); !ok || coded.Code != errs.CodeAlreadyExists {
		t.Fatalf("rename to default err = %v, want alreadyExists", err)
	}

	// 2. Purging a library nested inside another library's attachment dir must fail before unbinding.
	if _, err := h.DeleteLibrary(ctx, nestedBind.ID, ops.LibraryDeleteOptions{PurgeFiles: true}); err == nil {
		t.Fatal("purging nested attachment dir must fail")
	} else if coded, ok := errs.As(err); !ok || coded.Code != errs.CodeConflict {
		t.Fatalf("nested purge err = %v, want conflict", err)
	}

	// 3. Purging an unavailable library must fail without unbinding; unbinding (purge=false) succeeds.
	if _, err := h.DeleteLibrary(ctx, "gone", ops.LibraryDeleteOptions{PurgeFiles: true}); err == nil {
		t.Fatal("purging unavailable library must fail")
	} else if coded, ok := errs.As(err); !ok || coded.Code != errs.CodeConflict {
		t.Fatalf("unavailable purge err = %v, want conflict", err)
	}
	if _, err := h.DeleteLibrary(ctx, "gone", ops.LibraryDeleteOptions{PurgeFiles: false}); err != nil {
		t.Fatalf("unbinding unavailable library should succeed: %v", err)
	}
}

func TestHostDeleteLibraryUnbindKeepsFilesOnDisk(t *testing.T) {
	cfgMgr, secStore := newHostEnv(t)
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	_ = bindTwoLibraries(t, dataDir)

	secFile := filepath.Join(dataDir, "second", "files", "keep.pdf")
	if err := os.MkdirAll(filepath.Dir(secFile), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(secFile, []byte("%PDF-1.7\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	h, err := resident.NewHost(ctx, dataDir, "", "1.0.0-test", resident.HostOptions{
		CfgMgr:       cfgMgr,
		SecStore:     secStore,
		Headless:     true,
		StartRuntime: false,
	})
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	defer h.CloseAll()

	del, err := h.DeleteLibrary(ctx, "second", ops.LibraryDeleteOptions{PurgeFiles: false})
	if err != nil {
		t.Fatalf("DeleteLibrary(second, purge=false): %v", err)
	}
	if del.PurgedFiles {
		t.Fatalf("PurgedFiles = true, want false")
	}
	if _, err := os.Stat(secFile); err != nil {
		t.Fatalf("expected attachment to remain on unbind: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "second", "armari.db")); err != nil {
		t.Fatalf("expected db to remain on unbind: %v", err)
	}
}

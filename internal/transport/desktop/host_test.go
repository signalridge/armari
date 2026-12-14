package desktop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/transfer"

	"github.com/signalridge/armari/internal/app/parsedocker"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/app/shell"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

type stubHostBackend struct {
	paths     map[string]string
	meta      map[string][2]string // id -> [paperID, sha256]
	downloads map[string]pdfserve.DownloadAttachment
}

func (s stubHostBackend) ResolveAttachmentPath(_ context.Context, id string) (string, error) {
	p, ok := s.paths[id]
	if !ok {
		return "", errors.New("attachment not found")
	}
	return p, nil
}

func (s stubHostBackend) LookupAttachment(_ context.Context, id string) (string, string, error) {
	m, ok := s.meta[id]
	if !ok {
		return "", "", errors.New("attachment not found")
	}
	return m[0], m[1], nil
}

func (s stubHostBackend) ResolveAttachmentDownload(_ context.Context, id string) (pdfserve.DownloadAttachment, error) {
	dl, ok := s.downloads[id]
	if !ok {
		return pdfserve.DownloadAttachment{}, errors.New("attachment not found")
	}
	return dl, nil
}

func (stubHostBackend) BackupLibrary(context.Context, string, bool) (shell.BackupSummary, error) {
	return shell.BackupSummary{}, errors.New("not implemented")
}

func (stubHostBackend) RestoreBackup(context.Context, string, string) (shell.RestoreSummary, error) {
	return shell.RestoreSummary{}, errors.New("not implemented")
}

func TestHostPickersAndShellActions(t *testing.T) {
	ctx := context.Background()

	origDialog := dialogOpenFn
	origShow := shellShowInDirFn
	origOpen := shellOpenPathFn
	origPreview := shellPreviewFn
	t.Cleanup(func() {
		shellPreviewFn = origPreview
		dialogOpenFn = origDialog
		shellShowInDirFn = origShow
		shellOpenPathFn = origOpen
		SetHostBackend(nil)
	})

	var lastOpts mygo.OpenDialogOptions
	dialogOpenFn = func(opts mygo.OpenDialogOptions) ([]string, error) {
		lastOpts = opts
		if opts.Directory {
			return []string{"/tmp/chosen-dir"}, nil
		}
		return []string{"/tmp/a.pdf", "/tmp/b.bib"}, nil
	}

	files, err := (Host{}).PickFiles(ctx)
	if err != nil {
		t.Fatalf("PickFiles: %v", err)
	}
	if !reflect.DeepEqual(files, []string{"/tmp/a.pdf", "/tmp/b.bib"}) || !lastOpts.Multiple || lastOpts.Directory {
		t.Fatalf("unexpected PickFiles result=%v opts=%+v", files, lastOpts)
	}

	dir, err := (Host{}).PickDirectory(ctx, "Choose Folder")
	if err != nil {
		t.Fatalf("PickDirectory: %v", err)
	}
	if dir != "/tmp/chosen-dir" || !lastOpts.Directory || lastOpts.Title != "Choose Folder" {
		t.Fatalf("unexpected PickDirectory result=%q opts=%+v", dir, lastOpts)
	}

	// Reveal / OpenExternal / Drag fail cleanly before backend is installed.
	if err := (Host{}).RevealAttachment(ctx, "att-1"); !errors.Is(err, errHostNotReady) {
		t.Fatalf("RevealAttachment without backend = %v, want errHostNotReady", err)
	}

	SetHostBackend(stubHostBackend{
		paths: map[string]string{"att-1": "/tmp/paper.pdf"},
		meta:  map[string][2]string{"att-1": {"paper-1", "deadbeef"}},
	})

	var revealed, opened, previewed string
	shellPreviewFn = func(p string) error { previewed = p; return nil }
	shellShowInDirFn = func(p string) { revealed = p }
	shellOpenPathFn = func(p string) error { opened = p; return nil }

	if err := (Host{}).RevealAttachment(ctx, "att-1"); err != nil || revealed != "/tmp/paper.pdf" {
		t.Fatalf("RevealAttachment: err=%v revealed=%q", err, revealed)
	}
	if err := (Host{}).OpenAttachmentExternal(ctx, "att-1"); err != nil || opened != "/tmp/paper.pdf" {
		t.Fatalf("OpenAttachmentExternal: err=%v opened=%q", err, opened)
	}
	if err := (Host{}).PreviewAttachment(ctx, "att-1"); err != nil || previewed != "/tmp/paper.pdf" {
		t.Fatalf("PreviewAttachment: err=%v previewed=%q", err, previewed)
	}
	if err := (Host{}).PreviewAttachment(ctx, "missing"); err == nil {
		t.Fatalf("PreviewAttachment of an unknown attachment must fail")
	}
}

func TestHostExportAttachment(t *testing.T) {
	ctx := context.Background()
	libDir := t.TempDir()
	outDir := t.TempDir()

	payload := []byte("%PDF-1.4\n%verified-export\n")
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	relPath := filepath.Join("2026", "paper.pdf")
	srcPath := filepath.Join(libDir, relPath)
	if err := os.MkdirAll(filepath.Dir(srcPath), 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	if err := os.WriteFile(srcPath, payload, 0o600); err != nil {
		t.Fatalf("write src: %v", err)
	}

	tamperedRel := filepath.Join("2026", "tampered.pdf")
	tamperedPath := filepath.Join(libDir, tamperedRel)
	if err := os.WriteFile(tamperedPath, []byte("%PDF-1.4 tampered"), 0o600); err != nil {
		t.Fatalf("write tampered: %v", err)
	}

	origSave := dialogSaveFn
	t.Cleanup(func() {
		dialogSaveFn = origSave
		SetHostBackend(nil)
	})

	if _, err := (Host{}).ExportAttachment(ctx, "att-ok"); !errors.Is(err, errHostNotReady) {
		t.Fatalf("ExportAttachment without backend = %v, want errHostNotReady", err)
	}

	SetHostBackend(stubHostBackend{
		downloads: map[string]pdfserve.DownloadAttachment{
			"att-ok": {
				ID:          "att-ok",
				Path:        srcPath,
				ContentType: "application/pdf",
				SHA256:      wantSHA,
				Size:        int64(len(payload)),
				State:       "ok",
				LinkMode:    "managed",
				RootDir:     libDir,
				RelPath:     relPath,
				Filename:    "paper.pdf",
			},
			"att-bad": {
				ID:          "att-bad",
				Path:        tamperedPath,
				ContentType: "application/pdf",
				SHA256:      wantSHA,
				Size:        int64(len(payload)),
				State:       "ok",
				LinkMode:    "managed",
				RootDir:     libDir,
				RelPath:     tamperedRel,
				Filename:    "tampered.pdf",
			},
		},
	})

	// 1. Tampered file fails hash check before Save dialog is opened.
	dialogCalled := false
	dialogSaveFn = func(_ mygo.SaveDialogOptions) (string, error) {
		dialogCalled = true
		return filepath.Join(outDir, "should-not-write.pdf"), nil
	}
	if _, err := (Host{}).ExportAttachment(ctx, "att-bad"); !errors.Is(err, pdfserve.ErrDownloadHashMismatch) {
		t.Fatalf("ExportAttachment tampered = %v, want ErrDownloadHashMismatch", err)
	}
	if dialogCalled {
		t.Fatal("save dialog should not open when hash verification fails")
	}

	// 2. User cancels Save dialog.
	dialogSaveFn = func(_ mygo.SaveDialogOptions) (string, error) {
		return "", nil
	}
	canceledRes, err := (Host{}).ExportAttachment(ctx, "att-ok")
	if err != nil {
		t.Fatalf("ExportAttachment canceled err: %v", err)
	}
	if canceledRes.Exported {
		t.Fatalf("unexpected canceled result: %+v", canceledRes)
	}

	// 3. Confirmed Save dialog copies hash-verified bytes.
	destPath := filepath.Join(outDir, "exported-paper.pdf")
	var gotSaveOpts mygo.SaveDialogOptions
	dialogSaveFn = func(opts mygo.SaveDialogOptions) (string, error) {
		gotSaveOpts = opts
		return destPath, nil
	}
	okRes, err := (Host{}).ExportAttachment(ctx, "att-ok")
	if err != nil {
		t.Fatalf("ExportAttachment ok err: %v", err)
	}
	if !okRes.Exported || okRes.Filename != "exported-paper.pdf" {
		t.Fatalf("unexpected export result: %+v", okRes)
	}
	if gotSaveOpts.DefaultPath != "paper.pdf" || len(gotSaveOpts.Filters) != 1 || gotSaveOpts.Filters[0].Extensions[0] != "pdf" {
		t.Fatalf("unexpected save dialog options: %+v", gotSaveOpts)
	}
	copied, err := os.ReadFile(destPath)
	if err != nil || string(copied) != string(payload) {
		t.Fatalf("exported file mismatch: got=%q err=%v", copied, err)
	}

	// 4. Attempting to export into active library directory is refused.
	dialogSaveFn = func(_ mygo.SaveDialogOptions) (string, error) {
		return filepath.Join(libDir, "2026", "other-paper.pdf"), nil
	}
	if _, err := (Host{}).ExportAttachment(ctx, "att-ok"); !errors.Is(err, pdfserve.ErrDownloadUnavailable) {
		t.Fatalf("export into libDir err = %v, want ErrDownloadUnavailable", err)
	}
}

func TestHostDeepLinkAndPendingTarget(t *testing.T) {
	ctx := context.Background()
	SetHostBackend(stubHostBackend{
		meta: map[string][2]string{"att-42": {"paper-9", "abc123"}},
	})
	t.Cleanup(func() {
		SetHostBackend(nil)
		_, _ = (Host{}).ConsumePendingOpenTarget(ctx)
	})

	raw := "armari://open?attachment_id=att-42&page=3&rects=[[1,2,3,4]]&quote=hello"
	ev, err := openURL(ctx, raw)
	if err != nil {
		t.Fatalf("openURL: %v", err)
	}
	if ev.AttachmentID != "att-42" || ev.PaperID != "paper-9" || ev.PageIndex != 3 || ev.SHA256 != "abc123" || len(ev.Rects) != 1 || ev.Quote != "hello" {
		t.Fatalf("unexpected openURL event: %+v", ev)
	}

	pending, err := (Host{}).ConsumePendingOpenTarget(ctx)
	if err != nil || pending == nil || pending.AttachmentID != "att-42" {
		t.Fatalf("ConsumePendingOpenTarget = %+v, err=%v", pending, err)
	}
	second, err := (Host{}).ConsumePendingOpenTarget(ctx)
	if err != nil || second != nil {
		t.Fatalf("expected second ConsumePendingOpenTarget to be nil, got %+v err=%v", second, err)
	}

	if _, err := ParseOpenDeepLink("https://example.com"); err == nil {
		t.Fatal("expected invalid scheme error")
	}
	if _, err := ParseOpenDeepLink("armari://open"); err == nil {
		t.Fatal("expected missing attachment id error")
	}
}

func TestHostClipboard(t *testing.T) {
	ctx := context.Background()
	origRead := clipboardReadFn
	t.Cleanup(func() {
		clipboardReadFn = origRead
	})

	clipboardReadFn = func(_ ...transfer.Format) (transfer.Data, error) {
		return transfer.TextData("10.1234/example"), nil
	}
	got, err := readClipboard(ctx)
	if err != nil || got.Text != "10.1234/example" {
		t.Fatalf("readClipboard text: got=%+v err=%v", got, err)
	}

	clipboardReadFn = func(_ ...transfer.Format) (transfer.Data, error) {
		return transfer.Data{}, transfer.ErrFormat
	}
	empty, err := readClipboard(ctx)
	if err != nil || len(empty.Files) != 0 || empty.Text != "" {
		t.Fatalf("readClipboard empty format: got=%+v err=%v", empty, err)
	}
}

func TestDesktopBridgeWithShellRuntimeOpsLifecycle(t *testing.T) {
	dataDir := t.TempDir()
	libDir := filepath.Join(t.TempDir(), "lib")
	outDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ARMARI_DATA_DIR", dataDir)
	t.Setenv("ARMARI_LIBRARY_DIR", libDir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARMARI_CONFIG", "")
	t.Setenv("ARMARI_SECRET_STORE", "memory")

	ctx := context.Background()

	pdfBytes := []byte("%PDF-1.4\n%desktop-runtime-export\n")
	sum := sha256.Sum256(pdfBytes)
	pdfSHA := hex.EncodeToString(sum[:])
	relPath := filepath.Join("2026", "bridge-paper.pdf")
	absPath := filepath.Join(libDir, relPath)
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatalf("mkdir lib: %v", err)
	}
	if err := os.WriteFile(absPath, pdfBytes, 0o600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}

	db, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := db.Writer().ExecContext(ctx,
		`INSERT INTO papers(id, type, title, status, added_at, updated_at, seq) VALUES ('p-desk-1', 'article', 'Desktop Bridge Paper', 'ok', 100, 100, 1)`,
	); err != nil {
		_ = db.Close()
		t.Fatalf("seed paper: %v", err)
	}
	if _, err := db.Writer().ExecContext(ctx,
		`INSERT INTO attachments(id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, state, added_at) VALUES ('att-desk-1', 'p-desk-1', 'main', 'managed', ?, 'application/pdf', ?, ?, 100, 'ok', 100)`,
		filepath.ToSlash(relPath), pdfSHA, int64(len(pdfBytes)),
	); err != nil {
		_ = db.Close()
		t.Fatalf("seed attachment: %v", err)
	}
	_ = db.Close()

	_, preErr := (Ops{}).Invoke(ctx, "paper.list", "{}")
	if e, ok := errs.As(preErr); !ok || e.Code != errs.CodeUnavailable {
		t.Fatalf("pre-start Invoke err = %v, want CodeUnavailable", preErr)
	}

	rt := shell.NewDesktopRuntime(NewHostBridge())
	if err := rt.Start(ctx, "1.0.0", false); err != nil {
		t.Fatalf("rt.Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Stop(stopCtx)
	}()

	getOut, err := (Ops{}).Invoke(ctx, "paper.get", `{"selector":{"id":"p-desk-1"}}`)
	if err != nil {
		t.Fatalf("Ops.Invoke paper.get: %v", err)
	}
	if !strings.Contains(getOut, "Desktop Bridge Paper") {
		t.Fatalf("unexpected paper.get output: %s", getOut)
	}

	origSave := dialogSaveFn
	defer func() { dialogSaveFn = origSave }()
	exportedDest := filepath.Join(outDir, "exported-from-runtime.pdf")
	dialogSaveFn = func(_ mygo.SaveDialogOptions) (string, error) {
		return exportedDest, nil
	}
	exportRes, err := (Host{}).ExportAttachment(ctx, "att-desk-1")
	if err != nil {
		t.Fatalf("Host.ExportAttachment via runtime: %v", err)
	}
	if !exportRes.Exported || exportRes.Filename != "exported-from-runtime.pdf" {
		t.Fatalf("unexpected runtime export result: %+v", exportRes)
	}
	gotExported, err := os.ReadFile(exportedDest)
	if err != nil || string(gotExported) != string(pdfBytes) {
		t.Fatalf("exported file bytes mismatch: got=%q err=%v", gotExported, err)
	}

	// Export into active DataDir must be refused (#2).
	dialogSaveFn = func(_ mygo.SaveDialogOptions) (string, error) {
		return filepath.Join(dataDir, "armari.db"), nil
	}
	if _, err := (Host{}).ExportAttachment(ctx, "att-desk-1"); !errors.Is(err, pdfserve.ErrDownloadUnavailable) {
		t.Fatalf("runtime export overwriting dataDir armari.db err = %v, want ErrDownloadUnavailable", err)
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rt.Stop(stopCtx); err != nil {
		t.Fatalf("rt.Stop: %v", err)
	}

	_, postErr := (Ops{}).Invoke(ctx, "paper.list", "{}")
	if e, ok := errs.As(postErr); !ok || e.Code != errs.CodeUnavailable {
		t.Fatalf("post-stop Invoke err = %v, want CodeUnavailable", postErr)
	}
}

type fakeQuickPasteController struct {
	shown  int
	hidden int
}

func (f *fakeQuickPasteController) Show()   { f.shown++ }
func (f *fakeQuickPasteController) Hide()   { f.hidden++ }
func (f *fakeQuickPasteController) Toggle() {}

func TestHostQuickPasteMethodsAndCopyText(t *testing.T) {
	ctx := context.Background()
	SetQuickPasteController(nil)
	t.Cleanup(func() { SetQuickPasteController(nil) })

	if err := (Host{}).ShowQuickPaste(ctx); err == nil {
		t.Fatal("expected ShowQuickPaste error when controller unset")
	}
	if err := (Host{}).HideQuickPaste(ctx); err == nil {
		t.Fatal("expected HideQuickPaste error when controller unset")
	}

	ctrl := &fakeQuickPasteController{}
	SetQuickPasteController(ctrl)
	if err := (Host{}).ShowQuickPaste(ctx); err != nil {
		t.Fatalf("ShowQuickPaste: %v", err)
	}
	if err := (Host{}).HideQuickPaste(ctx); err != nil {
		t.Fatalf("HideQuickPaste: %v", err)
	}
	if ctrl.shown != 1 || ctrl.hidden != 1 {
		t.Fatalf("unexpected controller counts: %+v", ctrl)
	}

	prevWrite := clipboardWriteTextFn
	t.Cleanup(func() { clipboardWriteTextFn = prevWrite })
	var copied string
	clipboardWriteTextFn = func(text string) error {
		copied = text
		return nil
	}
	if err := (Host{}).CopyText(ctx, "vaswani2017attention"); err != nil {
		t.Fatalf("CopyText: %v", err)
	}
	if copied != "vaswani2017attention" {
		t.Fatalf("copied = %q, want vaswani2017attention", copied)
	}
}

func TestHostPickZoteroSourceAndSavePDFPath(t *testing.T) {
	ctx := context.Background()
	prevOpen := dialogOpenFn
	prevSave := dialogSaveFn
	t.Cleanup(func() {
		dialogOpenFn = prevOpen
		dialogSaveFn = prevSave
	})

	var openOpts mygo.OpenDialogOptions
	dialogOpenFn = func(opts mygo.OpenDialogOptions) ([]string, error) {
		openOpts = opts
		return []string{"/tmp/zotero/zotero.sqlite"}, nil
	}
	picked, err := (Host{}).PickZoteroSource(ctx)
	if err != nil {
		t.Fatalf("PickZoteroSource: %v", err)
	}
	if picked != "/tmp/zotero/zotero.sqlite" || openOpts.Multiple || len(openOpts.Filters) != 1 {
		t.Fatalf("unexpected PickZoteroSource result=%q opts=%+v", picked, openOpts)
	}

	var saveOpts mygo.SaveDialogOptions
	dialogSaveFn = func(opts mygo.SaveDialogOptions) (string, error) {
		saveOpts = opts
		return "/tmp/out/vaswani2017attention-annotated.pdf", nil
	}
	saved, err := (Host{}).PickSavePDFPath(ctx, "vaswani2017attention.pdf")
	if err != nil {
		t.Fatalf("PickSavePDFPath: %v", err)
	}
	if saved != "/tmp/out/vaswani2017attention-annotated.pdf" || saveOpts.DefaultPath != "vaswani2017attention-annotated.pdf" {
		t.Fatalf("unexpected PickSavePDFPath result=%q default=%q", saved, saveOpts.DefaultPath)
	}
}

type backupStubBackend struct {
	stubHostBackend
	gotDest, gotSrc, gotNew string
	gotLinked               bool
	err                     error
}

func (s *backupStubBackend) BackupLibrary(_ context.Context, dest string, linked bool) (shell.BackupSummary, error) {
	s.gotDest, s.gotLinked = dest, linked
	return shell.BackupSummary{Files: 3, Verified: 2, Missing: 1, Changed: 1}, s.err
}

func (s *backupStubBackend) RestoreBackup(_ context.Context, src, newDir string) (shell.RestoreSummary, error) {
	s.gotSrc, s.gotNew = src, newDir
	return shell.RestoreSummary{DataDir: newDir, LibraryDir: filepath.Join(newDir, "library")}, s.err
}

func TestHostBackupAndRestoreUsePickedFolders(t *testing.T) {
	ctx := context.Background()
	orig := dialogOpenFn
	stub := &backupStubBackend{}
	SetHostBackend(stub)
	t.Cleanup(func() {
		dialogOpenFn = orig
		SetHostBackend(nil)
	})

	var picks []string
	var next []string
	dialogOpenFn = func(opts mygo.OpenDialogOptions) ([]string, error) {
		if !opts.Directory {
			t.Fatalf("backup and restore pickers must be folder pickers: %+v", opts)
		}
		picks = append(picks, opts.Title)
		p := next[0]
		next = next[1:]
		if p == "" {
			return nil, nil
		}
		return []string{p}, nil
	}

	parent := t.TempDir()
	next = []string{parent}
	res, err := (Host{}).BackupLibrary(ctx, true)
	if err != nil || !res.Done || res.Files != 3 || res.Verified != 2 || res.Missing != 1 || res.Changed != 1 || res.Warnings != 2 {
		t.Fatalf("BackupLibrary = %+v, %v", res, err)
	}
	if filepath.Dir(stub.gotDest) != parent || !strings.HasPrefix(filepath.Base(stub.gotDest), "armari-backup-") || !stub.gotLinked {
		t.Fatalf("backup went to %q (linked=%v), want a new armari-backup-* folder in %q", stub.gotDest, stub.gotLinked, parent)
	}
	if res.Dir != stub.gotDest {
		t.Fatalf("result dir %q != %q", res.Dir, stub.gotDest)
	}

	// Cancelling the picker is not an error and runs nothing.
	stub.gotDest = ""
	next = []string{""}
	res, err = (Host{}).BackupLibrary(ctx, false)
	if err != nil || res.Done || stub.gotDest != "" {
		t.Fatalf("cancelled backup = %+v, %v, dest %q", res, err, stub.gotDest)
	}

	src := t.TempDir()
	next = []string{src, parent}
	rres, err := (Host{}).RestoreBackup(ctx)
	if err != nil || !rres.Done || stub.gotSrc != src || filepath.Dir(stub.gotNew) != parent {
		t.Fatalf("RestoreBackup = %+v, %v (src %q new %q)", rres, err, stub.gotSrc, stub.gotNew)
	}

	// Cancelling the second picker restores nothing.
	stub.gotSrc = ""
	next = []string{src, ""}
	rres, err = (Host{}).RestoreBackup(ctx)
	if err != nil || rres.Done || stub.gotSrc != "" {
		t.Fatalf("cancelled restore = %+v, %v, src %q", rres, err, stub.gotSrc)
	}

	// A failing backend surfaces its error.
	stub.err = errors.New("boom")
	next = []string{parent}
	if _, err := (Host{}).BackupLibrary(ctx, false); err == nil {
		t.Fatal("expected the backend error")
	}
	if len(picks) != 7 {
		t.Fatalf("expected 7 folder prompts, got %d", len(picks))
	}
}

func TestHostSetDockBadgeClampsNegative(t *testing.T) {
	orig := dockBadgeFn
	t.Cleanup(func() { dockBadgeFn = orig })
	var got []int
	dockBadgeFn = func(n int) { got = append(got, n) }
	for _, n := range []int{4, 0, -2} {
		if err := (Host{}).SetDockBadge(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(got, []int{4, 0, 0}) {
		t.Fatalf("badge calls = %v", got)
	}
}

func TestParseServicesHostActions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fake docker")
	}
	data := t.TempDir()
	t.Setenv(config.EnvDataDir, data)
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \"$1\" in info) echo 27.0.0;; esac\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	old := parseDocker
	parseDocker = parsedocker.Docker{ExtraDirs: []string{}}
	t.Cleanup(func() { parseDocker = old })

	if st := (Host{}).ParseServicesStatus(context.Background()); st.State != parsedocker.StateReady {
		t.Fatalf("status = %+v", st)
	}
	res, err := (Host{}).StartParseServices(context.Background())
	if err != nil || res.State != parsedocker.StateStarted {
		t.Fatalf("start = %+v, %v", res, err)
	}
	if want := filepath.Join(data, "parse-services", "compose.yaml"); res.ComposeFile != want {
		t.Fatalf("compose file %q, want %q", res.ComposeFile, want)
	}
}

func TestNewBackupDirAvoidsExistingNames(t *testing.T) {
	parent := t.TempDir()
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	first := newBackupDir(parent, now)
	if err := os.Mkdir(first, 0o755); err != nil {
		t.Fatal(err)
	}
	second := newBackupDir(parent, now)
	if second == first || filepath.Dir(second) != parent {
		t.Fatalf("second = %q, first = %q", second, first)
	}
}

func TestHostSetAppearance(t *testing.T) {
	orig := setThemeSourceFn
	t.Cleanup(func() { setThemeSourceFn = orig })

	var got []mygo.ThemeSource
	setThemeSourceFn = func(s mygo.ThemeSource) {
		got = append(got, s)
	}

	var h Host
	h.SetAppearance("dark")
	h.SetAppearance("light")
	h.SetAppearance("system")
	h.SetAppearance("  DARK ")
	h.SetAppearance("unknown")

	want := []mygo.ThemeSource{
		mygo.ThemeDark,
		mygo.ThemeLight,
		mygo.ThemeSystem,
		mygo.ThemeDark,
		mygo.ThemeSystem,
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("call %d = %q, want %q", i, got[i], want[i])
		}
	}
}

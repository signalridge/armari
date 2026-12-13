package shell

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/model"
)

func TestIsSubcommandAndShouldLaunchDesktop(t *testing.T) {
	for _, cmd := range []string{"mcp", "backup", "restore", "eval"} {
		if !IsSubcommand(cmd) {
			t.Fatalf("IsSubcommand(%q) = false, want true", cmd)
		}
	}
	if IsSubcommand("armari://open?attachment=1") {
		t.Fatal("deep link URL must not be treated as a CLI subcommand")
	}
	if IsSubcommand("-psn_0_12345") {
		t.Fatal("LaunchServices psn flag must not be treated as a CLI subcommand")
	}

	tmpDir := t.TempDir()
	pdfPath := filepath.Join(tmpDir, "paper.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if !ShouldLaunchDesktop([]string{"armari://open?attachment=abc&page=3"}) {
		t.Fatal("ShouldLaunchDesktop(deep link) = false, want true")
	}
	if !ShouldLaunchDesktop([]string{"-psn_0_999"}) {
		t.Fatal("ShouldLaunchDesktop(-psn) = false, want true")
	}
	if !ShouldLaunchDesktop([]string{pdfPath}) {
		t.Fatal("ShouldLaunchDesktop(existing PDF) = false, want true")
	}
	if ShouldLaunchDesktop([]string{"unknown-subcommand"}) {
		t.Fatal("ShouldLaunchDesktop(unknown-subcommand) = true, want false")
	}
}

func TestExtractImportPathsResolvesAndDeduplicates(t *testing.T) {
	dir := t.TempDir()
	pdf := filepath.Join(dir, "sample.pdf")
	bib := filepath.Join(dir, "refs.bib")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bib, []byte("@article{a, title={A}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	args := []string{
		"-psn_0_1234",
		"armari://open?attachment=att1&page=2",
		"sample.pdf",
		"file://" + pdf, // duplicate of sample.pdf
		"refs.bib",
		"missing.pdf",
	}
	got := extractImportPaths(args, dir)
	want := []string{pdf, bib}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("extractImportPaths = %v, want %v", got, want)
	}
}

func TestImportLaunchPathsUsesUpdatedDefaultLinkMode(t *testing.T) {
	ctx := context.Background()
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		_ = c.Close(context.Background())
	}()

	// Container starts with default link_mode = managed.
	if lm, err := wire.LibraryLinkMode(ctx, c.DB); err != nil || lm != model.LinkManaged {
		t.Fatalf("initial LinkMode = %q, err=%v; want %q", lm, err, model.LinkManaged)
	}

	// User changes default link mode to linked.
	if err := wire.SetLibraryLinkMode(ctx, c.DB, model.LinkLinked); err != nil {
		t.Fatalf("SetLibraryLinkMode(linked): %v", err)
	}

	tmpDir := t.TempDir()
	samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	raw, err := os.ReadFile(samplePDF)
	if err != nil {
		t.Fatal(err)
	}
	pdf1 := filepath.Join(tmpDir, "launch1.pdf")
	if err := os.WriteFile(pdf1, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Single-instance forwarding calls importLaunchPaths through ops without specifying LinkMode.
	reg := op.NewRegistry()
	deps, err := c.BuildOpsDeps(ctx, wire.OpsDepsOptions{})
	if err != nil {
		t.Fatalf("BuildOpsDeps: %v", err)
	}
	if err := ops.RegisterAll(reg, deps); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	rt := &DesktopRuntime{active: &resident.Library{ID: c.LibraryID, Container: c, Reg: reg}}
	importLaunchPaths(ctx, rt, []string{pdf1})

	papers, total, err := c.Library.List(ctx, "", "", 0, 10)
	if err != nil || total != 1 || len(papers) != 1 {
		t.Fatalf("List after launch import: total=%d len=%d err=%v", total, len(papers), err)
	}
	atts, err := files.ListByPaper(ctx, c.DB, papers[0].ID)
	if err != nil || len(atts) != 1 {
		t.Fatalf("ListByPaper: len=%d err=%v", len(atts), err)
	}
	if atts[0].LinkMode != model.LinkLinked {
		t.Fatalf("launch import LinkMode = %q, want %q", atts[0].LinkMode, model.LinkLinked)
	}
	wantPath := pdf1
	if resolved, err := filepath.EvalSymlinks(pdf1); err == nil {
		wantPath = resolved
	}
	if atts[0].Path != wantPath {
		t.Fatalf("launch import Path = %q, want %q", atts[0].Path, wantPath)
	}

	// Switch back to managed and verify next omitted-mode import uses managed.
	if err := wire.SetLibraryLinkMode(ctx, c.DB, model.LinkManaged); err != nil {
		t.Fatalf("SetLibraryLinkMode(managed): %v", err)
	}
	pdf2 := filepath.Join(tmpDir, "launch2.pdf")
	raw2 := append(append([]byte(nil), raw...), []byte("\n% second pdf\n")...)
	if err := os.WriteFile(pdf2, raw2, 0o600); err != nil {
		t.Fatal(err)
	}
	importLaunchPaths(ctx, rt, []string{pdf2})
	papers2, _, err := c.Library.List(ctx, "", "", 0, 10)
	if err != nil || len(papers2) != 2 {
		t.Fatalf("List after second import: len=%d err=%v", len(papers2), err)
	}
	var p2ID string
	for _, p := range papers2 {
		if p.ID != papers[0].ID {
			p2ID = p.ID
		}
	}
	atts2, err := files.ListByPaper(ctx, c.DB, p2ID)
	if err != nil || len(atts2) != 1 {
		t.Fatalf("ListByPaper(2): len=%d err=%v", len(atts2), err)
	}
	if atts2[0].LinkMode != model.LinkManaged {
		t.Fatalf("second omitted-mode import LinkMode = %q, want %q", atts2[0].LinkMode, model.LinkManaged)
	}

	// Verify bibliography launch import also routes through ops import.file.
	bibPath := filepath.Join(tmpDir, "launch.bib")
	bibContent := "@article{launch2026,\n  title = {Launch Bib Paper},\n  author = {Doe, Jane},\n  year = {2026}\n}\n"
	if err := os.WriteFile(bibPath, []byte(bibContent), 0o600); err != nil {
		t.Fatal(err)
	}
	importLaunchPaths(ctx, rt, []string{bibPath})
	papers3, _, err := c.Library.List(ctx, "", "", 0, 10)
	if err != nil || len(papers3) != 3 {
		t.Fatalf("List after bib launch import: len=%d err=%v", len(papers3), err)
	}
}

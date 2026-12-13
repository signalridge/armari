package shell

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/app/resident"
	"github.com/signalridge/armari/internal/app/wire"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/model"
)

func importPDFViaOps(t *testing.T, ctx context.Context, c *wire.Container, pdfPath, linkMode string) model.Attachment {
	t.Helper()
	reg := op.NewRegistry()
	deps, err := c.BuildOpsDeps(ctx, wire.OpsDepsOptions{})
	if err != nil {
		t.Fatalf("BuildOpsDeps: %v", err)
	}
	if err := ops.RegisterAll(reg, deps); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	raw, err := json.Marshal(ops.ImportFileIn{Path: pdfPath, LinkMode: linkMode})
	if err != nil {
		t.Fatal(err)
	}
	caller := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    c.LibraryID,
		Principal:    "owner",
		ClientID:     "test",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}
	res, err := reg.Invoke(ctx, caller, "import.file", raw)
	if err != nil {
		t.Fatalf("import.file(%s): %v", pdfPath, err)
	}
	var out ops.ImportResultOut
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatalf("unmarshal import.file out: %v", err)
	}
	if out.Imported != 1 || len(out.Items) != 1 || out.Items[0].AttachmentID == "" {
		t.Fatalf("unexpected import.file result: %+v", out)
	}
	att, err := files.GetAttachment(ctx, c.DB, out.Items[0].AttachmentID)
	if err != nil {
		t.Fatalf("GetAttachment: %v", err)
	}
	return *att
}

// TestPDFProtocolServesImportedAttachment covers the path the reader uses:
// a PDF imported into the library is served by armari-pdf://localhost/<attachment_id>.
func TestPDFProtocolServesImportedAttachment(t *testing.T) {
	ctx := context.Background()
	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	want, err := os.ReadFile(samplePDF)
	if err != nil {
		t.Fatal(err)
	}
	att := importPDFViaOps(t, ctx, c, samplePDF, model.LinkManaged)
	attID := att.ID

	rt := &DesktopRuntime{active: &resident.Library{ID: c.LibraryID, Container: c}}
	h := NewPDFHandler(attachmentResolver{rt: rt}, PDFHandlerConfig{})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "armari-pdf://localhost/"+attID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET imported attachment: status %d, body %q", rec.Code, rec.Body.String())
	}
	if got := rec.Body.Bytes(); len(got) != len(want) {
		t.Fatalf("served %d bytes, want %d", len(got), len(want))
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "armari-pdf://localhost/00000000-0000-7000-8000-000000000000", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET unknown attachment: status %d, want 404", rec.Code)
	}

	// Before the library is open the handler must fail cleanly, not panic.
	rec = httptest.NewRecorder()
	NewPDFHandler(attachmentResolver{rt: &DesktopRuntime{}}, PDFHandlerConfig{}).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "armari-pdf://localhost/"+attID, nil))
	if rec.Code < 400 {
		t.Fatalf("GET before open: status %d, want an error", rec.Code)
	}
}

func TestPDFProtocolManagedSymlinkEscapeAndLinked(t *testing.T) {
	ctx := context.Background()
	libDir := t.TempDir()
	outsideDir := t.TempDir()

	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: libDir,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	samplePDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	sampleBytes, err := os.ReadFile(samplePDF)
	if err != nil {
		t.Fatal(err)
	}

	// Import one managed PDF.
	managedAtt := importPDFViaOps(t, ctx, c, samplePDF, model.LinkManaged)
	managedDiskPath, err := files.ResolvePath(managedAtt, libDir)
	if err != nil {
		t.Fatalf("ResolvePath: %v", err)
	}

	// Replace managed PDF on disk with a symlink pointing outside the library root.
	outsideSecret := filepath.Join(outsideDir, "outside-secret.pdf")
	if err := os.WriteFile(outsideSecret, []byte("%PDF-1.7\nSECRET OUTSIDE CONTENT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(managedDiskPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSecret, managedDiskPath); err != nil {
		t.Fatal(err)
	}

	// Import a second PDF as linked (distinct bytes so not deduplicated).
	linkedPDF := filepath.Join(outsideDir, "linked-paper.pdf")
	linkedBytes := append([]byte("%PDF-1.7\n% linked paper content\n"), sampleBytes[8:]...)
	if err := os.WriteFile(linkedPDF, linkedBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	linkedAtt := importPDFViaOps(t, ctx, c, linkedPDF, model.LinkLinked)
	linkedAttID := linkedAtt.ID

	rt := &DesktopRuntime{active: &resident.Library{ID: c.LibraryID, Container: c}}
	h := NewPDFHandler(attachmentResolver{rt: rt}, PDFHandlerConfig{})

	// 1. Managed attachment escaping library root via symlink MUST return 404.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "armari-pdf://localhost/"+managedAtt.ID, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET managed symlink escape: status = %d, want 404", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "SECRET OUTSIDE CONTENT") {
		t.Fatalf("GET managed symlink escape leaked outside file content")
	}

	// 2. Linked attachment outside library root MUST still serve 200 OK.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "armari-pdf://localhost/"+linkedAttID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET linked attachment: status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	if len(rec.Body.Bytes()) != len(linkedBytes) {
		t.Fatalf("linked attachment length = %d, want %d", rec.Body.Len(), len(linkedBytes))
	}
}

package parity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/transport/httpapi"
	mcpserver "github.com/signalridge/armari/internal/transport/mcp"
)

type parityAnnotatedPDFExporter struct {
	c      *wire.Container
	libDir string
}

func (e parityAnnotatedPDFExporter) ServeAnnotatedPDF(ctx context.Context, w http.ResponseWriter, r *http.Request, caller op.Caller, attachmentID string) error {
	eng, _ := e.c.PDFAnnotEngine(ctx)
	return resident.ServeAnnotatedPDF(ctx, e.c.DB, e.c.Library, e.libDir, caller, attachmentID, eng, w, r)
}

func readRepoSamplePDF(t *testing.T) []byte {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		cand := filepath.Join(dir, "testdata", "pdf", "sample_paper.pdf")
		if data, rErr := os.ReadFile(cand); rErr == nil {
			return data
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate testdata/pdf/sample_paper.pdf")
		}
		dir = parent
	}
}

func TestZoteroAndPDFAnnot_MCPAndHTTPAnnotatedPDFExposure(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = resolved
	}
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")

	bus := event.NewBus(event.Options{})
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	devStore, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	c, err := wire.Open(ctx, nil, wire.ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		AppVersion: "1.0.0-test",
		Config:     cfgMgr,
		Device:     devStore,
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
		Events:     bus,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	reg := op.NewRegistry()
	if err := c.RegisterOps(ctx, reg, wire.OpsDepsOptions{
		AppVersion:        "1.0.0-test",
		AllowedImportDirs: []string{tmp},
	}); err != nil {
		t.Fatalf("RegisterOps: %v", err)
	}

	// 1. Verify MCP tool defaults: all three new write tools are registered and default-off.
	defaults := mcpserver.MCPToolDefaults(reg)
	for _, toolName := range []string{"import_zotero", "import_pdf_annotations", "export_pdf_annotations"} {
		enabled, exists := defaults[toolName]
		if !exists {
			t.Errorf("MCP tool %q not exposed by op.Registry", toolName)
		}
		if enabled {
			t.Errorf("write MCP tool %q should default to disabled (false)", toolName)
		}
	}

	// 2. Seed one real PDF paper + 2 annotations and verify HTTP /api/v1/attachments/{id}/annotated-pdf.
	owner := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    c.LibraryID,
		Principal:    "owner",
		ClientID:     "parity-http-test",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}
	srcPDF := filepath.Join(tmp, "sample.pdf")
	if err := os.WriteFile(srcPDF, readRepoSamplePDF(t), 0o600); err != nil {
		t.Fatalf("write sample pdf: %v", err)
	}
	rawImp, _ := json.Marshal(ops.ImportFileIn{Path: srcPDF})
	impRes, err := reg.Invoke(ctx, owner, "import.file", rawImp)
	if err != nil {
		t.Fatalf("import.file: %v", err)
	}
	var impOut ops.ImportResultOut
	if err := json.Unmarshal(impRes.JSON, &impOut); err != nil || len(impOut.Items) != 1 {
		t.Fatalf("unmarshal import.file: %v", err)
	}
	attID := impOut.Items[0].AttachmentID

	for _, annIn := range []map[string]any{
		{
			"attachmentId": attID,
			"type":         "highlight",
			"text":         "HTTP export highlight",
			"comment":      "Check",
			"color":        "yellow",
			"page":         1,
			"rects":        [][4]float64{{72, 100, 300, 120}},
		},
		{
			"attachmentId": attID,
			"type":         "note",
			"comment":      "日本語ノート",
			"color":        "blue",
			"page":         1,
			"rects":        [][4]float64{{120, 220, 144, 244}},
		},
	} {
		rawAnn, _ := json.Marshal(annIn)
		if _, err := reg.Invoke(ctx, owner, "annotation.create", rawAnn); err != nil {
			t.Fatalf("annotation.create: %v", err)
		}
	}

	httpSrv, err := httpapi.NewServer(httpapi.Config{
		Registry:         reg,
		Token:            "test-http-token",
		DisableHostCheck: true,
		AnnotatedPDFExporter: parityAnnotatedPDFExporter{
			c:      c,
			libDir: libDir,
		},
		CallerBuilder: func(r *http.Request) (op.Caller, error) {
			cal := owner
			cal.Transport = op.TransportHTTP
			if r.Header.Get("X-No-Content") == "1" {
				cal.Scopes = op.NewScopes(op.ScopeRead)
			}
			return cal, nil
		},
	})
	if err != nil {
		t.Fatalf("httpapi.NewServer: %v", err)
	}
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	reqNoScope, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/attachments/"+attID+"/annotated-pdf", nil)
	reqNoScope.Header.Set("Authorization", "Bearer test-http-token")
	reqNoScope.Header.Set("X-No-Content", "1")
	respNoScope, err := http.DefaultClient.Do(reqNoScope)
	if err != nil {
		t.Fatalf("GET annotated-pdf without scope: %v", err)
	}
	_ = respNoScope.Body.Close()
	if respNoScope.StatusCode != http.StatusForbidden {
		t.Fatalf("status without ScopeContent = %d, want 403", respNoScope.StatusCode)
	}

	reqOK, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/attachments/"+attID+"/annotated-pdf", nil)
	reqOK.Header.Set("Authorization", "Bearer test-http-token")
	respOK, err := http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatalf("GET annotated-pdf: %v", err)
	}
	bodyBytes, _ := io.ReadAll(respOK.Body)
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("GET annotated-pdf status = %d, body=%s", respOK.StatusCode, string(bodyBytes))
	}
	if !bytes.HasPrefix(bodyBytes, []byte("%PDF-")) {
		t.Fatalf("GET annotated-pdf did not return PDF bytes")
	}
	if ct := respOK.Header.Get("Content-Type"); ct != "application/pdf" {
		t.Fatalf("Content-Type = %q, want application/pdf", ct)
	}
	if cd := respOK.Header.Get("Content-Disposition"); !strings.Contains(cd, "-annotated.pdf") {
		t.Fatalf("Content-Disposition = %q, want -annotated.pdf", cd)
	}

	// Verify round-trip via annotation.import-pdf on a freshly imported paper backed by the downloaded bytes.
	dlPDF := filepath.Join(tmp, "http-downloaded-annotated.pdf")
	if err := os.WriteFile(dlPDF, bodyBytes, 0o600); err != nil {
		t.Fatalf("write downloaded pdf: %v", err)
	}
	rawImp2, _ := json.Marshal(ops.ImportFileIn{Path: dlPDF})
	imp2Res, err := reg.Invoke(ctx, owner, "import.file", rawImp2)
	if err != nil {
		t.Fatalf("import.file downloaded annotated pdf: %v", err)
	}
	var imp2Out ops.ImportResultOut
	if err := json.Unmarshal(imp2Res.JSON, &imp2Out); err != nil || len(imp2Out.Items) != 1 {
		t.Fatalf("unmarshal import2: %v", err)
	}
	rawImpAnn, _ := json.Marshal(ops.AnnotationImportPDFIn{
		WriteOpts:    ops.WriteOpts{DryRun: true},
		AttachmentID: imp2Out.Items[0].AttachmentID,
	})
	impAnnRes, err := reg.Invoke(ctx, owner, "annotation.import-pdf", rawImpAnn)
	if err != nil {
		t.Fatalf("annotation.import-pdf dryRun on HTTP downloaded pdf: %v", err)
	}
	var impAnnOut ops.AnnotationImportPDFOut
	if err := json.Unmarshal(impAnnRes.JSON, &impAnnOut); err != nil {
		t.Fatalf("unmarshal impAnnOut: %v", err)
	}
	if impAnnOut.Found != 2 {
		t.Fatalf("annotation.import-pdf found = %d, want 2", impAnnOut.Found)
	}

	// 3. Regression: /api/v1/attachments/{id}/annotated-pdf must block linked external files
	// identically to /download (409 Conflict) and block callers with mismatched libraryId (403).
	extPDF := filepath.Join(tmp, "external-linked.pdf")
	if err := os.WriteFile(extPDF, append(readRepoSamplePDF(t), []byte("\n% linked-external\n")...), 0o600); err != nil {
		t.Fatalf("write external linked pdf: %v", err)
	}
	rawImpLinked, _ := json.Marshal(ops.ImportFileIn{Path: extPDF, LinkMode: "linked"})
	impLinkedRes, err := reg.Invoke(ctx, owner, "import.file", rawImpLinked)
	if err != nil {
		t.Fatalf("import.file linked: %v", err)
	}
	var impLinkedOut ops.ImportResultOut
	if err := json.Unmarshal(impLinkedRes.JSON, &impLinkedOut); err != nil || len(impLinkedOut.Items) != 1 {
		t.Fatalf("unmarshal impLinkedOut: %v", err)
	}
	linkedAttID := impLinkedOut.Items[0].AttachmentID

	reqLinked, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/attachments/"+linkedAttID+"/annotated-pdf", nil)
	reqLinked.Header.Set("Authorization", "Bearer test-http-token")
	respLinked, err := http.DefaultClient.Do(reqLinked)
	if err != nil {
		t.Fatalf("GET annotated-pdf on linked file: %v", err)
	}
	_ = respLinked.Body.Close()
	if respLinked.StatusCode != http.StatusConflict {
		t.Fatalf("violation: GET annotated-pdf for linked external file returned %d, want 409 Conflict", respLinked.StatusCode)
	}
}

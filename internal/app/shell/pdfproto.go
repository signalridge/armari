package shell

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/egoist/mygo"

	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/sysfonts"
)

const (
	pdfScheme   = "armari-pdf"
	fontScheme  = "armari-font"
	pdfHost     = "localhost"
	pdfMimeType = "application/pdf"
)

// ResolvedAttachment describes an attachment record resolved by ID for
// armari-pdf:// serving (spec.md §7.1).
type ResolvedAttachment = pdfserve.ResolvedAttachment

// PDFResolver resolves an attachment ID to its registered attachment metadata.
type PDFResolver = pdfserve.PDFResolver

// PDFHandlerConfig configures the armari-pdf:// protocol handler.
type PDFHandlerConfig = pdfserve.Config

// PDFTraceEntry records one handled armari-pdf:// request in JSON lines.
type PDFTraceEntry = pdfserve.TraceEntry

// envPDFResolver is the M0 development resolver backed by ARMARI_V1_FILE
// for the fixed attachment ID "v1".
type envPDFResolver struct{}

func (envPDFResolver) Resolve(_ context.Context, id string) (ResolvedAttachment, error) {
	if id != "v1" {
		return ResolvedAttachment{}, os.ErrNotExist
	}
	p := os.Getenv("ARMARI_V1_FILE")
	if p == "" {
		return ResolvedAttachment{}, os.ErrNotExist
	}
	return ResolvedAttachment{
		Path:        p,
		ContentType: pdfMimeType,
	}, nil
}

// attachmentResolver resolves attachment IDs from the library database of the
// running desktop container. The fixed development ID "v1" still resolves via
// ARMARI_V1_FILE so the M0 reader harness keeps working.
type attachmentResolver struct {
	rt *DesktopRuntime
}

func (r attachmentResolver) Resolve(ctx context.Context, id string) (ResolvedAttachment, error) {
	if id == "v1" {
		return envPDFResolver{}.Resolve(ctx, id)
	}
	c := r.rt.Container()
	if c == nil || c.DB == nil {
		return ResolvedAttachment{}, errors.New("library is not open yet")
	}
	att, err := files.GetAttachment(ctx, c.DB, id)
	if err != nil {
		if errors.Is(err, files.ErrNotFound) {
			return ResolvedAttachment{}, os.ErrNotExist
		}
		return ResolvedAttachment{}, fmt.Errorf("load attachment %s: %w", id, err)
	}
	libDir, err := c.LibraryDir(ctx)
	if err != nil {
		return ResolvedAttachment{}, fmt.Errorf("resolve library dir: %w", err)
	}
	p, err := files.ResolvePath(*att, libDir)
	if err != nil {
		return ResolvedAttachment{}, fmt.Errorf("resolve attachment %s: %w", id, err)
	}
	res := ResolvedAttachment{
		Path:        p,
		ContentType: att.ContentType,
		LinkMode:    att.LinkMode,
	}
	if att.LinkMode == model.LinkManaged {
		res.RootDir = libDir
		res.RelPath = att.Path
	}
	return res, nil
}

// registerPDFProtocol registers armari-pdf:// (validated PDF Range serving) and
// armari-font:// (OS fallback CJK/Latin font serving for PDFium WASM).
func registerPDFProtocol(rt *DesktopRuntime) {
	handler := NewPDFHandler(attachmentResolver{rt: rt}, PDFHandlerConfig{
		DataDir:   os.Getenv("ARMARI_V1_DATA_DIR"),
		TracePath: os.Getenv("ARMARI_PDF_TRACE"),
	})
	if err := mygo.Protocol.Handle(pdfScheme, handler); err != nil {
		log.Printf("armari: register %s protocol: %v", pdfScheme, err)
	}
	if err := mygo.Protocol.Handle(fontScheme, NewFontHandler(sysfonts.Config{})); err != nil {
		log.Printf("armari: register %s protocol: %v", fontScheme, err)
	}
	if os.Getenv("ARMARI_V1") == "1" {
		mygo.App.WhenReady(func() {
			openV1ReaderWindow()
		})
	}
}

// NewFontHandler returns an http.Handler serving OS fallback fonts for armari-font://localhost/.
func NewFontHandler(cfg sysfonts.Config) http.Handler {
	return sysfonts.NewHandler(cfg)
}

// openV1ReaderWindow opens the reader harness page (reader-dev.html) in a
// window. It is only reachable with ARMARI_V1=1, and the page itself is only
// embedded in builds made with ARMARI_READER_DEV=1 (it is not a default Vite
// build input), so a default packaged app has nothing to show here.
func openV1ReaderWindow() {
	u := "/reader-dev.html"
	if q := os.Getenv("ARMARI_V1_QUERY"); q != "" {
		u += "?" + strings.TrimPrefix(q, "?")
	}
	mygo.NewWindow(mygo.WindowOptions{
		Title:     "armari reader-dev (V1)",
		Width:     1120,
		Height:    820,
		MinWidth:  640,
		MinHeight: 480,
		URL:       u,
	})
}

// NewPDFHandler returns an http.Handler serving validated PDFs for
// armari-pdf://localhost/<attachment_id>.
func NewPDFHandler(resolver PDFResolver, cfg PDFHandlerConfig) http.Handler {
	return pdfserve.NewHandler(resolver, cfg, parsePDFRequestTarget)
}

func parsePDFRequestTarget(r *http.Request) (string, bool) {
	u := r.URL
	if u == nil || u.Opaque != "" || u.User != nil {
		return "", false
	}
	if u.Scheme != "" && !strings.EqualFold(u.Scheme, pdfScheme) {
		return "", false
	}
	if !strings.EqualFold(u.Host, pdfHost) {
		return "", false
	}
	if u.RawPath != "" {
		if !strings.HasPrefix(u.RawPath, "/") {
			return "", false
		}
		rawID := strings.TrimPrefix(u.RawPath, "/")
		lower := strings.ToLower(rawID)
		if rawID == "" || strings.ContainsAny(rawID, "/\\") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
			return "", false
		}
	}
	if !strings.HasPrefix(u.Path, "/") {
		return "", false
	}
	id := strings.TrimPrefix(u.Path, "/")
	if !pdfserve.IsValidAttachmentID(id) {
		return "", false
	}
	return id, true
}

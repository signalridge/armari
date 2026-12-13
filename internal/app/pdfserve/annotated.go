package pdfserve

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdfannot"
)

// AnnotatedPDFExporter writes an attachment's annotated PDF copy directly to an
// HTTP response writer after verifying caller visibility and library binding.
type AnnotatedPDFExporter interface {
	ServeAnnotatedPDF(ctx context.Context, w http.ResponseWriter, r *http.Request, caller op.Caller, attachmentID string) error
}

// AnnotatedFilename derives a safe "<stem>-annotated.pdf" filename for downloads
// and native save dialogs.
func AnnotatedFilename(candidate, fallbackID string) string {
	base := SanitizeDownloadFilename(candidate, "application/pdf", fallbackID)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" {
		stem = "annotated"
	}
	if strings.HasSuffix(strings.ToLower(stem), "-annotated") {
		return stem + ".pdf"
	}
	return stem + "-annotated.pdf"
}

// WriteVerifiedAnnotatedPDF validates resolved via VerifyAndOpenDownload
// (managed-only, os.OpenRoot symlink confinement inside RootDir, exact size,
// SHA-256 verification, and PDF content-type check), generates an annotated
// copy from the verified file handle, and streams it to w with safe headers.
func WriteVerifiedAnnotatedPDF(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	resolved DownloadAttachment,
	annotations []model.Annotation,
	eng *pdfannot.Engine,
) error {
	f, info, err := VerifyAndOpenDownload(ctx, resolved)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	if !strings.EqualFold(info.ContentType, "application/pdf") {
		return fmt.Errorf("%w: attachment is not a PDF file", ErrDownloadUnavailable)
	}

	filename := AnnotatedFilename(info.Filename, resolved.ID)
	var buf bytes.Buffer
	if eng == nil {
		tmpEng, nErr := pdfannot.NewEngine(ctx)
		if nErr != nil {
			return fmt.Errorf("pdfserve: init pdfannot engine: %w", nErr)
		}
		defer func() { _ = tmpEng.Close() }()
		eng = tmpEng
	}
	if err := eng.ExportCopyFromReaderToWriter(ctx, f, info.Size, &buf, annotations, pdfannot.ExportOptions{}); err != nil {
		return fmt.Errorf("pdfserve: export annotated pdf: %w", err)
	}

	return writeAnnotatedPDFBytes(w, r, filename, buf.Bytes())
}

func writeAnnotatedPDFBytes(w http.ResponseWriter, r *http.Request, filename string, data []byte) error {
	if filename == "" {
		filename = "annotated.pdf"
	}
	encoded := url.PathEscape(filename)
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, filename, encoded))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", downloadCSPHeader)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r != nil && r.Method == http.MethodHead {
		return nil
	}
	_, err := w.Write(data)
	return err
}

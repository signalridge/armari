package httpapi

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/pdfserve"
	"github.com/signalridge/armari/internal/platform/errs"
)

func (h *apiHandler) handleAttachmentPDF(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	authRes, hasAuth := authResultFromContext(r.Context())

	caller, err := h.resolveRequestCaller(r)
	if err != nil {
		e := errs.FromError(err)
		if hasAuth {
			h.recordAudit(r.Context(), authRes, "attachment.pdf", string(e.Code), time.Since(start), "")
		}
		h.writeOpError(w, r, e)
		return
	}
	if (len(caller.Scopes) > 0 || caller.IsRemote() || caller.Transport == op.TransportHTTP) && !caller.HasScope(op.ScopeContent) {
		scopeErr := errs.New(errs.CodeInsufficientScope, "content scope required for attachment download").WithDetails(map[string]any{
			"requiredScope": string(op.ScopeContent),
		})
		if hasAuth {
			h.recordAudit(r.Context(), authRes, "attachment.pdf", string(errs.CodeInsufficientScope), time.Since(start), "")
		}
		h.writeOpError(w, r, scopeErr)
		return
	}
	// M-R-25: Prevent executable HTML / active content rendering from attachments.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")

	if h.cfg.PDFResolver == nil {
		http.NotFound(w, r)
		if hasAuth {
			h.recordAudit(r.Context(), authRes, "attachment.pdf", "404", time.Since(start), "")
		}
		return
	}

	handler := pdfserve.NewHandler(
		pdfserve.ResolverFunc(func(ctx context.Context, id string) (pdfserve.ResolvedAttachment, error) {
			return h.cfg.PDFResolver.ResolvePDF(ctx, caller, id)
		}),
		h.cfg.PDFConfig,
		func(req *http.Request) (string, bool) {
			id := strings.TrimSpace(req.PathValue("id"))
			return id, pdfserve.IsValidAttachmentID(id)
		},
	)
	recW := &statusCaptureWriter{ResponseWriter: w, status: http.StatusOK}
	handler.ServeHTTP(recW, r)
	if hasAuth {
		outcome := "ok"
		if recW.status >= 400 {
			outcome = strconv.Itoa(recW.status)
		}
		h.recordAudit(r.Context(), authRes, "attachment.pdf", outcome, time.Since(start), "")
	}
}

func (h *apiHandler) handleAttachmentDownload(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	authRes, hasAuth := authResultFromContext(r.Context())

	caller, err := h.resolveRequestCaller(r)
	if err != nil {
		e := errs.FromError(err)
		if hasAuth {
			h.recordAudit(r.Context(), authRes, "attachment.download", string(e.Code), time.Since(start), "")
		}
		h.writeOpError(w, r, e)
		return
	}
	if (len(caller.Scopes) > 0 || caller.IsRemote() || caller.Transport == op.TransportHTTP) && !caller.HasScope(op.ScopeContent) {
		scopeErr := errs.New(errs.CodeInsufficientScope, "content scope required for attachment download").WithDetails(map[string]any{
			"requiredScope": string(op.ScopeContent),
		})
		if hasAuth {
			h.recordAudit(r.Context(), authRes, "attachment.download", string(errs.CodeInsufficientScope), time.Since(start), "")
		}
		h.writeOpError(w, r, scopeErr)
		return
	}
	if h.cfg.DownloadResolver == nil {
		if hasAuth {
			h.recordAudit(r.Context(), authRes, "attachment.download", string(errs.CodeNotFound), time.Since(start), "")
		}
		h.writeOpError(w, r, errs.New(errs.CodeNotFound, "attachment download is not configured"))
		return
	}

	id := strings.TrimSpace(r.PathValue("id"))
	if !pdfserve.IsValidAttachmentID(id) {
		if hasAuth {
			h.recordAudit(r.Context(), authRes, "attachment.download", string(errs.CodeInvalidArgument), time.Since(start), "")
		}
		h.writeOpError(w, r, errs.New(errs.CodeInvalidArgument, "invalid attachment id"))
		return
	}

	resolved, err := h.cfg.DownloadResolver.ResolveDownload(r.Context(), caller, id)
	if err != nil {
		e := mapDownloadResolveError(err)
		if hasAuth {
			h.recordAudit(r.Context(), authRes, "attachment.download", string(e.Code), time.Since(start), "")
		}
		h.writeOpError(w, r, e)
		return
	}

	var (
		f    *os.File
		info pdfserve.VerifiedDownloadInfo
	)
	if r.Method == http.MethodHead {
		info, err = pdfserve.OpenDownloadHead(r.Context(), resolved)
	} else {
		f, info, err = pdfserve.VerifyAndOpenDownload(r.Context(), resolved)
	}
	if err != nil {
		e := mapDownloadResolveError(err)
		if hasAuth {
			h.recordAudit(r.Context(), authRes, "attachment.download", string(e.Code), time.Since(start), "")
		}
		h.writeOpError(w, r, e)
		return
	}
	if f != nil {
		defer f.Close()
	}

	recW := &statusCaptureWriter{ResponseWriter: w, status: http.StatusOK}
	_ = pdfserve.WriteVerifiedHTTPDownload(recW, r, f, info)
	if hasAuth {
		outcome := "ok"
		if recW.status >= 400 {
			outcome = strconv.Itoa(recW.status)
		}
		h.recordAudit(r.Context(), authRes, "attachment.download", outcome, time.Since(start), "")
	}
}

func (h *apiHandler) handleAttachmentAnnotatedPDF(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	authRes, hasAuth := authResultFromContext(r.Context())

	caller, err := h.resolveRequestCaller(r)
	if err != nil {
		e := errs.FromError(err)
		if hasAuth {
			h.recordAudit(r.Context(), authRes, "attachment.annotated_pdf", string(e.Code), time.Since(start), "")
		}
		h.writeOpError(w, r, e)
		return
	}
	if (len(caller.Scopes) > 0 || caller.IsRemote() || caller.Transport == op.TransportHTTP) && !caller.HasScope(op.ScopeContent) {
		scopeErr := errs.New(errs.CodeInsufficientScope, "content scope required for annotated PDF export").WithDetails(map[string]any{
			"requiredScope": string(op.ScopeContent),
		})
		if hasAuth {
			h.recordAudit(r.Context(), authRes, "attachment.annotated_pdf", string(errs.CodeInsufficientScope), time.Since(start), "")
		}
		h.writeOpError(w, r, scopeErr)
		return
	}
	exporter := h.cfg.AnnotatedPDFExporter
	if exporter == nil {
		if exp, ok := h.cfg.DownloadResolver.(pdfserve.AnnotatedPDFExporter); ok {
			exporter = exp
		}
	}
	if exporter == nil {
		if hasAuth {
			h.recordAudit(r.Context(), authRes, "attachment.annotated_pdf", string(errs.CodeNotFound), time.Since(start), "")
		}
		h.writeOpError(w, r, errs.New(errs.CodeNotFound, "annotated PDF export is not configured"))
		return
	}

	id := strings.TrimSpace(r.PathValue("id"))
	if !pdfserve.IsValidAttachmentID(id) {
		if hasAuth {
			h.recordAudit(r.Context(), authRes, "attachment.annotated_pdf", string(errs.CodeInvalidArgument), time.Since(start), "")
		}
		h.writeOpError(w, r, errs.New(errs.CodeInvalidArgument, "invalid attachment id"))
		return
	}

	recW := &statusCaptureWriter{ResponseWriter: w, status: http.StatusOK}
	if err := exporter.ServeAnnotatedPDF(r.Context(), recW, r, caller, id); err != nil {
		e := mapDownloadResolveError(err)
		if hasAuth {
			h.recordAudit(r.Context(), authRes, "attachment.annotated_pdf", string(e.Code), time.Since(start), "")
		}
		if !recW.wrote {
			h.writeOpError(w, r, e)
		}
		return
	}
	if hasAuth {
		outcome := "ok"
		if recW.status >= 400 {
			outcome = strconv.Itoa(recW.status)
		}
		h.recordAudit(r.Context(), authRes, "attachment.annotated_pdf", outcome, time.Since(start), "")
	}
}

func mapDownloadResolveError(err error) *errs.Error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return errs.New(errs.CodeNotFound, "attachment not found")
	case errors.Is(err, pdfserve.ErrDownloadNotManaged),
		errors.Is(err, pdfserve.ErrDownloadRemote),
		errors.Is(err, pdfserve.ErrDownloadHashMismatch),
		errors.Is(err, pdfserve.ErrDownloadUnverified),
		errors.Is(err, pdfserve.ErrDownloadUnavailable):
		return errs.New(errs.CodeConflict, err.Error())
	default:
		return errs.FromError(err)
	}
}

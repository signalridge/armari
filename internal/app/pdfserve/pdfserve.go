package pdfserve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	pdfMagic     = "%PDF-"
	pdfMimeType  = "application/pdf"
	pdfCopyChunk = 64 << 10
	linkManaged  = "managed"
)

// ResolvedAttachment describes an attachment record resolved by ID for
// Range-validated PDF serving (spec.md §7.1).
type ResolvedAttachment struct {
	// Path is the on-disk file path of the attachment.
	Path string
	// ContentType is the MIME type registered in attachments.content_type.
	ContentType string
	// LinkMode is "managed" or "linked" for library attachments.
	LinkMode string
	// RootDir is the library root directory for managed attachments.
	RootDir string
	// RelPath is the relative path inside RootDir for managed attachments.
	RelPath string
}

// PDFResolver resolves an attachment ID to its registered attachment metadata.
type PDFResolver interface {
	Resolve(ctx context.Context, id string) (ResolvedAttachment, error)
}

// ResolverFunc adapts a function to PDFResolver.
type ResolverFunc func(ctx context.Context, id string) (ResolvedAttachment, error)

// Resolve calls f(ctx, id).
func (f ResolverFunc) Resolve(ctx context.Context, id string) (ResolvedAttachment, error) {
	return f(ctx, id)
}

// Config configures validated PDF Range serving.
type Config struct {
	// DataDir optionally restricts resolved files to reside inside this
	// directory, refusing symlinks or relative segments that escape it.
	DataDir string
	// TracePath optionally points to a JSON-lines file where every request's
	// method, Range header, returned byte interval, and byte count are appended.
	TracePath string
}

// TraceEntry records one handled PDF request in JSON lines.
type TraceEntry struct {
	Time        string `json:"time"`
	Kind        string `json:"kind"`
	Method      string `json:"method"`
	URL         string `json:"url"`
	ID          string `json:"id"`
	RangeHeader string `json:"range_header,omitempty"`
	Status      int    `json:"status"`
	RangeStart  *int64 `json:"range_start,omitempty"`
	RangeEnd    *int64 `json:"range_end,omitempty"`
	BytesSent   int64  `json:"bytes_sent"`
	TotalSize   int64  `json:"total_size,omitempty"`
	DurationMS  int64  `json:"duration_ms"`
	Error       string `json:"error,omitempty"`
}

// Handler serves validated PDF bytes with single-byte Range support for a caller-supplied
// target parser (e.g. armari-pdf://localhost/<id> or /api/v1/attachments/{id}/pdf).
type Handler struct {
	resolver PDFResolver
	cfg      Config
	parseID  func(r *http.Request) (string, bool)
	traceMu  sync.Mutex
}

// NewHandler builds a Handler using parseID to extract and validate the attachment ID.
func NewHandler(resolver PDFResolver, cfg Config, parseID func(r *http.Request) (string, bool)) *Handler {
	return &Handler{
		resolver: resolver,
		cfg:      cfg,
		parseID:  parseID,
	}
}

// IsValidAttachmentID reports whether id is a safe single-segment attachment identifier.
func IsValidAttachmentID(id string) bool {
	if id == "" || id == "." || id == ".." || strings.Contains(id, "..") {
		return false
	}
	if strings.ContainsAny(id, "/\\") || strings.ContainsRune(id, 0) {
		return false
	}
	return true
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	entry := TraceEntry{
		Time:        started.UTC().Format(time.RFC3339Nano),
		Kind:        "pdf_request",
		Method:      r.Method,
		URL:         r.URL.String(),
		RangeHeader: r.Header.Get("Range"),
	}
	defer func() {
		entry.DurationMS = time.Since(started).Milliseconds()
		h.writeTrace(entry)
	}()

	w.Header().Set("X-Content-Type-Options", "nosniff")

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		entry.Status = http.StatusMethodNotAllowed
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.parseID == nil {
		entry.Status = http.StatusNotFound
		http.NotFound(w, r)
		return
	}
	id, ok := h.parseID(r)
	if !ok || !IsValidAttachmentID(id) {
		entry.Status = http.StatusNotFound
		http.NotFound(w, r)
		return
	}
	entry.ID = id

	if h.resolver == nil {
		entry.Status = http.StatusNotFound
		http.NotFound(w, r)
		return
	}
	resolved, err := h.resolver.Resolve(r.Context(), id)
	if err != nil || resolved.Path == "" {
		entry.Status = http.StatusNotFound
		if err != nil {
			entry.Error = err.Error()
		}
		http.NotFound(w, r)
		return
	}
	if !IsRegisteredPDFContentType(resolved.ContentType) {
		entry.Status = http.StatusNotFound
		entry.Error = fmt.Sprintf("unsupported attachment content_type %q", resolved.ContentType)
		http.NotFound(w, r)
		return
	}

	f, size, err := openValidatedPDF(resolved, h.cfg.DataDir)
	if err != nil {
		entry.Status = http.StatusNotFound
		entry.Error = err.Error()
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	entry.TotalSize = size

	rangeStart, rangeEnd, sent, status, err := serveSingleByteRange(r, w, f, size, entry.RangeHeader, func() {
		w.Header().Set("Content-Type", pdfMimeType)
	})
	entry.Status = status
	entry.RangeStart = rangeStart
	entry.RangeEnd = rangeEnd
	entry.BytesSent = sent
	if err != nil {
		entry.Error = err.Error()
	}
}

func serveSingleByteRange(
	r *http.Request,
	w http.ResponseWriter,
	f *os.File,
	size int64,
	rangeHeader string,
	beforeWrite func(),
) (rangeStartPtr, rangeEndPtr *int64, bytesSent int64, status int, err error) {
	// RFC 9110 §13.1.5: a stale If-Range validator means the client holds bytes
	// of another representation, so send the whole file instead of a range.
	if ifRange := strings.TrimSpace(r.Header.Get("If-Range")); ifRange != "" && ifRange != w.Header().Get("ETag") {
		rangeHeader = ""
	}
	rangeStart, rangeEnd, hasRange, perr := parseSingleByteRange(rangeHeader, size)
	if perr != nil {
		if errors.Is(perr, errRangeNotSatisfied) {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return nil, nil, 0, http.StatusRequestedRangeNotSatisfiable, perr
		}
		// RFC 9110 §14.2: ignore unknown units, malformed syntax, and
		// unsupported multi-range headers and serve the full representation.
		hasRange = false
	}

	if beforeWrite != nil {
		beforeWrite()
	}
	w.Header().Set("Accept-Ranges", "bytes")

	if hasRange {
		length := rangeEnd - rangeStart + 1
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rangeStart, rangeEnd, size))
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		w.WriteHeader(http.StatusPartialContent)

		if r.Method == http.MethodHead {
			return &rangeStart, &rangeEnd, 0, http.StatusPartialContent, nil
		}
		if f == nil {
			return &rangeStart, &rangeEnd, 0, http.StatusPartialContent, errors.New("missing file handle")
		}
		if _, serr := f.Seek(rangeStart, io.SeekStart); serr != nil {
			return &rangeStart, &rangeEnd, 0, http.StatusPartialContent, serr
		}
		n, cerr := copyRange(r.Context(), w, f, length)
		return &rangeStart, &rangeEnd, n, http.StatusPartialContent, cerr
	}

	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	var startPtr, endPtr *int64
	if size > 0 {
		start := int64(0)
		end := size - 1
		startPtr = &start
		endPtr = &end
	}
	w.WriteHeader(http.StatusOK)

	if r.Method == http.MethodHead {
		return startPtr, endPtr, 0, http.StatusOK, nil
	}
	if f == nil {
		return startPtr, endPtr, 0, http.StatusOK, errors.New("missing file handle")
	}
	if _, serr := f.Seek(0, io.SeekStart); serr != nil {
		return startPtr, endPtr, 0, http.StatusOK, serr
	}
	n, cerr := copyRange(r.Context(), w, f, size)
	return startPtr, endPtr, n, http.StatusOK, cerr
}

// IsRegisteredPDFContentType reports whether contentType is application/pdf.
func IsRegisteredPDFContentType(contentType string) bool {
	return strings.EqualFold(strings.TrimSpace(contentType), pdfMimeType)
}

func openValidatedPDF(resolved ResolvedAttachment, dataDir string) (*os.File, int64, error) {
	f, info, err := openContainedAttachment(resolved.Path, resolved.LinkMode, resolved.RootDir, resolved.RelPath, dataDir)
	if err != nil {
		return nil, 0, err
	}

	var hdr [len(pdfMagic)]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		f.Close()
		return nil, 0, fmt.Errorf("read pdf header: %w", err)
	}
	if string(hdr[:]) != pdfMagic {
		f.Close()
		return nil, 0, errors.New("invalid pdf header")
	}
	return f, info.Size(), nil
}

func openContainedAttachment(targetPath, linkMode, rootDir, relPath, dataDir string) (*os.File, os.FileInfo, error) {
	if strings.ContainsRune(targetPath, 0) || strings.ContainsRune(relPath, 0) {
		return nil, nil, errors.New("invalid path")
	}
	var f *os.File
	var err error
	switch {
	case linkMode == linkManaged:
		if strings.TrimSpace(rootDir) == "" {
			return nil, nil, errors.New("managed attachment missing library root")
		}
		managedTarget := targetPath
		if relPath != "" {
			managedTarget = filepath.Join(rootDir, filepath.FromSlash(relPath))
		}
		f, err = openInsideDataDir(managedTarget, rootDir)
	case dataDir != "":
		f, err = openInsideDataDir(targetPath, dataDir)
	default:
		f, err = os.Open(targetPath)
	}
	if err != nil {
		return nil, nil, err
	}

	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, errors.New("not a regular file")
	}
	return f, info, nil
}

func openInsideDataDir(targetPath, dataDir string) (*os.File, error) {
	absRoot, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	evalRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, err
	}

	candidate := targetPath
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(absRoot, candidate)
	}
	absTarget, err := filepath.Abs(candidate)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errors.New("path escapes data directory")
	}

	evalTarget, err := filepath.EvalSymlinks(absTarget)
	if err != nil {
		return nil, err
	}
	evalRel, err := filepath.Rel(evalRoot, evalTarget)
	if err != nil || evalRel == "." || evalRel == ".." || strings.HasPrefix(evalRel, ".."+string(filepath.Separator)) {
		return nil, errors.New("symlink escapes data directory")
	}

	root, err := os.OpenRoot(evalRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Open(rel)
}

var (
	errInvalidRange      = errors.New("invalid range header")
	errMultiRange        = errors.New("multiple ranges not supported")
	errRangeNotSatisfied = errors.New("range not satisfiable")
)

func parseSingleByteRange(header string, size int64) (start, end int64, hasRange bool, err error) {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0, 0, false, nil
	}
	unit, spec, ok := strings.Cut(header, "=")
	if !ok || !strings.EqualFold(strings.TrimSpace(unit), "bytes") {
		return 0, 0, false, errInvalidRange
	}
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return 0, 0, false, errInvalidRange
	}
	if strings.Contains(spec, ",") {
		return 0, 0, false, errMultiRange
	}
	startStr, endStr, ok := strings.Cut(spec, "-")
	if !ok {
		return 0, 0, false, errInvalidRange
	}
	startStr = strings.TrimSpace(startStr)
	endStr = strings.TrimSpace(endStr)
	if startStr == "" && endStr == "" {
		return 0, 0, false, errInvalidRange
	}
	if size <= 0 {
		return 0, 0, false, errRangeNotSatisfied
	}

	if startStr == "" {
		suffix, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffix < 0 {
			return 0, 0, false, errInvalidRange
		}
		if suffix == 0 {
			return 0, 0, false, errRangeNotSatisfied
		}
		start = max(size-suffix, 0)
		end = size - 1
		return start, end, true, nil
	}

	start, err = strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 {
		return 0, 0, false, errInvalidRange
	}
	if start >= size {
		return 0, 0, false, errRangeNotSatisfied
	}
	if endStr == "" {
		return start, size - 1, true, nil
	}
	end, err = strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < 0 {
		return 0, 0, false, errInvalidRange
	}
	if end < start {
		return 0, 0, false, errInvalidRange
	}
	if end >= size {
		end = size - 1
	}
	return start, end, true, nil
}

func copyRange(ctx context.Context, w io.Writer, r io.Reader, n int64) (int64, error) {
	if n <= 0 {
		return 0, nil
	}
	buf := make([]byte, min(n, pdfCopyChunk))
	var written int64
	for written < n {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		toRead := min(int64(len(buf)), n-written)
		nr, rerr := r.Read(buf[:toRead])
		if nr > 0 {
			nw, werr := w.Write(buf[:nr])
			written += int64(nw)
			if werr != nil {
				return written, werr
			}
			if nw != nr {
				return written, io.ErrShortWrite
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) && written == n {
				return written, nil
			}
			return written, rerr
		}
	}
	return written, nil
}

func (h *Handler) writeTrace(entry TraceEntry) {
	if h.cfg.TracePath == "" {
		return
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	line = append(line, '\n')

	h.traceMu.Lock()
	defer h.traceMu.Unlock()
	if dir := filepath.Dir(h.cfg.TracePath); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	f, err := os.OpenFile(h.cfg.TracePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(line)
}

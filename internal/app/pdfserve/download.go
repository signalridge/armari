package pdfserve

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/signalridge/armari/internal/platform/pathutil"
)

const (
	stateOK      = "ok"
	stateMissing = "missing"
	stateChanged = "changed"
	stateRemote  = "remote"

	downloadCSPHeader = "default-src 'none'; sandbox"
)

var (
	// ErrDownloadNotManaged indicates the attachment is not library-managed (linked).
	ErrDownloadNotManaged = errors.New("only managed attachments can be exported or downloaded")
	// ErrDownloadRemote indicates the attachment is stored remotely and not present locally.
	ErrDownloadRemote = errors.New("attachment is stored remotely and has not been downloaded locally")
	// ErrDownloadUnverified indicates the attachment lacks a valid SHA-256 digest.
	ErrDownloadUnverified = errors.New("attachment lacks a recorded sha256 digest")
	// ErrDownloadHashMismatch indicates the file on disk does not match its recorded SHA-256 digest or size.
	ErrDownloadHashMismatch = errors.New("attachment file digest or size does not match recorded hash")
	// ErrDownloadUnavailable indicates the attachment cannot be exported in its current state or target path.
	ErrDownloadUnavailable = errors.New("attachment is not available for export")
)

// DownloadAttachment describes a resolved managed attachment eligible for
// hash-verified export or HTTP authorized download.
type DownloadAttachment struct {
	ID          string
	Path        string
	ContentType string
	SHA256      string
	Size        int64
	State       string
	LinkMode    string
	RootDir     string
	DataDir     string
	RelPath     string
	Filename    string
}

// VerifiedDownloadInfo holds metadata verified against disk for an open attachment file.
type VerifiedDownloadInfo struct {
	Size        int64
	SHA256      string
	ContentType string
	Filename    string
}

// SanitizeDownloadFilename returns a safe single-segment filename suitable for
// Content-Disposition headers and OS Save dialogs.
func SanitizeDownloadFilename(candidate, contentType, fallbackID string) string {
	name := strings.TrimSpace(candidate)
	name = strings.ReplaceAll(name, "\\", "/")
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f:
			continue
		case r == '"' || r == ';' || r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '<' || r == '>' || r == '|':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	cleaned := strings.Trim(b.String(), ". ")
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		cleaned = strings.TrimSpace(fallbackID)
		if cleaned == "" || cleaned == "." || cleaned == ".." {
			cleaned = "attachment"
		}
	}
	if filepath.Ext(cleaned) == "" {
		if ext := extensionForContentType(contentType); ext != "" {
			cleaned += ext
		}
	}
	return cleaned
}

func extensionForContentType(contentType string) string {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if media, _, err := mime.ParseMediaType(ct); err == nil && media != "" {
		ct = media
	}
	switch ct {
	case pdfMimeType:
		return ".pdf"
	case "text/markdown":
		return ".md"
	case "text/plain":
		return ".txt"
	case "application/json":
		return ".json"
	default:
		if exts, err := mime.ExtensionsByType(ct); err == nil && len(exts) > 0 {
			return exts[0]
		}
		return ""
	}
}

func normalizeContentType(contentType string) string {
	ct := strings.TrimSpace(contentType)
	if ct == "" {
		return "application/octet-stream"
	}
	if media, _, err := mime.ParseMediaType(ct); err == nil && media != "" {
		return media
	}
	return "application/octet-stream"
}

// VerifyAndOpenDownload validates managed link mode, attachment state, containment
// strictly inside RootDir (never DataDir), regular file status, exact file size,
// and SHA-256 digest before returning the rewound file handle and verified metadata.
func VerifyAndOpenDownload(ctx context.Context, resolved DownloadAttachment) (*os.File, VerifiedDownloadInfo, error) {
	return openValidatedDownload(ctx, resolved, true)
}

// OpenDownloadHead validates managed link mode, attachment state, containment
// inside RootDir, regular file status, and exact file size for HEAD requests
// without reading and hashing the entire file body.
func OpenDownloadHead(ctx context.Context, resolved DownloadAttachment) (VerifiedDownloadInfo, error) {
	_, info, err := openValidatedDownload(ctx, resolved, false)
	return info, err
}

func openValidatedDownload(ctx context.Context, resolved DownloadAttachment, verifyHash bool) (*os.File, VerifiedDownloadInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, VerifiedDownloadInfo{}, err
	}
	if resolved.LinkMode != linkManaged {
		return nil, VerifiedDownloadInfo{}, ErrDownloadNotManaged
	}
	switch resolved.State {
	case stateOK:
	case stateRemote:
		return nil, VerifiedDownloadInfo{}, ErrDownloadRemote
	case stateMissing:
		return nil, VerifiedDownloadInfo{}, os.ErrNotExist
	case stateChanged:
		return nil, VerifiedDownloadInfo{}, ErrDownloadHashMismatch
	default:
		return nil, VerifiedDownloadInfo{}, fmt.Errorf("%w: state %q", ErrDownloadUnavailable, resolved.State)
	}

	expectedSHA := strings.ToLower(strings.TrimSpace(resolved.SHA256))
	rawSHA, hexErr := hex.DecodeString(expectedSHA)
	if hexErr != nil || len(rawSHA) != sha256.Size {
		return nil, VerifiedDownloadInfo{}, ErrDownloadUnverified
	}
	if strings.TrimSpace(resolved.RootDir) == "" || strings.TrimSpace(resolved.RelPath) == "" {
		return nil, VerifiedDownloadInfo{}, fmt.Errorf("%w: missing managed library path", ErrDownloadUnavailable)
	}

	f, st, err := openContainedAttachment("", linkManaged, resolved.RootDir, resolved.RelPath, "")
	if err != nil {
		return nil, VerifiedDownloadInfo{}, err
	}

	if st.Size() != resolved.Size {
		_ = f.Close()
		return nil, VerifiedDownloadInfo{}, fmt.Errorf("%w: size %d != recorded %d", ErrDownloadHashMismatch, st.Size(), resolved.Size)
	}

	actualSHA := expectedSHA
	actualSize := st.Size()
	if verifyHash {
		h := sha256.New()
		buf := make([]byte, pdfCopyChunk)
		actualSize = 0
		for {
			if err := ctx.Err(); err != nil {
				_ = f.Close()
				return nil, VerifiedDownloadInfo{}, err
			}
			n, rerr := f.Read(buf)
			if n > 0 {
				actualSize += int64(n)
				_, _ = h.Write(buf[:n])
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					break
				}
				_ = f.Close()
				return nil, VerifiedDownloadInfo{}, fmt.Errorf("read attachment for hash check: %w", rerr)
			}
		}

		if actualSize != resolved.Size {
			_ = f.Close()
			return nil, VerifiedDownloadInfo{}, fmt.Errorf("%w: read %d != recorded %d", ErrDownloadHashMismatch, actualSize, resolved.Size)
		}
		actualSHA = hex.EncodeToString(h.Sum(nil))
		if subtle.ConstantTimeCompare([]byte(actualSHA), []byte(expectedSHA)) != 1 {
			_ = f.Close()
			return nil, VerifiedDownloadInfo{}, ErrDownloadHashMismatch
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			_ = f.Close()
			return nil, VerifiedDownloadInfo{}, fmt.Errorf("rewind verified attachment: %w", err)
		}
	} else {
		_ = f.Close()
		f = nil
	}

	candidate := strings.TrimSpace(resolved.Filename)
	if candidate == "" {
		candidate = filepath.Base(resolved.RelPath)
	}
	ct := normalizeContentType(resolved.ContentType)
	cleanName := SanitizeDownloadFilename(candidate, ct, resolved.ID)

	return f, VerifiedDownloadInfo{
		Size:        actualSize,
		SHA256:      actualSHA,
		ContentType: ct,
		Filename:    cleanName,
	}, nil
}

// CopyVerifiedToPath copies src (rewound to offset 0) to destPath via a temp file
// in the destination directory, rejecting destinations matching srcAbsPath or
// falling inside any active library/data directory in forbiddenDirs before
// writing or renaming, and re-verifying size and SHA-256 on the written bytes.
func CopyVerifiedToPath(ctx context.Context, src *os.File, info VerifiedDownloadInfo, srcAbsPath, destPath string, forbiddenDirs ...string) error {
	if src == nil {
		return ErrDownloadUnavailable
	}
	if strings.TrimSpace(destPath) == "" || strings.ContainsRune(destPath, 0) {
		return fmt.Errorf("%w: invalid destination path", ErrDownloadUnavailable)
	}
	cleanDest := filepath.Clean(destPath)
	for _, dir := range forbiddenDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		inside, cerr := pathutil.IsWithinCanonicalDir(cleanDest, dir)
		if cerr != nil {
			return fmt.Errorf("%w: verify export destination: %v", ErrDownloadUnavailable, cerr)
		}
		if inside {
			return fmt.Errorf("%w: destination cannot be inside library or data directory", ErrDownloadUnavailable)
		}
	}
	if srcAbsPath != "" {
		if srcInfo, serr := src.Stat(); serr == nil {
			if dstInfo, derr := os.Stat(cleanDest); derr == nil && os.SameFile(srcInfo, dstInfo) {
				return fmt.Errorf("%w: destination cannot overwrite library source file", ErrDownloadUnavailable)
			}
		}
		if evalSrc, e1 := filepath.EvalSymlinks(srcAbsPath); e1 == nil {
			if evalDst, e2 := pathutil.CanonicalPathWithAncestors(cleanDest); e2 == nil && evalSrc == evalDst {
				return fmt.Errorf("%w: destination cannot overwrite library source file", ErrDownloadUnavailable)
			}
		}
	}

	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind verified attachment: %w", err)
	}

	destDir := filepath.Dir(cleanDest)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return fmt.Errorf("create export directory: %w", err)
	}

	tmp, err := os.CreateTemp(destDir, ".armari-export-*")
	if err != nil {
		return fmt.Errorf("create export temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	buf := make([]byte, pdfCopyChunk)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			_ = tmp.Close()
			return err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			nw, werr := tmp.Write(buf[:n])
			written += int64(nw)
			if werr != nil {
				_ = tmp.Close()
				return fmt.Errorf("write export temp file: %w", werr)
			}
			if nw != n {
				_ = tmp.Close()
				return io.ErrShortWrite
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			_ = tmp.Close()
			return fmt.Errorf("read verified attachment: %w", rerr)
		}
	}

	if written != info.Size {
		_ = tmp.Close()
		return fmt.Errorf("%w: copied %d != verified %d", ErrDownloadHashMismatch, written, info.Size)
	}
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(h.Sum(nil))), []byte(info.SHA256)) != 1 {
		_ = tmp.Close()
		return ErrDownloadHashMismatch
	}

	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync export temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close export temp file: %w", err)
	}
	if err := os.Rename(tmpPath, cleanDest); err != nil {
		return fmt.Errorf("move exported file into place: %w", err)
	}
	cleanupTmp = false
	return nil
}

// WriteVerifiedHTTPDownload writes authorized download headers (forcing
// application/octet-stream for non-PDF files and a strict sandbox CSP), handles
// single-byte HTTP Range requests via the shared /pdf path, and streams f to w.
func WriteVerifiedHTTPDownload(w http.ResponseWriter, r *http.Request, f *os.File, info VerifiedDownloadInfo) error {
	serveCT := "application/octet-stream"
	if strings.EqualFold(info.ContentType, pdfMimeType) {
		serveCT = pdfMimeType
	}
	cd := mime.FormatMediaType("attachment", map[string]string{"filename": info.Filename})
	if cd == "" {
		cd = "attachment"
	}

	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", downloadCSPHeader)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("ETag", `"`+"sha256-"+info.SHA256+`"`)

	_, _, _, _, err := serveSingleByteRange(r, w, f, info.Size, r.Header.Get("Range"), func() {
		w.Header().Set("Content-Type", serveCT)
		w.Header().Set("Content-Disposition", cd)
	})
	if errors.Is(err, errRangeNotSatisfied) {
		return nil
	}
	return err
}

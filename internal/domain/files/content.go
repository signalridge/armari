package files

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	pdfMagic        = "%PDF-"
	sniffBytesCount = 512
)

// ErrNotPDF indicates a file's header does not start with %PDF-.
var ErrNotPDF = errors.New("files: file header is not %PDF-")

// FileInfo holds inspected metadata and digest of a local file.
type FileInfo struct {
	SHA256          string
	Size            int64
	MTime           int64
	ContentType     string
	SourceSize      int64
	SourceMTimeNano int64
}

// DetectContentType detects MIME type strictly from header bytes, ignoring filename extensions.
func DetectContentType(header []byte) string {
	if bytes.HasPrefix(header, []byte(pdfMagic)) {
		return "application/pdf"
	}
	ct := http.DetectContentType(header)
	if mediaType, _, err := mime.ParseMediaType(ct); err == nil && mediaType != "" {
		return mediaType
	}
	return ct
}

// DetectFileContentType opens path and detects its MIME type from the first 512 bytes.
func DetectFileContentType(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("files: open %q for content detection: %w", path, err)
	}
	defer f.Close()

	var buf [sniffBytesCount]byte
	n, err := io.ReadFull(f, buf[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", fmt.Errorf("files: read header %q: %w", path, err)
	}
	return DetectContentType(buf[:n]), nil
}

// InspectFile validates that path is a regular file and returns its SHA-256,
// size, mtime (Unix ms), and header-detected content type.
func InspectFile(path string) (FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return FileInfo{}, fmt.Errorf("files: open %q: %w", path, err)
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return FileInfo{}, fmt.Errorf("files: stat %q: %w", path, err)
	}
	if !st.Mode().IsRegular() {
		return FileInfo{}, fmt.Errorf("files: %q is not a regular file", path)
	}

	h := sha256.New()
	var hdr [sniffBytesCount]byte
	hdrLen := 0
	buf := make([]byte, 64*1024)
	var total int64

	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			if hdrLen < len(hdr) {
				copied := copy(hdr[hdrLen:], buf[:n])
				hdrLen += copied
			}
			if _, err := h.Write(buf[:n]); err != nil {
				return FileInfo{}, fmt.Errorf("files: hash %q: %w", path, err)
			}
			total += int64(n)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return FileInfo{}, fmt.Errorf("files: read %q: %w", path, readErr)
		}
	}

	return FileInfo{
		SHA256:      hex.EncodeToString(h.Sum(nil)),
		Size:        total,
		MTime:       st.ModTime().UnixMilli(),
		ContentType: DetectContentType(hdr[:hdrLen]),
	}, nil
}

// PendingSuffix marks a staged managed file that has been copied, fsynced and
// hash-verified but not yet published under its final name. The final path is
// the pending path without the suffix. A pending file whose attachment row
// exists is completed by the file check (RecoverPendingPublish); one without a
// row is an orphan removed by SweepOrphanPending (spec.md section 6.1).
const PendingSuffix = ".armari-pending"

// ErrReadbackMismatch indicates the staged copy did not hash to the bytes read
// from the source.
var ErrReadbackMismatch = errors.New("files: staged copy failed read-back verification")

// StageHooks injects controlled failures into the staging steps of a managed
// import. Both fields are optional and nil outside tests.
type StageHooks struct {
	// AfterCopy runs after the source bytes are written to the staged temp file,
	// before it is fsynced and read back.
	AfterCopy func() error
	// AfterReadback runs after the staged file's hash was read back and matched.
	AfterReadback func() error
}

// stagedCopy is a managed copy that is durable and verified but still under its
// pending name.
type stagedCopy struct {
	rel        string // final library-relative path (slash separated)
	finalAbs   string
	pendingAbs string
	info       FileInfo
}

var (
	liveMu      sync.Mutex
	livePending = map[string]struct{}{} // pending paths owned by an in-flight import
)

func markLivePending(p string) {
	liveMu.Lock()
	livePending[p] = struct{}{}
	liveMu.Unlock()
}

func unmarkLivePending(p string) {
	liveMu.Lock()
	delete(livePending, p)
	liveMu.Unlock()
}

func isLivePending(p string) bool {
	liveMu.Lock()
	defer liveMu.Unlock()
	_, ok := livePending[p]
	return ok
}

// syncDir fsyncs a directory so a preceding rename is durable (best effort; a
// no-op where directories cannot be opened for sync, such as Windows).
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// publish atomically renames the pending file into its final path and fsyncs the
// directory so the published name is durable before a move import deletes its
// source. If a concurrent file check already completed the rename, that counts
// as success.
func (s *stagedCopy) publish() error {
	if err := os.Rename(s.pendingAbs, s.finalAbs); err != nil {
		if _, pErr := os.Stat(s.pendingAbs); errors.Is(pErr, os.ErrNotExist) {
			if _, fErr := os.Stat(s.finalAbs); fErr == nil {
				unmarkLivePending(s.pendingAbs)
				return nil
			}
		}
		return fmt.Errorf("files: atomic publish to %q: %w", s.finalAbs, err)
	}
	syncDir(filepath.Dir(s.finalAbs))
	unmarkLivePending(s.pendingAbs)
	return nil
}

// discard removes the pending file (best effort).
func (s *stagedCopy) discard() {
	_ = os.Remove(s.pendingAbs)
	unmarkLivePending(s.pendingAbs)
}

// copyAtomicallyWithHash copies srcPath into the library and publishes it under
// its final managed path. It is stageCopy followed immediately by publish; the
// move import (spec.md section 6.1) calls the two separately around its commit.
func copyAtomicallyWithHash(libDir, paperID, srcPath, desiredFilename string, requirePDF bool) (relPath string, info FileInfo, err error) {
	staged, err := stageCopy(libDir, paperID, srcPath, desiredFilename, requirePDF, nil)
	if err != nil {
		return "", FileInfo{}, err
	}
	if err := staged.publish(); err != nil {
		staged.discard()
		return "", FileInfo{}, err
	}
	return staged.rel, staged.info, nil
}

// stageCopy copies srcPath to a temporary file in the paper directory computing
// SHA-256, size and content type in one pass, fsyncs it, reads it back to verify
// the hash, then reserves the final name by renaming it to <final>.armari-pending.
// The final path stays absent until publish is called.
func stageCopy(libDir, paperID, srcPath, desiredFilename string, requirePDF bool, hooks *StageHooks) (*stagedCopy, error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return nil, fmt.Errorf("files: open source %q: %w", srcPath, err)
	}
	defer src.Close()

	st, err := src.Stat()
	if err != nil {
		return nil, fmt.Errorf("files: stat source %q: %w", srcPath, err)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("files: source %q is not a regular file", srcPath)
	}

	dirRel, err := PaperDirRel(paperID)
	if err != nil {
		return nil, err
	}
	dirAbs := filepath.Join(libDir, filepath.FromSlash(dirRel))
	tmp, err := createTempInPaperDir(dirAbs)
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	var hdr [sniffBytesCount]byte
	hdrLen := 0
	buf := make([]byte, 64*1024)
	var total int64

	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			if hdrLen < len(hdr) {
				copied := copy(hdr[hdrLen:], buf[:n])
				hdrLen += copied
			}
			// Check PDF magic as soon as we have the first bytes.
			if requirePDF && total == 0 && hdrLen >= len(pdfMagic) && DetectContentType(hdr[:hdrLen]) != "application/pdf" {
				_ = tmp.Close()
				return nil, ErrNotPDF
			}
			if _, err := h.Write(buf[:n]); err != nil {
				_ = tmp.Close()
				return nil, fmt.Errorf("files: hash %q: %w", srcPath, err)
			}
			if _, err := tmp.Write(buf[:n]); err != nil {
				_ = tmp.Close()
				return nil, fmt.Errorf("files: write temp file: %w", err)
			}
			total += int64(n)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			_ = tmp.Close()
			return nil, fmt.Errorf("files: read source %q: %w", srcPath, readErr)
		}
	}

	ct := DetectContentType(hdr[:hdrLen])
	if requirePDF && ct != "application/pdf" {
		_ = tmp.Close()
		return nil, ErrNotPDF
	}

	if hooks != nil && hooks.AfterCopy != nil {
		if err := hooks.AfterCopy(); err != nil {
			_ = tmp.Close()
			return nil, err
		}
	}

	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("files: sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("files: close temp file: %w", err)
	}

	// Read the staged bytes back from disk and compare with what was read from
	// the source (spec.md section 6.1: read back and verify the hash).
	wantSHA := hex.EncodeToString(h.Sum(nil))
	gotSHA, err := hashFileSHA256(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("files: read back staged file: %w", err)
	}
	if gotSHA != wantSHA {
		return nil, ErrReadbackMismatch
	}
	if hooks != nil && hooks.AfterReadback != nil {
		if err := hooks.AfterReadback(); err != nil {
			return nil, err
		}
	}

	// Preserve readable extension if non-PDF, or ensure .pdf for PDFs.
	finalDesired := desiredFilename
	if ct == "application/pdf" && !strings.EqualFold(filepath.Ext(finalDesired), ".pdf") {
		finalDesired = strings.TrimSuffix(finalDesired, filepath.Ext(finalDesired)) + ".pdf"
	}

	allocMu.Lock()
	rel, abs, err := allocateManagedPathLocked(libDir, paperID, finalDesired, "")
	if err != nil {
		allocMu.Unlock()
		return nil, err
	}
	if err := os.Rename(tmpPath, abs+PendingSuffix); err != nil {
		allocMu.Unlock()
		return nil, fmt.Errorf("files: stage %q: %w", abs, err)
	}
	markLivePending(abs + PendingSuffix)
	allocMu.Unlock()
	syncDir(filepath.Dir(abs))
	cleanupTmp = false

	dstStat, err := os.Stat(abs + PendingSuffix)
	if err != nil {
		_ = os.Remove(abs + PendingSuffix)
		unmarkLivePending(abs + PendingSuffix)
		return nil, fmt.Errorf("files: stat staged file %q: %w", abs, err)
	}

	return &stagedCopy{
		rel:        rel,
		finalAbs:   abs,
		pendingAbs: abs + PendingSuffix,
		info: FileInfo{
			SHA256:          wantSHA,
			Size:            total,
			MTime:           dstStat.ModTime().UnixMilli(),
			ContentType:     ct,
			SourceSize:      st.Size(),
			SourceMTimeNano: st.ModTime().UnixNano(),
		},
	}, nil
}

// createTempInPaperDir creates the paper directory and a temp file in it. A
// concurrent DeleteManagedFile may prune the just-created empty shard between
// the two steps, so a failure retries a few times; after the temp file exists the
// directory is non-empty and can no longer be pruned.
func createTempInPaperDir(dirAbs string) (*os.File, error) {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		// The directory vanishing mid-call surfaces as ENOENT, or EINVAL on macOS.
		if err = os.MkdirAll(dirAbs, 0o755); err != nil {
			continue
		}
		var tmp *os.File
		if tmp, err = os.CreateTemp(dirAbs, ".armari-tmp-*"); err == nil {
			return tmp, nil
		}
	}
	return nil, fmt.Errorf("files: create paper directory temp file: %w", err)
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifyAndRemoveSource opens sourcePath, verifies that size, mtime (when
// expectedMTimeNano > 0), and SHA-256 still match the staged bytes immediately
// before removal, and deletes sourcePath only on exact match. Otherwise it leaves
// sourcePath intact and returns deleted=false with a non-empty reason.
func VerifyAndRemoveSource(sourcePath string, expectedSize, expectedMTimeNano int64, expectedSHA256 string) (deleted bool, reason string, err error) {
	f, openErr := os.Open(sourcePath)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) {
			return false, "source file no longer exists", nil
		}
		return false, openErr.Error(), openErr
	}
	st, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return false, statErr.Error(), statErr
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return false, "source path is not a regular file", nil
	}
	if st.Size() != expectedSize || (expectedMTimeNano > 0 && st.ModTime().UnixNano() != expectedMTimeNano) {
		_ = f.Close()
		return false, "source file metadata changed before removal; original kept", nil
	}
	h := sha256.New()
	n, copyErr := io.Copy(h, f)
	closeErr := f.Close()
	if copyErr != nil {
		return false, copyErr.Error(), copyErr
	}
	if closeErr != nil {
		return false, closeErr.Error(), closeErr
	}
	actualSHA := hex.EncodeToString(h.Sum(nil))
	if n != expectedSize || !strings.EqualFold(actualSHA, expectedSHA256) {
		return false, "source file content changed before removal; original kept", nil
	}
	if rmErr := os.Remove(sourcePath); rmErr != nil {
		if errors.Is(rmErr, os.ErrNotExist) {
			return false, "source file disappeared before removal", nil
		}
		return false, rmErr.Error(), rmErr
	}
	return true, "", nil
}

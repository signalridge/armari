package logging

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultMaxSizeBytes  int64 = 20 << 20 // 20 MiB
	defaultMaxFiles            = 5
	logDirPerm                 = 0o700
	logFilePerm                = 0o600
	rotateRetryAttempts        = 3
	rotateRetryBaseDelay       = 10 * time.Millisecond
	sharingCooldown            = 5 * time.Second
)

// RotateOptions configures RotatingWriter.
type RotateOptions struct {
	// Filename is the active log file path.
	Filename string
	// MaxSizeMB sets the rotation threshold in MiB when MaxSizeBytes <= 0 (default 20).
	MaxSizeMB int
	// MaxSizeBytes overrides MaxSizeMB when > 0.
	MaxSizeBytes int64
	// MaxFiles caps the total number of retained log files including Filename (default 5).
	MaxFiles int
}

// RotatingWriter is a pure-Go, thread-safe, size-rotating io.WriteCloser that
// creates parent directories with 0700 permissions and log files with 0600 permissions.
type RotatingWriter struct {
	filename string
	maxBytes int64
	maxFiles int

	// rotateFn and isSharingErr default to rotateFiles and isSharingViolation and can be overridden in tests.
	rotateFn     func(filename string, maxFiles int) error
	isSharingErr func(error) bool

	mu              sync.Mutex
	file            *os.File
	size            int64
	closed          bool
	nextRotateAfter time.Time
}

// NewRotatingWriter constructs a RotatingWriter with opts. The file is opened
// lazily on first Write so unused loggers do not create empty files on disk.
func NewRotatingWriter(opts RotateOptions) (*RotatingWriter, error) {
	filename := strings.TrimSpace(opts.Filename)
	if filename == "" {
		return nil, fmt.Errorf("logging: filename is required")
	}
	maxBytes := opts.MaxSizeBytes
	if maxBytes <= 0 {
		if opts.MaxSizeMB > 0 {
			maxBytes = int64(opts.MaxSizeMB) << 20
		} else {
			maxBytes = defaultMaxSizeBytes
		}
	}
	maxFiles := opts.MaxFiles
	if maxFiles <= 0 {
		maxFiles = defaultMaxFiles
	}
	return &RotatingWriter{
		filename:     filename,
		maxBytes:     maxBytes,
		maxFiles:     maxFiles,
		rotateFn:     rotateFiles,
		isSharingErr: isSharingViolation,
	}, nil
}

// Write writes p to the active log file, rotating atomically if writing p
// would exceed the configured size limit. On Windows sharing violations where
// another handle (e.g. inherited stdout/stderr) prevents renaming, Write
// retries briefly and falls back to continuing writes to the current file so
// logging never wedges.
func (w *RotatingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return 0, os.ErrClosed
	}
	if w.file == nil {
		if err := w.openExistingOrNewLocked(); err != nil {
			return 0, err
		}
	}
	if w.shouldRotateLocked(int64(len(p))) {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *RotatingWriter) shouldRotateLocked(incoming int64) bool {
	if w.size <= 0 || w.size+incoming <= w.maxBytes {
		return false
	}
	if !w.nextRotateAfter.IsZero() && time.Now().Before(w.nextRotateAfter) {
		return false
	}
	return true
}

// Close closes the underlying file if open.
func (w *RotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	w.size = 0
	return err
}

// Rotate forces an immediate log rotation.
func (w *RotatingWriter) Rotate() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return os.ErrClosed
	}
	return w.rotateLocked()
}

// OpenAppendFile opens path for append, creating its parent directory (0700)
// and file (0600) if needed. On Windows it opens with FILE_SHARE_DELETE so
// inherited process handles do not block subsequent log rotation.
func OpenAppendFile(path string) (*os.File, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("logging: filename is required")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, logDirPerm); err != nil {
		return nil, fmt.Errorf("logging: create log dir: %w", err)
	}
	_ = os.Chmod(dir, logDirPerm)
	f, err := openShareDeleteAppend(path, logFilePerm)
	if err != nil {
		return nil, fmt.Errorf("logging: open log file %s: %w", path, err)
	}
	_ = os.Chmod(path, logFilePerm)
	return f, nil
}

// RotateFileIfNeeded rotates filename if it already exists and its size is at
// or above maxSizeMB, keeping at most maxFiles total files. Safe to call before
// passing an *os.File to a subprocess stdout/stderr.
func RotateFileIfNeeded(filename string, maxSizeMB int, maxFiles int) error {
	filename = strings.TrimSpace(filename)
	if filename == "" {
		return nil
	}
	maxBytes := defaultMaxSizeBytes
	if maxSizeMB > 0 {
		maxBytes = int64(maxSizeMB) << 20
	}
	info, err := os.Stat(filename)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Size() < maxBytes {
		return nil
	}
	w, err := NewRotatingWriter(RotateOptions{
		Filename:     filename,
		MaxSizeBytes: maxBytes,
		MaxFiles:     maxFiles,
	})
	if err != nil {
		return err
	}
	defer func() { _ = w.Close() }()
	return w.Rotate()
}

func (w *RotatingWriter) ensureLogDirLocked() error {
	dir := filepath.Dir(w.filename)
	if err := os.MkdirAll(dir, logDirPerm); err != nil {
		return fmt.Errorf("logging: create log dir: %w", err)
	}
	_ = os.Chmod(dir, logDirPerm)
	return nil
}

func (w *RotatingWriter) openExistingOrNewLocked() error {
	if err := w.ensureLogDirLocked(); err != nil {
		return err
	}
	info, err := os.Stat(w.filename)
	if err == nil && info.Size() >= w.maxBytes {
		if rerr := w.tryRotateWithBackoffLocked(); rerr != nil {
			if !w.checkSharingErr(rerr) {
				return rerr
			}
			// Another handle holds the file on Windows: defer next rotation
			// attempt and continue appending so logging never stalls.
			w.armSharingCooldownLocked()
		}
	}
	f, err := openShareDeleteAppend(w.filename, logFilePerm)
	if err != nil {
		return fmt.Errorf("logging: open log file %s: %w", w.filename, err)
	}
	_ = os.Chmod(w.filename, logFilePerm)
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("logging: stat log file %s: %w", w.filename, err)
	}
	w.file = f
	w.size = st.Size()
	return nil
}

func (w *RotatingWriter) rotateLocked() error {
	if w.file != nil {
		if err := w.file.Close(); err != nil {
			return fmt.Errorf("logging: close log before rotate: %w", err)
		}
		w.file = nil
		w.size = 0
	}
	if err := w.ensureLogDirLocked(); err != nil {
		return err
	}
	rotated := true
	if err := w.tryRotateWithBackoffLocked(); err != nil {
		if !w.checkSharingErr(err) {
			return err
		}
		rotated = false
	}
	f, err := openShareDeleteAppend(w.filename, logFilePerm)
	if err != nil {
		return fmt.Errorf("logging: reopen rotated log %s: %w", w.filename, err)
	}
	_ = os.Chmod(w.filename, logFilePerm)
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("logging: stat reopened log %s: %w", w.filename, err)
	}
	w.file = f
	w.size = st.Size()
	if rotated {
		w.nextRotateAfter = time.Time{}
	} else {
		w.armSharingCooldownLocked()
	}
	return nil
}

func (w *RotatingWriter) armSharingCooldownLocked() {
	w.nextRotateAfter = time.Now().Add(sharingCooldown)
}

func (w *RotatingWriter) checkSharingErr(err error) bool {
	if w.isSharingErr != nil {
		return w.isSharingErr(err)
	}
	return isSharingViolation(err)
}

func (w *RotatingWriter) tryRotateWithBackoffLocked() error {
	fn := w.rotateFn
	if fn == nil {
		fn = rotateFiles
	}
	var err error
	delay := rotateRetryBaseDelay
	for attempt := 0; attempt < rotateRetryAttempts; attempt++ {
		err = fn(w.filename, w.maxFiles)
		if err == nil || !w.checkSharingErr(err) {
			return err
		}
		if attempt < rotateRetryAttempts-1 {
			time.Sleep(delay)
			delay *= 2
		}
	}
	return err
}

func rotateFiles(filename string, maxFiles int) error {
	maxBackups := maxFiles - 1
	if maxBackups <= 0 {
		// Rename before removing so an open Windows handle with FILE_SHARE_DELETE
		// does not leave filename in DELETE_PENDING state blocking reopen.
		if _, err := os.Stat(filename); err == nil {
			pruneTmp := filename + ".prune." + strconv.FormatInt(time.Now().UnixNano(), 10)
			if rerr := os.Rename(filename, pruneTmp); rerr != nil {
				return fmt.Errorf("logging: rename log %s for prune: %w", filename, rerr)
			}
			_ = os.Remove(pruneTmp)
		}
		pruneExtraBackups(filename, 0)
		return nil
	}

	for i := maxBackups; i >= 2; i-- {
		src := backupPath(filename, i-1)
		dst := backupPath(filename, i)
		if _, err := os.Stat(src); err == nil {
			if err := os.Rename(src, dst); err != nil {
				return fmt.Errorf("logging: rotate %s -> %s: %w", src, dst, err)
			}
			_ = os.Chmod(dst, logFilePerm)
		}
	}
	if _, err := os.Stat(filename); err == nil {
		dst := backupPath(filename, 1)
		if err := os.Rename(filename, dst); err != nil {
			return fmt.Errorf("logging: rotate %s -> %s: %w", filename, dst, err)
		}
		_ = os.Chmod(dst, logFilePerm)
	}
	pruneExtraBackups(filename, maxBackups)
	return nil
}

func backupPath(filename string, index int) string {
	return filename + "." + strconv.Itoa(index)
}

func pruneExtraBackups(filename string, maxBackups int) {
	matches, err := filepath.Glob(filename + ".*")
	if err != nil {
		return
	}
	prefix := filename + "."
	for _, m := range matches {
		suffix := strings.TrimPrefix(m, prefix)
		if strings.HasPrefix(suffix, "prune.") {
			_ = os.Remove(m)
			continue
		}
		n, err := strconv.Atoi(suffix)
		if err == nil && n > maxBackups {
			_ = os.Remove(m)
		}
	}
}

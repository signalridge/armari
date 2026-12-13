package store

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// PublishFileIdentity identifies an exclusively created destination file
// before copy bytes are written so retry/resume can distinguish its own
// unfinished artifact from any independent file placed at the same path.
type PublishFileIdentity struct {
	VolumeID  uint64 `json:"volume_id"`
	FileID    uint64 `json:"file_id"`
	MtimeUnix int64  `json:"mtime_unix"`
}

// VerifyAndRemoveClaimedPartialInRoot verifies that cleanRel inside dstRoot is
// still the exact unfinished regular file identified by claim (same volume and
// file ID, non-symlink, size within expectedSize, and either matching 0-byte
// creation mtime or byte-for-byte prefix match against srcRoot/srcRel) before
// removing it. When proof is insufficient, the file is preserved untouched and
// removed is false.
func VerifyAndRemoveClaimedPartialInRoot(dstRoot *os.Root, cleanRel string, claim PublishFileIdentity, srcRoot *os.Root, srcRel string, expectedSize int64) (bool, error) {
	if dstRoot == nil || srcRoot == nil || claim.FileID == 0 {
		return false, nil
	}
	nativeDst := filepath.FromSlash(cleanRel)
	lfi, err := dstRoot.Lstat(nativeDst)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !lfi.Mode().IsRegular() {
		return false, nil
	}

	f, err := dstRoot.Open(nativeDst)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		_ = f.Close()
		return false, err
	}
	curID, err := CapturePublishFileIdentity(f)
	if err != nil {
		_ = f.Close()
		return false, err
	}
	if curID.VolumeID != claim.VolumeID || curID.FileID != claim.FileID {
		_ = f.Close()
		return false, nil
	}
	curSize := fi.Size()
	if curSize < 0 || (expectedSize >= 0 && curSize > expectedSize) {
		_ = f.Close()
		return false, nil
	}
	if curSize == 0 {
		if curID.MtimeUnix != claim.MtimeUnix {
			_ = f.Close()
			return false, nil
		}
		_ = f.Close()
		if rmErr := dstRoot.Remove(nativeDst); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return false, rmErr
		}
		return true, nil
	}

	srcF, err := srcRoot.Open(filepath.FromSlash(srcRel))
	if err != nil {
		_ = f.Close()
		return false, err
	}
	matched, cmpErr := fileHasPrefix(srcF, f, curSize)
	_ = srcF.Close()
	_ = f.Close()
	if cmpErr != nil {
		return false, cmpErr
	}
	if !matched {
		return false, nil
	}
	if rmErr := dstRoot.Remove(nativeDst); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return false, rmErr
	}
	return true, nil
}

func fileHasPrefix(src, partial io.Reader, n int64) (bool, error) {
	const bufSize = 32 * 1024
	bufA := make([]byte, bufSize)
	bufB := make([]byte, bufSize)
	remaining := n
	for remaining > 0 {
		chunk := int(remaining)
		if chunk > bufSize {
			chunk = bufSize
		}
		if _, err := io.ReadFull(partial, bufA[:chunk]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return false, nil
			}
			return false, err
		}
		if _, err := io.ReadFull(src, bufB[:chunk]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return false, nil
			}
			return false, err
		}
		if !bytes.Equal(bufA[:chunk], bufB[:chunk]) {
			return false, nil
		}
		remaining -= int64(chunk)
	}
	// Reject if partial unexpectedly has trailing bytes beyond Stat().Size().
	var extra [1]byte
	if k, err := partial.Read(extra[:]); k > 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return false, err
	}
	return true, nil
}

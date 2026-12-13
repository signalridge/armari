package modelstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ModelVerifyReport summarizes verification results for one catalog model.
type ModelVerifyReport struct {
	ModelID          string
	Installed        bool
	Verified         bool
	FastMemoUsed     bool
	VerifiedFiles    int
	ExpectedFiles    int
	TotalBytes       int64
	MissingFiles     []string
	InvalidFiles     []string
	UnexpectedFiles  []string
	RecordMismatches []string
	Error            string
}

// VerifyModelFiles verifies every expected file in cacheDir against spec.
// When fullHash is false and trustworthyFileIdentity holds, matching ctime/inode/size/mtime entries
// in .armari-verified-digests.json satisfy verification without re-hashing unchanged files.
// Always performs full regular-file, non-symlink, single-link, and path-confinement checks.
func VerifyModelFiles(cacheDir string, spec ModelSpec, fullHash bool) (ModelVerifyReport, error) {
	return verifyModelFilesInternal(context.Background(), cacheDir, spec, fullHash, true)
}

// VerifyModelFilesContext is the context-aware variant of VerifyModelFiles that
// stops hashing promptly if ctx is canceled.
func VerifyModelFilesContext(ctx context.Context, cacheDir string, spec ModelSpec, fullHash bool) (ModelVerifyReport, error) {
	return verifyModelFilesInternal(ctx, cacheDir, spec, fullHash, true)
}

func verifyModelFilesInternal(ctx context.Context, cacheDir string, spec ModelSpec, fullHash, saveMemo bool) (ModelVerifyReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ModelVerifyReport{ModelID: spec.CanonicalID, ExpectedFiles: len(spec.ExpectedFiles)}, err
	}
	report := ModelVerifyReport{
		ModelID:       spec.CanonicalID,
		ExpectedFiles: len(spec.ExpectedFiles),
	}

	dirInfo, err := os.Lstat(cacheDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return report, formatVerificationErr("cache directory missing for %s", spec.CanonicalID)
		}
		return report, err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return report, formatVerificationErr("cache path is not a regular directory: %s", cacheDir)
	}

	memo := verifiedDigestMemo{Version: 1, Digests: map[string]verifiedDigestEntry{}}
	if !fullHash {
		memo = loadVerifiedDigestMemo(cacheDir)
	}
	updatedDigests := make(map[string]verifiedDigestEntry, len(spec.ExpectedFiles))
	memoChanged := false

	expectedSet := make(map[string]ModelFileSpec, len(spec.ExpectedFiles))
	var aggregateSize int64
	for _, ef := range spec.ExpectedFiles {
		expectedSet[ef.Path] = ef
		aggregateSize += ef.Size
		if ef.Size <= 0 || ef.Size > MaxModelDownloadFileBytes {
			return report, formatVerificationErr("invalid pinned size %d for %s", ef.Size, ef.Path)
		}
	}
	if aggregateSize > MaxModelDownloadTotalBytes {
		return report, formatVerificationErr("aggregate model size %d exceeds limit %d", aggregateSize, MaxModelDownloadTotalBytes)
	}

	for _, ef := range spec.ExpectedFiles {
		if err := ctx.Err(); err != nil {
			report.Error = err.Error()
			return report, err
		}
		if !IsSafeCacheRelativePath(ef.Path) {
			report.InvalidFiles = append(report.InvalidFiles, ef.Path)
			continue
		}
		if err := verifyPathNoSymlinks(cacheDir, ef.Path); err != nil {
			report.InvalidFiles = append(report.InvalidFiles, fmt.Sprintf("%s (%v)", ef.Path, err))
			continue
		}
		fullPath, err := resolveCacheFilePath(cacheDir, ef.Path)
		if err != nil {
			report.InvalidFiles = append(report.InvalidFiles, ef.Path)
			continue
		}

		f, info, err := openReadNoFollowNonblock(fullPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				report.MissingFiles = append(report.MissingFiles, ef.Path)
			} else {
				report.InvalidFiles = append(report.InvalidFiles, fmt.Sprintf("%s (%v)", ef.Path, err))
			}
			continue
		}

		if info.Size() != ef.Size {
			_ = f.Close()
			report.InvalidFiles = append(report.InvalidFiles, fmt.Sprintf("%s (size %d != expected %d)", ef.Path, info.Size(), ef.Size))
			continue
		}

		if !fullHash {
			if entry, ok := memo.Digests[ef.Path]; ok && entry.matchesInfo(info, ef.SHA256) {
				_ = f.Close()
				updatedDigests[ef.Path] = entry
				report.FastMemoUsed = true
				report.VerifiedFiles++
				report.TotalBytes += info.Size()
				continue
			}
		}

		gotHash, endInfo, hashErr := hashOpenFileContext(ctx, f, info, ef.Size)
		_ = f.Close()
		if hashErr != nil {
			if errors.Is(hashErr, context.Canceled) || errors.Is(hashErr, context.DeadlineExceeded) {
				report.Error = hashErr.Error()
				return report, hashErr
			}
			report.InvalidFiles = append(report.InvalidFiles, fmt.Sprintf("%s (%v)", ef.Path, hashErr))
			continue
		}
		if !strings.EqualFold(gotHash, ef.SHA256) {
			report.InvalidFiles = append(report.InvalidFiles, fmt.Sprintf("%s (sha256 mismatch: got %s want %s)", ef.Path, gotHash, ef.SHA256))
			continue
		}

		if entry, ok := makeVerifiedDigestEntry(endInfo, gotHash); ok {
			updatedDigests[ef.Path] = entry
			memoChanged = true
		}
		report.VerifiedFiles++
		report.TotalBytes += ef.Size
	}

	// Scan for unexpected files or symlinks inside cacheDir.
	unexpected, walkErr := findUnexpectedCacheEntries(cacheDir, expectedSet)
	if walkErr != nil {
		report.InvalidFiles = append(report.InvalidFiles, walkErr.Error())
	} else if len(unexpected) > 0 {
		report.UnexpectedFiles = unexpected
	}

	if len(report.MissingFiles) == 0 && len(report.InvalidFiles) == 0 && len(report.UnexpectedFiles) == 0 {
		report.Verified = true
		if saveMemo && (memoChanged || (!fullHash && len(memo.Digests) != len(updatedDigests))) {
			_ = saveVerifiedDigestMemo(cacheDir, updatedDigests)
		}
		return report, nil
	}

	var reasons []string
	if len(report.MissingFiles) > 0 {
		reasons = append(reasons, fmt.Sprintf("missing: %v", report.MissingFiles))
	}
	if len(report.InvalidFiles) > 0 {
		reasons = append(reasons, fmt.Sprintf("invalid: %v", report.InvalidFiles))
	}
	if len(report.UnexpectedFiles) > 0 {
		reasons = append(reasons, fmt.Sprintf("unexpected: %v", report.UnexpectedFiles))
	}
	report.Error = strings.Join(reasons, "; ")
	return report, formatVerificationErr("%s: %s", spec.CanonicalID, report.Error)
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (cr ctxReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.Read(p)
}

func hashOpenFileContext(ctx context.Context, f *os.File, startInfo os.FileInfo, expectedSize int64) (string, os.FileInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", nil, err
	}
	h := sha256.New()
	buf := make([]byte, 64*1024)
	n, err := io.CopyBuffer(h, ctxReader{ctx: ctx, r: io.LimitReader(f, expectedSize+1)}, buf)
	if err != nil {
		return "", nil, err
	}
	if n != expectedSize {
		return "", nil, fmt.Errorf("read %d bytes, expected %d", n, expectedSize)
	}
	endInfo, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	if !sameFileIdentity(startInfo, endInfo) {
		return "", nil, fmt.Errorf("file changed while hashing")
	}
	return hex.EncodeToString(h.Sum(nil)), endInfo, nil
}

func findUnexpectedCacheEntries(cacheDir string, expected map[string]ModelFileSpec) ([]string, error) {
	var unexpected []string
	var walk func(curDir, relPrefix string) error
	walk = func(curDir, relPrefix string) error {
		entries, err := os.ReadDir(curDir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if relPrefix == "" && name == verifiedDigestsFileName {
				continue
			}
			rel := name
			if relPrefix != "" {
				rel = relPrefix + "/" + name
			}
			full := filepath.Join(curDir, name)
			info, err := os.Lstat(full)
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				unexpected = append(unexpected, rel+" (symlink)")
				continue
			}
			if info.IsDir() {
				if err := walk(full, rel); err != nil {
					return err
				}
				continue
			}
			if !info.Mode().IsRegular() {
				unexpected = append(unexpected, rel+" (non-regular)")
				continue
			}
			if _, ok := expected[rel]; !ok {
				unexpected = append(unexpected, rel)
			}
		}
		return nil
	}
	if err := walk(cacheDir, ""); err != nil {
		return unexpected, err
	}
	return unexpected, nil
}

// hashBytesSHA256 is a small helper used in tests and digests.
func hashBytesSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

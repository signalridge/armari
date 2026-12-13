package modelstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	defaultReadStallTimeout = 45 * time.Second
	maxRetryAttempts        = 3
)

var retryBaseDelay = 500 * time.Millisecond

func downloadModelFiles(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	allowLocalhost bool,
	vaultRoot string,
	spec ModelSpec,
	progressCb func(EnsureProgress),
) (string, error) {
	if !spec.Downloadable || strings.TrimSpace(spec.UpstreamRevision) == "" {
		return "", fmt.Errorf("%w: model %s is not configured for remote download", ErrDownloadUnavailable, spec.CanonicalID)
	}
	if client == nil {
		return "", fmt.Errorf("%w: outbound HTTP client is not available (check privacy settings or use `armari embed import`)", ErrDownloadUnavailable)
	}

	var totalExpected int64
	for _, ef := range spec.ExpectedFiles {
		if ef.Size <= 0 || ef.Size > MaxModelDownloadFileBytes {
			return "", formatVerificationErr("invalid expected file size %d for %s", ef.Size, ef.Path)
		}
		totalExpected += ef.Size
	}
	if totalExpected > MaxModelDownloadTotalBytes {
		return "", formatVerificationErr("model %s aggregate size %d exceeds budget %d", spec.CanonicalID, totalExpected, MaxModelDownloadTotalBytes)
	}

	wrappedClient := NewDownloadHTTPClient(client, allowLocalhost)
	downloadsDir := filepath.Join(vaultRoot, "downloads", SafeModelDir(spec.CanonicalID), spec.ModelRevision)
	if err := os.MkdirAll(downloadsDir, 0o755); err != nil {
		return "", err
	}

	var totalCompletedBefore int64
	downloadedMemos := make(map[string]verifiedDigestEntry, len(spec.ExpectedFiles))
	for i, ef := range spec.ExpectedFiles {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("%w: %w", ErrInterrupted, err)
		}
		fileURL, err := buildHuggingFaceFileURL(baseURL, spec.CanonicalID, spec.UpstreamRevision, ef.Path)
		if err != nil {
			return "", err
		}
		if _, err := ValidateDownloadURL(fileURL, allowLocalhost); err != nil {
			return "", err
		}

		dstPath, err := resolveCacheFilePath(downloadsDir, ef.Path)
		if err != nil {
			return "", err
		}
		if dirRel := filepath.Dir(ef.Path); dirRel != "." && dirRel != "" {
			if _, err := ensureRealDirChain(downloadsDir, strings.ReplaceAll(dirRel, "\\", "/")); err != nil {
				return "", err
			}
		}

		// Reuse already completed verified file in downloads/ if SHA-256 already matches.
		if _, gotHash, info, err := hashRegularFileNoFollow(dstPath, MaxModelDownloadFileBytes); err == nil && strings.EqualFold(gotHash, ef.SHA256) {
			if entry, ok := makeVerifiedDigestEntry(info, gotHash); ok {
				downloadedMemos[ef.Path] = entry
			}
			totalCompletedBefore += ef.Size
			emitDownloadProgress(progressCb, spec, i+1, len(spec.ExpectedFiles), ef.Path, totalCompletedBefore, totalExpected)
			continue
		}

		info, gotHash, err := downloadSingleFileWithResume(
			ctx,
			wrappedClient,
			fileURL,
			dstPath,
			ef,
			func(fileBytesDone int64) {
				emitDownloadProgress(progressCb, spec, i, len(spec.ExpectedFiles), ef.Path, totalCompletedBefore+fileBytesDone, totalExpected)
			},
		)
		if err != nil {
			return "", err
		}
		if entry, ok := makeVerifiedDigestEntry(info, gotHash); ok {
			downloadedMemos[ef.Path] = entry
		}
		totalCompletedBefore += ef.Size
		emitDownloadProgress(progressCb, spec, i+1, len(spec.ExpectedFiles), ef.Path, totalCompletedBefore, totalExpected)
	}

	// Stage into staging/<model>.<pid> via same-FS rename when possible (avoiding extra copies/hashes).
	commitStaging := filepath.Join(vaultRoot, "staging", fmt.Sprintf("%s.%d", SafeModelDir(spec.CanonicalID), os.Getpid()))
	_ = os.RemoveAll(commitStaging)
	if err := os.MkdirAll(commitStaging, 0o755); err != nil {
		return "", err
	}
	for _, ef := range spec.ExpectedFiles {
		srcPath, err := resolveCacheFilePath(downloadsDir, ef.Path)
		if err != nil {
			_ = os.RemoveAll(commitStaging)
			return "", err
		}
		dstPath, err := resolveCacheFilePath(commitStaging, ef.Path)
		if err != nil {
			_ = os.RemoveAll(commitStaging)
			return "", err
		}
		if dirRel := filepath.Dir(ef.Path); dirRel != "." && dirRel != "" {
			if _, err := ensureRealDirChain(commitStaging, strings.ReplaceAll(dirRel, "\\", "/")); err != nil {
				_ = os.RemoveAll(commitStaging)
				return "", err
			}
		}
		if err := os.Rename(srcPath, dstPath); err != nil {
			n, gotHash, cErr := hashAndCopyFileNoFollow(srcPath, dstPath, ef.Size)
			if cErr != nil {
				_ = os.RemoveAll(commitStaging)
				return "", cErr
			}
			if n != ef.Size || !strings.EqualFold(gotHash, ef.SHA256) {
				_ = os.RemoveAll(commitStaging)
				return "", formatVerificationErr("staged file %s checksum mismatch after copy", ef.Path)
			}
		}
	}
	if len(downloadedMemos) == len(spec.ExpectedFiles) {
		_ = saveVerifiedDigestMemo(commitStaging, downloadedMemos)
	}
	return commitStaging, nil
}

func emitDownloadProgress(cb func(EnsureProgress), spec ModelSpec, filesDone, filesTotal int, currentFile string, bytesDone, bytesTotal int64) {
	if cb == nil {
		return
	}
	cb(EnsureProgress{
		ModelID:     spec.CanonicalID,
		Stage:       "downloading",
		CurrentFile: currentFile,
		FilesDone:   filesDone,
		FilesTotal:  filesTotal,
		BytesDone:   bytesDone,
		BytesTotal:  bytesTotal,
	})
}

func downloadSingleFileWithResume(
	ctx context.Context,
	client *http.Client,
	fileURL string,
	dstPath string,
	ef ModelFileSpec,
	onBytes func(int64),
) (os.FileInfo, string, error) {
	partPath := dstPath + ".part"
	var lastErr error
	freshRetried := false
	for attempt := 0; attempt < maxRetryAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, "", fmt.Errorf("%w: %w", ErrInterrupted, err)
		}
		info, gotHash, resumed, err := downloadSingleAttempt(ctx, client, fileURL, dstPath, partPath, ef, onBytes)
		if err == nil {
			return info, gotHash, nil
		}
		// If a pre-existing .part had corrupt prefix bytes, downloadSingleAttempt deleted partPath;
		// permit one clean retry from offset 0 before failing with ErrVerification.
		if errors.Is(err, ErrVerification) && resumed && !freshRetried {
			freshRetried = true
			lastErr = err
			continue
		}
		if errors.Is(err, ErrVerification) || errors.Is(err, ErrDownloadUnavailable) || errors.Is(err, ErrInterrupted) {
			return nil, "", err
		}
		lastErr = err
		if attempt+1 < maxRetryAttempts && retryBaseDelay > 0 {
			select {
			case <-ctx.Done():
				return nil, "", fmt.Errorf("%w: %w", ErrInterrupted, ctx.Err())
			case <-time.After(time.Duration(attempt+1) * retryBaseDelay):
			}
		}
	}
	return nil, "", lastErr
}

func downloadSingleAttempt(
	ctx context.Context,
	client *http.Client,
	fileURL string,
	dstPath string,
	partPath string,
	ef ModelFileSpec,
	onBytes func(int64),
) (os.FileInfo, string, bool, error) {
	var resumeOffset int64
	if info, err := os.Lstat(partPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, "", false, formatVerificationErr("unsafe partial download path: %s", partPath)
		}
		sz := info.Size()
		if sz > ef.Size {
			_ = os.Remove(partPath)
		} else if sz > 0 {
			resumeOffset = sz
		}
	}

	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	defer cancelAttempt()

	var stalled atomic.Bool
	stallTimer := time.AfterFunc(defaultReadStallTimeout, func() {
		stalled.Store(true)
		cancelAttempt()
	})
	defer stallTimer.Stop()

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, fileURL, nil)
	if err != nil {
		return nil, "", resumeOffset > 0, fmt.Errorf("%w: build request: %v", ErrProviderUnavailable, err)
	}
	req.Header.Set("User-Agent", "armari/modelstore")
	if resumeOffset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", resumeOffset))
	}

	resp, err := client.Do(req)
	if err != nil {
		if stalled.Load() {
			return nil, "", resumeOffset > 0, fmt.Errorf("%w: stalled waiting for %s", ErrProviderUnavailable, ef.Path)
		}
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, "", resumeOffset > 0, fmt.Errorf("%w: %w", ErrInterrupted, ctx.Err())
		}
		if errors.Is(err, ErrDownloadUnavailable) || !isNetworkTransportError(err) {
			return nil, "", resumeOffset > 0, fmt.Errorf("%w: request %s: %w", ErrDownloadUnavailable, ef.Path, err)
		}
		return nil, "", resumeOffset > 0, fmt.Errorf("%w: request %s: %w", ErrProviderUnavailable, ef.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && resumeOffset > 0 {
		_ = os.Remove(partPath)
		return nil, "", true, fmt.Errorf("%w: server rejected range at %d for %s", ErrProviderUnavailable, resumeOffset, ef.Path)
	}

	appendMode := false
	switch resp.StatusCode {
	case http.StatusPartialContent:
		if resumeOffset == 0 {
			return nil, "", false, formatVerificationErr("unexpected 206 Partial Content without Range request for %s", ef.Path)
		}
		if err := validateContentRangeHeader(resp.Header.Get("Content-Range"), resumeOffset, ef.Size); err != nil {
			_ = os.Remove(partPath)
			return nil, "", true, err
		}
		appendMode = true
	case http.StatusOK:
		resumeOffset = 0
		if resp.ContentLength >= 0 && resp.ContentLength != ef.Size {
			return nil, "", false, formatVerificationErr("content-length %d mismatches expected %d for %s", resp.ContentLength, ef.Size, ef.Path)
		}
	default:
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, "", resumeOffset > 0, fmt.Errorf("%w: %s returned HTTP %d", ErrDownloadUnavailable, fileURL, resp.StatusCode)
		}
		return nil, "", resumeOffset > 0, fmt.Errorf("%w: %s returned HTTP %d", ErrProviderUnavailable, fileURL, resp.StatusCode)
	}

	var f *os.File
	if appendMode {
		f, err = openWriteAppendNoFollow(partPath)
	} else {
		_ = os.Remove(partPath)
		f, err = openWriteCreateNewNoFollow(partPath, 0o644)
	}
	if err != nil {
		return nil, "", appendMode, err
	}

	maxRemaining := ef.Size - resumeOffset
	written, err := copyWithStallReset(ctx, attemptCtx, &stalled, stallTimer, f, resp.Body, maxRemaining+1, func(n int64) {
		if onBytes != nil {
			onBytes(resumeOffset + n)
		}
	})
	_ = f.Sync()
	_ = f.Close()
	if err != nil {
		return nil, "", appendMode, err
	}
	if resumeOffset+written != ef.Size {
		if resumeOffset+written > ef.Size {
			_ = os.Remove(partPath)
		}
		return nil, "", appendMode, fmt.Errorf("%w: incomplete download for %s (%d/%d bytes)", ErrProviderUnavailable, ef.Path, resumeOffset+written, ef.Size)
	}

	gotSize, gotHash, endInfo, err := hashRegularFileNoFollow(partPath, ef.Size)
	if err != nil {
		_ = os.Remove(partPath)
		return nil, "", appendMode, err
	}
	if gotSize != ef.Size || !strings.EqualFold(gotHash, ef.SHA256) {
		_ = os.Remove(partPath)
		return nil, "", appendMode, formatVerificationErr("downloaded %s sha256 mismatch (got %s want %s)", ef.Path, gotHash, ef.SHA256)
	}
	if err := os.Rename(partPath, dstPath); err != nil {
		return nil, "", appendMode, err
	}
	finalInfo, statErr := os.Lstat(dstPath)
	if statErr != nil {
		finalInfo = endInfo
	}
	return finalInfo, gotHash, appendMode, nil
}

func validateContentRangeHeader(hdr string, expectedStart, expectedTotal int64) error {
	hdr = strings.TrimSpace(hdr)
	if !strings.HasPrefix(hdr, "bytes ") {
		return fmt.Errorf("%w: missing Content-Range on 206 response", ErrProviderUnavailable)
	}
	rest := strings.TrimPrefix(hdr, "bytes ")
	slashParts := strings.SplitN(rest, "/", 2)
	if len(slashParts) != 2 {
		return fmt.Errorf("%w: malformed Content-Range %q", ErrProviderUnavailable, hdr)
	}
	rangeParts := strings.SplitN(slashParts[0], "-", 2)
	if len(rangeParts) != 2 {
		return fmt.Errorf("%w: malformed Content-Range range %q", ErrProviderUnavailable, hdr)
	}
	start, err := strconv.ParseInt(strings.TrimSpace(rangeParts[0]), 10, 64)
	if err != nil || start != expectedStart {
		return fmt.Errorf("%w: Content-Range start mismatch %q (want %d)", ErrProviderUnavailable, hdr, expectedStart)
	}
	if totalStr := strings.TrimSpace(slashParts[1]); totalStr != "*" {
		total, err := strconv.ParseInt(totalStr, 10, 64)
		if err != nil || total != expectedTotal {
			return formatVerificationErr("Content-Range total %q mismatches expected %d", hdr, expectedTotal)
		}
	}
	return nil
}

func copyWithStallReset(
	parentCtx context.Context,
	attemptCtx context.Context,
	stalled *atomic.Bool,
	stallTimer *time.Timer,
	dst io.Writer,
	src io.Reader,
	maxBytes int64,
	onProgress func(int64),
) (int64, error) {
	buf := make([]byte, 64*1024)
	var total int64

	for {
		if err := parentCtx.Err(); err != nil {
			return total, fmt.Errorf("%w: %w", ErrInterrupted, err)
		}
		stallTimer.Reset(defaultReadStallTimeout)
		n, rErr := src.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > maxBytes {
				return total, formatVerificationErr("stream exceeded size budget %d", maxBytes)
			}
			if _, wErr := dst.Write(buf[:n]); wErr != nil {
				return total, wErr
			}
			if onProgress != nil {
				onProgress(total)
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				return total, nil
			}
			if stalled.Load() {
				return total, fmt.Errorf("%w: stalled reading model stream for %s", ErrProviderUnavailable, defaultReadStallTimeout)
			}
			if parentCtx.Err() != nil {
				return total, fmt.Errorf("%w: %w", ErrInterrupted, parentCtx.Err())
			}
			if attemptCtx.Err() != nil {
				return total, fmt.Errorf("%w: stream read interrupted", ErrProviderUnavailable)
			}
			return total, fmt.Errorf("%w: read error: %v", ErrProviderUnavailable, rErr)
		}
	}
}

package cite

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// BibTargetStatus describes the current state of an on-disk auto-.bib file.
type BibTargetStatus struct {
	Exists             bool
	ModifiedExternally bool
	ActualSHA256       string
}

// BibSyncResult reports the outcome of syncing a collection's BibTeX entries to disk.
type BibSyncResult struct {
	Written     bool
	Paused      bool
	PauseReason string
	SHA256      string
	EntryCount  int
}

// HashBibContent returns the lowercase hex SHA-256 digest of data.
func HashBibContent(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// CheckBibTarget inspects targetPath and compares its SHA-256 digest against expectedSHA256.
func CheckBibTarget(targetPath, expectedSHA256 string) (BibTargetStatus, error) {
	cleaned := strings.TrimSpace(targetPath)
	if cleaned == "" {
		return BibTargetStatus{}, errors.New("cite: target path is required")
	}
	info, err := os.Stat(cleaned)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return BibTargetStatus{Exists: false}, nil
		}
		return BibTargetStatus{}, fmt.Errorf("cite: stat %s: %w", cleaned, err)
	}
	if info.IsDir() {
		return BibTargetStatus{}, fmt.Errorf("cite: target path %s is a directory", cleaned)
	}
	data, err := os.ReadFile(cleaned)
	if err != nil {
		return BibTargetStatus{}, fmt.Errorf("cite: read %s: %w", cleaned, err)
	}
	actual := HashBibContent(data)
	expected := strings.TrimSpace(expectedSHA256)
	modified := expected == "" || actual != expected
	return BibTargetStatus{
		Exists:             true,
		ModifiedExternally: modified,
		ActualSHA256:       actual,
	}, nil
}

// WriteBibAtomic writes content to a sibling temp file, fsyncs it, and atomically
// renames it over targetPath (spec.md §6.4).
func WriteBibAtomic(targetPath string, content []byte) (string, error) {
	cleaned := strings.TrimSpace(targetPath)
	if cleaned == "" {
		return "", errors.New("cite: target path is required")
	}
	dir := filepath.Dir(cleaned)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("cite: create parent directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".armari-bib-*.tmp")
	if err != nil {
		return "", fmt.Errorf("cite: create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(content); err != nil {
		return "", fmt.Errorf("cite: write temp bib file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return "", fmt.Errorf("cite: sync temp bib file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("cite: close temp bib file: %w", err)
	}
	if err := os.Rename(tmpPath, cleaned); err != nil {
		return "", fmt.Errorf("cite: rename temp bib file to %s: %w", cleaned, err)
	}
	cleanup = false
	return HashBibContent(content), nil
}

// SyncBibTarget checks targetPath for external modification against lastSHA256,
// pauses without overwriting if modified externally, and otherwise atomically
// writes entries when the serialized BibTeX content changed (M-P-25).
func SyncBibTarget(targetPath, lastSHA256 string, entries []Entry) (BibSyncResult, error) {
	status, err := CheckBibTarget(targetPath, lastSHA256)
	if err != nil {
		return BibSyncResult{}, err
	}
	if status.Exists && status.ModifiedExternally {
		return BibSyncResult{
			Written:     false,
			Paused:      true,
			PauseReason: "external_modification",
			SHA256:      lastSHA256,
			EntryCount:  len(entries),
		}, nil
	}

	raw, err := ExportBibTeX(entries)
	if err != nil {
		return BibSyncResult{}, fmt.Errorf("cite: export bibtex: %w", err)
	}
	nextHash := HashBibContent(raw)
	if status.Exists && nextHash == status.ActualSHA256 {
		return BibSyncResult{
			Written:    false,
			Paused:     false,
			SHA256:     nextHash,
			EntryCount: len(entries),
		}, nil
	}

	writtenHash, err := WriteBibAtomic(targetPath, raw)
	if err != nil {
		return BibSyncResult{}, err
	}
	return BibSyncResult{
		Written:    true,
		Paused:     false,
		SHA256:     writtenHash,
		EntryCount: len(entries),
	}, nil
}

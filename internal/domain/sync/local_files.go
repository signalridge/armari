package sync

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

// SyncableManagedAttachment is one managed attachment row that participates in sync.
type SyncableManagedAttachment struct {
	Path   string
	SHA256 string
	Size   int64
	MTime  int64
	State  string
}

// UnchangedOnDisk reports whether the file at full still has the size and
// modification time recorded with SHA256, so its content need not be hashed
// again. Any doubt returns false.
func (a SyncableManagedAttachment) UnchangedOnDisk(full string) bool {
	if a.State != model.StateOK || len(a.SHA256) != 64 || a.MTime <= 0 {
		return false
	}
	fi, err := os.Stat(full)
	return err == nil && fi.Mode().IsRegular() && fi.Size() == a.Size && fi.ModTime().UnixMilli() == a.MTime
}

// IsSyncMetaPath reports whether rel is a sync metadata file (as opposed to a binary attachment).
func IsSyncMetaPath(rel string) bool {
	return strings.HasSuffix(rel, ".json") ||
		strings.HasSuffix(rel, ".md") ||
		rel == ".gitattributes" ||
		rel == ".gitignore"
}

// ValidateSyncID rejects empty, whitespace-padded, dot, control-character, or
// path-separating sync identifiers (paper IDs, note IDs, shard directories).
func ValidateSyncID(id string) error {
	if id == "" || strings.TrimSpace(id) != id || id == "." || id == ".." {
		return fmt.Errorf("sync: invalid identifier %q", id)
	}
	if strings.ContainsAny(id, "/\\:\x00") {
		return fmt.Errorf("sync: invalid identifier %q", id)
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x20 || id[i] == 0x7f {
			return fmt.Errorf("sync: invalid identifier %q", id)
		}
	}
	return nil
}

// ValidateSyncRelPath validates that rel is a clean, relative, slash-separated
// sync path with no traversal segments, backslashes, or absolute/drive prefixes.
func ValidateSyncRelPath(rel string) (string, error) {
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" || trimmed == "." {
		return "", fmt.Errorf("sync: invalid relative path %q", rel)
	}
	if strings.ContainsAny(trimmed, "\\\x00") {
		return "", fmt.Errorf("sync: invalid relative path %q", rel)
	}
	if filepath.IsAbs(trimmed) || filepath.VolumeName(trimmed) != "" {
		return "", fmt.Errorf("sync: absolute path not allowed %q", rel)
	}
	if len(trimmed) >= 2 && ((trimmed[0] >= 'a' && trimmed[0] <= 'z') || (trimmed[0] >= 'A' && trimmed[0] <= 'Z')) && trimmed[1] == ':' {
		return "", fmt.Errorf("sync: drive-qualified path not allowed %q", rel)
	}
	if !fs.ValidPath(trimmed) {
		return "", fmt.Errorf("sync: invalid relative path %q", rel)
	}
	return trimmed, nil
}

// SafeJoinUnderRoot validates rel as a clean relative sync path and joins it
// under root, guaranteeing the resulting path stays strictly inside root.
func SafeJoinUnderRoot(root, rel string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("sync: root directory is required")
	}
	normRel, err := ValidateSyncRelPath(rel)
	if err != nil {
		return "", err
	}
	cleanRoot := filepath.Clean(root)
	joined := filepath.Join(cleanRoot, filepath.FromSlash(normRel))
	check, err := filepath.Rel(cleanRoot, joined)
	if err != nil || check == "." || check == ".." || strings.HasPrefix(check, ".."+string(filepath.Separator)) || filepath.IsAbs(check) {
		return "", fmt.Errorf("sync: path %q escapes root", rel)
	}
	return joined, nil
}

// QuerySyncableManagedAttachments lists managed attachments eligible for sync, optionally including those of private papers.
func QuerySyncableManagedAttachments(ctx context.Context, q SQLQuerier, includePrivate bool) ([]SyncableManagedAttachment, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT a.path, COALESCE(a.sha256, ''), a.size, a.mtime, a.state
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		WHERE a.link_mode = 'managed'
		  AND (? = 1 OR p.private = 0)
		ORDER BY a.path
	`, BoolToInt(includePrivate))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncableManagedAttachment
	for rows.Next() {
		var a SyncableManagedAttachment
		if err := rows.Scan(&a.Path, &a.SHA256, &a.Size, &a.MTime, &a.State); err != nil {
			return nil, err
		}
		a.Path = filepath.ToSlash(strings.TrimSpace(a.Path))
		a.SHA256 = strings.ToLower(strings.TrimSpace(a.SHA256))
		if a.Path != "" {
			out = append(out, a)
		}
	}
	return out, rows.Err()
}

// BuildLocalSyncedFileSet returns the sorted set of library-relative paths that make up the local side of a sync: exported metadata files plus managed attachment paths, minus private prefixes.
func BuildLocalSyncedFileSet(exported, privatePrefixes []string, metaDir string, managedAtts []SyncableManagedAttachment) ([]string, error) {
	isPrivatePath := func(rel string) bool {
		for _, pref := range privatePrefixes {
			if pref != "" && (rel == pref || strings.HasPrefix(rel, pref+"/")) {
				return true
			}
		}
		return false
	}
	set := make(map[string]struct{}, len(exported)+len(managedAtts))
	// Sync metadata files (.json, .md, .gitattributes, .gitignore) come directly
	// from the full authoritative Export of SQLite.
	for _, p := range exported {
		if !IsSyncMetaPath(p) || isPrivatePath(p) {
			continue
		}
		if _, err := os.Stat(filepath.Join(metaDir, filepath.FromSlash(p))); err == nil {
			set[p] = struct{}{}
		}
	}
	// Managed binary attachment paths come authoritatively from SQLite so
	// state='remote' (OnDemandPDF=true) PDFs are preserved even when absent on
	// local disk, while purged/deleted PDFs are never kept.
	for _, att := range managedAtts {
		if !isPrivatePath(att.Path) {
			set[att.Path] = struct{}{}
		}
	}
	return SortedMapKeys(set), nil
}

// QueryLocalPrivatePaperIDs returns the set of all local paper IDs marked private = 1 (H5).
func QueryLocalPrivatePaperIDs(ctx context.Context, q SQLQuerier) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT id FROM papers WHERE private = 1`)
	if err != nil {
		return nil, fmt.Errorf("query local private paper ids: %w", err)
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id != "" {
			out[id] = true
		}
	}
	return out, rows.Err()
}

// CleanupEmptyPaperDir removes dir and up to two empty parents below <libraryDir>/papers
// using an os.Root handle so symlinks inside libraryDir are never traversed.
func CleanupEmptyPaperDir(libraryDir, dir string) {
	if strings.TrimSpace(libraryDir) == "" || strings.TrimSpace(dir) == "" {
		return
	}
	rel, err := filepath.Rel(filepath.Clean(libraryDir), filepath.Clean(dir))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return
	}
	root, err := os.OpenRoot(libraryDir)
	if err != nil {
		return
	}
	defer root.Close()
	_ = cleanupEmptyPaperDirInRoot(root, filepath.ToSlash(rel))
}

// metaKeyGitImportedRevPrefix prefixes the per-remote meta key holding the last
// git revision imported into SQLite. Each git remote has its own state repo, so
// the imported revision is tracked per remote.
const metaKeyGitImportedRevPrefix = "sync:git_imported_rev:"

// MetaKeyGitImportedRev returns the meta key holding the last git revision of
// remoteID's state repo that was imported into SQLite.
func MetaKeyGitImportedRev(remoteID string) string {
	return metaKeyGitImportedRevPrefix + remoteID
}

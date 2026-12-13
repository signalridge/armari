package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/platform/store"
)

// MaterializationCopy describes one verified staged binary file to atomically
// materialize into libraryDir after the SQLite transaction commits.
// A MaterializationCopy NEVER represents an LFS pointer or placeholder file.
type MaterializationCopy struct {
	TargetRel      string `json:"target_rel"`
	StagedRel      string `json:"staged_rel"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
	// KnownOldSHA256 is the previous DB-known SHA256 at TargetRel (if any).
	// If an existing non-pointer file on disk at TargetRel has a hash matching
	// neither ExpectedSHA256 nor KnownOldSHA256, it is treated as an external
	// edit or unindexed local file and preserved via conflict-rename before
	// TargetRel is updated.
	KnownOldSHA256 string `json:"known_old_sha256,omitempty"`
}

// MaterializationStaleCollision removes an old colliding local file from a path
// that now belongs to an undownloaded OnDemandPDF remote attachment (only after
// any surviving local copy has already been materialized to its conflict path).
type MaterializationStaleCollision struct {
	Rel                 string `json:"rel"`
	RejectIfSHA256      string `json:"reject_if_sha256"`
	ExpectedStaleSHA256 string `json:"expected_stale_sha256,omitempty"`
}

// MaterializationRemoveFile removes a peer-deleted or tombstone-purged managed
// attachment file only if its on-disk SHA256 still matches ExpectedSHA256;
// externally modified files are preserved via conflict-rename instead of deleted.
type MaterializationRemoveFile struct {
	Rel            string `json:"rel"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
}

// MaterializationPlan is the complete, idempotent set of libraryDir mutations
// committed atomically with SQLite Import and replayed after commit and on
// crash recovery.
type MaterializationPlan struct {
	Revision              string                          `json:"revision"`
	Copies                []MaterializationCopy           `json:"copies,omitempty"`
	RemoveStaleCollisions []MaterializationStaleCollision `json:"remove_stale_collisions,omitempty"`
	RemoveFiles           []MaterializationRemoveFile     `json:"remove_files,omitempty"`
	RemovePaperDirs       []string                        `json:"remove_paper_dirs,omitempty"`
}

// IsEmpty reports whether the plan has no file or directory mutations.
func (p MaterializationPlan) IsEmpty() bool {
	return len(p.Copies) == 0 &&
		len(p.RemoveStaleCollisions) == 0 &&
		len(p.RemoveFiles) == 0 &&
		len(p.RemovePaperDirs) == 0
}

// FilterForSkippedPapers removes any file/dir mutations belonging to papers
// that Import skipped due to concurrent in-app edits (optimistic concurrency).
func (p MaterializationPlan) FilterForSkippedPapers(skipped map[string]bool) MaterializationPlan {
	if len(skipped) == 0 {
		return p
	}
	out := MaterializationPlan{Revision: p.Revision}
	for _, cp := range p.Copies {
		if pid := PaperIDFromRelPath(cp.TargetRel); pid != "" && skipped[pid] {
			continue
		}
		out.Copies = append(out.Copies, cp)
	}
	for _, sc := range p.RemoveStaleCollisions {
		if pid := PaperIDFromRelPath(sc.Rel); pid != "" && skipped[pid] {
			continue
		}
		out.RemoveStaleCollisions = append(out.RemoveStaleCollisions, sc)
	}
	for _, rm := range p.RemoveFiles {
		if pid := PaperIDFromRelPath(rm.Rel); pid != "" && skipped[pid] {
			continue
		}
		out.RemoveFiles = append(out.RemoveFiles, rm)
	}
	for _, pid := range p.RemovePaperDirs {
		if skipped[strings.TrimSpace(pid)] {
			continue
		}
		out.RemovePaperDirs = append(out.RemovePaperDirs, pid)
	}
	return out
}

// PaperIDFromRelPath returns the paper ID encoded in a library-relative papers/<shard>/<id>/... path, or "" when rel is not under a paper directory.
func PaperIDFromRelPath(rel string) string {
	parts := strings.Split(filepath.ToSlash(strings.TrimSpace(rel)), "/")
	if len(parts) >= 3 && parts[0] == "papers" {
		return parts[2]
	}
	return ""
}

// SyncDir fsyncs a directory, ignoring errors (best effort durability for renames).
func SyncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// WriteFileAtomicFsync writes data to a temporary file in dst's directory,
// fsyncs it, atomically renames it to dst, and fsyncs the parent directory.
func WriteFileAtomicFsync(dst string, data []byte) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".armari-mat-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	cleanup = false
	SyncDir(dir)
	return nil
}

// CopyFileAtomicFsync copies src to a temporary file in dst's directory,
// fsyncs it, atomically renames it to dst, and fsyncs the parent directory.
func CopyFileAtomicFsync(src, dst string) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(dir, ".armari-mat-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	cleanup = false
	SyncDir(dir)
	return nil
}

// ConflictPathForExternalFile returns the library-relative path an unindexed
// local file at rel is renamed to (sha-suffixed) when a synced file collides with it.
func ConflictPathForExternalFile(rel, shaHex string) string {
	rel = filepath.ToSlash(strings.TrimSpace(rel))
	dir := path.Dir(rel)
	base := path.Base(rel)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	short := strings.ToLower(strings.TrimSpace(shaHex))
	if len(short) > 8 {
		short = short[:8]
	}
	if short == "" {
		short = "local"
	}
	return path.Join(dir, fmt.Sprintf("%s-conflict-%s%s", stem, short, ext))
}

// preserveExternalFileInRoot atomically copies an externally modified or
// unindexed file at rel inside libRoot to a conflict-renamed sibling
// (<stem>-conflict-<sha8><ext>) using exclusive publication. If an identical
// conflict file already exists (e.g., on crash replay), it is reused
// idempotently. Non-ErrNotExist inspection errors fail closed so existing
// unreadable conflict copies are never overwritten.
func preserveExternalFileInRoot(libRoot *os.Root, rel, diskSHA string) (string, error) {
	normRel, err := ValidateSyncRelPath(rel)
	if err != nil {
		return "", err
	}
	wantSHA := strings.ToLower(strings.TrimSpace(diskSHA))
	cand := ConflictPathForExternalFile(normRel, wantSHA)

	for i := 1; i < 10000; i++ {
		tryRel := cand
		if i > 1 {
			dir := path.Dir(cand)
			base := path.Base(cand)
			ext := path.Ext(base)
			stem := strings.TrimSuffix(base, ext)
			tryRel = path.Join(dir, fmt.Sprintf("%s-%d%s", stem, i, ext))
		}
		tryRel, err = ValidateSyncRelPath(tryRel)
		if err != nil {
			return "", err
		}
		tryNative := filepath.FromSlash(tryRel)
		fi, statErr := libRoot.Lstat(tryNative)
		switch {
		case errors.Is(statErr, os.ErrNotExist):
			if err := copyFileExclusiveInRoot(libRoot, normRel, tryRel); err != nil {
				if errors.Is(err, os.ErrExist) {
					continue
				}
				return "", fmt.Errorf("preserve external file %s -> %s: %w", rel, tryRel, err)
			}
			return tryRel, nil
		case statErr != nil:
			return "", fmt.Errorf("inspect conflict destination %s: %w", tryRel, statErr)
		default:
			if !fi.Mode().IsRegular() {
				return "", fmt.Errorf("conflict destination %s is not a regular file", tryRel)
			}
			existingSHA, _, hErr := fileSHA256AndSizeInRoot(libRoot, tryRel)
			if hErr != nil {
				return "", fmt.Errorf("inspect existing conflict file %s: %w", tryRel, hErr)
			}
			if wantSHA != "" && strings.EqualFold(existingSHA, wantSHA) {
				return tryRel, nil
			}
			continue
		}
	}
	return "", fmt.Errorf("could not allocate conflict path for external file %s", rel)
}

// PersistPlanToStageDir writes plan.json into stageDir (fsynced) so crash recovery can replay a staged materialization.
func PersistPlanToStageDir(stageDir string, plan MaterializationPlan) error {
	if stageDir == "" {
		return nil
	}
	data, err := MarshalDeterministicJSON(plan)
	if err != nil {
		return fmt.Errorf("marshal materialization plan: %w", err)
	}
	return WriteFileAtomicFsync(filepath.Join(stageDir, "plan.json"), data)
}

// WriteMaterializationJournalTx upserts (or, for an empty plan, deletes) the sync_materialization_journal row for remoteID inside tx so the plan commits atomically with the SQLite import.
func WriteMaterializationJournalTx(ctx context.Context, tx *sql.Tx, remoteID, stageDir string, plan MaterializationPlan, nowMS int64) error {
	if plan.IsEmpty() {
		_, err := tx.ExecContext(ctx, `DELETE FROM sync_materialization_journal WHERE remote_id = ?`, remoteID)
		return err
	}
	planBytes, err := MarshalDeterministicJSON(plan)
	if err != nil {
		return fmt.Errorf("marshal materialization journal: %w", err)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO sync_materialization_journal (remote_id, revision, stage_dir, plan_json, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(remote_id) DO UPDATE SET
			revision = excluded.revision,
			stage_dir = excluded.stage_dir,
			plan_json = excluded.plan_json,
			created_at = excluded.created_at
	`, remoteID, plan.Revision, stageDir, string(planBytes), nowMS)
	if err != nil {
		return fmt.Errorf("upsert sync_materialization_journal: %w", err)
	}
	return nil
}

// CleanupOrphanStagingDirs removes staging directories under stateDir that no
// committed sync_materialization_journal row references. The caller must hold
// the engine sync lock (the per-remote lock): a staging directory of an
// in-flight sync is unreferenced until its journal row commits, so running this
// concurrently with a sync would delete live staging data.
func CleanupOrphanStagingDirs(ctx context.Context, q SQLQuerier, stateDir string) {
	if stateDir == "" {
		return
	}
	active := make(map[string]bool)
	rows, err := q.QueryContext(ctx, `SELECT stage_dir FROM sync_materialization_journal`)
	if err == nil {
		for rows.Next() {
			var sd string
			if rows.Scan(&sd) == nil && sd != "" {
				active[filepath.Clean(sd)] = true
			}
		}
		_ = rows.Close()
	}
	stageRoot := filepath.Join(stateDir, "staging")
	entries, err := os.ReadDir(stageRoot)
	if err != nil {
		return
	}
	for _, entry := range entries {
		full := filepath.Clean(filepath.Join(stageRoot, entry.Name()))
		if active[full] {
			continue
		}
		_ = os.RemoveAll(full)
	}
}

// ReplayAllMaterializationJournals idempotently replays every pending
// sync_materialization_journal row across all remotes in creation order.
// It takes no remote locks, so it is only for startup (single-threaded) use;
// runtime callers use Host.ReplayJournals or ReplayMaterializationJournal
// under the remote's lock.
func ReplayAllMaterializationJournals(ctx context.Context, db *store.DB, libraryDir string) error {
	remoteIDs, err := pendingJournalRemoteIDs(ctx, db)
	if err != nil {
		return err
	}
	for _, rid := range remoteIDs {
		if err := ReplayMaterializationJournal(ctx, db, rid, libraryDir); err != nil {
			return err
		}
	}
	return nil
}

// pendingJournalRemoteIDs lists remotes with a pending journal row in creation order.
func pendingJournalRemoteIDs(ctx context.Context, db *store.DB) ([]string, error) {
	rows, err := db.Reader().QueryContext(ctx, `
		SELECT remote_id
		FROM sync_materialization_journal
		ORDER BY created_at ASC, remote_id ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list sync_materialization_journal: %w", err)
	}
	defer rows.Close()
	var remoteIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id != "" {
			remoteIDs = append(remoteIDs, id)
		}
	}
	return remoteIDs, rows.Err()
}

// ReplayMaterializationJournal idempotently applies any committed
// sync_materialization_journal entry for remoteID to libraryDir, then clears
// the journal row and deletes its staging directory. The caller must hold the
// engine sync lock (the per-remote lock) so the replay never races a sync or
// another replay of the same remote.
func ReplayMaterializationJournal(ctx context.Context, db *store.DB, remoteID, libraryDir string) error {
	var revision, stageDir, planRaw string
	err := db.Reader().QueryRowContext(ctx, `
		SELECT revision, stage_dir, plan_json
		FROM sync_materialization_journal
		WHERE remote_id = ?
	`, remoteID).Scan(&revision, &stageDir, &planRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read sync_materialization_journal: %w", err)
	}

	var plan MaterializationPlan
	if err := json.Unmarshal([]byte(planRaw), &plan); err != nil {
		return fmt.Errorf("decode sync_materialization_journal for %s: %w", revision, err)
	}

	if strings.TrimSpace(libraryDir) == "" {
		return errors.New("sync: library directory is required for journal replay")
	}
	if err := os.MkdirAll(libraryDir, 0o755); err != nil {
		return fmt.Errorf("create library root %q: %w", libraryDir, err)
	}
	libRoot, err := os.OpenRoot(libraryDir)
	if err != nil {
		return fmt.Errorf("open library root %q: %w", libraryDir, err)
	}
	defer libRoot.Close()

	var stageRoot *os.Root
	var stageRootErr error
	var stageRootOpened bool
	ensureStageRoot := func() (*os.Root, error) {
		if !stageRootOpened {
			stageRootOpened = true
			if strings.TrimSpace(stageDir) == "" {
				stageRootErr = errors.New("sync: materialization stage directory is empty")
			} else {
				stageRoot, stageRootErr = os.OpenRoot(stageDir)
			}
		}
		return stageRoot, stageRootErr
	}
	defer func() {
		if stageRoot != nil {
			_ = stageRoot.Close()
		}
	}()

	copiedTargets := make(map[string]bool, len(plan.Copies))
	copiedPaperDirs := make(map[string]bool, len(plan.Copies))

	// Step 1: Materialize all staged verified files (temp + fsync + rename)
	// strictly within libRoot and stageRoot. Never writes an LFS pointer or
	// placeholder file, and never overwrites an unreadable, non-regular, or
	// externally modified local file without preserving it first.
	for _, cp := range plan.Copies {
		rawTarget := strings.TrimSpace(cp.TargetRel)
		rawStaged := strings.TrimSpace(cp.StagedRel)
		if rawTarget == "" || rawStaged == "" {
			continue
		}
		targetRel, err := ValidateSyncRelPath(rawTarget)
		if err != nil {
			return fmt.Errorf("invalid materialization target %q: %w", cp.TargetRel, err)
		}
		stagedRel, err := ValidateSyncRelPath(rawStaged)
		if err != nil {
			return fmt.Errorf("invalid materialization staged path %q: %w", cp.StagedRel, err)
		}
		copiedTargets[targetRel] = true
		if pid := PaperIDFromRelPath(targetRel); pid != "" {
			copiedPaperDirs[pid] = true
		}

		wantSHA := strings.ToLower(strings.TrimSpace(cp.ExpectedSHA256))
		knownOldSHA := strings.ToLower(strings.TrimSpace(cp.KnownOldSHA256))
		targetNative := filepath.FromSlash(targetRel)
		fi, statErr := libRoot.Lstat(targetNative)
		switch {
		case errors.Is(statErr, os.ErrNotExist):
			// Confirmed absent: safe to materialize.
		case statErr != nil:
			return fmt.Errorf("inspect materialization target %s: %w", targetRel, statErr)
		default:
			if !fi.Mode().IsRegular() {
				return fmt.Errorf("materialization target %s is not a regular file", targetRel)
			}
			isPtr, pErr := fileIsLFSPointerInRoot(libRoot, targetRel)
			if pErr != nil {
				return fmt.Errorf("inspect materialization target %s: %w", targetRel, pErr)
			}
			if !isPtr {
				diskSHA, _, hErr := fileSHA256AndSizeInRoot(libRoot, targetRel)
				if hErr != nil {
					return fmt.Errorf("hash materialization target %s: %w", targetRel, hErr)
				}
				if wantSHA != "" && strings.EqualFold(diskSHA, wantSHA) {
					continue
				}
				// Preserve externally modified or unindexed file at targetRel.
				if knownOldSHA == "" || !strings.EqualFold(diskSHA, knownOldSHA) {
					if _, pErr := preserveExternalFileInRoot(libRoot, targetRel, diskSHA); pErr != nil {
						return pErr
					}
				}
			}
		}

		sRoot, sErr := ensureStageRoot()
		if sErr != nil {
			return fmt.Errorf("open stage root for %s: %w", targetRel, sErr)
		}
		if isPtr, pErr := fileIsLFSPointerInRoot(sRoot, stagedRel); pErr != nil || isPtr {
			return fmt.Errorf("staged file %s is missing or an LFS pointer (err=%v, isPtr=%v)", targetRel, pErr, isPtr)
		}
		if wantSHA != "" {
			gotSHA, _, hErr := fileSHA256AndSizeInRoot(sRoot, stagedRel)
			if hErr != nil {
				return fmt.Errorf("hash staged file %s: %w", targetRel, hErr)
			}
			if !strings.EqualFold(gotSHA, wantSHA) {
				return fmt.Errorf("staged file %s sha256 mismatch: got %s, want %s", targetRel, gotSHA, wantSHA)
			}
		}
		if err := copyFileAtomicFsyncBetweenRoots(sRoot, stagedRel, libRoot, targetRel); err != nil {
			return fmt.Errorf("materialize %s: %w", targetRel, err)
		}
	}

	// Step 2: Remove stale local colliding files occupying paths now owned by
	// undownloaded OnDemandPDF remote attachments. Only delete directly when
	// the on-disk SHA matches ExpectedStaleSHA256 (already saved to its
	// conflict path in Step 1); any other unexpected/unindexed file is
	// preserved via conflict-rename before removing the original path.
	for _, sc := range plan.RemoveStaleCollisions {
		rawRel := strings.TrimSpace(sc.Rel)
		if rawRel == "" {
			continue
		}
		rel, err := ValidateSyncRelPath(rawRel)
		if err != nil {
			return fmt.Errorf("invalid stale collision path %q: %w", sc.Rel, err)
		}
		if copiedTargets[rel] {
			continue
		}
		nativeRel := filepath.FromSlash(rel)
		fi, statErr := libRoot.Lstat(nativeRel)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return fmt.Errorf("inspect stale collision path %s: %w", rel, statErr)
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("stale collision path %s is not a regular file", rel)
		}
		wantSHA := strings.ToLower(strings.TrimSpace(sc.RejectIfSHA256))
		expStaleSHA := strings.ToLower(strings.TrimSpace(sc.ExpectedStaleSHA256))
		diskSHA, _, hErr := fileSHA256AndSizeInRoot(libRoot, rel)
		if hErr != nil {
			return fmt.Errorf("hash stale collision path %s: %w", rel, hErr)
		}
		if wantSHA != "" && strings.EqualFold(diskSHA, wantSHA) {
			continue
		}
		if expStaleSHA == "" || !strings.EqualFold(diskSHA, expStaleSHA) {
			if _, pErr := preserveExternalFileInRoot(libRoot, rel, diskSHA); pErr != nil {
				return pErr
			}
		}
		if err := libRoot.Remove(nativeRel); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove stale collision %s: %w", rel, err)
		}
		syncDirInRoot(libRoot, path.Dir(rel))
	}

	// Step 3: Remove peer-deleted or purged managed attachment files.
	// If a file's on-disk SHA differs from its DB-known ExpectedSHA256 (an
	// external edit), preserve it via conflict-rename rather than deleting.
	for _, rm := range plan.RemoveFiles {
		rawRel := strings.TrimSpace(rm.Rel)
		if rawRel == "" {
			continue
		}
		rel, err := ValidateSyncRelPath(rawRel)
		if err != nil {
			return fmt.Errorf("invalid remove file path %q: %w", rm.Rel, err)
		}
		if copiedTargets[rel] {
			continue
		}
		nativeRel := filepath.FromSlash(rel)
		fi, statErr := libRoot.Lstat(nativeRel)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return fmt.Errorf("inspect remove file path %s: %w", rel, statErr)
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("remove file path %s is not a regular file", rel)
		}
		diskSHA, _, hErr := fileSHA256AndSizeInRoot(libRoot, rel)
		if hErr != nil {
			return fmt.Errorf("hash remove file path %s: %w", rel, hErr)
		}
		expSHA := strings.ToLower(strings.TrimSpace(rm.ExpectedSHA256))
		if expSHA != "" && !strings.EqualFold(diskSHA, expSHA) {
			if _, pErr := preserveExternalFileInRoot(libRoot, rel, diskSHA); pErr != nil {
				return pErr
			}
			if err := libRoot.Remove(nativeRel); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove externally modified file %s: %w", rel, err)
			}
			syncDirInRoot(libRoot, path.Dir(rel))
			continue
		}
		if err := libRoot.Remove(nativeRel); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove file %s: %w", rel, err)
		}
		syncDirInRoot(libRoot, path.Dir(rel))
		_ = cleanupEmptyPaperDirInRoot(libRoot, path.Dir(rel))
	}

	// Step 4: Remove empty purged paper directories. Never os.RemoveAll so
	// unindexed local files or conflict-renamed files inside a paper directory
	// are never destroyed.
	for _, pid := range plan.RemovePaperDirs {
		pid = strings.TrimSpace(pid)
		if pid == "" || copiedPaperDirs[pid] {
			continue
		}
		if err := ValidateSyncID(pid); err != nil {
			return fmt.Errorf("invalid remove paper dir id %q: %w", pid, err)
		}
		if err := cleanupEmptyPaperDirInRoot(libRoot, PaperRelDir(pid)); err != nil {
			return fmt.Errorf("remove empty paper dir %q: %w", pid, err)
		}
	}

	// Step 5: Delete journal row, then clean up staging directory.
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM sync_materialization_journal WHERE remote_id = ?`, remoteID)
		return err
	}); err != nil {
		return fmt.Errorf("clear sync_materialization_journal: %w", err)
	}
	if stageDir != "" {
		_ = os.RemoveAll(stageDir)
	}
	return nil
}

// DedupeRemoveFiles normalizes, de-duplicates (preferring entries with an expected SHA-256), and sorts remove instructions by relative path.
func DedupeRemoveFiles(in []MaterializationRemoveFile) []MaterializationRemoveFile {
	if len(in) == 0 {
		return nil
	}
	byRel := make(map[string]string, len(in))
	for _, rm := range in {
		rel := filepath.ToSlash(strings.TrimSpace(rm.Rel))
		if rel == "" {
			continue
		}
		sha := strings.ToLower(strings.TrimSpace(rm.ExpectedSHA256))
		if prev, ok := byRel[rel]; !ok || (prev == "" && sha != "") {
			byRel[rel] = sha
		}
	}
	rels := make([]string, 0, len(byRel))
	for rel := range byRel {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	out := make([]MaterializationRemoveFile, 0, len(rels))
	for _, rel := range rels {
		out = append(out, MaterializationRemoveFile{Rel: rel, ExpectedSHA256: byRel[rel]})
	}
	return out
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// DedupeSortedStrings trims, drops empty entries, de-duplicates, and sorts in.
func DedupeSortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" {
			seen[s] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

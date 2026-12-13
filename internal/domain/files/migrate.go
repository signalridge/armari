package files

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/pathutil"
	"github.com/signalridge/armari/internal/platform/store"
)

type managedAttachmentCheck struct {
	id     string
	rel    string
	sha256 string
	size   int64
}

func listActiveManagedAttachments(ctx context.Context, db *store.DB) ([]managedAttachmentCheck, error) {
	rows, err := db.Reader().QueryContext(ctx, `
		SELECT id, path, sha256, size
		FROM attachments
		WHERE link_mode = ? AND state NOT IN (?, ?)
		ORDER BY added_at ASC, id ASC
	`, model.LinkManaged, model.StateRemote, model.StateMissing)
	if err != nil {
		return nil, fmt.Errorf("files: list managed attachments: %w", err)
	}
	defer rows.Close()

	var out []managedAttachmentCheck
	for rows.Next() {
		var item managedAttachmentCheck
		if err := rows.Scan(&item.id, &item.rel, &item.sha256, &item.size); err != nil {
			return nil, fmt.Errorf("files: scan managed attachment: %w", err)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// testFilesPublishLinkFn overrides dstRoot.Link in tests to exercise
// hardlink-unsupported and concurrent-publish paths.
var testFilesPublishLinkFn func(root *os.Root, oldname, newname string) error

// testFilesAfterPublishClaimFn injects a simulated crash immediately after
// O_CREATE|O_EXCL creates an empty target file and before bytes are copied.
var testFilesAfterPublishClaimFn func() error

// LibraryMigrationHooks separates the database commit, post-commit effective
// root verification, and post-commit runtime refresh phases of
// MigrateManagedLibraryFilesWithHooks so post-commit failures never roll back
// target library files.
type LibraryMigrationHooks struct {
	// Commit persists the new library directory in the database. Returning an
	// error indicates the database commit did not take effect, so newly created
	// files in newLibDir are rolled back and oldLibDir is left untouched.
	// Returning nil means the database now points to newLibDir; subsequent errors
	// never remove files in newLibDir.
	Commit func() error

	// VerifyEffectiveRoot, when non-nil, is invoked after Commit succeeds and
	// before removing migrated files from oldLibDir. It returns the active
	// library directory resolved by the application; if it fails or differs from
	// newLibDir by store.SameDirectory, oldLibDir files are retained and the error
	// is returned without touching newLibDir.
	VerifyEffectiveRoot func() (string, error)

	// AfterCommit, when non-nil, runs after Commit (and oldLibDir cleanup).
	// Errors returned by AfterCommit are propagated so the caller can retry
	// runtime refresh without rolling back newLibDir files.
	AfterCommit func() error
}

const settingMigratePublishClaim = "files.migrate_publish_claim"

type migratePublishClaim struct {
	TargetDir string                     `json:"target_dir"`
	RelPath   string                     `json:"rel_path"`
	SHA256    string                     `json:"sha256"`
	Size      int64                      `json:"size"`
	File      *store.PublishFileIdentity `json:"file,omitempty"`
}

// VerifyManagedLibraryFiles checks that every non-remote managed attachment in
// db exists inside libDir with matching size and SHA-256. Callers switching
// away from an active root should use SwitchManagedLibraryFiles so pending
// deletions are flushed against the explicit old root in the same lock interval.
func VerifyManagedLibraryFiles(ctx context.Context, db *store.DB, libDir string) error {
	if db == nil {
		return errors.New("files: nil store")
	}
	absLib, err := requireAbsLibDir(libDir)
	if err != nil {
		return err
	}
	purgeLock, err := db.AcquireTrashPurgeLock()
	if err != nil {
		return fmt.Errorf("files: acquire maintenance lock for library verification: %w", err)
	}
	defer func() {
		_ = purgeLock.Close()
	}()

	var pendingCount int
	if err := db.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_file_deletes`).Scan(&pendingCount); err != nil {
		return fmt.Errorf("files: count pending deletes: %w", err)
	}
	if pendingCount > 0 {
		return errors.New("files: cannot verify/switch library directory while pending file deletions exist without specifying oldLibDir; use SwitchManagedLibraryFiles or flush pending deletes on the active root first")
	}

	items, err := listActiveManagedAttachments(ctx, db)
	if err != nil {
		return err
	}
	return verifyManagedFilesInDir(ctx, items, absLib)
}

// SwitchManagedLibraryFiles flushes any pending deletions on oldLibDir, verifies
// that every non-remote managed attachment exists in newLibDir with matching
// size and SHA-256, and executes hooks within a single maintenance lock
// interval.
func SwitchManagedLibraryFiles(ctx context.Context, db *store.DB, oldLibDir, newLibDir string, hooks LibraryMigrationHooks) error {
	if db == nil {
		return errors.New("files: nil store")
	}
	absOld, err := requireAbsLibDir(oldLibDir)
	if err != nil {
		return err
	}
	absNew, err := requireAbsLibDir(newLibDir)
	if err != nil {
		return err
	}

	defer db.LockLibraryRoot()()
	purgeLock, err := db.AcquireTrashPurgeLock()
	if err != nil {
		return fmt.Errorf("files: acquire maintenance lock for library switch: %w", err)
	}
	defer func() {
		_ = purgeLock.Close()
	}()

	items, err := listActiveManagedAttachments(ctx, db)
	if err != nil {
		return err
	}

	sameRoot, known, err := store.SameDirectoryStatus(absOld, absNew)
	if err != nil {
		return fmt.Errorf("files: compare library directories %q and %q: %w", absOld, absNew, err)
	}
	if !known && len(items) == 0 {
		if err := os.MkdirAll(absNew, 0o755); err != nil {
			return fmt.Errorf("files: create target library directory %q: %w", absNew, err)
		}
		sameRoot, err = store.SameDirectory(absOld, absNew)
		if err != nil {
			return fmt.Errorf("files: compare library directories %q and %q: %w", absOld, absNew, err)
		}
	}

	if !sameRoot {
		if err := FlushPendingDeletesLocked(ctx, db, absOld); err != nil {
			return fmt.Errorf("files: flush pending deletes on source library %q: %w", absOld, err)
		}
		if err := enrichMissingChecksumsFromOldRoot(items, absOld); err != nil {
			return err
		}
		if err := verifyManagedFilesInDir(ctx, items, absNew); err != nil {
			return err
		}
	}

	if hooks.Commit != nil {
		if err := hooks.Commit(); err != nil {
			return err
		}
	}
	if hooks.VerifyEffectiveRoot != nil {
		effRoot, vErr := hooks.VerifyEffectiveRoot()
		if vErr != nil {
			return fmt.Errorf("files: verify effective library directory after commit: %w", vErr)
		}
		sameEff, sErr := store.SameDirectory(effRoot, absNew)
		if sErr != nil {
			return fmt.Errorf("files: compare effective library directory %q with %q: %w", effRoot, absNew, sErr)
		}
		if !sameEff {
			return fmt.Errorf("files: effective library directory %q does not match committed target %q", effRoot, absNew)
		}
	}
	if hooks.AfterCommit != nil {
		if aErr := hooks.AfterCommit(); aErr != nil {
			return aErr
		}
	}
	return nil
}

func enrichMissingChecksumsFromOldRoot(items []managedAttachmentCheck, absOld string) error {
	needSourceHash := false
	for _, it := range items {
		if it.sha256 == "" {
			needSourceHash = true
			break
		}
	}
	if !needSourceHash {
		return nil
	}
	evalOld, err := filepath.EvalSymlinks(absOld)
	if err != nil {
		// Source root may already have been moved/removed; verifyManagedFilesInDir
		// will fail before Commit for any item lacking a recorded checksum.
		return nil
	}
	oldRoot, err := os.OpenRoot(evalOld)
	if err != nil {
		return nil
	}
	defer oldRoot.Close()

	for i := range items {
		if items[i].sha256 != "" {
			continue
		}
		cleanRel, err := safeManagedRelPath(items[i].rel)
		if err != nil {
			continue
		}
		srcSHA, srcSize, hErr := hashFileInRoot(oldRoot, cleanRel)
		if hErr != nil {
			// Source file is unavailable in absOld; leave sha256 empty so
			// verifyFileInRoot refuses verification before Commit.
			continue
		}
		if items[i].size >= 0 && srcSize != items[i].size {
			return fmt.Errorf("files: cannot verify %q from source library %q: size mismatch (got %d, want %d)", cleanRel, absOld, srcSize, items[i].size)
		}
		items[i].sha256 = srcSHA
		if items[i].size < 0 {
			items[i].size = srcSize
		}
	}
	return nil
}

func verifyManagedFilesInDir(ctx context.Context, items []managedAttachmentCheck, absLib string) error {
	if len(items) == 0 {
		return os.MkdirAll(absLib, 0o755)
	}

	evalLib, err := filepath.EvalSymlinks(absLib)
	if err != nil {
		return fmt.Errorf("files: target library directory %q is not accessible (%d managed attachment(s) require files): %w", absLib, len(items), err)
	}
	root, err := os.OpenRoot(evalLib)
	if err != nil {
		return fmt.Errorf("files: open target library directory %q: %w", absLib, err)
	}
	defer root.Close()

	missingOrInvalid := 0
	var firstIssue string
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		cleanRel, err := safeManagedRelPath(item.rel)
		if err != nil {
			missingOrInvalid++
			if firstIssue == "" {
				firstIssue = fmt.Sprintf("%s (%v)", item.rel, err)
			}
			continue
		}
		if err := pathutil.VerifyFileInRoot(root, cleanRel, item.sha256, item.size); err != nil {
			missingOrInvalid++
			if firstIssue == "" {
				firstIssue = fmt.Sprintf("%s (%v)", cleanRel, err)
			}
		}
	}
	if missingOrInvalid > 0 {
		return fmt.Errorf(
			"files: cannot switch library directory to %q: %d of %d managed attachment(s) missing or invalid (first: %s); move files first or enable file migration",
			absLib, missingOrInvalid, len(items), firstIssue,
		)
	}
	return nil
}

// MigrateManagedLibraryFiles copies and verifies all non-remote managed
// attachments from oldLibDir to newLibDir, invokes commitFn to persist the new
// library directory in the database, and only then removes the migrated files
// from oldLibDir. commitFn must represent only the database commit: returning
// nil means the database now points to newLibDir and target files will not be
// rolled back. See MigrateManagedLibraryFilesWithHooks for post-commit hooks.
func MigrateManagedLibraryFiles(ctx context.Context, db *store.DB, oldLibDir, newLibDir string, commitFn func() error) error {
	return MigrateManagedLibraryFilesWithHooks(ctx, db, oldLibDir, newLibDir, LibraryMigrationHooks{
		Commit: commitFn,
	})
}

// MigrateManagedLibraryFilesWithHooks migrates managed attachments from
// oldLibDir to newLibDir with explicit pre-commit, commit, effective-root
// verification, and post-commit runtime refresh boundaries.
func MigrateManagedLibraryFilesWithHooks(ctx context.Context, db *store.DB, oldLibDir, newLibDir string, hooks LibraryMigrationHooks) error {
	if db == nil {
		return errors.New("files: nil store")
	}
	absOld, err := requireAbsLibDir(oldLibDir)
	if err != nil {
		return err
	}
	absNew, err := requireAbsLibDir(newLibDir)
	if err != nil {
		return err
	}

	defer db.LockLibraryRoot()()
	purgeLock, err := db.AcquireTrashPurgeLock()
	if err != nil {
		return fmt.Errorf("files: acquire maintenance lock for library migration: %w", err)
	}
	defer func() {
		_ = purgeLock.Close()
	}()

	sameRoot, known, err := store.SameDirectoryStatus(absOld, absNew)
	if err != nil {
		return fmt.Errorf("files: compare library directories %q and %q: %w", absOld, absNew, err)
	}

	items, err := listActiveManagedAttachments(ctx, db)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absNew, 0o755); err != nil {
		return fmt.Errorf("files: create target library directory %q: %w", absNew, err)
	}
	if !known {
		sameRoot, err = store.SameDirectory(absOld, absNew)
		if err != nil {
			return fmt.Errorf("files: compare library directories %q and %q: %w", absOld, absNew, err)
		}
	}

	if !sameRoot {
		// Flush any queued pending_file_deletes against absOld before switching
		// roots so old-root relative paths can never target newLibDir later.
		if err := FlushPendingDeletesLocked(ctx, db, absOld); err != nil {
			return fmt.Errorf("files: flush pending deletes on source library %q: %w", absOld, err)
		}
	}

	runPostCommit := func(skipOldCleanup bool, cleanupFn func()) error {
		if hooks.VerifyEffectiveRoot != nil {
			effRoot, vErr := hooks.VerifyEffectiveRoot()
			if vErr != nil {
				return fmt.Errorf("files: verify effective library directory after commit: %w", vErr)
			}
			sameEff, sErr := store.SameDirectory(effRoot, absNew)
			if sErr != nil {
				return fmt.Errorf("files: compare effective library directory %q with %q: %w", effRoot, absNew, sErr)
			}
			if !sameEff {
				return fmt.Errorf("files: effective library directory %q does not match committed target %q; source files retained", effRoot, absNew)
			}
		}
		if !skipOldCleanup && cleanupFn != nil {
			cleanupFn()
		}
		if hooks.AfterCommit != nil {
			if aErr := hooks.AfterCommit(); aErr != nil {
				return aErr
			}
		}
		return nil
	}

	if sameRoot || len(items) == 0 {
		if hooks.Commit != nil {
			if err := hooks.Commit(); err != nil {
				return err
			}
		}
		if sameRoot {
			return runPostCommit(true, nil)
		}
		// No managed items, but derived/ still has to follow the library root.
		return runPostCommit(false, func() { moveDerivedTree(absOld, absNew) })
	}

	evalOld, err := filepath.EvalSymlinks(absOld)
	if err != nil {
		return fmt.Errorf("files: resolve old library directory %q: %w", absOld, err)
	}
	evalNew, err := filepath.EvalSymlinks(absNew)
	if err != nil {
		return fmt.Errorf("files: resolve new library directory %q: %w", absNew, err)
	}
	sameEvalRoot, err := store.SameDirectory(evalOld, evalNew)
	if err != nil {
		return fmt.Errorf("files: compare resolved library directories %q and %q: %w", evalOld, evalNew, err)
	}
	if sameEvalRoot {
		if hooks.Commit != nil {
			if err := hooks.Commit(); err != nil {
				return err
			}
		}
		return runPostCommit(true, nil)
	}

	oldRoot, err := os.OpenRoot(evalOld)
	if err != nil {
		return fmt.Errorf("files: open old library root %q: %w", evalOld, err)
	}
	defer oldRoot.Close()

	newRoot, err := os.OpenRoot(evalNew)
	if err != nil {
		return fmt.Errorf("files: open new library root %q: %w", evalNew, err)
	}
	defer newRoot.Close()

	// Double-check open directory descriptors with os.SameFile before any copy/delete.
	if oldStat, err1 := oldRoot.Stat("."); err1 == nil {
		if newStat, err2 := newRoot.Stat("."); err2 == nil && os.SameFile(oldStat, newStat) {
			if hooks.Commit != nil {
				if err := hooks.Commit(); err != nil {
					return err
				}
			}
			return runPostCommit(true, nil)
		}
	}

	activeClaim, err := loadMigratePublishClaim(ctx, db)
	if err != nil {
		return err
	}

	var createdInNew []string
	var migratedRels []string
	rollbackNew := func() {
		for i := len(createdInNew) - 1; i >= 0; i-- {
			_ = newRoot.Remove(filepath.FromSlash(createdInNew[i]))
		}
	}

	for _, item := range items {
		if err := ctx.Err(); err != nil {
			rollbackNew()
			return err
		}
		cleanRel, err := safeManagedRelPath(item.rel)
		if err != nil {
			rollbackNew()
			return err
		}
		expectedSHA := item.sha256
		expectedSize := item.size
		if expectedSHA == "" {
			srcSHA, srcSize, hErr := hashFileInRoot(oldRoot, cleanRel)
			if hErr != nil {
				rollbackNew()
				return fmt.Errorf("files: migrate %q: %w", cleanRel, hErr)
			}
			expectedSHA = srcSHA
			expectedSize = srcSize
		}

		reused, err := checkExistingRegularInRoot(newRoot, cleanRel, expectedSHA, expectedSize)
		if err != nil && activeClaim != nil && claimMatchesTarget(activeClaim, evalNew, cleanRel, expectedSHA, expectedSize) {
			if errors.Is(err, store.ErrAttachmentConflict) {
				removed, rmErr := store.VerifyAndRemoveClaimedPartialInRoot(newRoot, cleanRel, *activeClaim.File, oldRoot, cleanRel, expectedSize)
				if rmErr != nil {
					rollbackNew()
					return fmt.Errorf("files: verify interrupted publish artifact %q: %w", cleanRel, rmErr)
				}
				if removed {
					_ = clearMigratePublishClaim(ctx, db)
					activeClaim = nil
					reused, err = checkExistingRegularInRoot(newRoot, cleanRel, expectedSHA, expectedSize)
				}
			}
		}
		if err != nil {
			rollbackNew()
			return fmt.Errorf("files: migrate %q: %w", cleanRel, err)
		}
		if reused {
			if activeClaim != nil && claimMatchesTarget(activeClaim, evalNew, cleanRel, expectedSHA, expectedSize) {
				_ = clearMigratePublishClaim(ctx, db)
				activeClaim = nil
			}
			migratedRels = append(migratedRels, cleanRel)
			continue
		}
		claimFn := func(fileID *store.PublishFileIdentity) error {
			if fileID != nil && fileID.FileID != 0 {
				return saveMigratePublishClaim(ctx, db, migratePublishClaim{
					TargetDir: evalNew,
					RelPath:   cleanRel,
					SHA256:    expectedSHA,
					Size:      expectedSize,
					File:      fileID,
				})
			}
			return clearMigratePublishClaim(ctx, db)
		}
		created, err := copyVerifiedBetweenRootsWithClaim(oldRoot, newRoot, cleanRel, expectedSHA, expectedSize, claimFn)
		if err != nil {
			rollbackNew()
			return fmt.Errorf("files: migrate %q: %w", cleanRel, err)
		}
		if created {
			createdInNew = append(createdInNew, cleanRel)
		}
		migratedRels = append(migratedRels, cleanRel)
	}

	if hooks.Commit != nil {
		if err := hooks.Commit(); err != nil {
			rollbackNew()
			return err
		}
	}

	// Commit succeeded: never call rollbackNew beyond this point.
	return runPostCommit(false, func() {
		for _, rel := range migratedRels {
			if sameParentDirInRoots(oldRoot, newRoot, path.Dir(rel)) {
				continue
			}
			_ = DeleteManagedFile(absOld, rel)
		}
		moveDerivedTree(absOld, absNew)
		// Drop the old root's papers/ and the root itself only when empty;
		// os.Remove refuses non-empty dirs, so user files are never touched. A
		// dir a concurrent import has just created but not yet filled can be
		// removed here; the import is aimed at the old root only if it started
		// before the switch, and then fails and retries against the new root.
		_ = os.Remove(filepath.Join(absOld, "papers"))
		_ = os.Remove(absOld)
	})
}

// moveDerivedTree moves the parse-artifact tree derived/ from the old library
// root to the new one (parsed_docs.artifact_dir is relative to the root), then
// removes the directories it emptied. It is best-effort and post-commit: a file
// that already exists at the destination, or any error, leaves the source in
// place, and only files it has just linked or copied are removed.
func moveDerivedTree(absOld, absNew string) {
	srcBase := filepath.Join(absOld, "derived")
	var dirs []string
	_ = filepath.WalkDir(srcBase, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, rErr := filepath.Rel(srcBase, p)
		if rErr != nil {
			return nil
		}
		dst := filepath.Join(absNew, "derived", rel)
		if d.IsDir() {
			dirs = append(dirs, p)
			_ = os.MkdirAll(dst, 0o755)
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if cErr := copyOrHardlinkFile(p, dst); cErr == nil {
			_ = os.Remove(p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i]) // fails harmlessly when not empty
	}
}

func claimMatchesTarget(c *migratePublishClaim, evalTarget, cleanRel, expectedSHA string, expectedSize int64) bool {
	if c == nil || c.File == nil || c.File.FileID == 0 || c.RelPath != cleanRel || !strings.EqualFold(c.SHA256, expectedSHA) || c.Size != expectedSize {
		return false
	}
	same, err := store.SameDirectory(c.TargetDir, evalTarget)
	return err == nil && same
}

func loadMigratePublishClaim(ctx context.Context, db *store.DB) (*migratePublishClaim, error) {
	var raw string
	err := db.Reader().QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, settingMigratePublishClaim).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("files: read migrate publish claim: %w", err)
	}
	var c migratePublishClaim
	if uErr := json.Unmarshal([]byte(raw), &c); uErr != nil {
		return nil, nil
	}
	return &c, nil
}

func saveMigratePublishClaim(ctx context.Context, db *store.DB, c migratePublishClaim) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			settingMigratePublishClaim, string(raw),
		)
		return err
	})
}

func clearMigratePublishClaim(ctx context.Context, db *store.DB) error {
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, settingMigratePublishClaim)
		return err
	})
}

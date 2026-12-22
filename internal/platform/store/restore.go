package store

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
	"unicode"
)

// Restore validates a backup directory's manifest and file checksums, acquires
// an exclusive lock on newDataDir, copies the database and attachments into
// newDataDir and opts.LibraryDir, and marks unreachable linked attachments as
// missing (spec.md §13.2).
func Restore(ctx context.Context, backupDir, newDataDir string, opts RestoreOptions) error {
	if backupDir == "" {
		return errors.New("store: backupDir is required")
	}
	if newDataDir == "" {
		return errors.New("store: newDataDir is required")
	}
	if opts.LibraryDir == "" {
		return errors.New("store: LibraryDir is required for restore")
	}

	absBackup, err := filepath.Abs(backupDir)
	if err != nil {
		return fmt.Errorf("resolve backupDir: %w", err)
	}
	absDataDir, err := filepath.Abs(newDataDir)
	if err != nil {
		return fmt.Errorf("resolve newDataDir: %w", err)
	}
	absLibDir, err := filepath.Abs(opts.LibraryDir)
	if err != nil {
		return fmt.Errorf("resolve LibraryDir: %w", err)
	}

	needPostMkdirCheck, err := checkRestoreDirectoryIdentity(absDataDir, absLibDir, opts, true)
	if err != nil {
		return err
	}

	backupRoot, err := os.OpenRoot(absBackup)
	if err != nil {
		return fmt.Errorf("open backupDir root: %w", err)
	}
	defer backupRoot.Close()

	manifest, err := loadAndVerifyManifest(ctx, absBackup, backupRoot, opts.Migrations)
	if err != nil {
		return err
	}

	createdDataDirs, err := mkdirAllTracked(absDataDir)
	if err != nil {
		return fmt.Errorf("create newDataDir: %w", err)
	}
	createdLibDirs, err := mkdirAllTracked(absLibDir)
	if err != nil {
		removeEmptyDirsReverse(createdDataDirs)
		return fmt.Errorf("create LibraryDir: %w", err)
	}
	if needPostMkdirCheck {
		if _, err := checkRestoreDirectoryIdentity(absDataDir, absLibDir, opts, false); err != nil {
			removeEmptyDirsReverse(createdLibDirs)
			removeEmptyDirsReverse(createdDataDirs)
			return err
		}
	}

	lock := newProcessLock(absDataDir)
	ok, err := lock.tryExclusive()
	if err != nil {
		return fmt.Errorf("acquire exclusive lock on %s: %w", absDataDir, err)
	}
	if !ok {
		return fmt.Errorf("acquire exclusive lock on %s: %w", absDataDir, ErrLockBusy)
	}
	defer func() {
		_ = lock.unlock()
	}()

	dataRoot, err := os.OpenRoot(absDataDir)
	if err != nil {
		return fmt.Errorf("open newDataDir root: %w", err)
	}
	defer dataRoot.Close()

	libRoot, err := os.OpenRoot(absLibDir)
	if err != nil {
		return fmt.Errorf("open LibraryDir root: %w", err)
	}
	defer libRoot.Close()

	for _, name := range []string{dbFileName, dbFileName + "-journal", dbFileName + "-wal", dbFileName + "-shm"} {
		if _, err := dataRoot.Lstat(name); err == nil {
			return fmt.Errorf("destination %s already exists", filepath.Join(absDataDir, name))
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("check destination database %s: %w", name, err)
		}
	}

	if err := dataRoot.MkdirAll(restoreStagingDirName, 0o755); err != nil {
		return fmt.Errorf("create restore staging dir: %w", err)
	}

	journal, err := loadOrResetRestoreJournal(dataRoot, absLibDir, manifest)
	if err != nil {
		return fmt.Errorf("load restore journal: %w", err)
	}
	defer func() {
		_ = journal.flush()
	}()

	dbRel, err := safeRelPath(manifest.Database.Path)
	if err != nil {
		return fmt.Errorf("invalid manifest database path %q: %w", manifest.Database.Path, err)
	}
	stagedDBRel := path.Join(restoreStagingDirName, dbFileName)
	if err := stageRestoreDatabase(backupRoot, dbRel, dataRoot, stagedDBRel, manifest.Database); err != nil {
		return fmt.Errorf("stage database: %w", err)
	}
	if err := callRestoreHook("after_db_staged"); err != nil {
		return err
	}

	type attachmentUpdate struct {
		id       string
		linkMode string
		path     string
		state    string
	}
	// Reserve all managed attachment paths (including missing/skipped entries
	// whose DB rows retain OriginalPath) and any already-journaled managed paths
	// before allocating new paths for linked-as-managed entries.
	reservedManagedPaths := make(map[string]struct{})
	for _, f := range manifest.Files {
		if f.LinkMode != "managed" {
			continue
		}
		if rel, err := safeRelPath(f.OriginalPath); err == nil {
			reservedManagedPaths[strings.ToLower(rel)] = struct{}{}
		}
	}
	for _, entry := range journal.Entries {
		if entry.LinkMode != "managed" || entry.Path == "" {
			continue
		}
		if rel, err := safeRelPath(entry.Path); err == nil {
			reservedManagedPaths[strings.ToLower(rel)] = struct{}{}
		}
	}

	var updates []attachmentUpdate
	copiedOps := 0

	for _, f := range manifest.Files {
		if err := ctx.Err(); err != nil {
			return err
		}

		switch f.LinkMode {
		case "managed":
			if !f.Copied {
				if isReportedMissing(f) {
					updates = append(updates, attachmentUpdate{id: f.AttachmentID, state: "missing"})
				}
				continue
			}
			relPath, err := safeRelPath(f.OriginalPath)
			if err != nil {
				return fmt.Errorf("invalid managed attachment path %q: %w", f.OriginalPath, err)
			}
			backupRel, err := safeRelPath(f.BackupPath)
			if err != nil {
				return fmt.Errorf("invalid backup attachment path %q: %w", f.BackupPath, err)
			}
			wantSHA, wantSize := restoreWant(f)
			if f.Status == "changed" {
				updates = append(updates, attachmentUpdate{id: f.AttachmentID, state: "changed"})
			}
			entry, hasEntry := journal.Entries[f.AttachmentID]
			needCopy := true
			if hasEntry && entry.Copied && entry.Path == relPath {
				if _, _, reused, checkErr := checkExistingRegularFileInRoot(libRoot, relPath, wantSHA, wantSize); checkErr == nil && reused {
					needCopy = false
				}
			} else if hasEntry && entry.PublishPending && !entry.Copied && entry.Path == relPath {
				done, pErr := resolveInterruptedPublish(journal, f.AttachmentID, entry, "managed", libRoot, relPath, backupRoot, backupRel, wantSHA, wantSize)
				if pErr != nil {
					return pErr
				}
				if done {
					needCopy = false
				}
			}
			if needCopy {
				claimFn := func(fileID *PublishFileIdentity) error {
					return journal.recordEntry(f.AttachmentID, restoreJournalEntry{
						LinkMode:       "managed",
						Path:           relPath,
						State:          "ok",
						Copied:         false,
						PublishPending: fileID != nil,
						PublishFile:    fileID,
					}, true)
				}
				if _, _, err := copyBetweenRootsVerifiedWithClaim(backupRoot, backupRel, libRoot, relPath, wantSHA, wantSize, claimFn); err != nil {
					return fmt.Errorf("restore attachment %s: %w", f.AttachmentID, err)
				}
				if err := journal.recordEntry(f.AttachmentID, restoreJournalEntry{
					LinkMode:       "managed",
					Path:           relPath,
					State:          "ok",
					Copied:         true,
					PublishPending: false,
				}, false); err != nil {
					return fmt.Errorf("persist restore journal: %w", err)
				}
				copiedOps++
				if err := callRestoreHook(fmt.Sprintf("after_attachment:%d", copiedOps)); err != nil {
					return err
				}
			}

		case "linked":
			if isReportedMissing(f) {
				// The backup recorded this file as absent; keep the row and mark it.
				updates = append(updates, attachmentUpdate{id: f.AttachmentID, state: "missing"})
				continue
			}
			if f.Copied {
				backupRel, err := safeRelPath(f.BackupPath)
				if err != nil {
					return fmt.Errorf("invalid backup attachment path %q: %w", f.BackupPath, err)
				}
				wantSHA, wantSize := restoreWant(f)
				entry, hasEntry := journal.Entries[f.AttachmentID]
				var relPath string
				if hasEntry && entry.LinkMode == "managed" && entry.Path != "" {
					relPath, err = safeRelPath(entry.Path)
					if err != nil {
						return fmt.Errorf("invalid journaled managed path %q: %w", entry.Path, err)
					}
				} else {
					relPath, err = allocateManagedPathInRootWithReserved(libRoot, f.PaperID, filepath.Base(f.OriginalPath), reservedManagedPaths)
					if err != nil {
						return fmt.Errorf("allocate managed path for %s: %w", f.AttachmentID, err)
					}
					if err := journal.recordEntry(f.AttachmentID, restoreJournalEntry{
						LinkMode: "managed",
						Path:     relPath,
						State:    "ok",
						Copied:   false,
					}, true); err != nil {
						return fmt.Errorf("persist restore journal allocation: %w", err)
					}
				}

				needCopy := true
				if hasEntry && entry.Copied {
					if _, _, reused, checkErr := checkExistingRegularFileInRoot(libRoot, relPath, wantSHA, wantSize); checkErr == nil && reused {
						needCopy = false
					}
				} else if hasEntry && entry.PublishPending && !entry.Copied && entry.Path == relPath {
					done, pErr := resolveInterruptedPublish(journal, f.AttachmentID, entry, "managed", libRoot, relPath, backupRoot, backupRel, wantSHA, wantSize)
					if pErr != nil {
						return pErr
					}
					if done {
						needCopy = false
					}
				}
				if needCopy {
					claimFn := func(fileID *PublishFileIdentity) error {
						return journal.recordEntry(f.AttachmentID, restoreJournalEntry{
							LinkMode:       "managed",
							Path:           relPath,
							State:          "ok",
							Copied:         false,
							PublishPending: fileID != nil,
							PublishFile:    fileID,
						}, true)
					}
					if _, _, err := copyBetweenRootsVerifiedWithClaim(backupRoot, backupRel, libRoot, relPath, wantSHA, wantSize, claimFn); err != nil {
						return fmt.Errorf("restore linked-as-managed attachment %s: %w", f.AttachmentID, err)
					}
					if err := journal.recordEntry(f.AttachmentID, restoreJournalEntry{
						LinkMode:       "managed",
						Path:           relPath,
						State:          "ok",
						Copied:         true,
						PublishPending: false,
					}, false); err != nil {
						return fmt.Errorf("persist restore journal: %w", err)
					}
					copiedOps++
					if err := callRestoreHook(fmt.Sprintf("after_attachment:%d", copiedOps)); err != nil {
						return err
					}
				}
				linkedState := "ok"
				if f.Status == "changed" {
					linkedState = "changed"
				}
				updates = append(updates, attachmentUpdate{
					id:       f.AttachmentID,
					linkMode: "managed",
					path:     relPath,
					state:    linkedState,
				})
				continue
			}

			if f.Status == "skipped_remote" {
				// Remote attachments stay remote until downloaded on demand.
				continue
			}

			// Linked file was not copied into the backup; verify existence, size, and SHA-256.
			linkedState := verifyLinkedAttachmentOnDisk(f.OriginalPath, f.ExpectedSHA256, f.ExpectedSize)
			updates = append(updates, attachmentUpdate{
				id:    f.AttachmentID,
				state: linkedState,
			})
		}
	}

	if err := journal.flush(); err != nil {
		return fmt.Errorf("flush restore journal: %w", err)
	}

	if err := callRestoreHook("before_metadata_commit"); err != nil {
		return err
	}

	stagedDBInfo, err := dataRoot.Lstat(filepath.FromSlash(stagedDBRel))
	if err != nil {
		return fmt.Errorf("stat staged database: %w", err)
	}
	if !stagedDBInfo.Mode().IsRegular() {
		return fmt.Errorf("staged database %s is not a regular file", stagedDBRel)
	}

	stagedDBPath := filepath.Join(absDataDir, filepath.FromSlash(stagedDBRel))
	plan, err := loadMigrations(opts.Migrations)
	if err != nil {
		return fmt.Errorf("load migrations for restore: %w", err)
	}
	stagedState, err := inspectSchema(ctx, stagedDBPath)
	if err != nil {
		return fmt.Errorf("inspect staged database schema: %w", err)
	}
	action, err := plan.classify(absDataDir, stagedState)
	if err != nil {
		return err
	}
	if action == migrationActionMigrate {
		if err := migrateSchema(ctx, stagedDBPath, plan, stagedState.version, false, dsnModeRestoreStaging); err != nil {
			return fmt.Errorf("migrate restored database from v%d to v%d: %w", stagedState.version, plan.targetVersion(), err)
		}
	}

	stagedDB, err := sql.Open("sqlite", buildDSN(stagedDBPath, dsnModeRestoreStaging))
	if err != nil {
		return fmt.Errorf("open staged database: %w", err)
	}
	stagedDB.SetMaxOpenConns(1)

	tx, err := stagedDB.BeginTx(ctx, nil)
	if err != nil {
		_ = stagedDB.Close()
		return fmt.Errorf("begin restore metadata tx: %w", err)
	}
	if err := clearDerivedTablesTx(ctx, tx); err != nil {
		_ = tx.Rollback()
		_ = stagedDB.Close()
		return fmt.Errorf("clear derived data in restored database: %w", err)
	}
	if action == migrationActionMigrate && stagedState.version < 2 {
		// P1-11: v1 backups clear the embeddings table at backup time, so 0002's
		// empty-embeddings heuristic falsely writes indexing.semantic_enabled='false'.
		// Delete it so restored v1 libraries retain default semantic search enabled.
		if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = 'indexing.semantic_enabled'`); err != nil {
			_ = tx.Rollback()
			_ = stagedDB.Close()
			return fmt.Errorf("reset restored v1 semantic_enabled default: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO settings(key, value) VALUES (?, '1') ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		SettingNeedsRebuild,
	); err != nil {
		_ = tx.Rollback()
		_ = stagedDB.Close()
		return fmt.Errorf("set rebuild marker: %w", err)
	}
	// The sync device ID names one installation. A restored copy must not share it
	// with the library it was backed up from: both would overwrite the same
	// retained set on a WebDAV remote. The next open generates a fresh one.
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key = 'sync_device_id'`); err != nil {
		_ = tx.Rollback()
		_ = stagedDB.Close()
		return fmt.Errorf("reset restored sync device id: %w", err)
	}
	libDirJSON, err := json.Marshal(absLibDir)
	if err != nil {
		_ = tx.Rollback()
		_ = stagedDB.Close()
		return fmt.Errorf("encode restored library_dir: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO settings(key, value) VALUES ('library_dir', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		string(libDirJSON),
	); err != nil {
		_ = tx.Rollback()
		_ = stagedDB.Close()
		return fmt.Errorf("set restored library_dir: %w", err)
	}
	for _, u := range updates {
		if u.linkMode != "" {
			_, err = tx.ExecContext(ctx,
				"UPDATE attachments SET link_mode = ?, path = ?, state = ? WHERE id = ?",
				u.linkMode, u.path, u.state, u.id,
			)
		} else {
			_, err = tx.ExecContext(ctx,
				"UPDATE attachments SET state = ? WHERE id = ?",
				u.state, u.id,
			)
		}
		if err != nil {
			_ = tx.Rollback()
			_ = stagedDB.Close()
			return fmt.Errorf("update attachment %s: %w", u.id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		_ = stagedDB.Close()
		return fmt.Errorf("commit restore metadata tx: %w", err)
	}
	if err := stagedDB.Close(); err != nil {
		return fmt.Errorf("close staged database: %w", err)
	}

	if err := dataRoot.Rename(filepath.FromSlash(stagedDBRel), dbFileName); err != nil {
		return fmt.Errorf("publish restored database: %w", err)
	}
	_ = dataRoot.RemoveAll(restoreStagingDirName)
	return nil
}

func callRestoreHook(stage string) error {
	if restoreStageHook != nil {
		return restoreStageHook(stage)
	}
	return nil
}

func checkRestoreDirectoryIdentity(absDataDir, absLibDir string, opts RestoreOptions, allowUnknown bool) (needRecheck bool, err error) {
	checkPair := func(target, ref string, errSentinel error, label string) error {
		if allowUnknown {
			same, known, sErr := SameDirectoryStatus(target, ref)
			if sErr != nil {
				return fmt.Errorf("compare target %q with %s: %w", target, label, sErr)
			}
			if same {
				return errSentinel
			}
			if !known {
				needRecheck = true
			}
			return nil
		}
		same, sErr := SameDirectory(target, ref)
		if sErr != nil {
			return fmt.Errorf("compare target %q with %s: %w", target, label, sErr)
		}
		if same {
			return errSentinel
		}
		return nil
	}

	if strings.TrimSpace(opts.ActiveDataDir) != "" {
		for _, p := range []string{absDataDir, absLibDir} {
			if err := checkPair(p, opts.ActiveDataDir, ErrSameDataDir, "ActiveDataDir"); err != nil {
				return false, err
			}
		}
	}
	if strings.TrimSpace(opts.ActiveLibraryDir) != "" {
		for _, p := range []string{absLibDir, absDataDir} {
			if err := checkPair(p, opts.ActiveLibraryDir, ErrSameLibraryDir, "ActiveLibraryDir"); err != nil {
				return false, err
			}
		}
	}
	for _, rejectDir := range opts.RejectLibraryDirs {
		if strings.TrimSpace(rejectDir) == "" {
			continue
		}
		for _, p := range []string{absLibDir, absDataDir} {
			if err := checkPair(p, rejectDir, ErrSameLibraryDir, fmt.Sprintf("%q", rejectDir)); err != nil {
				return false, err
			}
		}
	}
	return needRecheck, nil
}

func mkdirAllTracked(target string) ([]string, error) {
	clean := filepath.Clean(target)
	var missing []string
	cur := clean
	for {
		_, err := os.Stat(cur)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		missing = append(missing, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if err := os.MkdirAll(clean, 0o755); err != nil {
		return nil, err
	}
	return missing, nil
}

func removeEmptyDirsReverse(dirs []string) {
	for _, d := range dirs {
		_ = os.Remove(d)
	}
}

// SameDirectory reports whether directory paths a and b resolve to the same
// directory identity using os.SameFile after resolving symlinks. If neither
// directory exists yet and their deepest existing ancestor cannot determine
// case-sensitivity read-only, it returns ErrDirectoryIdentityUnknown instead of
// guessing from GOOS.
func SameDirectory(a, b string) (bool, error) {
	same, known, err := SameDirectoryStatus(a, b)
	if err != nil {
		return false, err
	}
	if !known {
		return false, ErrDirectoryIdentityUnknown
	}
	return same, nil
}

// SameDirectoryStatus reports whether directory paths a and b resolve to the
// same directory identity and whether that determination is known from on-disk
// filesystem evidence. When known is false, neither path exists on disk yet and
// their common existing ancestor had no cased entries to probe case-sensitivity.
func SameDirectoryStatus(a, b string) (same bool, known bool, err error) {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false, false, errors.New("store: directory path cannot be empty")
	}
	absA, err := filepath.Abs(a)
	if err != nil {
		return false, false, fmt.Errorf("store: resolve directory %q: %w", a, err)
	}
	absB, err := filepath.Abs(b)
	if err != nil {
		return false, false, fmt.Errorf("store: resolve directory %q: %w", b, err)
	}

	infoA, errA := os.Stat(absA)
	if errA == nil && !infoA.IsDir() {
		return false, false, fmt.Errorf("store: %q is not a directory", absA)
	}
	if errA != nil && !errors.Is(errA, os.ErrNotExist) {
		return false, false, fmt.Errorf("store: stat directory %q: %w", absA, errA)
	}

	infoB, errB := os.Stat(absB)
	if errB == nil && !infoB.IsDir() {
		return false, false, fmt.Errorf("store: %q is not a directory", absB)
	}
	if errB != nil && !errors.Is(errB, os.ErrNotExist) {
		return false, false, fmt.Errorf("store: stat directory %q: %w", absB, errB)
	}

	if absA == absB {
		return true, true, nil
	}
	if errA == nil && errB == nil {
		return os.SameFile(infoA, infoB), true, nil
	}
	// One exists and the other doesn't: on case-insensitive volumes an alias to an
	// existing directory resolves via os.Stat above, so ErrNotExist means distinct.
	if (errA == nil) != (errB == nil) {
		return false, true, nil
	}

	ancA, remA, err := deepestExistingAncestor(absA)
	if err != nil {
		return false, false, err
	}
	ancB, remB, err := deepestExistingAncestor(absB)
	if err != nil {
		return false, false, err
	}
	ancInfoA, err := os.Stat(ancA)
	if err != nil {
		return false, false, fmt.Errorf("store: stat ancestor %q: %w", ancA, err)
	}
	ancInfoB, err := os.Stat(ancB)
	if err != nil {
		return false, false, fmt.Errorf("store: stat ancestor %q: %w", ancB, err)
	}
	if !ancInfoA.IsDir() || !ancInfoB.IsDir() || !os.SameFile(ancInfoA, ancInfoB) {
		return false, true, nil
	}
	if remA == remB {
		return true, true, nil
	}
	if !strings.EqualFold(remA, remB) {
		return false, true, nil
	}
	known, caseInsensitive, err := detectDirCaseSensitivity(ancA)
	if err != nil {
		return false, false, fmt.Errorf("store: inspect case sensitivity of %q: %w", ancA, err)
	}
	if known {
		return caseInsensitive, true, nil
	}
	// Empty ancestor provides no filesystem evidence: explicitly report unknown.
	return false, false, nil
}

func detectDirCaseSensitivity(dir string) (known bool, caseInsensitive bool, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, false, err
	}
	for _, entry := range entries {
		name := entry.Name()
		flipped, ok := flipFirstCaseLetter(name)
		if !ok {
			continue
		}
		origInfo, origErr := os.Lstat(filepath.Join(dir, name))
		if origErr != nil {
			continue
		}
		flipInfo, flipErr := os.Lstat(filepath.Join(dir, flipped))
		if errors.Is(flipErr, os.ErrNotExist) {
			return true, false, nil
		}
		if flipErr != nil {
			return false, false, flipErr
		}
		return true, os.SameFile(origInfo, flipInfo), nil
	}
	return false, false, nil
}

func flipFirstCaseLetter(s string) (string, bool) {
	for i, r := range s {
		upper := unicode.ToUpper(r)
		lower := unicode.ToLower(r)
		var alt rune
		switch {
		case upper != r:
			alt = upper
		case lower != r:
			alt = lower
		default:
			continue
		}
		return s[:i] + string(alt) + s[i+len(string(r)):], true
	}
	return "", false
}

func deepestExistingAncestor(absPath string) (string, string, error) {
	cur := filepath.Clean(absPath)
	var parts []string
	for {
		info, err := os.Stat(cur)
		if err == nil {
			if !info.IsDir() {
				return "", "", fmt.Errorf("%q exists and is not a directory", cur)
			}
			for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
				parts[i], parts[j] = parts[j], parts[i]
			}
			return cur, filepath.Join(parts...), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", "", err
		}
		parts = append(parts, filepath.Base(cur))
		cur = parent
	}
}

func canonicalDirPath(absDir string) string {
	if eval, err := filepath.EvalSymlinks(absDir); err == nil {
		return filepath.Clean(eval)
	}
	return filepath.Clean(absDir)
}

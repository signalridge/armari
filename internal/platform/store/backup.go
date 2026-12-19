package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	manifestFormatVersion  = 1
	manifestFileName       = "manifest.json"
	restoreStagingDirName  = ".restore-staging"
	restoreJournalFileName = "journal.json"
	restoreJournalLogName  = "journal.jsonl"
	restoreJournalBatch    = 32

	// SettingNeedsRebuild is written to the settings table by Restore so the
	// processing pipeline can idempotently enqueue derived-data rebuild jobs.
	SettingNeedsRebuild = "restore.needs_rebuild"
)

// derivedTables lists the spec §5.3 derived tables cleared from backups and
// rebuilt after restore, ordered to satisfy foreign-key dependencies.
var derivedTables = []string{
	"graph_expansions",
	"graph_edges",
	"graph_nodes",
	"paper_embeddings",
	"embeddings",
	"embedding_models",
	"extractions",
	"paper_body_fts",
	"chunk_fts",
	"paper_fts",
	"paper_docs",
	"chunks",
	"refs",
	"parsed_docs",
	"sched_jobs",
	"sched_embed_dispositions",
	"sched_paper_cancels",
	"river_job",
	"cloud_parse_jobs",
	"pending_file_deletes",
	"sync_materialization_journal",
}

// restoreStageHook is an optional test hook invoked at deterministic points
// during Restore to test interruption and retry behavior.
var restoreStageHook func(stage string) error

// backupStageHook is an optional test hook invoked at deterministic points
// during Backup to test concurrent trash-purge coordination.
var backupStageHook func(stage string) error

// testBackupCopyFn injects an error into the copy step of one file.
var testBackupCopyFn func(dstRel string) error

// testBackupPublishLinkFn overrides dstRoot.Link in tests to exercise
// hardlink-unsupported and concurrent-publish behavior.
var testBackupPublishLinkFn func(root *os.Root, oldname, newname string) error

// testBackupAfterPublishClaimFn injects a simulated crash right after
// O_CREATE|O_EXCL creates an empty target file and before copying bytes.
var testBackupAfterPublishClaimFn func(dstRel string) error

// restoreJournalWriteObserver, when non-nil in tests, receives the exact byte
// count written to disk by each journal write/append call.
var restoreJournalWriteObserver func(n int)

type restoreJournal struct {
	BackupDBSHA256   string                         `json:"backup_db_sha256"`
	BackupCreated    int64                          `json:"backup_created"`
	TargetLibraryDir string                         `json:"target_library_dir,omitempty"`
	Entries          map[string]restoreJournalEntry `json:"entries"`

	dataRoot *os.Root
	logRel   string
	pending  []restoreJournalRecord
}

type restoreJournalEntry struct {
	LinkMode       string               `json:"link_mode"`
	Path           string               `json:"path"`
	State          string               `json:"state"`
	Copied         bool                 `json:"copied"`
	PublishPending bool                 `json:"publish_pending,omitempty"`
	PublishFile    *PublishFileIdentity `json:"publish_file,omitempty"`
}

type restoreJournalRecord struct {
	Type             string               `json:"type"`
	BackupDBSHA256   string               `json:"backup_db_sha256,omitempty"`
	BackupCreated    int64                `json:"backup_created,omitempty"`
	TargetLibraryDir string               `json:"target_library_dir,omitempty"`
	AttachmentID     string               `json:"attachment_id,omitempty"`
	LinkMode         string               `json:"link_mode,omitempty"`
	Path             string               `json:"path,omitempty"`
	State            string               `json:"state,omitempty"`
	Copied           bool                 `json:"copied,omitempty"`
	PublishPending   bool                 `json:"publish_pending,omitempty"`
	PublishFile      *PublishFileIdentity `json:"publish_file,omitempty"`
}

var (
	// ErrAttachmentConflict is returned when restoring an attachment encounters an
	// existing destination file whose content does not match the backup checksum.
	ErrAttachmentConflict = errors.New("store: destination attachment conflict")

	// ErrSameLibraryDir is returned when Restore is asked to target the same
	// physical directory as the currently active attachment library.
	ErrSameLibraryDir = errors.New("store: target library directory is the same as the active library directory")

	// ErrSameDataDir is returned when Restore is asked to target the same
	// physical directory as the currently active data directory.
	ErrSameDataDir = errors.New("store: target data directory is the same as the active data directory")

	// ErrDirectoryIdentityUnknown is returned by SameDirectory when neither path
	// exists on disk yet and their deepest existing ancestor provides no
	// filesystem evidence of case-sensitivity.
	ErrDirectoryIdentityUnknown = errors.New("store: directory identity cannot be determined before directories exist")
)

// BackupOptions configures DB.Backup.
type BackupOptions struct {
	// DestDir is the output directory for the self-contained backup. Required.
	DestDir string

	// LibraryDir is the root directory of the attachment library used to resolve
	// managed attachment paths. Required whenever managed attachments exist.
	LibraryDir string

	// IncludeLinked copies linked attachments into the backup when true; on
	// restore they are converted into managed attachments.
	IncludeLinked bool

	// AppVersion overrides Options.AppVersion in manifest.json when non-empty.
	AppVersion string
}

// RestoreOptions configures Restore.
type RestoreOptions struct {
	// LibraryDir is the target attachment library directory where managed
	// attachments will be restored. Required.
	LibraryDir string

	// ActiveLibraryDir, when non-empty, is compared against LibraryDir by real
	// directory identity (os.SameFile after resolving symlinks); Restore fails
	// with ErrSameLibraryDir if they refer to the same directory.
	ActiveLibraryDir string

	// ActiveDataDir, when non-empty, is compared against newDataDir by real
	// directory identity (os.SameFile after resolving symlinks); Restore fails
	// with ErrSameDataDir if they refer to the same directory.
	ActiveDataDir string

	// RejectLibraryDirs lists additional library directories (such as runtime
	// overrides) that Restore must not target.
	RejectLibraryDirs []string

	// Migrations overrides the embedded migrations FS when non-nil (for tests).
	Migrations fs.FS
}

// Manifest describes a complete backup directory (spec.md §13.2).
type Manifest struct {
	FormatVersion     int                `json:"format_version"`
	ArmariVersion     string             `json:"armari_version"`
	SchemaVersion     int                `json:"schema_version"`
	SchemaFingerprint string             `json:"schema_fingerprint"`
	CreatedAt         int64              `json:"created_at"`
	IncludeLinked     bool               `json:"include_linked"`
	Database          BackupDatabase     `json:"database"`
	Files             []BackupFile       `json:"files"`
	Verification      BackupVerification `json:"verification"`

	own *backupOwnership
}

// BackupDatabase describes the database snapshot inside a backup.
type BackupDatabase struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// BackupFile describes one attachment entry recorded in manifest.json.
type BackupFile struct {
	AttachmentID   string `json:"attachment_id"`
	PaperID        string `json:"paper_id"`
	LinkMode       string `json:"link_mode"`
	OriginalPath   string `json:"original_path"`
	BackupPath     string `json:"backup_path,omitempty"`
	Copied         bool   `json:"copied"`
	ExpectedSHA256 string `json:"expected_sha256"`
	ActualSHA256   string `json:"actual_sha256,omitempty"`
	ExpectedSize   int64  `json:"expected_size"`
	ActualSize     int64  `json:"actual_size,omitempty"`
	Status         string `json:"status"` // ok, recorded_only, missing, changed, mismatch (legacy), skipped_remote, error
	Error          string `json:"error,omitempty"`
}

// BackupVerification summarizes attachment copy & hash verification results.
type BackupVerification struct {
	OK           bool `json:"ok"`
	Total        int  `json:"total"`
	Verified     int  `json:"verified"`
	RecordedOnly int  `json:"recorded_only"`
	Mismatch     int  `json:"mismatch"`
	Missing      int  `json:"missing"`
	// Changed counts files whose on-disk bytes no longer match the recorded
	// hash. The current bytes are copied and reported; it is not a failure.
	Changed     int      `json:"changed,omitempty"`
	Errors      int      `json:"errors"`
	Diagnostics []string `json:"diagnostics,omitempty"`
}

type snapshotAttachment struct {
	id       string
	paperID  string
	linkMode string
	path     string
	sha256   string
	size     int64
	state    string
}

// Backup creates a self-contained backup directory containing a VACUUM INTO
// database snapshot, copied attachments with SHA-256 verification, and
// manifest.json (spec.md §13.2).
//
// A managed or included linked file that is absent on disk is recorded in the
// report (status "missing", counted in Verification.Missing) and does not fail
// the backup; Restore leaves such files absent and marks their rows missing.
// Only a failed open of the source file counts as missing; every error on the
// destination side is a real error. A backup where every managed file is
// missing (nothing copied) fails: the library is most likely unmounted.
//
// A file whose bytes changed on disk is copied as it is now and reported with
// status "changed" (both hashes recorded), also without failing. Copy errors
// and snapshot integrity problems still set Verification.OK to false.
//
// DestDir must not exist yet: Backup creates it with an exclusive mkdir, and
// when it returns an error it removes that folder. Use CleanupFailedBackup for
// a result with Verification.OK false.
func (db *DB) Backup(ctx context.Context, opts BackupOptions) (*Manifest, error) {
	if opts.DestDir == "" {
		return nil, errors.New("store: backup destination directory is required")
	}
	absDest, err := filepath.Abs(opts.DestDir)
	if err != nil {
		return nil, fmt.Errorf("resolve backup destination: %w", err)
	}
	own, err := claimBackupDest(absDest)
	if err != nil {
		return nil, err
	}
	m, err := db.backupInto(ctx, opts, absDest)
	if err != nil {
		own.cleanup()
		return nil, err
	}
	m.own = own
	return m, nil
}

// CleanupFailedBackup removes the output of a backup that returned a manifest
// with Verification.OK false. It removes only what that run created.
func CleanupFailedBackup(m *Manifest) {
	if m != nil && m.own != nil {
		m.own.cleanup()
	}
}

// backupOwnership records that this run created its destination folder with
// an exclusive mkdir, so a failed run may remove it whole.
type backupOwnership struct {
	dir string
}

func (o *backupOwnership) cleanup() {
	if o == nil || o.dir == "" || filepath.Dir(o.dir) == o.dir {
		return
	}
	_ = os.RemoveAll(o.dir)
}

// claimBackupDest creates absDest with an exclusive os.Mkdir. The destination
// must not exist yet: the run then owns the whole folder, never shares it with
// another run, and can remove it on failure. Missing parents are created.
func claimBackupDest(absDest string) (*backupOwnership, error) {
	if err := os.MkdirAll(filepath.Dir(absDest), 0o755); err != nil {
		return nil, fmt.Errorf("create backup destination parent: %w", err)
	}
	if err := os.Mkdir(absDest, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("backup destination %s already exists; choose a folder that does not exist yet", absDest)
		}
		return nil, fmt.Errorf("create backup destination: %w", err)
	}
	return &backupOwnership{dir: absDest}, nil
}

func (db *DB) backupInto(ctx context.Context, opts BackupOptions, absDest string) (*Manifest, error) {

	bakLock, err := db.AcquireBackupLock()
	if err != nil {
		return nil, fmt.Errorf("acquire backup lock: %w", err)
	}
	defer func() {
		_ = bakLock.Close()
	}()

	destRoot, err := os.OpenRoot(absDest)
	if err != nil {
		return nil, fmt.Errorf("open backup destination root: %w", err)
	}
	defer destRoot.Close()

	snapPath := filepath.Join(absDest, dbFileName)
	if err := db.Snapshot(ctx, snapPath); err != nil {
		return nil, fmt.Errorf("snapshot database for backup: %w", err)
	}
	snapInfo, err := destRoot.Lstat(dbFileName)
	if err != nil {
		return nil, fmt.Errorf("stat backup snapshot: %w", err)
	}
	if !snapInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("backup snapshot %s is not a regular file", dbFileName)
	}
	if err := cleanBackupSnapshot(ctx, snapPath); err != nil {
		return nil, fmt.Errorf("clear derived data in backup snapshot: %w", err)
	}

	diagIssues, err := verifySnapshotIntegrity(ctx, snapPath)
	if err != nil {
		return nil, fmt.Errorf("verify backup snapshot integrity: %w", err)
	}

	schemaVer, schemaFP, attachments, err := readSnapshotMetadata(ctx, snapPath)
	if err != nil {
		return nil, fmt.Errorf("read backup snapshot: %w", err)
	}
	if schemaVer == 0 {
		schemaVer = db.schemaVersion
	}
	if schemaFP == "" {
		schemaFP = db.schemaFingerprint
	}
	if err := callBackupHook("after_snapshot"); err != nil {
		return nil, err
	}

	dbSHA, dbSize, err := fileSHA256AndSizeInRoot(destRoot, dbFileName)
	if err != nil {
		return nil, fmt.Errorf("hash backup snapshot: %w", err)
	}

	appVer := opts.AppVersion
	if appVer == "" {
		appVer = db.appVersion
	}

	manifest := &Manifest{
		FormatVersion:     manifestFormatVersion,
		ArmariVersion:     appVer,
		SchemaVersion:     schemaVer,
		SchemaFingerprint: schemaFP,
		CreatedAt:         time.Now().UTC().UnixMilli(),
		IncludeLinked:     opts.IncludeLinked,
		Database: BackupDatabase{
			Path:   dbFileName,
			SHA256: dbSHA,
			Size:   dbSize,
		},
		Files: make([]BackupFile, 0, len(attachments)),
		Verification: BackupVerification{
			OK:          len(diagIssues) == 0,
			Total:       len(attachments),
			Errors:      len(diagIssues),
			Diagnostics: diagIssues,
		},
	}

	var libRoot *os.Root
	defer func() {
		if libRoot != nil {
			_ = libRoot.Close()
		}
	}()
	getLibRoot := func() (*os.Root, error) {
		if libRoot != nil {
			return libRoot, nil
		}
		if opts.LibraryDir == "" {
			return nil, errors.New("store: LibraryDir is required to back up managed attachments")
		}
		absLib, err := filepath.Abs(opts.LibraryDir)
		if err != nil {
			return nil, fmt.Errorf("resolve LibraryDir: %w", err)
		}
		r, err := os.OpenRoot(absLib)
		if err != nil {
			return nil, fmt.Errorf("open LibraryDir root: %w", err)
		}
		libRoot = r
		return libRoot, nil
	}

	var managedExpected, managedCopied, managedOpenMissing int
	for _, att := range attachments {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		bf := BackupFile{
			AttachmentID:   att.id,
			PaperID:        att.paperID,
			LinkMode:       att.linkMode,
			OriginalPath:   att.path,
			ExpectedSHA256: att.sha256,
			ExpectedSize:   att.size,
		}

		switch {
		case att.state == "remote":
			bf.Status = "skipped_remote"
			manifest.Verification.RecordedOnly++

		case att.linkMode == "managed":
			lr, err := getLibRoot()
			if err != nil {
				if opts.LibraryDir == "" {
					return nil, err
				}
				bf.Status = "error"
				bf.Error = err.Error()
				manifest.Verification.Errors++
				manifest.Verification.OK = false
				break
			}
			relPath, err := safeRelPath(att.path)
			if err != nil {
				bf.Status = "error"
				bf.Error = fmt.Sprintf("invalid managed path %q: %v", att.path, err)
				manifest.Verification.Errors++
				manifest.Verification.OK = false
				break
			}
			backupRel := path.Join("files", "managed", relPath)
			bf.BackupPath = backupRel
			copyManagedBackupFile(lr, relPath, destRoot, backupRel, &bf, &manifest.Verification)
			// Rows already marked missing are expected to be absent; only the
			// others say whether the library folder is reachable at all.
			if att.state != "missing" {
				managedExpected++
				if bf.Copied {
					managedCopied++
				} else if bf.Status == "missing" {
					managedOpenMissing++
				}
			}

		case att.linkMode == "linked":
			if !opts.IncludeLinked {
				bf.Status = "recorded_only"
				manifest.Verification.RecordedOnly++
				break
			}
			if err := validatePathComponent(att.id); err != nil {
				bf.Status = "error"
				bf.Error = fmt.Sprintf("invalid attachment id %q: %v", att.id, err)
				manifest.Verification.Errors++
				manifest.Verification.OK = false
				break
			}
			base := sanitizeFileName(filepath.Base(att.path))
			backupRel := path.Join("files", "linked", att.id, base)
			bf.BackupPath = backupRel
			copyLinkedBackupFile(att.path, destRoot, backupRel, &bf, &manifest.Verification)

		default:
			bf.Status = "error"
			bf.Error = fmt.Sprintf("unknown link_mode %q", att.linkMode)
			manifest.Verification.Errors++
			manifest.Verification.OK = false
		}

		manifest.Files = append(manifest.Files, bf)
	}

	if managedExpected > 0 && managedCopied == 0 && managedOpenMissing == managedExpected {
		return nil, fmt.Errorf("store: all %d managed attachment files are missing under %q; is the library folder available?", managedExpected, opts.LibraryDir)
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')
	if err := writeFileAtomicallyInRoot(destRoot, manifestFileName, manifestBytes, 0o644); err != nil {
		return nil, fmt.Errorf("write manifest.json: %w", err)
	}
	return manifest, nil
}

func readSnapshotMetadata(ctx context.Context, snapPath string) (int, string, []snapshotAttachment, error) {
	snapDB, err := sql.Open("sqlite", buildDSN(snapPath, dsnModeReadOnlyImmutable))
	if err != nil {
		return 0, "", nil, err
	}
	defer snapDB.Close()

	var rawVer string
	err = snapDB.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", metaKeySchemaVersion).Scan(&rawVer)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil, fmt.Errorf("read %s: %w", metaKeySchemaVersion, err)
	}
	schemaVer := 0
	if rawVer != "" {
		schemaVer, err = strconv.Atoi(strings.TrimSpace(rawVer))
		if err != nil {
			return 0, "", nil, fmt.Errorf("parse %s %q: %w", metaKeySchemaVersion, rawVer, err)
		}
	}

	var rawFP string
	err = snapDB.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", metaKeySchemaFingerprint).Scan(&rawFP)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil, fmt.Errorf("read %s: %w", metaKeySchemaFingerprint, err)
	}
	schemaFP := strings.TrimSpace(rawFP)

	rows, err := snapDB.QueryContext(ctx, `
		SELECT id, paper_id, link_mode, path, sha256, size, state
		FROM attachments
		ORDER BY id
	`)
	if err != nil {
		return 0, "", nil, fmt.Errorf("query attachments: %w", err)
	}
	defer rows.Close()

	var out []snapshotAttachment
	for rows.Next() {
		var a snapshotAttachment
		if err := rows.Scan(&a.id, &a.paperID, &a.linkMode, &a.path, &a.sha256, &a.size, &a.state); err != nil {
			return 0, "", nil, fmt.Errorf("scan attachment: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return 0, "", nil, err
	}
	return schemaVer, schemaFP, out, nil
}

func copyManagedBackupFile(srcRoot *os.Root, srcRel string, dstRoot *os.Root, dstRel string, bf *BackupFile, summary *BackupVerification) {
	in, err := srcRoot.Open(filepath.FromSlash(srcRel))
	if err != nil {
		recordBackupOpenError(err, bf, summary)
		return
	}
	defer in.Close()

	copyOpenedBackupFile(in, dstRoot, dstRel, bf, summary)
}

func copyLinkedBackupFile(srcPath string, dstRoot *os.Root, dstRel string, bf *BackupFile, summary *BackupVerification) {
	in, err := os.Open(srcPath)
	if err != nil {
		recordBackupOpenError(err, bf, summary)
		return
	}
	defer in.Close()

	copyOpenedBackupFile(in, dstRoot, dstRel, bf, summary)
}

// recordBackupOpenError classifies a failed open of a source file: only a file
// that does not exist is missing; anything else is an error.
func recordBackupOpenError(err error, bf *BackupFile, summary *BackupVerification) {
	if errors.Is(err, os.ErrNotExist) {
		// A file that is gone is reported, not fatal (spec §13.2).
		bf.Status = "missing"
		bf.Error = err.Error()
		summary.Missing++
		return
	}
	bf.Status = "error"
	bf.Error = err.Error()
	summary.Errors++
	summary.OK = false
}

func copyOpenedBackupFile(in io.Reader, dstRoot *os.Root, dstRel string, bf *BackupFile, summary *BackupVerification) {
	var sha string
	var size int64
	err := error(nil)
	if testBackupCopyFn != nil {
		err = testBackupCopyFn(dstRel)
	}
	if err == nil {
		sha, size, err = copyReaderToRootWithSHA256(in, dstRoot, dstRel)
	}
	if err != nil {
		// Reading the source or writing the destination failed: never missing.
		bf.Status = "error"
		bf.Error = err.Error()
		summary.Errors++
		summary.OK = false
		return
	}

	bf.ActualSHA256 = sha
	bf.ActualSize = size
	if !strings.EqualFold(sha, bf.ExpectedSHA256) || (bf.ExpectedSize >= 0 && size != bf.ExpectedSize) {
		// The file changed on disk since it was indexed (spec §13.2: files
		// that fail the check are recorded in the report). The current bytes
		// are kept in the backup, hashed in ActualSHA256/ActualSize.
		bf.Copied = true
		bf.Status = "changed"
		bf.Error = fmt.Sprintf(
			"content changed: got sha256=%s size=%d, expected sha256=%s size=%d",
			sha, size, bf.ExpectedSHA256, bf.ExpectedSize,
		)
		summary.Changed++
		return
	}

	bf.Copied = true
	bf.Status = "ok"
	summary.Verified++
}

func cleanBackupSnapshot(ctx context.Context, snapPath string) error {
	snapDB, err := sql.Open("sqlite", buildDSN(snapPath, dsnModeRestoreStaging))
	if err != nil {
		return err
	}
	defer snapDB.Close()
	snapDB.SetMaxOpenConns(1)

	tx, err := snapDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := clearDerivedTablesTx(ctx, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if _, err := snapDB.ExecContext(ctx, "VACUUM"); err != nil {
		return err
	}
	return snapDB.Close()
}

func clearDerivedTablesTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		return err
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	// Remotes with a pending materialization journal belong to the machine that
	// wrote the backup: forget their sync cursor so the restored library
	// re-fetches instead of treating the unmaterialized files as already synced.
	if existing["sync_materialization_journal"] && existing["remotes"] {
		var pending int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sync_materialization_journal").Scan(&pending); err != nil {
			return fmt.Errorf("count sync journals: %w", err)
		}
		if pending > 0 {
			if _, err := tx.ExecContext(ctx, "UPDATE remotes SET last_sync_rev = NULL WHERE id IN (SELECT remote_id FROM sync_materialization_journal)"); err != nil {
				return fmt.Errorf("reset sync cursor: %w", err)
			}
			if existing["sync_webdav_state"] {
				if _, err := tx.ExecContext(ctx, "DELETE FROM sync_webdav_state WHERE remote_id IN (SELECT remote_id FROM sync_materialization_journal)"); err != nil {
					return fmt.Errorf("reset webdav sync state: %w", err)
				}
			}
			// Per-remote git import markers (plus the legacy global key).
			if _, err := tx.ExecContext(ctx, "DELETE FROM meta WHERE key = 'sync:git_imported_rev' OR key IN (SELECT 'sync:git_imported_rev:' || remote_id FROM sync_materialization_journal)"); err != nil {
				return fmt.Errorf("reset git import marker: %w", err)
			}
		}
	}
	for _, tbl := range derivedTables {
		if !existing[tbl] {
			continue
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
			return fmt.Errorf("clear %s: %w", tbl, err)
		}
	}
	if existing["settings"] {
		// Clear desktop scheduler watermarks and transient migration publish claims
		// so restored databases trigger due startup maintenance immediately.
		if _, err := tx.ExecContext(ctx, "DELETE FROM settings WHERE key LIKE 'scheduler.state.%' OR key = 'files.migrate_publish_claim'"); err != nil {
			return fmt.Errorf("clear scheduler state: %w", err)
		}
	}
	return nil
}

func callBackupHook(stage string) error {
	if backupStageHook != nil {
		return backupStageHook(stage)
	}
	return nil
}

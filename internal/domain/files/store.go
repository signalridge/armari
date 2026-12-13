package files

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/store"
)

// Attachment roles (attachments.role).
const (
	RoleMain       = "main"
	RoleSupplement = "supplement"
	RoleOther      = "other"
)

var (
	// ErrNotFound indicates the requested attachment row does not exist.
	ErrNotFound = errors.New("files: attachment not found")
	// ErrNotManaged indicates an operation requires a managed attachment.
	ErrNotManaged = errors.New("files: attachment is not managed")
	// ErrOutsideLibrary indicates a path escapes or sits outside the library directory.
	ErrOutsideLibrary = errors.New("files: path is outside library directory")
	// ErrInvalidAttachment indicates invalid attachment fields (role, link_mode, or path).
	ErrInvalidAttachment = errors.New("files: invalid attachment")
)

// ImportOptions configures importing a file into the library as an attachment.
type ImportOptions struct {
	ID         string   // optional; UUIDv7 generated when empty
	PaperID    string   // required
	Role       string   // main (default), supplement, other
	LinkMode   string   // managed (default) or linked
	SourcePath string   // required local path
	Meta       NameMeta // used for managed naming
	Template   string   // optional; defaults to DefaultTemplate
	AddedAt    int64    // optional; Unix ms, defaults to now
}

// CheckResult reports the outcome of checking one attachment against disk.
type CheckResult struct {
	AttachmentID string
	PaperID      string
	OldState     string
	NewState     string
	Rehashed     bool
	Error        error
}

// Import inspects src, copies it into the library (when managed) or records its
// absolute path (when linked), and inserts the attachment row in a transaction.
// When role is "main", the file header must start with %PDF- (spec.md §6.1).
func Import(ctx context.Context, db *store.DB, libDir string, opts ImportOptions) (*model.Attachment, error) {
	if db == nil {
		return nil, errors.New("files: nil store")
	}
	att, copiedRel, err := PrepareAttachment(libDir, opts)
	if err != nil {
		return nil, err
	}

	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		return InsertAttachmentTx(ctx, tx, *att)
	})
	if err != nil {
		if copiedRel != "" {
			_ = DeleteManagedFile(libDir, copiedRel)
		}
		return nil, err
	}
	return att, nil
}

// PrepareAttachment prepares a managed or linked model.Attachment on disk without
// writing to SQLite. Callers inside a larger transaction (such as importer) can
// check duplicates and call InsertAttachmentTx, removing copiedRel if rolled back.
func PrepareAttachment(libDir string, opts ImportOptions) (att *model.Attachment, copiedRel string, err error) {
	att, _, copiedRel, err = PrepareAttachmentWithInfo(libDir, opts)
	return att, copiedRel, err
}

// PrepareAttachmentWithInfo prepares a managed (fsynced then atomically renamed
// into a unique managed path) or linked attachment on disk and returns both the
// Attachment model and source FileInfo (size, mtime ns, sha256) without writing
// to SQLite yet. Callers must call DeleteManagedFile(libDir, copiedRel) if their
// SQLite transaction rolls back or short-circuits on a duplicate.
func PrepareAttachmentWithInfo(libDir string, opts ImportOptions) (att *model.Attachment, info FileInfo, copiedRel string, err error) {
	staged, err := prepareAttachment(libDir, opts, nil, false)
	if err != nil {
		return nil, FileInfo{}, "", err
	}
	return staged.Att, staged.Info, staged.copiedRel, nil
}

// StagedAttachment is a prepared attachment whose managed file (if any) is
// durable and hash-verified under a pending name but not yet published. The
// caller commits the attachment row, then calls Publish; on any failure before
// the commit it calls Discard. This is the order spec.md section 6.1 requires
// for move imports: stage, read back, commit, publish, then delete the source.
type StagedAttachment struct {
	Att  *model.Attachment
	Info FileInfo

	copiedRel string
	staged    *stagedCopy
}

// Publish atomically renames the staged file to its final managed path. It is a
// no-op for linked attachments and after the first success.
func (s *StagedAttachment) Publish() error {
	if s == nil || s.staged == nil {
		return nil
	}
	if err := s.staged.publish(); err != nil {
		return err
	}
	s.staged = nil
	return nil
}

// Discard removes the unpublished staged file and prunes empty directories. It
// is a no-op for linked attachments and after Publish.
func (s *StagedAttachment) Discard(libDir string) {
	if s == nil || s.staged == nil {
		return
	}
	// Remove via DeleteManagedFile first so empty paper/shard dirs are pruned.
	_ = DeleteManagedFile(libDir, s.copiedRel+PendingSuffix)
	s.staged.discard()
	s.staged = nil
}

// StageAttachment prepares an attachment like PrepareAttachmentWithInfo but
// leaves a managed file under its pending name until Publish is called.
// hooks is optional and only set by tests.
func StageAttachment(libDir string, opts ImportOptions, hooks *StageHooks) (*StagedAttachment, error) {
	return prepareAttachment(libDir, opts, hooks, true)
}

func prepareAttachment(libDir string, opts ImportOptions, hooks *StageHooks, deferPublish bool) (*StagedAttachment, error) {
	att, info, copiedRel, staged, err := prepareAttachmentParts(libDir, opts, hooks)
	if err != nil {
		return nil, err
	}
	if staged != nil && !deferPublish {
		if err := staged.publish(); err != nil {
			staged.discard()
			return nil, err
		}
		staged = nil
	}
	return &StagedAttachment{Att: att, Info: info, copiedRel: copiedRel, staged: staged}, nil
}

func prepareAttachmentParts(libDir string, opts ImportOptions, hooks *StageHooks) (att *model.Attachment, info FileInfo, copiedRel string, staged *stagedCopy, err error) {
	if opts.PaperID == "" {
		return nil, FileInfo{}, "", nil, ErrInvalidPaperID
	}
	if err := ValidatePaperID(opts.PaperID); err != nil {
		return nil, FileInfo{}, "", nil, err
	}
	if strings.TrimSpace(opts.SourcePath) == "" {
		return nil, FileInfo{}, "", nil, fmt.Errorf("%w: source path is required", ErrInvalidAttachment)
	}

	role := opts.Role
	if role == "" {
		role = RoleMain
	}
	if !validRole(role) {
		return nil, FileInfo{}, "", nil, fmt.Errorf("%w: unknown role %q", ErrInvalidAttachment, role)
	}

	linkMode := opts.LinkMode
	if linkMode == "" {
		linkMode = model.LinkManaged
	}
	if linkMode != model.LinkManaged && linkMode != model.LinkLinked {
		return nil, FileInfo{}, "", nil, fmt.Errorf("%w: unknown link_mode %q", ErrInvalidAttachment, linkMode)
	}

	id := opts.ID
	if id == "" {
		u, err := uuid.NewV7()
		if err != nil {
			return nil, FileInfo{}, "", nil, fmt.Errorf("files: generate attachment id: %w", err)
		}
		id = u.String()
	}
	addedAt := opts.AddedAt
	if addedAt == 0 {
		addedAt = time.Now().UTC().UnixMilli()
	}

	requirePDF := role == RoleMain

	if linkMode == model.LinkLinked {
		absSrc, err := filepath.Abs(opts.SourcePath)
		if err != nil {
			return nil, FileInfo{}, "", nil, fmt.Errorf("files: resolve linked path %q: %w", opts.SourcePath, err)
		}
		linkedInfo, err := InspectFile(absSrc)
		if err != nil {
			return nil, FileInfo{}, "", nil, err
		}
		if requirePDF && linkedInfo.ContentType != "application/pdf" {
			return nil, FileInfo{}, "", nil, ErrNotPDF
		}
		return &model.Attachment{
			ID:          id,
			PaperID:     opts.PaperID,
			Role:        role,
			LinkMode:    model.LinkLinked,
			Path:        filepath.Clean(absSrc),
			ContentType: linkedInfo.ContentType,
			SHA256:      linkedInfo.SHA256,
			Size:        linkedInfo.Size,
			MTime:       linkedInfo.MTime,
			State:       model.StateOK,
			AddedAt:     addedAt,
		}, linkedInfo, "", nil, nil
	}

	// Managed mode: fsync into temp file then atomically rename into final path.
	absLib, err := requireAbsLibDir(libDir)
	if err != nil {
		return nil, FileInfo{}, "", nil, err
	}

	meta := opts.Meta
	if meta.Fallback == "" {
		base := filepath.Base(opts.SourcePath)
		meta.Fallback = strings.TrimSuffix(base, filepath.Ext(base))
	}
	ext := filepath.Ext(opts.SourcePath)
	desired := FormatFilename(meta, opts.Template, ext)

	stagedCp, err := stageCopy(absLib, opts.PaperID, opts.SourcePath, desired, requirePDF, hooks)
	if err != nil {
		return nil, FileInfo{}, "", nil, err
	}
	relPath, managedInfo := stagedCp.rel, stagedCp.info

	return &model.Attachment{
		ID:          id,
		PaperID:     opts.PaperID,
		Role:        role,
		LinkMode:    model.LinkManaged,
		Path:        relPath,
		ContentType: managedInfo.ContentType,
		SHA256:      managedInfo.SHA256,
		Size:        managedInfo.Size,
		MTime:       managedInfo.MTime,
		State:       model.StateOK,
		AddedAt:     addedAt,
	}, managedInfo, relPath, stagedCp, nil
}

// InsertAttachmentTx inserts an attachment row inside an existing transaction.
func InsertAttachmentTx(ctx context.Context, tx *sql.Tx, att model.Attachment) error {
	if tx == nil {
		return errors.New("files: nil transaction")
	}
	if err := validateAttachmentFields(att); err != nil {
		return err
	}
	var hasText any
	if att.HasTextLayer != nil {
		if *att.HasTextLayer {
			hasText = 1
		} else {
			hasText = 0
		}
	}
	var pageCount any
	if att.PageCount != nil {
		pageCount = *att.PageCount
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO attachments (
			id, paper_id, role, link_mode, path, content_type,
			sha256, size, mtime, page_count, has_text_layer, state, added_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		att.ID, att.PaperID, att.Role, att.LinkMode, att.Path, att.ContentType,
		att.SHA256, att.Size, att.MTime, pageCount, hasText, att.State, att.AddedAt,
	); err != nil {
		return fmt.Errorf("files: insert attachment %q: %w", att.ID, err)
	}
	return nil
}

// CreateAttachment inserts an attachment row using a write transaction.
func CreateAttachment(ctx context.Context, db *store.DB, att model.Attachment) error {
	if db == nil {
		return errors.New("files: nil store")
	}
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		return InsertAttachmentTx(ctx, tx, att)
	})
}

// GetAttachment fetches an attachment row by ID. Returns ErrNotFound if absent.
func GetAttachment(ctx context.Context, db *store.DB, id string) (*model.Attachment, error) {
	if db == nil {
		return nil, errors.New("files: nil store")
	}
	row := db.Reader().QueryRowContext(ctx, `
		SELECT id, paper_id, role, link_mode, path, content_type,
		       sha256, size, mtime, page_count, has_text_layer, state, added_at
		FROM attachments WHERE id = ?`, id)
	att, err := scanAttachment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("files: get attachment %q: %w", id, err)
	}
	return &att, nil
}

// ListByPaper returns all attachments belonging to paperID ordered by role and added_at.
func ListByPaper(ctx context.Context, db *store.DB, paperID string) ([]model.Attachment, error) {
	if db == nil {
		return nil, errors.New("files: nil store")
	}
	rows, err := db.Reader().QueryContext(ctx, `
		SELECT id, paper_id, role, link_mode, path, content_type,
		       sha256, size, mtime, page_count, has_text_layer, state, added_at
		FROM attachments
		WHERE paper_id = ?
		ORDER BY CASE role WHEN 'main' THEN 0 WHEN 'supplement' THEN 1 ELSE 2 END, added_at ASC, id ASC`,
		paperID,
	)
	if err != nil {
		return nil, fmt.Errorf("files: list attachments for %q: %w", paperID, err)
	}
	defer rows.Close()

	var out []model.Attachment
	for rows.Next() {
		att, err := scanAttachment(rows)
		if err != nil {
			return nil, fmt.Errorf("files: scan attachment: %w", err)
		}
		out = append(out, att)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("files: iterate attachments: %w", err)
	}
	return out, nil
}

// FindBySHA256 queries attachments with the given SHA-256 digest.
func FindBySHA256(ctx context.Context, db *store.DB, sha256Hex string, includeDeleted bool) ([]model.Attachment, error) {
	if db == nil {
		return nil, errors.New("files: nil store")
	}
	return queryBySHA256(ctx, db.Reader(), sha256Hex, includeDeleted)
}

type rowsQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func queryBySHA256(ctx context.Context, q rowsQuerier, sha256Hex string, includeDeleted bool) ([]model.Attachment, error) {
	query := `
		SELECT a.id, a.paper_id, a.role, a.link_mode, a.path, a.content_type,
		       a.sha256, a.size, a.mtime, a.page_count, a.has_text_layer, a.state, a.added_at
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		WHERE a.sha256 = ?`
	if !includeDeleted {
		query += ` AND p.deleted_at IS NULL`
	}
	query += ` ORDER BY a.added_at ASC, a.id ASC`

	rows, err := q.QueryContext(ctx, query, strings.ToLower(strings.TrimSpace(sha256Hex)))
	if err != nil {
		return nil, fmt.Errorf("files: find by sha256: %w", err)
	}
	defer rows.Close()

	var out []model.Attachment
	for rows.Next() {
		att, err := scanAttachment(rows)
		if err != nil {
			return nil, fmt.Errorf("files: scan attachment: %w", err)
		}
		out = append(out, att)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("files: iterate sha256 results: %w", err)
	}
	return out, nil
}

// UpdatePDFMeta updates page_count and has_text_layer on an attachment.
func UpdatePDFMeta(ctx context.Context, db *store.DB, id string, pageCount *int, hasTextLayer *bool) error {
	if db == nil {
		return errors.New("files: nil store")
	}
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		return UpdatePDFMetaTx(ctx, tx, id, pageCount, hasTextLayer)
	})
}

// UpdatePDFMetaTx updates page_count and has_text_layer on an attachment within tx.
func UpdatePDFMetaTx(ctx context.Context, tx *sql.Tx, id string, pageCount *int, hasTextLayer *bool) error {
	if tx == nil {
		return errors.New("files: nil tx")
	}
	var pc any
	if pageCount != nil {
		pc = *pageCount
	}
	var htl any
	if hasTextLayer != nil {
		if *hasTextLayer {
			htl = 1
		} else {
			htl = 0
		}
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE attachments SET page_count = ?, has_text_layer = ? WHERE id = ?`,
		pc, htl, id,
	)
	if err != nil {
		return fmt.Errorf("files: update pdf meta %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteAttachment removes an attachment row from the database and records any
// managed relative path in pending_file_deletes within the same transaction so
// physical deletion is crash-safe and coordinated with backups.
func DeleteAttachment(ctx context.Context, db *store.DB, id string) error {
	if db == nil {
		return errors.New("files: nil store")
	}
	now := time.Now().UTC().UnixMilli()
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		return DeleteAttachmentTx(ctx, tx, id, now)
	})
}

// DeleteAttachmentTx removes an attachment row inside an existing transaction
// and records any unreferenced managed relative path in pending_file_deletes.
func DeleteAttachmentTx(ctx context.Context, tx *sql.Tx, id string, nowMilli int64) error {
	var linkMode, attPath string
	err := tx.QueryRowContext(ctx, `SELECT link_mode, path FROM attachments WHERE id = ?`, id).Scan(&linkMode, &attPath)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("files: load attachment %q: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE id = ?`, id); err != nil {
		return fmt.Errorf("files: delete attachment %q: %w", id, err)
	}
	if linkMode == model.LinkManaged && strings.TrimSpace(attPath) != "" {
		cleanRel, relErr := safeManagedRelPath(attPath)
		if relErr != nil {
			return relErr
		}
		var stillRef int
		refErr := tx.QueryRowContext(ctx,
			`SELECT 1 FROM attachments WHERE link_mode = ? AND path = ? LIMIT 1`,
			model.LinkManaged, cleanRel,
		).Scan(&stillRef)
		if errors.Is(refErr, sql.ErrNoRows) {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO pending_file_deletes(rel_path, created_at)
				VALUES (?, ?)
				ON CONFLICT(rel_path) DO NOTHING
			`, cleanRel, nowMilli); err != nil {
				return fmt.Errorf("files: queue pending delete %q: %w", cleanRel, err)
			}
		} else if refErr != nil {
			return fmt.Errorf("files: check remaining references for %q: %w", cleanRel, refErr)
		}
	}
	return nil
}

// FlushPendingDeletes acquires the cross-process trash-purge lock and deletes
// all queued managed files in pending_file_deletes within libDir. Files whose
// deletion fails remain queued for retry and are reported in the returned error.
func FlushPendingDeletes(ctx context.Context, db *store.DB, libDir string) error {
	if db == nil {
		return errors.New("files: nil store")
	}
	purgeLock, err := db.AcquireTrashPurgeLock()
	if err != nil {
		return err
	}
	defer func() {
		_ = purgeLock.Close()
	}()
	return FlushPendingDeletesLocked(ctx, db, libDir)
}

// FlushPendingDeletesLocked deletes all queued managed files in
// pending_file_deletes within libDir. Caller MUST hold db.AcquireTrashPurgeLock().
func FlushPendingDeletesLocked(ctx context.Context, db *store.DB, libDir string) error {
	completed, err := FlushPendingDeletesDiskLocked(ctx, db, libDir)
	if len(completed) > 0 && db != nil {
		if txErr := db.WithTx(ctx, func(tx *sql.Tx) error {
			return ClearPendingDeletesTx(ctx, tx, completed)
		}); txErr != nil {
			return errors.Join(err, fmt.Errorf("files: clear completed pending deletes: %w", txErr))
		}
	}
	return err
}

// FlushPendingDeletesDiskLocked deletes queued managed files on disk whose paths are
// no longer referenced in attachments, returning relPaths to clear inside a tx.
// Caller MUST hold db.AcquireTrashPurgeLock().
func FlushPendingDeletesDiskLocked(ctx context.Context, db *store.DB, libDir string) ([]string, error) {
	if db == nil {
		return nil, errors.New("files: nil store")
	}

	rows, err := db.Reader().QueryContext(ctx, `SELECT rel_path FROM pending_file_deletes ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("files: list pending deletes: %w", err)
	}
	var relPaths []string
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("files: scan pending delete: %w", err)
		}
		relPaths = append(relPaths, rel)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("files: iterate pending deletes: %w", err)
	}
	_ = rows.Close()

	if len(relPaths) == 0 {
		return nil, nil
	}

	absLib, absErr := requireAbsLibDir(libDir)

	var completed []string
	var errs []error
	for _, rel := range relPaths {
		stillReferenced, refErr := isManagedPathReferenced(ctx, db.Reader(), absLib, absErr, rel)
		if refErr != nil {
			errs = append(errs, fmt.Errorf("files: check references for %q: %w", rel, refErr))
			continue
		}
		if stillReferenced {
			completed = append(completed, rel)
			continue
		}
		if err := DeleteManagedFile(libDir, rel); err != nil {
			errs = append(errs, err)
			continue
		}
		completed = append(completed, rel)
	}
	return completed, errors.Join(errs...)
}

func isManagedPathReferenced(ctx context.Context, r *sql.DB, absLib string, absErr error, rel string) (bool, error) {
	rows, err := r.QueryContext(ctx,
		`SELECT path FROM attachments WHERE link_mode = ? AND path = ? COLLATE NOCASE`,
		model.LinkManaged, rel,
	)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	cleanRel, cleanRelErr := safeManagedRelPath(rel)
	for rows.Next() {
		var attPath string
		if err := rows.Scan(&attPath); err != nil {
			return false, err
		}
		if attPath == rel {
			return true, nil
		}
		if absErr == nil && cleanRelErr == nil {
			if cleanAtt, err := safeManagedRelPath(attPath); err == nil {
				relAbs := filepath.Join(absLib, filepath.FromSlash(cleanRel))
				attAbs := filepath.Join(absLib, filepath.FromSlash(cleanAtt))
				if sameFileOnDisk(relAbs, attAbs) {
					return true, nil
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return false, nil
}

// ClearPendingDeletesTx deletes completed relPaths from pending_file_deletes inside tx.
func ClearPendingDeletesTx(ctx context.Context, tx *sql.Tx, relPaths []string) error {
	if tx == nil {
		return errors.New("files: nil tx")
	}
	for _, rel := range relPaths {
		if _, err := tx.ExecContext(ctx, `DELETE FROM pending_file_deletes WHERE rel_path = ?`, rel); err != nil {
			return err
		}
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAttachment(s rowScanner) (model.Attachment, error) {
	var att model.Attachment
	var pc sql.NullInt64
	var htl sql.NullInt64
	err := s.Scan(
		&att.ID, &att.PaperID, &att.Role, &att.LinkMode, &att.Path, &att.ContentType,
		&att.SHA256, &att.Size, &att.MTime, &pc, &htl, &att.State, &att.AddedAt,
	)
	if err != nil {
		return model.Attachment{}, err
	}
	if pc.Valid {
		v := int(pc.Int64)
		att.PageCount = &v
	}
	if htl.Valid {
		v := htl.Int64 != 0
		att.HasTextLayer = &v
	}
	return att, nil
}

func requireAbsLibDir(libDir string) (string, error) {
	if strings.TrimSpace(libDir) == "" {
		return "", errors.New("files: library directory is required")
	}
	abs, err := filepath.Abs(libDir)
	if err != nil {
		return "", fmt.Errorf("files: resolve library directory %q: %w", libDir, err)
	}
	return abs, nil
}

func safeManagedRelPath(rel string) (string, error) {
	if strings.TrimSpace(rel) == "" {
		return "", fmt.Errorf("%w: empty managed path", ErrOutsideLibrary)
	}
	if strings.ContainsRune(rel, 0) {
		return "", fmt.Errorf("%w: NUL byte in managed path", ErrOutsideLibrary)
	}
	slash := filepath.ToSlash(rel)
	if strings.HasPrefix(slash, "/") || (len(slash) >= 2 && slash[1] == ':') {
		return "", fmt.Errorf("%w: %q is absolute", ErrOutsideLibrary, rel)
	}
	cleaned := path.Clean(slash)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("%w: %q escapes library root", ErrOutsideLibrary, rel)
	}
	return cleaned, nil
}

func validRole(role string) bool {
	return role == RoleMain || role == RoleSupplement || role == RoleOther
}

func validState(state string) bool {
	return state == model.StateOK || state == model.StateMissing || state == model.StateChanged || state == model.StateRemote
}

func validateAttachmentFields(att model.Attachment) error {
	if att.ID == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidAttachment)
	}
	if att.PaperID == "" {
		return fmt.Errorf("%w: paper_id is required", ErrInvalidAttachment)
	}
	if !validRole(att.Role) {
		return fmt.Errorf("%w: invalid role %q", ErrInvalidAttachment, att.Role)
	}
	if att.LinkMode != model.LinkManaged && att.LinkMode != model.LinkLinked {
		return fmt.Errorf("%w: invalid link_mode %q", ErrInvalidAttachment, att.LinkMode)
	}
	if att.Path == "" {
		return fmt.Errorf("%w: path is required", ErrInvalidAttachment)
	}
	if att.ContentType == "" {
		return fmt.Errorf("%w: content_type is required", ErrInvalidAttachment)
	}
	if !validState(att.State) {
		return fmt.Errorf("%w: invalid state %q", ErrInvalidAttachment, att.State)
	}
	return nil
}

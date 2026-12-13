package files

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/store"
)

// ResolvePath computes the absolute on-disk path for att given the current libDir (spec.md §5.7).
func ResolvePath(att model.Attachment, libDir string) (string, error) {
	switch att.LinkMode {
	case model.LinkManaged:
		absLib, err := requireAbsLibDir(libDir)
		if err != nil {
			return "", err
		}
		rel, err := safeManagedRelPath(att.Path)
		if err != nil {
			return "", err
		}
		return filepath.Join(absLib, filepath.FromSlash(rel)), nil
	case model.LinkLinked:
		if strings.TrimSpace(att.Path) == "" {
			return "", fmt.Errorf("%w: empty linked path", ErrInvalidAttachment)
		}
		if !filepath.IsAbs(att.Path) {
			return "", fmt.Errorf("%w: linked path %q is not absolute", ErrInvalidAttachment, att.Path)
		}
		return filepath.Clean(att.Path), nil
	default:
		return "", fmt.Errorf("%w: unknown link_mode %q", ErrInvalidAttachment, att.LinkMode)
	}
}

// BuildFileRef constructs a model.FileRef from att and the current libDir (spec.md §5.7).
// It always populates Path and SHA256 even when State is missing, changed, or remote.
func BuildFileRef(att model.Attachment, libDir string) (model.FileRef, error) {
	absPath, err := ResolvePath(att, libDir)
	if err != nil {
		return model.FileRef{}, err
	}
	return model.FileRef{
		AttachmentID: att.ID,
		Path:         absPath,
		SHA256:       att.SHA256,
		LinkMode:     att.LinkMode,
		State:        att.State,
		Size:         att.Size,
		PageCount:    att.PageCount,
	}, nil
}

// MainFileRef returns the FileRef for a paper's main PDF attachment, or nil when none exists (spec.md §5.7).
func MainFileRef(attachments []model.Attachment, libDir string) (*model.FileRef, error) {
	for _, att := range attachments {
		if att.Role == RoleMain {
			ref, err := BuildFileRef(att, libDir)
			if err != nil {
				return nil, err
			}
			return &ref, nil
		}
	}
	return nil, nil
}

// CheckAttachmentState checks att's on-disk file against its recorded size, mtime, and sha256 (spec.md §5.4).
// It only recomputes SHA-256 when size or mtime changed. It does not modify the database.
// For a managed attachment whose final file is absent but whose staged
// <path>.armari-pending copy still matches the recorded sha256 (crash window of
// spec.md §6.1 between commit and publish), it completes the publish rename.
func CheckAttachmentState(ctx context.Context, att model.Attachment, libDir string) (newState string, newMTime int64, rehashed bool, err error) {
	if err := ctx.Err(); err != nil {
		return "", 0, false, err
	}
	absPath, err := ResolvePath(att, libDir)
	if err != nil {
		return "", 0, false, err
	}

	st, err := os.Stat(absPath)
	if err != nil && errors.Is(err, os.ErrNotExist) && att.LinkMode == model.LinkManaged && att.State != model.StateRemote {
		// A crash between the DB commit and the publish rename of a move import
		// leaves the verified copy under its pending name; finish the publish.
		// Always re-stat: a concurrent check or publish may have completed it.
		recoverPendingPublish(absPath, att.SHA256)
		st, err = os.Stat(absPath)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Remote files are not expected on disk yet; keep StateRemote until downloaded.
			if att.State == model.StateRemote {
				return model.StateRemote, att.MTime, false, nil
			}
			return model.StateMissing, att.MTime, false, nil
		}
		return "", 0, false, fmt.Errorf("files: stat %q: %w", absPath, err)
	}
	if st.IsDir() || !st.Mode().IsRegular() {
		return model.StateMissing, att.MTime, false, nil
	}

	diskMTime := st.ModTime().UnixMilli()
	if st.Size() == att.Size && diskMTime == att.MTime && att.State != model.StateMissing && att.State != model.StateRemote {
		return model.StateOK, att.MTime, false, nil
	}

	actualSHA, err := hashFileSHA256(absPath)
	if err != nil {
		return "", 0, true, fmt.Errorf("files: rehash %q: %w", absPath, err)
	}
	if actualSHA == att.SHA256 {
		return model.StateOK, diskMTime, true, nil
	}
	return model.StateChanged, att.MTime, true, nil
}

// CheckAndUpdateAttachment checks one attachment on disk and updates its state (and mtime when
// content matches) in SQLite. When state becomes changed, sha256 and size remain the original values.
func CheckAndUpdateAttachment(ctx context.Context, db *store.DB, libDir, id string) (CheckResult, error) {
	if db == nil {
		return CheckResult{}, errors.New("files: nil store")
	}
	att, err := GetAttachment(ctx, db, id)
	if err != nil {
		return CheckResult{}, err
	}
	res := checkOneWithTx(ctx, db, libDir, *att)
	return res, res.Error
}

// PendingCheckUpdate describes a deferred attachment state/mtime database update.
type PendingCheckUpdate struct {
	Index    int
	ID       string
	NewState string
	NewMTime int64
	SetMTime bool
	// OldPath, OldSHA256 and OldState are the values the check observed; the
	// UPDATE only applies while the row still holds them (compare-and-set), so a
	// relink or move that happened while hashing is never overwritten.
	OldPath   string
	OldSHA256 string
	OldState  string
}

// casGuard is the WHERE tail shared by every check UPDATE.
const casGuard = ` WHERE id = ? AND path = ? AND sha256 = ? AND state = ?`

// CheckAllStates checks all attachments against disk and batches any resulting
// database updates in a single write transaction (never holding a write lock while
// hashing files). Per-file errors are recorded in CheckResult.Error without
// aborting the batch.
func CheckAllStates(ctx context.Context, db *store.DB, libDir string) ([]CheckResult, error) {
	results, updates, err := CollectCheckUpdates(ctx, db, libDir)
	if err != nil {
		return results, err
	}
	if len(updates) > 0 {
		var applied []int
		if txErr := db.WithTx(ctx, func(tx *sql.Tx) error {
			var applyErr error
			applied, applyErr = ApplyCheckUpdatesTx(ctx, tx, updates)
			return applyErr
		}); txErr != nil {
			for _, u := range updates {
				results[u.Index].NewState = results[u.Index].OldState
				results[u.Index].Error = txErr
			}
			return results, txErr
		}
		// Rows changed concurrently were skipped; they are re-checked next round.
		ResetUnapplied(results, updates, applied)
	}
	return results, nil
}

// CollectCheckUpdates checks every attachment on disk without modifying database state.
func CollectCheckUpdates(ctx context.Context, db *store.DB, libDir string) ([]CheckResult, []PendingCheckUpdate, error) {
	if db == nil {
		return nil, nil, errors.New("files: nil store")
	}
	rows, err := db.Reader().QueryContext(ctx, `
		SELECT id, paper_id, role, link_mode, path, content_type,
		       sha256, size, mtime, page_count, has_text_layer, state, added_at
		FROM attachments
		ORDER BY added_at ASC, id ASC`)
	if err != nil {
		return nil, nil, fmt.Errorf("files: list all attachments: %w", err)
	}
	var all []model.Attachment
	for rows.Next() {
		att, err := scanAttachment(rows)
		if err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("files: scan attachment: %w", err)
		}
		all = append(all, att)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("files: iterate attachments: %w", err)
	}
	rows.Close()

	// Orphan pending files (staged by an import that never committed) are
	// removed best-effort; a failure here never fails the check.
	defer func() { _, _ = SweepOrphanPending(ctx, db, libDir, orphanPendingGrace) }()

	results := make([]CheckResult, 0, len(all))
	var updates []PendingCheckUpdate

	for _, att := range all {
		if err := ctx.Err(); err != nil {
			return results, updates, err
		}
		res := CheckResult{
			AttachmentID: att.ID,
			PaperID:      att.PaperID,
			OldState:     att.State,
			NewState:     att.State,
		}
		newState, newMTime, rehashed, err := CheckAttachmentState(ctx, att, libDir)
		res.Rehashed = rehashed
		if err != nil {
			res.Error = err
			results = append(results, res)
			continue
		}
		res.NewState = newState
		idx := len(results)
		results = append(results, res)

		if newState != att.State || (newState == model.StateOK && newMTime != att.MTime) {
			updates = append(updates, PendingCheckUpdate{
				Index:     idx,
				ID:        att.ID,
				NewState:  newState,
				NewMTime:  newMTime,
				SetMTime:  newState == model.StateOK && newMTime != att.MTime,
				OldPath:   att.Path,
				OldSHA256: att.SHA256,
				OldState:  att.State,
			})
		}
	}
	return results, updates, nil
}

// ResetUnapplied reverts NewState to OldState for every result whose pending
// update was skipped by the compare-and-set guard (applied lists the Index of
// the updates that took effect), so callers only report rows that really changed.
func ResetUnapplied(results []CheckResult, updates []PendingCheckUpdate, applied []int) {
	keep := make(map[int]bool, len(applied))
	for _, i := range applied {
		keep[i] = true
	}
	for _, u := range updates {
		if !keep[u.Index] {
			results[u.Index].NewState = results[u.Index].OldState
		}
	}
}

// ApplyCheckUpdatesTx applies pending attachment state updates inside tx. Each
// UPDATE is guarded by the path, sha256 and state the check read; rows that
// changed since are skipped. It returns the Index of every update that was
// actually applied.
func ApplyCheckUpdatesTx(ctx context.Context, tx *sql.Tx, updates []PendingCheckUpdate) ([]int, error) {
	if tx == nil {
		return nil, errors.New("files: nil tx")
	}
	applied := make([]int, 0, len(updates))
	for _, u := range updates {
		var res sql.Result
		var execErr error
		if u.SetMTime {
			res, execErr = tx.ExecContext(ctx,
				`UPDATE attachments SET state = ?, mtime = ?`+casGuard,
				u.NewState, u.NewMTime, u.ID, u.OldPath, u.OldSHA256, u.OldState,
			)
		} else {
			res, execErr = tx.ExecContext(ctx,
				`UPDATE attachments SET state = ?`+casGuard,
				u.NewState, u.ID, u.OldPath, u.OldSHA256, u.OldState,
			)
		}
		if execErr != nil {
			return nil, fmt.Errorf("files: persist state for %q: %w", u.ID, execErr)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("files: rows affected for %q: %w", u.ID, err)
		}
		if n > 0 {
			applied = append(applied, u.Index)
		}
	}
	return applied, nil
}

func checkOneWithTx(ctx context.Context, db *store.DB, libDir string, att model.Attachment) CheckResult {
	res := CheckResult{
		AttachmentID: att.ID,
		PaperID:      att.PaperID,
		OldState:     att.State,
		NewState:     att.State,
	}
	newState, newMTime, rehashed, err := CheckAttachmentState(ctx, att, libDir)
	res.Rehashed = rehashed
	if err != nil {
		res.Error = err
		return res
	}
	res.NewState = newState
	if newState != att.State || (newState == model.StateOK && newMTime != att.MTime) {
		var changed int64
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			var r sql.Result
			var err error
			if newState == model.StateOK && newMTime != att.MTime {
				r, err = tx.ExecContext(ctx, `UPDATE attachments SET state = ?, mtime = ?`+casGuard,
					newState, newMTime, att.ID, att.Path, att.SHA256, att.State)
			} else {
				r, err = tx.ExecContext(ctx, `UPDATE attachments SET state = ?`+casGuard,
					newState, att.ID, att.Path, att.SHA256, att.State)
			}
			if err != nil {
				return err
			}
			changed, err = r.RowsAffected()
			return err
		}); err != nil {
			res.Error = fmt.Errorf("files: persist state for %q: %w", att.ID, err)
			res.NewState = att.State
		} else if changed == 0 {
			res.NewState = att.State
		}
	}
	return res
}

// RenameByTemplate explicitly renames a managed attachment file according to meta and template
// (spec.md §5.4). It fails with ErrNotManaged for linked attachments.
// While a backup holds the shared backup lock, the old file is preserved on disk and queued in
// pending_file_deletes instead of being removed before backup verification completes.
func RenameByTemplate(ctx context.Context, db *store.DB, libDir, attachmentID string, meta NameMeta, template string) (*model.Attachment, error) {
	return RenameByTemplateWithTx(ctx, db, libDir, attachmentID, meta, template, nil)
}

// RenameByTemplateWithTx explicitly renames a managed attachment file and invokes
// optional txHook inside the same atomic SQLite transaction (e.g., to record an
// idempotency receipt). On transaction failure, disk changes are rolled back.
func RenameByTemplateWithTx(ctx context.Context, db *store.DB, libDir, attachmentID string, meta NameMeta, template string, txHook func(tx *sql.Tx, updated *model.Attachment) error) (*model.Attachment, error) {
	if db == nil {
		return nil, errors.New("files: nil store")
	}
	absLib, err := requireAbsLibDir(libDir)
	if err != nil {
		return nil, err
	}
	att, err := GetAttachment(ctx, db, attachmentID)
	if err != nil {
		return nil, err
	}
	if att.LinkMode != model.LinkManaged {
		return nil, ErrNotManaged
	}
	oldRel, err := safeManagedRelPath(att.Path)
	if err != nil {
		return nil, err
	}
	oldAbs := filepath.Join(absLib, filepath.FromSlash(oldRel))
	if _, err := os.Stat(oldAbs); err != nil {
		return nil, fmt.Errorf("files: source attachment missing at %q: %w", oldAbs, err)
	}

	purgeLock, lockErr := db.AcquireTrashPurgeLock()
	if lockErr != nil && !errors.Is(lockErr, store.ErrLockBusy) {
		return nil, fmt.Errorf("files: acquire maintenance lock for rename: %w", lockErr)
	}
	if purgeLock != nil {
		defer func() {
			_ = purgeLock.Close()
		}()
	}

	ext := path.Ext(oldRel)
	if att.ContentType == "application/pdf" && ext == "" {
		ext = ".pdf"
	}
	desired := FormatFilename(meta, template, ext)

	allocMu.Lock()
	newRel, newAbs, err := allocateManagedPathLocked(absLib, att.PaperID, desired, oldRel)
	if err != nil {
		allocMu.Unlock()
		return nil, err
	}
	if newRel == oldRel {
		allocMu.Unlock()
		if txHook != nil {
			if err := db.WithTx(ctx, func(tx *sql.Tx) error {
				return txHook(tx, att)
			}); err != nil {
				return nil, fmt.Errorf("files: commit rename hook: %w", err)
			}
		}
		return att, nil
	}

	caseAliasSameFile := sameFileOnDisk(oldAbs, newAbs)
	otherRef, refErr := hasOtherManagedRef(ctx, db.Reader(), oldRel, att.ID)
	if refErr != nil {
		allocMu.Unlock()
		return nil, fmt.Errorf("files: check remaining references for %q: %w", oldRel, refErr)
	}

	// Only move/remove oldAbs immediately when we hold the exclusive maintenance
	// lock and no other attachment row still points to oldRel (or when it's an
	// in-place case-only rename on a case-insensitive filesystem).
	movedInPlace := false
	if (purgeLock != nil && !otherRef) || caseAliasSameFile {
		if err := os.Rename(oldAbs, newAbs); err != nil {
			allocMu.Unlock()
			return nil, fmt.Errorf("files: rename %q to %q: %w", oldAbs, newAbs, err)
		}
		movedInPlace = true
	} else {
		if err := copyOrHardlinkFile(oldAbs, newAbs); err != nil {
			allocMu.Unlock()
			return nil, fmt.Errorf("files: materialize renamed file %q: %w", newAbs, err)
		}
	}
	allocMu.Unlock()

	now := time.Now().UTC().UnixMilli()
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE attachments SET path = ? WHERE id = ?`, newRel, att.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM pending_file_deletes WHERE rel_path = ?`, newRel); err != nil {
			return err
		}
		if !movedInPlace && !caseAliasSameFile {
			var stillRef int
			err := tx.QueryRowContext(ctx,
				`SELECT 1 FROM attachments WHERE link_mode = ? AND path = ? LIMIT 1`,
				model.LinkManaged, oldRel,
			).Scan(&stillRef)
			if errors.Is(err, sql.ErrNoRows) {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO pending_file_deletes(rel_path, created_at)
					VALUES (?, ?)
					ON CONFLICT(rel_path) DO NOTHING
				`, oldRel, now); err != nil {
					return fmt.Errorf("queue pending delete %q: %w", oldRel, err)
				}
			} else if err != nil {
				return fmt.Errorf("check remaining references for %q: %w", oldRel, err)
			}
		}
		if txHook != nil {
			updated := *att
			updated.Path = newRel
			if err := txHook(tx, &updated); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		if movedInPlace {
			_ = os.Rename(newAbs, oldAbs)
		} else {
			_ = os.Remove(newAbs)
		}
		return nil, fmt.Errorf("files: update renamed path: %w", err)
	}

	att.Path = newRel
	return att, nil
}

// ConvertToManaged copies a linked attachment into the library directory as a managed
// attachment and updates its database record without removing the original external file.
func ConvertToManaged(ctx context.Context, db *store.DB, libDir, attachmentID string, meta NameMeta, template string) (*model.Attachment, error) {
	return ConvertToManagedWithTx(ctx, db, libDir, attachmentID, meta, template, nil)
}

// ConvertToManagedWithTx converts a linked attachment to managed and invokes
// optional txHook inside the same SQLite transaction.
func ConvertToManagedWithTx(ctx context.Context, db *store.DB, libDir, attachmentID string, meta NameMeta, template string, txHook func(tx *sql.Tx, updated *model.Attachment) error) (*model.Attachment, error) {
	if db == nil {
		return nil, errors.New("files: nil store")
	}
	absLib, err := requireAbsLibDir(libDir)
	if err != nil {
		return nil, err
	}
	att, err := GetAttachment(ctx, db, attachmentID)
	if err != nil {
		return nil, err
	}
	if att.LinkMode == model.LinkManaged {
		if txHook != nil {
			if err := db.WithTx(ctx, func(tx *sql.Tx) error {
				return txHook(tx, att)
			}); err != nil {
				return nil, fmt.Errorf("files: commit convert hook: %w", err)
			}
		}
		return att, nil
	}
	if att.LinkMode != model.LinkLinked {
		return nil, fmt.Errorf("%w: unsupported link_mode %q", ErrInvalidAttachment, att.LinkMode)
	}
	if meta.Fallback == "" {
		base := filepath.Base(att.Path)
		meta.Fallback = strings.TrimSuffix(base, filepath.Ext(base))
	}
	ext := filepath.Ext(att.Path)
	desired := FormatFilename(meta, template, ext)

	relPath, info, err := copyAtomicallyWithHash(absLib, att.PaperID, att.Path, desired, att.Role == RoleMain)
	if err != nil {
		return nil, err
	}

	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE attachments
			SET link_mode = ?, path = ?, content_type = ?, sha256 = ?, size = ?, mtime = ?, state = ?
			WHERE id = ?`,
			model.LinkManaged, relPath, info.ContentType, info.SHA256, info.Size, info.MTime, model.StateOK, att.ID,
		); err != nil {
			return err
		}
		if txHook != nil {
			updated := *att
			updated.LinkMode = model.LinkManaged
			updated.Path = relPath
			updated.ContentType = info.ContentType
			updated.SHA256 = info.SHA256
			updated.Size = info.Size
			updated.MTime = info.MTime
			updated.State = model.StateOK
			return txHook(tx, &updated)
		}
		return nil
	}); err != nil {
		_ = DeleteManagedFile(absLib, relPath)
		return nil, fmt.Errorf("files: convert attachment %q to managed: %w", att.ID, err)
	}

	att.LinkMode = model.LinkManaged
	att.Path = relPath
	att.ContentType = info.ContentType
	att.SHA256 = info.SHA256
	att.Size = info.Size
	att.MTime = info.MTime
	att.State = model.StateOK
	return att, nil
}

// RelinkAttachment updates a missing (or linked) attachment to point to newSourcePath.
// For managed attachments, newSourcePath is copied into the managed library directory;
// for linked attachments, the new absolute path is recorded.
func RelinkAttachment(ctx context.Context, db *store.DB, libDir, attachmentID, newSourcePath string) (*model.Attachment, error) {
	return RelinkAttachmentWithTx(ctx, db, libDir, attachmentID, newSourcePath, nil)
}

// RelinkAttachmentWithTx relinks an attachment and invokes optional txHook inside
// the same SQLite transaction, rolling back copied managed files on error.
func RelinkAttachmentWithTx(ctx context.Context, db *store.DB, libDir, attachmentID, newSourcePath string, txHook func(tx *sql.Tx, updated *model.Attachment) error) (*model.Attachment, error) {
	if db == nil {
		return nil, errors.New("files: nil store")
	}
	att, err := GetAttachment(ctx, db, attachmentID)
	if err != nil {
		return nil, err
	}
	requirePDF := att.Role == RoleMain

	if att.LinkMode == model.LinkLinked {
		absSrc, err := filepath.Abs(newSourcePath)
		if err != nil {
			return nil, fmt.Errorf("files: resolve relink path: %w", err)
		}
		info, err := InspectFile(absSrc)
		if err != nil {
			return nil, err
		}
		if requirePDF && info.ContentType != "application/pdf" {
			return nil, ErrNotPDF
		}
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				UPDATE attachments
				SET path = ?, content_type = ?, sha256 = ?, size = ?, mtime = ?, state = ?
				WHERE id = ?`,
				filepath.Clean(absSrc), info.ContentType, info.SHA256, info.Size, info.MTime, model.StateOK, att.ID,
			); err != nil {
				return err
			}
			if txHook != nil {
				updated := *att
				updated.Path = filepath.Clean(absSrc)
				updated.ContentType = info.ContentType
				updated.SHA256 = info.SHA256
				updated.Size = info.Size
				updated.MTime = info.MTime
				updated.State = model.StateOK
				return txHook(tx, &updated)
			}
			return nil
		}); err != nil {
			return nil, fmt.Errorf("files: update relinked attachment %q: %w", att.ID, err)
		}
		att.Path = filepath.Clean(absSrc)
		att.ContentType = info.ContentType
		att.SHA256 = info.SHA256
		att.Size = info.Size
		att.MTime = info.MTime
		att.State = model.StateOK
		return att, nil
	}

	absLib, err := requireAbsLibDir(libDir)
	if err != nil {
		return nil, err
	}
	desired := path.Base(att.Path)
	if desired == "" || desired == "." {
		desired = SanitizeFilename(filepath.Base(newSourcePath), MaxFilenameBytes)
	}
	relPath, info, err := copyAtomicallyWithHash(absLib, att.PaperID, newSourcePath, desired, requirePDF)
	if err != nil {
		return nil, err
	}
	oldRel := att.Path
	now := time.Now().UTC().UnixMilli()
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE attachments
			SET path = ?, content_type = ?, sha256 = ?, size = ?, mtime = ?, state = ?
			WHERE id = ?`,
			relPath, info.ContentType, info.SHA256, info.Size, info.MTime, model.StateOK, att.ID,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM pending_file_deletes WHERE rel_path = ?`, relPath); err != nil {
			return err
		}
		if oldRel != "" && oldRel != relPath {
			if cleanOldRel, relErr := safeManagedRelPath(oldRel); relErr == nil {
				oldAbs := filepath.Join(absLib, filepath.FromSlash(cleanOldRel))
				newAbs := filepath.Join(absLib, filepath.FromSlash(relPath))
				if !sameFileOnDisk(oldAbs, newAbs) {
					var stillRef int
					refErr := tx.QueryRowContext(ctx,
						`SELECT 1 FROM attachments WHERE link_mode = ? AND path = ? LIMIT 1`,
						model.LinkManaged, cleanOldRel,
					).Scan(&stillRef)
					if errors.Is(refErr, sql.ErrNoRows) {
						if _, err := tx.ExecContext(ctx, `
							INSERT INTO pending_file_deletes(rel_path, created_at)
							VALUES (?, ?)
							ON CONFLICT(rel_path) DO NOTHING
						`, cleanOldRel, now); err != nil {
							return fmt.Errorf("queue pending delete %q: %w", cleanOldRel, err)
						}
					} else if refErr != nil {
						return fmt.Errorf("check remaining references for %q: %w", cleanOldRel, refErr)
					}
				}
			}
		}
		if txHook != nil {
			updated := *att
			updated.Path = relPath
			updated.ContentType = info.ContentType
			updated.SHA256 = info.SHA256
			updated.Size = info.Size
			updated.MTime = info.MTime
			updated.State = model.StateOK
			return txHook(tx, &updated)
		}
		return nil
	}); err != nil {
		_ = DeleteManagedFile(absLib, relPath)
		return nil, fmt.Errorf("files: update relinked managed attachment %q: %w", att.ID, err)
	}
	if oldRel != "" && oldRel != relPath {
		if err := FlushPendingDeletes(ctx, db, absLib); err != nil && !errors.Is(err, store.ErrLockBusy) {
			// Best-effort flush; oldRel stays safely queued in pending_file_deletes for retry.
			_ = err
		}
	}
	att.Path = relPath
	att.ContentType = info.ContentType
	att.SHA256 = info.SHA256
	att.Size = info.Size
	att.MTime = info.MTime
	att.State = model.StateOK
	return att, nil
}

// DeleteManagedFile safely removes a managed attachment file inside libDir.
// Before removing, it verifies relPath stays within libDir (including symlink
// containment via os.OpenRoot) and refuses to delete directories or outside paths.
// Missing files return nil.
func DeleteManagedFile(libDir, relPath string) error {
	absLib, err := requireAbsLibDir(libDir)
	if err != nil {
		return err
	}
	cleanRel, err := safeManagedRelPath(relPath)
	if err != nil {
		return err
	}

	evalLib, err := filepath.EvalSymlinks(absLib)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("files: resolve library directory %q: %w", absLib, err)
	}

	root, err := os.OpenRoot(evalLib)
	if err != nil {
		return fmt.Errorf("files: open library root %q: %w", evalLib, err)
	}
	defer root.Close()

	nativeRel := filepath.FromSlash(cleanRel)
	fi, err := root.Lstat(nativeRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("files: lstat %q in library: %w", cleanRel, err)
	}
	if fi.IsDir() {
		return fmt.Errorf("%w: %q is a directory", ErrInvalidAttachment, cleanRel)
	}
	if err := root.Remove(nativeRel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("files: remove %q: %w", cleanRel, err)
	}

	// Best-effort cleanup of the now-empty paper and shard directories (each
	// removal fails harmlessly if the directory is non-empty).
	for dir := path.Dir(cleanRel); dir != "." && dir != "papers"; dir = path.Dir(dir) {
		if root.Remove(filepath.FromSlash(dir)) != nil {
			break
		}
	}
	return nil
}

// PurgePaperAttachments deletes all managed attachment files belonging to paperID
// (only intended for trash purge, spec.md §13.2) and removes their attachment rows.
// Linked files on disk are never deleted.
func PurgePaperAttachments(ctx context.Context, db *store.DB, libDir, paperID string) error {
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

	atts, err := ListByPaper(ctx, db, paperID)
	if err != nil {
		return err
	}
	now := time.Now().UTC().UnixMilli()
	// Delete DB rows and queue unreferenced managed paths inside one transaction
	// so physical deletion participates in the maintenance lock protocol.
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE paper_id = ?`, paperID); err != nil {
			return err
		}
		for _, att := range atts {
			if att.LinkMode != model.LinkManaged || strings.TrimSpace(att.Path) == "" {
				continue
			}
			cleanRel, relErr := safeManagedRelPath(att.Path)
			if relErr != nil {
				continue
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
				`, cleanRel, now); err != nil {
					return err
				}
			} else if refErr != nil {
				return refErr
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("files: delete attachment rows for %q: %w", paperID, err)
	}

	return FlushPendingDeletesLocked(ctx, db, libDir)
}

// orphanPendingGrace is how old a pending staged file must be before the sweep
// treats it as abandoned; a live import holds one only between stage and commit.
const orphanPendingGrace = time.Hour

// recoverPendingPublish renames absPath+PendingSuffix to absPath when the pending
// file exists and hashes to wantSHA. It reports whether the final file now exists.
func recoverPendingPublish(absPath, wantSHA string) bool {
	pending := absPath + PendingSuffix
	if _, err := os.Stat(pending); err != nil {
		return false
	}
	got, err := hashFileSHA256(pending)
	if err != nil || !strings.EqualFold(got, wantSHA) {
		return false
	}
	if os.Rename(pending, absPath) != nil {
		return false
	}
	syncDir(filepath.Dir(absPath))
	return true
}

// SweepOrphanPending removes <name>.armari-pending files under libDir/papers
// that are older than grace and whose final path is not a managed attachment row
// (the import that staged them never committed). Pending files whose row exists
// are left for CheckAttachmentState to publish. It returns the number removed.
func SweepOrphanPending(ctx context.Context, db *store.DB, libDir string, grace time.Duration) (int, error) {
	if db == nil {
		return 0, errors.New("files: nil store")
	}
	absLib, err := requireAbsLibDir(libDir)
	if err != nil {
		return 0, err
	}
	papersRoot := filepath.Join(absLib, "papers")
	if _, err := os.Stat(papersRoot); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("files: stat %q: %w", papersRoot, err)
	}
	var candidates []string
	walkErr := filepath.WalkDir(papersRoot, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), PendingSuffix) {
			return nil
		}
		if info, iErr := d.Info(); iErr == nil && time.Since(info.ModTime()) >= grace {
			candidates = append(candidates, p)
		}
		return nil
	})
	if walkErr != nil {
		return 0, walkErr
	}
	if len(candidates) == 0 {
		return 0, nil
	}
	rows, err := db.Reader().QueryContext(ctx, `SELECT path FROM attachments WHERE link_mode = ?`, model.LinkManaged)
	if err != nil {
		return 0, fmt.Errorf("files: list managed paths: %w", err)
	}
	known := map[string]bool{}
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err != nil {
			rows.Close()
			return 0, fmt.Errorf("files: scan managed path: %w", err)
		}
		known[filepath.Join(absLib, filepath.FromSlash(rel))] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	removed := 0
	for _, p := range candidates {
		if known[strings.TrimSuffix(p, PendingSuffix)] || isLivePending(p) {
			continue
		}
		rel, rErr := filepath.Rel(absLib, p)
		if rErr != nil {
			continue
		}
		if err := DeleteManagedFile(absLib, filepath.ToSlash(rel)); err == nil {
			removed++
		}
	}
	return removed, nil
}

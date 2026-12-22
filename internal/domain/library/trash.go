package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
)

// DefaultTrashRetention is the duration soft-deleted papers remain in trash
// before automatic purge (spec.md §5.1).
const DefaultTrashRetention = 30 * 24 * time.Hour

// RestoreResult reports the restored paper and any duplicate warnings detected
// upon restoring from trash (spec.md §6.3).
type RestoreResult struct {
	Paper                 model.Paper          `json:"paper"`
	Duplicates            []DuplicateCandidate `json:"duplicates,omitempty"`
	CitationKeyReassigned bool                 `json:"citationKeyReassigned,omitempty"`
}

// PurgedAttachment identifies a managed attachment file whose database record
// was purged so the files package can delete it from disk (spec.md §5.1).
type PurgedAttachment struct {
	AttachmentID string `json:"attachmentId"`
	PaperID      string `json:"paperId"`
	Path         string `json:"path"` // relative to the managed files directory
	SHA256       string `json:"sha256"`
}

// PurgeResult lists permanently deleted paper IDs and managed attachment paths
// to be removed from disk by the files package.
type PurgeResult struct {
	PurgedPaperIDs     []string           `json:"purgedPaperIds"`
	ManagedAttachments []PurgedAttachment `json:"managedAttachments"`
	AttachmentPaths    []string           `json:"attachmentPaths"`
}

// SoftDeletePaper moves a paper to the trash by setting deleted_at and removing
// it from paper_fts in the same transaction. Attachment files are untouched.
func (s *Store) SoftDeletePaper(ctx context.Context, id string) error {
	return s.SoftDeletePapers(ctx, []string{id})
}

// SoftDeletePapers soft-deletes multiple papers in one transaction.
func (s *Store) SoftDeletePapers(ctx context.Context, ids []string) error {
	var changed []string
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		changed, txErr = SoftDeletePapersTx(ctx, tx, s.nowMilli(), ids)
		return txErr
	})
	if err != nil {
		return err
	}

	s.notifyPapersChanged(changed...)
	return nil
}

// SoftDeletePapersTx soft-deletes multiple papers inside an existing
// transaction, returning the IDs that transitioned from active to trashed.
func SoftDeletePapersTx(ctx context.Context, tx *sql.Tx, nowMilli int64, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	for _, id := range ids {
		if id == "" {
			return nil, fmt.Errorf("%w: empty paper id", ErrInvalidInput)
		}
	}

	var changed []string
	for _, id := range ids {
		var seq int64
		var deletedAt sql.NullInt64
		err := tx.QueryRowContext(ctx,
			`SELECT seq, deleted_at FROM papers WHERE id = ?`, id,
		).Scan(&seq, &deletedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("paper %s: %w", id, ErrNotFound)
		}
		if err != nil {
			return nil, fmt.Errorf("library: load paper %s for soft delete: %w", id, err)
		}
		if deletedAt.Valid {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE papers SET deleted_at = ?, updated_at = ? WHERE id = ?`,
			nowMilli, nowMilli, id,
		); err != nil {
			return nil, fmt.Errorf("library: soft delete paper %s: %w", id, err)
		}
		if err := ftsindex.DeletePaper(ctx, tx, seq); err != nil {
			return nil, err
		}
		changed = append(changed, id)
	}
	return changed, nil
}

// RestorePaper restores a soft-deleted paper from trash. Restoring never fails
// due to duplicates or citation key collisions: colliding citation keys are
// re-uniquified, and matching active papers are recorded as suspected duplicates
// (spec.md §6.3).
func (s *Store) RestorePaper(ctx context.Context, id string) (RestoreResult, error) {
	var (
		res       RestoreResult
		notifyIDs []string
	)
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		res, notifyIDs, txErr = RestorePaperTx(ctx, tx, s.nowMilli(), id)
		return txErr
	})
	if err != nil {
		return RestoreResult{}, err
	}

	s.notifyPapersChanged(notifyIDs...)
	return res, nil
}

// RestorePaperTx restores a soft-deleted paper from trash inside an existing
// transaction, returning the restore result and IDs whose state changed.
func RestorePaperTx(ctx context.Context, tx *sql.Tx, nowMilli int64, id string) (RestoreResult, []string, error) {
	if id == "" {
		return RestoreResult{}, nil, fmt.Errorf("%w: empty paper id", ErrInvalidInput)
	}

	cur, err := loadFullPaper(ctx, tx, `WHERE p.id = ?`, id)
	if err != nil {
		return RestoreResult{}, nil, err
	}
	if cur.DeletedAt == nil {
		return RestoreResult{Paper: cur}, nil, nil
	}

	var (
		res       RestoreResult
		notifyIDs []string
	)

	// Ensure citation_key does not collide with active papers' unique index.
	if cur.CitationKey != "" {
		exists, err := citationKeyExistsTx(ctx, tx, cur.CitationKey, cur.ID)
		if err != nil {
			return RestoreResult{}, nil, err
		}
		if exists {
			var lookupErr error
			newKey := cite.Unique(cur.CitationKey, func(cand string) bool {
				taken, err := citationKeyExistsTx(ctx, tx, cand, cur.ID)
				if err != nil {
					lookupErr = err
					return false
				}
				return taken
			})
			if lookupErr != nil {
				return RestoreResult{}, nil, lookupErr
			}
			cur.CitationKey = newKey
			res.CitationKeyReassigned = true
		}
	}

	cur.DeletedAt = nil
	cur.UpdatedAt = nowMilli
	if err := updatePaperRowTx(ctx, tx, &cur); err != nil {
		return RestoreResult{}, nil, err
	}

	// Detect duplicates against existing active papers and mark as suspected duplicates.
	cands, err := findDuplicatesTx(ctx, tx, DuplicateQuery{
		ExcludeID: cur.ID,
		DOI:       cur.DOI,
		ArXivID:   cur.ArXivID,
		Title:     cur.Title,
		Year:      cur.Year,
	})
	if err != nil {
		return RestoreResult{}, nil, err
	}
	if len(cands) > 0 {
		candIDs := make([]string, 0, len(cands))
		for _, c := range cands {
			candIDs = append(candIDs, c.PaperID)
		}
		if err := markSuspectedDuplicatesPairTx(ctx, tx, cur.ID, candIDs); err != nil {
			return RestoreResult{}, nil, err
		}
		res.Duplicates = cands
		notifyIDs = append(notifyIDs, candIDs...)
	}

	if err := syncPaperFTSTx(ctx, tx, cur.ID); err != nil {
		return RestoreResult{}, nil, err
	}
	notifyIDs = append(notifyIDs, cur.ID)

	paper, err := loadFullPaper(ctx, tx, `WHERE p.id = ?`, id)
	if err != nil {
		return RestoreResult{}, nil, err
	}
	res.Paper = paper
	return res, notifyIDs, nil
}

// PurgeExpiredTrash permanently deletes trashed papers whose deleted_at is older
// than retention (defaulting to DefaultTrashRetention = 30 days when <= 0).
// It returns managed attachment paths to be deleted from disk by the files
// package without performing disk deletion itself.
func (s *Store) PurgeExpiredTrash(ctx context.Context, retention time.Duration) (PurgeResult, error) {
	if retention <= 0 {
		retention = DefaultTrashRetention
	}
	cutoff := s.now().Add(-retention).UnixMilli()
	return s.purgeWhere(ctx, `deleted_at IS NOT NULL AND deleted_at <= ?`, cutoff)
}

// PurgeExpiredTrashTx permanently deletes trashed papers older than retention
// inside an existing transaction.
func PurgeExpiredTrashTx(ctx context.Context, tx *sql.Tx, now time.Time, retention time.Duration) (PurgeResult, error) {
	if retention <= 0 {
		retention = DefaultTrashRetention
	}
	cutoff := now.Add(-retention).UnixMilli()
	return purgeWhereTx(ctx, tx, now.UnixMilli(), `deleted_at IS NOT NULL AND deleted_at <= ?`, cutoff)
}

// PurgePaperTx permanently deletes a single trashed paper inside an existing
// transaction. Returns ErrInvalidInput if the paper is not in the trash.
func PurgePaperTx(ctx context.Context, tx *sql.Tx, nowMilli int64, id string) (PurgeResult, error) {
	if id == "" {
		return PurgeResult{}, fmt.Errorf("%w: empty paper id", ErrInvalidInput)
	}
	var deletedAt sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT deleted_at FROM papers WHERE id = ?`, id).Scan(&deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PurgeResult{}, ErrNotFound
	}
	if err != nil {
		return PurgeResult{}, fmt.Errorf("library: inspect paper %s for purge: %w", id, err)
	}
	if !deletedAt.Valid {
		return PurgeResult{}, fmt.Errorf("%w: paper %s must be soft-deleted before purging", ErrInvalidInput, id)
	}
	return purgePaperIDsTx(ctx, tx, []string{id}, nowMilli)
}

// EmptyTrashTx permanently deletes all papers currently in the trash inside an
// existing transaction.
func EmptyTrashTx(ctx context.Context, tx *sql.Tx, nowMilli int64) (PurgeResult, error) {
	return purgeWhereTx(ctx, tx, nowMilli, `deleted_at IS NOT NULL`)
}

func (s *Store) purgeWhere(ctx context.Context, where string, args ...any) (PurgeResult, error) {
	var res PurgeResult
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		res, txErr = purgeWhereTx(ctx, tx, s.nowMilli(), where, args...)
		return txErr
	})
	if err != nil {
		return PurgeResult{}, err
	}
	s.notifyPapersChanged(res.PurgedPaperIDs...)
	return res, nil
}

func purgeWhereTx(ctx context.Context, tx *sql.Tx, nowMilli int64, where string, args ...any) (PurgeResult, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM papers WHERE `+where, args...)
	if err != nil {
		return PurgeResult{}, fmt.Errorf("library: find papers to purge: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return PurgeResult{}, fmt.Errorf("library: scan purge paper id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return PurgeResult{}, fmt.Errorf("library: iterate purge paper ids: %w", err)
	}
	if err := rows.Close(); err != nil {
		return PurgeResult{}, fmt.Errorf("library: close purge paper rows: %w", err)
	}
	if len(ids) == 0 {
		return PurgeResult{}, nil
	}
	return purgePaperIDsTx(ctx, tx, ids, nowMilli)
}

const purgeChunkSize = 500

func purgePaperIDsTx(ctx context.Context, tx *sql.Tx, paperIDs []string, now int64) (PurgeResult, error) {
	res := PurgeResult{PurgedPaperIDs: append([]string(nil), paperIDs...)}

	// Collect managed attachments in bounded chunks inside the same transaction
	// so large purges never hit SQLite's bind-variable limit. Only 'managed'
	// attachments live in the library directory and are eligible for disk
	// deletion; 'linked' attachments point to external user files.
	for start := 0; start < len(paperIDs); start += purgeChunkSize {
		end := min(start+purgeChunkSize, len(paperIDs))
		chunk := paperIDs[start:end]
		inClause, args := IDInClause("paper_id", chunk)
		rows, err := tx.QueryContext(ctx, `
			SELECT id, paper_id, path, sha256
			FROM attachments
			WHERE `+inClause+` AND link_mode = ?
			ORDER BY added_at ASC, id ASC
		`, append(args, model.LinkManaged)...)
		if err != nil {
			return PurgeResult{}, fmt.Errorf("library: collect managed attachments for purge: %w", err)
		}
		for rows.Next() {
			var pa PurgedAttachment
			if err := rows.Scan(&pa.AttachmentID, &pa.PaperID, &pa.Path, &pa.SHA256); err != nil {
				_ = rows.Close()
				return PurgeResult{}, fmt.Errorf("library: scan purged attachment: %w", err)
			}
			res.ManagedAttachments = append(res.ManagedAttachments, pa)
			res.AttachmentPaths = append(res.AttachmentPaths, pa.Path)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return PurgeResult{}, fmt.Errorf("library: iterate purged attachments: %w", err)
		}
		if err := rows.Close(); err != nil {
			return PurgeResult{}, fmt.Errorf("library: close purged attachments: %w", err)
		}
	}

	// attachments.path is globally UNIQUE, so no other paper row can reference
	// the same path; flush-time isManagedPathReferenced remains the filesystem
	// safety check for case-insensitive / hardlink collisions.
	for _, pa := range res.ManagedAttachments {
		if pa.Path == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO pending_file_deletes(rel_path, created_at)
			VALUES (?, ?)
			ON CONFLICT(rel_path) DO NOTHING
		`, pa.Path, now); err != nil {
			return PurgeResult{}, fmt.Errorf("library: queue pending delete %q: %w", pa.Path, err)
		}
	}

	if err := hardDeletePapersTx(ctx, tx, paperIDs); err != nil {
		return PurgeResult{}, err
	}
	return res, nil
}

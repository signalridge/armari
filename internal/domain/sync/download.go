package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/model"
)

// DownloadAttachment fetches an on-demand attachment (state='remote') from
// remoteID, verifies its SHA-256 digest against the database record, updates
// state='ok', and enqueues it for processing if an Enqueuer is configured.
func (e *Engine) DownloadAttachment(ctx context.Context, remoteID, attachmentID string) error {
	rMu := e.remoteLock(remoteID)
	rMu.Lock()
	defer rMu.Unlock()

	if err := e.replayJournalWithRootLock(ctx, remoteID); err != nil {
		return fmt.Errorf("replay pending materialization journal: %w", err)
	}

	remote, err := e.GetRemote(ctx, remoteID)
	if err != nil {
		return err
	}
	if e.privacyCheck != nil {
		if err := e.privacyCheck(ctx, remote.URL); err != nil {
			return err
		}
	}

	var paperID, relPath, expectedSHA, linkMode, initialState string
	var expectedSize int64
	var paperPrivate int
	err = e.db.Reader().QueryRowContext(ctx, `
		SELECT a.paper_id, a.path, a.sha256, a.size, a.link_mode, a.state, p.private
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		WHERE a.id = ?
	`, attachmentID).Scan(&paperID, &relPath, &expectedSHA, &expectedSize, &linkMode, &initialState, &paperPrivate)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("sync: attachment %s not found", attachmentID)
	}
	if err != nil {
		return fmt.Errorf("query attachment %s: %w", attachmentID, err)
	}
	if paperPrivate != 0 && !remote.Options.IncludePrivate {
		return ErrPrivatePaperBlocked
	}
	if linkMode != model.LinkManaged {
		return fmt.Errorf("%w: attachment %s is %s, not managed", ErrInvalidInput, attachmentID, linkMode)
	}
	normRel, err := ValidateSyncRelPath(relPath)
	if err != nil {
		return fmt.Errorf("%w: invalid attachment path for %s: %v", ErrInvalidInput, attachmentID, err)
	}
	expectedSHA = strings.ToLower(strings.TrimSpace(expectedSHA))
	if initialState == model.StateOK {
		unlockRoot := e.rlockLibraryRoot()
		rootErr := e.verifyActiveLibraryRoot(ctx)
		alreadyOK := false
		if rootErr == nil {
			if libRoot, oErr := os.OpenRoot(e.libraryDir); oErr == nil {
				if isPtr, pErr := fileIsLFSPointerInRoot(libRoot, normRel); pErr == nil && !isPtr {
					if diskSHA, _, hErr := fileSHA256AndSizeInRoot(libRoot, normRel); hErr == nil && (expectedSHA == "" || strings.EqualFold(diskSHA, expectedSHA)) {
						alreadyOK = true
					}
				}
				_ = libRoot.Close()
			}
		}
		unlockRoot()
		if rootErr != nil {
			return rootErr
		}
		if alreadyOK {
			return nil
		}
	}

	creds, err := e.loadCredentials(remote)
	if err != nil {
		return err
	}

	stateDir := e.stateDir(remote.ID)
	dlUUID, err := uuid.NewV7()
	if err != nil {
		return err
	}
	stageDir := filepath.Join(stateDir, "staging", "dl-"+dlUUID.String())
	stagedDst, err := SafeJoinUnderRoot(stageDir, normRel)
	if err != nil {
		return fmt.Errorf("%w: invalid staged path for %s: %v", ErrInvalidInput, attachmentID, err)
	}
	if err := os.MkdirAll(filepath.Dir(stagedDst), 0o755); err != nil {
		return err
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageDir)
		}
	}()

	be, err := e.backend(remote.Kind)
	if err != nil {
		return err
	}
	if err := be.FetchAttachment(ctx, e.host(), remote, creds, normRel, expectedSHA, stagedDst); err != nil {
		return err
	}

	isPtr, err := FileIsLFSPointer(stagedDst)
	if err != nil {
		return fmt.Errorf("stat downloaded attachment: %w", err)
	}
	if isPtr {
		return fmt.Errorf("sync: attachment %s is still an LFS pointer after download", normRel)
	}
	gotSHA, gotSize, err := FileSHA256AndSize(stagedDst)
	if err != nil {
		return fmt.Errorf("hash downloaded attachment: %w", err)
	}
	if gotSHA != expectedSHA {
		return fmt.Errorf("sync: attachment %s sha256 mismatch: got %s, want %s", normRel, gotSHA, expectedSHA)
	}
	if expectedSize > 0 && gotSize != expectedSize {
		return fmt.Errorf("sync: attachment %s size mismatch: got %d, want %d", normRel, gotSize, expectedSize)
	}
	info, err := os.Stat(stagedDst)
	if err != nil {
		return err
	}
	mtime := info.ModTime().UTC().UnixMilli()

	// H4: Follow the exact same staged-journal protocol as Sync:
	// NEVER write to libraryDir before SQLite commits; set KnownOldSHA256="" so
	// any pre-existing unindexed/colliding local file at normRel whose SHA differs
	// from gotSHA is preserved via conflict-rename rather than overwritten.
	plan := MaterializationPlan{
		Revision: "dl-" + dlUUID.String(),
		Copies: []MaterializationCopy{{
			TargetRel:      normRel,
			StagedRel:      normRel,
			ExpectedSHA256: gotSHA,
		}},
	}
	if err := PersistPlanToStageDir(stageDir, plan); err != nil {
		return err
	}
	if err := e.hitDownloadPhase("before_download_commit"); err != nil {
		return err
	}

	unlockRoot := e.rlockLibraryRoot()
	defer unlockRoot()
	if err := e.verifyActiveLibraryRoot(ctx); err != nil {
		return err
	}

	nowMS := e.nowMS()
	if err := e.db.WithTx(ctx, func(tx *sql.Tx) error {
		// J1: Compare-and-swap inside the write transaction. If the attachment
		// was replaced, renamed, deleted, or its paper became private while the
		// download was in flight, RowsAffected == 0 aborts cleanly with zero
		// journal entry and zero mutation to libraryDir.
		res, err := tx.ExecContext(ctx, `
			UPDATE attachments
			SET state = 'ok', mtime = ?
			WHERE id = ?
			  AND paper_id = ?
			  AND state = ?
			  AND link_mode = 'managed'
			  AND path = ?
			  AND LOWER(TRIM(sha256)) = ?
			  AND EXISTS (
				SELECT 1 FROM papers p
				WHERE p.id = attachments.paper_id
				  AND (? = 1 OR p.private = 0)
			  )
		`, mtime, attachmentID, paperID, initialState, relPath, expectedSHA, BoolToInt(remote.Options.IncludePrivate))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrRevisionConflict
		}
		if e.enqueuer != nil {
			if err := e.enqueuer.EnqueueAttachment(ctx, tx, paperID, attachmentID); err != nil {
				return err
			}
		}
		return WriteMaterializationJournalTx(ctx, tx, remote.ID, stageDir, plan, nowMS)
	}); err != nil {
		return err
	}
	cleanupStage = false

	if err := e.hitDownloadPhase("after_download_commit_before_materialize"); err != nil {
		return err
	}
	return ReplayMaterializationJournal(ctx, e.db, remote.ID, e.libraryDir)
}

// DownloadCollectionAttachments downloads all on-demand (state='remote') managed
// attachments belonging to collectionID (and its descendant collections when
// recursive is true), verifying SHA-256 and enqueuing each for processing (spec.md §19.5).
func (e *Engine) DownloadCollectionAttachments(ctx context.Context, remoteID, collectionID string, recursive bool) (CollectionDownloadResult, error) {
	res := CollectionDownloadResult{
		CollectionID:  collectionID,
		AttachmentIDs: []string{},
	}
	if strings.TrimSpace(collectionID) == "" {
		return res, errors.New("sync: collection ID is required")
	}

	// Resolve target remote before querying so include_private and outbound policy
	// are enforced before touching any private paper or network endpoint (#5).
	targetRemoteID := strings.TrimSpace(remoteID)
	var targetRemote Remote
	if targetRemoteID == "" {
		remotes, err := e.ListRemotes(ctx)
		if err != nil {
			return res, err
		}
		for _, r := range remotes {
			if r.Enabled {
				targetRemote = r
				targetRemoteID = r.ID
				break
			}
		}
		if targetRemoteID == "" {
			return res, errors.New("sync: no enabled remote available")
		}
	} else {
		var err error
		targetRemote, err = e.GetRemote(ctx, targetRemoteID)
		if err != nil {
			return res, err
		}
	}
	if e.privacyCheck != nil {
		if err := e.privacyCheck(ctx, targetRemote.URL); err != nil {
			return res, err
		}
	}

	var query string
	if recursive {
		query = `
			WITH RECURSIVE subcols(id) AS (
				SELECT id FROM collections WHERE id = ?
				UNION
				SELECT c.id FROM collections c JOIN subcols s ON c.parent_id = s.id
			)
			SELECT DISTINCT a.id, a.state
			FROM attachments a
			JOIN papers p ON p.id = a.paper_id
			JOIN collection_papers cp ON cp.paper_id = p.id
			WHERE cp.collection_id IN (SELECT id FROM subcols)
			  AND p.deleted_at IS NULL
			  AND (? = 1 OR p.private = 0)
			  AND a.link_mode = 'managed'
			ORDER BY a.id
		`
	} else {
		query = `
			SELECT DISTINCT a.id, a.state
			FROM attachments a
			JOIN papers p ON p.id = a.paper_id
			JOIN collection_papers cp ON cp.paper_id = p.id
			WHERE cp.collection_id = ?
			  AND p.deleted_at IS NULL
			  AND (? = 1 OR p.private = 0)
			  AND a.link_mode = 'managed'
			ORDER BY a.id
		`
	}
	rows, err := e.db.Reader().QueryContext(ctx, query, collectionID, BoolToInt(targetRemote.Options.IncludePrivate))
	if err != nil {
		return res, fmt.Errorf("query collection attachments: %w", err)
	}
	type attItem struct {
		id    string
		state string
	}
	var items []attItem
	for rows.Next() {
		var it attItem
		if err := rows.Scan(&it.id, &it.state); err != nil {
			rows.Close()
			return res, err
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}

	for _, it := range items {
		if it.state != model.StateRemote {
			res.Skipped++
			continue
		}
		if err := e.DownloadAttachment(ctx, targetRemoteID, it.id); err != nil {
			res.Failed++
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", it.id, err))
			continue
		}
		res.Downloaded++
		res.AttachmentIDs = append(res.AttachmentIDs, it.id)
	}
	return res, nil
}

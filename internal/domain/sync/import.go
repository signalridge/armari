package sync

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

	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/model"
)

// ImportOptions configures writing a SyncDirSnapshot back to SQLite.
type ImportOptions struct {
	LibraryDir            string
	RemoteID              string
	IncludePrivate        bool
	PruneMissing          bool
	Conflicts             []SyncConflict
	Enqueuer              PipelineEnqueuer
	GitImportedRev        string
	ExpectedPaperVersions map[string]PaperVersionSig
	ExpectedGlobalsSig    string
	PostImportTx          func(tx *sql.Tx) error
	PostImportPlanTx      func(tx *sql.Tx, removedManaged []MaterializationRemoveFile, prunedPaperIDs []string, skippedPlanPapers, occSkippedPapers map[string]bool) error
	DeferDiskCleanup      bool
	DeferPrivateStripIDs  map[string]bool   // remote-private transition paper IDs kept locally until push succeeds
	StagedManagedFiles    map[string]string // relPath -> abs staged path (moved into LibraryDir after tx commit)
	RemoteOnlyManaged     map[string]bool   // relPath -> true if post-commit checkout leaves it remote/unmaterialized
	OnChunksEvicted       func(chunkIDs []int64)
}

// ImportReport summarizes an Import run.
type ImportReport struct {
	ImportedPapers int
	// ChangedPaperIDs names every paper the import wrote (sorted), including
	// papers touched only through tags, so callers can publish precise events.
	ChangedPaperIDs      []string
	DeletedPapers        int
	SkippedPapers        int
	ConflictsRecorded    int
	EnqueuedFiles        int
	EvictedChunkIDs      []int64
	PostImportVersions   map[string]PaperVersionSig
	PostImportGlobalsSig string
}

// Import applies snap (and any merge conflicts) to db inside a single SQLite
// transaction (spec.md §19.6).
func Import(ctx context.Context, db *sql.DB, snap *SyncDirSnapshot, opts ImportOptions) (*ImportReport, error) {
	if db == nil {
		return nil, errors.New("sync: database handle is required for import")
	}
	if snap == nil {
		return &ImportReport{}, nil
	}
	if opts.LibraryDir == "" {
		return nil, errors.New("sync: library directory is required for import")
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin import tx: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	report := &ImportReport{}

	// L1: Verify ExpectedGlobalsSig and capture all OCC / private-paper read
	// snapshots BEFORE the very first write in the transaction so ON DELETE
	// CASCADE from importCollections/importTags cannot mask concurrent in-app
	// edits or trigger spurious paper OCC skips on legitimate remote tag/folder
	// deletions.
	if opts.ExpectedGlobalsSig != "" {
		curGlobalsSig, gErr := CaptureGlobalsFingerprint(ctx, tx)
		if gErr != nil {
			return nil, fmt.Errorf("verify globals fingerprint before import: %w", gErr)
		}
		if curGlobalsSig != opts.ExpectedGlobalsSig {
			return nil, ErrRevisionConflict
		}
	}

	// Optimistic concurrency against concurrent in-app writers (G3/L1):
	// if ExpectedPaperVersions was captured at Export time, verify each paper's
	// current DB version inside the write tx BEFORE any write. Any paper that
	// was created, modified, or deleted in-app during Sync is skipped and left
	// untouched for the next Sync cycle.
	occSkippedPapers := make(map[string]bool)
	if opts.ExpectedPaperVersions != nil {
		curVersions, vErr := CapturePaperVersionSnapshot(ctx, tx)
		if vErr != nil {
			return nil, fmt.Errorf("verify paper versions before import: %w", vErr)
		}
		for pid := range snap.Papers {
			exp, wasExp := opts.ExpectedPaperVersions[pid]
			cur, existsNow := curVersions[pid]
			if wasExp != existsNow || (wasExp && existsNow && exp != cur) {
				occSkippedPapers[pid] = true
			}
		}
		for pid, cur := range curVersions {
			if _, inSnap := snap.Papers[pid]; inSnap {
				continue
			}
			exp, wasExp := opts.ExpectedPaperVersions[pid]
			if !wasExp || exp != cur {
				occSkippedPapers[pid] = true
			}
		}
		report.SkippedPapers = len(occSkippedPapers)
	}

	// Defense-in-depth for H5 + J3: when IncludePrivate=false, exclude BOTH
	// locally private=1 papers AND incoming snapshot bundles marked private=true
	// from SQLite import and MaterializationPlan.
	privateSkippedPapers := make(map[string]bool)
	if !opts.IncludePrivate {
		pMap, pErr := QueryLocalPrivatePaperIDs(ctx, tx)
		if pErr != nil {
			return nil, fmt.Errorf("query private papers before import: %w", pErr)
		}
		for pid := range pMap {
			privateSkippedPapers[pid] = true
		}
		for pid, bundle := range snap.Papers {
			if bundle != nil && bundle.Paper.Private {
				privateSkippedPapers[pid] = true
			}
		}
	}
	skippedPlanPapers := make(map[string]bool, len(occSkippedPapers)+len(privateSkippedPapers)+len(opts.DeferPrivateStripIDs))
	for pid := range occSkippedPapers {
		skippedPlanPapers[pid] = true
	}
	for pid := range privateSkippedPapers {
		skippedPlanPapers[pid] = true
	}
	for pid := range opts.DeferPrivateStripIDs {
		skippedPlanPapers[pid] = true
	}

	if snap.Meta.LibraryID != "" {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO meta (key, value) VALUES ('sync_library_id', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			snap.Meta.LibraryID,
		); err != nil {
			return nil, fmt.Errorf("upsert sync_library_id: %w", err)
		}
	}

	if err := importCollections(ctx, tx, snap.Collections, opts.IncludePrivate); err != nil {
		return nil, fmt.Errorf("import collections: %w", err)
	}
	renamedTagIDs, deletedTagPaperIDs, err := importTags(ctx, tx, snap.Tags, opts.IncludePrivate)
	if err != nil {
		return nil, fmt.Errorf("import tags: %w", err)
	}
	if err := importSmartFilters(ctx, tx, snap.SmartFilters); err != nil {
		return nil, fmt.Errorf("import smart_filters: %w", err)
	}
	if err := importExtractionSchemas(ctx, tx, snap.ExtractionSchemas); err != nil {
		return nil, fmt.Errorf("import extraction_schemas: %w", err)
	}

	var nextSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM papers`).Scan(&nextSeq); err != nil {
		return nil, fmt.Errorf("query max paper seq: %w", err)
	}

	// Build tag name lookup for FTS indexing.
	tagNameByID := make(map[string]string, len(snap.Tags))
	for _, t := range snap.Tags {
		tagNameByID[t.ID] = t.Name
	}
	colExists := make(map[string]bool, len(snap.Collections))
	for _, c := range snap.Collections {
		colExists[c.ID] = true
	}

	// Park citation_key on active papers whose key is changing, being soft-deleted,
	// or being pruned so valid reassignments/swaps across papers never collide
	// mid-loop against papers_citekey UNIQUE index (#4).
	if err := parkChangingCitationKeysTx(ctx, tx, snap.Papers, skippedPlanPapers, opts); err != nil {
		return nil, fmt.Errorf("park changing citation keys: %w", err)
	}

	importedPapers := make(map[string]bool)
	var removedAttachmentManaged []MaterializationRemoveFile
	var evictedChunkIDs []int64
	for _, pid := range SortedMapKeys(snap.Papers) {
		if skippedPlanPapers[pid] {
			continue
		}
		bundle := snap.Papers[pid]
		changed, enqueued, err := importOnePaper(ctx, tx, bundle, opts, &nextSeq, tagNameByID, colExists, &removedAttachmentManaged, &evictedChunkIDs)
		if err != nil {
			return nil, fmt.Errorf("import paper %s: %w", pid, err)
		}
		if changed {
			report.ImportedPapers++
			importedPapers[pid] = true
		}
		report.EnqueuedFiles += enqueued
	}

	var prunedManaged []MaterializationRemoveFile
	var prunedPaperIDs []string
	if opts.PruneMissing {
		pruned, managedFiles, paperIDs, prunedChunks, err := pruneMissingPapers(ctx, tx, snap.Papers, skippedPlanPapers, opts.IncludePrivate)
		if err != nil {
			return nil, fmt.Errorf("prune missing papers: %w", err)
		}
		report.DeletedPapers = pruned
		prunedManaged = managedFiles
		prunedPaperIDs = paperIDs
		evictedChunkIDs = append(evictedChunkIDs, prunedChunks...)
	}

	for _, pid := range deletedTagPaperIDs {
		if importedPapers[pid] {
			continue
		}
		if err := RefreshPaperFTSTx(ctx, tx, pid); err != nil {
			return nil, fmt.Errorf("refresh paper_fts for deleted tag on %s: %w", pid, err)
		}
		importedPapers[pid] = true
	}

	if len(renamedTagIDs) > 0 {
		if err := refreshFTSForRenamedTagsTx(ctx, tx, renamedTagIDs, importedPapers); err != nil {
			return nil, fmt.Errorf("refresh paper_fts for renamed tags: %w", err)
		}
	}

	if opts.RemoteID != "" && len(opts.Conflicts) > 0 {
		for _, c := range opts.Conflicts {
			if c.Entity == "paper" && skippedPlanPapers[c.EntityID] {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sync_conflicts (remote_id, entity, entity_id, field, kept, discarded, discarded_from, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			`, opts.RemoteID, c.Entity, c.EntityID, c.Field, NullIfEmpty(c.Kept), NullIfEmpty(c.Discarded), c.DiscardedFrom, c.CreatedAt); err != nil {
				return nil, fmt.Errorf("insert sync_conflict: %w", err)
			}
			report.ConflictsRecorded++
		}
	}

	// Only advance GitImportedRev when every non-private paper in the commit was
	// imported cleanly; if any paper was skipped due to a concurrent in-app edit,
	// keep the prior base revision so the next Sync cleanly 3-way-merges it.
	if opts.GitImportedRev != "" && len(occSkippedPapers) == 0 {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			MetaKeyGitImportedRev(opts.RemoteID), opts.GitImportedRev,
		); err != nil {
			return nil, fmt.Errorf("upsert %s: %w", MetaKeyGitImportedRev(opts.RemoteID), err)
		}
	}

	allRemovedManaged := DedupeRemoveFiles(append(prunedManaged, removedAttachmentManaged...))

	if opts.PostImportPlanTx != nil {
		if err := opts.PostImportPlanTx(tx, allRemovedManaged, prunedPaperIDs, skippedPlanPapers, occSkippedPapers); err != nil {
			return nil, err
		}
	}

	if opts.PostImportTx != nil {
		if err := opts.PostImportTx(tx); err != nil {
			return nil, err
		}
	}

	postVersions, err := CapturePaperVersionSnapshot(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("capture post-import paper versions: %w", err)
	}
	report.PostImportVersions = postVersions
	postGlobalsSig, err := CaptureGlobalsFingerprint(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("capture post-import globals fingerprint: %w", err)
	}
	report.PostImportGlobalsSig = postGlobalsSig

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit import tx: %w", err)
	}
	tx = nil

	evictedChunkIDs = dedupeInt64s(evictedChunkIDs)
	report.EvictedChunkIDs = evictedChunkIDs
	if opts.OnChunksEvicted != nil && len(evictedChunkIDs) > 0 {
		opts.OnChunksEvicted(evictedChunkIDs)
	}

	// After the DB transaction commits, remove managed attachment files and empty
	// paper directories unless the caller persisted them into the durable
	// materialization journal (DeferDiskCleanup).
	if !opts.DeferDiskCleanup {
		cleanupManagedFilesOnDisk(opts.LibraryDir, allRemovedManaged, prunedPaperIDs)
	}
	report.ChangedPaperIDs = SortedMapKeys(importedPapers)
	return report, nil
}

func parkChangingCitationKeysTx(ctx context.Context, tx *sql.Tx, snapPapers map[string]*SyncPaperBundle, skippedPapers map[string]bool, opts ImportOptions) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, citation_key, private FROM papers WHERE citation_key IS NOT NULL AND deleted_at IS NULL`)
	if err != nil {
		return err
	}
	var toPark []string
	for rows.Next() {
		var id, curKey string
		var priv int
		if err := rows.Scan(&id, &curKey, &priv); err != nil {
			_ = rows.Close()
			return err
		}
		if skippedPapers[id] {
			continue
		}
		if priv == 1 && !opts.IncludePrivate {
			continue
		}
		bundle, inSnap := snapPapers[id]
		if !inSnap {
			if opts.PruneMissing {
				toPark = append(toPark, id)
			}
			continue
		}
		if bundle == nil {
			continue
		}
		if bundle.Paper.DeletedAt != nil || strings.TrimSpace(bundle.Paper.CitationKey) != strings.TrimSpace(curKey) {
			toPark = append(toPark, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	for _, id := range toPark {
		if _, err := tx.ExecContext(ctx, `UPDATE papers SET citation_key = NULL WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return nil
}

func allocateUniqueCitationKeyTx(ctx context.Context, tx *sql.Tx, baseKey string) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT citation_key FROM papers WHERE citation_key IS NOT NULL AND deleted_at IS NULL`)
	if err != nil {
		return "", err
	}
	used := make(map[string]bool)
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			_ = rows.Close()
			return "", err
		}
		used[strings.TrimSpace(k)] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return "", err
	}
	_ = rows.Close()
	return allocateUniqueCitationKey(baseKey, used), nil
}

func importOnePaper(
	ctx context.Context,
	tx *sql.Tx,
	bundle *SyncPaperBundle,
	opts ImportOptions,
	nextSeq *int64,
	tagNameByID map[string]string,
	colExists map[string]bool,
	removedManaged *[]MaterializationRemoveFile,
	evictedChunkIDs *[]int64,
) (changed bool, enqueued int, err error) {
	p := bundle.Paper
	if p.ID == "" {
		return false, 0, nil
	}
	if err := ValidateSyncID(p.ID); err != nil {
		return false, 0, err
	}
	for _, n := range bundle.Notes {
		if err := ValidateSyncID(n.ID); err != nil {
			return false, 0, fmt.Errorf("invalid note id for paper %s: %w", p.ID, err)
		}
	}

	var existingSeq int64
	var existingPrivate int
	var exists bool
	err = tx.QueryRowContext(ctx, `SELECT seq, private FROM papers WHERE id = ?`, p.ID).Scan(&existingSeq, &existingPrivate)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		exists = false
	case err != nil:
		return false, 0, err
	default:
		exists = true
	}

	if !opts.IncludePrivate && (p.Private || (exists && existingPrivate == 1)) {
		return false, 0, nil
	}

	if !exists {
		existingSeq = *nextSeq
		*nextSeq++
	}

	existingAtts, err := loadExistingAttachmentsTx(ctx, tx, p.ID)
	if err != nil {
		return false, 0, err
	}

	// Compute desired attachment paths and disk states before writing.
	// Linked attachments preserve the originating device's valid local absolute path;
	// on peers where the file does not exist locally, scope missing paths by
	// attachment ID so duplicate basenames across papers never collide on UNIQUE(path).
	desiredPaths := make(map[string]string, len(p.Attachments))
	desiredStates := make(map[string]string, len(p.Attachments))
	desiredMTimes := make(map[string]int64, len(p.Attachments))
	for _, att := range p.Attachments {
		attPath := att.Path
		if att.LinkMode == model.LinkManaged && strings.TrimSpace(attPath) != "" {
			normManaged, err := ValidateSyncRelPath(attPath)
			if err != nil {
				return false, 0, fmt.Errorf("attachment %s: %w", att.ID, err)
			}
			attPath = normManaged
		}
		if att.LinkMode == model.LinkLinked {
			preservedLocal := false
			base := linkedAttachmentBaseName(att.Path, att.ID)
			if prev, ok := existingAtts[att.ID]; ok && prev.linkMode == model.LinkLinked && filepath.IsAbs(prev.path) {
				if filepath.Base(prev.path) == base {
					attPath = prev.path
					preservedLocal = true
				}
			}
			if !preservedLocal {
				attPath = "__linked_missing/" + att.ID + "/" + base
			}
		}
		desiredPaths[att.ID] = attPath
		resolvedAtt := att
		resolvedAtt.Path = attPath
		var st string
		var mt int64
		normPath := filepath.ToSlash(strings.TrimSpace(attPath))
		if resolvedAtt.LinkMode == model.LinkManaged {
			if stagedPath, ok := opts.StagedManagedFiles[normPath]; ok {
				st, mt = resolveAttachmentDiskStateAtPath(stagedPath, resolvedAtt)
			} else {
				diskSt, diskMT := resolveAttachmentDiskState(opts.LibraryDir, resolvedAtt)
				if diskSt == model.StateOK {
					// G5: Never downgrade a verified on-disk file to 'remote'.
					st, mt = model.StateOK, diskMT
				} else if opts.RemoteOnlyManaged[normPath] {
					st, mt = model.StateRemote, resolvedAtt.AddedAt
				} else {
					st, mt = diskSt, diskMT
				}
			}
		} else {
			st, mt = resolveAttachmentDiskState(opts.LibraryDir, resolvedAtt)
		}
		desiredStates[att.ID] = st
		desiredMTimes[att.ID] = mt
	}

	// Check if anything actually differs from current DB state (including attachment state).
	if exists {
		curBundle, err := loadBundleFromTx(ctx, tx, p.ID)
		if err != nil {
			return false, 0, err
		}
		curStates := make(map[string]string, len(existingAtts))
		for id, info := range existingAtts {
			curStates[id] = info.state
		}
		if bundlesEqual(curBundle, bundle) && stringMapsEqual(curStates, desiredStates) {
			return false, 0, nil
		}
	}

	// Guard papers_citekey UNIQUE index (citation_key IS NOT NULL AND deleted_at IS NULL).
	// After parkChangingCitationKeysTx, a remaining collision can only come from an
	// unsynced local private=1 paper (or unmerged legacy duplicate); deterministically
	// suffix rather than silently blanking the key (#4).
	citeKey := p.CitationKey
	if citeKey != "" && p.DeletedAt == nil {
		var holderID string
		err := tx.QueryRowContext(ctx,
			`SELECT id FROM papers WHERE citation_key = ? AND deleted_at IS NULL AND id <> ?`,
			citeKey, p.ID,
		).Scan(&holderID)
		if err == nil {
			disambig, derr := allocateUniqueCitationKeyTx(ctx, tx, citeKey)
			if derr != nil {
				return false, 0, derr
			}
			citeKey = disambig
		} else if !errors.Is(err, sql.ErrNoRows) {
			return false, 0, err
		}
	}

	filteredExtra := filterSyncExtra(p.Extra)
	if exists {
		var curExtraRaw string
		if err := tx.QueryRowContext(ctx, `SELECT extra FROM papers WHERE id = ?`, p.ID).Scan(&curExtraRaw); err == nil && curExtraRaw != "" && curExtraRaw != "{}" {
			var curExtra map[string]any
			if err := decodeJSONUseNumber([]byte(curExtraRaw), &curExtra); err == nil {
				for k, v := range curExtra {
					if !isSyncAllowedExtraKey(k) {
						if filteredExtra == nil {
							filteredExtra = make(map[string]any)
						}
						filteredExtra[k] = v
					}
				}
			}
		}
	}
	extraJSON := "{}"
	if len(filteredExtra) > 0 {
		if s, err := canonicalJSONString(filteredExtra); err == nil {
			extraJSON = s
		}
	}
	sourcesJSON := "{}"
	if len(p.FieldSources) > 0 {
		if s, err := canonicalJSONString(p.FieldSources); err == nil {
			sourcesJSON = s
		}
	}

	var yearVal sql.NullInt64
	if p.Year != nil {
		yearVal = sql.NullInt64{Int64: int64(*p.Year), Valid: true}
	}
	var deletedVal sql.NullInt64
	if p.DeletedAt != nil {
		deletedVal = sql.NullInt64{Int64: *p.DeletedAt, Valid: true}
	}

	status := p.Status
	if status == "" {
		status = model.StatusDraft
	}
	pType := p.Type
	if pType == "" {
		pType = "article"
	}
	readStatus := p.ReadStatus
	if readStatus == "" {
		readStatus = model.ReadUnread
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO papers (
			id, seq, status, type, title, abstract, year, date, venue, venue_short,
			volume, issue, pages, publisher, doi, arxiv_id, pmid, url, language,
			citation_key, rating, flagged, private, read_status, extra, field_sources,
			added_at, updated_at, deleted_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			status = excluded.status,
			type = excluded.type,
			title = excluded.title,
			abstract = excluded.abstract,
			year = excluded.year,
			date = excluded.date,
			venue = excluded.venue,
			venue_short = excluded.venue_short,
			volume = excluded.volume,
			issue = excluded.issue,
			pages = excluded.pages,
			publisher = excluded.publisher,
			doi = excluded.doi,
			arxiv_id = excluded.arxiv_id,
			pmid = excluded.pmid,
			url = excluded.url,
			language = excluded.language,
			citation_key = excluded.citation_key,
			rating = excluded.rating,
			flagged = excluded.flagged,
			private = excluded.private,
			read_status = excluded.read_status,
			extra = excluded.extra,
			field_sources = excluded.field_sources,
			added_at = excluded.added_at,
			updated_at = excluded.updated_at,
			deleted_at = excluded.deleted_at
		WHERE (? = 1 OR papers.private = 0)
	`,
		p.ID, existingSeq, status, pType, p.Title, p.Abstract, yearVal, NullIfEmpty(p.Date),
		p.Venue, p.VenueShort, NullIfEmpty(p.Volume), NullIfEmpty(p.Issue), NullIfEmpty(p.Pages),
		NullIfEmpty(p.Publisher), NullIfEmpty(p.DOI), NullIfEmpty(p.ArXivID), NullIfEmpty(p.PMID),
		NullIfEmpty(p.URL), NullIfEmpty(p.Language), NullIfEmpty(citeKey),
		p.Rating, BoolToInt(p.Flagged), BoolToInt(p.Private), readStatus, extraJSON, sourcesJSON,
		p.AddedAt, p.UpdatedAt, deletedVal, BoolToInt(opts.IncludePrivate),
	)
	if err != nil {
		return false, 0, fmt.Errorf("upsert paper: %w", err)
	}
	if n, rErr := res.RowsAffected(); rErr != nil {
		return false, 0, fmt.Errorf("check paper upsert rows affected: %w", rErr)
	} else if n == 0 {
		return false, 0, nil
	}

	// Creators & paper_creators.
	if _, err := tx.ExecContext(ctx, `DELETE FROM paper_creators WHERE paper_id = ?`, p.ID); err != nil {
		return false, 0, err
	}
	posByRole := make(map[string]int)
	var creatorNames []string
	for _, c := range p.Creators {
		if c.ID == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO creators (id, family, given, literal, orcid)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				family = excluded.family,
				given = excluded.given,
				literal = excluded.literal,
				orcid = excluded.orcid
		`, c.ID, c.Family, c.Given, NullIfEmpty(c.Literal), NullIfEmpty(c.ORCID)); err != nil {
			return false, 0, fmt.Errorf("upsert creator %s: %w", c.ID, err)
		}
		role := c.Role
		if role == "" {
			role = "author"
		}
		pos := posByRole[role]
		posByRole[role] = pos + 1
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO paper_creators (paper_id, creator_id, role, position) VALUES (?, ?, ?, ?)
		`, p.ID, c.ID, role, pos); err != nil {
			return false, 0, fmt.Errorf("insert paper_creator: %w", err)
		}
		if c.Literal != "" {
			creatorNames = append(creatorNames, c.Literal)
		} else {
			creatorNames = append(creatorNames, strings.TrimSpace(c.Given+" "+c.Family))
		}
	}

	// paper_tags.
	if _, err := tx.ExecContext(ctx, `DELETE FROM paper_tags WHERE paper_id = ?`, p.ID); err != nil {
		return false, 0, err
	}
	var tagNames []string
	for _, tr := range p.Tags {
		src := tr.Source
		if src == "" {
			src = "user"
		}
		origin := tr.Origin
		if origin == "" {
			origin = "user"
		}
		// Ensure tag exists in tags table even if paper.json referenced an unknown tag ID.
		if _, ok := tagNameByID[tr.ID]; !ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO paper_tags (paper_id, tag_id, source, origin) VALUES (?, ?, ?, ?)
		`, p.ID, tr.ID, src, origin); err != nil {
			return false, 0, fmt.Errorf("insert paper_tag %s: %w", tr.ID, err)
		}
		tagNames = append(tagNames, tagNameByID[tr.ID])
	}

	// collection_papers.
	if _, err := tx.ExecContext(ctx, `DELETE FROM collection_papers WHERE paper_id = ?`, p.ID); err != nil {
		return false, 0, err
	}
	for _, cid := range p.Collections {
		if !colExists[cid] {
			continue
		}
		origin := p.CollectionOrigins[cid]
		if origin == "" {
			origin = "user"
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO collection_papers (collection_id, paper_id, origin) VALUES (?, ?, ?)
		`, cid, p.ID, origin); err != nil {
			return false, 0, fmt.Errorf("insert collection_paper %s: %w", cid, err)
		}
	}

	// Sync attachments in place (preserving parsed_docs & annotations for surviving IDs).
	desiredAttMap := make(map[string]SyncAttachment, len(p.Attachments))
	desiredPathSet := make(map[string]bool, len(desiredPaths))
	for _, att := range p.Attachments {
		desiredAttMap[att.ID] = att
		if dp := filepath.ToSlash(strings.TrimSpace(desiredPaths[att.ID])); dp != "" {
			desiredPathSet[dp] = true
		}
	}
	for attID, prevInfo := range existingAtts {
		if _, ok := desiredAttMap[attID]; !ok {
			removedIDs, err := deleteChunksFTSOnlyTx(ctx, tx, `attachment_id = ?`, attID)
			if err != nil {
				return false, 0, err
			}
			if evictedChunkIDs != nil && len(removedIDs) > 0 {
				*evictedChunkIDs = append(*evictedChunkIDs, removedIDs...)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE id = ? AND paper_id = ?`, attID, p.ID); err != nil {
				return false, 0, err
			}
			if prevInfo.linkMode == model.LinkManaged && removedManaged != nil {
				norm := filepath.ToSlash(strings.TrimSpace(prevInfo.path))
				if norm != "" && !desiredPathSet[norm] {
					*removedManaged = append(*removedManaged, MaterializationRemoveFile{
						Rel:            norm,
						ExpectedSHA256: prevInfo.sha256,
					})
				}
			}
		}
	}
	// Clear role='main' temporarily on existing attachments for this paper if we are reordering roles
	// so attachments_one_main UNIQUE index never collides mid-update.
	if _, err := tx.ExecContext(ctx, `UPDATE attachments SET role = 'other' WHERE paper_id = ? AND role = 'main'`, p.ID); err != nil {
		return false, 0, err
	}
	// Park surviving attachment paths temporarily so attachments_path UNIQUE index
	// never collides mid-update when attachments swap or conflict-rename paths.
	if _, err := tx.ExecContext(ctx, `UPDATE attachments SET path = '__sync_pending/' || id WHERE paper_id = ?`, p.ID); err != nil {
		return false, 0, err
	}
	for _, att := range p.Attachments {
		attPath := desiredPaths[att.ID]
		st := desiredStates[att.ID]
		mt := desiredMTimes[att.ID]
		var pageCount, hasText sql.NullInt64
		if att.PageCount != nil {
			pageCount = sql.NullInt64{Int64: int64(*att.PageCount), Valid: true}
		}
		if att.HasTextLayer != nil {
			hasText = sql.NullInt64{Int64: int64(BoolToInt(*att.HasTextLayer)), Valid: true}
		}
		prevInfo, wasExisting := existingAtts[att.ID]
		prevState := prevInfo.state
		shaChanged := wasExisting && !strings.EqualFold(strings.TrimSpace(prevInfo.sha256), strings.TrimSpace(att.SHA256))
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attachments (id, paper_id, role, link_mode, path, content_type, sha256, size, mtime, page_count, has_text_layer, state, added_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				role = excluded.role,
				link_mode = excluded.link_mode,
				path = excluded.path,
				content_type = excluded.content_type,
				sha256 = excluded.sha256,
				size = excluded.size,
				mtime = excluded.mtime,
				page_count = excluded.page_count,
				has_text_layer = excluded.has_text_layer,
				state = excluded.state,
				added_at = excluded.added_at
		`, att.ID, p.ID, att.Role, att.LinkMode, attPath, att.ContentType, att.SHA256, att.Size, mt, pageCount, hasText, st, att.AddedAt); err != nil {
			return false, 0, fmt.Errorf("upsert attachment %s: %w", att.ID, err)
		}
		if shaChanged {
			if err := clearStaleCurrentParsedDocsTx(ctx, tx, att.ID, att.SHA256); err != nil {
				return false, 0, err
			}
			staleDerivedIDs, err := deleteDerivedAttachmentChunksTx(ctx, tx, att.ID)
			if err != nil {
				return false, 0, err
			}
			if evictedChunkIDs != nil && len(staleDerivedIDs) > 0 {
				*evictedChunkIDs = append(*evictedChunkIDs, staleDerivedIDs...)
			}
		}
		if opts.Enqueuer != nil && st == model.StateOK && (!wasExisting || prevState != model.StateOK || shaChanged) {
			if err := opts.Enqueuer.EnqueueAttachment(ctx, tx, p.ID, att.ID); err != nil {
				return false, 0, fmt.Errorf("enqueue attachment %s: %w", att.ID, err)
			}
			enqueued++
		}
	}

	// Notes.
	existingNotes, err := loadExistingNotesTx(ctx, tx, p.ID)
	if err != nil {
		return false, 0, err
	}
	notesChanged := false
	for nid := range existingNotes {
		if _, ok := bundle.Notes[nid]; !ok {
			if _, err := tx.ExecContext(ctx, `DELETE FROM notes WHERE id = ?`, nid); err != nil {
				return false, 0, err
			}
			notesChanged = true
		}
	}
	var noteBodies []string
	for _, nid := range SortedMapKeys(bundle.Notes) {
		n := bundle.Notes[nid]
		origin := n.Origin
		if origin == "" {
			origin = "user"
		}
		if prevBody, ok := existingNotes[nid]; !ok || prevBody != n.BodyMD {
			notesChanged = true
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO notes (id, paper_id, body_md, origin, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				body_md = excluded.body_md,
				origin = excluded.origin,
				created_at = excluded.created_at,
				updated_at = excluded.updated_at
		`, n.ID, p.ID, n.BodyMD, origin, n.CreatedAt, n.UpdatedAt); err != nil {
			return false, 0, fmt.Errorf("upsert note %s: %w", n.ID, err)
		}
		noteBodies = append(noteBodies, n.BodyMD)
	}
	if notesChanged {
		removedNoteChunks, err := rebuildPaperNoteChunksTx(ctx, tx, p.ID, opts.Enqueuer)
		if err != nil {
			return false, 0, err
		}
		if evictedChunkIDs != nil && len(removedNoteChunks) > 0 {
			*evictedChunkIDs = append(*evictedChunkIDs, removedNoteChunks...)
		}
	}

	// Annotations.
	existingAnns, err := loadExistingAnnotationsTx(ctx, tx, p.ID)
	if err != nil {
		return false, 0, err
	}
	dirtyAnnAttIDs := make(map[string]bool)
	for aid, prevAnn := range existingAnns {
		if _, ok := bundle.Annotations[aid]; !ok {
			if _, err := tx.ExecContext(ctx, `DELETE FROM annotations WHERE id = ?`, aid); err != nil {
				return false, 0, err
			}
			if prevAnn.attachmentID != "" {
				dirtyAnnAttIDs[prevAnn.attachmentID] = true
			}
		}
	}
	for _, aid := range SortedMapKeys(bundle.Annotations) {
		an := bundle.Annotations[aid]
		if _, ok := desiredAttMap[an.AttachmentID]; !ok {
			continue
		}
		rects := an.Rects
		if rects == nil {
			rects = []model.Rect{}
		}
		rectsJSON, err := json.Marshal(rects)
		if err != nil {
			return false, 0, fmt.Errorf("marshal annotation rects %s: %w", aid, err)
		}
		prevAnn, hadPrev := existingAnns[aid]
		if !hadPrev ||
			prevAnn.attachmentID != an.AttachmentID ||
			prevAnn.text != an.Text ||
			prevAnn.comment != an.Comment ||
			prevAnn.pageIndex != an.PageIndex ||
			prevAnn.rectsJSON != string(rectsJSON) ||
			prevAnn.sortIndex != an.SortIndex {
			dirtyAnnAttIDs[an.AttachmentID] = true
			if hadPrev && prevAnn.attachmentID != "" && prevAnn.attachmentID != an.AttachmentID {
				dirtyAnnAttIDs[prevAnn.attachmentID] = true
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO annotations (id, attachment_id, type, text, comment, color, page_index, page_label, rects, sort_index, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				attachment_id = excluded.attachment_id,
				type = excluded.type,
				text = excluded.text,
				comment = excluded.comment,
				color = excluded.color,
				page_index = excluded.page_index,
				page_label = excluded.page_label,
				rects = excluded.rects,
				sort_index = excluded.sort_index,
				created_at = excluded.created_at,
				updated_at = excluded.updated_at
		`, an.ID, an.AttachmentID, an.Type, NullIfEmpty(an.Text), NullIfEmpty(an.Comment), NullIfEmpty(an.Color),
			an.PageIndex, NullIfEmpty(an.PageLabel), string(rectsJSON), an.SortIndex, an.CreatedAt, an.UpdatedAt); err != nil {
			return false, 0, fmt.Errorf("upsert annotation %s: %w", aid, err)
		}
	}
	for _, attID := range SortedMapKeys(dirtyAnnAttIDs) {
		if _, ok := desiredAttMap[attID]; !ok {
			continue
		}
		removedAnnChunks, err := rebuildAttachmentAnnotationChunksTx(ctx, tx, attID, p.ID, opts.Enqueuer)
		if err != nil {
			return false, 0, err
		}
		if evictedChunkIDs != nil && len(removedAnnChunks) > 0 {
			*evictedChunkIDs = append(*evictedChunkIDs, removedAnnChunks...)
		}
	}

	// Extraction edits.
	if _, err := tx.ExecContext(ctx, `DELETE FROM extraction_edits WHERE paper_id = ?`, p.ID); err != nil {
		return false, 0, err
	}
	for _, schemaID := range SortedMapKeys(bundle.ExtractionEdits) {
		pathsMap := bundle.ExtractionEdits[schemaID]
		for _, fieldPath := range SortedMapKeys(pathsMap) {
			ed := pathsMap[fieldPath]
			var valNull sql.NullString
			if ed.Value != nil {
				s, err := canonicalJSONString(ed.Value)
				if err != nil {
					return false, 0, fmt.Errorf("marshal extraction_edit value: %w", err)
				}
				valNull = sql.NullString{String: s, Valid: true}
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO extraction_edits (paper_id, schema_id, path, op, value, schema_version, locator, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			`, p.ID, schemaID, fieldPath, ed.Op, valNull, ed.SchemaVersion, NullIfEmpty(ed.Locator), ed.UpdatedAt); err != nil {
				return false, 0, fmt.Errorf("insert extraction_edit: %w", err)
			}
		}
	}

	// Maintain paper_fts in the same transaction (spec §5.5).
	if p.DeletedAt != nil {
		if err := ftsindex.DeletePaper(ctx, tx, existingSeq); err != nil {
			return false, 0, err
		}
	} else {
		if err := ftsindex.ReplacePaper(ctx, tx, existingSeq, ftsindex.PaperDoc{
			Title:    p.Title,
			Creators: strings.Join(creatorNames, " "),
			Abstract: p.Abstract,
			Venue:    strings.TrimSpace(p.Venue + " " + p.VenueShort),
			Tags:     strings.Join(tagNames, " "),
			Notes:    strings.Join(noteBodies, "\n"),
		}); err != nil {
			return false, 0, err
		}
	}

	return true, enqueued, nil
}

func resolveAttachmentDiskState(libraryDir string, att SyncAttachment) (state string, mtime int64) {
	mtime = att.AddedAt
	if att.LinkMode == model.LinkLinked {
		if att.Path != "" && filepath.IsAbs(att.Path) {
			if info, err := os.Stat(att.Path); err == nil {
				return model.StateOK, info.ModTime().UTC().UnixMilli()
			}
		}
		return model.StateMissing, mtime
	}
	normRel, err := ValidateSyncRelPath(att.Path)
	if err != nil {
		return model.StateMissing, mtime
	}
	libRoot, err := os.OpenRoot(libraryDir)
	if err != nil {
		return model.StateRemote, mtime
	}
	defer libRoot.Close()
	return resolveAttachmentDiskStateInRoot(libRoot, normRel, att)
}

func resolveAttachmentDiskStateInRoot(libRoot *os.Root, rel string, att SyncAttachment) (state string, mtime int64) {
	mtime = att.AddedAt
	nativeRel := filepath.FromSlash(rel)
	info, err := libRoot.Lstat(nativeRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return model.StateRemote, mtime
		}
		return model.StateMissing, mtime
	}
	if !info.Mode().IsRegular() {
		return model.StateMissing, mtime
	}
	if info.Size() <= 1024 {
		if raw, rErr := libRoot.ReadFile(nativeRel); rErr == nil {
			if ptrSHA, ptrSize, isPtr := ParseLFSPointer(raw); isPtr {
				if att.SHA256 != "" && ptrSHA != att.SHA256 {
					return model.StateChanged, info.ModTime().UTC().UnixMilli()
				}
				if att.Size > 0 && ptrSize != att.Size {
					return model.StateChanged, info.ModTime().UTC().UnixMilli()
				}
				return model.StateRemote, mtime
			}
		}
	}
	shaHex, _, err := fileSHA256AndSizeInRoot(libRoot, rel)
	if err != nil {
		return model.StateMissing, mtime
	}
	if shaHex == att.SHA256 {
		return model.StateOK, info.ModTime().UTC().UnixMilli()
	}
	return model.StateChanged, info.ModTime().UTC().UnixMilli()
}

func linkedAttachmentBaseName(rawPath, fallbackID string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(rawPath), "\\", "/")
	base := path.Base(norm)
	if base == "" || base == "." || base == ".." || base == "/" || strings.ContainsAny(base, "/\\\x00") {
		return fallbackID
	}
	return base
}

func resolveAttachmentDiskStateAtPath(diskPath string, att SyncAttachment) (state string, mtime int64) {
	mtime = att.AddedAt
	info, err := os.Stat(diskPath)
	if err != nil {
		return model.StateRemote, mtime
	}
	if info.Size() <= 1024 {
		if raw, rErr := os.ReadFile(diskPath); rErr == nil {
			if ptrSHA, ptrSize, isPtr := ParseLFSPointer(raw); isPtr {
				// Spec §19.3: LFS pointer oid sha256 and size must match paper.json metadata.
				if att.SHA256 != "" && ptrSHA != att.SHA256 {
					return model.StateChanged, info.ModTime().UTC().UnixMilli()
				}
				if att.Size > 0 && ptrSize != att.Size {
					return model.StateChanged, info.ModTime().UTC().UnixMilli()
				}
				return model.StateRemote, mtime
			}
		}
	}
	shaHex, _, err := FileSHA256AndSize(diskPath)
	if err != nil {
		return model.StateMissing, mtime
	}
	if shaHex == att.SHA256 {
		return model.StateOK, info.ModTime().UTC().UnixMilli()
	}
	return model.StateChanged, info.ModTime().UTC().UnixMilli()
}

func pruneMissingPapers(ctx context.Context, tx *sql.Tx, keep map[string]*SyncPaperBundle, skippedPapers map[string]bool, includePrivate bool) (int, []MaterializationRemoveFile, []string, []int64, error) {
	query := `SELECT id, seq FROM papers`
	if !includePrivate {
		query += ` WHERE private = 0`
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return 0, nil, nil, nil, err
	}
	type row struct {
		id  string
		seq int64
	}
	var existing []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.seq); err != nil {
			rows.Close()
			return 0, nil, nil, nil, err
		}
		existing = append(existing, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, nil, nil, err
	}

	deleted := 0
	var managedFiles []MaterializationRemoveFile
	var deletedIDs []string
	var evictedChunks []int64
	for _, r := range existing {
		if _, ok := keep[r.id]; ok || skippedPapers[r.id] {
			continue
		}
		aRows, err := tx.QueryContext(ctx, `SELECT path, sha256 FROM attachments WHERE paper_id = ? AND link_mode = 'managed'`, r.id)
		if err != nil {
			return 0, nil, nil, nil, err
		}
		var paperManaged []MaterializationRemoveFile
		for aRows.Next() {
			var p, sha string
			if err := aRows.Scan(&p, &sha); err != nil {
				aRows.Close()
				return 0, nil, nil, nil, err
			}
			if p != "" {
				paperManaged = append(paperManaged, MaterializationRemoveFile{
					Rel:            filepath.ToSlash(strings.TrimSpace(p)),
					ExpectedSHA256: strings.ToLower(strings.TrimSpace(sha)),
				})
			}
		}
		aRows.Close()
		if err := aRows.Err(); err != nil {
			return 0, nil, nil, nil, err
		}

		paperChunks, err := collectChunkIDsWhereTx(ctx, tx, `paper_id = ?`, r.id)
		if err != nil {
			return 0, nil, nil, nil, err
		}

		delRes, err := tx.ExecContext(ctx, `DELETE FROM papers WHERE id = ? AND (? = 1 OR private = 0)`, r.id, BoolToInt(includePrivate))
		if err != nil {
			return 0, nil, nil, nil, err
		}
		if n, rErr := delRes.RowsAffected(); rErr != nil {
			return 0, nil, nil, nil, rErr
		} else if n == 0 {
			continue
		}
		for _, cid := range paperChunks {
			if err := ftsindex.DeleteChunk(ctx, tx, cid); err != nil {
				return 0, nil, nil, nil, err
			}
		}
		evictedChunks = append(evictedChunks, paperChunks...)
		if err := ftsindex.DeletePaper(ctx, tx, r.seq); err != nil {
			return 0, nil, nil, nil, err
		}
		managedFiles = append(managedFiles, paperManaged...)
		deletedIDs = append(deletedIDs, r.id)
		deleted++
	}
	return deleted, managedFiles, deletedIDs, evictedChunks, nil
}

func cleanupManagedFilesOnDisk(libraryDir string, removed []MaterializationRemoveFile, paperIDs []string) {
	if libraryDir == "" {
		return
	}
	libRoot, err := os.OpenRoot(libraryDir)
	if err != nil {
		return
	}
	defer libRoot.Close()

	for _, rm := range removed {
		rel, err := ValidateSyncRelPath(rm.Rel)
		if err != nil {
			continue
		}
		nativeRel := filepath.FromSlash(rel)
		fi, statErr := libRoot.Lstat(nativeRel)
		if statErr != nil || !fi.Mode().IsRegular() {
			continue
		}
		if rm.ExpectedSHA256 != "" {
			diskSHA, _, hErr := fileSHA256AndSizeInRoot(libRoot, rel)
			if hErr != nil {
				continue
			}
			if !strings.EqualFold(diskSHA, rm.ExpectedSHA256) {
				if _, pErr := preserveExternalFileInRoot(libRoot, rel, diskSHA); pErr != nil {
					continue
				}
			}
		}
		if err := libRoot.Remove(nativeRel); err == nil {
			syncDirInRoot(libRoot, path.Dir(rel))
		}
	}
	for _, pid := range paperIDs {
		if ValidateSyncID(pid) != nil {
			continue
		}
		_ = cleanupEmptyPaperDirInRoot(libRoot, PaperRelDir(pid))
	}
}

type existingAttachmentInfo struct {
	linkMode string
	path     string
	sha256   string
	state    string
	mtime    int64
}

func loadExistingAttachmentsTx(ctx context.Context, tx *sql.Tx, paperID string) (map[string]existingAttachmentInfo, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, link_mode, path, sha256, state, mtime FROM attachments WHERE paper_id = ?`, paperID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]existingAttachmentInfo)
	for rows.Next() {
		var id string
		var info existingAttachmentInfo
		if err := rows.Scan(&id, &info.linkMode, &info.path, &info.sha256, &info.state, &info.mtime); err != nil {
			return nil, err
		}
		out[id] = info
	}
	return out, rows.Err()
}

// loadBundleFromTx reuses the shared export SQL loaders via SQLQuerier (#14).
func loadBundleFromTx(ctx context.Context, tx *sql.Tx, paperID string) (*SyncPaperBundle, error) {
	p, err := loadSyncPaper(ctx, tx, paperID)
	if err != nil {
		return nil, err
	}
	anns, err := loadPaperAnnotations(ctx, tx, paperID)
	if err != nil {
		return nil, err
	}
	edits, err := loadPaperExtractionEdits(ctx, tx, paperID)
	if err != nil {
		return nil, err
	}
	noteList, err := loadPaperNotes(ctx, tx, paperID)
	if err != nil {
		return nil, err
	}
	notes := make(map[string]SyncNote, len(noteList))
	for _, n := range noteList {
		notes[n.ID] = n
	}
	return &SyncPaperBundle{
		Paper:           p,
		Annotations:     anns,
		ExtractionEdits: edits,
		Notes:           notes,
	}, nil
}

func stringMapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// NullIfEmpty returns an invalid sql.NullString for "" and a valid one otherwise.
func NullIfEmpty(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

// BoolToInt maps true to 1 and false to 0 for SQLite integer flags.
func BoolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

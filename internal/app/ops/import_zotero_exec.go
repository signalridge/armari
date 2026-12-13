package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/chunk"
	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/importer"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdfannot"
	"github.com/signalridge/armari/internal/platform/errs"
)

const (
	zoteroImportBatchSize     = 100
	zoteroProgressMinInterval = 250 * time.Millisecond
)

type preparedZoteroAttachment struct {
	att       *model.Attachment
	copiedRel string
	missing   bool
	zotAtt    importer.ZoteroAttachment
}

type preparedZoteroItem struct {
	item          importer.ZoteroItem
	paperID       string
	year          int
	possibleDupOf string
	prepared      []preparedZoteroAttachment
	warnings      []string
	previewRow    ZoteroImportPreviewItem
}

type zoteroSingleItemOutcome struct {
	paperID             string
	attachmentsImported int
	notesImported       int
	annotationsImported int
	attachmentSHAs      []string
	warnings            []string
}

// ExecuteZoteroImport executes a committed Zotero 7 SQLite or Zotero/Paperlib CSV
// migration against deps in bounded transactions, reporting throttled progress via
// onProgress and honoring ctx cancellation between items and batches.
func ExecuteZoteroImport(
	ctx context.Context,
	deps ImportDeps,
	args pipeline.ImportZoteroJobArgs,
	onProgress func(model.JobProgress),
) (ImportZoteroOut, error) {
	if deps.Papers == nil {
		return ImportZoteroOut{}, errs.New(errs.CodeUnavailable, "library store is not configured")
	}
	runner, err := deps.txRunner()
	if err != nil {
		return ImportZoteroOut{}, err
	}
	report := func(p model.JobProgress) {
		if onProgress != nil {
			onProgress(p)
		}
	}

	report(model.JobProgress{Phase: "parsing", Current: 0, Total: 0})
	if err := ctx.Err(); err != nil {
		return ImportZoteroOut{}, err
	}

	restrictImportDirs := args.RestrictImportDirs
	allowedImportDirs := args.AllowedImportDirs
	if !restrictImportDirs && len(deps.AllowedImportDirs) > 0 {
		restrictImportDirs = true
		allowedImportDirs = deps.AllowedImportDirs
	}
	allowAttPath := makeZoteroAttachmentPathGuard(restrictImportDirs, allowedImportDirs)

	parsed, err := parseZoteroSource(ctx, args.Path, args.Format, importer.ZoteroImportOptions{
		DataDir:                     args.DataDir,
		LinkedAttachmentBaseDir:     args.LinkedBaseDir,
		IncludeGroupLibraries:       args.IncludeGroupLibraries,
		Private:                     args.Private,
		SkipPDFCoordinateConversion: !args.IncludeAnnotations,
		AllowAttachmentPath:         allowAttPath,
	})
	if err != nil {
		return ImportZoteroOut{}, fmt.Errorf("parse zotero source: %w", err)
	}

	totalItems := len(parsed.Items)
	out := ImportZoteroOut{
		Source: parsed.Source,
		Status: model.JobRunning,
		Counts: ZoteroImportCounts{
			TotalItems:      totalItems,
			StandaloneNotes: len(parsed.StandaloneNotes),
		},
		Warnings: append([]string(nil), parsed.Warnings...),
	}
	if len(parsed.StandaloneNotes) > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("%d standalone Zotero note(s) without a parent paper were skipped", len(parsed.StandaloneNotes)))
	}

	if err := ctx.Err(); err != nil {
		out.Status = model.JobCanceled
		report(zoteroProgressSnapshot("canceled", 0, totalItems, out))
		return out, err
	}

	linkMode := strings.TrimSpace(args.LinkMode)
	if linkMode == "" {
		linkMode = model.LinkManaged
	}
	conflictPolicy := strings.TrimSpace(args.ConflictPolicy)
	if conflictPolicy == "" {
		conflictPolicy = zoteroConflictSkip
	}
	origin := strings.TrimSpace(args.CallerOrigin)
	if origin == "" {
		origin = "user"
	}
	if deps.DB != nil {
		defer deps.DB.RLockLibraryRoot()()
	}
	libDir := deps.libraryDir(ctx)
	var filenameTmpl string
	if deps.FilenameTemplate != nil {
		filenameTmpl = deps.FilenameTemplate(ctx)
	}

	// Step 1: Ensure Zotero collections and colored tags exist in one transaction.
	report(model.JobProgress{Phase: "collections", Current: 0, Total: totalItems})
	colKeyToID := make(map[string]string, len(parsed.Collections))
	var createdCols, createdTags int
	var parentDefaultPrivate bool
	if err := runner.WithTx(ctx, func(tx *sql.Tx) error {
		if args.CollectionID != "" {
			var defPriv int
			if gErr := tx.QueryRowContext(ctx, `SELECT default_private FROM collections WHERE id = ?`, args.CollectionID).Scan(&defPriv); gErr != nil {
				if errors.Is(gErr, sql.ErrNoRows) {
					return errs.New(errs.CodeNotFound, "collection not found")
				}
				return errs.Wrap(errs.CodeInternal, "load parent collection", gErr)
			}
			parentDefaultPrivate = defPriv != 0
		}

		existingCols := make(map[string]string)
		colRecs, lErr := library.ListCollectionRecordsQuery(ctx, tx)
		if lErr != nil {
			return mapDomainError(lErr)
		}
		for _, rec := range colRecs {
			k := rec.Collection.ParentID + "\x00" + strings.ToLower(strings.TrimSpace(rec.Collection.Name))
			existingCols[k] = rec.Collection.ID
		}

		for idx, zc := range parsed.Collections {
			parentID := args.CollectionID
			if zc.ParentKey != "" {
				if mapped, ok := colKeyToID[zc.ParentKey]; ok {
					parentID = mapped
				}
			}
			name := strings.TrimSpace(zc.Name)
			if name == "" {
				continue
			}
			lookupKey := parentID + "\x00" + strings.ToLower(name)
			if existingID, ok := existingCols[lookupKey]; ok {
				colKeyToID[zc.Key] = existingID
				continue
			}
			created, cErr := library.CreateCollectionWithDefaultPrivateTx(ctx, tx, parentID, name, idx, parentDefaultPrivate)
			if cErr != nil {
				return mapDomainError(cErr)
			}
			colKeyToID[zc.Key] = created.ID
			existingCols[lookupKey] = created.ID
			createdCols++
		}

		existingTags := make(map[string]model.Tag)
		tagRecs, tErr := library.ListTagRecordsQuery(ctx, tx)
		if tErr != nil {
			return mapDomainError(tErr)
		}
		for _, rec := range tagRecs {
			existingTags[strings.ToLower(strings.TrimSpace(rec.Tag.Name))] = rec.Tag
		}
		for _, zt := range parsed.Tags {
			name := strings.TrimSpace(zt.Name)
			if name == "" {
				continue
			}
			lower := strings.ToLower(name)
			if cur, exists := existingTags[lower]; exists {
				if cur.Color == "" && zt.Color != "" {
					_, _, _ = library.UpdateTagTx(ctx, tx, cur.ID, cur.Name, zt.Color)
				}
				continue
			}
			created, cErr := library.CreateTagTx(ctx, tx, name, zt.Color)
			if cErr != nil {
				return mapDomainError(cErr)
			}
			existingTags[lower] = created
			createdTags++
		}
		return nil
	}); err != nil {
		return out, err
	}
	out.Counts.Collections = createdCols
	out.Counts.Tags = createdTags

	// Step 2: Load conflict lookup, global claimed attachment paths, and bulk
	// creator/tag/citekey cache in one read transaction.
	type execPreload struct {
		lookup       *existingPaperLookup
		claimedPaths map[string]struct{}
		bulkCache    *library.BulkImportCache
	}
	preloaded, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (execPreload, error) {
		l, err := loadExistingPaperLookup(ctx, tx, args.AllowPrivate)
		if err != nil {
			return execPreload{}, err
		}
		claimed, err := loadAllClaimedAttachmentPaths(ctx, tx)
		if err != nil {
			return execPreload{}, err
		}
		cache, err := library.LoadBulkImportCache(ctx, tx)
		if err != nil {
			return execPreload{}, errs.Wrap(errs.CodeInternal, "preload bulk import cache", err)
		}
		return execPreload{
			lookup:       l,
			claimedPaths: claimed,
			bulkCache:    cache,
		}, nil
	})
	if err != nil {
		return out, err
	}
	lookup := preloaded.lookup
	claimedPaths := preloaded.claimedPaths
	bulkCache := preloaded.bulkCache

	colNameByKey := make(map[string]string, len(parsed.Collections))
	for _, col := range parsed.Collections {
		colNameByKey[col.Key] = firstNonEmptyString(col.Path, col.Name)
	}

	report(model.JobProgress{Phase: "items", Current: 0, Total: totalItems})
	progressStep := max(5, totalItems/100)
	var lastProgressAt time.Time
	emitProgress := func(current int, title string, force bool) {
		now := time.Now()
		if !force && current < totalItems {
			if totalItems > 50 && current%progressStep != 0 {
				return
			}
			if !lastProgressAt.IsZero() && now.Sub(lastProgressAt) < zoteroProgressMinInterval {
				return
			}
		}
		lastProgressAt = now
		report(model.JobProgress{
			Phase:   "items",
			Current: current,
			Total:   totalItems,
			Message: title,
		})
	}

	var batch []preparedZoteroItem
	batchLookup := newExistingPaperLookup()
	recordPreparedItemLookup := func(dst *existingPaperLookup, pi preparedZoteroItem) {
		attSHAs := make([]string, 0, len(pi.prepared))
		for _, pa := range pi.prepared {
			if pa.att.SHA256 != "" {
				attSHAs = append(attSHAs, pa.att.SHA256)
			}
		}
		dst.record(existingPaperRef{
			ID:    pi.paperID,
			Title: pi.item.Paper.Title,
			Year:  pi.year,
		}, zoteroItemKey(pi.item), pi.item.Paper.DOI, pi.item.Paper.ArXivID, zoteroItemISBNRaw(pi.item), attSHAs)
	}
	cleanupBatchFiles := func(items []preparedZoteroItem) {
		for _, pi := range items {
			for _, pa := range pi.prepared {
				if pa.copiedRel != "" {
					_ = files.DeleteManagedFile(libDir, pa.copiedRel)
				}
			}
		}
	}

	schedulePostImportJobs := func() {
		if len(out.PaperIDs) == 0 {
			return
		}
		_ = runner.WithTx(context.Background(), func(tx *sql.Tx) error {
			if rErr := deps.enqueueRematchRefsTx(context.Background(), tx); rErr != nil {
				return rErr
			}
			if deps.Queue != nil {
				_, _, _ = deps.enqueueTx(context.Background(), tx, TxEnqueueRequest{
					Kind:      pipeline.KindReconcile,
					DedupeKey: "reconcile_embed:zotero",
				})
			}
			return nil
		})
		deps.publishPaper(out.PaperIDs...)
	}

	flushBatch := func(processedCount int, lastTitle string) error {
		if len(batch) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			cleanupBatchFiles(batch)
			batch = batch[:0]
			batchLookup = newExistingPaperLookup()
			return err
		}

		nowMs := deps.nowMilli()
		bulkBatch := bulkCache.BeginBatch()
		outcomes := make([]zoteroSingleItemOutcome, len(batch))
		batchErr := runner.WithTx(ctx, func(tx *sql.Tx) error {
			txCtx := library.WithBulkImportBatch(ctx, bulkBatch)
			for idx := range batch {
				if err := ctx.Err(); err != nil {
					return err
				}
				res, pErr := persistPreparedZoteroItemTx(txCtx, tx, deps, args, batch[idx], colKeyToID, origin, parentDefaultPrivate, nowMs)
				if pErr != nil {
					return pErr
				}
				outcomes[idx] = res
			}
			return nil
		})

		if batchErr == nil {
			bulkBatch.Commit()
			for idx, pi := range batch {
				applyZoteroItemSuccess(&out, pi, outcomes[idx])
				recordPreparedItemLookup(lookup, pi)
			}
			batch = batch[:0]
			batchLookup = newExistingPaperLookup()
			emitProgress(processedCount, lastTitle, false)
			return nil
		}

		if errors.Is(batchErr, context.Canceled) || errors.Is(batchErr, context.DeadlineExceeded) || ctx.Err() != nil {
			cleanupBatchFiles(batch)
			batch = batch[:0]
			batchLookup = newExistingPaperLookup()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return batchErr
		}

		// Rare batch-level failure fallback: commit each item individually so one
		// bad item never drops healthy siblings in the same batch.
		for k, pi := range batch {
			if err := ctx.Err(); err != nil {
				cleanupBatchFiles(batch[k:])
				batch = batch[:0]
				batchLookup = newExistingPaperLookup()
				return err
			}
			singleBatch := bulkCache.BeginBatch()
			var singleOutcome zoteroSingleItemOutcome
			singleErr := runner.WithTx(ctx, func(tx *sql.Tx) error {
				txCtx := library.WithBulkImportBatch(ctx, singleBatch)
				var pErr error
				singleOutcome, pErr = persistPreparedZoteroItemTx(txCtx, tx, deps, args, pi, colKeyToID, origin, parentDefaultPrivate, deps.nowMilli())
				return pErr
			})
			if singleErr != nil {
				cleanupBatchFiles([]preparedZoteroItem{pi})
				if errors.Is(singleErr, context.Canceled) || errors.Is(singleErr, context.DeadlineExceeded) || ctx.Err() != nil {
					cleanupBatchFiles(batch[k+1:])
					batch = batch[:0]
					batchLookup = newExistingPaperLookup()
					if ctx.Err() != nil {
						return ctx.Err()
					}
					return singleErr
				}
				out.Counts.Failed++
				errMsg := fmt.Sprintf("%s: %v", firstNonEmptyString(pi.item.Paper.Title, pi.item.ZoteroKey), singleErr)
				out.Errors = append(out.Errors, errMsg)
				row := pi.previewRow
				row.Status = "failed"
				row.Error = singleErr.Error()
				appendPreviewRow(&out, row)
				continue
			}
			singleBatch.Commit()
			applyZoteroItemSuccess(&out, pi, singleOutcome)
			recordPreparedItemLookup(lookup, pi)
		}
		batch = batch[:0]
		batchLookup = newExistingPaperLookup()
		emitProgress(processedCount, lastTitle, false)
		return nil
	}

	// Step 3: Prepare attachments off-tx and commit items in chunked transactions.
	for i, item := range parsed.Items {
		if err := ctx.Err(); err != nil {
			cleanupBatchFiles(batch)
			batch = batch[:0]
			out.Status = model.JobCanceled
			report(zoteroProgressSnapshot("canceled", i, totalItems, out))
			schedulePostImportJobs()
			return out, err
		}

		shas, attExisting, attMissing := collectItemAttachmentSHAs(item, allowAttPath)
		year := 0
		if item.Paper.Year != nil {
			year = *item.Paper.Year
		}
		colNames := make([]string, 0, len(item.CollectionKeys))
		for _, ck := range item.CollectionKeys {
			if name := colNameByKey[ck]; name != "" {
				colNames = append(colNames, name)
			}
		}
		tagNames := make([]string, 0, len(item.Tags))
		for _, tg := range item.Tags {
			tagNames = append(tagNames, tg.Name)
		}

		previewRow := ZoteroImportPreviewItem{
			ZoteroKey:          item.ZoteroKey,
			Title:              item.Paper.Title,
			Authors:            formatCreatorsSummary(item.Paper.Creators),
			Year:               year,
			Venue:              firstNonEmptyString(item.Paper.VenueShort, item.Paper.Venue),
			DOI:                item.Paper.DOI,
			ArXivID:            item.Paper.ArXivID,
			Collections:        colNames,
			Tags:               tagNames,
			Attachments:        attExisting,
			MissingAttachments: attMissing,
		}

		if skipReason, skip := isSkippableZoteroItem(item); skip {
			out.Counts.Skipped++
			previewRow.Status = "skipped"
			previewRow.Reason = skipReason
			appendPreviewRow(&out, previewRow)
			emitProgress(i+1, item.Paper.Title, false)
			continue
		}

		match, conflict := lookup.match(item, shas)
		if !conflict && len(batch) > 0 {
			if _, pendingConflict := batchLookup.match(item, shas); pendingConflict {
				if err := flushBatch(i, item.Paper.Title); err != nil {
					out.Status = model.JobCanceled
					report(zoteroProgressSnapshot("canceled", i, totalItems, out))
					schedulePostImportJobs()
					return out, err
				}
				match, conflict = lookup.match(item, shas)
			}
		}
		var possibleDupOf string
		if conflict {
			out.Counts.Conflicts++
			previewRow.Reason = match.reason
			previewRow.ExistingPaperID = match.existingID
			previewRow.ExistingTitle = match.existingTitle
			if conflictPolicy == zoteroConflictSkip {
				out.Counts.Skipped++
				previewRow.Status = "skipped"
				appendPreviewRow(&out, previewRow)
				emitProgress(i+1, item.Paper.Title, false)
				continue
			}
			possibleDupOf = match.existingID
		}

		out.Counts.MissingAttachments += attMissing

		pidObj, idErr := uuid.NewV7()
		if idErr != nil {
			out.Counts.Failed++
			errMsg := fmt.Sprintf("%s: %v", firstNonEmptyString(item.Paper.Title, item.ZoteroKey), idErr)
			out.Errors = append(out.Errors, errMsg)
			previewRow.Status = "failed"
			previewRow.Error = idErr.Error()
			appendPreviewRow(&out, previewRow)
			continue
		}
		paperID := pidObj.String()

		preparedAtts, attWarnings := prepareZoteroItemAttachments(item, paperID, libDir, filenameTmpl, linkMode, deps.nowMilli(), claimedPaths, allowAttPath)
		pi := preparedZoteroItem{
			item:          item,
			paperID:       paperID,
			year:          year,
			possibleDupOf: possibleDupOf,
			prepared:      preparedAtts,
			warnings:      attWarnings,
			previewRow:    previewRow,
		}
		batch = append(batch, pi)
		recordPreparedItemLookup(batchLookup, pi)

		if len(batch) >= zoteroImportBatchSize {
			if err := flushBatch(i+1, item.Paper.Title); err != nil {
				out.Status = model.JobCanceled
				report(zoteroProgressSnapshot("canceled", i+1, totalItems, out))
				schedulePostImportJobs()
				return out, err
			}
		}
	}

	if err := flushBatch(totalItems, ""); err != nil {
		out.Status = model.JobCanceled
		report(zoteroProgressSnapshot("canceled", totalItems, totalItems, out))
		schedulePostImportJobs()
		return out, err
	}

	schedulePostImportJobs()

	out.Status = model.JobDone
	report(zoteroProgressSnapshot("done", totalItems, totalItems, out))
	return out, nil
}

func loadAllClaimedAttachmentPaths(ctx context.Context, q rowQueryer) (map[string]struct{}, error) {
	claimed := make(map[string]struct{})
	rows, err := q.QueryContext(ctx, `SELECT path FROM attachments`)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "load claimed attachment paths", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, errs.Wrap(errs.CodeInternal, "scan claimed attachment path", err)
		}
		if p != "" {
			claimed[p] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "iterate claimed attachment paths", err)
	}
	return claimed, nil
}

func buildMissingAttachmentFilename(za importer.ZoteroAttachment, idx int) string {
	raw := strings.TrimSpace(za.ResolvedPath)
	if raw == "" {
		raw = strings.TrimSpace(za.RawPath)
		raw = strings.TrimPrefix(raw, "storage:")
		raw = strings.TrimPrefix(raw, "attachments:")
	}
	raw = strings.ReplaceAll(raw, "\\", "/")
	base := path.Base(raw)
	if base == "" || base == "." || base == "/" {
		base = strings.TrimSpace(za.Title)
	}
	if base == "" {
		base = fmt.Sprintf("missing-%d", idx+1)
	}
	safe := files.SanitizeFilename(base, files.MaxFilenameBytes)
	if safe == "" {
		safe = fmt.Sprintf("missing-%d", idx+1)
	}
	if za.IsPDF && !strings.HasSuffix(strings.ToLower(safe), ".pdf") {
		safe += ".pdf"
	}
	return safe
}

func allocateUniqueManagedPlaceholder(paperID, filename string, claimedPaths map[string]struct{}) string {
	ext := path.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)
	if stem == "" {
		stem = "attachment"
	}
	for n := 0; ; n++ {
		name := filename
		if n > 0 {
			name = fmt.Sprintf("%s-%d%s", stem, n+1, ext)
		}
		rel := path.Join("papers", paperID, name)
		if _, exists := claimedPaths[rel]; !exists {
			claimedPaths[rel] = struct{}{}
			return rel
		}
	}
}

func prepareZoteroItemAttachments(
	item importer.ZoteroItem,
	paperID string,
	libDir string,
	filenameTmpl string,
	linkMode string,
	nowMs int64,
	claimedPaths map[string]struct{},
	allowAttPath func(string) (string, bool),
) ([]preparedZoteroAttachment, []string) {
	var prepared []preparedZoteroAttachment
	var warnings []string
	var mainAssigned bool
	nameMeta := files.NameMetaFromPaper(item.Paper)

	for idx, za := range item.Attachments {
		if za.LinkMode == "url" {
			continue
		}
		if allowAttPath != nil && strings.TrimSpace(za.ResolvedPath) != "" {
			if resolved, ok := allowAttPath(za.ResolvedPath); ok {
				za.ResolvedPath = resolved
			} else {
				warnings = append(warnings, fmt.Sprintf("attachment %q is outside allowed import directories and was skipped", filepath.Base(za.ResolvedPath)))
				za.ResolvedPath = ""
				za.Exists = false
			}
		}
		role := files.RoleSupplement
		if za.IsPDF && !mainAssigned {
			role = files.RoleMain
			mainAssigned = true
		}

		// Persist missing attachments with state="missing" so the user can relink
		// them in the UI and any Zotero 7 PDF annotations on the attachment survive.
		if !za.Exists || strings.TrimSpace(za.ResolvedPath) == "" {
			if strings.TrimSpace(za.RawPath) == "" && strings.TrimSpace(za.ResolvedPath) == "" {
				continue
			}
			if strings.TrimSpace(za.RawPath) != "" {
				warnings = append(warnings, fmt.Sprintf("missing attachment %q for %q", za.RawPath, item.Paper.Title))
			}
			attIDObj, err := uuid.NewV7()
			if err != nil {
				continue
			}
			ct := strings.TrimSpace(za.ContentType)
			if za.IsPDF {
				ct = "application/pdf"
			} else if ct == "" {
				ct = "application/octet-stream"
			}
			attLinkMode := linkMode
			var attPath string
			if attLinkMode == model.LinkLinked && strings.TrimSpace(za.ResolvedPath) != "" {
				cand := filepath.Clean(za.ResolvedPath)
				if _, exists := claimedPaths[cand]; !exists {
					claimedPaths[cand] = struct{}{}
					attPath = cand
				} else {
					attLinkMode = model.LinkManaged
				}
			}
			if attPath == "" {
				attLinkMode = model.LinkManaged
				attPath = allocateUniqueManagedPlaceholder(paperID, buildMissingAttachmentFilename(za, idx), claimedPaths)
			}
			prepared = append(prepared, preparedZoteroAttachment{
				att: &model.Attachment{
					ID:          attIDObj.String(),
					PaperID:     paperID,
					Role:        role,
					LinkMode:    attLinkMode,
					Path:        attPath,
					ContentType: ct,
					SHA256:      "",
					Size:        0,
					MTime:       0,
					State:       model.StateMissing,
					AddedAt:     nowMs,
				},
				missing: true,
				zotAtt:  za,
			})
			continue
		}

		effectiveLinkMode := linkMode
		if effectiveLinkMode == model.LinkLinked {
			cleanResolved := filepath.Clean(za.ResolvedPath)
			if _, exists := claimedPaths[cleanResolved]; exists {
				effectiveLinkMode = model.LinkManaged
				warnings = append(warnings, fmt.Sprintf("linked attachment %q is already attached to another paper; stored a managed copy for %q", filepath.Base(cleanResolved), item.Paper.Title))
			}
		}

		meta := nameMeta
		meta.Fallback = firstNonEmptyString(za.Title, filepath.Base(za.ResolvedPath))
		att, _, copiedRel, prepErr := files.PrepareAttachmentWithInfo(libDir, files.ImportOptions{
			PaperID:    paperID,
			Role:       role,
			LinkMode:   effectiveLinkMode,
			SourcePath: za.ResolvedPath,
			Meta:       meta,
			Template:   filenameTmpl,
			AddedAt:    nowMs,
		})
		if prepErr != nil {
			warnings = append(warnings, fmt.Sprintf("skip attachment %q for %q: %v", filepath.Base(za.ResolvedPath), item.Paper.Title, prepErr))
			continue
		}
		claimedPaths[att.Path] = struct{}{}
		prepared = append(prepared, preparedZoteroAttachment{
			att:       att,
			copiedRel: copiedRel,
			zotAtt:    za,
		})
	}
	return prepared, warnings
}

func persistPreparedZoteroItemTx(
	ctx context.Context,
	tx *sql.Tx,
	deps ImportDeps,
	args pipeline.ImportZoteroJobArgs,
	pi preparedZoteroItem,
	colKeyToID map[string]string,
	origin string,
	parentDefaultPrivate bool,
	nowMs int64,
) (zoteroSingleItemOutcome, error) {
	item := pi.item
	paperID := pi.paperID
	outcome := zoteroSingleItemOutcome{
		paperID:  paperID,
		warnings: pi.warnings,
	}

	p := item.Paper
	p.ID = paperID
	p.Private = args.Private || parentDefaultPrivate
	if p.AddedAt == 0 {
		p.AddedAt = nowMs
	}
	p.UpdatedAt = nowMs

	colSet := make(map[string]bool)
	var cols []string
	for _, ck := range item.CollectionKeys {
		if cid, ok := colKeyToID[ck]; ok && !colSet[cid] {
			colSet[cid] = true
			cols = append(cols, cid)
		}
	}
	if len(cols) == 0 && args.CollectionID != "" {
		cols = []string{args.CollectionID}
	}
	p.Collections = cols

	p.Tags = make([]model.Tag, 0, len(item.Tags))
	for _, zt := range item.Tags {
		src := zt.Source
		if src == "" {
			src = "user"
		}
		p.Tags = append(p.Tags, model.Tag{
			Name:   zt.Name,
			Color:  zt.Color,
			Source: src,
		})
	}

	if pi.possibleDupOf != "" {
		if p.Extra == nil {
			p.Extra = map[string]any{}
		}
		p.Extra["possible_duplicate"] = true
		p.Extra["duplicate_of"] = pi.possibleDupOf
	}

	if item.Complete {
		p.Status = model.StatusOK
		if args.PreserveCitationKeys && strings.TrimSpace(item.PreferredKey) != "" {
			p.CitationKey = cite.Unique(strings.TrimSpace(item.PreferredKey), func(cand string) bool {
				var dummy int
				return tx.QueryRowContext(ctx, `SELECT 1 FROM papers WHERE citation_key = ? AND deleted_at IS NULL LIMIT 1`, cand).Scan(&dummy) == nil
			})
		} else {
			p.CitationKey = ""
		}
	} else {
		p.Status = model.StatusDraft
		p.CitationKey = ""
	}

	if err := deps.Papers.CreatePaperWithOriginTx(ctx, tx, &p, origin); err != nil {
		return zoteroSingleItemOutcome{}, mapDomainError(err)
	}

	for _, pa := range pi.prepared {
		if err := files.InsertAttachmentTx(ctx, tx, *pa.att); err != nil {
			return zoteroSingleItemOutcome{}, mapDomainError(err)
		}
		if !pa.missing {
			outcome.attachmentsImported++
			outcome.attachmentSHAs = append(outcome.attachmentSHAs, pa.att.SHA256)

			if pa.zotAtt.IsPDF && deps.Queue != nil {
				if !item.Complete {
					identPayload, _ := json.Marshal(struct {
						PaperID      string `json:"paper_id"`
						AttachmentID string `json:"attachment_id"`
						SHA256       string `json:"sha256"`
						Filename     string `json:"filename,omitempty"`
					}{
						PaperID:      paperID,
						AttachmentID: pa.att.ID,
						SHA256:       pa.att.SHA256,
						Filename:     filepath.Base(pa.att.Path),
					})
					_, _, _ = deps.enqueueTx(ctx, tx, TxEnqueueRequest{
						Kind:      model.JobIdentify,
						PaperID:   paperID,
						Payload:   identPayload,
						DedupeKey: fmt.Sprintf("%s:%s:%s", model.JobIdentify, paperID, pa.att.SHA256),
					})
				}
				parsePayload, _ := json.Marshal(struct {
					PaperID      string `json:"paper_id"`
					AttachmentID string `json:"attachment_id"`
					SHA256       string `json:"sha256"`
				}{
					PaperID:      paperID,
					AttachmentID: pa.att.ID,
					SHA256:       pa.att.SHA256,
				})
				_, _, _ = deps.enqueueTx(ctx, tx, TxEnqueueRequest{
					Kind:      model.JobParseBuiltin,
					PaperID:   paperID,
					Payload:   parsePayload,
					DedupeKey: fmt.Sprintf("%s:%s:%s", model.JobParseBuiltin, paperID, pa.att.SHA256),
				})
			}
		}

		if args.IncludeAnnotations && len(pa.zotAtt.Annotations) > 0 {
			incoming := make([]pdfannot.ImportedAnnotation, 0, len(pa.zotAtt.Annotations))
			for _, za := range pa.zotAtt.Annotations {
				ann := za.Annotation
				ann.AttachmentID = pa.att.ID
				incoming = append(incoming, pdfannot.ImportedAnnotation{
					Annotation:  ann,
					Author:      za.Author,
					RawColorHex: za.RawColor,
					Fingerprint: pdfannot.AnnotationFingerprint(ann),
				})
			}
			uniqueAnns := pdfannot.DeduplicateImported(nil, incoming)
			for _, inc := range uniqueAnns {
				ann := inc.Annotation
				if _, _, aErr := library.CreateAnnotationTx(ctx, tx, nowMs, model.CreateAnnotationInput{
					AttachmentID: pa.att.ID,
					Type:         ann.Type,
					Text:         ann.Text,
					Comment:      ann.Comment,
					Color:        ann.Color,
					PageIndex:    ann.PageIndex,
					PageLabel:    ann.PageLabel,
					Rects:        ann.Rects,
					SortIndex:    ann.SortIndex,
				}); aErr != nil {
					return zoteroSingleItemOutcome{}, mapDomainError(aErr)
				}
				outcome.annotationsImported++
			}
			if _, err := syncAttachmentAnnotationsTx(ctx, deps.CommonDeps, tx, pa.att.ID, paperID); err != nil {
				return zoteroSingleItemOutcome{}, err
			}
		}
	}

	if args.IncludeNotes && len(item.Notes) > 0 {
		for _, zn := range item.Notes {
			body := strings.TrimSpace(zn.BodyMD)
			if body == "" {
				continue
			}
			ts := zn.UpdatedAt
			if ts <= 0 {
				ts = nowMs
			}
			if _, nErr := library.CreateNoteWithOriginTx(ctx, tx, ts, paperID, body, origin); nErr != nil {
				return zoteroSingleItemOutcome{}, mapDomainError(nErr)
			}
			outcome.notesImported++
		}
		if outcome.notesImported > 0 {
			if _, err := syncPaperNotesChunksTx(ctx, deps.CommonDeps, tx, paperID); err != nil {
				return zoteroSingleItemOutcome{}, err
			}
		}
	}

	if strings.TrimSpace(p.Abstract) != "" {
		if _, err := chunk.ReplacePaperAbstractTx(ctx, tx, paperID, p.Abstract, chunk.Options{}); err != nil {
			return zoteroSingleItemOutcome{}, errs.Wrap(errs.CodeInternal, "sync zotero abstract chunks", err)
		}
	}
	return outcome, nil
}

func applyZoteroItemSuccess(out *ImportZoteroOut, pi preparedZoteroItem, res zoteroSingleItemOutcome) {
	out.Counts.Imported++
	out.Counts.Attachments += res.attachmentsImported
	out.Counts.Notes += res.notesImported
	out.Counts.Annotations += res.annotationsImported
	out.Warnings = append(out.Warnings, res.warnings...)
	out.PaperIDs = append(out.PaperIDs, res.paperID)

	row := pi.previewRow
	row.Status = "imported"
	row.PaperID = res.paperID
	row.Attachments = res.attachmentsImported
	row.Notes = res.notesImported
	row.Annotations = res.annotationsImported
	appendPreviewRow(out, row)
}

func appendPreviewRow(out *ImportZoteroOut, row ZoteroImportPreviewItem) {
	if len(out.Preview) < zoteroMaxPreviewItems {
		out.Preview = append(out.Preview, row)
	} else {
		out.PreviewTruncated = true
	}
}

func zoteroProgressSnapshot(phase string, current, total int, out ImportZoteroOut) model.JobProgress {
	var summary map[string]any
	if raw, err := json.Marshal(out); err == nil {
		_ = json.Unmarshal(raw, &summary)
	}
	return model.JobProgress{
		Phase:   phase,
		Current: current,
		Total:   total,
		Summary: summary,
	}
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

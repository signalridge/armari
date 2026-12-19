package wire

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/domain/files"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/pathutil"
	"github.com/signalridge/armari/internal/platform/store"
)

const organizedSyncBatchSize = 200

// OrganizedSyncOptions configures syncing a pre-organized CSV manifest of PDFs
// (such as a PVE archive's organized-files.csv) into Armari's attachments table.
type OrganizedSyncOptions struct {
	// DBDir is the directory containing armari.db.
	DBDir string
	// LibraryDir is the managed attachment directory (required when LinkMode == "managed").
	LibraryDir string
	// CSVPath is the path to the organized CSV manifest.
	CSVPath string
	// RootDir optionally prefixes relative paths found in the CSV. Defaults to
	// the directory containing CSVPath.
	RootDir string
	// LinkMode is "linked" (default) or "managed".
	LinkMode string
	// Role is the default attachment role ("main", "supplement", or "other"; defaults to "main").
	Role string
	// CreateMissing creates paper rows when a CSV row has a title but no existing
	// matching paper in the database.
	CreateMissing bool
	// DryRun previews matches and planned writes without mutating SQLite or copying files.
	DryRun bool
}

// OrganizedSyncReport summarizes the outcome of RunOrganizedCSVSync.
type OrganizedSyncReport struct {
	CSVPath            string `json:"csvPath"`
	LinkMode           string `json:"linkMode"`
	DryRun             bool   `json:"dryRun"`
	RowsTotal          int    `json:"rowsTotal"`
	Matched            int    `json:"matched"`
	PapersCreated      int    `json:"papersCreated"`
	Inserted           int    `json:"inserted"`
	Updated            int    `json:"updated"`
	Unchanged          int    `json:"unchanged"`
	SkippedMissingFile int    `json:"skippedMissingFile"`
	SkippedNoPaper     int    `json:"skippedNoPaper"`
	SkippedConflict    int    `json:"skippedConflict,omitempty"`
	ElapsedMS          int64  `json:"elapsedMs"`
}

type organizedRow struct {
	paperID     string
	doi         string // normalized via ident.NormalizeDOI when valid
	rawDOI      string
	arxivID     string // normalized base arXiv ID via ident.NormalizeArXiv when valid
	rawArXiv    string
	citationKey string
	title       string
	year        int
	venue       string
	role        string
	rawPath     string
}

type organizedTitleIndex struct {
	byTitleYear map[string]string
	byTitle     map[string]string
}

func loadOrganizedTitleIndex(ctx context.Context, r *sql.DB) (*organizedTitleIndex, error) {
	idx := &organizedTitleIndex{
		byTitleYear: make(map[string]string),
		byTitle:     make(map[string]string),
	}
	rows, err := r.QueryContext(ctx, `SELECT id, title, COALESCE(year, 0) FROM papers WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("organized sync: preload titles: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, title string
		var year int
		if err := rows.Scan(&id, &title, &year); err != nil {
			return nil, fmt.Errorf("organized sync: scan title: %w", err)
		}
		idx.add(id, title, year)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("organized sync: iterate titles: %w", err)
	}
	return idx, nil
}

func (idx *organizedTitleIndex) add(paperID, title string, year int) {
	norm := strings.ToLower(strings.TrimSpace(title))
	if norm == "" {
		return
	}
	if _, ok := idx.byTitle[norm]; !ok {
		idx.byTitle[norm] = paperID
	}
	if year > 0 {
		k := fmt.Sprintf("%s\x00%d", norm, year)
		if _, ok := idx.byTitleYear[k]; !ok {
			idx.byTitleYear[k] = paperID
		}
	}
}

func (idx *organizedTitleIndex) lookup(title string, year int) (string, bool) {
	norm := strings.ToLower(strings.TrimSpace(title))
	if norm == "" {
		return "", false
	}
	if year > 0 {
		if id, ok := idx.byTitleYear[fmt.Sprintf("%s\x00%d", norm, year)]; ok {
			return id, true
		}
		return "", false
	}
	id, ok := idx.byTitle[norm]
	return id, ok
}

// RunOrganizedCSVSync streams a pre-organized CSV file in 200-row commit
// batches, skips SHA-256 hashing when (path, size, mtime) is unchanged, skips
// unreadable files instead of aborting, matches papers via normalized indexed
// equality + preloaded title index, and creates missing papers through
// library.Store.CreatePaperWithOriginTx (P1-10).
func RunOrganizedCSVSync(ctx context.Context, opts OrganizedSyncOptions) (OrganizedSyncReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	start := time.Now()

	dbDir := strings.TrimSpace(opts.DBDir)
	if dbDir == "" {
		return OrganizedSyncReport{}, errs.New(errs.CodeInvalidArgument, "organized sync: DBDir is required")
	}
	csvPath := strings.TrimSpace(opts.CSVPath)
	if csvPath == "" {
		return OrganizedSyncReport{}, errs.New(errs.CodeInvalidArgument, "organized sync: --csv path is required")
	}
	linkMode := strings.ToLower(strings.TrimSpace(opts.LinkMode))
	if linkMode == "" {
		linkMode = "linked"
	}
	if linkMode != "linked" && linkMode != "managed" {
		return OrganizedSyncReport{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("organized sync: invalid link mode %q (want linked or managed)", linkMode))
	}
	if linkMode == "managed" && strings.TrimSpace(opts.LibraryDir) == "" {
		return OrganizedSyncReport{}, errs.New(errs.CodeInvalidArgument, "organized sync: LibraryDir is required for managed link mode")
	}
	defaultRole := strings.ToLower(strings.TrimSpace(opts.Role))
	if defaultRole == "" {
		defaultRole = "main"
	}
	if defaultRole != "main" && defaultRole != "supplement" && defaultRole != "other" {
		return OrganizedSyncReport{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("organized sync: invalid role %q", defaultRole))
	}

	rootDir := strings.TrimSpace(opts.RootDir)
	if rootDir == "" {
		rootDir = filepath.Dir(csvPath)
	}

	rows, err := readOrganizedCSV(csvPath, defaultRole)
	if err != nil {
		return OrganizedSyncReport{}, err
	}

	// MF-1: DryRun MUST open strictly read-only without auto-migrating or
	// mutating any database bytes.
	var db *store.DB
	if opts.DryRun {
		db, err = store.OpenExisting(ctx, dbDir, store.Options{})
		if err != nil {
			if errors.Is(err, store.ErrSchemaMismatch) {
				return OrganizedSyncReport{}, errs.Wrap(errs.CodeConflict, "library database requires schema upgrade before --dry-run preview (open library once or run without --dry-run)", err)
			}
			if errors.Is(err, store.ErrStoreNotFound) {
				return OrganizedSyncReport{}, errs.Wrap(errs.CodeNotFound, "library database not found", err)
			}
			return OrganizedSyncReport{}, errs.Wrap(errs.CodeUnavailable, "open library database read-only", err)
		}
	} else {
		db, err = store.Open(ctx, dbDir, store.Options{Exclusive: true})
		if err != nil {
			if errors.Is(err, store.ErrLockBusy) {
				return OrganizedSyncReport{}, errs.Wrap(errs.CodeConflict, "library database is locked by another running Armari process", err)
			}
			return OrganizedSyncReport{}, errs.Wrap(errs.CodeUnavailable, "open library database", err)
		}
	}
	defer func() { _ = db.Close() }()

	libStore, err := library.New(db)
	if err != nil {
		return OrganizedSyncReport{}, fmt.Errorf("organized sync: init library store: %w", err)
	}

	titleIdx, err := loadOrganizedTitleIndex(ctx, db.Reader())
	if err != nil {
		return OrganizedSyncReport{}, err
	}

	var libRoot *os.Root
	if !opts.DryRun && linkMode == "managed" {
		if err := os.MkdirAll(opts.LibraryDir, 0o755); err != nil {
			return OrganizedSyncReport{}, fmt.Errorf("organized sync: create library dir: %w", err)
		}
		libRoot, err = os.OpenRoot(opts.LibraryDir)
		if err != nil {
			return OrganizedSyncReport{}, fmt.Errorf("organized sync: open library root: %w", err)
		}
		defer func() { _ = libRoot.Close() }()
	}

	rep := OrganizedSyncReport{
		CSVPath:   csvPath,
		LinkMode:  linkMode,
		DryRun:    opts.DryRun,
		RowsTotal: len(rows),
	}

	type plannedWrite struct {
		paperID        string
		createPaper    bool
		title          string
		year           int
		venue          string
		doi            string
		arxivID        string
		citationKey    string
		role           string
		linkMode       string
		storedPath     string
		oldManagedPath string
		srcAbsPath     string
		sha256         string
		size           int64
		mtime          int64
		existingAttID  string
	}

	// Track planned writes within the active batch (or across the whole CSV in DryRun).
	plannedByDOI := make(map[string]string)
	plannedByArXiv := make(map[string]string)
	plannedByCiteKey := make(map[string]string)
	plannedMainIdx := make(map[string]int)      // paperID -> index in plans
	plannedPathOwner := make(map[string]string) // storedPath -> paperID
	plannedPairIdx := make(map[string]int)      // paperID+"\x00"+storedPath -> index in plans
	var plans []plannedWrite

	lookupPlannedPaper := func(row organizedRow) (string, bool) {
		if row.doi != "" {
			if id, ok := plannedByDOI[row.doi]; ok {
				return id, true
			}
		}
		if row.arxivID != "" {
			if id, ok := plannedByArXiv[row.arxivID]; ok {
				return id, true
			}
		}
		if row.citationKey != "" {
			if id, ok := plannedByCiteKey[row.citationKey]; ok {
				return id, true
			}
		}
		return "", false
	}
	registerPlannedPaper := func(paperID string, row organizedRow) {
		if row.doi != "" {
			plannedByDOI[row.doi] = paperID
		}
		if row.arxivID != "" {
			plannedByArXiv[row.arxivID] = paperID
		}
		if row.citationKey != "" {
			plannedByCiteKey[row.citationKey] = paperID
		}
		titleIdx.add(paperID, row.title, row.year)
	}

	flushBatch := func() error {
		if opts.DryRun || len(plans) == 0 {
			return nil
		}
		// MF-2: stage managed files to non-overwriting paths inside libRoot before
		// committing SQLite. If the DB tx fails, remove only newly staged files so
		// existing managed files and DB SHAs stay strictly consistent.
		var copiedPaths []string
		cleanupCopied := func() {
			for _, rel := range copiedPaths {
				_ = libRoot.Remove(filepath.FromSlash(rel))
			}
		}
		for _, pl := range plans {
			if pl.linkMode == "managed" {
				if err := copyFileAtomicInRoot(pl.srcAbsPath, libRoot, pl.storedPath, pl.sha256); err != nil {
					cleanupCopied()
					return fmt.Errorf("organized sync: copy managed file %s: %w", pl.srcAbsPath, err)
				}
				copiedPaths = append(copiedPaths, pl.storedPath)
			}
		}

		nowMS := time.Now().UnixMilli()
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			for _, pl := range plans {
				if pl.createPaper {
					p := &model.Paper{
						ID:          pl.paperID,
						Status:      model.StatusOK,
						Type:        "article",
						Title:       pl.title,
						Venue:       pl.venue,
						DOI:         pl.doi,
						ArXivID:     pl.arxivID,
						CitationKey: pl.citationKey,
						AddedAt:     nowMS,
						UpdatedAt:   nowMS,
					}
					if pl.year > 0 {
						y := pl.year
						p.Year = &y
					}
					if err := libStore.CreatePaperWithOriginTx(ctx, tx, p, "organized-sync"); err != nil {
						return fmt.Errorf("create paper %s: %w", pl.paperID, err)
					}
				}
				if pl.existingAttID != "" {
					// MF-3A: reset stale page_count/has_text_layer and clear stale
					// paper_docs + paper_body_fts atomically when SHA changes.
					if _, err := tx.ExecContext(ctx, `
						UPDATE attachments
						SET link_mode = ?, path = ?, sha256 = ?, size = ?, mtime = ?,
						    page_count = CASE WHEN sha256 = ? THEN page_count ELSE NULL END,
						    has_text_layer = CASE WHEN sha256 = ? THEN has_text_layer ELSE NULL END,
						    state = 'ok'
						WHERE id = ?
					`, pl.linkMode, pl.storedPath, pl.sha256, pl.size, pl.mtime, pl.sha256, pl.sha256, pl.existingAttID); err != nil {
						return fmt.Errorf("update attachment %s: %w", pl.existingAttID, err)
					}
					if err := parse.ClearStaleCurrentTx(ctx, tx, pl.existingAttID); err != nil {
						return fmt.Errorf("clear stale paper_docs %s: %w", pl.existingAttID, err)
					}
				} else {
					attUUID, uErr := uuid.NewV7()
					if uErr != nil {
						return uErr
					}
					if _, err := tx.ExecContext(ctx, `
						INSERT INTO attachments(
							id, paper_id, role, link_mode, path, content_type,
							sha256, size, mtime, page_count, has_text_layer, state, added_at
						) VALUES (?, ?, ?, ?, ?, 'application/pdf', ?, ?, ?, NULL, NULL, 'ok', ?)
					`, attUUID.String(), pl.paperID, pl.role, pl.linkMode, pl.storedPath, pl.sha256, pl.size, pl.mtime, nowMS); err != nil {
						return fmt.Errorf("insert attachment for %s: %w", pl.paperID, err)
					}
				}
			}
			return nil
		}); err != nil {
			cleanupCopied()
			return fmt.Errorf("organized sync: commit batch: %w", err)
		}

		// SQLite commit succeeded: remove superseded managed files whose paths moved.
		for _, pl := range plans {
			if pl.oldManagedPath != "" && pl.oldManagedPath != pl.storedPath {
				_ = libRoot.Remove(filepath.FromSlash(pl.oldManagedPath))
			}
		}

		// Reset batch-local planning maps; committed rows are now visible in SQLite & titleIdx.
		plans = plans[:0]
		clear(plannedByDOI)
		clear(plannedByArXiv)
		clear(plannedByCiteKey)
		clear(plannedMainIdx)
		clear(plannedPathOwner)
		clear(plannedPairIdx)
		return nil
	}

	for _, row := range rows {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		absPath, ok := resolveOrganizedFilePath(row.rawPath, rootDir)
		if !ok {
			rep.SkippedMissingFile++
			continue
		}
		info, statErr := os.Stat(absPath)
		if statErr != nil || info.IsDir() {
			rep.SkippedMissingFile++
			continue
		}
		baseName := filepath.Base(absPath)
		if baseName == "" || baseName == "." || baseName == ".." {
			rep.SkippedMissingFile++
			continue
		}
		mtime := info.ModTime().UnixMilli()
		size := info.Size()

		paperID, found, mErr := matchPaperForOrganizedRow(ctx, db.Reader(), titleIdx, row)
		if mErr != nil {
			return rep, mErr
		}
		matchedInBatch := false
		if !found {
			if pid, ok := lookupPlannedPaper(row); ok {
				paperID = pid
				found = true
				matchedInBatch = true
			}
		}
		createPaper := false
		if !found {
			if !opts.CreateMissing || strings.TrimSpace(row.title) == "" {
				rep.SkippedNoPaper++
				continue
			}
			u, uErr := uuid.NewV7()
			if uErr != nil {
				return rep, uErr
			}
			paperID = u.String()
			createPaper = true
		}

		storedPath := absPath
		var paperDirRel, safeBase string
		if linkMode == "managed" {
			var dirErr error
			paperDirRel, dirErr = files.PaperDirRel(paperID)
			if dirErr != nil {
				rep.SkippedConflict++
				continue
			}
			safeBase = files.SanitizeFilename(baseName, 0)
			if safeBase == "" {
				safeBase = "document.pdf"
			}
			storedPath = path.Join(paperDirRel, safeBase)
		}

		// Guard UNIQUE attachments_path across both persisted rows and current batch.
		if owner, taken := plannedPathOwner[storedPath]; taken && owner != paperID {
			rep.SkippedConflict++
			continue
		}
		dbOwner, dbOwnerErr := findAttachmentOwnerByPath(ctx, db.Reader(), storedPath)
		if dbOwnerErr != nil {
			return rep, dbOwnerErr
		}
		if dbOwner != "" && dbOwner != paperID {
			rep.SkippedConflict++
			continue
		}

		var (
			existID   string
			existMode string
			existPath string
			existSHA  string
			existSize int64
			existMt   int64
			existSt   string
		)
		if !createPaper && !matchedInBatch {
			existID, existMode, existPath, existSHA, existSize, existMt, existSt, err = findExistingAttachment(ctx, db.Reader(), paperID, row.role, storedPath)
			if err != nil {
				return rep, err
			}
			// P1-10 fast path: skip reading/hashing the PDF on disk (critical on 600 GiB NFS)
			// when link_mode, path, size, mtime, and ok state all match the existing row.
			if existID != "" && existMode == linkMode && existPath == storedPath && existSize == size && existMt == mtime && existSt == "ok" && existSHA != "" {
				plannedPathOwner[storedPath] = paperID
				rep.Matched++
				rep.Unchanged++
				continue
			}
		}

		// Hash only when the file is new or modified; skip unreadable files cleanly instead of aborting.
		sha, hashErr := hashFileSHA256(absPath)
		if hashErr != nil {
			slog.Warn("organized sync: skipping unreadable file", "path", absPath, "err", hashErr)
			rep.SkippedMissingFile++
			continue
		}

		// Deduplicate within the active batch for identical (paperID, storedPath)
		// or duplicate role='main' attachments on the same paper.
		pairKey := paperID + "\x00" + storedPath
		if prevIdx, dupPair := plannedPairIdx[pairKey]; dupPair {
			plans[prevIdx].srcAbsPath = absPath
			plans[prevIdx].sha256 = sha
			plans[prevIdx].size = size
			plans[prevIdx].mtime = mtime
			rep.Unchanged++
			continue
		}
		if row.role == "main" {
			if prevIdx, dupMain := plannedMainIdx[paperID]; dupMain {
				oldPath := plans[prevIdx].storedPath
				if oldPath != storedPath {
					delete(plannedPathOwner, oldPath)
					delete(plannedPairIdx, paperID+"\x00"+oldPath)
				}
				plans[prevIdx].storedPath = storedPath
				plans[prevIdx].srcAbsPath = absPath
				plans[prevIdx].sha256 = sha
				plans[prevIdx].size = size
				plans[prevIdx].mtime = mtime
				plannedPathOwner[storedPath] = paperID
				plannedPairIdx[pairKey] = prevIdx
				rep.Unchanged++
				continue
			}
		}

		if createPaper {
			registerPlannedPaper(paperID, row)
			rep.PapersCreated++
		} else {
			rep.Matched++
		}

		oldManagedPath := ""
		if existID != "" {
			if existMode == linkMode && existPath == storedPath && existSHA == sha && existSize == size && existMt == mtime && existSt == "ok" {
				plannedPathOwner[storedPath] = paperID
				rep.Unchanged++
				continue
			}
			// MF-2: when replacing an existing managed file with new content,
			// write to a distinct SHA-suffixed filename in papers/<shard>/<paperID>/
			// so a failed SQL commit never overwrites or corrupts the old PDF.
			if linkMode == "managed" && existMode == "managed" && existPath != "" && existSHA != sha {
				oldManagedPath = existPath
				if storedPath == existPath {
					ext := path.Ext(safeBase)
					stem := strings.TrimSuffix(safeBase, ext)
					suffix := "-" + sha[:min(8, len(sha))]
					storedPath = path.Join(paperDirRel, pathutil.BuildBoundedFilename(stem, suffix, ext, files.MaxFilenameBytes))
					pairKey = paperID + "\x00" + storedPath
				}
			}
			rep.Updated++
		} else {
			rep.Inserted++
		}

		doiToWrite := row.doi
		if doiToWrite == "" {
			doiToWrite = row.rawDOI
		}
		arxivToWrite := row.arxivID
		if arxivToWrite == "" {
			arxivToWrite = row.rawArXiv
		}

		planIdx := len(plans)
		plans = append(plans, plannedWrite{
			paperID:        paperID,
			createPaper:    createPaper,
			title:          row.title,
			year:           row.year,
			venue:          row.venue,
			doi:            doiToWrite,
			arxivID:        arxivToWrite,
			citationKey:    row.citationKey,
			role:           row.role,
			linkMode:       linkMode,
			storedPath:     storedPath,
			oldManagedPath: oldManagedPath,
			srcAbsPath:     absPath,
			sha256:         sha,
			size:           size,
			mtime:          mtime,
			existingAttID:  existID,
		})
		plannedPathOwner[storedPath] = paperID
		plannedPairIdx[pairKey] = planIdx
		if row.role == "main" {
			plannedMainIdx[paperID] = planIdx
		}

		if !opts.DryRun && len(plans) >= organizedSyncBatchSize {
			if err := flushBatch(); err != nil {
				return rep, err
			}
		}
	}

	if err := flushBatch(); err != nil {
		return rep, err
	}

	rep.ElapsedMS = time.Since(start).Milliseconds()
	return rep, nil
}

func readOrganizedCSV(csvPath, defaultRole string) ([]organizedRow, error) {
	f, err := os.Open(csvPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errs.New(errs.CodeNotFound, fmt.Sprintf("organized CSV not found: %s", csvPath))
		}
		return nil, errs.Wrap(errs.CodeInvalidArgument, "open organized CSV", err)
	}
	defer func() { _ = f.Close() }()

	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	header, err := r.Read()
	if err != nil {
		return nil, errs.Wrap(errs.CodeInvalidArgument, "read organized CSV header", err)
	}
	colIdx := make(map[string]int, len(header))
	for i, raw := range header {
		h := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(raw, "\ufeff")))
		colIdx[h] = i
	}
	get := func(rec []string, names ...string) string {
		for _, n := range names {
			if idx, ok := colIdx[n]; ok && idx < len(rec) {
				if v := strings.TrimSpace(rec[idx]); v != "" {
					return v
				}
			}
		}
		return ""
	}
	hasPathCol := false
	for _, k := range []string{"file_path", "path", "pdf_path", "dest_path", "target_path", "local_path", "relative_path", "filename"} {
		if _, ok := colIdx[k]; ok {
			hasPathCol = true
			break
		}
	}
	if !hasPathCol {
		return nil, errs.New(errs.CodeInvalidArgument, "organized CSV must contain a path column (file_path, path, pdf_path, dest_path, relative_path, or filename)")
	}

	var rows []organizedRow
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, errs.Wrap(errs.CodeInvalidArgument, "parse organized CSV row", err)
		}
		rawPath := get(rec, "file_path", "path", "pdf_path", "dest_path", "target_path", "local_path", "relative_path", "filename")
		if rawPath == "" {
			continue
		}
		role := strings.ToLower(get(rec, "role"))
		if role != "main" && role != "supplement" && role != "other" {
			role = defaultRole
		}
		yr, _ := strconv.Atoi(get(rec, "year"))
		rawDOI := get(rec, "doi")
		normDOI := ""
		if rawDOI != "" {
			if d, ok := ident.NormalizeDOI(rawDOI); ok {
				normDOI = d
			} else {
				normDOI = strings.ToLower(rawDOI)
			}
		}
		rawArXiv := get(rec, "arxiv_id", "arxiv")
		normArXiv := ""
		if rawArXiv != "" {
			if id, _, ok := ident.NormalizeArXiv(rawArXiv); ok {
				normArXiv = id
			} else {
				normArXiv = strings.ToLower(rawArXiv)
			}
		}
		rows = append(rows, organizedRow{
			paperID:     get(rec, "paper_id", "id"),
			doi:         normDOI,
			rawDOI:      rawDOI,
			arxivID:     normArXiv,
			rawArXiv:    rawArXiv,
			citationKey: get(rec, "citation_key", "citekey"),
			title:       get(rec, "title"),
			year:        yr,
			venue:       get(rec, "venue"),
			role:        role,
			rawPath:     rawPath,
		})
	}
	return rows, nil
}

func resolveOrganizedFilePath(rawPath, rootDir string) (string, bool) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", false
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(rootDir, p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	return abs, true
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashReaderSHA256(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFileAtomicInRoot(src string, root *os.Root, relDst, wantSHA string) error {
	cleanRel := filepath.Clean(filepath.FromSlash(relDst))
	if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) || filepath.IsAbs(cleanRel) {
		return fmt.Errorf("invalid managed path %q", relDst)
	}
	if existing, err := root.Open(cleanRel); err == nil {
		existingSHA, herr := hashReaderSHA256(existing)
		_ = existing.Close()
		if herr == nil && existingSHA == wantSHA {
			return nil
		}
	}
	dir := filepath.Dir(cleanRel)
	if dir != "." && dir != "" {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	tmpUUID, err := uuid.NewV7()
	if err != nil {
		return err
	}
	tmpRel := filepath.Join(dir, ".armari-sync-"+tmpUUID.String())
	tmp, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmpRel) }()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return root.Rename(tmpRel, cleanRel)
}

func findAttachmentOwnerByPath(ctx context.Context, r *sql.DB, storedPath string) (string, error) {
	var owner string
	err := r.QueryRowContext(ctx, `SELECT paper_id FROM attachments WHERE path = ? LIMIT 1`, storedPath).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return owner, nil
}

// matchPaperForOrganizedRow uses indexed equality lookups (papers PK, papers_doi,
// papers_arxiv, papers_citekey) and the preloaded O(1) in-memory title index
// instead of O(N) lower(doi)/lower(title) table scans (P1-10).
func matchPaperForOrganizedRow(ctx context.Context, r *sql.DB, titleIdx *organizedTitleIndex, row organizedRow) (string, bool, error) {
	var id string
	if row.paperID != "" {
		err := r.QueryRowContext(ctx, `SELECT id FROM papers WHERE id = ? AND deleted_at IS NULL`, row.paperID).Scan(&id)
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}
	if row.doi != "" {
		err := r.QueryRowContext(ctx, `SELECT id FROM papers WHERE doi IS NOT NULL AND (doi = ? OR doi = ?) AND deleted_at IS NULL LIMIT 1`, row.doi, row.rawDOI).Scan(&id)
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}
	if row.arxivID != "" {
		err := r.QueryRowContext(ctx, `SELECT id FROM papers WHERE arxiv_id IS NOT NULL AND (arxiv_id = ? OR arxiv_id = ?) AND deleted_at IS NULL LIMIT 1`, row.arxivID, row.rawArXiv).Scan(&id)
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}
	if row.citationKey != "" {
		err := r.QueryRowContext(ctx, `SELECT id FROM papers WHERE citation_key IS NOT NULL AND citation_key = ? AND deleted_at IS NULL LIMIT 1`, row.citationKey).Scan(&id)
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}
	if row.title != "" && titleIdx != nil {
		if id, ok := titleIdx.lookup(row.title, row.year); ok {
			return id, true, nil
		}
	}
	return "", false, nil
}

func findExistingAttachment(ctx context.Context, r *sql.DB, paperID, role, storedPath string) (id, linkMode, path, sha string, size, mtime int64, state string, err error) {
	// First match by paper_id + path.
	err = r.QueryRowContext(ctx, `
		SELECT id, link_mode, path, COALESCE(sha256, ''), size, mtime, state
		FROM attachments
		WHERE paper_id = ? AND path = ?
		LIMIT 1
	`, paperID, storedPath).Scan(&id, &linkMode, &path, &sha, &size, &mtime, &state)
	if err == nil {
		return id, linkMode, path, sha, size, mtime, state, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", "", "", 0, 0, "", err
	}
	// For role='main', enforce single main attachment per paper by updating existing main.
	if role == "main" {
		err = r.QueryRowContext(ctx, `
			SELECT id, link_mode, path, COALESCE(sha256, ''), size, mtime, state
			FROM attachments
			WHERE paper_id = ? AND role = 'main'
			LIMIT 1
		`, paperID).Scan(&id, &linkMode, &path, &sha, &size, &mtime, &state)
		if err == nil {
			return id, linkMode, path, sha, size, mtime, state, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", "", "", "", 0, 0, "", err
		}
	}
	return "", "", "", "", 0, 0, "", nil
}

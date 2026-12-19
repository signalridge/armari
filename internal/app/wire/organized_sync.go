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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/platform/errs"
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
	doi         string
	arxivID     string
	citationKey string
	title       string
	year        int
	venue       string
	role        string
	rawPath     string
}

// RunOrganizedCSVSync reads a pre-organized CSV file, resolves each file's real
// size/mtime/SHA-256 on disk, matches existing papers (or creates them when
// CreateMissing is set), and idempotently inserts or updates attachment rows.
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

	db, err := store.Open(ctx, dbDir, store.Options{Exclusive: true})
	if err != nil {
		if errors.Is(err, store.ErrLockBusy) {
			return OrganizedSyncReport{}, errs.Wrap(errs.CodeConflict, "library database is locked by another running Armari process", err)
		}
		return OrganizedSyncReport{}, errs.Wrap(errs.CodeUnavailable, "open library database", err)
	}
	defer func() { _ = db.Close() }()

	rep := OrganizedSyncReport{
		CSVPath:   csvPath,
		LinkMode:  linkMode,
		DryRun:    opts.DryRun,
		RowsTotal: len(rows),
	}

	type plannedWrite struct {
		paperID       string
		createPaper   bool
		title         string
		year          int
		venue         string
		doi           string
		arxivID       string
		citationKey   string
		role          string
		linkMode      string
		storedPath    string
		srcAbsPath    string
		sha256        string
		size          int64
		mtime         int64
		existingAttID string
	}

	// Track in-batch planned papers and attachments so duplicate CSV rows or
	// cross-paper path collisions never abort an entire 200-row commit batch.
	plannedByDOI := make(map[string]string)
	plannedByArXiv := make(map[string]string)
	plannedByCiteKey := make(map[string]string)
	plannedByTitleYear := make(map[string]string)
	plannedMainIdx := make(map[string]int)      // paperID -> index in plans
	plannedPathOwner := make(map[string]string) // storedPath -> paperID
	plannedPairIdx := make(map[string]int)      // paperID+"\x00"+storedPath -> index in plans

	lookupPlannedPaper := func(row organizedRow) (string, bool) {
		if row.doi != "" {
			if id, ok := plannedByDOI[strings.ToLower(row.doi)]; ok {
				return id, true
			}
		}
		if row.arxivID != "" {
			if id, ok := plannedByArXiv[strings.ToLower(row.arxivID)]; ok {
				return id, true
			}
		}
		if row.citationKey != "" {
			if id, ok := plannedByCiteKey[row.citationKey]; ok {
				return id, true
			}
		}
		if row.title != "" {
			tk := fmt.Sprintf("%s\x00%d", strings.ToLower(strings.TrimSpace(row.title)), row.year)
			if id, ok := plannedByTitleYear[tk]; ok {
				return id, true
			}
		}
		return "", false
	}
	registerPlannedPaper := func(paperID string, row organizedRow) {
		if row.doi != "" {
			plannedByDOI[strings.ToLower(row.doi)] = paperID
		}
		if row.arxivID != "" {
			plannedByArXiv[strings.ToLower(row.arxivID)] = paperID
		}
		if row.citationKey != "" {
			plannedByCiteKey[row.citationKey] = paperID
		}
		if row.title != "" {
			tk := fmt.Sprintf("%s\x00%d", strings.ToLower(strings.TrimSpace(row.title)), row.year)
			plannedByTitleYear[tk] = paperID
		}
	}

	var plans []plannedWrite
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
		sha, hashErr := hashFileSHA256(absPath)
		if hashErr != nil {
			return rep, fmt.Errorf("organized sync: hash %s: %w", absPath, hashErr)
		}

		paperID, found, mErr := matchPaperForOrganizedRow(ctx, db.Reader(), row)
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

		baseName := filepath.Base(absPath)
		if baseName == "" || baseName == "." || baseName == ".." {
			rep.SkippedMissingFile++
			continue
		}
		storedPath := absPath
		if linkMode == "managed" {
			storedPath = filepath.ToSlash(filepath.Join(paperID, baseName))
		}

		// Guard UNIQUE attachments_path across both persisted rows and earlier
		// rows in this CSV batch so one collision never aborts the batch.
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

		mtime := info.ModTime().UnixMilli()
		size := info.Size()

		// Deduplicate within the same CSV batch for identical (paperID, storedPath)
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
		}

		if createPaper {
			registerPlannedPaper(paperID, row)
			rep.PapersCreated++
		} else {
			rep.Matched++
		}

		if existID != "" {
			if existMode == linkMode && existPath == storedPath && existSHA == sha && existSize == size && existMt == mtime && existSt == "ok" {
				plannedPathOwner[storedPath] = paperID
				rep.Unchanged++
				continue
			}
			rep.Updated++
		} else {
			rep.Inserted++
		}

		planIdx := len(plans)
		plans = append(plans, plannedWrite{
			paperID:       paperID,
			createPaper:   createPaper,
			title:         row.title,
			year:          row.year,
			venue:         row.venue,
			doi:           row.doi,
			arxivID:       row.arxivID,
			citationKey:   row.citationKey,
			role:          row.role,
			linkMode:      linkMode,
			storedPath:    storedPath,
			srcAbsPath:    absPath,
			sha256:        sha,
			size:          size,
			mtime:         mtime,
			existingAttID: existID,
		})
		plannedPathOwner[storedPath] = paperID
		plannedPairIdx[pairKey] = planIdx
		if row.role == "main" {
			plannedMainIdx[paperID] = planIdx
		}
	}

	if opts.DryRun || len(plans) == 0 {
		rep.ElapsedMS = time.Since(start).Milliseconds()
		return rep, nil
	}

	var libRoot *os.Root
	if linkMode == "managed" {
		if err := os.MkdirAll(opts.LibraryDir, 0o755); err != nil {
			return rep, fmt.Errorf("organized sync: create library dir: %w", err)
		}
		libRoot, err = os.OpenRoot(opts.LibraryDir)
		if err != nil {
			return rep, fmt.Errorf("organized sync: open library root: %w", err)
		}
		defer func() { _ = libRoot.Close() }()
	}

	// Apply in bounded batches.
	for i := 0; i < len(plans); i += organizedSyncBatchSize {
		end := min(len(plans), i+organizedSyncBatchSize)
		chunk := plans[i:end]

		// Perform managed copies confined inside os.Root before committing DB rows.
		for _, pl := range chunk {
			if pl.linkMode == "managed" {
				if err := copyFileAtomicInRoot(pl.srcAbsPath, libRoot, pl.storedPath, pl.sha256); err != nil {
					return rep, fmt.Errorf("organized sync: copy managed file %s: %w", pl.srcAbsPath, err)
				}
			}
		}

		nowMS := time.Now().UnixMilli()
		if err := db.WithTx(ctx, func(tx *sql.Tx) error {
			for _, pl := range chunk {
				if pl.createPaper {
					var nextSeq int64
					if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM papers`).Scan(&nextSeq); err != nil {
						return err
					}
					var yearVal any
					if pl.year > 0 {
						yearVal = pl.year
					}
					var doiVal, arxivVal, keyVal any
					if pl.doi != "" {
						doiVal = pl.doi
					}
					if pl.arxivID != "" {
						arxivVal = pl.arxivID
					}
					if pl.citationKey != "" {
						keyVal = pl.citationKey
					}
					if _, err := tx.ExecContext(ctx, `
						INSERT INTO papers(id, seq, status, type, title, year, venue, doi, arxiv_id, citation_key, added_at, updated_at)
						VALUES (?, ?, 'ok', 'article', ?, ?, ?, ?, ?, ?, ?, ?)
					`, pl.paperID, nextSeq, pl.title, yearVal, pl.venue, doiVal, arxivVal, keyVal, nowMS, nowMS); err != nil {
						return fmt.Errorf("insert paper %s: %w", pl.paperID, err)
					}
					if err := ftsindex.ReplacePaper(ctx, tx, nextSeq, ftsindex.PaperDoc{
						Title: pl.title,
						Venue: pl.venue,
					}); err != nil {
						return fmt.Errorf("index paper %s: %w", pl.paperID, err)
					}
				}
				if pl.existingAttID != "" {
					if _, err := tx.ExecContext(ctx, `
						UPDATE attachments
						SET link_mode = ?, path = ?, sha256 = ?, size = ?, mtime = ?, state = 'ok'
						WHERE id = ?
					`, pl.linkMode, pl.storedPath, pl.sha256, pl.size, pl.mtime, pl.existingAttID); err != nil {
						return fmt.Errorf("update attachment %s: %w", pl.existingAttID, err)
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
			return rep, fmt.Errorf("organized sync: commit batch: %w", err)
		}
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
		rows = append(rows, organizedRow{
			paperID:     get(rec, "paper_id", "id"),
			doi:         get(rec, "doi"),
			arxivID:     get(rec, "arxiv_id", "arxiv"),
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

func matchPaperForOrganizedRow(ctx context.Context, r *sql.DB, row organizedRow) (string, bool, error) {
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
		err := r.QueryRowContext(ctx, `SELECT id FROM papers WHERE lower(doi) = lower(?) AND deleted_at IS NULL LIMIT 1`, row.doi).Scan(&id)
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}
	if row.arxivID != "" {
		err := r.QueryRowContext(ctx, `SELECT id FROM papers WHERE lower(arxiv_id) = lower(?) AND deleted_at IS NULL LIMIT 1`, row.arxivID).Scan(&id)
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}
	if row.citationKey != "" {
		err := r.QueryRowContext(ctx, `SELECT id FROM papers WHERE citation_key = ? AND deleted_at IS NULL LIMIT 1`, row.citationKey).Scan(&id)
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}
	if row.title != "" {
		var err error
		if row.year > 0 {
			err = r.QueryRowContext(ctx, `SELECT id FROM papers WHERE lower(trim(title)) = lower(trim(?)) AND year = ? AND deleted_at IS NULL LIMIT 1`, row.title, row.year).Scan(&id)
		} else {
			err = r.QueryRowContext(ctx, `SELECT id FROM papers WHERE lower(trim(title)) = lower(trim(?)) AND deleted_at IS NULL LIMIT 1`, row.title).Scan(&id)
		}
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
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

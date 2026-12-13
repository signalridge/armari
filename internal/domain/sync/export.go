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
	"sort"
	"strings"

	"github.com/google/uuid"
)

const (
	gitAttributesContent = "*.pdf filter=lfs diff=lfs merge=lfs -text\n"
	gitIgnoreContent     = "derived/\n"
)

// ExportOptions controls how SQLite user data is exported into the sync directory.
type ExportOptions struct {
	LibraryDir             string
	MetaOutputDir          string // optional; when set, write metadata files here without mutating LibraryDir
	StateDir               string
	IncludePrivate         bool
	ConvertLinkedToManaged bool
	SkipPDFs               bool
	SinceUpdatedAt         int64
	Full                   bool
}

// ExportReport summarizes an Export run.
type ExportReport struct {
	LibraryID        string
	ExportedPapers   int
	FilesWritten     int
	SkippedPrivate   int
	SyncedFiles      []string
	RemovedSyncPaths []string
	PrivatePaperDirs []string
	PaperVersions    map[string]PaperVersionSig
	GlobalsSig       string
}

// Export writes deterministic sync files into opts.LibraryDir from db
// (spec.md §19.3). Only non-private papers (unless IncludePrivate is true)
// modified at or after SinceUpdatedAt (or all eligible papers when Full is true
// or SinceUpdatedAt <= 0) are exported.
func Export(ctx context.Context, db *sql.DB, opts ExportOptions) (*ExportReport, error) {
	if opts.LibraryDir == "" {
		return nil, errors.New("sync: library directory is required for export")
	}
	if db == nil {
		return nil, errors.New("sync: database handle is required for export")
	}
	outDir := opts.MetaOutputDir
	if outDir == "" {
		outDir = opts.LibraryDir
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("create export output dir: %w", err)
	}
	if opts.MetaOutputDir == "" {
		if err := os.MkdirAll(opts.LibraryDir, 0o755); err != nil {
			return nil, fmt.Errorf("create library dir: %w", err)
		}
	}

	report := &ExportReport{}
	paperVersions, err := CapturePaperVersionSnapshot(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("capture paper versions: %w", err)
	}
	report.PaperVersions = paperVersions

	if changed, err := writeFileIfChanged(filepath.Join(outDir, ".gitattributes"), []byte(gitAttributesContent)); err != nil {
		return nil, fmt.Errorf("write .gitattributes: %w", err)
	} else if changed {
		report.FilesWritten++
	}
	report.SyncedFiles = append(report.SyncedFiles, ".gitattributes")

	if changed, err := writeFileIfChanged(filepath.Join(outDir, ".gitignore"), []byte(gitIgnoreContent)); err != nil {
		return nil, fmt.Errorf("write .gitignore: %w", err)
	} else if changed {
		report.FilesWritten++
	}
	report.SyncedFiles = append(report.SyncedFiles, ".gitignore")

	libID, err := ensureLibraryID(ctx, db, opts.LibraryDir)
	if err != nil {
		return nil, fmt.Errorf("resolve library id: %w", err)
	}
	report.LibraryID = libID

	metaBytes, err := MarshalDeterministicJSON(ArmariMeta{
		FormatVersion: SyncFormatVersion,
		LibraryID:     libID,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal armari.json: %w", err)
	}
	if changed, err := writeFileIfChanged(filepath.Join(outDir, "armari.json"), metaBytes); err != nil {
		return nil, fmt.Errorf("write armari.json: %w", err)
	} else if changed {
		report.FilesWritten++
	}
	report.SyncedFiles = append(report.SyncedFiles, "armari.json")

	if n, globalsSig, err := exportGlobals(ctx, db, outDir, opts.IncludePrivate); err != nil {
		return nil, err
	} else {
		report.FilesWritten += n
		report.GlobalsSig = globalsSig
	}
	report.SyncedFiles = append(report.SyncedFiles,
		"collections.json", "tags.json", "smart-filters.json", "extraction-schemas.json")

	paperIDs, skippedPrivate, curFingerprints, err := selectPapersForExport(ctx, db, opts)
	if err != nil {
		return nil, err
	}
	report.SkippedPrivate = skippedPrivate

	for _, pid := range paperIDs {
		n, pFiles, err := exportOnePaper(ctx, db, opts, pid)
		if err != nil {
			return nil, fmt.Errorf("export paper %s: %w", pid, err)
		}
		report.ExportedPapers++
		report.FilesWritten += n
		report.SyncedFiles = append(report.SyncedFiles, pFiles...)
	}

	if opts.MetaOutputDir == "" {
		if err := reconcileDiskPaperDirs(ctx, db, opts, report); err != nil {
			return nil, fmt.Errorf("reconcile sync paper dirs: %w", err)
		}
	} else if !opts.IncludePrivate {
		rows, err := db.QueryContext(ctx, `SELECT id FROM papers WHERE private = 1 ORDER BY id`)
		if err != nil {
			return nil, fmt.Errorf("list private papers: %w", err)
		}
		for rows.Next() {
			var pid string
			if err := rows.Scan(&pid); err != nil {
				rows.Close()
				return nil, err
			}
			report.PrivatePaperDirs = append(report.PrivatePaperDirs, PaperRelDir(pid))
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	if err := saveExportFingerprints(exportFingerprintPath(opts), curFingerprints); err != nil {
		return nil, fmt.Errorf("save export fingerprints: %w", err)
	}

	return report, nil
}

// reconcileDiskPaperDirs removes sync metadata files for papers purged from SQLite
// and strips sync metadata (without deleting local PDFs) for papers marked private
// when IncludePrivate is false (spec.md §19.3).
func reconcileDiskPaperDirs(ctx context.Context, db *sql.DB, opts ExportOptions, report *ExportReport) error {
	rows, err := db.QueryContext(ctx, `SELECT id, private FROM papers`)
	if err != nil {
		return err
	}
	paperPrivate := make(map[string]bool)
	for rows.Next() {
		var id string
		var priv int
		if err := rows.Scan(&id, &priv); err != nil {
			rows.Close()
			return err
		}
		paperPrivate[id] = priv != 0
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	papersRoot := filepath.Join(opts.LibraryDir, "papers")
	shards, err := os.ReadDir(papersRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, shard := range shards {
		if !shard.IsDir() {
			continue
		}
		shardPath := filepath.Join(papersRoot, shard.Name())
		entries, err := os.ReadDir(shardPath)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			paperID := entry.Name()
			isPriv, existsInDB := paperPrivate[paperID]
			if existsInDB && (!isPriv || opts.IncludePrivate) {
				continue
			}

			paperDir := filepath.Join(shardPath, paperID)
			relDir := path.Join("papers", shard.Name(), paperID)
			if existsInDB && isPriv && !opts.IncludePrivate {
				// Strip only sync metadata on disk and record prefix so git can
				// untrack any previously committed files (including PDFs) without
				// deleting the user's local PDF from disk.
				removed := removeSyncMetadataFiles(paperDir, relDir)
				report.RemovedSyncPaths = append(report.RemovedSyncPaths, removed...)
				report.PrivatePaperDirs = append(report.PrivatePaperDirs, relDir)
			} else if !existsInDB {
				// Paper was purged from SQLite: remove all synced files (including
				// orphaned managed PDFs) and remove the directory so git/WebDAV
				// propagate the deletion (spec §5.1, §19.3).
				removed := removeAllPaperDirFiles(paperDir, relDir)
				report.RemovedSyncPaths = append(report.RemovedSyncPaths, removed...)
				_ = os.RemoveAll(paperDir)
			}
		}
	}
	sort.Strings(report.RemovedSyncPaths)
	sort.Strings(report.PrivatePaperDirs)
	return nil
}

func removeSyncMetadataFiles(paperDir, relDir string) []string {
	var removed []string
	for _, name := range []string{"paper.json", "annotations.json", "extraction-edits.json"} {
		full := filepath.Join(paperDir, name)
		if err := os.Remove(full); err == nil {
			removed = append(removed, path.Join(relDir, name))
		}
	}
	notesDir := filepath.Join(paperDir, "notes")
	if entries, err := os.ReadDir(notesDir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
				continue
			}
			if err := os.Remove(filepath.Join(notesDir, entry.Name())); err == nil {
				removed = append(removed, path.Join(relDir, "notes", entry.Name()))
			}
		}
		_ = os.Remove(notesDir)
	}
	return removed
}

func removeAllPaperDirFiles(paperDir, relDir string) []string {
	var removed []string
	_ = filepath.WalkDir(paperDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if rel, rErr := filepath.Rel(paperDir, p); rErr == nil {
			removed = append(removed, path.Join(relDir, filepath.ToSlash(rel)))
		}
		_ = os.Remove(p)
		return nil
	})
	return removed
}

func ensureLibraryID(ctx context.Context, db *sql.DB, libraryDir string) (string, error) {
	// If armari.json already exists on disk (e.g. cloned/fetched from another device),
	// adopt its library_id and record it in meta.
	armariPath := filepath.Join(libraryDir, "armari.json")
	if raw, err := os.ReadFile(armariPath); err == nil {
		var meta ArmariMeta
		if json.Unmarshal(raw, &meta) == nil && meta.LibraryID != "" {
			_, _ = db.ExecContext(ctx,
				`INSERT INTO meta (key, value) VALUES ('sync_library_id', ?) ON CONFLICT(key) DO NOTHING`,
				meta.LibraryID,
			)
			return meta.LibraryID, nil
		}
	}

	var libID string
	err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'sync_library_id'`).Scan(&libID)
	if err == nil && libID != "" {
		return libID, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("query meta sync_library_id: %w", err)
	}

	u, err := uuid.NewV7()
	if err != nil {
		return "", fmt.Errorf("generate library uuid: %w", err)
	}
	libID = u.String()
	if _, err := db.ExecContext(ctx,
		`INSERT INTO meta (key, value) VALUES ('sync_library_id', ?) ON CONFLICT(key) DO NOTHING`,
		libID,
	); err != nil {
		return "", fmt.Errorf("store meta sync_library_id: %w", err)
	}
	// Re-read in case a concurrent writer raced before us.
	if err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'sync_library_id'`).Scan(&libID); err != nil {
		return "", fmt.Errorf("re-read meta sync_library_id: %w", err)
	}
	return libID, nil
}

func exportGlobals(ctx context.Context, db *sql.DB, libraryDir string, includePrivate bool) (int, string, error) {
	written := 0
	collections, err := queryAllCollections(ctx, db)
	if err != nil {
		return 0, "", fmt.Errorf("query collections: %w", err)
	}
	fullCBytes, err := MarshalDeterministicJSON(collections)
	if err != nil {
		return 0, "", fmt.Errorf("marshal collections.json: %w", err)
	}
	tags, err := queryAllTags(ctx, db)
	if err != nil {
		return 0, "", fmt.Errorf("query tags: %w", err)
	}
	fullTBytes, err := MarshalDeterministicJSON(tags)
	if err != nil {
		return 0, "", fmt.Errorf("marshal tags.json: %w", err)
	}
	filters, err := queryAllSmartFilters(ctx, db)
	if err != nil {
		return 0, "", fmt.Errorf("query smart_filters: %w", err)
	}
	fBytes, err := MarshalDeterministicJSON(filters)
	if err != nil {
		return 0, "", fmt.Errorf("marshal smart-filters.json: %w", err)
	}
	schemas, err := queryAllExtractionSchemas(ctx, db)
	if err != nil {
		return 0, "", fmt.Errorf("query extraction_schemas: %w", err)
	}
	sBytes, err := MarshalDeterministicJSON(schemas)
	if err != nil {
		return 0, "", fmt.Errorf("marshal extraction-schemas.json: %w", err)
	}

	// Keep GlobalsSig hashing the full SQLite globals (matching CaptureGlobalsFingerprint)
	// so concurrent in-app edits still trigger OCC retry.
	globalsSig, err := hashGlobalsAndMemberships(ctx, db, fullCBytes, fullTBytes, fBytes, sBytes)
	if err != nil {
		return 0, "", err
	}

	cBytes, tBytes := fullCBytes, fullTBytes
	if !includePrivate {
		filteredCols, fErr := filterPrivateRetainedCollections(ctx, db, collections)
		if fErr != nil {
			return 0, "", fErr
		}
		if len(filteredCols) != len(collections) {
			cBytes, err = MarshalDeterministicJSON(filteredCols)
			if err != nil {
				return 0, "", fmt.Errorf("marshal filtered collections.json: %w", err)
			}
		}
		filteredTags, fErr := filterPrivateRetainedTags(ctx, db, tags)
		if fErr != nil {
			return 0, "", fErr
		}
		if len(filteredTags) != len(tags) {
			tBytes, err = MarshalDeterministicJSON(filteredTags)
			if err != nil {
				return 0, "", fmt.Errorf("marshal filtered tags.json: %w", err)
			}
		}
	}

	if changed, err := writeFileIfChanged(filepath.Join(libraryDir, "collections.json"), cBytes); err != nil {
		return 0, "", fmt.Errorf("write collections.json: %w", err)
	} else if changed {
		written++
	}
	if changed, err := writeFileIfChanged(filepath.Join(libraryDir, "tags.json"), tBytes); err != nil {
		return 0, "", fmt.Errorf("write tags.json: %w", err)
	} else if changed {
		written++
	}
	if changed, err := writeFileIfChanged(filepath.Join(libraryDir, "smart-filters.json"), fBytes); err != nil {
		return 0, "", fmt.Errorf("write smart-filters.json: %w", err)
	} else if changed {
		written++
	}
	if changed, err := writeFileIfChanged(filepath.Join(libraryDir, "extraction-schemas.json"), sBytes); err != nil {
		return 0, "", fmt.Errorf("write extraction-schemas.json: %w", err)
	} else if changed {
		written++
	}

	return written, globalsSig, nil
}

// SQLQuerier abstracts *sql.DB and *sql.Tx so export and import share one set of SQL loaders (#14).
type SQLQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func queryAllCollections(ctx context.Context, q SQLQuerier) ([]SyncCollection, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, COALESCE(parent_id, ''), name, position FROM collections ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []SyncCollection{}
	for rows.Next() {
		var c SyncCollection
		if err := rows.Scan(&c.ID, &c.ParentID, &c.Name, &c.Position); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func queryAllTags(ctx context.Context, q SQLQuerier) ([]SyncTag, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, name, COALESCE(color, '') FROM tags ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []SyncTag{}
	for rows.Next() {
		var t SyncTag
		if err := rows.Scan(&t.ID, &t.Name, &t.Color); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func queryAllSmartFilters(ctx context.Context, q SQLQuerier) ([]SyncSmartFilter, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, COALESCE(parent_id, ''), name, query FROM smart_filters ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []SyncSmartFilter{}
	for rows.Next() {
		var f SyncSmartFilter
		if err := rows.Scan(&f.ID, &f.ParentID, &f.Name, &f.Query); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func queryAllExtractionSchemas(ctx context.Context, q SQLQuerier) ([]SyncExtractionSchema, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, name, version, json_schema, instructions, builtin FROM extraction_schemas ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []SyncExtractionSchema{}
	for rows.Next() {
		var s SyncExtractionSchema
		var builtin int
		if err := rows.Scan(&s.ID, &s.Name, &s.Version, &s.JSONSchema, &s.Instructions, &builtin); err != nil {
			return nil, err
		}
		s.Builtin = builtin != 0
		out = append(out, s)
	}
	return out, rows.Err()
}

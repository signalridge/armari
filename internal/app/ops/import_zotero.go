package ops

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/pipeline"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/importer"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/sched"
)

const (
	zoteroConflictSkip     = "skip"
	zoteroConflictKeepBoth = "keep_both"
	zoteroMaxPreviewItems  = 500
)

// ImportZoteroIn configures a Zotero 7 SQLite or Zotero/Paperlib CSV migration.
type ImportZoteroIn struct {
	WriteOpts
	LibraryID             string `json:"libraryId,omitzero" jsonschema:"Optional target library ID (must match caller library)"`
	Path                  string `json:"path" armari:"localPath" jsonschema:"Local path to zotero.sqlite, a Zotero data directory, or a Zotero/Paperlib CSV file"`
	DataDir               string `json:"dataDir,omitzero" armari:"localPath" jsonschema:"Optional Zotero data directory containing storage/ (defaults to the directory of zotero.sqlite)"`
	LinkedBaseDir         string `json:"linkedBaseDir,omitzero" armari:"localPath" jsonschema:"Optional base directory for Zotero linked attachments (attachments:<relpath>)"`
	Format                string `json:"format,omitzero" jsonschema:"Source format hint: auto (default), sqlite, or csv"`
	LinkMode              string `json:"linkMode,omitzero" jsonschema:"Attachment storage mode: managed (default) or linked"`
	ConflictPolicy        string `json:"conflictPolicy,omitzero" jsonschema:"Duplicate handling policy: skip (default) or keep_both"`
	IncludeGroupLibraries bool   `json:"includeGroupLibraries,omitzero" jsonschema:"Include Zotero group libraries in addition to the user library"`
	IncludeAnnotations    *bool  `json:"includeAnnotations,omitzero" jsonschema:"Import Zotero 7 native PDF annotations (default true)"`
	IncludeNotes          *bool  `json:"includeNotes,omitzero" jsonschema:"Import Zotero HTML notes converted to Markdown (default true)"`
	PreserveCitationKeys  *bool  `json:"preserveCitationKeys,omitzero" jsonschema:"Preserve Zotero / Better BibTeX citation keys when unique (default true)"`
	Private               bool   `json:"private,omitzero" jsonschema:"Mark imported papers as private"`
	CollectionID          string `json:"collectionId,omitzero" jsonschema:"Optional parent Armari collection ID under which imported folders and papers are placed"`
}

// ZoteroImportCounts summarizes counts for both dry-run preview and committed Zotero imports.
type ZoteroImportCounts struct {
	TotalItems         int `json:"totalItems"`
	ToImport           int `json:"toImport,omitzero"`
	Imported           int `json:"imported"`
	Conflicts          int `json:"conflicts"`
	Skipped            int `json:"skipped"`
	Failed             int `json:"failed"`
	Collections        int `json:"collections"`
	Tags               int `json:"tags"`
	Notes              int `json:"notes"`
	Attachments        int `json:"attachments"`
	MissingAttachments int `json:"missingAttachments"`
	Annotations        int `json:"annotations"`
	StandaloneNotes    int `json:"standaloneNotes,omitzero"`
}

// ZoteroImportPreviewItem describes a single Zotero item in dry-run preview or result tables.
type ZoteroImportPreviewItem struct {
	ZoteroKey          string   `json:"zoteroKey,omitzero"`
	Title              string   `json:"title"`
	Authors            string   `json:"authors,omitzero"`
	Year               int      `json:"year,omitzero"`
	Venue              string   `json:"venue,omitzero"`
	DOI                string   `json:"doi,omitzero"`
	ArXivID            string   `json:"arxivId,omitzero"`
	Collections        []string `json:"collections,omitzero"`
	Tags               []string `json:"tags,omitzero"`
	Attachments        int      `json:"attachments,omitzero"`
	MissingAttachments int      `json:"missingAttachments,omitzero"`
	Notes              int      `json:"notes,omitzero"`
	Annotations        int      `json:"annotations,omitzero"`
	Status             string   `json:"status"` // import, conflict, skip, imported, skipped, failed
	Reason             string   `json:"reason,omitzero"`
	ExistingPaperID    string   `json:"existingPaperId,omitzero"`
	ExistingTitle      string   `json:"existingTitle,omitzero"`
	PaperID            string   `json:"paperId,omitzero"`
	Error              string   `json:"error,omitzero"`
}

// ImportZoteroOut is returned by import.zotero for dry-run previews and completed commits.
type ImportZoteroOut struct {
	Source           string                    `json:"source"`
	DryRun           bool                      `json:"dryRun,omitzero"`
	PlanToken        string                    `json:"planToken,omitzero"`
	JobID            string                    `json:"jobId,omitzero"`
	Status           string                    `json:"status,omitzero"`
	Counts           ZoteroImportCounts        `json:"counts"`
	Preview          []ZoteroImportPreviewItem `json:"preview,omitzero"`
	PreviewTruncated bool                      `json:"previewTruncated,omitzero"`
	Warnings         []string                  `json:"warnings,omitzero"`
	Errors           []string                  `json:"errors,omitzero"`
	PaperIDs         []string                  `json:"paperIds,omitzero"`
}

type resolvedZoteroSource struct {
	sourcePath    string
	sourceFormat  string // "sqlite" or "csv"
	sourceSize    int64
	sourceMTime   int64
	walSize       int64
	walMTime      int64
	journalSize   int64
	journalMTime  int64
	dataDir       string
	linkedBaseDir string
}

type resolvedZoteroOptions struct {
	linkMode              string
	conflictPolicy        string
	includeGroupLibraries bool
	includeAnnotations    bool
	includeNotes          bool
	preserveCitationKeys  bool
	private               bool
	collectionID          string
}

type zoteroConflictMatch struct {
	reason        string
	existingID    string
	existingTitle string
}

type zoteroPlanSnapshot struct {
	SourcePath            string `json:"sourcePath"`
	SourceFormat          string `json:"sourceFormat"`
	SourceSize            int64  `json:"sourceSize"`
	SourceMTime           int64  `json:"sourceMTime"`
	WalSize               int64  `json:"walSize,omitzero"`
	WalMTime              int64  `json:"walMTime,omitzero"`
	JournalSize           int64  `json:"journalSize,omitzero"`
	JournalMTime          int64  `json:"journalMTime,omitzero"`
	DataDir               string `json:"dataDir,omitzero"`
	LinkedBaseDir         string `json:"linkedBaseDir,omitzero"`
	LinkMode              string `json:"linkMode"`
	ConflictPolicy        string `json:"conflictPolicy"`
	IncludeGroupLibraries bool   `json:"includeGroupLibraries"`
	IncludeAnnotations    bool   `json:"includeAnnotations"`
	IncludeNotes          bool   `json:"includeNotes"`
	PreserveCitationKeys  bool   `json:"preserveCitationKeys"`
	Private               bool   `json:"private"`
	CollectionID          string `json:"collectionId,omitzero"`
}

func makeZoteroAttachmentPathGuard(restrict bool, allowedDirs []string) func(string) (string, bool) {
	if !restrict {
		return nil
	}
	dirs := append([]string(nil), allowedDirs...)
	return func(rawPath string) (string, bool) {
		resolved, err := resolveRegularPathWithinAllowedDirs(rawPath, dirs)
		if err != nil {
			return "", false
		}
		return resolved, true
	}
}

func normalizeZoteroOptions(in ImportZoteroIn) (resolvedZoteroOptions, error) {
	linkMode := strings.ToLower(strings.TrimSpace(in.LinkMode))
	if linkMode == "" {
		linkMode = model.LinkManaged
	}
	if linkMode != model.LinkManaged && linkMode != model.LinkLinked {
		return resolvedZoteroOptions{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported linkMode %q (expected managed or linked)", in.LinkMode)).WithCommitState(errs.CommitNotCommitted)
	}
	conflictPolicy := strings.ToLower(strings.TrimSpace(in.ConflictPolicy))
	if conflictPolicy == "" {
		conflictPolicy = zoteroConflictSkip
	}
	if conflictPolicy != zoteroConflictSkip && conflictPolicy != zoteroConflictKeepBoth {
		return resolvedZoteroOptions{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported conflictPolicy %q (expected skip or keep_both)", in.ConflictPolicy)).WithCommitState(errs.CommitNotCommitted)
	}
	return resolvedZoteroOptions{
		linkMode:              linkMode,
		conflictPolicy:        conflictPolicy,
		includeGroupLibraries: in.IncludeGroupLibraries,
		includeAnnotations:    boolOrDefault(in.IncludeAnnotations, true),
		includeNotes:          boolOrDefault(in.IncludeNotes, true),
		preserveCitationKeys:  boolOrDefault(in.PreserveCitationKeys, true),
		private:               in.Private,
		collectionID:          strings.TrimSpace(in.CollectionID),
	}, nil
}

func statOptionalSidecar(path string) (size int64, mtime int64) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return 0, 0
	}
	return info.Size(), info.ModTime().UnixNano()
}

func resolveZoteroSource(caller op.Caller, in ImportZoteroIn, allowedDirs []string) (resolvedZoteroSource, error) {
	if err := checkLocalFileReadAllowed(caller); err != nil {
		return resolvedZoteroSource{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}
	rawPath := strings.TrimSpace(in.Path)
	if rawPath == "" {
		return resolvedZoteroSource{}, errs.New(errs.CodeInvalidArgument, "path is required").WithCommitState(errs.CommitNotCommitted)
	}

	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return resolvedZoteroSource{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid path %q: %v", rawPath, err)).WithCommitState(errs.CommitNotCommitted)
	}
	evalPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return resolvedZoteroSource{}, errs.New(errs.CodeNotFound, fmt.Sprintf("file %q not found", rawPath)).WithCommitState(errs.CommitNotCommitted)
		}
		return resolvedZoteroSource{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("resolve path %q: %v", rawPath, err)).WithCommitState(errs.CommitNotCommitted)
	}
	st, err := os.Stat(evalPath)
	if err != nil {
		return resolvedZoteroSource{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("stat path %q: %v", rawPath, err)).WithCommitState(errs.CommitNotCommitted)
	}

	var srcPath string
	var defaultDataDir string
	if st.IsDir() {
		authDir, dirErr := resolveLocalImportDir(caller, rawPath, allowedDirs)
		if dirErr != nil {
			return resolvedZoteroSource{}, errs.FromError(dirErr).WithCommitState(errs.CommitNotCommitted)
		}
		candidate := filepath.Join(authDir, "zotero.sqlite")
		checked, fileErr := resolveLocalImportPath(caller, candidate, allowedDirs)
		if fileErr != nil {
			return resolvedZoteroSource{}, errs.New(errs.CodeNotFound, fmt.Sprintf("directory %q does not contain zotero.sqlite", rawPath)).WithCommitState(errs.CommitNotCommitted)
		}
		srcPath = checked
		defaultDataDir = authDir
	} else {
		checked, fileErr := resolveLocalImportPath(caller, rawPath, allowedDirs)
		if fileErr != nil {
			return resolvedZoteroSource{}, errs.FromError(fileErr).WithCommitState(errs.CommitNotCommitted)
		}
		srcPath = checked
		defaultDataDir = filepath.Dir(checked)
	}

	srcInfo, err := os.Stat(srcPath)
	if err != nil {
		return resolvedZoteroSource{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("stat source %q: %v", srcPath, err)).WithCommitState(errs.CommitNotCommitted)
	}

	formatHint := strings.ToLower(strings.TrimSpace(in.Format))
	if formatHint == "" {
		formatHint = "auto"
	}
	var srcFormat string
	switch formatHint {
	case "sqlite":
		srcFormat = "sqlite"
	case "csv":
		srcFormat = "csv"
	case "auto":
		ext := strings.ToLower(filepath.Ext(srcPath))
		switch ext {
		case ".csv":
			srcFormat = "csv"
		case ".sqlite", ".sqlite3", ".db":
			srcFormat = "sqlite"
		default:
			if isSQLiteHeaderFile(srcPath) {
				srcFormat = "sqlite"
			} else {
				return resolvedZoteroSource{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported Zotero import file %q (expected .sqlite or .csv)", filepath.Base(srcPath))).WithCommitState(errs.CommitNotCommitted)
			}
		}
	default:
		return resolvedZoteroSource{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported format %q (expected auto, sqlite, or csv)", in.Format)).WithCommitState(errs.CommitNotCommitted)
	}

	dataDir := defaultDataDir
	if strings.TrimSpace(in.DataDir) != "" {
		resolvedDataDir, dirErr := resolveLocalImportDir(caller, in.DataDir, allowedDirs)
		if dirErr != nil {
			return resolvedZoteroSource{}, errs.FromError(dirErr).WithCommitState(errs.CommitNotCommitted)
		}
		dataDir = resolvedDataDir
	}

	var linkedBaseDir string
	if strings.TrimSpace(in.LinkedBaseDir) != "" {
		resolvedLinked, dirErr := resolveLocalImportDir(caller, in.LinkedBaseDir, allowedDirs)
		if dirErr != nil {
			return resolvedZoteroSource{}, errs.FromError(dirErr).WithCommitState(errs.CommitNotCommitted)
		}
		linkedBaseDir = resolvedLinked
	}

	var walSize, walMTime, journalSize, journalMTime int64
	if srcFormat == "sqlite" {
		walSize, walMTime = statOptionalSidecar(srcPath + "-wal")
		journalSize, journalMTime = statOptionalSidecar(srcPath + "-journal")
	}

	return resolvedZoteroSource{
		sourcePath:    srcPath,
		sourceFormat:  srcFormat,
		sourceSize:    srcInfo.Size(),
		sourceMTime:   srcInfo.ModTime().UnixNano(),
		walSize:       walSize,
		walMTime:      walMTime,
		journalSize:   journalSize,
		journalMTime:  journalMTime,
		dataDir:       dataDir,
		linkedBaseDir: linkedBaseDir,
	}, nil
}

func isSQLiteHeaderFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [16]byte
	n, err := io.ReadFull(f, hdr[:])
	if err != nil || n < 16 {
		return false
	}
	return string(hdr[:]) == "SQLite format 3\x00"
}

func parseZoteroSource(ctx context.Context, srcPath, srcFormat string, opts importer.ZoteroImportOptions) (importer.ZoteroImportResult, error) {
	if srcFormat == "csv" {
		f, err := os.Open(srcPath)
		if err != nil {
			return importer.ZoteroImportResult{}, fmt.Errorf("open zotero csv: %w", err)
		}
		defer f.Close()
		return importer.ParseZoteroCSVReader(f, opts)
	}
	return importer.ImportZoteroSQLite(ctx, srcPath, opts)
}

// normalizeISBNValues extracts canonical 10- or 13-character ISBN tokens from
// raw metadata strings (which in Zotero may contain hyphens or multiple values).
func normalizeISBNValues(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	var out []string
	seen := make(map[string]struct{}, len(fields))
	for _, tok := range fields {
		t := strings.ToUpper(strings.TrimSpace(tok))
		t = strings.TrimPrefix(t, "ISBN:")
		t = strings.TrimPrefix(t, "ISBN")
		var clean strings.Builder
		clean.Grow(len(t))
		for i := 0; i < len(t); i++ {
			ch := t[i]
			if (ch >= '0' && ch <= '9') || ch == 'X' {
				clean.WriteByte(ch)
			}
		}
		s := clean.String()
		if len(s) != 10 && len(s) != 13 {
			continue
		}
		valid := true
		for i := 0; i < len(s); i++ {
			ch := s[i]
			if ch == 'X' && (len(s) != 10 || i != 9) {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		if _, dup := seen[s]; !dup {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func zoteroItemKey(item importer.ZoteroItem) string {
	if k := strings.TrimSpace(item.ZoteroKey); k != "" {
		return k
	}
	if item.Paper.Extra != nil {
		if raw, ok := item.Paper.Extra["zotero_key"].(string); ok {
			return strings.TrimSpace(raw)
		}
	}
	return ""
}

func zoteroItemISBNRaw(item importer.ZoteroItem) string {
	if item.Paper.Extra == nil {
		return ""
	}
	if raw, ok := item.Paper.Extra["ISBN"].(string); ok && strings.TrimSpace(raw) != "" {
		return raw
	}
	if raw, ok := item.Paper.Extra["isbn"].(string); ok && strings.TrimSpace(raw) != "" {
		return raw
	}
	return ""
}

type existingPaperLookup struct {
	byZoteroKey map[string]existingPaperRef
	byDOI       map[string]existingPaperRef
	byArXiv     map[string]existingPaperRef
	byISBN      map[string]existingPaperRef
	bySHA256    map[string]existingPaperRef
}

type existingPaperRef struct {
	ID    string
	Title string
	Year  int
}

func newExistingPaperLookup() *existingPaperLookup {
	return &existingPaperLookup{
		byZoteroKey: make(map[string]existingPaperRef),
		byDOI:       make(map[string]existingPaperRef),
		byArXiv:     make(map[string]existingPaperRef),
		byISBN:      make(map[string]existingPaperRef),
		bySHA256:    make(map[string]existingPaperRef),
	}
}

func loadExistingPaperLookup(ctx context.Context, q rowQueryer, allowPrivate bool) (*existingPaperLookup, error) {
	idx := newExistingPaperLookup()
	privClause := ""
	if !allowPrivate {
		privClause = " AND private = 0"
	}
	rows, err := q.QueryContext(ctx, `
		SELECT
			id,
			title,
			COALESCE(year, 0),
			COALESCE(doi, ''),
			COALESCE(arxiv_id, ''),
			COALESCE(CAST(json_extract(extra, '$.zotero_key') AS TEXT), ''),
			COALESCE(CAST(json_extract(extra, '$.ISBN') AS TEXT), CAST(json_extract(extra, '$.isbn') AS TEXT), '')
		FROM papers
		WHERE deleted_at IS NULL`+privClause+`
		ORDER BY added_at ASC, seq ASC
	`)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "load existing papers for zotero conflict check", err)
	}
	for rows.Next() {
		var ref existingPaperRef
		var doi, arxiv, zotKey, isbnRaw string
		if err := rows.Scan(&ref.ID, &ref.Title, &ref.Year, &doi, &arxiv, &zotKey, &isbnRaw); err != nil {
			_ = rows.Close()
			return nil, errs.Wrap(errs.CodeInternal, "scan existing paper for zotero conflict check", err)
		}
		if k := strings.TrimSpace(zotKey); k != "" {
			if _, exists := idx.byZoteroKey[k]; !exists {
				idx.byZoteroKey[k] = ref
			}
		}
		if normDOI, ok := ident.NormalizeDOI(doi); ok {
			if _, exists := idx.byDOI[normDOI]; !exists {
				idx.byDOI[normDOI] = ref
			}
		}
		if normAx, _, ok := ident.NormalizeArXiv(arxiv); ok {
			if _, exists := idx.byArXiv[normAx]; !exists {
				idx.byArXiv[normAx] = ref
			}
		}
		for _, normISBN := range normalizeISBNValues(isbnRaw) {
			if _, exists := idx.byISBN[normISBN]; !exists {
				idx.byISBN[normISBN] = ref
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, errs.Wrap(errs.CodeInternal, "iterate existing papers", err)
	}
	_ = rows.Close()

	attPriv := ""
	if !allowPrivate {
		attPriv = " AND p.private = 0"
	}
	attRows, err := q.QueryContext(ctx, `
		SELECT a.sha256, p.id, p.title, COALESCE(p.year, 0)
		FROM attachments a
		JOIN papers p ON p.id = a.paper_id
		WHERE p.deleted_at IS NULL AND a.sha256 <> ''`+attPriv+`
		ORDER BY p.added_at ASC, p.seq ASC
	`)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "load existing attachment hashes", err)
	}
	for attRows.Next() {
		var sha string
		var ref existingPaperRef
		if err := attRows.Scan(&sha, &ref.ID, &ref.Title, &ref.Year); err != nil {
			_ = attRows.Close()
			return nil, errs.Wrap(errs.CodeInternal, "scan attachment hash", err)
		}
		if _, exists := idx.bySHA256[sha]; !exists {
			idx.bySHA256[sha] = ref
		}
	}
	if err := attRows.Err(); err != nil {
		_ = attRows.Close()
		return nil, errs.Wrap(errs.CodeInternal, "iterate attachment hashes", err)
	}
	_ = attRows.Close()
	return idx, nil
}

// match detects duplicates strictly by stable identifiers (zotero_key, DOI,
// arXiv ID, ISBN, and attachment SHA-256) and never falls back to title matching.
func (l *existingPaperLookup) match(item importer.ZoteroItem, attSHAs []string) (zoteroConflictMatch, bool) {
	if zotKey := zoteroItemKey(item); zotKey != "" {
		if ref, found := l.byZoteroKey[zotKey]; found {
			return zoteroConflictMatch{reason: "duplicate_zotero_key", existingID: ref.ID, existingTitle: ref.Title}, true
		}
	}
	if normDOI, ok := ident.NormalizeDOI(item.Paper.DOI); ok {
		if ref, found := l.byDOI[normDOI]; found {
			return zoteroConflictMatch{reason: "duplicate_doi", existingID: ref.ID, existingTitle: ref.Title}, true
		}
	}
	if normAx, _, ok := ident.NormalizeArXiv(item.Paper.ArXivID); ok {
		if ref, found := l.byArXiv[normAx]; found {
			return zoteroConflictMatch{reason: "duplicate_arxiv", existingID: ref.ID, existingTitle: ref.Title}, true
		}
	}
	for _, normISBN := range normalizeISBNValues(zoteroItemISBNRaw(item)) {
		if ref, found := l.byISBN[normISBN]; found {
			return zoteroConflictMatch{reason: "duplicate_isbn", existingID: ref.ID, existingTitle: ref.Title}, true
		}
	}
	for _, sha := range attSHAs {
		if sha == "" {
			continue
		}
		if ref, found := l.bySHA256[sha]; found {
			return zoteroConflictMatch{reason: "duplicate_sha256", existingID: ref.ID, existingTitle: ref.Title}, true
		}
	}
	return zoteroConflictMatch{}, false
}

func (l *existingPaperLookup) record(ref existingPaperRef, zotKey, doi, arxiv, isbnRaw string, shas []string) {
	if k := strings.TrimSpace(zotKey); k != "" {
		if _, exists := l.byZoteroKey[k]; !exists {
			l.byZoteroKey[k] = ref
		}
	}
	if normDOI, ok := ident.NormalizeDOI(doi); ok {
		if _, exists := l.byDOI[normDOI]; !exists {
			l.byDOI[normDOI] = ref
		}
	}
	if normAx, _, ok := ident.NormalizeArXiv(arxiv); ok {
		if _, exists := l.byArXiv[normAx]; !exists {
			l.byArXiv[normAx] = ref
		}
	}
	for _, normISBN := range normalizeISBNValues(isbnRaw) {
		if _, exists := l.byISBN[normISBN]; !exists {
			l.byISBN[normISBN] = ref
		}
	}
	for _, sha := range shas {
		if sha != "" {
			if _, exists := l.bySHA256[sha]; !exists {
				l.bySHA256[sha] = ref
			}
		}
	}
}

func fileSHA256Hex(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func formatCreatorsSummary(creators []model.Creator) string {
	if len(creators) == 0 {
		return ""
	}
	names := make([]string, 0, min(len(creators), 3))
	for i, c := range creators {
		if i >= 3 {
			break
		}
		if name := model.FormatCreatorName(c.Family, c.Given, c.Literal); name != "" {
			names = append(names, name)
		}
	}
	out := strings.Join(names, ", ")
	if len(creators) > 3 {
		out += " et al."
	}
	return out
}

func collectItemAttachmentSHAs(item importer.ZoteroItem, allowPath func(string) (string, bool)) (shas []string, existingCount int, missingCount int) {
	for _, att := range item.Attachments {
		if att.LinkMode == "url" {
			continue
		}
		resolved := att.ResolvedPath
		exists := att.Exists && resolved != ""
		if exists && allowPath != nil {
			if checked, ok := allowPath(resolved); ok {
				resolved = checked
			} else {
				exists = false
			}
		}
		if exists {
			existingCount++
			if sha, err := fileSHA256Hex(resolved); err == nil {
				shas = append(shas, sha)
			}
		} else if strings.TrimSpace(att.RawPath) != "" || strings.TrimSpace(att.ResolvedPath) != "" {
			missingCount++
		}
	}
	return shas, existingCount, missingCount
}

func isSkippableZoteroItem(item importer.ZoteroItem) (string, bool) {
	if strings.TrimSpace(item.Paper.Title) == "" &&
		strings.TrimSpace(item.Paper.DOI) == "" &&
		strings.TrimSpace(item.Paper.ArXivID) == "" &&
		len(item.Attachments) == 0 {
		return "empty_title", true
	}
	return "", false
}

func handleImportZotero(ctx context.Context, deps ImportDeps, caller op.Caller, in ImportZoteroIn) (op.AsyncOutcome[ImportZoteroOut], error) {
	if _, err := requireImportStores(deps, caller, in.Private); err != nil {
		return op.AsyncOutcome[ImportZoteroOut]{}, err
	}
	if _, err := deps.enforceCallerLibraryBinding(ctx, caller, in.LibraryID); err != nil {
		return op.AsyncOutcome[ImportZoteroOut]{}, err
	}
	opts, err := normalizeZoteroOptions(in)
	if err != nil {
		return op.AsyncOutcome[ImportZoteroOut]{}, err
	}
	src, err := resolveZoteroSource(caller, in, deps.AllowedImportDirs)
	if err != nil {
		return op.AsyncOutcome[ImportZoteroOut]{}, err
	}

	var parentDefaultPrivate bool
	if opts.collectionID != "" && deps.DB != nil && deps.DB.Reader() != nil {
		defPriv, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (bool, error) {
			var raw int
			if qErr := tx.QueryRowContext(ctx, `SELECT default_private FROM collections WHERE id = ?`, opts.collectionID).Scan(&raw); qErr != nil {
				if errors.Is(qErr, sql.ErrNoRows) {
					return false, errs.New(errs.CodeNotFound, "collection not found")
				}
				return false, errs.Wrap(errs.CodeInternal, "load collection", qErr)
			}
			return raw != 0, nil
		})
		if err != nil {
			return op.AsyncOutcome[ImportZoteroOut]{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
		}
		parentDefaultPrivate = defPriv
		if parentDefaultPrivate && !caller.CanSeePrivate() {
			return op.AsyncOutcome[ImportZoteroOut]{}, errs.New(errs.CodePolicyDenied, "caller cannot import into a private collection").WithCommitState(errs.CommitNotCommitted)
		}
	}

	effectivePrivate := opts.private || parentDefaultPrivate
	effectiveAllowedDirs, restrictImportDirs := effectiveImportAllowlist(caller, deps.AllowedImportDirs)
	plan := zoteroPlanSnapshot{
		SourcePath:            src.sourcePath,
		SourceFormat:          src.sourceFormat,
		SourceSize:            src.sourceSize,
		SourceMTime:           src.sourceMTime,
		WalSize:               src.walSize,
		WalMTime:              src.walMTime,
		JournalSize:           src.journalSize,
		JournalMTime:          src.journalMTime,
		DataDir:               src.dataDir,
		LinkedBaseDir:         src.linkedBaseDir,
		LinkMode:              opts.linkMode,
		ConflictPolicy:        opts.conflictPolicy,
		IncludeGroupLibraries: opts.includeGroupLibraries,
		IncludeAnnotations:    opts.includeAnnotations,
		IncludeNotes:          opts.includeNotes,
		PreserveCitationKeys:  opts.preserveCitationKeys,
		Private:               effectivePrivate,
		CollectionID:          opts.collectionID,
	}

	if in.DryRun {
		out, err := buildZoteroDryRunPreview(ctx, deps, caller, src, opts, plan, restrictImportDirs, effectiveAllowedDirs)
		if err != nil {
			return op.AsyncOutcome[ImportZoteroOut]{}, err
		}
		return op.AsyncOutcome[ImportZoteroOut]{Result: out}, nil
	}

	if err := verifyPlanToken("import.zotero", in.PlanToken, plan); err != nil {
		return op.AsyncOutcome[ImportZoteroOut]{}, err
	}

	if deps.Jobs == nil || deps.DB == nil {
		return op.AsyncOutcome[ImportZoteroOut]{}, errs.New(errs.CodeUnavailable, "background job queue is unavailable for import.zotero").WithCommitState(errs.CommitNotCommitted)
	}
	runner, err := deps.txRunner()
	if err != nil {
		return op.AsyncOutcome[ImportZoteroOut]{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
	}

	reqID := strings.TrimSpace(in.RequestID)
	if reqID == "" {
		uid, uErr := uuid.NewV7()
		if uErr != nil {
			return op.AsyncOutcome[ImportZoteroOut]{}, errs.Wrap(errs.CodeInternal, "generate request id", uErr).WithCommitState(errs.CommitNotCommitted)
		}
		reqID = uid.String()
	}

	jobArgs := pipeline.ImportZoteroJobArgs{
		Path:                  src.sourcePath,
		DataDir:               src.dataDir,
		LinkedBaseDir:         src.linkedBaseDir,
		Format:                src.sourceFormat,
		LinkMode:              opts.linkMode,
		ConflictPolicy:        opts.conflictPolicy,
		IncludeGroupLibraries: opts.includeGroupLibraries,
		IncludeAnnotations:    opts.includeAnnotations,
		IncludeNotes:          opts.includeNotes,
		PreserveCitationKeys:  opts.preserveCitationKeys,
		Private:               effectivePrivate,
		CollectionID:          opts.collectionID,
		CallerOrigin:          callerOrigin(caller),
		AllowPrivate:          caller.CanSeePrivate(),
		RestrictImportDirs:    restrictImportDirs,
		AllowedImportDirs:     effectiveAllowedDirs,
		RunTag:                reqID,
	}
	payload, err := json.Marshal(jobArgs)
	if err != nil {
		return op.AsyncOutcome[ImportZoteroOut]{}, errs.Wrap(errs.CodeInternal, "encode zotero import job payload", err).WithCommitState(errs.CommitNotCommitted)
	}

	inputHash, err := hashOpInput(plan)
	if err != nil {
		return op.AsyncOutcome[ImportZoteroOut]{}, err
	}
	dedupeKey := sched.DedupeKey(pipeline.KindImportZotero, src.sourcePath, reqID)

	var replayed bool
	job, err := op.RunIdempotentProjected(
		ctx,
		runner,
		deps.receiptStore(runner),
		op.DefaultReceiptTTL,
		deps.nowFunc(),
		newReceiptKey(caller, "import.zotero", op.WriteMeta{RequestID: reqID}),
		inputHash,
		func(tx *sql.Tx) (model.Job, error) {
			j, enqErr := deps.Jobs.EnqueueJobTx(ctx, tx, EnqueueJobInput{
				Kind:      pipeline.KindImportZotero,
				Payload:   payload,
				DedupeKey: dedupeKey,
				Priority:  sched.PriorityHigh,
			})
			if enqErr != nil {
				return model.Job{}, mapPipelineErr(enqErr)
			}
			return j, nil
		},
		func(_ context.Context, j model.Job, rep bool) (model.Job, error) {
			replayed = rep
			return j, nil
		},
	)
	if err != nil {
		return op.AsyncOutcome[ImportZoteroOut]{}, err
	}
	if !replayed {
		deps.publishJob(job.ID)
	}

	bus := deps.Events
	if bus == nil {
		bus = deps.Bus
	}
	shortWait := deps.ShortWait
	if shortWait <= 0 {
		shortWait = op.DefaultShortWait
	}
	return awaitJobShort(ctx, deps.Jobs, bus, shortWait, reqID, job, func(doneJob model.Job) (ImportZoteroOut, error) {
		switch doneJob.Status {
		case model.JobFailed:
			msg := doneJob.Error
			if msg == "" {
				msg = "zotero import failed"
			}
			return ImportZoteroOut{}, errs.New(errs.CodeInternal, msg)
		case model.JobCanceled:
			return ImportZoteroOut{}, errs.New(errs.CodeCanceled, "zotero import canceled")
		}
		return zoteroOutFromCompletedJob(doneJob, src.sourceFormat), nil
	})
}

func zoteroOutFromCompletedJob(doneJob model.Job, fallbackSource string) ImportZoteroOut {
	if doneJob.Progress != nil && len(doneJob.Progress.Summary) > 0 {
		raw, err := json.Marshal(doneJob.Progress.Summary)
		if err == nil {
			var decoded ImportZoteroOut
			if json.Unmarshal(raw, &decoded) == nil {
				decoded.JobID = doneJob.ID
				decoded.Status = doneJob.Status
				if decoded.Source == "" {
					decoded.Source = fallbackSource
				}
				return decoded
			}
		}
	}
	return ImportZoteroOut{
		Source: fallbackSource,
		JobID:  doneJob.ID,
		Status: doneJob.Status,
	}
}

func buildZoteroDryRunPreview(
	ctx context.Context,
	deps ImportDeps,
	caller op.Caller,
	src resolvedZoteroSource,
	opts resolvedZoteroOptions,
	plan zoteroPlanSnapshot,
	restrictImportDirs bool,
	allowedImportDirs []string,
) (ImportZoteroOut, error) {
	if deps.DB == nil || deps.DB.Reader() == nil {
		return ImportZoteroOut{}, errs.New(errs.CodeUnavailable, "library backend is not configured")
	}

	allowAttPath := makeZoteroAttachmentPathGuard(restrictImportDirs, allowedImportDirs)
	parsed, err := parseZoteroSource(ctx, src.sourcePath, src.sourceFormat, importer.ZoteroImportOptions{
		DataDir:                     src.dataDir,
		LinkedAttachmentBaseDir:     src.linkedBaseDir,
		IncludeGroupLibraries:       opts.includeGroupLibraries,
		Private:                     opts.private,
		SkipPDFCoordinateConversion: true,
		AllowAttachmentPath:         allowAttPath,
	})
	if err != nil {
		return ImportZoteroOut{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("parse Zotero source: %v", err))
	}

	token, err := computePlanToken("import.zotero", plan)
	if err != nil {
		return ImportZoteroOut{}, err
	}

	colNameByKey := make(map[string]string, len(parsed.Collections))
	for _, col := range parsed.Collections {
		colNameByKey[col.Key] = firstNonEmptyString(col.Path, col.Name)
	}

	type previewSnapshot struct {
		lookup       *existingPaperLookup
		existingCols map[string]string
		existingTags map[string]struct{}
	}
	snap, err := withReadTx(ctx, deps.DB.Reader(), func(tx *sql.Tx) (previewSnapshot, error) {
		l, err := loadExistingPaperLookup(ctx, tx, caller.CanSeePrivate())
		if err != nil {
			return previewSnapshot{}, err
		}
		existingCols := make(map[string]string)
		colRecs, err := library.ListCollectionRecordsQuery(ctx, tx)
		if err != nil {
			return previewSnapshot{}, mapDomainError(err)
		}
		for _, rec := range colRecs {
			k := rec.Collection.ParentID + "\x00" + strings.ToLower(strings.TrimSpace(rec.Collection.Name))
			existingCols[k] = rec.Collection.ID
		}
		existingTags := make(map[string]struct{})
		tagRecs, err := library.ListTagRecordsQuery(ctx, tx)
		if err != nil {
			return previewSnapshot{}, mapDomainError(err)
		}
		for _, rec := range tagRecs {
			existingTags[strings.ToLower(strings.TrimSpace(rec.Tag.Name))] = struct{}{}
		}
		return previewSnapshot{
			lookup:       l,
			existingCols: existingCols,
			existingTags: existingTags,
		}, nil
	})
	if err != nil {
		return ImportZoteroOut{}, err
	}
	lookup := snap.lookup

	// Compute net-new collections and tags so re-import dry runs do not inflate counts.
	simColKeyToID := make(map[string]string, len(parsed.Collections))
	newCols := 0
	for _, zc := range parsed.Collections {
		parentID := opts.collectionID
		if zc.ParentKey != "" {
			if mapped, ok := simColKeyToID[zc.ParentKey]; ok {
				parentID = mapped
			}
		}
		name := strings.TrimSpace(zc.Name)
		if name == "" {
			continue
		}
		k := parentID + "\x00" + strings.ToLower(name)
		if existingID, ok := snap.existingCols[k]; ok {
			simColKeyToID[zc.Key] = existingID
			continue
		}
		simID := "new:" + zc.Key
		simColKeyToID[zc.Key] = simID
		snap.existingCols[k] = simID
		newCols++
	}
	newTags := 0
	for _, zt := range parsed.Tags {
		name := strings.TrimSpace(zt.Name)
		if name == "" {
			continue
		}
		lower := strings.ToLower(name)
		if _, exists := snap.existingTags[lower]; exists {
			continue
		}
		snap.existingTags[lower] = struct{}{}
		newTags++
	}

	out := ImportZoteroOut{
		Source:    parsed.Source,
		DryRun:    true,
		PlanToken: token,
		Status:    "preview",
		Counts: ZoteroImportCounts{
			TotalItems:      len(parsed.Items),
			Collections:     newCols,
			Tags:            newTags,
			StandaloneNotes: len(parsed.StandaloneNotes),
		},
		Warnings: append([]string(nil), parsed.Warnings...),
	}
	if len(parsed.StandaloneNotes) > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("%d standalone Zotero note(s) without a parent paper will be skipped", len(parsed.StandaloneNotes)))
	}

	for _, item := range parsed.Items {
		shas, attExisting, attMissing := collectItemAttachmentSHAs(item, allowAttPath)
		noteCount := 0
		if opts.includeNotes {
			noteCount = len(item.Notes)
		}
		annotCount := 0
		if opts.includeAnnotations {
			for _, att := range item.Attachments {
				annotCount += len(att.Annotations)
			}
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
		year := 0
		if item.Paper.Year != nil {
			year = *item.Paper.Year
		}

		row := ZoteroImportPreviewItem{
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
			Notes:              noteCount,
			Annotations:        annotCount,
			Status:             "import",
		}

		willImport := false
		if skipReason, skip := isSkippableZoteroItem(item); skip {
			row.Status = "skip"
			row.Reason = skipReason
			out.Counts.Skipped++
		} else if match, conflict := lookup.match(item, shas); conflict {
			row.Status = "conflict"
			row.Reason = match.reason
			row.ExistingPaperID = match.existingID
			row.ExistingTitle = match.existingTitle
			out.Counts.Conflicts++
			if opts.conflictPolicy == zoteroConflictSkip {
				out.Counts.Skipped++
			} else {
				out.Counts.ToImport++
				willImport = true
			}
		} else {
			out.Counts.ToImport++
			willImport = true
			lookup.record(existingPaperRef{
				ID:    "batch:" + item.ZoteroKey,
				Title: item.Paper.Title,
				Year:  year,
			}, zoteroItemKey(item), item.Paper.DOI, item.Paper.ArXivID, zoteroItemISBNRaw(item), shas)
		}

		if willImport {
			out.Counts.Attachments += attExisting
			out.Counts.MissingAttachments += attMissing
			out.Counts.Notes += noteCount
			out.Counts.Annotations += annotCount
		}

		appendPreviewRow(&out, row)
	}

	if out.Preview == nil {
		out.Preview = []ZoteroImportPreviewItem{}
	}
	return out, nil
}

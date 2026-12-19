package parse

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/paperdoc"
)

// DefaultMinTextChars is the minimum non-whitespace character count required
// for a parsed document to be considered non-empty (spec.md §8.3).
const DefaultMinTextChars = 20

// Status values stored in parsed_docs.status (migrations/0001_init.sql).
const (
	StatusOK     = "ok"
	StatusFailed = "failed"
	StatusEmpty  = "empty"
)

// Capabilities describes structural features detected in a parsed document.
type Capabilities struct {
	HasSections  bool `json:"has_sections"`
	HasCoords    bool `json:"has_coords"`
	HasTables    bool `json:"has_tables"`
	HasEquations bool `json:"has_equations"`
}

// Result holds the DocJSON output and optional raw parser output.
type Result struct {
	Doc     *docjson.Document
	Raw     []byte // Optional raw parser output (e.g. TEI XML, JSON).
	RawExt  string // File extension without leading dot for raw.<RawExt>.
	PagesOK int    // Number of pages successfully parsed; 0 means infer from Doc.
}

// Parser adapts an external or built-in PDF parser to DocJSON (spec.md §8.4).
type Parser interface {
	Name() string
	Version(ctx context.Context) (string, error)
	ConfigHash() string
	Capabilities() Capabilities
	Available(ctx context.Context) bool
	Parse(ctx context.Context, pdfPath string) (*Result, error)
}

// Stats summarizes actual document capabilities and text volume from DocJSON.
type Stats struct {
	Capabilities Capabilities
	TextChars    int
	PagesOK      int
	HasTextLayer bool
	Status       string
}

// ParsedDoc mirrors one row of the parsed_docs table.
type ParsedDoc struct {
	ID               string
	AttachmentID     string
	AttachmentSHA256 string
	Parser           string
	ParserVersion    string
	ConfigHash       string
	Status           string
	HasSections      bool
	HasCoords        bool
	HasTables        bool
	HasEquations     bool
	TextChars        int
	PagesOK          int
	IsCurrent        bool
	ArtifactDir      string
	CreatedAt        int64
}

// SaveOptions configures PrepareOutcome and SavePreparedTx.
type SaveOptions struct {
	MinTextChars int
	// OnIndexed, when non-nil, is called inside the SavePreparedTx transaction
	// after an attachment's paper_docs row is replaced with status='ok'.
	OnIndexed func(ctx context.Context, tx *sql.Tx, paperID, attachmentID string) error
	Now       func() time.Time
}

// InspectDoc inspects doc after conversion to DocJSON and computes capability
// flags, non-whitespace character count, page coverage, and ok/empty status.
func InspectDoc(doc *docjson.Document, pagesOK, minTextChars int) Stats {
	if doc == nil {
		return Stats{Status: StatusEmpty}
	}
	if minTextChars <= 0 {
		minTextChars = DefaultMinTextChars
	}

	var stats Stats
	pagesSeen := make(map[int]struct{})

	for _, b := range doc.Blocks {
		if b.Type == docjson.BlockHeading || len(b.SectionPath) > 0 {
			stats.Capabilities.HasSections = true
		}
		if b.Type == docjson.BlockTable {
			stats.Capabilities.HasTables = true
		}
		if b.Type == docjson.BlockEquation {
			stats.Capabilities.HasEquations = true
		}

		content := b.Text
		if content == "" {
			content = b.Markdown
		}
		chars := countNonSpaceRunes(content)
		stats.TextChars += chars

		for _, s := range b.Spans {
			if s.Rect != nil {
				stats.Capabilities.HasCoords = true
			}
			if chars > 0 {
				pagesSeen[s.Page] = struct{}{}
			}
		}
	}

	switch {
	case pagesOK > 0:
		stats.PagesOK = pagesOK
	case len(pagesSeen) > 0:
		stats.PagesOK = len(pagesSeen)
	case stats.TextChars > 0:
		stats.PagesOK = len(doc.Pages)
	}

	stats.HasTextLayer = stats.TextChars >= minTextChars
	if stats.HasTextLayer {
		stats.Status = StatusOK
	} else {
		stats.Status = StatusEmpty
	}
	return stats
}

func countNonSpaceRunes(s string) int {
	n := 0
	for _, r := range s {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n
}

// ParserPriority returns the tie-breaking priority of spec.md §8.3:
// mineru > paddleocr > docling > grobid > builtin. It only decides between
// results that tie on coordinates, sections, tables and equations. The layout
// parsers that read formulas as LaTeX (MinerU, PaddleOCR) rank above Docling;
// MinerU stays first because its adapter is the longer-proven one (four API
// generations and the cloud), not because of any field PaddleOCR lacks.
func ParserPriority(name string) int {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "mineru":
		return 5
	case "paddleocr":
		return 4
	case "docling":
		return 3
	case "grobid":
		return 2
	case "builtin":
		return 1
	default:
		return 0
	}
}

// SelectBest picks the winning parsed document among candidates according to
// spec.md §8.3: only status='ok' candidates qualify; ordered by
// has_coords > has_sections > (has_tables + has_equations) > text_chars > parser priority.
func SelectBest(candidates []ParsedDoc) (ParsedDoc, bool) {
	var okDocs []ParsedDoc
	for _, c := range candidates {
		if c.Status == StatusOK {
			okDocs = append(okDocs, c)
		}
	}
	if len(okDocs) == 0 {
		return ParsedDoc{}, false
	}

	sort.Slice(okDocs, func(i, j int) bool {
		return betterParsedDoc(okDocs[i], okDocs[j])
	})
	return okDocs[0], true
}

func betterParsedDoc(a, b ParsedDoc) bool {
	if a.HasCoords != b.HasCoords {
		return a.HasCoords
	}
	if a.HasSections != b.HasSections {
		return a.HasSections
	}
	aTE := boolInt(a.HasTables) + boolInt(a.HasEquations)
	bTE := boolInt(b.HasTables) + boolInt(b.HasEquations)
	if aTE != bTE {
		return aTE > bTE
	}
	if a.HasTables != b.HasTables {
		return a.HasTables
	}
	if a.TextChars != b.TextChars {
		return a.TextChars > b.TextChars
	}
	pa, pb := ParserPriority(a.Parser), ParserPriority(b.Parser)
	if pa != pb {
		return pa > pb
	}
	if a.CreatedAt != b.CreatedAt {
		return a.CreatedAt > b.CreatedAt
	}
	return a.ID < b.ID
}

// ArtifactRelDir computes the immutable relative directory path for a parsed
// result under the library directory: derived/<sha256>/<parser>-<version>-<confighash>.
func ArtifactRelDir(attachmentSHA256, parser, version, configHash string) (string, error) {
	sha := sanitizePathSegment(attachmentSHA256)
	p := sanitizePathSegment(parser)
	v := sanitizePathSegment(version)
	cfg := sanitizePathSegment(configHash)
	if sha == "" || p == "" || v == "" || cfg == "" {
		return "", errors.New("parse: attachment_sha256, parser, version, and config_hash must all be non-empty")
	}
	return fmt.Sprintf("derived/%s/%s-%s-%s", sha, p, v, cfg), nil
}

func sanitizePathSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "." || out == ".." || strings.Contains(out, "..") {
		out = strings.ReplaceAll(out, "..", "__")
	}
	return out
}

// WriteArtifacts writes doc.json (and optional raw.*) into the immutable
// derived/<sha256>/<parser>-<version>-<confighash>/ directory under libraryDir.
// If doc.json already exists at the target path, it is left untouched.
func WriteArtifacts(libraryDir string, res *Result) (string, error) {
	if strings.TrimSpace(libraryDir) == "" {
		return "", errors.New("parse: libraryDir is required")
	}
	if res == nil || res.Doc == nil {
		return "", errors.New("parse: result and Doc are required")
	}
	if err := res.Doc.Validate(); err != nil {
		return "", fmt.Errorf("parse: validate DocJSON: %w", err)
	}

	relDir, err := ArtifactRelDir(res.Doc.AttachmentSHA256, res.Doc.Parser, res.Doc.ParserVersion, res.Doc.ConfigHash)
	if err != nil {
		return "", err
	}

	targetDir := filepath.Join(libraryDir, filepath.FromSlash(relDir))
	docPath := filepath.Join(targetDir, "doc.json")
	if _, err := os.Stat(docPath); err == nil {
		// Immutable: already written cleanly.
		return relDir, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("parse: stat existing doc.json: %w", err)
	}

	parentDir := filepath.Dir(targetDir)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return "", fmt.Errorf("parse: create derived parent dir: %w", err)
	}

	tmpDir, err := os.MkdirTemp(parentDir, ".tmp-*")
	if err != nil {
		return "", fmt.Errorf("parse: create temp artifact dir: %w", err)
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	docBytes, err := docjson.Encode(res.Doc)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "doc.json"), docBytes, 0o644); err != nil {
		return "", fmt.Errorf("parse: write doc.json: %w", err)
	}

	if len(res.Raw) > 0 {
		ext := sanitizePathSegment(strings.TrimPrefix(res.RawExt, "."))
		if ext == "" {
			ext = "json"
		}
		if err := os.WriteFile(filepath.Join(tmpDir, "raw."+ext), res.Raw, 0o644); err != nil {
			return "", fmt.Errorf("parse: write raw.%s: %w", ext, err)
		}
	}

	if err := os.Rename(tmpDir, targetDir); err != nil {
		if _, statErr := os.Stat(docPath); statErr == nil {
			// Concurrent writer finished first; treat existing immutable dir as canonical.
			return relDir, nil
		}
		return "", fmt.Errorf("parse: finalize artifact dir: %w", err)
	}
	cleanupTmp = false
	return relDir, nil
}

// WriteRawArtifact writes only a paid/external parser's raw response (raw.<ext>)
// into derived/<sha256>/<parser>-<version>-<confighash>/ when len(res.Raw) > 0.
// Builtin parser outputs are never written to derived/.
func WriteRawArtifact(libraryDir string, res *Result) (string, error) {
	if strings.TrimSpace(libraryDir) == "" || res == nil || res.Doc == nil || len(res.Raw) == 0 {
		return "", nil
	}
	if strings.EqualFold(res.Doc.Parser, BuiltinName) {
		return "", nil
	}
	relDir, err := ArtifactRelDir(res.Doc.AttachmentSHA256, res.Doc.Parser, res.Doc.ParserVersion, res.Doc.ConfigHash)
	if err != nil {
		return "", err
	}
	ext := sanitizePathSegment(strings.TrimPrefix(res.RawExt, "."))
	if ext == "" {
		ext = "json"
	}
	targetDir := filepath.Join(libraryDir, filepath.FromSlash(relDir))
	rawPath := filepath.Join(targetDir, "raw."+ext)
	if _, err := os.Stat(rawPath); err == nil {
		return relDir, nil
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return "", fmt.Errorf("parse: create raw artifact dir: %w", err)
	}
	if err := os.WriteFile(rawPath, res.Raw, 0o644); err != nil {
		return "", fmt.Errorf("parse: write raw.%s: %w", ext, err)
	}
	return relDir, nil
}

// PreparedOutcome holds compressed paper_docs output computed outside any DB
// write transaction.
type PreparedOutcome struct {
	AttachmentID string
	Doc          ParsedDoc
	PaperDoc     paperdoc.PreparedDoc
	PageCount    *int
	HasTextLayer *bool
	NowMS        int64
}

// PrepareOutcome compresses parsed DocJSON into a paperdoc.PreparedDoc (writing
// raw.<ext> to derived/ only for paid/external parsers, never for builtin)
// outside any SQLite transaction.
func PrepareOutcome(
	ctx context.Context,
	libraryDir string,
	attachmentID string,
	attachmentSHA256 string,
	p Parser,
	res *Result,
	parseErr error,
	opts SaveOptions,
) (PreparedOutcome, error) {
	if strings.TrimSpace(attachmentID) == "" {
		return PreparedOutcome{}, errors.New("parse: attachmentID is required")
	}
	if p == nil {
		return PreparedOutcome{}, errors.New("parse: parser is required")
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	nowMS := nowFn().UnixMilli()

	version, err := p.Version(ctx)
	if err != nil {
		return PreparedOutcome{}, fmt.Errorf("parse: resolve parser version: %w", err)
	}
	parserName := p.Name()
	cfgHash := p.ConfigHash()

	// Prefer the actual parsed file SHA when present on res.Doc so an outdated
	// caller-supplied DB SHA never masks an in-place file replacement (MF-3).
	if res != nil && res.Doc != nil && strings.TrimSpace(res.Doc.AttachmentSHA256) != "" {
		attachmentSHA256 = strings.TrimSpace(res.Doc.AttachmentSHA256)
	}
	if strings.TrimSpace(attachmentSHA256) == "" {
		return PreparedOutcome{}, errors.New("parse: attachmentSHA256 is required")
	}

	var docRow ParsedDoc
	docRow.AttachmentID = attachmentID
	docRow.AttachmentSHA256 = attachmentSHA256
	docRow.Parser = parserName
	docRow.ParserVersion = version
	docRow.ConfigHash = cfgHash
	docRow.CreatedAt = nowMS

	var pageCount *int
	var hasTextLayer *bool
	var pdoc paperdoc.PreparedDoc

	if parseErr != nil {
		docRow.Status = StatusFailed
		pdoc = paperdoc.PrepareFailure("", attachmentID, attachmentSHA256, parserName, version, cfgHash, StatusFailed, parseErr.Error(), 0, nowMS)
	} else {
		if res == nil || res.Doc == nil {
			return PreparedOutcome{}, errors.New("parse: nil result with nil parseErr")
		}
		if res.Doc.Parser == "" {
			res.Doc.Parser = parserName
		}
		if res.Doc.ParserVersion == "" {
			res.Doc.ParserVersion = version
		}
		if res.Doc.ConfigHash == "" {
			res.Doc.ConfigHash = cfgHash
		}
		if res.Doc.AttachmentSHA256 == "" {
			res.Doc.AttachmentSHA256 = attachmentSHA256
		}
		if err := res.Doc.Validate(); err != nil {
			return PreparedOutcome{}, fmt.Errorf("parse: validate DocJSON: %w", err)
		}

		// Persist raw output only for external/cloud parsers (never builtin).
		if relDir, err := WriteRawArtifact(libraryDir, res); err != nil {
			return PreparedOutcome{}, err
		} else {
			docRow.ArtifactDir = relDir
		}

		stats := InspectDoc(res.Doc, res.PagesOK, opts.MinTextChars)
		docRow.Status = stats.Status
		docRow.HasSections = stats.Capabilities.HasSections
		docRow.HasCoords = stats.Capabilities.HasCoords
		docRow.HasTables = stats.Capabilities.HasTables
		docRow.HasEquations = stats.Capabilities.HasEquations
		docRow.TextChars = stats.TextChars
		docRow.PagesOK = stats.PagesOK

		if stats.Status == StatusOK {
			// placeholder paperID populated in SavePreparedTx from attachments.paper_id
			pdoc, err = paperdoc.PrepareFromDoc("pending", attachmentID, attachmentSHA256, res.Doc, nowMS)
			if err != nil {
				return PreparedOutcome{}, fmt.Errorf("parse: prepare paper_doc: %w", err)
			}
			pdoc.Record.PaperID = ""
		} else {
			pdoc = paperdoc.PrepareFailure("", attachmentID, attachmentSHA256, parserName, version, cfgHash, stats.Status, "", len(res.Doc.Pages), nowMS)
		}

		if n := len(res.Doc.Pages); n > 0 {
			pageCount = &n
		}
		if parserName == BuiltinName || stats.HasTextLayer {
			htl := stats.HasTextLayer
			hasTextLayer = &htl
		}
	}

	return PreparedOutcome{
		AttachmentID: attachmentID,
		Doc:          docRow,
		PaperDoc:     pdoc,
		PageCount:    pageCount,
		HasTextLayer: hasTextLayer,
		NowMS:        nowMS,
	}, nil
}

// SavePreparedTx persists a PreparedOutcome into paper_docs and paper_body_fts
// within tx, enforcing SelectBest parser priority and invoking opts.OnIndexed
// when an ok parse replaces the stored document.
func SavePreparedTx(
	ctx context.Context,
	tx *sql.Tx,
	prep PreparedOutcome,
	opts SaveOptions,
) (ParsedDoc, bool, error) {
	if tx == nil {
		return ParsedDoc{}, false, errors.New("parse: nil transaction")
	}
	var paperID string
	if err := tx.QueryRowContext(ctx, `SELECT paper_id FROM attachments WHERE id = ?`, prep.AttachmentID).Scan(&paperID); err != nil {
		return ParsedDoc{}, false, fmt.Errorf("parse: lookup attachment %q: %w", prep.AttachmentID, err)
	}

	pdoc := prep.PaperDoc
	pdoc.Record.PaperID = paperID
	seq, replaced, err := paperdoc.UpsertTx(ctx, tx, pdoc)
	if err != nil {
		return ParsedDoc{}, false, err
	}

	// Only update attachment page_count/has_text_layer after UpsertTx accepts
	// the parse so rejected or stale-SHA outcomes never pollute attachment metadata.
	if replaced && (prep.PageCount != nil || prep.HasTextLayer != nil) {
		if err := updateAttachmentMetaTx(ctx, tx, prep.AttachmentID, prep.PageCount, prep.HasTextLayer); err != nil {
			return ParsedDoc{}, false, err
		}
	}

	docRow := prep.Doc
	docRow.ID = strconv.FormatInt(seq, 10)
	switched := replaced && pdoc.Record.Status == StatusOK
	docRow.IsCurrent = switched

	if switched && opts.OnIndexed != nil {
		if err := opts.OnIndexed(ctx, tx, paperID, prep.AttachmentID); err != nil {
			return ParsedDoc{}, false, fmt.Errorf("parse: on indexed callback: %w", err)
		}
	}
	return docRow, switched, nil
}

// ClearStaleCurrentTx deletes paper_docs rows for attachmentID whose
// attachment_sha256 differs from the attachment's current sha256 (the AFTER
// DELETE trigger cleans paper_body_fts automatically).
func ClearStaleCurrentTx(ctx context.Context, tx *sql.Tx, attachmentID string) error {
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM paper_docs
		WHERE attachment_id = ?
		  AND attachment_sha256 <> (SELECT sha256 FROM attachments WHERE id = ?)
	`, attachmentID, attachmentID); err != nil {
		return fmt.Errorf("parse: clear stale paper_docs: %w", err)
	}
	return nil
}

func updateAttachmentMetaTx(ctx context.Context, tx *sql.Tx, attachmentID string, pageCount *int, hasTextLayer *bool) error {
	if pageCount != nil && hasTextLayer != nil {
		_, err := tx.ExecContext(ctx,
			`UPDATE attachments SET page_count = ?, has_text_layer = ? WHERE id = ?`,
			*pageCount, boolInt(*hasTextLayer), attachmentID,
		)
		if err != nil {
			return fmt.Errorf("parse: update attachment page_count and has_text_layer: %w", err)
		}
		return nil
	}
	if pageCount != nil {
		_, err := tx.ExecContext(ctx,
			`UPDATE attachments SET page_count = ? WHERE id = ?`,
			*pageCount, attachmentID,
		)
		if err != nil {
			return fmt.Errorf("parse: update attachment page_count: %w", err)
		}
		return nil
	}
	if hasTextLayer != nil {
		_, err := tx.ExecContext(ctx,
			`UPDATE attachments SET has_text_layer = ? WHERE id = ?`,
			boolInt(*hasTextLayer), attachmentID,
		)
		if err != nil {
			return fmt.Errorf("parse: update attachment has_text_layer: %w", err)
		}
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// sha256File computes the lowercase 64-character hex SHA-256 digest of path.
func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("parse: open %q for sha256: %w", path, err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("parse: hash %q: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func shortSHA256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:12]
}

package paperdoc

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/signalridge/armari/internal/domain/docjson"
)

// cvfWatermarkRe matches the standard CVF Open Access boilerplate injected onto
// CVPR/ICCV/WACV PDFs so image-only PDFs carrying only that watermark are
// classified as StatusEmpty instead of StatusOK.
var cvfWatermarkRe = regexp.MustCompile(`(?is)this\s+(?:cvpr|iccv|wacv)\s+(?:\d{4}\s+)?(?:workshop\s+)?paper\s+is\s+the\s+open\s+access\s+version\b[^.]{0,200}computer\s+vision\s+foundation\.?(?:\s*except\s+for\s+this\s+watermark[^.]{0,300}ieee\s+xplore\.?)?`)

// Status values stored in paper_docs.status.
const (
	StatusOK     = "ok"
	StatusFailed = "failed"
	StatusEmpty  = "empty"

	// DefaultMinTextChars mirrors parse.DefaultMinTextChars so empty/scanned
	// PDFs are classified consistently.
	DefaultMinTextChars = 20
)

// Record mirrors one row in the paper_docs table.
type Record struct {
	Seq              int64
	AttachmentID     string
	PaperID          string
	AttachmentSHA256 string
	Parser           string
	ParserVersion    string
	ConfigHash       string
	Status           string
	Error            string
	HasSections      bool
	HasCoords        bool
	HasTables        bool
	HasGarbledPages  bool
	PageCount        int
	TextChars        int
	BodyHash         string
	OutlineJSON      string
	TextZ            []byte
	LayoutZ          []byte
	UpdatedAt        int64
}

// PreparedDoc contains a fully compressed paper_docs record alongside the
// unencoded FTS strings ready for single-transaction persistence.
type PreparedDoc struct {
	Record       Record
	HeadingsText string
	BodyText     string
}

// PrepareFromDoc converts a validated DocJSON Document (from builtin 2.0 or any
// external/cloud parser) into a zstd-compressed PreparedDoc ready for UpsertTx.
func PrepareFromDoc(
	paperID string,
	attachmentID string,
	attachmentSHA256 string,
	doc *docjson.Document,
	nowMS int64,
) (PreparedDoc, error) {
	if strings.TrimSpace(paperID) == "" || strings.TrimSpace(attachmentID) == "" {
		return PreparedDoc{}, errors.New("paperdoc: paperID and attachmentID are required")
	}
	if doc == nil {
		return PreparedDoc{}, errors.New("paperdoc: doc is nil")
	}
	if attachmentSHA256 == "" {
		attachmentSHA256 = doc.AttachmentSHA256
	}
	if strings.TrimSpace(attachmentSHA256) == "" {
		return PreparedDoc{}, errors.New("paperdoc: attachmentSHA256 is required")
	}
	if nowMS <= 0 {
		nowMS = time.Now().UnixMilli()
	}

	built := docjson.BuildTextAndOutline(doc)

	var hasSections, hasCoords, hasTables bool
	textChars := 0
	effectiveChars := 0
	for _, b := range doc.Blocks {
		if b.Type == docjson.BlockHeading || len(b.SectionPath) > 0 {
			hasSections = true
		}
		if b.Type == docjson.BlockTable {
			hasTables = true
		}
		content := b.Text
		if content == "" {
			content = b.Markdown
		}
		for _, r := range content {
			if !unicode.IsSpace(r) {
				textChars++
			}
		}
		cleaned := cvfWatermarkRe.ReplaceAllString(content, "")
		for _, r := range cleaned {
			if !unicode.IsSpace(r) {
				effectiveChars++
			}
		}
		for _, sp := range b.Spans {
			if sp.Rect != nil {
				hasCoords = true
			}
		}
	}

	status := StatusOK
	if effectiveChars < DefaultMinTextChars {
		status = StatusEmpty
	}

	outlineBytes, err := json.Marshal(built.Outline)
	if err != nil {
		return PreparedDoc{}, fmt.Errorf("paperdoc: marshal outline: %w", err)
	}

	var textZ, layoutZ []byte
	if status == StatusOK {
		textZ, err = Compress([]byte(built.Text))
		if err != nil {
			return PreparedDoc{}, err
		}
		layoutZ, err = EncodeLayout(built.Layout)
		if err != nil {
			return PreparedDoc{}, err
		}
	}

	rec := Record{
		AttachmentID:     attachmentID,
		PaperID:          paperID,
		AttachmentSHA256: attachmentSHA256,
		Parser:           doc.Parser,
		ParserVersion:    doc.ParserVersion,
		ConfigHash:       doc.ConfigHash,
		Status:           status,
		HasSections:      hasSections,
		HasCoords:        hasCoords,
		HasTables:        hasTables,
		HasGarbledPages:  doc.HasGarbledPages,
		PageCount:        len(doc.Pages),
		TextChars:        textChars,
		BodyHash:         built.BodyHash,
		OutlineJSON:      string(outlineBytes),
		TextZ:            textZ,
		LayoutZ:          layoutZ,
		UpdatedAt:        nowMS,
	}
	return PreparedDoc{
		Record:       rec,
		HeadingsText: built.HeadingsText,
		BodyText:     built.BodyText,
	}, nil
}

// PrepareFailure builds a non-ok PreparedDoc (status="failed" or "empty") so
// broken or scanned PDFs are recorded and not retried endlessly.
func PrepareFailure(
	paperID, attachmentID, attachmentSHA256 string,
	parser, parserVersion, configHash string,
	status, errMsg string,
	pageCount int,
	nowMS int64,
) PreparedDoc {
	if status != StatusFailed && status != StatusEmpty {
		status = StatusFailed
	}
	if nowMS <= 0 {
		nowMS = time.Now().UnixMilli()
	}
	return PreparedDoc{
		Record: Record{
			AttachmentID:     attachmentID,
			PaperID:          paperID,
			AttachmentSHA256: attachmentSHA256,
			Parser:           parser,
			ParserVersion:    parserVersion,
			ConfigHash:       configHash,
			Status:           status,
			Error:            errMsg,
			PageCount:        pageCount,
			OutlineJSON:      "{}",
			UpdatedAt:        nowMS,
		},
	}
}

// ParserPriority mirrors parse.ParserPriority (mineru > paddleocr > docling > grobid > builtin).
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

// shouldReplace enforces SelectBest priority when an attachment already has a
// stored paper_docs row for the exact same file content (attachment_sha256).
func shouldReplace(existing, incoming Record) bool {
	// File content changed (relink/replace): always accept the new parse.
	if existing.AttachmentSHA256 != incoming.AttachmentSHA256 {
		return true
	}
	// Never downgrade an existing status='ok' row to failed/empty.
	if existing.Status == StatusOK && incoming.Status != StatusOK {
		return false
	}
	// Existing non-ok row: accept any update.
	if existing.Status != StatusOK {
		return true
	}
	// Same parser refreshing (e.g. builtin 1.1.0 -> 2.0.0 or updated config): allow.
	if strings.EqualFold(existing.Parser, incoming.Parser) {
		return true
	}
	// Different parsers for the same content: enforce parser priority first
	// across known ranked parsers (mineru > paddleocr > docling > grobid > builtin)
	// so builtin 2.0 never overwrites a higher-priority external/cloud parse
	// (Spec §3.2/§5.1), and never let an unranked custom parser downgrade a cloud
	// parser. Unranked custom/test parsers vs builtin fall through to capabilities.
	inPri, exPri := ParserPriority(incoming.Parser), ParserPriority(existing.Parser)
	if inPri > 0 && exPri > 0 && inPri != exPri {
		return inPri > exPri
	}
	if inPri == 0 && exPri >= 2 {
		return false
	}
	// Tie-break on structural capabilities and coverage.
	if incoming.HasCoords != existing.HasCoords {
		return incoming.HasCoords
	}
	if incoming.HasSections != existing.HasSections {
		return incoming.HasSections
	}
	if incoming.HasTables != existing.HasTables {
		return incoming.HasTables
	}
	return incoming.TextChars >= existing.TextChars
}

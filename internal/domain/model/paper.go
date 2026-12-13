package model

import (
	"strings"
	"unicode"
)

// Paper statuses (papers.status).
const (
	StatusDraft       = "draft"
	StatusNeedsReview = "needs_review"
	StatusOK          = "ok"
)

// Read statuses (papers.read_status).
const (
	ReadUnread  = "unread"
	ReadReading = "reading"
	ReadRead    = "read"
)

// Paper is one library entry (papers table plus its relations).
type Paper struct {
	ID           string            `json:"id"`
	Seq          int64             `json:"seq"`
	Status       string            `json:"status"`
	Type         string            `json:"type"`
	Title        string            `json:"title"`
	Abstract     string            `json:"abstract"`
	Year         *int              `json:"year,omitempty"`
	Date         string            `json:"date,omitempty"`
	Venue        string            `json:"venue"`
	VenueShort   string            `json:"venueShort"`
	Volume       string            `json:"volume,omitempty"`
	Issue        string            `json:"issue,omitempty"`
	Pages        string            `json:"pages,omitempty"`
	Publisher    string            `json:"publisher,omitempty"`
	DOI          string            `json:"doi,omitempty"`
	ArXivID      string            `json:"arxivId,omitempty"`
	PMID         string            `json:"pmid,omitempty"`
	URL          string            `json:"url,omitempty"`
	Language     string            `json:"language,omitempty"`
	CitationKey  string            `json:"citationKey,omitempty"`
	Rating       int               `json:"rating"`
	Flagged      bool              `json:"flagged"`
	Private      bool              `json:"private"`
	ReadStatus   string            `json:"readStatus"`
	Extra        map[string]any    `json:"extra,omitempty"`
	FieldSources map[string]string `json:"fieldSources,omitempty"` // field -> source name, "user" means locked
	AddedAt      int64             `json:"addedAt"`
	UpdatedAt    int64             `json:"updatedAt"`
	DeletedAt    *int64            `json:"deletedAt,omitempty"`

	Creators    []Creator    `json:"creators"`
	Tags        []Tag        `json:"tags"`
	Collections []string     `json:"collections,omitempty"` // collection IDs
	Attachments []Attachment `json:"attachments,omitempty"`
}

// Creator is an author, editor or translator in a paper's ordered list.
type Creator struct {
	ID      string `json:"id,omitempty"`
	Family  string `json:"family"`
	Given   string `json:"given"`
	Literal string `json:"literal,omitempty"` // institutional or unsplittable name
	ORCID   string `json:"orcid,omitempty"`
	Role    string `json:"role"` // author, editor, translator
}

// Tag is a user tag.
type Tag struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Color  string `json:"color,omitempty"`
	Source string `json:"source,omitempty"` // user or auto, on paper_tags
	Count  int    `json:"count,omitempty"`  // papers carrying it, in listings
}

// Collection is a folder; folders form a tree through ParentID.
type Collection struct {
	ID       string `json:"id"`
	ParentID string `json:"parentId,omitempty"`
	Name     string `json:"name"`
	Position int    `json:"position"`
	Count    int    `json:"count,omitempty"`
}

// Note is a Markdown note on a paper.
type Note struct {
	ID        string `json:"id"`
	PaperID   string `json:"paperId"`
	BodyMD    string `json:"bodyMd"`
	CreatedAt int64  `json:"createdAt"`
	UpdatedAt int64  `json:"updatedAt"`
}

// FormatCreatorName formats a creator's display name identically to the
// frontend TypeScript formatter (src/ui/creators.ts):
//   - If literal is non-empty after trimming, it is returned verbatim.
//   - If both family and given are non-empty and consist purely of CJK
//     characters (Han, Hiragana, Katakana, Hangul, iteration marks U+3005 /
//     U+309D..U+309E / U+30FD..U+30FE, prolonged sound mark U+30FC, and optional
//     whitespace / middle dots '·' '・' / hyphens '-'), family-first without an
//     ASCII space is returned (e.g. "林知远", "加藤メアリー").
//   - Otherwise Western order ("Given Family") is returned, normalizing shouting
//     ALL-CAPS tokens ("BEN GREEN" -> "Ben Green") while preserving Roman numerals.
func FormatCreatorName(family, given, literal string) string {
	if lit := strings.TrimSpace(literal); lit != "" {
		return lit
	}
	f := strings.TrimSpace(family)
	g := strings.TrimSpace(given)
	switch {
	case f != "" && g != "":
		if isPureCJKName(f) && isPureCJKName(g) {
			return f + g
		}
		return normalizeNameToken(g) + " " + normalizeNameToken(f)
	case f != "":
		return normalizeNameToken(f)
	case g != "":
		return normalizeNameToken(g)
	default:
		return ""
	}
}

func isCJKScriptOrMark(r rune) bool {
	if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) {
		return true
	}
	switch r {
	case '\u3005', '\u30FC', '\u309D', '\u309E', '\u30FD', '\u30FE':
		return true
	default:
		return false
	}
}

func isPureCJKName(s string) bool {
	hasCJK := false
	for _, r := range s {
		if unicode.IsSpace(r) || r == '·' || r == '・' || r == '-' {
			continue
		}
		if isCJKScriptOrMark(r) {
			hasCJK = true
			continue
		}
		return false
	}
	return hasCJK
}

func isRomanNumeral(seg string) bool {
	switch seg {
	case "II", "III", "IV", "VI", "VII", "VIII", "IX":
		return true
	default:
		return false
	}
}

func isNameTokenDelimiter(r rune) bool {
	return unicode.IsSpace(r) || r == '-' || r == '\'' || r == '’'
}

func isAllUpperLetters(runes []rune) bool {
	if len(runes) < 2 {
		return false
	}
	for _, r := range runes {
		if !unicode.IsUpper(r) {
			return false
		}
	}
	return true
}

func normalizeNameToken(part string) string {
	var b strings.Builder
	b.Grow(len(part))
	runes := []rune(part)
	i := 0
	for i < len(runes) {
		if isNameTokenDelimiter(runes[i]) {
			b.WriteRune(runes[i])
			i++
			continue
		}
		start := i
		for i < len(runes) && !isNameTokenDelimiter(runes[i]) {
			i++
		}
		segRunes := runes[start:i]
		seg := string(segRunes)
		if isAllUpperLetters(segRunes) && !isRomanNumeral(seg) {
			b.WriteRune(segRunes[0])
			for _, r := range segRunes[1:] {
				b.WriteRune(unicode.ToLower(r))
			}
		} else {
			b.WriteString(seg)
		}
	}
	return b.String()
}

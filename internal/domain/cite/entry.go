package cite

import (
	"fmt"
	"strconv"
	"strings"
)

// EntryType identifies the bibliographic kind of an entry.
// It covers all types stored in the papers table (spec.md §5.2) plus the subtypes
// of "other" that citation exports distinguish (§6.4).
type EntryType string

const (
	TypeArticle    EntryType = "article"
	TypeConference EntryType = "conference"
	TypePreprint   EntryType = "preprint"
	TypeBook       EntryType = "book"
	TypeChapter    EntryType = "chapter"
	TypeThesis     EntryType = "thesis"
	TypeReport     EntryType = "report"
	TypeWebpage    EntryType = "webpage"
	TypeDataset    EntryType = "dataset"
	TypeSoftware   EntryType = "software"
	TypeOther      EntryType = "other"
)

// ExtraSubtypeKey is the papers.extra key that stores the subtype of an "other" paper.
const ExtraSubtypeKey = "bib_type"

// Subtype returns t when papers.type cannot express it, or "". Such entries are
// stored as type "other" with the subtype under ExtraSubtypeKey.
func (t EntryType) Subtype() string {
	switch t {
	case TypeWebpage, TypeDataset, TypeSoftware:
		return string(t)
	}
	return ""
}

// EntryTypeForPaper returns the entry type of a stored paper type and its extra fields.
func EntryTypeForPaper(paperType string, extra map[string]any) EntryType {
	if paperType == "" {
		return TypeArticle
	}
	if paperType == string(TypeOther) {
		for _, key := range []string{ExtraSubtypeKey, "subtype"} {
			sub, _ := extra[key].(string)
			if t := EntryType(strings.ToLower(sub)); t.Subtype() != "" {
				return t
			}
		}
	}
	return EntryType(paperType)
}

// Role identifies a creator's role on an entry (spec.md §5.2 paper_creators.role).
type Role string

const (
	RoleAuthor     Role = "author"
	RoleEditor     Role = "editor"
	RoleTranslator Role = "translator"
)

// Creator represents an author, editor, or translator (spec.md §5.2 creators).
// Institutional or unsplit names use Literal; personal names use Family and Given.
type Creator struct {
	Family              string `json:"family,omitempty"`
	Given               string `json:"given,omitempty"`
	Literal             string `json:"literal,omitempty"`
	NonDroppingParticle string `json:"non_dropping_particle,omitempty"`
	DroppingParticle    string `json:"dropping_particle,omitempty"`
	Suffix              string `json:"suffix,omitempty"`
	CommaSuffix         bool   `json:"comma_suffix,omitempty"`
	ORCID               string `json:"orcid,omitempty"`
	Role                Role   `json:"role,omitempty"`
}

// EffectiveRole returns the creator's role, defaulting to RoleAuthor when empty.
func (c Creator) EffectiveRole() Role {
	if c.Role == "" {
		return RoleAuthor
	}
	return c.Role
}

// DisplayName formats the creator as "Family, Given" or Literal.
func (c Creator) DisplayName() string {
	if c.Literal != "" && c.Family == "" && c.Given == "" {
		return c.Literal
	}
	if c.Family != "" && c.Given != "" {
		return c.Family + ", " + c.Given
	}
	if c.Family != "" {
		return c.Family
	}
	if c.Given != "" {
		return c.Given
	}
	return c.Literal
}

// Entry is the bibliography record used for citation key generation, export, and import.
// Its fields mirror the papers and creators tables (spec.md §5.2) without coupling to
// internal/library.
type Entry struct {
	ID          string         `json:"id,omitempty"`
	Type        EntryType      `json:"type"`
	Title       string         `json:"title"`
	Creators    []Creator      `json:"creators,omitempty"`
	Year        int            `json:"year,omitempty"`
	Date        string         `json:"date,omitempty"`
	Venue       string         `json:"venue,omitempty"`
	VenueShort  string         `json:"venue_short,omitempty"`
	Volume      string         `json:"volume,omitempty"`
	Issue       string         `json:"issue,omitempty"`
	Pages       string         `json:"pages,omitempty"`
	Publisher   string         `json:"publisher,omitempty"`
	DOI         string         `json:"doi,omitempty"`
	ArXivID     string         `json:"arxiv_id,omitempty"`
	PMID        string         `json:"pmid,omitempty"`
	URL         string         `json:"url,omitempty"`
	Language    string         `json:"language,omitempty"`
	Abstract    string         `json:"abstract,omitempty"`
	CitationKey string         `json:"citation_key,omitempty"`
	Keywords    []string       `json:"keywords,omitempty"`
	Extra       map[string]any `json:"extra,omitempty"`
	// Files lists the PDF paths of a BibTeX "file" field, as written there.
	Files []string `json:"-"`
}

// EffectiveType returns Type, defaulting to TypeArticle when empty.
func (e Entry) EffectiveType() EntryType {
	if e.Type == "" {
		return TypeArticle
	}
	return e.Type
}

// EffectiveYear returns Year if positive, or extracts a 4-digit year prefix from Date.
func (e Entry) EffectiveYear() int {
	if e.Year > 0 {
		return e.Year
	}
	year, _, _ := parseISODate(e.Date)
	return year
}

// CreatorsByRole returns creators matching the given role.
func (e Entry) CreatorsByRole(role Role) []Creator {
	var out []Creator
	for _, c := range e.Creators {
		if c.EffectiveRole() == role {
			out = append(out, c)
		}
	}
	return out
}

func (e Entry) extraString(keys ...string) string {
	if len(e.Extra) == 0 {
		return ""
	}
	for _, k := range keys {
		v, ok := e.Extra[k]
		if !ok || v == nil {
			continue
		}
		switch s := v.(type) {
		case string:
			if strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		case fmt.Stringer:
			if str := strings.TrimSpace(s.String()); str != "" {
				return str
			}
		case int, int64, float64:
			return fmt.Sprint(s)
		}
	}
	return ""
}

func (e *Entry) setExtra(key, val string) {
	val = strings.TrimSpace(val)
	if val == "" {
		return
	}
	if e.Extra == nil {
		e.Extra = make(map[string]any)
	}
	e.Extra[key] = val
}

func (e Entry) effectiveKeywords() []string {
	if len(e.Keywords) > 0 {
		return e.Keywords
	}
	if len(e.Extra) == 0 {
		return nil
	}
	raw, ok := e.Extra["keywords"]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		var out []string
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case string:
		return splitKeywords(v)
	}
	return nil
}

// ImportError describes a non-fatal error for a single record during bibliography import.
type ImportError struct {
	Index   int
	Line    int
	Key     string
	Message string
	Err     error
}

// Error implements the error interface.
func (e ImportError) Error() string {
	var b strings.Builder
	b.WriteString("cite import")
	if e.Index >= 0 {
		fmt.Fprintf(&b, " record #%d", e.Index+1)
	}
	if e.Line > 0 {
		fmt.Fprintf(&b, " (line %d)", e.Line)
	}
	if e.Key != "" {
		fmt.Fprintf(&b, " [%s]", e.Key)
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	if e.Err != nil {
		b.WriteString(": ")
		b.WriteString(e.Err.Error())
	}
	return b.String()
}

// Unwrap returns the underlying error, if any.
func (e ImportError) Unwrap() error {
	return e.Err
}

// ImportResult holds successfully parsed entries and per-record errors.
type ImportResult struct {
	Entries []Entry
	Errors  []ImportError
}

// normalizeDOI strips URL prefixes and lowercases the DOI per spec.md §5.1.
func normalizeDOI(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	for _, prefix := range []string{
		"https://doi.org/",
		"http://doi.org/",
		"https://dx.doi.org/",
		"http://dx.doi.org/",
		"doi:",
	} {
		if strings.HasPrefix(lower, prefix) {
			s = strings.TrimSpace(s[len(prefix):])
			break
		}
	}
	return strings.ToLower(s)
}

// normalizeArXivID strips URL/arXiv prefixes and optional version suffix (e.g. "v2").
// It returns the base arXiv ID and the extracted version suffix if present.
func normalizeArXivID(raw string) (id string, version string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ""
	}
	lower := strings.ToLower(s)
	for _, prefix := range []string{
		"https://arxiv.org/abs/",
		"http://arxiv.org/abs/",
		"https://arxiv.org/pdf/",
		"http://arxiv.org/pdf/",
		"arxiv:",
	} {
		if strings.HasPrefix(lower, prefix) {
			s = strings.TrimSpace(s[len(prefix):])
			break
		}
	}
	s = strings.TrimSuffix(s, ".pdf")
	// Check trailing version suffix vN where N is digits.
	if idx := strings.LastIndexByte(s, 'v'); idx > 0 && idx < len(s)-1 {
		tail := s[idx+1:]
		allDigits := true
		for i := 0; i < len(tail); i++ {
			if tail[i] < '0' || tail[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return s[:idx], "v" + tail
		}
	}
	return s, ""
}

func parseISODate(raw string) (year, month, day int) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, 0, 0
	}
	// Accept YYYY, YYYY-MM, YYYY-MM-DD, or YYYY/MM/DD.
	sep := "-"
	if strings.Contains(s, "/") {
		sep = "/"
	}
	parts := strings.Split(s, sep)
	if len(parts) >= 1 && len(parts[0]) == 4 {
		if y, err := strconv.Atoi(parts[0]); err == nil && y > 0 {
			year = y
		}
	}
	if len(parts) >= 2 && len(parts[1]) >= 1 && len(parts[1]) <= 2 {
		if m, err := strconv.Atoi(parts[1]); err == nil && m >= 1 && m <= 12 {
			month = m
		}
	}
	if len(parts) >= 3 && len(parts[2]) >= 1 {
		dStr := parts[2]
		if len(dStr) > 2 {
			dStr = dStr[:2]
		}
		if d, err := strconv.Atoi(dStr); err == nil && d >= 1 && d <= 31 {
			day = d
		}
	}
	return year, month, day
}

func formatISODate(year, month, day int) string {
	if year <= 0 {
		return ""
	}
	if month >= 1 && month <= 12 {
		if day >= 1 && day <= 31 {
			return fmt.Sprintf("%04d-%02d-%02d", year, month, day)
		}
		return fmt.Sprintf("%04d-%02d", year, month)
	}
	return fmt.Sprintf("%04d", year)
}

func splitKeywords(s string) []string {
	sep := ","
	if strings.Contains(s, ";") {
		sep = ";"
	}
	parts := strings.Split(s, sep)
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// resolveExportKeys assigns deterministic unique citation keys for export without
// mutating the caller's Entry slice. All non-empty formal CitationKeys are
// reserved before temporary keys are generated for draft entries (spec.md §6.4).
func resolveExportKeys(entries []Entry) []string {
	keys := make([]string, len(entries))
	used := make(map[string]bool, len(entries))

	// Pass 1: reserve every distinct non-empty formal key first so drafts never
	// displace existing citation keys.
	var dupFormals []int
	for i, e := range entries {
		k := strings.TrimSpace(e.CitationKey)
		if k == "" {
			continue
		}
		if !used[k] {
			used[k] = true
			keys[i] = k
		} else {
			dupFormals = append(dupFormals, i)
		}
	}
	for _, i := range dupFormals {
		k := Unique(strings.TrimSpace(entries[i].CitationKey), func(cand string) bool { return used[cand] })
		used[k] = true
		keys[i] = k
	}

	// Pass 2: generate temporary keys for drafts without a CitationKey.
	for i, e := range entries {
		if keys[i] != "" {
			continue
		}
		k := Unique(GenerateKey(e), func(cand string) bool { return used[cand] })
		used[k] = true
		keys[i] = k
	}
	return keys
}

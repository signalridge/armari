package cite

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
)

var entryTypeToCSL = map[EntryType]string{
	TypeArticle:    "article-journal",
	TypeConference: "paper-conference",
	TypePreprint:   "article",
	TypeBook:       "book",
	TypeChapter:    "chapter",
	TypeThesis:     "thesis",
	TypeReport:     "report",
	TypeWebpage:    "webpage",
	TypeDataset:    "dataset",
	TypeSoftware:   "software",
	TypeOther:      "document",
}

var cslToEntryType = map[string]EntryType{
	"article-journal":     TypeArticle,
	"journal-article":     TypeArticle,
	"article-magazine":    TypeArticle,
	"article-newspaper":   TypeArticle,
	"paper-conference":    TypeConference,
	"proceedings-article": TypeConference,
	"article":             TypePreprint,
	"manuscript":          TypePreprint,
	"posted-content":      TypePreprint,
	"book":                TypeBook,
	"edited-book":         TypeBook,
	"monograph":           TypeBook,
	"chapter":             TypeChapter,
	"book-chapter":        TypeChapter,
	"thesis":              TypeThesis,
	"dissertation":        TypeThesis,
	"report":              TypeReport,
	"webpage":             TypeWebpage,
	"post-weblog":         TypeWebpage,
	"post":                TypeWebpage,
	"dataset":             TypeDataset,
	"software":            TypeSoftware,
	"document":            TypeOther,
}

type cslName struct {
	Family              string `json:"family,omitempty"`
	Given               string `json:"given,omitempty"`
	Literal             string `json:"literal,omitempty"`
	NonDroppingParticle string `json:"non-dropping-particle,omitempty"`
	DroppingParticle    string `json:"dropping-particle,omitempty"`
	Suffix              string `json:"suffix,omitempty"`
	CommaSuffix         bool   `json:"comma-suffix,omitempty"`
}

type cslDate struct {
	DateParts [][]int `json:"date-parts,omitempty"`
	Literal   string  `json:"literal,omitempty"`
	Raw       string  `json:"raw,omitempty"`
}

type cslExportItem struct {
	ID                  string    `json:"id"`
	Type                string    `json:"type"`
	Title               string    `json:"title,omitempty"`
	TitleShort          string    `json:"title-short,omitempty"`
	Author              []cslName `json:"author,omitempty"`
	Editor              []cslName `json:"editor,omitempty"`
	Translator          []cslName `json:"translator,omitempty"`
	Issued              *cslDate  `json:"issued,omitempty"`
	Accessed            *cslDate  `json:"accessed,omitempty"`
	ContainerTitle      string    `json:"container-title,omitempty"`
	ContainerTitleShort string    `json:"container-title-short,omitempty"`
	CollectionTitle     string    `json:"collection-title,omitempty"`
	EventTitle          string    `json:"event-title,omitempty"`
	EventPlace          string    `json:"event-place,omitempty"`
	Volume              string    `json:"volume,omitempty"`
	Issue               string    `json:"issue,omitempty"`
	Page                string    `json:"page,omitempty"`
	ChapterNumber       string    `json:"chapter-number,omitempty"`
	Edition             string    `json:"edition,omitempty"`
	Number              string    `json:"number,omitempty"`
	Status              string    `json:"status,omitempty"`
	Publisher           string    `json:"publisher,omitempty"`
	PublisherPlace      string    `json:"publisher-place,omitempty"`
	Genre               string    `json:"genre,omitempty"`
	DOI                 string    `json:"DOI,omitempty"`
	PMID                string    `json:"PMID,omitempty"`
	ISBN                string    `json:"ISBN,omitempty"`
	ISSN                string    `json:"ISSN,omitempty"`
	Archive             string    `json:"archive,omitempty"`
	ArchiveLocation     string    `json:"archive_location,omitempty"`
	ArchiveCollection   string    `json:"archive_collection,omitempty"`
	URL                 string    `json:"URL,omitempty"`
	Language            string    `json:"language,omitempty"`
	Keyword             string    `json:"keyword,omitempty"`
	Note                string    `json:"note,omitempty"`
	Abstract            string    `json:"abstract,omitempty"`
}

// ExportCSLJSON serializes entries as a pretty-printed CSL-JSON array.
func ExportCSLJSON(entries []Entry) ([]byte, error) {
	keys := resolveExportKeys(entries)
	items := make([]cslExportItem, 0, len(entries))
	for i, e := range entries {
		items = append(items, entryToCSLItem(e, keys[i]))
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(items); err != nil {
		return nil, fmt.Errorf("marshal csl-json: %w", err)
	}
	return buf.Bytes(), nil
}

func entryToCSLItem(e Entry, key string) cslExportItem {
	cslType, ok := entryTypeToCSL[e.EffectiveType()]
	if !ok {
		cslType = "document"
	}

	item := cslExportItem{
		ID:                  key,
		Type:                cslType,
		Title:               e.Title,
		TitleShort:          e.extraString("title_short", "title-short", "shorttitle"),
		Author:              creatorsToCSL(e.CreatorsByRole(RoleAuthor)),
		Editor:              creatorsToCSL(e.CreatorsByRole(RoleEditor)),
		Translator:          creatorsToCSL(e.CreatorsByRole(RoleTranslator)),
		ContainerTitleShort: e.VenueShort,
		CollectionTitle:     e.extraString("series"),
		EventTitle:          e.extraString("event_title", "event-title", "event"),
		EventPlace:          e.extraString("event_place", "event-place"),
		Volume:              e.Volume,
		Issue:               e.Issue,
		Page:                e.Pages,
		ChapterNumber:       e.extraString("chapter"),
		Edition:             e.extraString("edition"),
		Number:              e.extraString("number", "report_number"),
		Status:              e.extraString("status"),
		Publisher:           e.Publisher,
		PublisherPlace:      e.extraString("address", "location"),
		Genre:               e.extraString("thesis_type", "report_type", "genre"),
		DOI:                 e.DOI,
		PMID:                e.PMID,
		ISBN:                e.extraString("isbn"),
		ISSN:                e.extraString("issn"),
		URL:                 e.URL,
		Language:            e.Language,
		Keyword:             strings.Join(e.effectiveKeywords(), ", "),
		Note:                e.extraString("note"),
		Abstract:            e.Abstract,
	}

	if e.EffectiveType() == TypeThesis || e.EffectiveType() == TypeReport {
		if e.Venue != "" && item.Publisher == "" {
			item.Publisher = e.Venue
		} else {
			item.ContainerTitle = e.Venue
		}
	} else {
		item.ContainerTitle = e.Venue
	}

	if e.ArXivID != "" {
		item.Archive = "arXiv"
		item.ArchiveLocation = e.ArXivID
		item.ArchiveCollection = e.extraString("primary_class", "primaryClass", "arxiv_primary_class")
	}

	year, month, day := parseISODate(e.Date)
	if e.Year > 0 {
		year = e.Year
	}
	if year > 0 {
		dp := []int{year}
		if month > 0 {
			dp = append(dp, month)
			if day > 0 {
				dp = append(dp, day)
			}
		}
		item.Issued = &cslDate{DateParts: [][]int{dp}}
	}

	if accRaw := e.extraString("accessed", "urldate"); accRaw != "" {
		ay, am, ad := parseISODate(accRaw)
		if ay > 0 {
			dp := []int{ay}
			if am > 0 {
				dp = append(dp, am)
				if ad > 0 {
					dp = append(dp, ad)
				}
			}
			item.Accessed = &cslDate{DateParts: [][]int{dp}}
		} else {
			item.Accessed = &cslDate{Raw: accRaw}
		}
	}

	return item
}

func creatorsToCSL(creators []Creator) []cslName {
	if len(creators) == 0 {
		return nil
	}
	out := make([]cslName, 0, len(creators))
	for _, c := range creators {
		if c.Literal != "" && c.Family == "" && c.Given == "" {
			out = append(out, cslName{Literal: c.Literal})
		} else {
			out = append(out, cslName{
				Family:              c.Family,
				Given:               c.Given,
				Literal:             c.Literal,
				NonDroppingParticle: c.NonDroppingParticle,
				DroppingParticle:    c.DroppingParticle,
				Suffix:              c.Suffix,
				CommaSuffix:         c.CommaSuffix,
			})
		}
	}
	return out
}

// ParseCSLJSON parses a CSL-JSON array or single object from r.
// Individual item decode errors are reported in ImportResult.Errors without
// failing valid items in the same array.
func ParseCSLJSON(r io.Reader) (ImportResult, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return ImportResult{}, fmt.Errorf("read csl-json: %w", err)
	}
	return ParseCSLJSONString(string(data)), nil
}

// ParseCSLJSONString parses a CSL-JSON array or single object from s.
func ParseCSLJSONString(s string) ImportResult {
	var res ImportResult
	trimmed := bytes.TrimSpace(bytes.TrimPrefix([]byte(s), []byte("\xEF\xBB\xBF")))
	if len(trimmed) == 0 {
		return res
	}

	var rawItems []json.RawMessage
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &rawItems); err != nil {
			res.Errors = append(res.Errors, ImportError{
				Index:   0,
				Message: "invalid CSL-JSON array",
				Err:     err,
			})
			return res
		}
	case '{':
		rawItems = []json.RawMessage{trimmed}
	default:
		res.Errors = append(res.Errors, ImportError{
			Index:   0,
			Message: "expected CSL-JSON array or object",
		})
		return res
	}

	for i, raw := range rawItems {
		entry, err := decodeCSLItem(raw)
		if err != nil {
			res.Errors = append(res.Errors, ImportError{
				Index:   i,
				Key:     extractCSLKeyHint(raw),
				Message: "invalid CSL-JSON item",
				Err:     err,
			})
			continue
		}
		res.Entries = append(res.Entries, entry)
	}
	return res
}

type cslImportItem struct {
	ID                  string         `json:"id"`
	CitationKey         string         `json:"citation-key"`
	Type                string         `json:"type"`
	Title               cslStringField `json:"title"`
	TitleShort          cslStringField `json:"title-short"`
	Author              []cslName      `json:"author"`
	Editor              []cslName      `json:"editor"`
	Translator          []cslName      `json:"translator"`
	Issued              *cslImportDate `json:"issued"`
	Accessed            *cslImportDate `json:"accessed"`
	ContainerTitle      cslStringField `json:"container-title"`
	ContainerTitleShort cslStringField `json:"container-title-short"`
	CollectionTitle     cslStringField `json:"collection-title"`
	EventTitle          cslStringField `json:"event-title"`
	EventPlace          cslStringField `json:"event-place"`
	Volume              cslScalarStr   `json:"volume"`
	Issue               cslScalarStr   `json:"issue"`
	Page                cslScalarStr   `json:"page"`
	ChapterNumber       cslScalarStr   `json:"chapter-number"`
	Edition             cslScalarStr   `json:"edition"`
	Status              cslStringField `json:"status"`
	Publisher           cslStringField `json:"publisher"`
	PublisherPlace      cslStringField `json:"publisher-place"`
	Genre               cslStringField `json:"genre"`
	DOI                 cslStringField `json:"DOI"`
	PMID                cslScalarStr   `json:"PMID"`
	ISBN                cslStringField `json:"ISBN"`
	ISSN                cslStringField `json:"ISSN"`
	Archive             cslStringField `json:"archive"`
	ArchiveLocation     cslStringField `json:"archive_location"`
	ArchiveCollection   cslStringField `json:"archive_collection"`
	Number              cslScalarStr   `json:"number"`
	URL                 cslStringField `json:"URL"`
	Language            cslStringField `json:"language"`
	Keyword             cslStringField `json:"keyword"`
	Note                cslStringField `json:"note"`
	Abstract            cslStringField `json:"abstract"`
}

// cslStringField accepts either a JSON string or a JSON array of strings (as emitted by Crossref).
type cslStringField string

func (f *cslStringField) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*f = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*f = cslStringField(s)
		return nil
	}
	var arr []string
	if err := json.Unmarshal(data, &arr); err == nil {
		if len(arr) > 0 {
			*f = cslStringField(arr[0])
		}
		return nil
	}
	return fmt.Errorf("expected string or string array")
}

// cslScalarStr accepts string or number (some CSL-JSON producers emit numeric volume/issue/edition).
type cslScalarStr string

func (f *cslScalarStr) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*f = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*f = cslScalarStr(s)
		return nil
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&n); err == nil {
		// Only accept actual JSON numbers, not objects/arrays/booleans.
		if len(data) > 0 && (data[0] == '-' || (data[0] >= '0' && data[0] <= '9')) {
			*f = cslScalarStr(n.String())
			return nil
		}
	}
	return fmt.Errorf("expected string or number")
}

type cslImportDate struct {
	DateParts [][]json.RawMessage `json:"date-parts"`
	Literal   string              `json:"literal"`
	Raw       string              `json:"raw"`
}

func decodeCSLItem(raw []byte) (Entry, error) {
	var item cslImportItem
	if err := json.Unmarshal(raw, &item); err != nil {
		return Entry{}, err
	}

	entryType, ok := cslToEntryType[strings.ToLower(strings.TrimSpace(item.Type))]
	if !ok {
		if strings.TrimSpace(item.Type) == "" {
			entryType = TypeArticle
		} else {
			entryType = TypeOther
		}
	}

	key := strings.TrimSpace(item.CitationKey)
	if key == "" {
		key = strings.TrimSpace(item.ID)
	}

	e := Entry{
		Type:        entryType,
		Title:       strings.TrimSpace(string(item.Title)),
		Venue:       strings.TrimSpace(string(item.ContainerTitle)),
		VenueShort:  strings.TrimSpace(string(item.ContainerTitleShort)),
		Volume:      strings.TrimSpace(string(item.Volume)),
		Issue:       strings.TrimSpace(string(item.Issue)),
		Pages:       normalizePages(string(item.Page)),
		Publisher:   strings.TrimSpace(string(item.Publisher)),
		DOI:         normalizeDOI(string(item.DOI)),
		PMID:        strings.TrimSpace(string(item.PMID)),
		URL:         strings.TrimSpace(string(item.URL)),
		Language:    strings.TrimSpace(string(item.Language)),
		Abstract:    strings.TrimSpace(string(item.Abstract)),
		CitationKey: key,
	}

	for _, a := range item.Author {
		e.Creators = append(e.Creators, cslNameToCreator(a, RoleAuthor))
	}
	for _, ed := range item.Editor {
		e.Creators = append(e.Creators, cslNameToCreator(ed, RoleEditor))
	}
	for _, tr := range item.Translator {
		e.Creators = append(e.Creators, cslNameToCreator(tr, RoleTranslator))
	}

	if item.Issued != nil {
		y, m, d := parseCSLDate(item.Issued)
		if y > 0 {
			e.Year = y
			if m > 0 {
				e.Date = formatISODate(y, m, d)
			}
		}
	}

	if e.Type == TypeThesis || e.Type == TypeReport {
		if e.Venue == "" && e.Publisher != "" {
			e.Venue = e.Publisher
			e.Publisher = ""
		}
	}

	// Detect arXiv preprint from archive/number fields.
	if strings.EqualFold(strings.TrimSpace(string(item.Archive)), "arXiv") && strings.TrimSpace(string(item.ArchiveLocation)) != "" {
		id, ver := normalizeArXivID(string(item.ArchiveLocation))
		e.ArXivID = id
		if ver != "" {
			e.setExtra("arxiv_version", ver)
		}
		if e.Type == TypeArticle && e.Venue == "" {
			e.Type = TypePreprint
		}
	} else if strings.HasPrefix(strings.ToLower(string(item.Number)), "arxiv:") {
		id, ver := normalizeArXivID(string(item.Number))
		e.ArXivID = id
		if ver != "" {
			e.setExtra("arxiv_version", ver)
		}
	}
	if ac := strings.TrimSpace(string(item.ArchiveCollection)); ac != "" {
		e.setExtra("primary_class", ac)
	}

	if item.Accessed != nil {
		ay, am, ad := parseCSLDate(item.Accessed)
		if ay > 0 {
			e.setExtra("accessed", formatISODate(ay, am, ad))
		} else if raw := strings.TrimSpace(item.Accessed.Raw); raw != "" {
			e.setExtra("accessed", raw)
		} else if lit := strings.TrimSpace(item.Accessed.Literal); lit != "" {
			e.setExtra("accessed", lit)
		}
	}

	if genre := strings.TrimSpace(string(item.Genre)); genre != "" {
		if e.Type == TypeThesis {
			e.setExtra("thesis_type", genre)
		} else if e.Type == TypeReport {
			e.setExtra("report_type", genre)
		} else {
			e.setExtra("genre", genre)
		}
	}
	e.setExtra("title_short", string(item.TitleShort))
	e.setExtra("event_title", string(item.EventTitle))
	e.setExtra("event_place", string(item.EventPlace))
	e.setExtra("status", string(item.Status))
	if num := strings.TrimSpace(string(item.Number)); num != "" && !strings.HasPrefix(strings.ToLower(num), "arxiv:") {
		e.setExtra("number", num)
	}
	e.setExtra("series", string(item.CollectionTitle))
	e.setExtra("chapter", string(item.ChapterNumber))
	e.setExtra("edition", string(item.Edition))
	e.setExtra("address", string(item.PublisherPlace))
	e.setExtra("isbn", string(item.ISBN))
	e.setExtra("issn", string(item.ISSN))
	e.setExtra("note", string(item.Note))
	if kw := strings.TrimSpace(string(item.Keyword)); kw != "" {
		e.Keywords = splitKeywords(kw)
	}

	return e, nil
}

func cslNameToCreator(n cslName, role Role) Creator {
	return Creator{
		Family:              strings.TrimSpace(n.Family),
		Given:               strings.TrimSpace(n.Given),
		Literal:             strings.TrimSpace(n.Literal),
		NonDroppingParticle: strings.TrimSpace(n.NonDroppingParticle),
		DroppingParticle:    strings.TrimSpace(n.DroppingParticle),
		Suffix:              strings.TrimSpace(n.Suffix),
		CommaSuffix:         n.CommaSuffix,
		Role:                role,
	}
}

func parseCSLDate(d *cslImportDate) (year, month, day int) {
	if len(d.DateParts) > 0 && len(d.DateParts[0]) > 0 {
		parts := d.DateParts[0]
		parsePart := func(raw json.RawMessage) int {
			var n int
			if err := json.Unmarshal(raw, &n); err == nil {
				return n
			}
			var s string
			if err := json.Unmarshal(raw, &s); err == nil {
				v, _ := strconv.Atoi(strings.TrimSpace(s))
				return v
			}
			return 0
		}
		year = parsePart(parts[0])
		if len(parts) >= 2 {
			month = parsePart(parts[1])
		}
		if len(parts) >= 3 {
			day = parsePart(parts[2])
		}
		return year, month, day
	}
	if d.Raw != "" {
		return parseISODate(d.Raw)
	}
	if d.Literal != "" {
		return parseISODate(d.Literal)
	}
	return 0, 0, 0
}

func extractCSLKeyHint(raw []byte) string {
	var hint struct {
		ID          string `json:"id"`
		CitationKey string `json:"citation-key"`
	}
	if json.Unmarshal(raw, &hint) == nil {
		if hint.CitationKey != "" {
			return hint.CitationKey
		}
		return hint.ID
	}
	return ""
}

package scrape

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/pdftext"
	"github.com/signalridge/armari/internal/domain/provider"
)

// CandidateOrigin records where an identifier clue was found.
type CandidateOrigin string

const (
	OriginArXivStamp  CandidateOrigin = "arxiv_stamp"
	OriginXMP         CandidateOrigin = "pdf_xmp"
	OriginPDFMetadata CandidateOrigin = "pdf_metadata"
	OriginPage1Body   CandidateOrigin = "page1_body"
	OriginFilename    CandidateOrigin = "filename"
	OriginPage1Refs   CandidateOrigin = "page1_refs"
	OriginGROBID      CandidateOrigin = "grobid"
)

var (
	arxivStampRe    = regexp.MustCompile(`(?i)\barxiv:\s*(?:\d{4}\.\d{4,5}|[a-z-]+(?:\.[a-z-]+)?/\d{7})(?:v[1-9]\d*)?\s*\[[a-z-]+(?:\.[a-z-]+)?\]`)
	arxivPrefixRe   = regexp.MustCompile(`(?i)^arxiv\s*:`)
	doiOnlyPrefixRe = regexp.MustCompile(`(?i)^doi\s*:`)
)

// IdentifierCandidate is a normalized identifier paired with where it appeared.
type IdentifierCandidate struct {
	Value        string          `json:"value"`
	Version      string          `json:"version,omitempty"`
	Origin       CandidateOrigin `json:"origin"`
	InReferences bool            `json:"inReferences,omitempty"`
}

// HeaderClue is optional front-matter metadata extracted by GROBID (spec.md §6.2).
type HeaderClue struct {
	Title   string   `json:"title,omitempty"`
	DOI     string   `json:"doi,omitempty"`
	ArXivID string   `json:"arxivId,omitempty"`
	Authors []string `json:"authors,omitempty"`
	Year    int      `json:"year,omitempty"`
}

// HeaderParser is an optional hook for GROBID front-matter parsing (spec.md §6.2).
type HeaderParser interface {
	ParseHeader(ctx context.Context, pdfPath string) (*HeaderClue, error)
}

// IdentifyOptions configures PDF identification.
type IdentifyOptions struct {
	HeaderParser HeaderParser
	Filename     string
}

// IdentifyResult holds all clues extracted locally from a PDF file.
type IdentifyResult struct {
	PDFPath        string                   `json:"pdfPath,omitempty"`
	Filename       string                   `json:"filename,omitempty"`
	PageCount      int                      `json:"pageCount,omitempty"`
	HasTextLayer   bool                     `json:"hasTextLayer"`
	FirstPage      pdftext.Page             `json:"firstPage,omitempty"`
	FirstPageText  string                   `json:"firstPageText,omitempty"`
	Metadata       pdftext.DocumentMetadata `json:"metadata,omitempty"`
	DOIs           []IdentifierCandidate    `json:"dois,omitempty"`
	ArXivIDs       []IdentifierCandidate    `json:"arxivIds,omitempty"`
	GuessedTitle   string                   `json:"guessedTitle,omitempty"`
	MetadataTitle  string                   `json:"metadataTitle,omitempty"`
	GuessedAuthors []model.Creator          `json:"guessedAuthors,omitempty"`
	GuessedYear    int                      `json:"guessedYear,omitempty"`
	GROBIDHeader   *HeaderClue              `json:"grobidHeader,omitempty"`
}

// PrimaryDOI returns the highest-priority non-reference DOI candidate, if any.
func (r IdentifyResult) PrimaryDOI() string {
	for _, c := range r.DOIs {
		if !c.InReferences {
			return c.Value
		}
	}
	return ""
}

// PrimaryArXiv returns the highest-priority non-reference arXiv ID candidate, if any.
func (r IdentifyResult) PrimaryArXiv() string {
	for _, c := range r.ArXivIDs {
		if !c.InReferences {
			return c.Value
		}
	}
	return ""
}

// ConfidentArXiv returns the highest-priority non-reference arXiv ID from an
// authoritative document signal (GROBID header, official margin arXiv stamp,
// Catalog XMP metadata, or filename), excluding bare body/reference citations.
func (r IdentifyResult) ConfidentArXiv() (id, version string) {
	for _, c := range r.ArXivIDs {
		if c.InReferences {
			continue
		}
		switch c.Origin {
		case OriginGROBID, OriginArXivStamp, OriginXMP, OriginFilename:
			return c.Value, c.Version
		}
	}
	return "", ""
}

// BestTitle returns the best title clue, preferring GROBID header, then sane
// embedded Catalog XMP / PDF Info title when consistent with page 1, else the
// guessed page-1 title.
func (r IdentifyResult) BestTitle() string {
	if r.GROBIDHeader != nil && strings.TrimSpace(r.GROBIDHeader.Title) != "" {
		return pdftext.NormalizeTitleText(r.GROBIDHeader.Title)
	}
	guessed := strings.TrimSpace(r.GuessedTitle)
	if r.Metadata.XMP != nil {
		if xmpTitle := sanitizeMetadataTitle(r.Metadata.XMP.Title, r.Filename); xmpTitle != "" {
			if guessed == "" || TitleSimilarity(xmpTitle, guessed) >= 0.70 {
				return xmpTitle
			}
			if _, ok := TitleMatchesFirstPage(xmpTitle, "", r.FirstPageText, 0.78); ok {
				return xmpTitle
			}
		}
	}
	infoTitle := strings.TrimSpace(r.MetadataTitle)
	if infoTitle != "" {
		if guessed == "" {
			return infoTitle
		}
		// Keep page-1 title when Info.Title only differs by trivial case (e.g. "with" vs "With")
		// since page-1 typesetting preserves author preposition/acronym casing.
		if !strings.EqualFold(infoTitle, guessed) {
			if TitleSimilarity(infoTitle, guessed) >= 0.70 {
				return infoTitle
			}
			if _, ok := TitleMatchesFirstPage(infoTitle, "", r.FirstPageText, 0.78); ok {
				return infoTitle
			}
		}
	}
	if guessed != "" {
		return guessed
	}
	return infoTitle
}

// BestCreators returns locally extracted creators (GROBID header > page-1 authors > PDF Info /Author).
func (r IdentifyResult) BestCreators() []model.Creator {
	if r.GROBIDHeader != nil && len(r.GROBIDHeader.Authors) > 0 {
		out := make([]model.Creator, 0, len(r.GROBIDHeader.Authors))
		for _, a := range r.GROBIDHeader.Authors {
			if isValidLocalAuthorName(a) {
				out = append(out, provider.SplitAuthorName(a, ""))
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if len(r.GuessedAuthors) == 0 {
		return nil
	}
	out := make([]model.Creator, len(r.GuessedAuthors))
	copy(out, r.GuessedAuthors)
	return out
}

// BestYear returns a locally extracted publication year if reliably present.
func (r IdentifyResult) BestYear() int {
	maxYear := time.Now().Year() + 1
	if r.GROBIDHeader != nil && r.GROBIDHeader.Year >= 1950 && r.GROBIDHeader.Year <= maxYear {
		return r.GROBIDHeader.Year
	}
	if r.GuessedYear >= 1950 && r.GuessedYear <= maxYear {
		return r.GuessedYear
	}
	return 0
}

// Identify extracts identifier and title clues from pdfPath using ext and internal/ident.
func Identify(ctx context.Context, ext pdftext.Extractor, pdfPath string, opts IdentifyOptions) (IdentifyResult, error) {
	if ext == nil {
		return IdentifyResult{}, errors.New("scrape: nil pdftext.Extractor")
	}
	if strings.TrimSpace(pdfPath) == "" {
		return IdentifyResult{}, errors.New("scrape: empty pdf path")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var (
		pages     []pdftext.Page
		pageCount int
		docMeta   pdftext.DocumentMetadata
	)
	if inspector, ok := ext.(pdftext.Inspector); ok {
		inspected, err := inspector.Inspect(ctx, pdfPath, 1)
		if err != nil {
			return IdentifyResult{}, fmt.Errorf("scrape identify inspect page 1: %w", err)
		}
		pages = inspected.Pages
		pageCount = inspected.PageCount
		if pageCount == 0 && len(pages) > 0 {
			pageCount = len(pages)
		}
		docMeta = inspected.Metadata
	} else {
		var err error
		pages, err = ext.ExtractPages(ctx, pdfPath, 1)
		if err != nil {
			return IdentifyResult{}, fmt.Errorf("scrape identify extract page 1: %w", err)
		}
		pageCount, err = ext.PageCount(ctx, pdfPath)
		if err != nil {
			// Non-fatal if page 1 succeeded; record 0.
			pageCount = len(pages)
		}

		if metaExt, ok := ext.(pdftext.MetadataExtractor); ok {
			if m, err := metaExt.ExtractMetadata(ctx, pdfPath); err == nil {
				docMeta = m
			}
		}
	}

	var p1 pdftext.Page
	if len(pages) > 0 {
		p1 = pages[0]
	}
	effectiveName := strings.TrimSpace(opts.Filename)
	if effectiveName == "" {
		effectiveName = filepath.Base(pdfPath)
	}
	res := IdentifyFromPage(effectiveName, p1, docMeta, pageCount)
	res.PDFPath = pdfPath

	if opts.HeaderParser != nil {
		if hdr, err := opts.HeaderParser.ParseHeader(ctx, pdfPath); err == nil && hdr != nil {
			res.GROBIDHeader = hdr
			if doi, ok := ident.NormalizeDOI(hdr.DOI); ok {
				res.DOIs = prependUniqueCandidate(res.DOIs, IdentifierCandidate{
					Value:  doi,
					Origin: OriginGROBID,
				})
			}
			if aid, ver, ok := ident.NormalizeArXiv(hdr.ArXivID); ok {
				res.ArXivIDs = prependUniqueCandidate(res.ArXivIDs, IdentifierCandidate{
					Value:   aid,
					Version: ver,
					Origin:  OriginGROBID,
				})
			}
		}
	}
	return res, nil
}

// IdentifyFromPage runs identifier and title extraction on an already-extracted
// page 1 and document metadata. Useful for offline replay evaluations without
// requiring the original PDF file on disk.
func IdentifyFromPage(filename string, page1 pdftext.Page, meta pdftext.DocumentMetadata, pageCount int) IdentifyResult {
	res := IdentifyResult{
		Filename:      filename,
		PageCount:     pageCount,
		HasTextLayer:  hasSubstantialText(page1.Text),
		FirstPage:     page1,
		FirstPageText: page1.Text,
		Metadata:      meta,
		GuessedTitle:  strings.TrimSpace(pdftext.GuessTitle(page1)),
		MetadataTitle: sanitizeMetadataTitle(meta.Title, filename),
	}

	var dois []IdentifierCandidate
	var arxivs []IdentifierCandidate

	// 0. High-confidence arXiv margin/header stamp lines on page 1 or in Info title.
	for _, l := range page1.Lines {
		if isArXivStampLine(l, page1) {
			for _, a := range ident.FindArXivIDs(l.Text) {
				arxivs = appendUniqueCandidate(arxivs, IdentifierCandidate{
					Value:   a.ID,
					Version: a.Version,
					Origin:  OriginArXivStamp,
				})
			}
		}
	}
	if arxivStampRe.MatchString(meta.Title) {
		for _, a := range ident.FindArXivIDs(meta.Title) {
			arxivs = appendUniqueCandidate(arxivs, IdentifierCandidate{
				Value:   a.ID,
				Version: a.Version,
				Origin:  OriginArXivStamp,
			})
		}
	}

	// 1. Embedded PDF Catalog XMP metadata.
	if meta.XMP != nil {
		xmpFields := make([]string, 0, 4+len(meta.XMP.Identifiers)+len(meta.XMP.Subjects))
		xmpFields = append(xmpFields, meta.XMP.DOI, meta.XMP.ArXivID, meta.XMP.Title, meta.XMP.Description)
		xmpFields = append(xmpFields, meta.XMP.Identifiers...)
		xmpFields = append(xmpFields, meta.XMP.Subjects...)
		for _, field := range xmpFields {
			if field == "" {
				continue
			}
			for _, m := range ident.FindDOIMatches(field) {
				dois = appendUniqueCandidate(dois, IdentifierCandidate{
					Value:  m.DOI,
					Origin: OriginXMP,
				})
			}
			for _, a := range ident.FindArXivIDs(field) {
				arxivs = appendUniqueCandidate(arxivs, IdentifierCandidate{
					Value:   a.ID,
					Version: a.Version,
					Origin:  OriginXMP,
				})
			}
		}
	}

	// 2. PDF document info metadata (Subject, Keywords, Title, Creator).
	metaFields := []string{meta.Subject, meta.Keywords, meta.Title, meta.Creator}
	for _, field := range metaFields {
		if field == "" {
			continue
		}
		for _, m := range ident.FindDOIMatches(field) {
			dois = appendUniqueCandidate(dois, IdentifierCandidate{
				Value:  m.DOI,
				Origin: OriginPDFMetadata,
			})
		}
		for _, a := range ident.FindArXivIDs(field) {
			arxivs = appendUniqueCandidate(arxivs, IdentifierCandidate{
				Value:   a.ID,
				Version: a.Version,
				Origin:  OriginPDFMetadata,
			})
		}
	}

	// 3. Filename arXiv ID (e.g. "2401.12345v2.pdf", "arXiv_2010.11929.pdf", "hep-th_9901001.pdf").
	if filename != "" {
		for _, a := range ident.FindArXivIDs(filename) {
			arxivs = appendUniqueCandidate(arxivs, IdentifierCandidate{
				Value:   a.ID,
				Version: a.Version,
				Origin:  OriginFilename,
			})
		}
		if strings.Contains(filename, "_") {
			slashName := strings.Replace(filename, "_", "/", 1)
			for _, a := range ident.FindArXivIDs(slashName) {
				arxivs = appendUniqueCandidate(arxivs, IdentifierCandidate{
					Value:   a.ID,
					Version: a.Version,
					Origin:  OriginFilename,
				})
			}
			spaceName := strings.ReplaceAll(filename, "_", " ")
			for _, a := range ident.FindArXivIDs(spaceName) {
				arxivs = appendUniqueCandidate(arxivs, IdentifierCandidate{
					Value:   a.ID,
					Version: a.Version,
					Origin:  OriginFilename,
				})
			}
		}
	}

	// 4. Page 1 text, distinguishing body/header from any References section on page 1.
	refOff := ident.ReferencesOffset(page1.Text)
	for _, m := range ident.FindDOIMatches(page1.Text) {
		inRefs := refOff >= 0 && m.Start >= refOff
		origin := OriginPage1Body
		if inRefs {
			origin = OriginPage1Refs
		}
		dois = appendUniqueCandidate(dois, IdentifierCandidate{
			Value:        m.DOI,
			Origin:       origin,
			InReferences: inRefs,
		})
	}
	for _, a := range ident.FindArXivIDs(page1.Text) {
		inRefs := refOff >= 0 && a.Start >= refOff
		origin := OriginPage1Body
		if inRefs {
			origin = OriginPage1Refs
		}
		arxivs = appendUniqueCandidate(arxivs, IdentifierCandidate{
			Value:        a.ID,
			Version:      a.Version,
			Origin:       origin,
			InReferences: inRefs,
		})
	}

	// Derive arXiv ID from official arXiv DOI prefix 10.48550/arxiv.<id> if found.
	for _, d := range dois {
		if strings.HasPrefix(d.Value, "10.48550/arxiv.") {
			rawID := strings.TrimPrefix(d.Value, "10.48550/arxiv.")
			if aid, ver, ok := ident.NormalizeArXiv(rawID); ok {
				arxivs = appendUniqueCandidate(arxivs, IdentifierCandidate{
					Value:        aid,
					Version:      ver,
					Origin:       d.Origin,
					InReferences: d.InReferences,
				})
			}
		}
	}

	res.DOIs = dois
	res.ArXivIDs = arxivs
	res.GuessedAuthors = extractLocalAuthors(page1, res.GuessedTitle, meta)
	res.GuessedYear = extractLocalYear(page1, meta, res.PrimaryArXiv())
	return res
}

func isArXivStampLine(l pdftext.Line, page pdftext.Page) bool {
	text := strings.TrimSpace(l.Text)
	if text == "" {
		return false
	}
	if arxivStampRe.MatchString(text) {
		return true
	}
	if !arxivPrefixRe.MatchString(text) {
		return false
	}
	w := l.Rect.Right - l.Rect.Left
	h := l.Rect.Top - l.Rect.Bottom
	isVert := w > 0 && h > 0 && h > w*1.5 && len([]rune(text)) >= 4
	onMargin := page.Width > 0 && (l.Rect.Right < 60 || l.Rect.Left > page.Width-60)
	return isVert || onMargin
}

func appendUniqueCandidate(list []IdentifierCandidate, c IdentifierCandidate) []IdentifierCandidate {
	for _, existing := range list {
		if existing.Value == c.Value {
			return list
		}
	}
	return append(list, c)
}

func prependUniqueCandidate(list []IdentifierCandidate, c IdentifierCandidate) []IdentifierCandidate {
	out := make([]IdentifierCandidate, 0, len(list)+1)
	out = append(out, c)
	for _, existing := range list {
		if existing.Value != c.Value {
			out = append(out, existing)
		}
	}
	return out
}

func hasSubstantialText(s string) bool {
	alnum := 0
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			alnum++
			if alnum >= 16 {
				return true
			}
		}
	}
	return false
}

func sanitizeMetadataTitle(metaTitle, filename string) string {
	t := strings.TrimSpace(metaTitle)
	if t == "" {
		return ""
	}
	lower := strings.ToLower(t)
	// Reject boilerplate PDF producer titles, arXiv stamps, and pure identifiers.
	switch {
	case lower == "untitled",
		lower == "document",
		lower == "main",
		lower == "paper",
		lower == "manuscript",
		lower == "preprint",
		lower == "draft",
		strings.HasPrefix(lower, "microsoft word"),
		strings.HasPrefix(lower, "powerpoint"),
		strings.HasPrefix(lower, "adobe "),
		strings.HasPrefix(lower, "latex"),
		strings.HasSuffix(lower, ".pdf"),
		strings.HasSuffix(lower, ".dvi"),
		strings.HasSuffix(lower, ".tex"),
		strings.HasSuffix(lower, ".docx"),
		strings.HasSuffix(lower, ".ps"),
		strings.HasSuffix(lower, ".eps"):
		return ""
	}
	if arxivPrefixRe.MatchString(t) || doiOnlyPrefixRe.MatchString(t) {
		return ""
	}
	if _, _, ok := ident.NormalizeArXiv(t); ok {
		return ""
	}
	if _, ok := ident.NormalizeDOI(t); ok {
		return ""
	}
	if filename != "" && strings.EqualFold(t, strings.TrimSuffix(filename, filepath.Ext(filename))) {
		return ""
	}
	norm := pdftext.NormalizeTitleText(t)
	alnum := 0
	for _, r := range norm {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			alnum++
		}
	}
	if alnum < 4 {
		return ""
	}
	return norm
}

// ErrIdlePDFiumClosed is returned when operations are attempted on a permanently closed IdlePDFium.
var ErrIdlePDFiumClosed = errors.New("scrape: IdlePDFium is closed")

// IdlePDFium wraps pdftext.PDFiumExtractor with lazy initialization and
// automatic Close after a period of inactivity so idle memory stays within
// spec.md §13.1 (< 200 MB) while batch imports reuse the warmed WASM runtime.
type IdlePDFium struct {
	idleTimeout time.Duration
	opts        []pdftext.PDFiumOption

	mu             sync.Mutex
	ext            *pdftext.PDFiumExtractor
	initWait       chan struct{}
	inFlight       int
	closed         bool
	timer          *time.Timer
	gen            uint64
	onIdleReleased func()
}

var (
	_ pdftext.LayoutExtractor = (*IdlePDFium)(nil)
	_ pdftext.PageRenderer    = (*IdlePDFium)(nil)
)

// NewIdlePDFium creates a lazy PDFium extractor that closes its WASM worker
// pool after idleTimeout of inactivity (default 10s if idleTimeout <= 0).
func NewIdlePDFium(idleTimeout time.Duration) *IdlePDFium {
	return NewIdlePDFiumWithOptions(idleTimeout)
}

// NewIdlePDFiumWithOptions creates a lazy PDFium extractor configured with
// custom pdftext pool options (such as worker count).
func NewIdlePDFiumWithOptions(idleTimeout time.Duration, opts ...pdftext.PDFiumOption) *IdlePDFium {
	if idleTimeout <= 0 {
		idleTimeout = 10 * time.Second
	}
	cp := append([]pdftext.PDFiumOption(nil), opts...)
	return &IdlePDFium{idleTimeout: idleTimeout, opts: cp}
}

func (m *IdlePDFium) acquire(ctx context.Context) (*pdftext.PDFiumExtractor, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, ErrIdlePDFiumClosed
		}
		if m.ext != nil {
			m.inFlight++
			m.gen++
			if m.timer != nil {
				m.timer.Stop()
				m.timer = nil
			}
			ext := m.ext
			m.mu.Unlock()
			return ext, nil
		}
		if m.initWait != nil {
			ch := m.initWait
			m.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		ch := make(chan struct{})
		m.initWait = ch
		m.mu.Unlock()

		ext, err := pdftext.NewPDFiumExtractorWithOptions(ctx, m.opts...)

		m.mu.Lock()
		m.initWait = nil
		close(ch)
		if err != nil {
			m.mu.Unlock()
			return nil, err
		}
		if m.closed {
			m.mu.Unlock()
			_ = ext.Close()
			return nil, fmt.Errorf("%w during initialization", ErrIdlePDFiumClosed)
		}
		m.ext = ext
		m.inFlight++
		m.gen++
		m.mu.Unlock()
		return ext, nil
	}
}

func (m *IdlePDFium) release() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inFlight > 0 {
		m.inFlight--
	}
	if m.inFlight == 0 && m.ext != nil && !m.closed {
		m.gen++
		expectedGen := m.gen
		if m.timer != nil {
			m.timer.Stop()
		}
		m.timer = time.AfterFunc(m.idleTimeout, func() {
			m.closeIfIdle(expectedGen)
		})
	}
}

func (m *IdlePDFium) closeIfIdle(expectedGen uint64) {
	m.mu.Lock()
	if m.closed || m.inFlight > 0 || m.gen != expectedGen || m.ext == nil {
		m.mu.Unlock()
		return
	}
	ext := m.ext
	m.ext = nil
	m.timer = nil
	m.gen++
	cb := m.onIdleReleased
	m.mu.Unlock()

	_ = ext.Close()
	ext = nil
	// Reclaim Go heap and tell the OS kernel to unmap freed wazero JIT/linear
	// memory pages immediately rather than keeping ~300+ MB pinned in RSS.
	runtime.GC()
	debug.FreeOSMemory()
	if cb != nil {
		cb()
	}
}

// Active reports whether the underlying PDFium WASM runtime is currently open.
func (m *IdlePDFium) Active() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ext != nil
}

// ExtractPages implements pdftext.Extractor.
func (m *IdlePDFium) ExtractPages(ctx context.Context, path string, maxPages int) ([]pdftext.Page, error) {
	ext, err := m.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer m.release()
	return ext.ExtractPages(ctx, path, maxPages)
}

// PageCount implements pdftext.Extractor.
func (m *IdlePDFium) PageCount(ctx context.Context, path string) (int, error) {
	ext, err := m.acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer m.release()
	return ext.PageCount(ctx, path)
}

// Inspect implements pdftext.Inspector.
func (m *IdlePDFium) Inspect(ctx context.Context, path string, maxPages int) (pdftext.InspectResult, error) {
	ext, err := m.acquire(ctx)
	if err != nil {
		return pdftext.InspectResult{}, err
	}
	defer m.release()
	return ext.Inspect(ctx, path, maxPages)
}

// ExtractMetadata implements pdftext.MetadataExtractor.
func (m *IdlePDFium) ExtractMetadata(ctx context.Context, path string) (pdftext.DocumentMetadata, error) {
	ext, err := m.acquire(ctx)
	if err != nil {
		return pdftext.DocumentMetadata{}, err
	}
	defer m.release()
	return ext.ExtractMetadata(ctx, path)
}

// ExtractLayout implements pdftext.LayoutExtractor.
func (m *IdlePDFium) ExtractLayout(ctx context.Context, path string, maxPages int) (pdftext.LayoutResult, error) {
	ext, err := m.acquire(ctx)
	if err != nil {
		return pdftext.LayoutResult{}, err
	}
	defer m.release()
	return ext.ExtractLayout(ctx, path, maxPages)
}

// RenderPagePNG implements pdftext.PageRenderer.
func (m *IdlePDFium) RenderPagePNG(ctx context.Context, path string, opts pdftext.RenderOptions) (pdftext.RenderResult, error) {
	ext, err := m.acquire(ctx)
	if err != nil {
		return pdftext.RenderResult{}, err
	}
	defer m.release()
	return ext.RenderPagePNG(ctx, path, opts)
}

// Close stops the idle timer and releases any active PDFium WASM pool.
func (m *IdlePDFium) Close() error {
	m.mu.Lock()
	m.closed = true
	m.gen++
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	ext := m.ext
	m.ext = nil
	m.mu.Unlock()

	if ext != nil {
		return ext.Close()
	}
	return nil
}

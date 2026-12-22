package cite

import (
	"embed"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/signalridge/citeproc-go"
	"github.com/signalridge/citeproc-go/csl"
	"github.com/signalridge/citeproc-go/locales"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

//go:embed styles/*.csl
var cslStylesFS embed.FS

// Canonical bundled CSL style identifiers.
const (
	StyleAPA               = "apa"
	StyleGBT7714           = "gb-t-7714-2015"
	StyleIEEE              = "ieee"
	StyleChicagoAuthorDate = "chicago-author-date"
)

// Supported CSL formatting modes.
const (
	CSLModeBibliography = "bibliography"
	CSLModeCitation     = "citation"
)

// CSLStyleInfo describes a bundled or user-added CSL 1.0.2 style.
type CSLStyleInfo struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	ShortTitle    string `json:"shortTitle,omitempty"`
	Category      string `json:"category"`
	DefaultLocale string `json:"defaultLocale"`
	License       string `json:"license"`
}

// CSLEngine is the small swappable interface between armari and a CSL
// formatting backend (backed by github.com/signalridge/citeproc-go).
type CSLEngine interface {
	Format(style, locale string, items []Entry, opts CSLFormatOptions) (CSLFormatResult, error)
}

type citeprocEngine struct{}

// DefaultCSLEngine returns the default pure-Go CSL 1.0.2 formatting engine
// backed by github.com/signalridge/citeproc-go.
func DefaultCSLEngine() CSLEngine {
	return citeprocEngine{}
}

// CSLLocator carries optional per-item in-text citation locator and affix metadata.
type CSLLocator struct {
	Locator        string
	Label          string
	Prefix         string
	Suffix         string
	SuppressAuthor bool
	AuthorOnly     bool
}

// CSLFormatOptions configures FormatCSL.
type CSLFormatOptions struct {
	Style    string
	Locale   string
	Mode     string
	Locators map[string]CSLLocator // optional per-item locator metadata keyed by Entry.ID or CitationKey
}

// CSLFormattedItem holds a single formatted entry in plain text and HTML.
type CSLFormattedItem struct {
	PaperID     string `json:"paperId"`
	CitationKey string `json:"citationKey,omitempty"`
	Text        string `json:"text"`
	HTML        string `json:"html"`
}

// CSLFormatResult holds the combined and per-item formatted citation output.
type CSLFormatResult struct {
	Style  string             `json:"style"`
	Locale string             `json:"locale"`
	Mode   string             `json:"mode"`
	Text   string             `json:"text"`
	HTML   string             `json:"html"`
	Items  []CSLFormattedItem `json:"items"`
}

type bundledStyleEntry struct {
	id       string
	filename string
	aliases  []string
}

var bundledStyleCatalog = []bundledStyleEntry{
	{
		id:       StyleAPA,
		filename: "styles/apa.csl",
		aliases:  []string{"apa", "apa-7", "apa-7th", "apa7"},
	},
	{
		id:       StyleGBT7714,
		filename: "styles/china-national-standard-gb-t-7714-2015-numeric.csl",
		aliases: []string{
			"gb-t-7714-2015",
			"gb-t-7714-2015-numeric",
			"china-national-standard-gb-t-7714-2015-numeric",
			"gbt7714",
			"gb7714",
		},
	},
	{
		id:       StyleIEEE,
		filename: "styles/ieee.csl",
		aliases:  []string{"ieee"},
	},
	{
		id:       StyleChicagoAuthorDate,
		filename: "styles/chicago-author-date.csl",
		aliases:  []string{"chicago-author-date", "chicago"},
	},
}

var (
	styleCacheOnce sync.Once
	styleCacheErr  error
	cachedStyles   map[string]*citeproc.Style
	cachedStyleLst []CSLStyleInfo

	localeTagsOnce sync.Once
	localeTagsErr  error
	bundledTags    []string
	bundledTagMap  map[string]string

	collatorPools sync.Map // map[string]*sync.Pool of *collate.Collator
)

func resolveCollatorTag(locale string) language.Tag {
	trimmed := strings.TrimSpace(locale)
	if trimmed == "" {
		return language.Und
	}
	tag, err := language.Parse(trimmed)
	if err != nil {
		return language.Und
	}
	base, _ := tag.Base()
	if base.String() == "zh" || base.String() == "cmn" {
		// CLDR "zh" default is pinyin. Stroke order has no config/spec setting yet.
		return language.Chinese
	}
	return tag
}

func cslCollator(locale, a, b string) int {
	tag := resolveCollatorTag(locale)
	key := tag.String()
	poolAny, ok := collatorPools.Load(key)
	if !ok {
		newPool := &sync.Pool{
			New: func() any {
				return collate.New(tag)
			},
		}
		poolAny, _ = collatorPools.LoadOrStore(key, newPool)
	}
	pool := poolAny.(*sync.Pool)
	col := pool.Get().(*collate.Collator)
	cmp := col.CompareString(a, b)
	pool.Put(col)
	return cmp
}

func initStyleCache() error {
	styleCacheOnce.Do(func() {
		cachedStyles = make(map[string]*citeproc.Style, len(bundledStyleCatalog))
		cachedStyleLst = make([]CSLStyleInfo, 0, len(bundledStyleCatalog))
		for _, st := range bundledStyleCatalog {
			parsed, err := citeproc.LoadStyle(cslStylesFS, st.filename)
			if err != nil {
				styleCacheErr = fmt.Errorf("load bundled CSL style %s: %w", st.id, err)
				return
			}
			cachedStyles[st.id] = parsed
			cachedStyleLst = append(cachedStyleLst, cslStyleInfo(st.id, parsed, "CC-BY-SA-3.0"))
		}
	})
	return styleCacheErr
}

func cslStyleInfo(id string, st *citeproc.Style, license string) CSLStyleInfo {
	info := CSLStyleInfo{
		ID:            id,
		Title:         st.Info.Title,
		ShortTitle:    st.Info.ShortTitle,
		Category:      st.Info.CitationFormat,
		DefaultLocale: st.DefaultLocale,
		License:       license,
	}
	if info.DefaultLocale == "" {
		info.DefaultLocale = "en-US"
	}
	if info.Category == "" {
		info.Category = "author-date"
	}
	return info
}

func initLocaleTags() error {
	localeTagsOnce.Do(func() {
		tags, err := locales.List()
		if err != nil {
			localeTagsErr = fmt.Errorf("list citeproc-go locales: %w", err)
			return
		}
		bundledTags = make([]string, len(tags))
		copy(bundledTags, tags)
		sort.Strings(bundledTags)
		bundledTagMap = make(map[string]string, len(bundledTags))
		for _, tag := range bundledTags {
			bundledTagMap[strings.ToLower(tag)] = tag
		}
	})
	return localeTagsErr
}

// NormalizeCSLStyleID resolves aliases to a canonical bundled style ID.
// Returns "" when raw does not match any bundled style.
func NormalizeCSLStyleID(raw string) string {
	key := strings.ToLower(strings.TrimSpace(raw))
	if key == "" {
		return StyleAPA
	}
	for _, st := range bundledStyleCatalog {
		if st.id == key {
			return st.id
		}
		for _, alias := range st.aliases {
			if alias == key {
				return st.id
			}
		}
	}
	return ""
}

// NormalizeCSLLocale maps UI and BCP 47 locale tags to a supported CSL locale tag.
// Returns ("", true) when raw is empty (meaning use the style's default locale).
func NormalizeCSLLocale(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", true
	}
	if err := initLocaleTags(); err != nil {
		return "", false
	}
	norm := strings.ToLower(strings.ReplaceAll(trimmed, "_", "-"))
	if canonical, ok := bundledTagMap[norm]; ok {
		return canonical, true
	}
	switch norm {
	case "en":
		return "en-US", true
	case "zh", "zh-hans", "zh-hans-cn", "zh-sg":
		return "zh-CN", true
	case "zh-hant", "zh-hant-tw", "zh-hk":
		return "zh-TW", true
	case "de":
		return "de-DE", true
	case "ar-sa", "ar-eg":
		return "ar", true
	case "fr":
		return "fr-FR", true
	case "ja":
		return "ja-JP", true
	case "ko":
		return "ko-KR", true
	case "es":
		return "es-ES", true
	case "pt":
		return "pt-PT", true
	case "ru":
		return "ru-RU", true
	default:
		return "", false
	}
}

// ListBundledCSLStyles returns metadata for all bundled official CSL styles.
func ListBundledCSLStyles() []CSLStyleInfo {
	if err := initStyleCache(); err != nil {
		return nil
	}
	out := make([]CSLStyleInfo, len(cachedStyleLst))
	copy(out, cachedStyleLst)
	return out
}

// ListBundledCSLLocales returns BCP 47 tags for all official CSL locales
// embedded in citeproc-go.
func ListBundledCSLLocales() []string {
	if err := initLocaleTags(); err != nil {
		return nil
	}
	out := make([]string, len(bundledTags))
	copy(out, bundledTags)
	return out
}

// Format implements CSLEngine using github.com/signalridge/citeproc-go.
func (citeprocEngine) Format(style, locale string, items []Entry, opts CSLFormatOptions) (CSLFormatResult, error) {
	if style == "" {
		style = opts.Style
	}
	if locale == "" {
		locale = opts.Locale
	}
	if err := initStyleCache(); err != nil {
		return CSLFormatResult{}, err
	}
	normID := NormalizeCSLStyleID(style)
	if normID == "" {
		return CSLFormatResult{}, fmt.Errorf("unsupported CSL style %q", style)
	}
	parsedStyle, ok := cachedStyles[normID]
	if !ok {
		return CSLFormatResult{}, fmt.Errorf("bundled CSL style %q not loaded", normID)
	}
	return formatWithCiteproc(parsedStyle, normID, locale, items, opts)
}

// FormatCSL formats entries using DefaultCSLEngine().
func FormatCSL(entries []Entry, opts CSLFormatOptions) (CSLFormatResult, error) {
	return DefaultCSLEngine().Format(opts.Style, opts.Locale, entries, opts)
}

// formatCSLWithXML formats entries using an arbitrary CSL 1.0.2 style XML (internal/test helper).
func formatCSLWithXML(entries []Entry, styleXML []byte, opts CSLFormatOptions) (CSLFormatResult, error) {
	parsedStyle, err := citeproc.ParseStyle(styleXML)
	if err != nil {
		return CSLFormatResult{}, fmt.Errorf("parse CSL style XML: %w", err)
	}
	styleID := strings.TrimSpace(opts.Style)
	if styleID == "" {
		styleID = parsedStyle.Info.ID
	}
	return formatWithCiteproc(parsedStyle, styleID, opts.Locale, entries, opts)
}

func formatWithCiteproc(style *citeproc.Style, styleID, locale string, items []Entry, opts CSLFormatOptions) (CSLFormatResult, error) {
	localeTag, ok := NormalizeCSLLocale(locale)
	if !ok {
		return CSLFormatResult{}, fmt.Errorf("unsupported CSL locale %q", locale)
	}
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = CSLModeBibliography
	}
	if mode != CSLModeBibliography && mode != CSLModeCitation {
		return CSLFormatResult{}, fmt.Errorf("unsupported CSL mode %q (expected bibliography or citation)", opts.Mode)
	}

	effLocale := localeTag
	if effLocale == "" {
		effLocale = style.DefaultLocale
		if effLocale == "" {
			effLocale = "en-US"
		}
	}
	if len(items) == 0 {
		return CSLFormatResult{
			Style:  styleID,
			Locale: effLocale,
			Mode:   mode,
			Items:  []CSLFormattedItem{},
		}, nil
	}

	cslJSON, keys, keyToPaperID, keyToCiteKey, err := entriesToCSLJSONWithMap(items)
	if err != nil {
		return CSLFormatResult{}, err
	}
	parsedItems, err := citeproc.ParseItems(cslJSON)
	if err != nil {
		return CSLFormatResult{}, fmt.Errorf("parse CSL-JSON items: %w", err)
	}
	allLocales, err := locales.All()
	if err != nil {
		return CSLFormatResult{}, fmt.Errorf("load CSL locales: %w", err)
	}

	procOpts := []citeproc.Option{
		citeproc.WithLocales(allLocales...),
		citeproc.WithCollator(cslCollator),
		// Preserve full CJK author names in in-text citations (Chinese academic convention).
		citeproc.WithCJKFullShortName(true),
	}
	if localeTag != "" {
		procOpts = append(procOpts, citeproc.WithDefaultLocale(localeTag))
	}
	proc := citeproc.NewProcessor(style, procOpts...)
	proc.AddItems(parsedItems...)
	effLocale = proc.EffectiveLocale()

	if mode == CSLModeCitation {
		citeItems := make([]citeproc.CiteItem, 0, len(items))
		for i, e := range items {
			ci := citeproc.CiteItem{ID: keys[i]}
			if loc, found := lookupCSLLocator(opts.Locators, e.ID, keys[i]); found {
				ci.Locator = loc.Locator
				ci.LocatorType = csl.NormalizeLocator(loc.Label)
				ci.Prefix = loc.Prefix
				ci.Suffix = loc.Suffix
				ci.SuppressAuthor = loc.SuppressAuthor
				ci.AuthorOnly = loc.AuthorOnly
			}
			citeItems = append(citeItems, ci)
		}
		out, err := proc.CiteCluster(citeproc.Cluster{Items: citeItems})
		if err != nil {
			return CSLFormatResult{}, fmt.Errorf("format citations: %w", err)
		}
		formattedItems := make([]CSLFormattedItem, 0, len(out.Items))
		for _, it := range out.Items {
			formattedItems = append(formattedItems, newCSLFormattedItem(
				it.ID,
				it.Rendered.Plain(),
				it.Rendered.HTML(),
				keyToPaperID,
				keyToCiteKey,
			))
		}
		return CSLFormatResult{
			Style:  styleID,
			Locale: effLocale,
			Mode:   mode,
			Text:   out.Rendered.Plain(),
			HTML:   out.Rendered.HTML(),
			Items:  formattedItems,
		}, nil
	}

	bib, err := proc.Bibliography()
	if err != nil {
		return CSLFormatResult{}, fmt.Errorf("format bibliography: %w", err)
	}
	formattedItems := make([]CSLFormattedItem, 0, len(bib.Entries))
	for _, be := range bib.Entries {
		single := citeproc.Bibliography{
			Entries:          []citeproc.BibliographyEntry{be},
			SecondFieldAlign: bib.SecondFieldAlign,
			HangingIndent:    bib.HangingIndent,
			LineSpacing:      bib.LineSpacing,
			EntrySpacing:     bib.EntrySpacing,
		}
		formattedItems = append(formattedItems, newCSLFormattedItem(
			be.ID,
			single.Plain(),
			extractSingleBibEntryHTML(single.HTML()),
			keyToPaperID,
			keyToCiteKey,
		))
	}
	return CSLFormatResult{
		Style:  styleID,
		Locale: effLocale,
		Mode:   mode,
		Text:   bib.Plain(),
		HTML:   bib.HTML(),
		Items:  formattedItems,
	}, nil
}

func lookupCSLLocator(locators map[string]CSLLocator, paperID, citeKey string) (CSLLocator, bool) {
	if len(locators) == 0 {
		return CSLLocator{}, false
	}
	if loc, ok := locators[paperID]; ok {
		return loc, true
	}
	if loc, ok := locators[citeKey]; ok {
		return loc, true
	}
	return CSLLocator{}, false
}

func newCSLFormattedItem(id, text, html string, keyToPaperID, keyToCiteKey map[string]string) CSLFormattedItem {
	ck := keyToCiteKey[id]
	if ck == "" {
		ck = strings.TrimSpace(id)
	}
	return CSLFormattedItem{
		PaperID:     keyToPaperID[id],
		CitationKey: ck,
		Text:        text,
		HTML:        html,
	}
}

func extractSingleBibEntryHTML(bibHTML string) string {
	const prefix = "<div class=\"csl-bib-body\">\n  <div class=\"csl-entry\">"
	const suffix = "\n</div>"
	s := strings.TrimPrefix(bibHTML, prefix)
	s = strings.TrimSuffix(s, suffix)
	s = strings.TrimSuffix(s, "</div>")
	return strings.TrimSpace(s)
}

func entriesToCSLJSONWithMap(entries []Entry) ([]byte, []string, map[string]string, map[string]string, error) {
	keys := resolveExportKeys(entries)
	keyToPaperID := make(map[string]string, len(entries))
	keyToCiteKey := make(map[string]string, len(entries))
	for i, e := range entries {
		keyToPaperID[keys[i]] = e.ID
		keyToCiteKey[keys[i]] = keys[i]
	}
	cslJSON, err := ExportCSLJSON(entries)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("export entries to CSL-JSON: %w", err)
	}
	return cslJSON, keys, keyToPaperID, keyToCiteKey, nil
}

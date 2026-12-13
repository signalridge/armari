package sites

import (
	"context"
	"encoding/json"
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	stdhtml "golang.org/x/net/html"

	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
)

type siteParseCtx struct {
	URL          string
	ParsedURL    *url.URL
	Doc          *stdhtml.Node
	RawHTML      string
	Spec         SiteSpec
	Result       *Patch
	PDFCandidate *string
	IsExplicitOA *bool
	OACriterion  *string
	Warnings     *[]string
	ExportLinks  []exportLink
}

type siteDoRequestFunc func(ctx context.Context, method, targetURL string, headers map[string]string, body string) ([]byte, string, int, error)

type siteFetchCtx struct {
	Ctx          context.Context
	Opts         SiteFetchOptions
	Spec         SiteSpec
	PageURL      string
	ParsedURL    *url.URL
	Doc          *stdhtml.Node
	RawHTML      string
	BasePatch    Patch
	BasePDF      string
	IsExplicitOA bool
	OACriterion  string
	ExportLinks  []exportLink
	DoRequest    siteDoRequestFunc
}

type siteTranslator interface {
	EnhanceHTML(ctx *siteParseCtx)
	FetchExport(ctx *siteFetchCtx) (patch Patch, pdfCandidate string, explicitOA bool, oaCriterion string, ok bool, err error)
}

var siteTranslatorRegistry = map[string]siteTranslator{
	"ieee":            ieeeTranslator{},
	"acm":             acmTranslator{},
	"sciencedirect":   scienceDirectTranslator{},
	"springer":        springerTranslator{},
	"nature":          natureTranslator{},
	"wiley":           wileyTranslator{},
	"tandf":           tandfTranslator{},
	"jstor":           jstorTranslator{},
	"acl":             aclTranslator{},
	"arxiv":           arxivSiteTranslator{},
	"pubmed":          pubmedTranslator{},
	"openreview":      openReviewTranslator{},
	"semanticscholar": semanticScholarTranslator{},
	"oxford":          oxfordTranslator{},
	"iop":             iopTranslator{},
	"mdpi":            mdpiTranslator{},
	"frontiers":       frontiersTranslator{},
	"plos":            plosTranslator{},
	"cnki":            cnkiTranslator{},
	"wanfang":         wanfangTranslator{},
}

func getSiteTranslator(adapterID string) siteTranslator {
	return siteTranslatorRegistry[strings.ToLower(strings.TrimSpace(adapterID))]
}

func setPatchExtraString(p *Patch, key, val string) {
	v := strings.TrimSpace(val)
	if p == nil || v == "" {
		return
	}
	if p.Extra == nil {
		p.Extra = make(map[string]any)
	}
	p.Extra[key] = v
}

func getPatchExtraString(p *Patch, key string) string {
	if p == nil || p.Extra == nil {
		return ""
	}
	s, _ := p.Extra[key].(string)
	return s
}

func appendPatchKeyword(p *Patch, kw string) {
	w := strings.TrimSpace(kw)
	if p == nil || w == "" {
		return
	}
	if p.Extra == nil {
		p.Extra = make(map[string]any)
	}
	existing, _ := p.Extra["keywords"].([]string)
	for _, e := range existing {
		if e == w {
			return
		}
	}
	p.Extra["keywords"] = append(existing, w)
}

func setPatchExtraKeywords(p *Patch, kws []string) {
	if p == nil || len(kws) == 0 {
		return
	}
	if p.Extra == nil {
		p.Extra = make(map[string]any)
	}
	p.Extra["keywords"] = append([]string(nil), kws...)
}

func getPatchExtraKeywords(p *Patch) []string {
	if p == nil || p.Extra == nil {
		return nil
	}
	kws, _ := p.Extra["keywords"].([]string)
	return kws
}

func normalizeSiteDOI(raw string) string {
	if norm, ok := cleanZoteroDOI(raw); ok {
		return norm
	}
	if norm, ok := ident.NormalizeDOI(raw); ok {
		return norm
	}
	return ""
}

func containsHanScript(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func extractBalancedAfterMarker(txt, marker string) (string, bool) {
	idx := strings.Index(txt, marker)
	if idx < 0 {
		return "", false
	}
	obj := extractBalancedJSONObject(txt[idx+len(marker):])
	if obj == "" {
		return "", false
	}
	return obj, true
}

// mergeSitePatches overlays primary (typically BibTeX/RIS export) onto base (HTML metadata),
// keeping non-empty base fields where primary lacks detail (e.g. Abstract, URL, Keywords).
func mergeSitePatches(base, primary Patch) Patch {
	out := base
	if primary.Source != "" {
		out.Source = primary.Source
	}
	if primary.URL != "" {
		out.URL = primary.URL
	}
	if primary.Title != "" {
		out.Title = primary.Title
	}
	if len(primary.Creators) > 0 {
		out.Creators = primary.Creators
	}
	if primary.Year != nil {
		out.Year = primary.Year
	}
	if primary.Date != "" {
		out.Date = primary.Date
	}
	if primary.Type != "" && primary.Type != "other" {
		out.Type = primary.Type
	} else if out.Type == "" && primary.Type != "" {
		out.Type = primary.Type
	}
	if primary.Venue != "" {
		out.Venue = primary.Venue
	}
	if primary.VenueShort != "" {
		out.VenueShort = primary.VenueShort
	}
	if primary.Volume != "" {
		out.Volume = primary.Volume
	}
	if primary.Issue != "" {
		out.Issue = primary.Issue
	}
	if primary.Pages != "" {
		out.Pages = primary.Pages
	}
	if primary.Publisher != "" {
		out.Publisher = primary.Publisher
	}
	if primary.DOI != "" {
		out.DOI = primary.DOI
	}
	if primary.ArXivID != "" {
		out.ArXivID = primary.ArXivID
	}
	if primary.PMID != "" {
		out.PMID = primary.PMID
	}
	if primary.Language != "" {
		out.Language = primary.Language
	}
	if primary.Abstract != "" {
		out.Abstract = primary.Abstract
	}
	if len(primary.Extra) > 0 {
		if out.Extra == nil {
			out.Extra = make(map[string]any, len(primary.Extra))
		}
		for k, v := range primary.Extra {
			if v != nil {
				out.Extra[k] = v
			}
		}
	}
	return out
}

func fetchAndParseBibTeX(ctx *siteFetchCtx, bibURL string, headers map[string]string, preclean func(string) string) (Patch, bool) {
	raw, _, status, err := ctx.DoRequest(ctx.Ctx, "GET", bibURL, headers, "")
	if err != nil || status < 200 || status >= 400 || len(raw) == 0 {
		return Patch{}, false
	}
	text := string(raw)
	if preclean != nil {
		text = preclean(text)
	}
	return parseBibTeXPayload(text, "site:"+ctx.Spec.ID)
}

func parseBibTeXPayload(text, source string) (Patch, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || strings.HasPrefix(trimmed, "<") {
		return Patch{}, false
	}
	res := cite.ParseBibTeXString(trimmed)
	if len(res.Entries) == 0 {
		return Patch{}, false
	}
	p := citeEntryToPatch(source, res.Entries[0])
	if p.Title == "" && p.DOI == "" && len(p.Creators) == 0 {
		return Patch{}, false
	}
	return p, true
}

func parseRISPayload(text, source string) (Patch, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || strings.HasPrefix(trimmed, "<") {
		return Patch{}, false
	}
	res := cite.ParseRISString(trimmed)
	if len(res.Entries) == 0 {
		return Patch{}, false
	}
	p := citeEntryToPatch(source, res.Entries[0])
	if p.Title == "" && p.DOI == "" && len(p.Creators) == 0 {
		return Patch{}, false
	}
	return p, true
}

func fetchGenericExportLinks(ctx *siteFetchCtx) (Patch, bool) {
	for _, link := range ctx.ExportLinks {
		switch link.Format {
		case "bibtex":
			if p, ok := fetchAndParseBibTeX(ctx, link.URL, map[string]string{"Accept": "application/x-bibtex, text/plain"}, nil); ok {
				return p, true
			}
		case "ris":
			raw, _, status, err := ctx.DoRequest(ctx.Ctx, "GET", link.URL, map[string]string{"Accept": "application/x-research-info-systems, text/plain"}, "")
			if err == nil && status >= 200 && status < 400 {
				if p, ok := parseRISPayload(string(raw), "site:"+ctx.Spec.ID); ok {
					return p, true
				}
			}
		}
	}
	return Patch{}, false
}

// --- 1. IEEE Xplore ---

type ieeeTranslator struct{}

func cleanIEEEVenue(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	if strings.Contains(v, ".") {
		if m := ieeePubInvertDot.FindStringSubmatch(v); len(m) == 3 {
			v = strings.TrimSpace(m[2]) + " " + strings.TrimSpace(m[1])
		}
	} else if m := ieeePubInvertCom.FindStringSubmatch(v); len(m) == 3 {
		v = strings.TrimSpace(m[2]) + " " + strings.TrimSpace(m[1])
	}
	return cleanText(ieeeCatNoRe.ReplaceAllString(v, ""))
}

var (
	ieeeArnumberRe   = regexp.MustCompile(`(?i)(?:/document/|[?&]arnumber=)(\d+)`)
	ieeeAndEntityRe  = regexp.MustCompile(`(&[^\s;]+)\s+and\b`)
	ieeeKeywordsEnd  = regexp.MustCompile(`(keywords=\{.+?);\}`)
	ieeeNullEntryRe  = regexp.MustCompile(`^@null\b`)
	ieeePubInvertDot = regexp.MustCompile(`^(.*)\.(.*(?:of|on|IEE|IEEE|IET|IRE))$`)
	ieeePubInvertCom = regexp.MustCompile(`^(.*),(.*(?:of|on|IEE|IEEE|IET|IRE))$`)
	ieeeCatNoRe      = regexp.MustCompile(`\(IEEE Cat\. No\.\s*[A-Z0-9]+\)`)
)

func (ieeeTranslator) EnhanceHTML(ctx *siteParseCtx) {
	for _, s := range domQueryAll(ctx.Doc, "script") {
		txt := domText(s)
		if !strings.Contains(txt, "xplGlobal.document.metadata") {
			continue
		}
		if rawObj, ok := extractBalancedAfterMarker(txt, "xplGlobal.document.metadata"); ok {
			var docMeta struct {
				Title       string `json:"title"`
				Abstract    string `json:"abstract"`
				DOI         string `json:"doi"`
				PubTitle    string `json:"publicationTitle"`
				PubYear     string `json:"publicationYear"`
				PubDate     string `json:"publicationDate"`
				Volume      string `json:"volume"`
				Issue       string `json:"issue"`
				StartPage   string `json:"startPage"`
				EndPage     string `json:"endPage"`
				ContentType string `json:"contentType"`
				PDFPath     string `json:"pdfPath"`
				Publisher   string `json:"publisher"`
				Authors     []struct {
					Name string `json:"name"`
				} `json:"authors"`
				ISBNs []struct {
					Value string `json:"value"`
				} `json:"isbn"`
				ISSNs []struct {
					Value string `json:"value"`
				} `json:"issn"`
				Keywords []struct {
					Kwd []string `json:"kwd"`
				} `json:"keywords"`
			}
			if json.Unmarshal([]byte(rawObj), &docMeta) == nil {
				if ctx.Result.Title == "" && docMeta.Title != "" {
					ctx.Result.Title = cleanText(cleanHTMLTags(docMeta.Title))
				}
				if ctx.Result.Abstract == "" && docMeta.Abstract != "" {
					ctx.Result.Abstract = cleanText(cleanHTMLTags(docMeta.Abstract))
				}
				if ctx.Result.DOI == "" && docMeta.DOI != "" {
					ctx.Result.DOI = normalizeSiteDOI(docMeta.DOI)
				}
				if ctx.Result.Venue == "" && docMeta.PubTitle != "" {
					ctx.Result.Venue = cleanText(docMeta.PubTitle)
				}
				if ctx.Result.Volume == "" && docMeta.Volume != "" {
					ctx.Result.Volume = docMeta.Volume
				}
				if ctx.Result.Issue == "" && docMeta.Issue != "" {
					ctx.Result.Issue = docMeta.Issue
				}
				if ctx.Result.Pages == "" && docMeta.StartPage != "" {
					if docMeta.EndPage != "" && docMeta.EndPage != docMeta.StartPage {
						ctx.Result.Pages = docMeta.StartPage + "-" + docMeta.EndPage
					} else {
						ctx.Result.Pages = docMeta.StartPage
					}
				}
				if ctx.Result.Publisher == "" && docMeta.Publisher != "" {
					ctx.Result.Publisher = docMeta.Publisher
				}
				if len(ctx.Result.Creators) == 0 && len(docMeta.Authors) > 0 {
					for _, a := range docMeta.Authors {
						if cr := cleanZoteroAuthor(a.Name, "author", false); cr.Family != "" || cr.Literal != "" {
							ctx.Result.Creators = append(ctx.Result.Creators, cr)
						}
					}
				}
				if getPatchExtraString(ctx.Result, "isbn") == "" && len(docMeta.ISBNs) > 0 {
					setPatchExtraString(ctx.Result, "isbn", cleanISBN(docMeta.ISBNs[0].Value))
				}
				if getPatchExtraString(ctx.Result, "issn") == "" && len(docMeta.ISSNs) > 0 {
					setPatchExtraString(ctx.Result, "issn", cleanISSN(docMeta.ISSNs[0].Value))
				}
				if len(getPatchExtraKeywords(ctx.Result)) == 0 && len(docMeta.Keywords) > 0 {
					setPatchExtraKeywords(ctx.Result, docMeta.Keywords[0].Kwd)
				}
				if ctx.Result.Date == "" {
					if d, y := normalizeZoteroDate(docMeta.PubDate); d != "" {
						ctx.Result.Date = d
						ctx.Result.Year = y
					} else if d, y := normalizeZoteroDate(docMeta.PubYear); d != "" {
						ctx.Result.Date = d
						ctx.Result.Year = y
					}
				}
				switch strings.ToLower(docMeta.ContentType) {
				case "conferences":
					ctx.Result.Type = "conference"
				case "journals", "periodicals", "early access articles":
					ctx.Result.Type = "article"
				case "standards":
					ctx.Result.Type = "report"
				case "books":
					if ctx.Result.Type == "" {
						ctx.Result.Type = "chapter"
					}
				}
				if *ctx.PDFCandidate == "" && docMeta.PDFPath != "" {
					*ctx.PDFCandidate = resolveAbsoluteURL(ctx.URL, docMeta.PDFPath)
				}
			}
		}
	}
	if ctx.Result.Venue != "" {
		ctx.Result.Venue = cleanIEEEVenue(ctx.Result.Venue)
	}
	if m := ieeeArnumberRe.FindStringSubmatch(ctx.URL); len(m) == 2 && *ctx.PDFCandidate == "" {
		*ctx.PDFCandidate = resolveAbsoluteURL(ctx.URL, "/stampPDF/getPDF.jsp?tp=&arnumber="+m[1]+"&ref=")
	}
}

func (ieeeTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	m := ieeeArnumberRe.FindStringSubmatch(ctx.PageURL)
	if len(m) != 2 {
		return Patch{}, "", false, "", false, nil
	}
	arnumber := m[1]
	bibEndpoint := resolveAbsoluteURL(ctx.PageURL, "/rest/search/citation/format?recordIds="+arnumber+"&fromPage=&citations-format=citation-abstract&download-format=download-bibtex")
	raw, _, status, err := ctx.DoRequest(ctx.Ctx, "GET", bibEndpoint, map[string]string{
		"Accept":  "application/json",
		"Referer": ctx.PageURL,
	}, "")
	if err != nil || status < 200 || status >= 400 {
		return Patch{}, "", false, "", false, nil
	}
	var resp struct {
		Data string `json:"data"`
	}
	if json.Unmarshal(raw, &resp) != nil || strings.TrimSpace(resp.Data) == "" {
		return Patch{}, "", false, "", false, nil
	}
	bib := ieeeAndEntityRe.ReplaceAllString(resp.Data, "$1;")
	bib = html.UnescapeString(bib)
	bib = ieeeKeywordsEnd.ReplaceAllString(bib, "$1}")
	earlyAccess := ieeeNullEntryRe.MatchString(strings.TrimSpace(bib))
	if earlyAccess {
		bib = ieeeNullEntryRe.ReplaceAllString(strings.TrimSpace(bib), "@article")
	}
	p, ok := parseBibTeXPayload(bib, "site:"+ctx.Spec.ID)
	if !ok {
		return Patch{}, "", false, "", false, nil
	}
	if p.Venue != "" {
		p.Venue = cleanIEEEVenue(p.Venue)
	}
	if earlyAccess {
		p.Volume = "Early Access Online"
		p.Issue = ""
		p.Pages = ""
	}
	pdf := ctx.BasePDF
	if pdf == "" {
		pdf = resolveAbsoluteURL(ctx.PageURL, "/stampPDF/getPDF.jsp?tp=&arnumber="+arnumber+"&ref=")
	}
	return mergeSitePatches(ctx.BasePatch, p), pdf, ctx.IsExplicitOA, ctx.OACriterion, true, nil
}

// --- 2. ACM Digital Library ---

type acmTranslator struct{}

var (
	acmSubtypeRe = regexp.MustCompile(`csubtype:string:(\w+)`)
	acmPageType  = regexp.MustCompile(`page:string:([\w ]+)`)
	acmDOIPathRe = regexp.MustCompile(`/doi/(?:[^/]+/)?(10\.[^/]+/[^/?#]+)`)
)

func (acmTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if pb := domAttr(domQueryFirst(ctx.Doc, `meta[name="pbContext"]`), "content"); pb != "" {
		if m := acmSubtypeRe.FindStringSubmatch(pb); len(m) == 2 {
			switch strings.ToLower(m[1]) {
			case "conference":
				ctx.Result.Type = "conference"
			case "journal", "periodical", "magazine", "newsletter":
				ctx.Result.Type = "article"
			case "report", "rfc":
				ctx.Result.Type = "report"
			case "thesis":
				ctx.Result.Type = "thesis"
			case "book":
				if bm := acmPageType.FindStringSubmatch(pb); len(bm) == 2 && strings.EqualFold(strings.TrimSpace(bm[1]), "book page") {
					ctx.Result.Type = "book"
				} else {
					ctx.Result.Type = "chapter"
				}
			}
		}
	}
	if ctx.Result.Title == "" {
		if t := domText(domQueryFirst(ctx.Doc, "h1.citation__title, #skip-to-main-content h1, h1")); t != "" {
			ctx.Result.Title = cleanText(t)
		}
	}
	if ctx.Result.Abstract == "" {
		paras := domQueryAll(ctx.Doc, `#abstract [role="paragraph"], div.article__abstract p, div.abstractSection p`)
		var parts []string
		for _, p := range paras {
			if t := cleanText(domText(p)); t != "" && !strings.EqualFold(t, "no abstract available.") {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			ctx.Result.Abstract = strings.Join(parts, "\n\n")
		}
	}
	if len(ctx.Result.Creators) == 0 {
		for _, a := range domQueryAll(ctx.Doc, `.loa__author-name, span.loa__author-info .loa__author-name`) {
			if cr := cleanZoteroAuthor(domText(a), "author", false); cr.Family != "" || cr.Literal != "" {
				ctx.Result.Creators = append(ctx.Result.Creators, cr)
			}
		}
	}
	if ctx.Result.Venue == "" {
		if v := domText(domQueryFirst(ctx.Doc, `.epub-section__title`)); v != "" {
			ctx.Result.Venue = cleanText(v)
		}
	}
	if ctx.Result.DOI == "" {
		if m := acmDOIPathRe.FindStringSubmatch(ctx.URL); len(m) == 2 {
			ctx.Result.DOI = normalizeSiteDOI(m[1])
		}
	}
	if *ctx.PDFCandidate == "" && ctx.Result.DOI != "" {
		if strings.Contains(ctx.URL, "/pdf") || domQueryFirst(ctx.Doc, "#downloadPdfUrl, a[href*='/doi/pdf/']") != nil {
			*ctx.PDFCandidate = "https://dl.acm.org/doi/pdf/" + ctx.Result.DOI + "?download=true"
		}
	}
}

type acmCSLAuthor struct {
	Family  string `json:"family"`
	Given   string `json:"given"`
	Literal string `json:"literal"`
}

type acmCSLItem struct {
	Type           string         `json:"type"`
	Title          string         `json:"title"`
	Author         []acmCSLAuthor `json:"author"`
	ContainerTitle string         `json:"container-title"`
	EventTitle     string         `json:"event-title"`
	Publisher      string         `json:"publisher"`
	Volume         string         `json:"volume"`
	Issue          string         `json:"issue"`
	Number         string         `json:"number"`
	Page           string         `json:"page"`
	DOI            string         `json:"DOI"`
	ISSN           string         `json:"ISSN"`
	ISBN           string         `json:"ISBN"`
	Abstract       string         `json:"abstract"`
	Issued         struct {
		DateParts [][]int `json:"date-parts"`
	} `json:"issued"`
}

func (acmTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	if domQueryFirst(ctx.Doc, `div[aria-label="Export citations (Premium feature)"] > [inert]`) != nil {
		return Patch{}, "", false, "", false, nil
	}
	if strings.Contains(ctx.PageURL, "/doi/proceedings") {
		return Patch{}, "", false, "", false, nil
	}
	doi := ctx.BasePatch.DOI
	if m := acmDOIPathRe.FindStringSubmatch(ctx.PageURL); len(m) == 2 {
		doi = normalizeSiteDOI(m[1])
	}
	if doi == "" {
		return Patch{}, "", false, "", false, nil
	}
	endpoint := resolveAbsoluteURL(ctx.PageURL, "/action/exportCiteProcCitation")
	body := "targetFile=custom-bibtex&format=bibTex&dois=" + url.QueryEscape(doi)
	raw, _, status, err := ctx.DoRequest(ctx.Ctx, "POST", endpoint, map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Accept":       "application/json",
		"Referer":      ctx.PageURL,
	}, body)
	if err != nil || status < 200 || status >= 400 || len(raw) == 0 {
		return Patch{}, "", false, "", false, nil
	}
	var payload struct {
		Items []map[string]acmCSLItem `json:"items"`
	}
	if json.Unmarshal(raw, &payload) != nil || len(payload.Items) == 0 {
		return Patch{}, "", false, "", false, nil
	}
	var csl acmCSLItem
	found := false
	if item, ok := payload.Items[0][doi]; ok {
		csl = item
		found = true
	} else {
		for _, item := range payload.Items[0] {
			csl = item
			found = true
			break
		}
	}
	if !found {
		return Patch{}, "", false, "", false, nil
	}
	out := ctx.BasePatch
	out.Source = "site:" + ctx.Spec.ID
	if t := strings.TrimSpace(html.UnescapeString(csl.Title)); t != "" {
		out.Title = cleanText(cleanHTMLTags(t))
	}
	switch strings.ToLower(strings.ReplaceAll(csl.Type, "_", "-")) {
	case "paper-conference":
		out.Type = "conference"
	case "article-journal", "article":
		out.Type = "article"
	case "thesis":
		out.Type = "thesis"
	case "report":
		out.Type = "report"
	case "book":
		out.Type = "book"
	case "chapter":
		out.Type = "chapter"
	}
	if len(csl.Author) > 0 {
		limit := len(csl.Author)
		if out.Type == "thesis" && limit > 1 {
			limit = 1
		}
		var crs []model.Creator
		for i := 0; i < limit; i++ {
			a := csl.Author[i]
			if a.Literal != "" {
				crs = append(crs, model.Creator{Role: "author", Literal: cleanText(a.Literal)})
			} else if a.Family != "" || a.Given != "" {
				crs = append(crs, model.Creator{Role: "author", Given: cleanText(a.Given), Family: cleanText(a.Family)})
			}
		}
		if len(crs) > 0 {
			out.Creators = crs
		}
	}
	if csl.ContainerTitle != "" {
		out.Venue = cleanText(csl.ContainerTitle)
	} else if csl.EventTitle != "" {
		out.Venue = cleanText(csl.EventTitle)
	}
	if out.Type == "article" {
		if expanded := cleanText(domAttr(domQueryFirst(ctx.Doc, `meta[name="citation_journal_title"]`), "content")); expanded != "" && expanded != out.Venue {
			if out.Venue != "" {
				out.VenueShort = out.Venue
			}
			out.Venue = expanded
		}
		if num := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(csl.Number), "Article")); num != "" {
			if csl.Page != "" {
				norm := strings.ReplaceAll(strings.TrimSpace(csl.Page), "–", "-")
				parts := strings.Split(norm, "-")
				for i := range parts {
					parts[i] = num + ":" + strings.TrimSpace(parts[i])
				}
				out.Pages = strings.Join(parts, "-")
			} else {
				out.Pages = num
			}
		}
	}
	if csl.Publisher != "" {
		out.Publisher = cleanText(csl.Publisher)
	}
	if csl.Volume != "" {
		out.Volume = strings.TrimSpace(csl.Volume)
	}
	if csl.Issue != "" {
		out.Issue = strings.TrimSpace(csl.Issue)
	}
	if csl.Page != "" {
		out.Pages = strings.TrimSpace(csl.Page)
	}
	if csl.DOI != "" {
		out.DOI = normalizeSiteDOI(csl.DOI)
	}
	if csl.ISSN != "" {
		setPatchExtraString(&out, "issn", cleanISSN(csl.ISSN))
	}
	if csl.ISBN != "" {
		setPatchExtraString(&out, "isbn", cleanISBN(csl.ISBN))
	}
	if csl.Abstract != "" && out.Abstract == "" {
		out.Abstract = cleanText(cleanHTMLTags(csl.Abstract))
	}
	if len(csl.Issued.DateParts) > 0 && len(csl.Issued.DateParts[0]) > 0 {
		parts := csl.Issued.DateParts[0]
		yr := parts[0]
		if yr >= 1000 && yr <= 2999 {
			out.Year = &yr
			iso := strconv.Itoa(yr)
			if len(parts) >= 2 && parts[1] >= 1 && parts[1] <= 12 {
				iso += "-" + twoDigits(parts[1])
				if len(parts) >= 3 && parts[2] >= 1 && parts[2] <= 31 {
					iso += "-" + twoDigits(parts[2])
				}
			}
			out.Date = iso
		}
	}
	return out, ctx.BasePDF, ctx.IsExplicitOA, ctx.OACriterion, true, nil
}

func twoDigits(v int) string {
	if v < 10 {
		return "0" + strconv.Itoa(v)
	}
	return strconv.Itoa(v)
}

// --- 3. ScienceDirect ---

type scienceDirectTranslator struct{}

var (
	sdPIIRe          = regexp.MustCompile(`/pii/([A-Za-z0-9()\-]+)`)
	sdRISLeadSpace   = regexp.MustCompile(`\n[ \t]+`)
	sdRIST2Re        = regexp.MustCompile(`(?m)^T2(\s+-)`)
	sdRISSeriesSSNRe = regexp.MustCompile(`(?m)^SN\s+-\s+\d{4}-\d{3}[\dxX]\s*$`)
	sdRISAuthorRe    = regexp.MustCompile(`(?m)^((?:A[U\d]|ED)\s+-\s+)(?:Editor-in-Chief:\s+)?(.+)$`)
	sdAbstractLeadRe = regexp.MustCompile(`(?i)^(?:abstract|(?:publisher\s+)?summary)[\s:\n]+`)
	sdVolPrefixRe    = regexp.MustCompile(`(?i)^\s*volume\s*`)
)

func (scienceDirectTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if strings.Contains(ctx.URL, "/B978") || strings.Contains(ctx.URL, "/chapter/") {
		ctx.Result.Type = "chapter"
	}
	if t := domText(domQueryFirst(ctx.Doc, "h1 > .title-text, h1.Head .title-text")); t != "" {
		ctx.Result.Title = cleanText(t)
	}
	if ctx.Result.Abstract == "" {
		var paras []string
		for _, p := range domQueryAll(ctx.Doc, `div.abstract p, div.Abstracts p`) {
			if domQueryFirst(p, ".abstractHighlights") != nil {
				continue
			}
			if txt := cleanText(domText(p)); txt != "" {
				paras = append(paras, txt)
			}
		}
		if len(paras) > 0 {
			ctx.Result.Abstract = sdAbstractLeadRe.ReplaceAllString(strings.Join(paras, "\n"), "")
		}
	}
	if ctx.Result.Language == "" {
		if lang := domAttr(domQueryFirst(ctx.Doc, `article[role="main"]`), "lang"); lang != "" {
			ctx.Result.Language = strings.TrimSpace(lang)
		}
	}
	if *ctx.PDFCandidate == "" {
		if href := domAttr(domQueryFirst(ctx.Doc, "#pdfLink"), "href"); href != "" && href != "#" {
			*ctx.PDFCandidate = resolveAbsoluteURL(ctx.URL, href)
		} else if pdfMeta := extractSDJSONPDF(ctx.Doc); pdfMeta != "" {
			*ctx.PDFCandidate = resolveAbsoluteURL(ctx.URL, pdfMeta)
		} else if canon := domAttr(domQueryFirst(ctx.Doc, `link[rel="canonical"]`), "href"); canon != "" {
			*ctx.PDFCandidate = strings.TrimRight(canon, "/") + "/pdfft?download=true"
		}
	}
}

func extractSDJSONPDF(doc *stdhtml.Node) string {
	for _, sc := range domQueryAll(doc, `script[type="application/json"]`) {
		var payload struct {
			Article struct {
				PDFDownload struct {
					URLMetadata struct {
						Path        string `json:"path"`
						PDFExt      string `json:"pdfExtension"`
						PII         string `json:"pii"`
						QueryParams struct {
							MD5 string `json:"md5"`
							PID string `json:"pid"`
						} `json:"queryParams"`
					} `json:"urlMetadata"`
				} `json:"pdfDownload"`
			} `json:"article"`
		}
		if json.Unmarshal([]byte(domText(sc)), &payload) != nil {
			continue
		}
		um := payload.Article.PDFDownload.URLMetadata
		if um.Path != "" && um.PDFExt != "" && um.PII != "" && um.QueryParams.MD5 != "" && um.QueryParams.PID != "" {
			return "/" + strings.TrimPrefix(um.Path, "/") + "/" + um.PII + um.PDFExt + "?md5=" + url.QueryEscape(um.QueryParams.MD5) + "&pid=" + url.QueryEscape(um.QueryParams.PID)
		}
	}
	return ""
}

func (scienceDirectTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	pii := domAttr(domQueryFirst(ctx.Doc, `meta[name="citation_pii"]`), "content")
	if pii == "" {
		if m := sdPIIRe.FindStringSubmatch(ctx.PageURL); len(m) == 2 {
			pii = m[1]
		}
	}
	var risRaw string
	if form := domQueryFirst(ctx.Doc, `form[name="exportCite"]`); form != nil {
		if action := domAttr(form, "action"); action != "" {
			vals := url.Values{}
			for _, inp := range domQueryAll(form, "input[name]") {
				vals.Set(domAttr(inp, "name"), domAttr(inp, "value"))
			}
			vals.Set("citation-type", "RIS")
			vals.Set("format", "cite-abs")
			raw, _, status, err := ctx.DoRequest(ctx.Ctx, "POST", resolveAbsoluteURL(ctx.PageURL, action), map[string]string{
				"Content-Type": "application/x-www-form-urlencoded",
			}, vals.Encode())
			if err == nil && status >= 200 && status < 400 {
				risRaw = string(raw)
			}
		}
	}
	if risRaw == "" && pii != "" && (domQueryFirst(ctx.Doc, `#export-citation button, #export-citation-popover`) != nil || ctx.BasePatch.Title != "") {
		risURL := resolveAbsoluteURL(ctx.PageURL, "/sdfe/arp/cite?pii="+url.QueryEscape(pii)+"&format=application%2Fx-research-info-systems&withabstract=true")
		raw, _, status, err := ctx.DoRequest(ctx.Ctx, "GET", risURL, map[string]string{
			"Accept": "application/x-research-info-systems, text/plain",
		}, "")
		if err == nil && status >= 200 && status < 400 {
			risRaw = string(raw)
		}
	}
	if risRaw == "" {
		return Patch{}, "", false, "", false, nil
	}
	isBookSeriesChapter := sdRISSeriesSSNRe.MatchString(risRaw)
	cleaned := sdRIST2Re.ReplaceAllString(risRaw, "T3$1")
	cleaned = sdRISAuthorRe.ReplaceAllStringFunc(cleaned, func(line string) string {
		m := sdRISAuthorRe.FindStringSubmatch(line)
		if len(m) != 3 {
			return line
		}
		name := strings.TrimSpace(m[2])
		if !strings.Contains(name, ",") {
			if idx := strings.LastIndex(name, " "); idx > 0 {
				name = name[idx+1:] + ", " + strings.TrimSpace(name[:idx])
			}
		}
		return m[1] + name
	})
	cleaned = sdRISLeadSpace.ReplaceAllString(cleaned, "\n")
	p, ok := parseRISPayload(cleaned, "site:"+ctx.Spec.ID)
	if !ok {
		return Patch{}, "", false, "", false, nil
	}
	if p.Volume != "" {
		p.Volume = sdVolPrefixRe.ReplaceAllString(p.Volume, "")
	}
	for i := range p.Creators {
		p.Creators[i].Given = fixHighwireAuthorCase(p.Creators[i].Given)
		p.Creators[i].Family = fixHighwireAuthorCase(p.Creators[i].Family)
	}
	if isBookSeriesChapter && p.Type == "chapter" && ctx.BasePatch.Venue != "" {
		p.Venue = ctx.BasePatch.Venue
	}
	if p.Abstract != "" {
		p.Abstract = sdAbstractLeadRe.ReplaceAllString(p.Abstract, "")
	}
	if v := getPatchExtraString(&p, "isbn"); v != "" {
		setPatchExtraString(&p, "isbn", cleanISBN(v))
	}
	if v := getPatchExtraString(&p, "issn"); v != "" {
		setPatchExtraString(&p, "issn", cleanISSN(v))
	}
	return mergeSitePatches(ctx.BasePatch, p), ctx.BasePDF, ctx.IsExplicitOA, ctx.OACriterion, true, nil
}

// --- 4. Springer Link ---

type springerTranslator struct{}

var (
	springerLeadAbstractRe = regexp.MustCompile(`(?i)^Abstract[:\s]*`)
	springerEditorTitleRe  = regexp.MustCompile(`\s+Ph\.?D\.?`)
)

func (springerTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if strings.Contains(ctx.URL, "/chapter/") || domAttr(domQueryFirst(ctx.Doc, `meta[name="citation_book_title"]`), "content") != "" {
		if ctx.Result.Type == "" || ctx.Result.Type == "article" {
			ctx.Result.Type = "chapter"
		}
	} else if strings.Contains(ctx.URL, "/book/") && (ctx.Result.Type == "" || ctx.Result.Type == "article") {
		ctx.Result.Type = "book"
	}
	if ctx.Result.Type == "chapter" || ctx.Result.Type == "conference" {
		for _, edLink := range domQueryAll(ctx.Doc, `ul.editors li[itemprop="editor"] a.person`) {
			raw := springerEditorTitleRe.ReplaceAllString(cleanText(domText(edLink)), "")
			cr := cleanZoteroAuthor(raw, "editor", strings.Contains(raw, ","))
			if cr.Family == "" && cr.Literal == "" {
				continue
			}
			dup := false
			for _, existing := range ctx.Result.Creators {
				if existing.Role == "editor" && strings.EqualFold(existing.Family, cr.Family) {
					dup = true
					break
				}
			}
			if !dup {
				ctx.Result.Creators = append(ctx.Result.Creators, cr)
			}
		}
	}
	if ctx.Result.Publisher == "" {
		if pub := cleanText(domText(domQueryFirst(ctx.Doc, `dd#abstract-about-publisher`))); pub != "" {
			ctx.Result.Publisher = pub
		}
	}
	if ctx.Result.Date == "" {
		if dt := cleanText(domText(domQueryFirst(ctx.Doc, `dd#abstract-about-cover-date, dd#abstract-about-book-chapter-copyright-year`))); dt != "" {
			if d, y := normalizeZoteroDate(dt); d != "" {
				ctx.Result.Date = d
				ctx.Result.Year = y
			}
		}
	}
	if getPatchExtraString(ctx.Result, "issn") == "" {
		if issn := cleanISSN(domText(domQueryFirst(ctx.Doc, `dd#abstract-about-issn, dd#abstract-about-electronic-issn`))); issn != "" {
			setPatchExtraString(ctx.Result, "issn", issn)
		}
	}
	if getPatchExtraString(ctx.Result, "isbn") == "" {
		if isbn := cleanISBN(domText(domQueryFirst(ctx.Doc, `dd#abstract-about-book-print-isbn, dd#abstract-about-book-online-isbn, span#print-isbn, span#electronic-isbn`))); isbn != "" {
			setPatchExtraString(ctx.Result, "isbn", isbn)
		}
	}
	if series := cleanText(domText(domQueryFirst(ctx.Doc, `dd#abstract-about-book-series-title, div[class*="ArticleHeader"] a[href*="/bookseries/"], .c-chapter-book-series > a`))); series != "" {
		setPatchExtraString(ctx.Result, "series", series)
	}
	if serVol := cleanText(domText(domQueryFirst(ctx.Doc, `dd#abstract-about-book-series-volume`))); serVol != "" && ctx.Result.Volume == serVol {
		ctx.Result.Volume = ""
	}
	if abs := domText(domQueryFirst(ctx.Doc, `section[data-title="Abstract"] .c-article-section__content, div#Abs1-content, div.abstract-content, section.Abstract[lang="en"]`)); abs != "" {
		cleaned := springerLeadAbstractRe.ReplaceAllString(cleanText(abs), "")
		if cleaned != "" && (ctx.Result.Abstract == "" || len(cleaned) > len(ctx.Result.Abstract)) {
			ctx.Result.Abstract = cleaned
		}
	}
	if len(getPatchExtraKeywords(ctx.Result)) == 0 {
		for _, kw := range domQueryAll(ctx.Doc, `span.Keyword, .c-article-subject-list__subject`) {
			for _, part := range strings.Split(cleanText(domText(kw)), ",") {
				appendPatchKeyword(ctx.Result, part)
			}
		}
	}
	if *ctx.PDFCandidate == "" && ctx.Result.DOI != "" {
		*ctx.PDFCandidate = resolveAbsoluteURL(ctx.URL, "/content/pdf/"+url.PathEscape(ctx.Result.DOI)+".pdf")
	}
}

func (springerTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	if ctx.BasePatch.DOI == "" {
		return Patch{}, "", false, "", false, nil
	}
	risURL := "https://citation-needed.springer.com/v2/references/" + ctx.BasePatch.DOI + "?format=refman&flavour=citation"
	raw, _, status, err := ctx.DoRequest(ctx.Ctx, "GET", risURL, map[string]string{
		"Accept": "application/x-research-info-systems, text/plain",
	}, "")
	if err != nil || status < 200 || status >= 400 {
		return Patch{}, "", false, "", false, nil
	}
	p, ok := parseRISPayload(string(raw), "site:"+ctx.Spec.ID)
	if !ok {
		return Patch{}, "", false, "", false, nil
	}
	return mergeSitePatches(ctx.BasePatch, p), ctx.BasePDF, ctx.IsExplicitOA, ctx.OACriterion, true, nil
}

// --- 5. Nature ---

type natureTranslator struct{}

var (
	naturePDFPathRe = regexp.MustCompile(`(^[^#?]+/)(?:full|abs)(/[^#?]+?\.)[a-zA-Z]+(?:$|[?#])`)
	natureHWUnescRe = regexp.MustCompile(`\|?\[([A-Za-z0-9.]+)\]\|?`)
	natureYearParen = regexp.MustCompile(`\((\d{4})\)`)
	naturePubDateQ  = regexp.MustCompile(`publicationDate=([^&]+)`)
)

func unescapeNatureHW(s string) string {
	if s == "" || !strings.Contains(s, "[") {
		return s
	}
	return natureHWUnescRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := natureHWUnescRe.FindStringSubmatch(m)
		if len(sub) != 2 {
			return m
		}
		ent := "&" + sub[1] + ";"
		if dec := html.UnescapeString(ent); dec != ent {
			return dec
		}
		return m
	})
}

func naturePDFURL(doc *stdhtml.Node, pageURL string) string {
	if m := naturePDFPathRe.FindStringSubmatch(pageURL); len(m) == 3 {
		return resolveAbsoluteURL(pageURL, m[1]+"pdf"+m[2]+"pdf")
	}
	if a := domQueryFirst(doc, `a[data-track-action="download pdf"]`); a != nil {
		if href := domAttr(a, "href"); href != "" {
			return resolveAbsoluteURL(pageURL, href)
		}
	}
	return ""
}

func natureRISURL(doc *stdhtml.Node, pageURL string, exportLinks []exportLink) string {
	for _, sel := range []string{
		`a[data-track-action="download article citation"]`,
		`ul[data-component="article-info-list"] a[data-track-source="citation-download"]`,
		`li.export a`,
		`li.download-citation a`,
	} {
		if a := domQueryFirst(doc, sel); a != nil {
			if href := strings.TrimSpace(domAttr(a, "href")); href != "" && href != "#" {
				return resolveAbsoluteURL(pageURL, href)
			}
		}
	}
	for _, a := range domQueryAll(doc, `a[href]`) {
		href := strings.TrimSpace(domAttr(a, "href"))
		if href == "" || href == "#" {
			continue
		}
		txt := strings.TrimSpace(domText(a))
		if strings.EqualFold(txt, "RIS") || strings.EqualFold(txt, "Export citation") || strings.HasSuffix(strings.ToLower(href), ".ris") {
			return resolveAbsoluteURL(pageURL, href)
		}
	}
	for _, link := range exportLinks {
		if link.Format == "ris" && link.URL != "" {
			return link.URL
		}
	}
	return ""
}

func (natureTranslator) EnhanceHTML(ctx *siteParseCtx) {
	p := ctx.Result
	p.Title = fixHighwireAuthorCase(unescapeNatureHW(p.Title))
	for i := range p.Creators {
		p.Creators[i].Family = fixHighwireAuthorCase(unescapeNatureHW(p.Creators[i].Family))
		p.Creators[i].Given = fixHighwireAuthorCase(unescapeNatureHW(p.Creators[i].Given))
	}
	if scH1 := domQueryFirst(ctx.Doc, `h1.c-article-title`); scH1 != nil {
		if domQueryFirst(scH1, `.u-small-caps`) != nil || p.Title == "" {
			if t := domInnerText(scH1); t != "" {
				p.Title = t
			}
		}
	}
	if p.Abstract != "" {
		p.Abstract = cleanText(cleanHTMLTags(p.Abstract))
	}
	// Prefer explicit publication_date or legacy Nature date nodes over online-first date.
	if pubDate := domAttr(domQueryFirst(ctx.Doc, `meta[name="citation_publication_date"]`), "content"); pubDate != "" {
		if iso, yr := normalizeZoteroDate(pubDate); iso != "" {
			p.Date = iso
			p.Year = yr
		}
	} else if citeP := domText(domQueryFirst(ctx.Doc, `p#cite`)); citeP != "" {
		if m := natureYearParen.FindStringSubmatch(citeP); len(m) == 2 {
			p.Date, p.Year = normalizeZoteroDate(m[1])
		}
	} else if a := domQueryFirst(ctx.Doc, `a[href*="publicationDate"]`); a != nil {
		if m := naturePubDateQ.FindStringSubmatch(domAttr(a, "href")); len(m) == 2 {
			if iso, yr := normalizeZoteroDate(m[1]); iso != "" {
				p.Date = iso
				p.Year = yr
			}
		}
	}
	// Abstract selectors from Nature Publishing Group.js:219-257
	for _, sel := range []string{
		`div#Abs1-content p, section[data-title="Abstract"] .c-article-section__content p`,
		`div#Abs1-content, section[data-title="Abstract"] .c-article-section__content`,
		`#abstract-content`,
		`p.lead, p.first_paragraph`,
		`div#abstract div.content p`,
		`div#abs p`,
		`div#first-paragraph p, div.standfirst p`,
		`div[id*="abstract" i] div[class*="content" i] p`,
	} {
		nodes := domQueryAll(ctx.Doc, sel)
		if len(nodes) == 0 {
			continue
		}
		var parts []string
		for _, n := range nodes {
			if txt := cleanText(domTextExcluding(n, "sup")); txt != "" {
				parts = append(parts, txt)
			}
		}
		if len(parts) > 0 {
			domAbs := strings.Join(parts, "\n")
			// Keep meta abstract only if it shares prefix and is longer than DOM abstract.
			if !(p.Abstract != "" && len(p.Abstract) >= 10 && len(domAbs) >= 10 && p.Abstract[:10] == domAbs[:10] && len(p.Abstract) > len(domAbs)) {
				p.Abstract = domAbs
			}
			break
		}
	}
	if len(getPatchExtraKeywords(p)) == 0 {
		for _, sel := range []string{`p.keywords`, `ul.keywords ul li`, `div[class*="article-keywords" i] ul li a`} {
			nodes := domQueryAll(ctx.Doc, sel)
			if len(nodes) > 0 {
				for _, n := range nodes {
					for _, kw := range strings.Split(cleanText(domText(n)), ";") {
						for _, part := range strings.Split(kw, ",") {
							appendPatchKeyword(p, part)
						}
					}
				}
				break
			}
		}
	}
	if p.Pages != "" && !strings.Contains(p.Pages, "-") {
		sp := cleanText(domText(domQueryFirst(ctx.Doc, `span[itemprop="pageStart"]`)))
		ep := cleanText(domText(domQueryFirst(ctx.Doc, `span[itemprop="pageEnd"]`)))
		if sp != "" && ep != "" {
			p.Pages = sp + "-" + ep
		}
	} else if p.Pages == "" {
		if pg := cleanText(domText(domQueryFirst(ctx.Doc, `.citation .page`))); pg != "" {
			p.Pages = pg
		}
	}
	if strings.EqualFold(p.Language, "En") {
		p.Language = "en"
	}
	if p.VenueShort == "" && p.Venue != "" {
		// already clean
	} else if p.VenueShort != "" && p.Venue == "" {
		p.Venue = "Nature"
	}
	if p.VenueShort == p.Venue {
		p.VenueShort = ""
	}
	if *ctx.PDFCandidate == "" {
		if pdf := naturePDFURL(ctx.Doc, ctx.URL); pdf != "" {
			*ctx.PDFCandidate = pdf
		}
	}
}

func (natureTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	risURL := natureRISURL(ctx.Doc, ctx.PageURL, ctx.ExportLinks)
	if risURL == "" {
		return Patch{}, "", false, "", false, nil
	}
	raw, _, status, err := ctx.DoRequest(ctx.Ctx, "GET", risURL, map[string]string{
		"Accept": "application/x-research-info-systems, text/plain",
	}, "")
	if err != nil || status < 200 || status >= 400 {
		return Patch{}, "", false, "", false, nil
	}
	risPatch, ok := parseRISPayload(string(raw), "site:"+ctx.Spec.ID)
	if !ok {
		return Patch{}, "", false, "", false, nil
	}
	out := ctx.BasePatch
	out.Source = "site:" + ctx.Spec.ID
	if out.Title == "" && risPatch.Title != "" {
		out.Title = risPatch.Title
	}
	if len(out.Creators) == 0 && len(risPatch.Creators) > 0 {
		out.Creators = risPatch.Creators
	}
	if risPatch.Date != "" && domAttr(domQueryFirst(ctx.Doc, `meta[name="citation_publication_date"]`), "content") == "" {
		out.Date = risPatch.Date
		out.Year = risPatch.Year
	}
	if risPatch.Abstract != "" && out.Abstract == "" {
		out.Abstract = risPatch.Abstract
	}
	if domQueryFirst(ctx.Doc, `span[data-test="article-number"]`) != nil && risPatch.Pages != "" {
		out.Pages = risPatch.Pages
	} else if out.Pages == "" && risPatch.Pages != "" {
		out.Pages = risPatch.Pages
	}
	if out.DOI == "" && risPatch.DOI != "" {
		out.DOI = risPatch.DOI
	}
	if out.Venue == "" && risPatch.Venue != "" {
		out.Venue = risPatch.Venue
	}
	if out.Volume == "" && risPatch.Volume != "" {
		out.Volume = risPatch.Volume
	}
	if out.Issue == "" && risPatch.Issue != "" {
		out.Issue = risPatch.Issue
	}
	pdf := ctx.BasePDF
	if pdf == "" {
		pdf = naturePDFURL(ctx.Doc, ctx.PageURL)
	}
	return out, pdf, ctx.IsExplicitOA, ctx.OACriterion, true, nil
}

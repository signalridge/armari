package sites

import (
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

// --- 6. Wiley Online Library ---

type wileyTranslator struct{}

var wileyInvalidPagesRe = regexp.MustCompile(`[a-zA-Z]_[a-zA-Z]`)

func (wileyTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if strings.Contains(ctx.URL, "/book/") {
		if titleEl := domQueryFirst(ctx.Doc, "#productTitle"); titleEl != nil {
			ctx.Result.Type = "book"
			if ctx.Result.Title == "" {
				ctx.Result.Title = cleanText(domText(titleEl))
			}
			for _, p := range domQueryAll(ctx.Doc, `#metaData p`) {
				parts := strings.SplitN(cleanText(domText(p)), ":", 2)
				if len(parts) != 2 {
					continue
				}
				k := strings.ToLower(strings.TrimSpace(parts[0]))
				v := strings.TrimSpace(parts[1])
				switch k {
				case "author(s)":
					for _, a := range strings.Split(v, ", ") {
						if cr := cleanZoteroAuthor(fixHighwireAuthorCase(a), "author", false); cr.Family != "" || cr.Literal != "" {
							ctx.Result.Creators = append(ctx.Result.Creators, cr)
						}
					}
				case "editor(s)":
					for _, e := range strings.Split(v, ", ") {
						if cr := cleanZoteroAuthor(fixHighwireAuthorCase(e), "editor", false); cr.Family != "" || cr.Literal != "" {
							ctx.Result.Creators = append(ctx.Result.Creators, cr)
						}
					}
				case "published online":
					if d, y := normalizeZoteroDate(v); d != "" {
						ctx.Result.Date = d
						ctx.Result.Year = y
					}
				case "print isbn", "online isbn":
					if getPatchExtraString(ctx.Result, "isbn") == "" {
						setPatchExtraString(ctx.Result, "isbn", cleanISBN(v))
					}
				case "doi":
					if ctx.Result.DOI == "" {
						ctx.Result.DOI = normalizeSiteDOI(v)
					}
				}
			}
		}
	}
	if ctx.Result.Title == "" {
		if t := domText(domQueryFirst(ctx.Doc, `.citation__title, h1`)); t != "" {
			ctx.Result.Title = cleanText(t)
		}
	}
	if len(ctx.Result.Creators) > 0 {
		for i := range ctx.Result.Creators {
			ctx.Result.Creators[i].Given = fixHighwireAuthorCase(ctx.Result.Creators[i].Given)
			ctx.Result.Creators[i].Family = fixHighwireAuthorCase(ctx.Result.Creators[i].Family)
		}
	}
	if abs := domText(domQueryFirst(ctx.Doc, `div#abstract div.para, section.article-section__abstract`)); abs != "" {
		cleaned := sdAbstractLeadRe.ReplaceAllString(cleanText(abs), "")
		if cleaned != "" && (ctx.Result.Abstract == "" || len(cleaned) > len(ctx.Result.Abstract)) {
			ctx.Result.Abstract = cleaned
		}
	}
	if ctx.Result.Pages != "" && wileyInvalidPagesRe.MatchString(ctx.Result.Pages) {
		ctx.Result.Pages = ""
	}
	if *ctx.PDFCandidate != "" {
		*ctx.PDFCandidate = strings.Replace(*ctx.PDFCandidate, "/pdf/", "/pdfdirect/", 1)
	}
}

func (wileyTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	doi := ctx.BasePatch.DOI
	if doi == "" {
		doi = domAttr(domQueryFirst(ctx.Doc, `meta[name="citation_doi"], input[name="publicationDoi"]`), "content")
		if doi == "" {
			doi = domAttr(domQueryFirst(ctx.Doc, `input[name="publicationDoi"]`), "value")
		}
	}
	doi = normalizeSiteDOI(doi)
	if doi == "" {
		return Patch{}, "", false, "", false, nil
	}
	postURL := resolveAbsoluteURL(ctx.PageURL, "/action/downloadCitation")
	body := "direct=direct&doi=" + url.QueryEscape(doi) + "&downloadFileName=pericles_14619563AxA&format=bibtex&include=abs&submit=Download"
	raw, _, status, err := ctx.DoRequest(ctx.Ctx, "POST", postURL, map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Referer":      ctx.PageURL,
	}, body)
	if err != nil || status < 200 || status >= 400 {
		return Patch{}, "", false, "", false, nil
	}
	bib := strings.ReplaceAll(string(raw), "\u2010", "-")
	p, ok := parseBibTeXPayload(bib, "site:"+ctx.Spec.ID)
	if !ok {
		return Patch{}, "", false, "", false, nil
	}
	var filtered []model.Creator
	for _, c := range p.Creators {
		if strings.EqualFold(c.Given, "Null") && strings.EqualFold(c.Family, "Null") {
			continue
		}
		c.Given = fixHighwireAuthorCase(c.Given)
		c.Family = fixHighwireAuthorCase(c.Family)
		filtered = append(filtered, c)
	}
	p.Creators = filtered
	if p.Abstract != "" {
		p.Abstract = sdAbstractLeadRe.ReplaceAllString(p.Abstract, "")
	}
	if ctx.BasePatch.URL != "" {
		p.URL = ctx.BasePatch.URL
	}
	if p.Pages != "" && wileyInvalidPagesRe.MatchString(p.Pages) {
		p.Pages = ""
	}
	pdf := strings.Replace(ctx.BasePDF, "/pdf/", "/pdfdirect/", 1)
	return mergeSitePatches(ctx.BasePatch, p), pdf, ctx.IsExplicitOA, ctx.OACriterion, true, nil
}

// --- 7. Taylor & Francis + NEJM ---

type tandfTranslator struct{}

var (
	tandfEmptyKeyRe = regexp.MustCompile(`(@[a-zA-Z]+\{[^,}]+)\}`)
	tandfBookURLRe  = regexp.MustCompile(`/doi/book/`)
	tandfRISY1Re    = regexp.MustCompile(`(?m)^Y1\s+-.*\r?\n?`)
	tandfRISDARe    = regexp.MustCompile(`(?m)^DA\s+-`)
	tandfAbsLeadRe  = regexp.MustCompile(`(?i)^(?:abstract)?\s*(?:summary)?:?\s*`)
)

func (tandfTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if tandfBookURLRe.MatchString(ctx.URL) {
		ctx.Result.Type = "book"
	}
	if sub := cleanText(domText(domQueryFirst(ctx.Doc, `h1 + .sub-title > h2`))); sub != "" && ctx.Result.Title != "" {
		if !strings.Contains(strings.ToLower(ctx.Result.Title), strings.ToLower(sub)) {
			ctx.Result.Title = strings.TrimSuffix(ctx.Result.Title, ":") + ": " + sub
		}
	}
	if ctx.Result.Abstract == "" {
		if abs := domText(domQueryFirst(ctx.Doc, `div.abstractSection, div.hlFld-Abstract, section.abstract`)); abs != "" {
			ctx.Result.Abstract = tandfAbsLeadRe.ReplaceAllString(cleanText(abs), "")
		}
	}
	if len(getPatchExtraKeywords(ctx.Result)) == 0 {
		for _, kw := range domQueryAll(ctx.Doc, `div.abstractKeywords a`) {
			appendPatchKeyword(ctx.Result, strings.TrimRight(cleanText(domText(kw)), "; "))
		}
	}
	if *ctx.PDFCandidate == "" && ctx.Result.DOI != "" {
		*ctx.PDFCandidate = resolveAbsoluteURL(ctx.URL, "/doi/pdf/"+ctx.Result.DOI)
	}
}

func (tandfTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	doi := normalizeSiteDOI(ctx.BasePatch.DOI)
	if doi == "" {
		return Patch{}, "", false, "", false, nil
	}
	postURL := resolveAbsoluteURL(ctx.PageURL, "/action/downloadCitation")
	headers := map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Referer":      ctx.PageURL,
	}
	bibBody := "downloadFileName=citation&direct=true&include=abs&doi=" + url.QueryEscape(doi) + "&format=bibtex"
	rawBib, _, status, err := ctx.DoRequest(ctx.Ctx, "POST", postURL, headers, bibBody)
	if err != nil || status < 200 || status >= 400 {
		return Patch{}, "", false, "", false, nil
	}
	bib := tandfEmptyKeyRe.ReplaceAllString(string(rawBib), "$1,")
	p, ok := parseBibTeXPayload(bib, "site:"+ctx.Spec.ID)
	if !ok {
		return Patch{}, "", false, "", false, nil
	}
	p.Title = cleanText(html.UnescapeString(p.Title))
	p.Venue = cleanText(html.UnescapeString(p.Venue))
	p.Abstract = tandfAbsLeadRe.ReplaceAllString(cleanText(html.UnescapeString(p.Abstract)), "")
	if p.Pages != "" {
		p.Pages = strings.ReplaceAll(p.Pages, "–", "-")
	}
	if p.Title != "" && strings.ToUpper(p.Title) == p.Title {
		p.Title = fixHighwireAuthorCase(p.Title)
	}

	// Fetch RIS as well for full date, publisher, ISSN/ISBN, and better creator splits (T&F+NEJM.js:117-196).
	risBody := "downloadFileName=citation&direct=true&include=abs&doi=" + url.QueryEscape(doi) + "&format=ris"
	if rawRIS, _, rStatus, rErr := ctx.DoRequest(ctx.Ctx, "POST", postURL, headers, risBody); rErr == nil && rStatus >= 200 && rStatus < 400 {
		risText := string(rawRIS)
		if tandfRISDARe.MatchString(risText) {
			risText = tandfRISY1Re.ReplaceAllString(risText, "")
		}
		if rp, rOK := parseRISPayload(risText, "site:"+ctx.Spec.ID); rOK {
			if rp.Date != "" {
				p.Date = rp.Date
				p.Year = rp.Year
			}
			if rp.Publisher != "" {
				p.Publisher = rp.Publisher
			}
			if issn := getPatchExtraString(&rp, "issn"); issn != "" {
				setPatchExtraString(&p, "issn", issn)
			}
			if isbn := getPatchExtraString(&rp, "isbn"); isbn != "" {
				setPatchExtraString(&p, "isbn", isbn)
			}
			if len(rp.Creators) > 0 {
				allLiteral := true
				for _, c := range rp.Creators {
					if c.Family != "" || c.Given != "" {
						allLiteral = false
						break
					}
				}
				if !allLiteral {
					p.Creators = rp.Creators
				}
			}
		}
	}
	if (p.Date == "" || len(p.Date) == 4) && ctx.Doc != nil {
		if dt := cleanText(domText(domQueryFirst(ctx.Doc, `span[property="datePublished"]`))); dt != "" {
			if iso, yr := normalizeZoteroDate(dt); iso != "" {
				p.Date = iso
				p.Year = yr
			}
		}
	}
	if getPatchExtraString(&p, "issn") == "" && strings.EqualFold(p.Venue, "New England Journal of Medicine") {
		setPatchExtraString(&p, "issn", "0028-4793")
	}
	if sub := cleanText(domText(domQueryFirst(ctx.Doc, `h1 + .sub-title > h2`))); sub != "" && p.Title != "" {
		if !strings.Contains(strings.ToLower(p.Title), strings.ToLower(sub)) {
			p.Title = strings.TrimSuffix(p.Title, ":") + ": " + sub
		}
	}
	return mergeSitePatches(ctx.BasePatch, p), ctx.BasePDF, ctx.IsExplicitOA, ctx.OACriterion, true, nil
}

// --- 8. JSTOR ---

type jstorTranslator struct{}

var (
	jstorJIDRe        = regexp.MustCompile(`(?:discover|pss|stable(?:/info|/pdf)?)/(10\.\d+(?:%2F|/)[^?]+|[a-zA-Z0-9.]+)`)
	jstorHexEntityRe  = regexp.MustCompile(`&#x([0-9A-Fa-f]+);`)
	jstorStableItemRe = regexp.MustCompile(`stable/([a-z0-9.]+)`)
)

func extractJSTORJID(rawURL string) string {
	m := jstorJIDRe.FindStringSubmatch(rawURL)
	if len(m) != 2 {
		return ""
	}
	jid, err := url.PathUnescape(m[1])
	if err != nil {
		jid = m[1]
	}
	jid = strings.TrimSuffix(jid, ".pdf")
	if !strings.HasPrefix(jid, "10.") {
		jid = "10.2307/" + jid
	}
	return jid
}

func (jstorTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if domQueryFirst(ctx.Doc, ".book_info_button") != nil {
		ctx.Result.Type = "book"
	} else if sc := domText(domQueryFirst(ctx.Doc, `script[data-analytics-provider]`)); strings.Contains(sc, `"chapter view"`) {
		ctx.Result.Type = "chapter"
	}
	if ctx.Result.Abstract != "" {
		abs := jstorHexEntityRe.ReplaceAllStringFunc(ctx.Result.Abstract, func(s string) string {
			m := jstorHexEntityRe.FindStringSubmatch(s)
			if len(m) != 2 {
				return s
			}
			v, err := strconv.ParseInt(m[1], 16, 32)
			if err != nil {
				return s
			}
			return string(rune(v))
		})
		abs = cleanText(cleanHTMLTags(abs))
		abs = strings.TrimPrefix(abs, "[")
		abs = strings.TrimSuffix(abs, "]")
		ctx.Result.Abstract = strings.TrimSpace(abs)
	}
	jid := ""
	if fav := domAttr(domQueryFirst(ctx.Doc, "#favorites"), "href"); fav != "" {
		jid = extractJSTORJID(fav)
	}
	if jid == "" {
		jid = extractJSTORJID(ctx.URL)
	}
	if *ctx.PDFCandidate == "" && jid != "" && ctx.Result.Type != "book" && jstorStableItemRe.MatchString(ctx.URL) {
		*ctx.PDFCandidate = resolveAbsoluteURL(ctx.URL, "/stable/pdfplus/"+jid+".pdf?acceptTC=true")
	}
}

func (jstorTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	jid := ""
	if fav := domAttr(domQueryFirst(ctx.Doc, "#favorites"), "href"); fav != "" {
		jid = extractJSTORJID(fav)
	}
	if jid == "" {
		jid = extractJSTORJID(ctx.PageURL)
	}
	if jid == "" {
		return Patch{}, "", false, "", false, nil
	}
	risURL := resolveAbsoluteURL(ctx.PageURL, "/citation/ris/"+jid)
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
	for i := range p.Creators {
		if p.Creators[i].Given == "" && p.Creators[i].Family != "" {
			if idx := strings.LastIndex(p.Creators[i].Family, " "); idx > 0 {
				p.Creators[i].Given = strings.TrimSpace(p.Creators[i].Family[:idx])
				p.Creators[i].Family = strings.TrimSpace(p.Creators[i].Family[idx+1:])
			}
		}
	}
	if p.Abstract != "" {
		p.Abstract = strings.TrimSuffix(strings.TrimPrefix(cleanText(cleanHTMLTags(p.Abstract)), "["), "]")
	}
	pdf := ctx.BasePDF
	if pdf == "" && p.Type != "book" && jstorStableItemRe.MatchString(ctx.PageURL) {
		pdf = resolveAbsoluteURL(ctx.PageURL, "/stable/pdfplus/"+jid+".pdf?acceptTC=true")
	}
	return mergeSitePatches(ctx.BasePatch, p), pdf, ctx.IsExplicitOA, ctx.OACriterion, true, nil
}

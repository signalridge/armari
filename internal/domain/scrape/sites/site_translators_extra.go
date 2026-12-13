package sites

import (
	"encoding/json"
	"encoding/xml"
	"html"
	"net/url"
	"regexp"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

// --- 9. ACL Anthology ---

type aclTranslator struct{}

var aclPaperIDTypeRe = regexp.MustCompile(`([A-Z])\d{2}-\d{4}|\d{4}\.([a-zA-Z0-9]+)-[a-zA-Z0-9]+\.\d+`)

func (aclTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if bibPre := domQueryFirst(ctx.Doc, "pre#citeBibtexContent, pre.bibtex-content"); bibPre != nil {
		if bibPatch, ok := parseBibTeXPayload(domText(bibPre), "site:"+ctx.Spec.ID); ok {
			merged := mergeSitePatches(*ctx.Result, bibPatch)
			*ctx.Result = merged
		}
	}
	if m := aclPaperIDTypeRe.FindStringSubmatch(ctx.URL); len(m) == 3 {
		venue := m[1]
		if venue == "" {
			venue = m[2]
		}
		switch strings.ToLower(venue) {
		case "j", "q", "tacl", "cl":
			ctx.Result.Type = "article"
		default:
			if ctx.Result.Type == "" {
				ctx.Result.Type = "conference"
			}
		}
	}
	if *ctx.PDFCandidate == "" {
		for _, a := range domQueryAll(ctx.Doc, "a[href]") {
			href := domAttr(a, "href")
			if strings.HasSuffix(strings.ToLower(href), ".pdf") {
				*ctx.PDFCandidate = resolveAbsoluteURL(ctx.URL, href)
				break
			}
		}
	}
}

func (aclTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	if domQueryFirst(ctx.Doc, "pre#citeBibtexContent, pre.bibtex-content") != nil {
		return Patch{}, "", false, "", false, nil
	}
	paperURL := strings.TrimSuffix(strings.TrimRight(ctx.PageURL, "/"), ".pdf")
	if strings.HasSuffix(paperURL, ".bib") {
		return Patch{}, "", false, "", false, nil
	}
	p, ok := fetchAndParseBibTeX(ctx, paperURL+".bib", map[string]string{"Accept": "application/x-bibtex, text/plain"}, nil)
	if !ok {
		return Patch{}, "", false, "", false, nil
	}
	return mergeSitePatches(ctx.BasePatch, p), ctx.BasePDF, ctx.IsExplicitOA, ctx.OACriterion, true, nil
}

// --- 10. arXiv ---

type arxivSiteTranslator struct{}

var arxivIDExtractRe = regexp.MustCompile(`(?i)/(?:abs|pdf|html)/([^?#]+?)(?:\.pdf)?(?:[?#]|$)`)

type arxivAtomFeed struct {
	Entries []struct {
		Title     string `xml:"title"`
		Summary   string `xml:"summary"`
		Published string `xml:"published"`
		Updated   string `xml:"updated"`
		Authors   []struct {
			Name string `xml:"name"`
		} `xml:"author"`
		DOI     string `xml:"doi"`
		Comment string `xml:"comment"`
	} `xml:"entry"`
}

func (arxivSiteTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if m := arxivIDExtractRe.FindStringSubmatch(ctx.URL); len(m) == 2 && ctx.Result.ArXivID == "" {
		ctx.Result.ArXivID = strings.TrimSpace(m[1])
	}
	if ctx.Result.Abstract != "" {
		ctx.Result.Abstract = strings.TrimSpace(strings.TrimPrefix(ctx.Result.Abstract, "Abstract:"))
	}
	if *ctx.PDFCandidate == "" && ctx.Result.ArXivID != "" {
		*ctx.PDFCandidate = "https://arxiv.org/pdf/" + ctx.Result.ArXivID
	}
	ctx.Result.Type = "preprint"
	ctx.Result.IsPreprint = true
}

func (arxivSiteTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	if ctx.BasePatch.Title != "" && len(ctx.BasePatch.Creators) > 0 && ctx.BasePatch.Abstract != "" {
		return Patch{}, "", false, "", false, nil
	}
	id := ctx.BasePatch.ArXivID
	if id == "" {
		if m := arxivIDExtractRe.FindStringSubmatch(ctx.PageURL); len(m) == 2 {
			id = m[1]
		}
	}
	if id == "" {
		return Patch{}, "", false, "", false, nil
	}
	apiURL := "https://export.arxiv.org/api/query?id_list=" + url.QueryEscape(id) + "&max_results=1"
	raw, _, status, err := ctx.DoRequest(ctx.Ctx, "GET", apiURL, map[string]string{"Accept": "application/atom+xml, application/xml"}, "")
	if err != nil || status < 200 || status >= 400 {
		return Patch{}, "", false, "", false, nil
	}
	var feed arxivAtomFeed
	if xml.Unmarshal(raw, &feed) != nil || len(feed.Entries) == 0 {
		return Patch{}, "", false, "", false, nil
	}
	e := feed.Entries[0]
	p := ctx.BasePatch
	p.Source = "site:" + ctx.Spec.ID
	p.Type = "preprint"
	p.IsPreprint = true
	p.ArXivID = id
	if t := cleanText(e.Title); t != "" {
		p.Title = t
	}
	if abs := cleanText(e.Summary); abs != "" {
		p.Abstract = abs
	}
	if len(e.Authors) > 0 {
		var crs []model.Creator
		for _, a := range e.Authors {
			if cr := cleanZoteroAuthor(a.Name, "author", false); cr.Family != "" || cr.Literal != "" {
				crs = append(crs, cr)
			}
		}
		if len(crs) > 0 {
			p.Creators = crs
		}
	}
	if e.DOI != "" {
		p.DOI = normalizeSiteDOI(e.DOI)
	}
	if e.Published != "" {
		if d, y := normalizeZoteroDate(e.Published); d != "" {
			p.Date = d
			p.Year = y
		}
	}
	pdf := ctx.BasePDF
	if pdf == "" {
		pdf = "https://arxiv.org/pdf/" + id
	}
	return p, pdf, true, model.OAEvidenceArXiv, true, nil
}

// --- 11. PubMed & PubMed Central ---

type pubmedTranslator struct{}

var (
	pubmedDigitsRe = regexp.MustCompile(`^\d+$`)
	pubmedPathIDRe = regexp.MustCompile(`/(\d+)(?:/|$)`)
	pmcIDRe        = regexp.MustCompile(`(?i)\b(PMC\d+)\b`)
)

func isPMCHostOrPath(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "pmc.ncbi.nlm.nih.gov" || (strings.Contains(h, "ncbi.nlm.nih.gov") && strings.HasPrefix(strings.ToLower(u.Path), "/pmc"))
}

func (pubmedTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if ctx.Result.Title == "" {
		if t := domText(domQueryFirst(ctx.Doc, "h1.heading-title, h1.content-title, h1")); t != "" {
			ctx.Result.Title = cleanText(t)
		}
	}
	if len(ctx.Result.Creators) == 0 {
		for _, a := range domQueryAll(ctx.Doc, `.authors-list a.full-name, .contrib-group a.contrib-name`) {
			if cr := cleanZoteroAuthor(domText(a), "author", false); cr.Family != "" || cr.Literal != "" {
				ctx.Result.Creators = append(ctx.Result.Creators, cr)
			}
		}
	}
	if ctx.Result.Abstract == "" {
		var paras []string
		// Structured PMC sections (<section class="abstract"> -> <section><h3>Title</h3><p>...</p></section>)
		for _, sec := range domQueryAll(ctx.Doc, `section.abstract section, div.abstract section`) {
			heading := cleanText(domText(domQueryFirst(sec, "h3, h4")))
			var secParas []string
			for _, p := range domQueryAll(sec, "p") {
				if t := cleanText(domText(p)); t != "" {
					secParas = append(secParas, t)
				}
			}
			if len(secParas) > 0 {
				body := strings.Join(secParas, "\n")
				if heading != "" {
					paras = append(paras, heading+"\n"+body)
				} else {
					paras = append(paras, body)
				}
			}
		}
		if len(paras) == 0 {
			for _, p := range domQueryAll(ctx.Doc, `#eng-abstract p, section.abstract p, div.abstract-content p, div.abstr p`) {
				if t := cleanText(domText(p)); t != "" {
					paras = append(paras, t)
				}
			}
		}
		if len(paras) > 0 {
			ctx.Result.Abstract = strings.Join(paras, "\n\n")
		}
	}
	if ctx.Result.PMID == "" {
		uid := domAttr(domQueryFirst(ctx.Doc, `meta[name="ncbi_uidlist"], meta[name="ncbi_article_id"], meta[name="uid"]`), "content")
		if uid == "" {
			uid = domAttr(domQueryFirst(ctx.Doc, `input#absid`), "value")
		}
		if uid == "" {
			if canon := domAttr(domQueryFirst(ctx.Doc, `link[rel="canonical"]`), "href"); canon != "" {
				if m := pubmedPathIDRe.FindStringSubmatch(canon); len(m) == 2 {
					uid = m[1]
				}
			}
		}
		if uid == "" {
			if m := pubmedPathIDRe.FindStringSubmatch(ctx.URL); len(m) == 2 {
				uid = m[1]
			}
		}
		if pubmedDigitsRe.MatchString(strings.TrimSpace(uid)) {
			ctx.Result.PMID = strings.TrimSpace(uid)
		}
	}
	if isPMCHostOrPath(ctx.URL) {
		pmcid := ""
		if m := pmcIDRe.FindStringSubmatch(ctx.URL); len(m) == 2 {
			pmcid = strings.ToUpper(m[1])
		} else if canon := domAttr(domQueryFirst(ctx.Doc, `link[rel="canonical"]`), "href"); canon != "" {
			if m := pmcIDRe.FindStringSubmatch(canon); len(m) == 2 {
				pmcid = strings.ToUpper(m[1])
			}
		}
		if *ctx.PDFCandidate == "" {
			for _, sel := range []string{
				`td.format-menu a[href*=".pdf"]`,
				`div.format-menu a[href*=".pdf"]`,
				`aside#jr-alt-p a[href*=".pdf"]`,
				`li.pdf-link a[href]`,
				`a[data-ga-label*="pdf_download"]`,
			} {
				if href := domAttr(domQueryFirst(ctx.Doc, sel), "href"); href != "" {
					*ctx.PDFCandidate = resolveAbsoluteURL(ctx.URL, href)
					break
				}
			}
		}
		if *ctx.PDFCandidate == "" && pmcid != "" {
			*ctx.PDFCandidate = "https://pmc.ncbi.nlm.nih.gov/articles/" + pmcid + "/pdf"
		}
		if *ctx.PDFCandidate != "" {
			*ctx.IsExplicitOA = true
			*ctx.OACriterion = model.OAEvidenceEuropePMCOpenAccess
		}
	}
}

type pubmedArticleXML struct {
	Articles []struct {
		MedlineCitation struct {
			PMID    string `xml:"PMID"`
			Article struct {
				Journal struct {
					ISSN         string `xml:"ISSN"`
					Title        string `xml:"Title"`
					ISOAbbrev    string `xml:"ISOAbbreviation"`
					JournalIssue struct {
						Volume  string `xml:"Volume"`
						Issue   string `xml:"Issue"`
						PubDate struct {
							Year  string `xml:"Year"`
							Month string `xml:"Month"`
							Day   string `xml:"Day"`
						} `xml:"PubDate"`
					} `xml:"JournalIssue"`
				} `xml:"Journal"`
				ArticleTitle string `xml:"ArticleTitle"`
				Pagination   struct {
					MedlinePgn string `xml:"MedlinePgn"`
				} `xml:"Pagination"`
				Abstract struct {
					Texts []struct {
						Label string `xml:"Label,attr"`
						Text  string `xml:",chardata"`
					} `xml:"AbstractText"`
				} `xml:"Abstract"`
				AuthorList struct {
					Authors []struct {
						LastName       string `xml:"LastName"`
						ForeName       string `xml:"ForeName"`
						Initials       string `xml:"Initials"`
						CollectiveName string `xml:"CollectiveName"`
					} `xml:"Author"`
				} `xml:"AuthorList"`
			} `xml:"Article"`
		} `xml:"MedlineCitation"`
		PubmedData struct {
			ArticleIDList struct {
				IDs []struct {
					Type  string `xml:"IdType,attr"`
					Value string `xml:",chardata"`
				} `xml:"ArticleId"`
			} `xml:"ArticleIdList"`
		} `xml:"PubmedData"`
	} `xml:"PubmedArticle"`
}

func (pubmedTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	pmid := strings.TrimSpace(ctx.BasePatch.PMID)
	pmcid := ""
	if m := pmcIDRe.FindStringSubmatch(ctx.PageURL); len(m) == 2 {
		pmcid = strings.ToUpper(m[1])
	} else if canon := domAttr(domQueryFirst(ctx.Doc, `link[rel="canonical"]`), "href"); canon != "" {
		if m := pmcIDRe.FindStringSubmatch(canon); len(m) == 2 {
			pmcid = strings.ToUpper(m[1])
		}
	}
	if pmid == "" && !isPMCHostOrPath(ctx.PageURL) {
		return Patch{}, "", false, "", false, nil
	}
	if pmid == "" && pmcid == "" {
		return Patch{}, "", false, "", false, nil
	}
	if pmid != "" {
		eutilsURL := "https://eutils.ncbi.nlm.nih.gov/entrez/eutils/efetch.fcgi?db=PubMed&retmode=xml&rettype=citation&id=" + url.QueryEscape(pmid)
		raw, _, status, err := ctx.DoRequest(ctx.Ctx, "GET", eutilsURL, map[string]string{"Accept": "application/xml, text/xml"}, "")
		if err != nil || status < 200 || status >= 400 || len(raw) == 0 {
			return Patch{}, "", false, "", false, nil
		}
		p, ok := parsePubMedArticleXML(raw, ctx.BasePatch, "site:"+ctx.Spec.ID)
		if !ok {
			return Patch{}, "", false, "", false, nil
		}
		return p, ctx.BasePDF, ctx.IsExplicitOA, ctx.OACriterion, true, nil
	}
	eutilsURL := "https://eutils.ncbi.nlm.nih.gov/entrez/eutils/efetch.fcgi?db=pmc&retmode=xml&id=" + url.QueryEscape(pmcid)
	raw, _, status, err := ctx.DoRequest(ctx.Ctx, "GET", eutilsURL, map[string]string{"Accept": "application/xml, text/xml"}, "")
	if err != nil || status < 200 || status >= 400 || len(raw) == 0 {
		return Patch{}, "", false, "", false, nil
	}
	p, ok := parsePMCJATSArticleXML(raw, ctx.BasePatch, "site:"+ctx.Spec.ID)
	if !ok {
		return Patch{}, "", false, "", false, nil
	}
	pdf := ctx.BasePDF
	if pdf == "" {
		pdf = "https://pmc.ncbi.nlm.nih.gov/articles/" + pmcid + "/pdf"
	}
	return p, pdf, true, model.OAEvidenceEuropePMCOpenAccess, true, nil
}

func parsePubMedArticleXML(raw []byte, base Patch, source string) (Patch, bool) {
	var set pubmedArticleXML
	if xml.Unmarshal(raw, &set) != nil || len(set.Articles) == 0 {
		return Patch{}, false
	}
	art := set.Articles[0].MedlineCitation.Article
	p := base
	p.Source = source
	p.Type = "article"
	if t := cleanText(cleanHTMLTags(art.ArticleTitle)); t != "" {
		p.Title = strings.TrimSuffix(t, ".")
	}
	if len(art.AuthorList.Authors) > 0 {
		var crs []model.Creator
		for _, a := range art.AuthorList.Authors {
			if a.CollectiveName != "" {
				crs = append(crs, model.Creator{Role: "author", Literal: cleanText(a.CollectiveName)})
			} else if a.LastName != "" {
				given := cleanText(a.ForeName)
				if given == "" {
					given = cleanText(a.Initials)
				}
				crs = append(crs, model.Creator{Role: "author", Given: given, Family: cleanText(a.LastName)})
			}
		}
		if len(crs) > 0 {
			p.Creators = crs
		}
	}
	if art.Journal.Title != "" {
		p.Venue = cleanText(art.Journal.Title)
	}
	if art.Journal.ISOAbbrev != "" {
		p.VenueShort = cleanText(art.Journal.ISOAbbrev)
	}
	if art.Journal.ISSN != "" {
		setPatchExtraString(&p, "issn", cleanISSN(art.Journal.ISSN))
	}
	if art.Journal.JournalIssue.Volume != "" {
		p.Volume = strings.TrimSpace(art.Journal.JournalIssue.Volume)
	}
	if art.Journal.JournalIssue.Issue != "" {
		p.Issue = strings.TrimSpace(art.Journal.JournalIssue.Issue)
	}
	if art.Pagination.MedlinePgn != "" {
		p.Pages = strings.TrimSpace(art.Pagination.MedlinePgn)
	}
	pd := art.Journal.JournalIssue.PubDate
	if pd.Year != "" {
		dateRaw := strings.TrimSpace(pd.Year + " " + pd.Month + " " + pd.Day)
		if iso, yr := normalizeZoteroDate(dateRaw); iso != "" {
			p.Date = iso
			p.Year = yr
		}
	}
	if len(art.Abstract.Texts) > 0 {
		var parts []string
		for _, ab := range art.Abstract.Texts {
			txt := cleanText(ab.Text)
			if txt == "" {
				continue
			}
			if ab.Label != "" {
				txt = ab.Label + ": " + txt
			}
			parts = append(parts, txt)
		}
		if len(parts) > 0 {
			p.Abstract = strings.Join(parts, "\n")
		}
	}
	for _, idObj := range set.Articles[0].PubmedData.ArticleIDList.IDs {
		if strings.EqualFold(idObj.Type, "doi") {
			p.DOI = normalizeSiteDOI(idObj.Value)
		} else if strings.EqualFold(idObj.Type, "pubmed") && p.PMID == "" {
			p.PMID = strings.TrimSpace(idObj.Value)
		}
	}
	return p, true
}

type pmcArticleSetXML struct {
	Articles []struct {
		Front struct {
			JournalMeta struct {
				JournalIDs []struct {
					Type  string `xml:"journal-id-type,attr"`
					Value string `xml:",chardata"`
				} `xml:"journal-id"`
				JournalTitleGroup struct {
					JournalTitle string `xml:"journal-title"`
				} `xml:"journal-title-group"`
				JournalTitle string `xml:"journal-title"`
				ISSNs        []struct {
					PubType string `xml:"pub-type,attr"`
					Value   string `xml:",chardata"`
				} `xml:"issn"`
			} `xml:"journal-meta"`
			ArticleMeta struct {
				ArticleIDs []struct {
					PubIDType string `xml:"pub-id-type,attr"`
					Value     string `xml:",chardata"`
				} `xml:"article-id"`
				TitleGroup struct {
					ArticleTitle string `xml:"article-title"`
				} `xml:"title-group"`
				ContribGroup struct {
					Contribs []struct {
						ContribType string `xml:"contrib-type,attr"`
						Name        struct {
							Surname    string `xml:"surname"`
							GivenNames string `xml:"given-names"`
						} `xml:"name"`
						Collab string `xml:"collab"`
					} `xml:"contrib"`
				} `xml:"contrib-group"`
				PubDates []struct {
					PubType string `xml:"pub-type,attr"`
					Year    string `xml:"year"`
					Month   string `xml:"month"`
					Day     string `xml:"day"`
				} `xml:"pub-date"`
				Volume      string `xml:"volume"`
				Issue       string `xml:"issue"`
				FPage       string `xml:"fpage"`
				LPage       string `xml:"lpage"`
				ElocationID string `xml:"elocation-id"`
				Abstract    struct {
					Paras    []string `xml:"p"`
					Sections []struct {
						Title string   `xml:"title"`
						Paras []string `xml:"p"`
					} `xml:"sec"`
				} `xml:"abstract"`
			} `xml:"article-meta"`
		} `xml:"front"`
	} `xml:"article"`
}

var pmcXRefRe = regexp.MustCompile(`<xref\b[^>]*>[\s\S]*?</xref>`)

func parsePMCJATSArticleXML(raw []byte, base Patch, source string) (Patch, bool) {
	cleaned := pmcXRefRe.ReplaceAllString(string(raw), "")
	var set pmcArticleSetXML
	if xml.Unmarshal([]byte(cleaned), &set) != nil || len(set.Articles) == 0 {
		return Patch{}, false
	}
	art := set.Articles[0]
	jm := art.Front.JournalMeta
	am := art.Front.ArticleMeta
	p := base
	p.Source = source
	p.Type = "article"

	if t := cleanText(cleanHTMLTags(am.TitleGroup.ArticleTitle)); t != "" {
		p.Title = t
	}
	if jm.JournalTitleGroup.JournalTitle != "" {
		p.Venue = cleanText(jm.JournalTitleGroup.JournalTitle)
	} else if jm.JournalTitle != "" {
		p.Venue = cleanText(jm.JournalTitle)
	}
	for _, jid := range jm.JournalIDs {
		if jid.Type == "nlm-ta" && cleanText(jid.Value) != "" {
			p.VenueShort = cleanText(jid.Value)
			break
		}
	}
	for _, issn := range jm.ISSNs {
		if issn.PubType == "ppub" {
			if c := cleanISSN(issn.Value); c != "" {
				setPatchExtraString(&p, "issn", c)
				break
			}
		}
	}
	if getPatchExtraString(&p, "issn") == "" {
		for _, issn := range jm.ISSNs {
			if c := cleanISSN(issn.Value); c != "" {
				setPatchExtraString(&p, "issn", c)
				break
			}
		}
	}
	for _, aid := range am.ArticleIDs {
		switch aid.PubIDType {
		case "doi":
			if d := normalizeSiteDOI(aid.Value); d != "" {
				p.DOI = d
			}
		case "pmid":
			if v := strings.TrimSpace(aid.Value); v != "" {
				p.PMID = v
			}
		case "pmcid":
			if v := strings.TrimSpace(aid.Value); v != "" {
				setPatchExtraString(&p, "pmcid", v)
			}
		}
	}
	if v := strings.TrimSpace(am.Volume); v != "" {
		p.Volume = v
	}
	if i := strings.TrimSpace(am.Issue); i != "" {
		p.Issue = i
	}
	fp, lp := strings.TrimSpace(am.FPage), strings.TrimSpace(am.LPage)
	if fp != "" && lp != "" && fp != lp {
		p.Pages = fp + "-" + lp
	} else if fp != "" {
		p.Pages = fp
	} else if eloc := strings.TrimSpace(am.ElocationID); eloc != "" {
		p.Pages = eloc
	}
	// Prefer ppub, fall back to epub.
	for _, wantType := range []string{"ppub", "epub"} {
		chosen := false
		for _, pd := range am.PubDates {
			if pd.PubType == wantType && pd.Year != "" {
				dateRaw := strings.TrimSpace(pd.Year + " " + pd.Month + " " + pd.Day)
				if iso, yr := normalizeZoteroDate(dateRaw); iso != "" {
					p.Date = iso
					p.Year = yr
					chosen = true
					break
				}
			}
		}
		if chosen {
			break
		}
	}
	var crs []model.Creator
	for _, c := range am.ContribGroup.Contribs {
		if c.ContribType != "author" && c.ContribType != "" {
			continue
		}
		if cleanText(c.Collab) != "" {
			crs = append(crs, model.Creator{Role: "author", Literal: cleanText(c.Collab)})
			continue
		}
		if c.Name.Surname != "" || c.Name.GivenNames != "" {
			crs = append(crs, model.Creator{
				Role:   "author",
				Family: cleanText(c.Name.Surname),
				Given:  cleanText(c.Name.GivenNames),
			})
		}
	}
	if len(crs) > 0 {
		p.Creators = crs
	}
	if len(am.Abstract.Paras) > 0 {
		var parts []string
		for _, pr := range am.Abstract.Paras {
			if t := cleanText(cleanHTMLTags(pr)); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			p.Abstract = strings.Join(parts, "\n\n")
		}
	} else if len(am.Abstract.Sections) > 0 {
		var parts []string
		for _, sec := range am.Abstract.Sections {
			var secParas []string
			for _, pr := range sec.Paras {
				if t := cleanText(cleanHTMLTags(pr)); t != "" {
					secParas = append(secParas, t)
				}
			}
			if len(secParas) > 0 {
				body := strings.Join(secParas, "\n")
				if t := cleanText(sec.Title); t != "" {
					parts = append(parts, t+"\n"+body)
				} else {
					parts = append(parts, body)
				}
			}
		}
		if len(parts) > 0 {
			p.Abstract = strings.Join(parts, "\n\n")
		}
	}
	if p.Title == "" && p.DOI == "" && len(p.Creators) == 0 {
		return Patch{}, false
	}
	return p, true
}

// --- 12. OpenReview ---

type openReviewTranslator struct{}

var openReviewIDRe = regexp.MustCompile(`[?&]id=([A-Za-z0-9_\-]+)`)

func (openReviewTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if nextEl := domQueryFirst(ctx.Doc, "script#__NEXT_DATA__"); nextEl != nil {
		var next struct {
			Props struct {
				PageProps struct {
					ForumNote struct {
						ID      string `json:"id"`
						Content struct {
							Title    json.RawMessage `json:"title"`
							Authors  json.RawMessage `json:"authors"`
							Abstract json.RawMessage `json:"abstract"`
							Venue    json.RawMessage `json:"venue"`
							PDF      json.RawMessage `json:"pdf"`
							BibTeX   json.RawMessage `json:"_bibtex"`
						} `json:"content"`
					} `json:"forumNote"`
				} `json:"pageProps"`
			} `json:"props"`
		}
		if json.Unmarshal([]byte(domText(nextEl)), &next) == nil {
			fn := next.Props.PageProps.ForumNote
			if bib := unwrapORValue(fn.Content.BibTeX); bib != "" {
				if p, ok := parseBibTeXPayload(bib, "site:"+ctx.Spec.ID); ok {
					*ctx.Result = mergeSitePatches(*ctx.Result, p)
				}
			}
			if ctx.Result.Title == "" {
				if t := unwrapORValue(fn.Content.Title); t != "" {
					ctx.Result.Title = cleanText(t)
				}
			}
			if ctx.Result.Abstract == "" {
				if abs := unwrapORValue(fn.Content.Abstract); abs != "" {
					ctx.Result.Abstract = cleanText(abs)
				}
			}
			if ctx.Result.Venue == "" {
				if v := unwrapORValue(fn.Content.Venue); v != "" {
					ctx.Result.Venue = cleanText(v)
				}
			}
			if len(ctx.Result.Creators) == 0 {
				for _, a := range unwrapORStringSlice(fn.Content.Authors) {
					if cr := cleanZoteroAuthor(a, "author", strings.Contains(a, ",")); cr.Family != "" || cr.Literal != "" {
						ctx.Result.Creators = append(ctx.Result.Creators, cr)
					}
				}
			}
			if *ctx.PDFCandidate == "" {
				if pdf := unwrapORValue(fn.Content.PDF); pdf != "" {
					*ctx.PDFCandidate = resolveAbsoluteURL(ctx.URL, pdf)
				} else if fn.ID != "" {
					*ctx.PDFCandidate = "https://openreview.net/pdf?id=" + fn.ID
				}
			}
		}
	}
	if *ctx.PDFCandidate == "" {
		if m := openReviewIDRe.FindStringSubmatch(ctx.URL); len(m) == 2 {
			*ctx.PDFCandidate = "https://openreview.net/pdf?id=" + m[1]
		}
	}
	if ctx.Result.Venue != "" {
		ctx.Result.Type = "conference"
	}
}

func unwrapORValue(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var wrapped struct {
		Value string `json:"value"`
	}
	if json.Unmarshal(raw, &wrapped) == nil {
		return wrapped.Value
	}
	return ""
}

func unwrapORStringSlice(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var direct []string
	if json.Unmarshal(raw, &direct) == nil {
		return direct
	}
	var wrapped struct {
		Value []string `json:"value"`
	}
	if json.Unmarshal(raw, &wrapped) == nil {
		return wrapped.Value
	}
	return nil
}

func (openReviewTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	return Patch{}, "", false, "", false, nil
}

// --- 13. Semantic Scholar ---

type semanticScholarTranslator struct{}

func (semanticScholarTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if bibPre := domQueryFirst(ctx.Doc, "pre.bibtex-citation"); bibPre != nil {
		if p, ok := parseBibTeXPayload(domText(bibPre), "site:"+ctx.Spec.ID); ok {
			*ctx.Result = mergeSitePatches(*ctx.Result, p)
		}
	}
	if schemaEl := domQueryFirst(ctx.Doc, "script.schema-data"); schemaEl != nil {
		var root map[string]any
		if json.Unmarshal([]byte(domText(schemaEl)), &root) == nil {
			if graph, ok := root["@graph"].([]any); ok && len(graph) > 1 {
				if arr, ok := graph[1].([]any); ok && len(arr) > 0 {
					if art, ok := arr[0].(map[string]any); ok {
						if name, ok := art["name"].(string); ok && ctx.Result.Title == "" {
							ctx.Result.Title = cleanText(name)
						}
						if abs, ok := art["abstract"].(string); ok && abs != "" {
							if about, ok := art["about"].(string); ok && about != "" && strings.HasPrefix(abs, about) {
								abs = strings.TrimSpace(abs[len(about):])
							}
							if ctx.Result.Abstract == "" {
								ctx.Result.Abstract = cleanText(abs)
							}
						}
						if ctx.Result.Venue == "" {
							if pub, ok := art["publication"].(string); ok && pub != "" {
								ctx.Result.Venue = cleanText(pub)
							} else if pubObj, ok := art["publisher"].(map[string]any); ok {
								if pn, ok := pubObj["name"].(string); ok && pn != "" {
									ctx.Result.Venue = cleanText(pn)
								}
							}
						}
						if len(ctx.Result.Creators) == 0 {
							if auths, ok := art["author"].([]any); ok {
								for _, item := range auths {
									if m, ok := item.(map[string]any); ok {
										if n, ok := m["name"].(string); ok && cleanText(n) != "" {
											if cr := cleanZoteroAuthor(n, "author", strings.Contains(n, ",")); cr.Family != "" || cr.Literal != "" {
												ctx.Result.Creators = append(ctx.Result.Creators, cr)
											}
										}
									}
								}
							}
						}
						if dp, ok := art["datePublished"].(string); ok && ctx.Result.Date == "" {
							if d, y := normalizeZoteroDate(dp); d != "" {
								ctx.Result.Date = d
								ctx.Result.Year = y
							}
						}
						if sameAs, ok := art["sameAs"].(string); ok && ctx.Result.DOI == "" {
							if u, err := url.QueryUnescape(sameAs); err == nil {
								sameAs = u
							}
							ctx.Result.DOI = normalizeSiteDOI(sameAs)
						}
						if me, ok := art["mainEntity"].(string); ok && *ctx.PDFCandidate == "" {
							if strings.Contains(me, "pdfs.semanticscholar.org") || strings.Contains(strings.ToLower(me), ".pdf") {
								*ctx.PDFCandidate = me
							}
						}
					}
				}
			}
		}
	}
}

func (semanticScholarTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	return Patch{}, "", false, "", false, nil
}

// --- 14. Oxford Academic / OUP ---

type oxfordTranslator struct{}

var (
	oupSalutationRe  = regexp.MustCompile(`^(?:Prof|Dr)\.?\s+`)
	silverchairJORe  = regexp.MustCompile(`(?m)^JO(\s+-)`)
	silverchairCitRe = regexp.MustCompile(`resourceId=(\d+)[^"']*resourceType=(\d+)`)
	silverchair1PgRe = regexp.MustCompile(`^([^-]+)-([^-]+)$`)
)

func (oxfordTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if strings.Contains(ctx.URL, "/chapter/") || strings.Contains(ctx.URL, "/chapter-abstract/") {
		ctx.Result.Type = "chapter"
		if ct := cleanText(domText(domQueryFirst(ctx.Doc, `.chapter-title-without-label`))); ct != "" && ctx.Result.Title == "" {
			ctx.Result.Title = ct
		}
	}
	if titleEl := domQueryFirst(ctx.Doc, ".product_biblio_title"); titleEl != nil {
		ctx.Result.Type = "book"
		t := cleanText(domText(titleEl))
		if sub := domText(domQueryFirst(ctx.Doc, ".product_biblio_strapline")); sub != "" {
			t += ": " + cleanText(sub)
		}
		if ctx.Result.Title == "" {
			ctx.Result.Title = t
		}
		role := "author"
		if strings.Contains(domText(domQueryFirst(ctx.Doc, "#content h3.product_biblio_author")), "Edited by") {
			role = "editor"
		}
		if len(ctx.Result.Creators) == 0 {
			for _, b := range domQueryAll(ctx.Doc, "#content h3.product_biblio_author b") {
				name := oupSalutationRe.ReplaceAllString(cleanText(domText(b)), "")
				if cr := cleanZoteroAuthor(name, role, false); cr.Family != "" || cr.Literal != "" {
					ctx.Result.Creators = append(ctx.Result.Creators, cr)
				}
			}
		}
		for _, p := range domQueryAll(ctx.Doc, ".product_sidebar p") {
			txt := cleanText(domText(p))
			if strings.HasPrefix(txt, "Published:") && ctx.Result.Date == "" {
				if d, y := normalizeZoteroDate(strings.TrimPrefix(txt, "Published:")); d != "" {
					ctx.Result.Date = d
					ctx.Result.Year = y
				}
			} else if strings.HasPrefix(txt, "ISBN:") && getPatchExtraString(ctx.Result, "isbn") == "" {
				setPatchExtraString(ctx.Result, "isbn", cleanISBN(strings.TrimPrefix(txt, "ISBN:")))
			}
		}
		return
	}
	if ctx.Result.Abstract == "" {
		if abs := domText(domQueryFirst(ctx.Doc, "section.abstract p, div.abstract-content p")); abs != "" {
			ctx.Result.Abstract = cleanText(abs)
		}
	}
	if *ctx.PDFCandidate == "" {
		if href := domAttr(domQueryFirst(ctx.Doc, "a.article-pdfLink"), "href"); href != "" {
			*ctx.PDFCandidate = resolveAbsoluteURL(ctx.URL, href)
		} else if href := domAttr(domQueryFirst(ctx.Doc, "a#pdf-link"), "data-article-url"); href != "" {
			*ctx.PDFCandidate = resolveAbsoluteURL(ctx.URL, href)
		}
	}
}

func (oxfordTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	if !strings.Contains(strings.ToLower(ctx.PageURL), "academic.oup.com") {
		return Patch{}, "", false, "", false, nil
	}
	risURL := ""
	for _, a := range domQueryAll(ctx.Doc, `a[href*="/Citation/Download"]`) {
		if href := domAttr(a, "href"); href != "" {
			risURL = resolveAbsoluteURL(ctx.PageURL, href)
			break
		}
	}
	if risURL == "" {
		resID := domAttr(domQueryFirst(ctx.Doc, `.citation-download-wrap input[name="resourceId"]`), "value")
		if resID == "" {
			resID = domAttr(domQueryFirst(ctx.Doc, `a[data-article-id]`), "data-article-id")
		}
		if resID == "" {
			resID = domAttr(domQueryFirst(ctx.Doc, `[data-resource-id]`), "data-resource-id")
		}
		resType := domAttr(domQueryFirst(ctx.Doc, `.citation-download-wrap input[name="resourceType"]`), "value")
		if resType == "" {
			if ctx.BasePatch.Type == "chapter" {
				resType = "5"
			} else {
				resType = "3"
			}
		}
		if resID != "" {
			risURL = resolveAbsoluteURL(ctx.PageURL, "/Citation/Download?resourceId="+url.QueryEscape(resID)+"&resourceType="+url.QueryEscape(resType)+"&citationFormat=0")
		} else if m := silverchairCitRe.FindStringSubmatch(ctx.RawHTML); len(m) == 3 {
			risURL = resolveAbsoluteURL(ctx.PageURL, "/Citation/Download?resourceId="+m[1]+"&resourceType="+m[2]+"&citationFormat=0")
		}
	}
	if risURL == "" {
		return Patch{}, "", false, "", false, nil
	}
	raw, _, status, err := ctx.DoRequest(ctx.Ctx, "GET", risURL, map[string]string{
		"Accept": "application/x-research-info-systems, text/plain",
	}, "")
	if err != nil || status < 200 || status >= 400 {
		return Patch{}, "", false, "", false, nil
	}
	text := string(raw)
	if strings.Contains(text, "unusual traffic") {
		return Patch{}, "", false, "", false, nil
	}
	text = silverchairJORe.ReplaceAllString(text, "T2$1")
	p, ok := parseRISPayload(text, "site:"+ctx.Spec.ID)
	if !ok {
		return Patch{}, "", false, "", false, nil
	}
	if m := silverchair1PgRe.FindStringSubmatch(strings.TrimSpace(p.Pages)); len(m) == 3 && m[1] == m[2] {
		p.Pages = m[1]
	}
	if ctx.BasePatch.Type == "chapter" {
		p.Type = "chapter"
		if ct := cleanText(domText(domQueryFirst(ctx.Doc, `.chapter-title-without-label`))); ct != "" {
			p.Title = ct
		}
	}
	if issueDateStr := cleanText(domText(domQueryFirst(ctx.Doc, `.ii-pub-date`))); issueDateStr != "" {
		if issueISO, issueYr := normalizeZoteroDate(issueDateStr); issueISO != "" &&
			(p.Date == "" ||
				strings.HasPrefix(issueISO, p.Date+"-") ||
				(issueISO < p.Date && !strings.HasPrefix(p.Date, issueISO))) {
			p.Date = issueISO
			p.Year = issueYr
		}
	}
	return mergeSitePatches(ctx.BasePatch, p), ctx.BasePDF, ctx.IsExplicitOA, ctx.OACriterion, true, nil
}

// --- 15. Institute of Physics (IOP) ---

type iopTranslator struct{}

var iopTrimMetaRe = regexp.MustCompile(`(/meta)?([#?].+)?$`)

func (iopTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if ctx.Result.Publisher == "" {
		ctx.Result.Publisher = "IOP Publishing"
	}
	if ctx.Result.Abstract == "" {
		if absEl := domQueryFirst(ctx.Doc, `div.wd-jnl-art-abstract, div.article-abstract div.article-text`); absEl != nil {
			var paras []string
			for _, p := range domQueryAll(absEl, "p") {
				if t := cleanText(domText(p)); t != "" {
					paras = append(paras, t)
				}
			}
			if len(paras) > 0 {
				ctx.Result.Abstract = strings.Join(paras, "\n")
			} else if t := cleanText(domText(absEl)); t != "" {
				ctx.Result.Abstract = t
			}
		}
	}
	if *ctx.PDFCandidate == "" && !strings.Contains(ctx.URL, "/pdf") {
		base := iopTrimMetaRe.ReplaceAllString(ctx.URL, "")
		*ctx.PDFCandidate = base + "/pdf"
	}
}

func (iopTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	if a := domQueryFirst(ctx.Doc, `a.btn-cit-abs-bib[href]`); a != nil {
		if bibURL := resolveAbsoluteURL(ctx.PageURL, domAttr(a, "href")); bibURL != "" {
			if p, ok := fetchAndParseBibTeX(ctx, bibURL, map[string]string{"Accept": "application/x-bibtex, text/plain"}, nil); ok {
				return mergeSitePatches(ctx.BasePatch, p), ctx.BasePDF, ctx.IsExplicitOA, ctx.OACriterion, true, nil
			}
		}
	}
	return Patch{}, "", false, "", false, nil
}

// --- 16. MDPI ---

type mdpiTranslator struct{}

func (mdpiTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if getPatchExtraString(ctx.Result, "issn") == "" {
		if issn := cleanISSN(ctx.URL); issn != "" {
			setPatchExtraString(ctx.Result, "issn", issn)
		}
	}
	if authorsMeta := domAttr(domQueryFirst(ctx.Doc, `meta[name="citation_authors"]`), "content"); authorsMeta != "" {
		parts := strings.Split(authorsMeta, ";")
		for i, a := range parts {
			if i < len(ctx.Result.Creators) && ctx.Result.Creators[i].Family != "" && strings.Contains(a, ctx.Result.Creators[i].Family) {
				if cr := cleanZoteroAuthor(a, "author", true); cr.Family != "" || cr.Literal != "" {
					ctx.Result.Creators[i] = cr
				}
			}
		}
	}
	if ctx.Result.Title != "" {
		ctx.Result.Title = cleanText(html.UnescapeString(ctx.Result.Title))
	}
	if ctx.Result.Abstract != "" {
		ctx.Result.Abstract = cleanText(html.UnescapeString(ctx.Result.Abstract))
	}
}

func (mdpiTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	return Patch{}, "", false, "", false, nil
}

// --- 17. Frontiers ---

type frontiersTranslator struct{}

var frontiersDOIRe = regexp.MustCompile(`(10\.\d{4,}/[^/?#]+)`)

func (frontiersTranslator) EnhanceHTML(ctx *siteParseCtx) {
	// Per Frontiers.js:184, citation_firstpage is Frontiers' internal articleID, not a page number.
	ctx.Result.Pages = ""
	if ctx.Result.Abstract != "" {
		ctx.Result.Abstract = cleanText(cleanHTMLTags(strings.ReplaceAll(ctx.Result.Abstract, "<p>", "<br>")))
	}
	if ctx.Result.DOI == "" {
		if m := frontiersDOIRe.FindStringSubmatch(ctx.URL); len(m) == 2 {
			ctx.Result.DOI = normalizeSiteDOI(m[1])
		}
	}
	if *ctx.PDFCandidate == "" && ctx.Result.DOI != "" {
		*ctx.PDFCandidate = resolveAbsoluteURL(ctx.URL, "/articles/"+ctx.Result.DOI+"/pdf")
	}
}

func (frontiersTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	doi := ctx.BasePatch.DOI
	if doi == "" {
		if m := frontiersDOIRe.FindStringSubmatch(ctx.PageURL); len(m) == 2 {
			doi = normalizeSiteDOI(m[1])
		}
	}
	if doi == "" {
		return Patch{}, "", false, "", false, nil
	}
	bibURL := resolveAbsoluteURL(ctx.PageURL, "/articles/"+doi+"/bibTex")
	p, ok := fetchAndParseBibTeX(ctx, bibURL, map[string]string{"Accept": "application/x-bibtex, text/plain"}, nil)
	if !ok {
		return Patch{}, "", false, "", false, nil
	}
	pdf := ctx.BasePDF
	if pdf == "" {
		pdf = resolveAbsoluteURL(ctx.PageURL, "/articles/"+doi+"/pdf")
	}
	return mergeSitePatches(ctx.BasePatch, p), pdf, true, "site.frontiers_oa", true, nil
}

// --- 18. PLoS Journals ---

type plosTranslator struct{}

var (
	plosSpaceNewlineRe = regexp.MustCompile(`\s*\n\s*`)
	plosHostJournalRe  = regexp.MustCompile(`(?i)plos(one|ntds|compbiol|pathogens|genetics|medicine|biology)\.org`)
	plosPathJournalRe  = regexp.MustCompile(`/([^/]+)/article`)
)

func plosJournalSlug(rawURL string) string {
	if m := plosHostJournalRe.FindStringSubmatch(rawURL); len(m) == 2 {
		return "plos" + strings.ToLower(m[1])
	}
	if m := plosPathJournalRe.FindStringSubmatch(rawURL); len(m) == 2 && m[1] != "" {
		return m[1]
	}
	return "plosone"
}

func (plosTranslator) EnhanceHTML(ctx *siteParseCtx) {
	if ctx.Result.Abstract != "" {
		ctx.Result.Abstract = strings.TrimSpace(plosSpaceNewlineRe.ReplaceAllString(ctx.Result.Abstract, "\n"))
	}
	if *ctx.PDFCandidate == "" && ctx.Result.DOI != "" {
		slug := plosJournalSlug(ctx.URL)
		*ctx.PDFCandidate = resolveAbsoluteURL(ctx.URL, "/"+slug+"/article/file?id="+url.QueryEscape(ctx.Result.DOI)+"&type=printable")
	}
}

func (plosTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	return Patch{}, "", false, "", false, nil
}

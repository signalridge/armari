package sites

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

// --- 19. CNKI (中国知网) ---

type cnkiTranslator struct{}

var (
	cnkiDBCodeRe       = regexp.MustCompile(`[?&]dbcode=([A-Za-z]+)`)
	cnkiYearIssuePgRe  = regexp.MustCompile(`(\d{4})\s*[,年]?\s*(?:(\d+)\s*[（(]([^)）]+)[)）]|\([0]?(\d+)\))(?:\s*[:：]\s*([\d\-–—+]+))?`)
	cnkiYearOnlyRe     = regexp.MustCompile(`\b(19\d{2}|20\d{2})\b`)
	cnkiTrailingDigits = regexp.MustCompile(`[\s\d,]+$`)
	cnkiSummaryTailRe  = regexp.MustCompile(`\s*(?:更多\s*还原|AbstractFilter\([^)]*\)).*$`)
)

func (cnkiTranslator) EnhanceHTML(ctx *siteParseCtx) {
	dbcode := strings.ToUpper(strings.TrimSpace(domAttr(domQueryFirst(ctx.Doc, "#paramdbcode"), "value")))
	if dbcode == "" {
		if m := cnkiDBCodeRe.FindStringSubmatch(ctx.URL); len(m) == 2 {
			dbcode = strings.ToUpper(m[1])
		}
	}
	switch dbcode {
	case "CDFD", "CMFD", "CDMD", "DISSERTATION", "DISSERTATION-M", "DISSERTATION-D":
		ctx.Result.Type = "thesis"
	case "CPFD", "CIPD", "CONFERENCE", "CONFERENCE-C", "CONFERENCE-I":
		ctx.Result.Type = "conference"
	case "SNAD", "KJBG", "ACHIEVEMENTS", "SCPD", "SCOD", "CISD", "SCSF", "SCHF", "SCSD":
		ctx.Result.Type = "report"
	default:
		if ctx.Result.Type == "" {
			ctx.Result.Type = "article"
		}
	}

	// Title: div.wx-tit h1 excluding <span> badges ("网络首发", etc.)
	if h1 := domQueryFirst(ctx.Doc, "div.wx-tit h1, h1"); h1 != nil && ctx.Result.Title == "" {
		if t := cleanText(domTextExcluding(h1, "span")); t != "" {
			ctx.Result.Title = t
		}
	}

	// Authors: h3#authorpart span a, div.author span a, div.wx-tit h3.author
	if len(ctx.Result.Creators) == 0 {
		authorNodes := domQueryAll(ctx.Doc, "h3#authorpart span a, h3#authorpart span, div.author span a")
		seen := make(map[string]struct{})
		for _, a := range authorNodes {
			raw := cnkiTrailingDigits.ReplaceAllString(cleanText(domText(a)), "")
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			if _, ok := seen[raw]; ok {
				continue
			}
			seen[raw] = struct{}{}
			if cr := cleanZoteroAuthor(raw, "author", false); cr.Family != "" || cr.Literal != "" {
				ctx.Result.Creators = append(ctx.Result.Creators, cr)
			}
		}
	}

	// Abstract
	if ctx.Result.Abstract == "" {
		if absEl := domQueryFirst(ctx.Doc, "span#ChDivSummary, div#ChDivSummary, .abstract-text"); absEl != nil {
			abs := cleanText(domText(absEl))
			abs = strings.TrimPrefix(abs, "<正>")
			abs = cnkiSummaryTailRe.ReplaceAllString(abs, "")
			ctx.Result.Abstract = strings.TrimSpace(abs)
		}
	}

	// Keywords
	if len(getPatchExtraKeywords(ctx.Result)) == 0 {
		seenKW := make(map[string]struct{})
		for _, kw := range domQueryAll(ctx.Doc, "p.keywords a") {
			w := strings.TrimRight(cleanText(domText(kw)), ";；,，")
			if w == "" {
				continue
			}
			if _, ok := seenKW[w]; !ok {
				seenKW[w] = struct{}{}
				appendPatchKeyword(ctx.Result, w)
			}
		}
	}

	// Top tip (journal name + year(issue):pages)
	if tip := domQueryFirst(ctx.Doc, "div.top-tip"); tip != nil {
		if ctx.Result.Venue == "" {
			if jLink := domQueryFirst(tip, "a"); jLink != nil {
				ctx.Result.Venue = strings.TrimRight(cleanText(domText(jLink)), ". ")
			}
		}
		tipText := cleanText(domText(tip))
		if m := cnkiYearIssuePgRe.FindStringSubmatch(tipText); len(m) >= 2 {
			if ctx.Result.Date == "" && m[1] != "" {
				if d, y := normalizeZoteroDate(m[1]); d != "" {
					ctx.Result.Date = d
					ctx.Result.Year = y
				}
			}
			if ctx.Result.Volume == "" && m[2] != "" {
				ctx.Result.Volume = m[2]
			}
			iss := m[3]
			if iss == "" {
				iss = m[4]
			}
			if ctx.Result.Issue == "" && iss != "" {
				ctx.Result.Issue = strings.TrimLeft(iss, "0")
				if ctx.Result.Issue == "" {
					ctx.Result.Issue = iss
				}
			}
			if ctx.Result.Pages == "" && len(m) > 5 && m[5] != "" {
				ctx.Result.Pages = m[5]
			}
		}
	}

	// Labeled metadata rows (.top-space li or div.row)
	for _, row := range domQueryAll(ctx.Doc, "li.top-space, div.row") {
		label := cleanText(domText(domQueryFirst(row, "span.rowtit")))
		if label == "" {
			continue
		}
		valEl := domQueryFirst(row, "p")
		if valEl == nil {
			continue
		}
		val := cleanText(domText(valEl))
		switch {
		case strings.Contains(label, "DOI") && ctx.Result.DOI == "":
			ctx.Result.DOI = normalizeSiteDOI(val)
		case strings.Contains(label, "在线公开时间") && ctx.Result.Date == "":
			if d, y := normalizeZoteroDate(val); d != "" {
				ctx.Result.Date = d
				ctx.Result.Year = y
			}
		case strings.Contains(label, "页码") && ctx.Result.Pages == "":
			ctx.Result.Pages = val
		case strings.Contains(label, "刊名") && ctx.Result.Venue == "":
			ctx.Result.Venue = val
		case (strings.Contains(label, "授予单位") || strings.Contains(label, "学位授予单位")) && ctx.Result.Publisher == "":
			ctx.Result.Publisher = val
		case (strings.Contains(label, "会议名称") || strings.Contains(label, "会议录")) && ctx.Result.Venue == "":
			ctx.Result.Venue = val
		}
	}

	if ctx.Result.Language == "" && containsHanScript(ctx.Result.Title+ctx.Result.Abstract) {
		ctx.Result.Language = "zh-CN"
	}
}

func (cnkiTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	postPath := domAttr(domQueryFirst(ctx.Doc, "#export-url"), "value")
	exportID := domAttr(domQueryFirst(ctx.Doc, "#export-id"), "value")
	if postPath == "" || exportID == "" {
		return Patch{}, "", false, "", false, nil
	}
	postURL := resolveAbsoluteURL(ctx.PageURL, postPath)
	body := "filename=" + url.QueryEscape(exportID) + "&uniplatform=NZKPT&displaymode=GBTREFER%2Celearning%2CEndNote"
	raw, _, status, err := ctx.DoRequest(ctx.Ctx, "POST", postURL, map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Referer":      ctx.PageURL,
		"Accept":       "application/json",
	}, body)
	if err != nil || status < 200 || status >= 400 {
		return Patch{}, "", false, "", false, nil
	}
	var resp struct {
		Data []struct {
			Mode  string   `json:"mode"`
			Value []string `json:"value"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &resp) != nil || len(resp.Data) == 0 {
		return Patch{}, "", false, "", false, nil
	}
	// Prefer EndNote (%0/%T/%A/%J/%D/%V/%N/%P/%K/%X) or Refworks text if returned.
	var payloadText string
	for _, entry := range resp.Data {
		if len(entry.Value) > 0 && strings.TrimSpace(entry.Value[0]) != "" {
			if strings.Contains(strings.ToLower(entry.Mode), "endnote") || strings.Contains(entry.Value[0], "%T ") {
				payloadText = entry.Value[0]
				break
			}
			if payloadText == "" {
				payloadText = entry.Value[0]
			}
		}
	}
	if payloadText == "" {
		return Patch{}, "", false, "", false, nil
	}
	p, ok := parseCNKIEndNote(payloadText, "site:"+ctx.Spec.ID)
	if !ok {
		return Patch{}, "", false, "", false, nil
	}
	return mergeSitePatches(ctx.BasePatch, p), ctx.BasePDF, ctx.IsExplicitOA, ctx.OACriterion, true, nil
}

func parseCNKIEndNote(raw, source string) (Patch, bool) {
	cleaned := strings.ReplaceAll(raw, "<br>", "\n")
	cleaned = strings.ReplaceAll(cleaned, "<br/>", "\n")
	cleaned = strings.ReplaceAll(cleaned, "<br />", "\n")
	p := Patch{Source: source}
	for _, line := range strings.Split(cleaned, "\n") {
		line = strings.TrimSpace(line)
		if len(line) < 3 || line[0] != '%' {
			continue
		}
		tag := line[:2]
		val := strings.TrimSpace(line[2:])
		if val == "" {
			continue
		}
		switch tag {
		case "%0":
			switch strings.ToLower(val) {
			case "journal article":
				p.Type = "article"
			case "conference proceedings", "conference paper":
				p.Type = "conference"
			case "thesis":
				p.Type = "thesis"
			case "book":
				p.Type = "book"
			case "report", "patent", "standard":
				p.Type = "report"
			}
		case "%T":
			p.Title = cleanText(cleanHTMLTags(val))
		case "%A":
			if cr := cleanZoteroAuthor(val, "author", false); cr.Family != "" || cr.Literal != "" {
				p.Creators = append(p.Creators, cr)
			}
		case "%J", "%B":
			if p.Venue == "" {
				p.Venue = cleanText(val)
			}
		case "%I":
			if p.Publisher == "" {
				p.Publisher = cleanText(val)
			}
		case "%D":
			if d, y := normalizeZoteroDate(val); d != "" {
				p.Date = d
				p.Year = y
			}
		case "%V":
			p.Volume = val
		case "%N":
			p.Issue = val
		case "%P":
			p.Pages = val
		case "%@":
			if isbn := cleanISBN(val); isbn != "" {
				setPatchExtraString(&p, "isbn", isbn)
			} else if issn := cleanISSN(val); issn != "" {
				setPatchExtraString(&p, "issn", issn)
			}
		case "%R":
			p.DOI = normalizeSiteDOI(val)
		case "%K":
			for _, kw := range strings.Split(strings.ReplaceAll(val, "；", ";"), ";") {
				kw = strings.TrimSpace(kw)
				if kw != "" {
					appendPatchKeyword(&p, kw)
				}
			}
		case "%X":
			p.Abstract = cleanText(cleanHTMLTags(val))
		}
	}
	if p.Title == "" && len(p.Creators) == 0 && p.DOI == "" {
		return Patch{}, false
	}
	return p, true
}

// --- 20. Wanfang Data (万方数据) ---

type wanfangTranslator struct{}

var (
	wanfangPubInfoVolRe  = regexp.MustCompile(`,0*(\d+)\(`)
	wanfangPubInfoIssRe  = regexp.MustCompile(`\((.+?)\)`)
	wanfangPageRangeRe   = regexp.MustCompile(`\(([^)]+)\)`)
	wanfangLeadZeroNumRe = regexp.MustCompile(`\b0+(\d+)`)
	wanfangPathTypeIDRe  = regexp.MustCompile(`(?i)/(periodical|thesis|conference|patent|standards)/([^/?#]+)`)
)

func (wanfangTranslator) EnhanceHTML(ctx *siteParseCtx) {
	lowerURL := strings.ToLower(ctx.URL)
	var urlType, urlID string
	if m := wanfangPathTypeIDRe.FindStringSubmatch(ctx.URL); len(m) == 3 {
		urlType = strings.ToLower(m[1])
		urlID = m[2]
	}
	switch {
	case strings.Contains(lowerURL, "/thesis/"):
		ctx.Result.Type = "thesis"
	case strings.Contains(lowerURL, "/conference/"):
		ctx.Result.Type = "conference"
	case strings.Contains(lowerURL, "/patent/") || strings.Contains(lowerURL, "/nstr/") || strings.Contains(lowerURL, "/standards/"):
		ctx.Result.Type = "report"
	case strings.Contains(lowerURL, "/periodical/") && ctx.Result.Type == "":
		ctx.Result.Type = "article"
	}

	// Title: .detailTitleCN (excluding .miner icon), fallback .detailTitle / h1
	if ctx.Result.Title == "" {
		if tEl := domQueryFirst(ctx.Doc, ".detailTitleCN, .detailTitle .title, h1"); tEl != nil {
			if t := cleanText(domTextExcluding(tEl, ".miner", "i")); t != "" {
				ctx.Result.Title = t
			}
		}
	}
	if enTitle := cleanText(domText(domQueryFirst(ctx.Doc, ".detailTitleEN"))); enTitle != "" && getPatchExtraString(ctx.Result, "original_title") == "" {
		setPatchExtraString(ctx.Result, "original_title", enTitle)
	}

	// Authors: .author.detailTitle > .itemUrl > a, .author-list a, .info_right.author a
	if len(ctx.Result.Creators) == 0 {
		seen := make(map[string]struct{})
		for _, a := range domQueryAll(ctx.Doc, ".author.detailTitle > .itemUrl > a, .author.detailTitle .itemUrl a, .author-list a, .info_right.author a") {
			name := strings.TrimSpace(cnkiTrailingDigits.ReplaceAllString(cleanText(domText(a)), ""))
			if name == "" {
				continue
			}
			if _, ok := seen[name]; !ok {
				seen[name] = struct{}{}
				if cr := cleanZoteroAuthor(name, "author", false); cr.Family != "" || cr.Literal != "" {
					ctx.Result.Creators = append(ctx.Result.Creators, cr)
				}
			}
		}
		if ctx.Result.Type == "thesis" {
			for _, t := range domQueryAll(ctx.Doc, ".tutor > .itemUrl > a, .tutor .itemUrl a") {
				name := strings.TrimSpace(cleanText(domText(t)))
				if name != "" {
					if cr := cleanZoteroAuthor(name, "contributor", false); cr.Family != "" || cr.Literal != "" {
						ctx.Result.Creators = append(ctx.Result.Creators, cr)
					}
				}
			}
		}
	}

	// Abstract
	if ctx.Result.Abstract == "" {
		if absEl := domQueryFirst(ctx.Doc, ".summary > .item + *, .summary .item + *, .abstract-text, .info_right.abstract"); absEl != nil {
			ctx.Result.Abstract = cleanText(domText(absEl))
		}
	}

	// Labeled field list (.detailList .list per Wanfang Data.js:170-175, or legacy .info > div / .detailList li)
	labeled := make(map[string]string)
	for _, row := range domQueryAll(ctx.Doc, ".detailList .list, .info > div, .detailList li") {
		if kEl := domQueryFirst(row, ".item:first-child"); kEl != nil {
			key := strings.TrimRight(cleanText(domText(kEl)), "：:")
			if vEl := domQueryFirst(row, ".item + *"); vEl != nil {
				if val := cleanText(domTextExcluding(vEl, ".miner")); key != "" && val != "" {
					labeled[key] = val
					continue
				}
			}
		}
		kEl := domQueryFirst(row, ".info_left, span.label, .item")
		if kEl == nil {
			continue
		}
		key := strings.TrimRight(cleanText(domText(kEl)), "：:")
		rowTxt := cleanText(domTextExcluding(row, ".miner"))
		val := strings.TrimSpace(strings.TrimPrefix(rowTxt, cleanText(domText(kEl))))
		val = strings.TrimLeft(val, "：:")
		if key != "" && val != "" {
			labeled[key] = strings.TrimSpace(val)
		}
	}

	if len(ctx.Result.Creators) == 0 && labeled["作者"] != "" {
		for _, part := range splitSemicolonTrim(labeled["作者"]) {
			name := strings.TrimSpace(cnkiTrailingDigits.ReplaceAllString(part, ""))
			if name != "" {
				if cr := cleanZoteroAuthor(name, "author", false); cr.Family != "" || cr.Literal != "" {
					ctx.Result.Creators = append(ctx.Result.Creators, cr)
				}
			}
		}
	}
	if ctx.Result.Venue == "" {
		if pName := domText(domQueryFirst(ctx.Doc, ".periodicalName, .journal_title")); pName != "" {
			ctx.Result.Venue = cleanText(pName)
		} else if labeled["刊名"] != "" {
			ctx.Result.Venue = labeled["刊名"]
		}
	}
	if ctx.Result.DOI == "" {
		if d := domText(domQueryFirst(ctx.Doc, ".doiStyle a, .info_right.doi")); d != "" {
			ctx.Result.DOI = normalizeSiteDOI(d)
		} else if d := labeled["DOI"]; d != "" {
			ctx.Result.DOI = normalizeSiteDOI(d)
		}
	}
	if getPatchExtraString(ctx.Result, "issn") == "" {
		if pData := domText(domQueryFirst(ctx.Doc, ".periodicalDataItem")); pData != "" {
			setPatchExtraString(ctx.Result, "issn", cleanISSN(pData))
		}
	}
	pubInfo := ""
	if pubEl := domQueryFirst(ctx.Doc, ".publishData .item + *, .year-issue"); pubEl != nil {
		pubInfo = cleanText(domText(pubEl))
	} else if labeled["年，卷(期)"] != "" {
		pubInfo = labeled["年，卷(期)"]
	} else if labeled["年,卷(期)"] != "" {
		pubInfo = labeled["年,卷(期)"]
	}
	if pubInfo != "" {
		if ctx.Result.Date == "" {
			if m := cnkiYearOnlyRe.FindStringSubmatch(pubInfo); len(m) == 2 {
				if d, y := normalizeZoteroDate(m[1]); d != "" {
					ctx.Result.Date = d
					ctx.Result.Year = y
				}
			}
		}
		if ctx.Result.Volume == "" {
			if m := wanfangPubInfoVolRe.FindStringSubmatch(pubInfo); len(m) == 2 {
				ctx.Result.Volume = m[1]
			}
		}
		if ctx.Result.Issue == "" {
			if m := wanfangPubInfoIssRe.FindStringSubmatch(pubInfo); len(m) == 2 {
				ctx.Result.Issue = wanfangLeadZeroNumRe.ReplaceAllString(m[1], "$1")
			}
		}
	}
	if ctx.Result.Pages == "" {
		pgRaw := labeled["页数"]
		if pgRaw == "" {
			pgRaw = labeled["页码"]
		}
		if pgRaw != "" {
			pg := ""
			if m := wanfangPageRangeRe.FindStringSubmatch(pgRaw); len(m) == 2 {
				pg = m[1]
			} else if strings.ContainsAny(pgRaw, "0123456789") {
				pg = strings.TrimSpace(pgRaw)
			}
			if pg != "" {
				pg = wanfangLeadZeroNumRe.ReplaceAllString(pg, "$1")
				pg = strings.ReplaceAll(pg, "~", "-")
				pg = strings.ReplaceAll(pg, "+", ",")
				ctx.Result.Pages = pg
			}
		}
	}
	if len(getPatchExtraKeywords(ctx.Result)) == 0 {
		seenKW := make(map[string]struct{})
		for _, a := range domQueryAll(ctx.Doc, ".keyword .itemUrl a, .keyword-list a, .keywords a") {
			w := strings.TrimRight(cleanText(domText(a)), ";；,，")
			if w != "" {
				if _, ok := seenKW[w]; !ok {
					seenKW[w] = struct{}{}
					appendPatchKeyword(ctx.Result, w)
				}
			}
		}
	}
	if ctx.Result.Type == "thesis" {
		if ctx.Result.Publisher == "" {
			if univ := domText(domQueryFirst(ctx.Doc, ".detailOrganization")); univ != "" {
				ctx.Result.Publisher = cleanText(univ)
			} else if univ := labeled["学位授予单位"]; univ != "" {
				ctx.Result.Publisher = univ
			}
		}
		if ctx.Result.Date == "" {
			if m := cnkiYearOnlyRe.FindStringSubmatch(cleanText(domText(domQueryFirst(ctx.Doc, ".thesisYear")))); len(m) == 2 {
				ctx.Result.Date, ctx.Result.Year = normalizeZoteroDate(m[1])
			}
		}
	}
	if ctx.Result.Language == "" {
		switch strings.ToLower(labeled["语种"]) {
		case "eng":
			ctx.Result.Language = "en-US"
		case "chi":
			ctx.Result.Language = "zh-CN"
		default:
			if containsHanScript(ctx.Result.Title + ctx.Result.Abstract) {
				ctx.Result.Language = "zh-CN"
			}
		}
	}
	if *ctx.PDFCandidate == "" && urlType != "" && urlID != "" {
		attType := map[string]string{
			"periodical": "perio",
			"thesis":     "degree",
			"conference": "conference",
			"patent":     "patent",
			"standards":  "standard",
		}[urlType]
		if attType != "" {
			docTitle := cleanText(domText(domQueryFirst(ctx.Doc, "title")))
			if docTitle == "" {
				docTitle = ctx.Result.Title
			}
			if docTitle != "" {
				*ctx.PDFCandidate = "https://oss.wanfangdata.com.cn/www/" + url.PathEscape(docTitle) + ".ashx?&type=" + attType + "&resourceId=" + url.QueryEscape(urlID)
			}
		}
	}
}

func (wanfangTranslator) FetchExport(ctx *siteFetchCtx) (Patch, string, bool, string, bool, error) {
	if p, ok := fetchGenericExportLinks(ctx); ok {
		return mergeSitePatches(ctx.BasePatch, p), ctx.BasePDF, ctx.IsExplicitOA, ctx.OACriterion, true, nil
	}
	return Patch{}, "", false, "", false, nil
}

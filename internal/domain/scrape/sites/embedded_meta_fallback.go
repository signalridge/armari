package sites

import (
	"strings"

	"golang.org/x/net/html"

	"github.com/signalridge/armari/internal/domain/model"
)

func applyOpenGraphFallbacks(mc *metaCollector, typePriority string, p *Patch) {
	if p.Title == "" {
		if t := mc.rdfFirst("og:title"); t != "" {
			p.Title = t
		}
	}
	if p.Venue == "" && (typePriority == "other" || typePriority == "") {
		if siteName := mc.rdfFirst("og:site_name"); siteName != "" {
			p.Venue = siteName
		}
	}
	if p.Date == "" {
		if d := mc.rdfFirst("og:published_time", "article:published_time", "book:release_date"); d != "" {
			iso, yPtr := normalizeZoteroDate(d)
			if iso != "" {
				p.Date = iso
			}
			if yPtr != nil {
				p.Year = yPtr
			}
		}
	}
	if p.Abstract == "" {
		if abs := mc.rdfFirst("og:description"); abs != "" {
			p.Abstract = abs
		}
	}
	if p.URL == "" {
		if u := mc.rdfFirst("og:url"); u != "" {
			p.URL = u
		}
	}
}

func applyLowQualityMetadata(doc *html.Node, mc *metaCollector, pageURL string, useDocTitleFallback bool, res *embeddedMetaResult) {
	p := &res.Patch
	if useDocTitleFallback && p.Title == "" && res.DocTitle != "" {
		p.Title = res.DocTitle
	}
	if p.Title != "" {
		p.Title = cleanText(p.Title)
		if p.Venue != "" {
			p.Title = stripPubTitleSuffix(p.Title, p.Venue)
		}
	}

	if len(p.Creators) == 0 {
		// Standard W3 meta author
		w3 := mc.rawMulti["author"]
		if !(len(w3) == 1 && strings.TrimSpace(w3[0]) == "Condé Nast") {
			seen := make(map[string]bool)
			for _, a := range w3 {
				a = cleanText(a)
				if a == "" || !zoteroNoPunctContentRe.MatchString(a) || seen[a] {
					continue
				}
				seen[a] = true
				cr := cleanZoteroAuthor(a, "author", strings.Contains(a, ","))
				if cr.Family != "" || cr.Literal != "" {
					p.Creators = append(p.Creators, cr)
				}
			}
		}
		// OpenGraph article:author / video:director / music:musician
		if len(p.Creators) == 0 {
			for _, key := range []string{"article:author", "video:director", "music:musician"} {
				for _, val := range mc.rawMulti[key] {
					val = cleanText(val)
					if val == "" || val == "false" || bylineURLCheckRe.MatchString(val) {
						continue
					}
					cr := cleanZoteroAuthor(val, "author", strings.Contains(val, ","))
					if cr.Family != "" || cr.Literal != "" {
						p.Creators = append(p.Creators, cr)
					}
				}
			}
		}
		// Byline DOM fallback
		if len(p.Creators) == 0 {
			if bylineAuthors := extractBylineAuthors(doc, p.Title); len(bylineAuthors) > 0 {
				p.Creators = bylineAuthors
			}
		}
	}

	if _, ok := p.Extra["keywords"]; !ok {
		if kw := cleanText(mc.rawSingle["keywords"]); kw != "" {
			p.Extra["keywords"] = kw
		}
	}
	if p.Abstract == "" {
		if desc := cleanText(mc.rawSingle["description"]); desc != "" {
			p.Abstract = desc
		}
	}
	if p.URL == "" {
		if canon := domQueryFirst(doc, `head > link[rel="canonical"]`); canon != nil {
			if href := strings.TrimSpace(domAttr(canon, "href")); href != "" {
				p.URL = href
			}
		}
		if p.URL == "" {
			p.URL = pageURL
		}
	}
	if p.Language == "" {
		for _, k := range []string{"language", "lang"} {
			if l := cleanText(mc.rawSingle[k]); l != "" {
				p.Language = l
				break
			}
		}
		if p.Language == "" {
			if m := domQueryFirst(doc, `meta[http-equiv="content-language" i]`); m != nil {
				p.Language = cleanText(domAttr(m, "content"))
			}
		}
		if p.Language == "" {
			if h := domQueryFirst(doc, "html"); h != nil {
				p.Language = cleanText(domAttr(h, "lang"))
				if p.Language == "" {
					p.Language = cleanText(domAttr(h, "xml:lang"))
				}
			}
		}
	}
	if p.Date == "" {
		if tNode := domQueryFirst(doc, "time[datetime]"); tNode != nil {
			if dt := domAttr(tNode, "datetime"); dt != "" {
				p.Date, p.Year = normalizeZoteroDate(dt)
			}
		}
	}
}

func extractBylineAuthors(doc *html.Node, docTitle string) []model.Creator {
	if doc == nil {
		return nil
	}
	bylineClasses := []string{"byline", "bylines", "vcard", "article-byline"}
	var bylineNodes []*html.Node
	seen := make(map[*html.Node]bool)
	for _, isStrict := range []bool{true, false} {
		for _, cls := range bylineClasses {
			var sel string
			if isStrict {
				sel = "." + cls
			} else {
				sel = `[class*="` + cls + `" i]`
			}
			for _, el := range domQueryAll(doc, sel) {
				if seen[el] || domInnerText(el) == "" {
					continue
				}
				seen[el] = true
				bylineNodes = append(bylineNodes, el)
			}
		}
		if isStrict && len(bylineNodes) > 0 {
			break
		}
	}
	if len(bylineNodes) == 0 {
		var relNonEmpty []*html.Node
		for _, el := range domQueryAll(doc, `a[rel="author"]`) {
			if domInnerText(el) != "" {
				relNonEmpty = append(relNonEmpty, el)
			}
		}
		if len(relNonEmpty) == 1 {
			bylineNodes = relNonEmpty
		}
	}
	if len(bylineNodes) == 0 {
		return nil
	}

	var node *html.Node
	if len(bylineNodes) == 1 {
		node = bylineNodes[0]
	} else {
		// Filter out outer containers that wrap inner byline nodes.
		containsByline := func(parent *html.Node) bool {
			for _, cls := range bylineClasses {
				if domQueryFirst(parent, "."+cls) != nil {
					return true
				}
			}
			return false
		}
		var filtered []*html.Node
		for _, cand := range bylineNodes {
			if !containsByline(cand) {
				filtered = append(filtered, cand)
			}
		}
		if len(filtered) == 1 {
			node = filtered[0]
		} else if len(filtered) > 1 && strings.TrimSpace(docTitle) != "" {
			wantTitle := strings.ToLower(cleanText(docTitle))
			skip := make([]bool, len(filtered))
			for parentLevel := 1; node == nil && parentLevel < 5; parentLevel++ {
				var matchedNode *html.Node
				matchedText := ""
				ambiguous := false
				for i, cand := range filtered {
					if skip[i] {
						continue
					}
					anc := cand
					for step := 0; step < parentLevel && anc != nil; step++ {
						anc = anc.Parent
					}
					if anc == nil {
						skip[i] = true
						continue
					}
					hasTitle := false
					walkHTML(anc, func(cur *html.Node) {
						if hasTitle || cur.Type != html.ElementNode {
							return
						}
						if strings.ToLower(cleanText(domText(cur))) == wantTitle {
							hasTitle = true
						}
					})
					if hasTitle {
						candTxt := strings.ToLower(cleanText(domText(cand)))
						if matchedNode != nil && matchedText != candTxt {
							ambiguous = true
							break
						}
						matchedNode = cand
						matchedText = candTxt
					}
				}
				if ambiguous {
					return nil
				}
				if matchedNode != nil {
					node = matchedNode
				}
			}
		}
	}
	if node == nil {
		return nil
	}

	lis := domQueryAll(node, "li")
	if len(lis) > 0 {
		var out []model.Creator
		for _, li := range lis {
			raw := strings.TrimRight(domInnerText(li), ", \t")
			if raw == "" {
				continue
			}
			cr := cleanZoteroAuthor(fixHighwireAuthorCase(raw), "author", strings.Contains(raw, ","))
			if cr.Family != "" || cr.Literal != "" {
				out = append(out, cr)
			}
		}
		return out
	}

	txt := domTextExcluding(node, "time", "button", "textarea", "script", `[class*="email" i]`, `[class*="date" i]`)
	if txt == "" {
		return nil
	}
	if locs := bylinePrefixRe.FindAllStringIndex(txt, -1); len(locs) > 0 {
		txt = strings.TrimSpace(txt[locs[len(locs)-1][1]:])
	}
	txt = strings.TrimSpace(bylineBracketRe.ReplaceAllString(txt, " "))
	if txt == "" {
		return nil
	}

	authors := bylineAuthorsSplitRe.Split(txt, -1)
	if len(authors) == 2 && len(strings.Fields(authors[0])) == 1 && strings.Contains(txt, ",") {
		cr := cleanZoteroAuthor(fixHighwireAuthorCase(txt), "author", true)
		if cr.Family != "" || cr.Literal != "" {
			return []model.Creator{cr}
		}
		return nil
	}
	var out []model.Creator
	for _, seg := range authors {
		seg = strings.TrimSpace(seg)
		if seg == "" || strings.Contains(seg, "@") {
			continue
		}
		if len(strings.Fields(seg)) == 1 && !containsCJK(seg) {
			out = append(out, model.Creator{Literal: seg, Role: "author"})
			continue
		}
		cr := cleanZoteroAuthor(fixHighwireAuthorCase(seg), "author", false)
		if cr.Family != "" || cr.Literal != "" {
			out = append(out, cr)
		}
	}
	return out
}

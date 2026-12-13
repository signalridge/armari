package sites

import (
	"encoding/json"
	"regexp"
	"strings"

	"golang.org/x/net/html"

	"github.com/signalridge/armari/internal/domain/ident"
)

type embeddedMetaResult struct {
	Patch               Patch
	HasScholarlyMeta    bool
	PDFCandidate        string
	IsExplicitOA        bool
	ExplicitOACriterion string
	ExportLinks         []exportLink
	DocTitle            string
	BodyText            string
	HasPasswordInput    bool
	ScriptTags          []scriptTag
	JSONLDBlocks        []string
	mc                  *metaCollector
	rdfTypePriority     string
}

type exportLink struct {
	URL    string
	Format string // "bibtex" | "ris"
}

var defaultRDFPrefixes = map[string]string{
	"bib":      "http://purl.org/net/biblio#",
	"bibo":     "http://purl.org/ontology/bibo/",
	"dc":       "http://purl.org/dc/elements/1.1/",
	"dcterms":  "http://purl.org/dc/terms/",
	"prism":    "http://prismstandard.org/namespaces/1.2/basic/",
	"foaf":     "http://xmlns.com/foaf/0.1/",
	"vcard":    "http://nwalsh.com/rdf/vCard#",
	"link":     "http://purl.org/rss/1.0/modules/link/",
	"z":        "http://www.zotero.org/namespaces/export#",
	"eprint":   "http://purl.org/eprint/terms/",
	"eprints":  "http://purl.org/eprint/terms/",
	"og":       "http://ogp.me/ns#",
	"article":  "http://ogp.me/ns/article#",
	"book":     "http://ogp.me/ns/book#",
	"music":    "http://ogp.me/ns/music#",
	"video":    "http://ogp.me/ns/video#",
	"so":       "http://schema.org/",
	"codemeta": "https://codemeta.github.io/terms/",
	"rdf":      "http://www.w3.org/1999/02/22-rdf-syntax-ns#",
}

var (
	prefixSchemaRelRe    = regexp.MustCompile(`^schema\.([a-zA-Z]+)`)
	prefixAttrPairRe     = regexp.MustCompile(`(\w+):\s+(\S+)`)
	metaSplitTagRe       = regexp.MustCompile(`\s+`)
	metaSplitPartRe      = regexp.MustCompile(`[.:_]`)
	bylineURLCheckRe     = regexp.MustCompile(`(?i)(?:https?://)?[\da-z.-]+\.[a-z.]{2,6}`)
	bylinePrefixRe       = regexp.MustCompile(`(?i)\bby[:\s]+`)
	bylineBracketRe      = regexp.MustCompile(`\s*[\[(][^\])\r\n]+[\])]\s*`)
	bylineAuthorsSplitRe = regexp.MustCompile(`(?i)\s*(?:(?:,\s*)?\band\b|,|&)\s*`)
)

type metaCollector struct {
	prefixes      map[string]string
	rdfProps      map[string][]string // canonical nsKey (e.g. "dc:title") -> values
	highwireMulti map[string][]string // lowercased "citation_*" -> values
	rawMulti      map[string][]string // lowercased exact name/property -> values
	rawSingle     map[string]string   // lowercased exact name/property -> first value
}

func newMetaCollector(doc *html.Node) *metaCollector {
	mc := &metaCollector{
		prefixes:      make(map[string]string, len(defaultRDFPrefixes)),
		rdfProps:      make(map[string][]string),
		highwireMulti: make(map[string][]string),
		rawMulti:      make(map[string][]string),
		rawSingle:     make(map[string]string),
	}
	for k, v := range defaultRDFPrefixes {
		mc.prefixes[k] = v
	}

	// Read <link rel="schema.*"> and prefix="..." on <html> / <head>
	for _, link := range domQueryAll(doc, "link[rel]") {
		rel := strings.TrimSpace(domAttr(link, "rel"))
		if m := prefixSchemaRelRe.FindStringSubmatch(rel); m != nil {
			if href := remapRDFPrefix(strings.TrimSpace(domAttr(link, "href"))); href != "" {
				mc.prefixes[strings.ToLower(m[1])] = href
			}
		}
	}
	for _, tag := range []string{"html", "head"} {
		if node := domQueryFirst(doc, tag); node != nil {
			if pref := domAttr(node, "prefix"); pref != "" {
				for _, m := range prefixAttrPairRe.FindAllStringSubmatch(pref, -1) {
					mc.prefixes[strings.ToLower(m[1])] = remapRDFPrefix(m[2])
				}
			}
		}
	}
	return mc
}

func remapRDFPrefix(uri string) string {
	switch uri {
	case "http://purl.org/DC/elements/1.0/":
		return "http://purl.org/dc/elements/1.0/"
	case "http://purl.org/DC/elements/1.1/":
		return "http://purl.org/dc/elements/1.1/"
	default:
		return uri
	}
}

func canonicalNSForURI(uri string) string {
	u := strings.ToLower(strings.TrimSpace(uri))
	switch {
	case strings.HasPrefix(u, "http://purl.org/dc/elements/"):
		return "dc"
	case strings.HasPrefix(u, "http://purl.org/dc/terms/"):
		return "dcterms"
	case strings.HasPrefix(u, "http://prismstandard.org/namespaces/"):
		return "prism"
	case strings.HasPrefix(u, "http://purl.org/eprint/terms/"):
		return "eprints"
	case u == "http://ogp.me/ns#":
		return "og"
	case u == "http://ogp.me/ns/article#":
		return "article"
	case u == "http://ogp.me/ns/book#":
		return "book"
	case u == "http://ogp.me/ns/video#":
		return "video"
	case u == "http://ogp.me/ns/music#":
		return "music"
	case u == "http://schema.org/" || u == "https://schema.org/":
		return "so"
	case strings.HasPrefix(u, "http://purl.org/ontology/bibo/"):
		return "bibo"
	case strings.HasPrefix(u, "http://purl.org/net/biblio#"):
		return "bib"
	default:
		return ""
	}
}

func (mc *metaCollector) addMetaTag(n *html.Node) {
	tagsRaw := strings.TrimSpace(domAttr(n, "name"))
	if tagsRaw == "" {
		tagsRaw = strings.TrimSpace(domAttr(n, "property"))
	}
	val := strings.TrimSpace(domAttr(n, "content"))
	if val == "" {
		val = strings.TrimSpace(domAttr(n, "contents"))
	}
	if tagsRaw == "" || val == "" {
		return
	}

	for _, tag := range metaSplitTagRe.Split(tagsRaw, -1) {
		if tag == "" {
			continue
		}
		lowTag := strings.ToLower(tag)
		mc.rawMulti[lowTag] = append(mc.rawMulti[lowTag], val)
		if _, exists := mc.rawSingle[lowTag]; !exists {
			mc.rawSingle[lowTag] = val
		}

		// Highwire suffix matching (supports citation_* and bepress_citation_*)
		if idx := strings.LastIndex(lowTag, "citation_"); idx >= 0 {
			shortTag := lowTag[idx:]
			mc.highwireMulti[shortTag] = append(mc.highwireMulti[shortTag], val)
		}

		// Prefix -> canonical RDF property mapping
		parts := metaSplitPartRe.Split(tag, -1)
		prefix := ""
		prefixLen := 0
		if len(parts) > 2 {
			cand := strings.ToLower(parts[1])
			if _, ok := mc.prefixes[cand]; ok {
				prefix = cand
				prefixLen = len(parts[0]) + len(parts[1]) + 1
			}
		}
		if prefix == "" && len(parts) >= 2 {
			cand := strings.ToLower(parts[0])
			if _, ok := mc.prefixes[cand]; ok {
				prefix = cand
				prefixLen = len(parts[0])
			}
		}
		if prefix != "" && prefixLen+1 < len(tag) {
			prop := tag[prefixLen+1:]
			propLow := strings.ToLower(prop)
			canonNS := canonicalNSForURI(mc.prefixes[prefix])
			if canonNS == "" {
				canonNS = prefix
			}
			key := canonNS + ":" + propLow
			mc.rdfProps[key] = append(mc.rdfProps[key], val)
		}
	}
}

func (mc *metaCollector) rdfFirst(keys ...string) string {
	for _, k := range keys {
		if vals := mc.rdfProps[strings.ToLower(k)]; len(vals) > 0 {
			if v := cleanText(vals[0]); v != "" {
				return v
			}
		}
	}
	return ""
}

func (mc *metaCollector) rdfAll(keys ...string) []string {
	for _, k := range keys {
		if vals := mc.rdfProps[strings.ToLower(k)]; len(vals) > 0 {
			return vals
		}
	}
	return nil
}

func (mc *metaCollector) hwFirst(key string) string {
	vals := mc.highwireMulti[strings.ToLower(key)]
	if len(vals) == 0 {
		return ""
	}
	return cleanText(vals[0])
}

func (mc *metaCollector) hwAll(key string) []string {
	return mc.highwireMulti[strings.ToLower(key)]
}

func extractEmbeddedMetadata(doc *html.Node, pageURL string, spec SiteSpec) embeddedMetaResult {
	res := extractStructuredEmbeddedMetadata(doc, pageURL, spec)
	applyEmbeddedFallbackMetadata(doc, pageURL, &res)
	return res
}

func extractStructuredEmbeddedMetadata(doc *html.Node, pageURL string, spec SiteSpec) embeddedMetaResult {
	res := embeddedMetaResult{
		Patch: Patch{
			Source: "site",
			URL:    pageURL,
			Extra:  make(map[string]any),
		},
	}
	if doc == nil {
		return res
	}

	mc := newMetaCollector(doc)
	res.mc = mc
	var bodyBuilder strings.Builder
	var generatorType string
	var heuristicType string

	walkHTML(doc, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		switch strings.ToLower(n.Data) {
		case "meta":
			mc.addMetaTag(n)
		case "title":
			if res.DocTitle == "" {
				res.DocTitle = cleanText(nodeText(n))
			}
		case "input":
			if strings.EqualFold(strings.TrimSpace(domAttr(n, "type")), "password") {
				res.HasPasswordInput = true
			}
		case "body":
			bodyBuilder.WriteString(cleanText(nodeTextWithoutScripts(n)))
		case "link":
			rel := strings.ToLower(strings.TrimSpace(domAttr(n, "rel")))
			typ := strings.ToLower(strings.TrimSpace(domAttr(n, "type")))
			href := strings.TrimSpace(domAttr(n, "href"))
			if rel == "alternate" && href != "" {
				switch {
				case strings.Contains(typ, "bibtex"):
					res.ExportLinks = append(res.ExportLinks, exportLink{URL: resolveAbsoluteURL(pageURL, href), Format: "bibtex"})
				case strings.Contains(typ, "research-info-systems") || strings.Contains(typ, "ris"):
					res.ExportLinks = append(res.ExportLinks, exportLink{URL: resolveAbsoluteURL(pageURL, href), Format: "ris"})
				}
			}
		case "script":
			typ := strings.ToLower(strings.TrimSpace(domAttr(n, "type")))
			id := strings.TrimSpace(domAttr(n, "id"))
			body := nodeText(n)
			var attrParts []string
			for _, a := range n.Attr {
				attrParts = append(attrParts, strings.ToLower(a.Key)+`="`+a.Val+`"`)
			}
			if typ == "application/ld+json" && strings.TrimSpace(body) != "" {
				res.JSONLDBlocks = append(res.JSONLDBlocks, body)
			}
			res.ScriptTags = append(res.ScriptTags, scriptTag{
				id:       id,
				typ:      typ,
				rawAttrs: strings.Join(attrParts, " "),
				body:     body,
			})
		}
	})
	res.BodyText = bodyBuilder.String()

	// WordPress / Blogger heuristics matching Embedded Metadata.js
	if gen := strings.ToLower(mc.rawSingle["generator"]); gen != "" {
		if strings.Contains(gen, "blogger") || strings.Contains(gen, "wordpress") || strings.Contains(gen, "wooframework") {
			generatorType = "other"
		}
	}
	if domQueryFirst(doc, "#wp-block-library-css, #wp-block-library-inline-css, .yoast-schema-graph") != nil {
		heuristicType = "other"
	}

	// Determine Highwire item type + guess
	hwType, hwTypeGuess := detectHighwireItemType(mc)

	// Layer A1: RDF / Meta ontologies (DC, dcterms, PRISM, eprints) — beats Schema.org JSON-LD.
	rdfType := applyRDFMetadata(mc, &res)
	res.rdfTypePriority = rdfType

	// Layer A2: JSON-LD (Schema.org) fallback for fields not set by RDF.
	var jsonLDType string
	var jsonLDIsGuess bool
	if spec.JSONLD || len(res.JSONLDBlocks) > 0 {
		for _, block := range res.JSONLDBlocks {
			oa, crit, jType, jGuess, matched := applyZoteroJSONLDBlock(block, &res.Patch)
			if matched {
				res.HasScholarlyMeta = true
				if jsonLDType == "" && jType != "" {
					jsonLDType = jType
					jsonLDIsGuess = jGuess
				}
			}
			if oa {
				res.IsExplicitOA = true
				res.ExplicitOACriterion = crit
			}
		}
	}

	// Type precedence: hwType > rdfType > jsonLDType (non-guess) > hwTypeGuess > generatorType/heuristicType > guess
	switch {
	case hwType != "":
		res.Patch.Type = hwType
	case rdfType != "":
		res.Patch.Type = rdfType
	case jsonLDType != "" && !jsonLDIsGuess:
		res.Patch.Type = jsonLDType
	case hwTypeGuess != "":
		res.Patch.Type = hwTypeGuess
	case generatorType != "":
		res.Patch.Type = generatorType
	case heuristicType != "":
		res.Patch.Type = heuristicType
	case jsonLDType != "":
		res.Patch.Type = jsonLDType
	}

	// Layer B: Highwire metadata (citation_*) — overrides RDF/JSON-LD where present
	applyHighwireMetadata(mc, &res)

	// Layer C: Parsely JSON fallback
	if parselyRaw := mc.rawSingle["parsely-page"]; parselyRaw != "" {
		applyParselyMetadata(parselyRaw, &res.Patch)
	}

	return res
}

func applyEmbeddedFallbackMetadata(doc *html.Node, pageURL string, res *embeddedMetaResult) {
	if res == nil || res.mc == nil {
		return
	}
	applyOpenGraphFallbacks(res.mc, res.rdfTypePriority, &res.Patch)
	applyLowQualityMetadata(doc, res.mc, pageURL, true, res)
	finalizeEmbeddedMeta(pageURL, res)
}

func detectHighwireItemType(mc *metaCollector) (hwType, hwGuess string) {
	if len(mc.hwAll("citation_journal_title")) > 0 {
		hwType = "article"
	}
	if len(mc.hwAll("citation_technical_report_institution")) > 0 {
		hwType = "report"
	}
	if len(mc.hwAll("citation_book_title")) > 0 || len(mc.hwAll("citation_inbook_title")) > 0 {
		hwType = "chapter"
	}
	if len(mc.hwAll("citation_conference_title")) > 0 || len(mc.hwAll("citation_conference")) > 0 {
		hwType = "conference"
	}
	if len(mc.hwAll("citation_dissertation_institution")) > 0 {
		hwType = "thesis"
	}
	if len(mc.hwAll("citation_title")) > 0 || len(mc.hwAll("citation_series_title")) > 0 {
		if hwGuess == "" {
			hwGuess = "article"
		}
	}
	if len(mc.hwAll("citation_isbn")) > 0 {
		hwGuess = "book"
	}
	return hwType, hwGuess
}

func applyRDFMetadata(mc *metaCollector, res *embeddedMetaResult) string {
	p := &res.Patch
	typePriority := detectRDFOntologyType(mc)

	if t := mc.rdfFirst("dc:title", "dcterms:title", "eprints:title"); t != "" {
		p.Title = t
		res.HasScholarlyMeta = true
	}

	// Creators from DC / eprints
	if auths := mc.rdfAll("dc:creator", "dc:creator.personalname", "dcterms:creator", "eprints:creators_name"); len(auths) > 0 {
		for _, a := range auths {
			cr := cleanZoteroAuthor(a, "author", strings.Contains(a, ","))
			if cr.Family != "" || cr.Literal != "" {
				p.Creators = append(p.Creators, cr)
			}
		}
		if len(p.Creators) > 0 {
			res.HasScholarlyMeta = true
		}
	} else if contribs := mc.rdfAll("dc:contributor", "dcterms:contributor"); len(contribs) > 0 {
		for _, a := range contribs {
			cr := cleanZoteroAuthor(a, "author", strings.Contains(a, ","))
			if cr.Family != "" || cr.Literal != "" {
				p.Creators = append(p.Creators, cr)
			}
		}
		if len(p.Creators) > 0 {
			res.HasScholarlyMeta = true
		}
	}
	for _, ed := range mc.rdfAll("eprints:editors_name") {
		cr := cleanZoteroAuthor(ed, "editor", strings.Contains(ed, ","))
		if cr.Family != "" || cr.Literal != "" {
			p.Creators = append(p.Creators, cr)
		}
	}

	// Venue: PRISM > eprints > DC source (og:site_name deferred to fallback layer)
	if v := mc.rdfFirst("prism:publicationname", "eprints:publication", "eprints:book_title", "dc:source", "dcterms:source"); v != "" {
		p.Venue = v
		if mc.rdfFirst("prism:publicationname", "eprints:publication", "eprints:book_title") != "" {
			res.HasScholarlyMeta = true
		}
	}
	if p.VenueShort == "" {
		if vs := mc.rdfFirst("dcterms:alternative"); vs != "" {
			p.VenueShort = vs
		}
	}

	if v := mc.rdfFirst("prism:volume", "eprints:volume", "bibo:volume", "dc:source.volume", "dcterms:citation.volume"); v != "" {
		p.Volume = v
		res.HasScholarlyMeta = true
	}
	if v := mc.rdfFirst("prism:number", "eprints:number", "bibo:issue", "dc:source.issue", "dcterms:citation.issue"); v != "" {
		p.Issue = v
		res.HasScholarlyMeta = true
	}
	if v := mc.rdfFirst("bib:pages", "eprints:pagerange", "prism:pagerange", "bibo:pages", "dc:identifier.pagenumber"); v != "" {
		p.Pages = v
	} else {
		sp := mc.rdfFirst("prism:startingpage", "bibo:pagestart", "dcterms:relation.spage")
		ep := mc.rdfFirst("prism:endingpage", "bibo:pageend", "dcterms:relation.epage")
		if sp != "" && ep != "" {
			p.Pages = sp + "-" + ep
		} else if sp != "" {
			p.Pages = sp
		}
	}

	if v := mc.rdfFirst("dc:publisher", "dcterms:publisher", "eprints:institution"); v != "" {
		p.Publisher = v
	}
	if v := mc.rdfFirst("prism:copyright", "dc:rights", "dcterms:rights"); v != "" {
		p.Extra["rights"] = v
	}

	if d := mc.rdfFirst(
		"eprints:date", "prism:publicationdate",
		"dc:date.issued", "dcterms:date.issued", "dcterms:issued",
		"dc:date", "dcterms:date", "dcterms:datesubmitted", "eprints:datestamp",
	); d != "" {
		iso, yPtr := normalizeZoteroDate(d)
		if iso != "" {
			p.Date = iso
		}
		if yPtr != nil {
			p.Year = yPtr
		}
	}

	// Identifiers: dc.identifier / dcterms.identifier / prism.doi / prism.issn / isbn
	for _, rawID := range mc.rdfAll("dc:identifier", "dcterms:identifier") {
		upper := strings.ToUpper(strings.TrimSpace(rawID))
		switch {
		case strings.HasPrefix(upper, "ISBN "):
			if isbn := cleanISBN(rawID[5:]); isbn != "" && p.Extra["isbn"] == nil {
				p.Extra["isbn"] = isbn
			}
		case strings.HasPrefix(upper, "ISSN "):
			if issn := cleanISSN(rawID[5:]); issn != "" && p.Extra["issn"] == nil {
				p.Extra["issn"] = issn
			}
		case strings.HasPrefix(upper, "DOI "):
			if doi, ok := cleanZoteroDOI(rawID[4:]); ok && p.DOI == "" {
				p.DOI = doi
				res.HasScholarlyMeta = true
			}
		default:
			if isbn := cleanISBN(rawID); isbn != "" && p.Extra["isbn"] == nil {
				p.Extra["isbn"] = isbn
			} else if issn := cleanISSN(rawID); issn != "" && p.Extra["issn"] == nil {
				p.Extra["issn"] = issn
			} else if doi, ok := cleanZoteroDOI(rawID); ok && p.DOI == "" {
				p.DOI = doi
				res.HasScholarlyMeta = true
			}
		}
	}
	if doiRaw := mc.rdfFirst("dc:identifier.doi", "prism:doi", "bibo:doi"); doiRaw != "" {
		if doi, ok := cleanZoteroDOI(doiRaw); ok {
			p.DOI = doi
			res.HasScholarlyMeta = true
		}
	}
	if issnRaw := mc.rdfFirst("prism:issn", "eprints:issn", "bibo:issn", "dc:source.issn", "prism:eissn", "bibo:eissn"); issnRaw != "" {
		if issn := cleanISSN(issnRaw); issn != "" {
			p.Extra["issn"] = issn
		}
	}
	if isbnRaw := mc.rdfFirst("prism:isbn", "bibo:isbn", "bibo:isbn13", "bibo:isbn10", "book:isbn", "eprints:isbn"); isbnRaw != "" {
		if isbn := cleanISBN(isbnRaw); isbn != "" {
			p.Extra["isbn"] = isbn
		}
	}

	if abs := mc.rdfFirst("eprints:abstract", "prism:teaser", "bibo:abstract", "dcterms:abstract", "dc:description.abstract", "dcterms:description.abstract", "dc:description", "dcterms:description"); abs != "" {
		p.Abstract = abs
		if mc.rdfFirst("eprints:abstract", "prism:teaser", "dcterms:abstract", "dc:description.abstract", "dc:description") != "" {
			res.HasScholarlyMeta = true
		}
	}
	if u := mc.rdfFirst("eprints:official_url", "prism:url", "bibo:uri"); u != "" {
		p.URL = u
	}
	if lang := mc.rdfFirst("dc:language", "dcterms:language"); lang != "" {
		p.Language = lang
	}
	if subjs := mc.rdfAll("dc:subject", "dcterms:subject", "article:tag", "prism:keyword"); len(subjs) > 0 {
		p.Extra["keywords"] = append([]string(nil), subjs...)
	}

	return typePriority
}

func detectRDFOntologyType(mc *metaCollector) string {
	if agg := strings.ToLower(mc.rdfFirst("prism:aggregationtype")); agg != "" {
		switch agg {
		case "book":
			return "chapter"
		case "journal", "magazine", "newsletter":
			return "article"
		}
	}
	if ep := strings.ToLower(strings.ReplaceAll(mc.rdfFirst("eprints:type"), " ", "")); ep != "" {
		switch ep {
		case "book", "proceedings", "bookedit":
			return "book"
		case "report", "workingpaper", "techreport":
			return "report"
		case "thesis":
			return "thesis"
		case "bookitem", "book_section":
			return "chapter"
		case "conferenceitem", "conferencepaper", "conferenceposter", "confpaper", "conference_item":
			return "conference"
		case "journalitem", "journalarticle", "submittedjournalarticle", "article", "scholarlytext":
			return "article"
		}
	}
	if ogT := strings.ToLower(mc.rdfFirst("og:type")); ogT != "" {
		switch ogT {
		case "book":
			return "book"
		case "website":
			return "other"
		}
	}
	if dcT := strings.ToLower(strings.ReplaceAll(mc.rdfFirst("dc:type", "dcterms:type"), " ", "")); dcT != "" {
		switch dcT {
		case "book", "authoredbook", "electronicbook":
			return "book"
		case "report", "workingpaper":
			return "report"
		case "thesis", "bachelorthesis", "masterthesis", "doctoralthesis":
			return "thesis"
		case "bookitem", "bookchapter":
			return "chapter"
		case "conferenceitem", "conferencepaper", "conferenceposter":
			return "conference"
		case "article", "journalitem", "journalarticle", "submittedjournalarticle", "text.serial.journal", "scholarlytext":
			return "article"
		case "homepage", "webpage":
			return "other"
		}
	}
	return ""
}

func applyHighwireMetadata(mc *metaCollector, res *embeddedMetaResult) {
	p := &res.Patch
	setIfPresent := func(target *string, key string, markScholarly bool) {
		if v := mc.hwFirst(key); v != "" {
			*target = v
			if markScholarly {
				res.HasScholarlyMeta = true
			}
		}
	}

	setIfPresent(&p.Title, "citation_title", true)
	// Date precedence within HIGHWIRE_MAPPINGS: publication_date < cover_date < date
	for _, k := range []string{"citation_publication_date", "citation_cover_date", "citation_date"} {
		if v := mc.hwFirst(k); v != "" {
			iso, yPtr := normalizeZoteroDate(v)
			if iso != "" {
				p.Date = iso
			}
			if yPtr != nil {
				p.Year = yPtr
			}
			res.HasScholarlyMeta = true
		}
	}

	setIfPresent(&p.Venue, "citation_journal_title", true)
	setIfPresent(&p.VenueShort, "citation_journal_abbrev", false)
	if v := mc.hwFirst("citation_inbook_title"); v != "" {
		p.Venue = v
		res.HasScholarlyMeta = true
	}
	if v := mc.hwFirst("citation_book_title"); v != "" {
		p.Venue = v
		res.HasScholarlyMeta = true
	}
	setIfPresent(&p.Volume, "citation_volume", true)
	setIfPresent(&p.Issue, "citation_issue", true)
	if v := mc.hwFirst("citation_series_title"); v != "" {
		p.Extra["series"] = v
	}
	for _, k := range []string{"citation_conference_title", "citation_conference"} {
		if v := mc.hwFirst(k); v != "" {
			p.Venue = v
			res.HasScholarlyMeta = true
		}
	}
	if v := mc.hwFirst("citation_dissertation_institution"); v != "" {
		p.Publisher = v
		res.HasScholarlyMeta = true
	}
	if v := mc.hwFirst("citation_technical_report_institution"); v != "" {
		p.Publisher = v
		res.HasScholarlyMeta = true
	}
	if v := mc.hwFirst("citation_technical_report_number"); v != "" {
		p.Extra["report_number"] = v
	}
	setIfPresent(&p.Publisher, "citation_publisher", false)

	if isbns := mc.hwAll("citation_isbn"); len(isbns) > 0 {
		var validISBNs []string
		for _, raw := range isbns {
			if c := cleanISBN(raw); c != "" {
				validISBNs = append(validISBNs, c)
			} else if t := cleanText(raw); t != "" {
				validISBNs = append(validISBNs, t)
			}
		}
		if len(validISBNs) > 0 {
			p.Extra["isbn"] = strings.Join(validISBNs, ", ")
			res.HasScholarlyMeta = true
		}
	}

	setIfPresent(&p.Abstract, "citation_abstract", true)
	if v := mc.hwFirst("citation_doi"); v != "" {
		if norm, ok := cleanZoteroDOI(v); ok {
			p.DOI = norm
			res.HasScholarlyMeta = true
		}
	}
	if v := mc.hwFirst("citation_arxiv_id"); v != "" {
		if aid, _, ok := ident.NormalizeArXiv(v); ok {
			p.ArXivID = aid
			res.HasScholarlyMeta = true
		}
	}
	setIfPresent(&p.URL, "citation_public_url", false)
	setIfPresent(&p.Language, "citation_language", false)

	// Creators (citation_author / citation_authors + citation_editor / citation_editors)
	authorVals := mc.hwAll("citation_author")
	if len(authorVals) == 0 {
		authorVals = mc.hwAll("citation_authors")
	}
	editorVals := mc.hwAll("citation_editor")
	if len(editorVals) == 0 {
		editorVals = mc.hwAll("citation_editors")
	}

	hwAuthors := processHighwireCreators(authorVals, "author", p.Language)
	hwEditors := processHighwireCreators(editorVals, "editor", p.Language)
	hwCreators := append(hwAuthors, hwEditors...)
	if len(hwCreators) > 0 {
		// Preserve RDF editor roles if matching names existed in RDF creators.
		rdfCreators := p.Creators
		usedRDF := make([]bool, len(rdfCreators))
		for i := range hwCreators {
			full := strings.ToLower(hwCreators[i].Given + hwCreators[i].Family)
			for j := range rdfCreators {
				if usedRDF[j] {
					continue
				}
				if strings.ToLower(rdfCreators[j].Given+rdfCreators[j].Family) == full {
					if rdfCreators[j].Role == "editor" {
						hwCreators[i].Role = "editor"
					}
					usedRDF[j] = true
					break
				}
			}
		}
		p.Creators = hwCreators
		res.HasScholarlyMeta = true
	}

	// Keywords
	if _, hasKW := p.Extra["keywords"]; !hasKW {
		if kwVals := mc.hwAll("citation_keywords"); len(kwVals) > 0 {
			var tags []string
			for _, raw := range kwVals {
				for _, part := range strings.Split(raw, ";") {
					if t := cleanText(part); t != "" {
						tags = append(tags, t)
					}
				}
			}
			if len(tags) > 0 {
				p.Extra["keywords"] = tags
			}
		}
	}

	// Pages: Highwire firstpage/lastpage overrides RDF pages if present, else falls back to RDF pages
	rdfPages := splitPageRange(p.Pages)
	fp := strings.ReplaceAll(mc.hwFirst("citation_firstpage"), "–", "-")
	lp := strings.ReplaceAll(mc.hwFirst("citation_lastpage"), "–", "-")
	if strings.Contains(fp, "-") {
		parts := strings.SplitN(fp, "-", 2)
		fp = strings.TrimSpace(parts[0])
		if lp == "" {
			lp = strings.TrimSpace(parts[1])
		}
	}
	if strings.Contains(lp, "-") {
		parts := strings.SplitN(lp, "-", 2)
		if fp == "" {
			fp = strings.TrimSpace(parts[0])
		}
		lp = strings.TrimSpace(parts[1])
	}
	if fp == "" && len(rdfPages) > 0 {
		fp = rdfPages[0]
	}
	if lp == "" && len(rdfPages) > 1 {
		lp = rdfPages[1]
	}
	if fp != "" {
		if lp != "" && lp != fp {
			p.Pages = fp + "-" + lp
		} else {
			p.Pages = fp
		}
	}

	// Date fallback to citation_online_date vs citation_year (Embedded Metadata.js lines 501-518)
	if p.Date == "" {
		onlineDate := mc.hwFirst("citation_online_date")
		citYear := mc.hwFirst("citation_year")
		if onlineDate != "" && citYear != "" {
			onlineISO, _ := normalizeZoteroDate(onlineDate)
			if len(onlineISO) >= 4 && citYear < onlineISO[:4] {
				p.Date, p.Year = normalizeZoteroDate(citYear)
			} else {
				p.Date, p.Year = normalizeZoteroDate(onlineDate)
			}
		} else if onlineDate != "" {
			p.Date, p.Year = normalizeZoteroDate(onlineDate)
		} else if citYear != "" {
			p.Date, p.Year = normalizeZoteroDate(citYear)
		}
	}

	// ISSN: prefer citation_issn over citation_eissn
	for _, k := range []string{"citation_issn", "citation_eissn"} {
		if vals := mc.hwAll(k); len(vals) > 0 {
			var valid []string
			for _, raw := range vals {
				if c := cleanISSN(raw); c != "" {
					valid = append(valid, c)
				} else if t := cleanText(raw); t != "" {
					valid = append(valid, t)
				}
			}
			if len(valid) > 0 {
				p.Extra["issn"] = strings.Join(valid, ", ")
				break
			}
		}
	}

	// PDF URL
	if pdf := mc.hwFirst("citation_pdf_url"); pdf != "" {
		res.PDFCandidate = pdf
		res.HasScholarlyMeta = true
	}

	// PMID
	if pmid := mc.hwFirst("citation_pmid"); pmid != "" {
		p.PMID = pmid
		res.HasScholarlyMeta = true
	}

	// URL fallback
	if p.URL == "" {
		if u := mc.hwFirst("citation_abstract_html_url"); u != "" {
			p.URL = u
		} else if u := mc.hwFirst("citation_fulltext_html_url"); u != "" {
			p.URL = u
		}
	}
}

func splitPageRange(pages string) []string {
	if strings.TrimSpace(pages) == "" {
		return nil
	}
	norm := strings.ReplaceAll(pages, "–", "-")
	parts := strings.Split(norm, "-")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func applyParselyMetadata(rawJSON string, p *Patch) {
	var parsed struct {
		Title   string   `json:"title"`
		URL     string   `json:"url"`
		PubDate string   `json:"pub_date"`
		Author  string   `json:"author"`
		Tags    []string `json:"tags"`
	}
	if json.Unmarshal([]byte(rawJSON), &parsed) != nil {
		return
	}
	if p.Title == "" && cleanText(parsed.Title) != "" {
		p.Title = cleanText(parsed.Title)
	}
	if p.URL == "" && strings.TrimSpace(parsed.URL) != "" {
		p.URL = strings.TrimSpace(parsed.URL)
	}
	if p.Date == "" && strings.TrimSpace(parsed.PubDate) != "" {
		p.Date, p.Year = normalizeZoteroDate(parsed.PubDate)
	}
	if len(p.Creators) == 0 && cleanText(parsed.Author) != "" {
		cr := cleanZoteroAuthor(parsed.Author, "author", strings.Contains(parsed.Author, ","))
		if cr.Family != "" || cr.Literal != "" {
			p.Creators = append(p.Creators, cr)
		}
	}
	if _, ok := p.Extra["keywords"]; !ok && len(parsed.Tags) > 0 {
		p.Extra["keywords"] = parsed.Tags
	}
}

func finalizeEmbeddedMeta(pageURL string, res *embeddedMetaResult) {
	p := &res.Patch
	if p.DOI != "" {
		if norm, ok := cleanZoteroDOI(p.DOI); ok {
			p.DOI = norm
		}
	}
	if p.URL != "" {
		if abs := resolveAbsoluteURL(pageURL, p.URL); abs != "" {
			p.URL = abs
		}
	}
	if res.PDFCandidate != "" {
		if abs := resolveAbsoluteURL(pageURL, res.PDFCandidate); abs != "" {
			res.PDFCandidate = abs
		}
	}
	// Normalize tags from string if needed
	if rawTags, ok := p.Extra["keywords"].(string); ok {
		var tags []string
		sep := ","
		if strings.Contains(rawTags, ";") {
			sep = ";"
		}
		for _, t := range strings.Split(rawTags, sep) {
			if ct := cleanText(t); ct != "" {
				tags = append(tags, ct)
			}
		}
		if len(tags) > 0 {
			p.Extra["keywords"] = tags
		} else {
			delete(p.Extra, "keywords")
		}
	}
}

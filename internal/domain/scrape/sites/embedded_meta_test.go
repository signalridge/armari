package sites

import (
	"strings"
	"testing"

	"golang.org/x/net/html"

	"github.com/signalridge/armari/internal/domain/model"
)

func TestZoteroCleanAuthor_WesternAndCJK(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		role     string
		useComma bool
		want     model.Creator
	}{
		{
			name:     "western_last_first",
			raw:      "Knutson, Robert E.",
			role:     "author",
			useComma: true,
			want:     model.Creator{Family: "Knutson", Given: "Robert E.", Role: "author"},
		},
		{
			name:     "western_first_last",
			raw:      "Kaiming He",
			role:     "author",
			useComma: false,
			want:     model.Creator{Family: "He", Given: "Kaiming", Role: "author"},
		},
		{
			name:     "initials_without_spaces",
			raw:      "Vaswani, A.M.",
			role:     "author",
			useComma: true,
			want:     model.Creator{Family: "Vaswani", Given: "A. M.", Role: "author"},
		},
		{
			name:     "spanish_surname_two_parts",
			raw:      "García Márquez, Gabriel",
			role:     "author",
			useComma: true,
			want:     model.Creator{Family: "García Márquez", Given: "Gabriel", Role: "author"},
		},
		{
			name:     "cjk_compact_three_chars",
			raw:      "朱延平",
			role:     "author",
			useComma: false,
			want:     model.Creator{Literal: "朱延平", Role: "author"},
		},
		{
			name:     "cjk_spaced_chinese",
			raw:      "余 敏",
			role:     "author",
			useComma: false,
			want:     model.Creator{Family: "余", Given: "敏", Role: "author"},
		},
		{
			name:     "cjk_spaced_japanese",
			raw:      "山田 太郎",
			role:     "author",
			useComma: false,
			want:     model.Creator{Family: "山田", Given: "太郎", Role: "author"},
		},
		{
			name:     "cjk_comma_separated",
			raw:      "李, 娜",
			role:     "author",
			useComma: true,
			want:     model.Creator{Family: "李", Given: "娜", Role: "author"},
		},
		{
			name:     "korean_comma_separated",
			raw:      "Kim, Cheolsu",
			role:     "author",
			useComma: true,
			want:     model.Creator{Family: "Kim", Given: "Cheolsu", Role: "author"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := cleanZoteroAuthor(tc.raw, tc.role, tc.useComma)
			if got.Family != tc.want.Family || got.Given != tc.want.Given || got.Literal != tc.want.Literal || got.Role != tc.want.Role {
				t.Fatalf("cleanZoteroAuthor(%q, %v) = %+v, want %+v", tc.raw, tc.useComma, got, tc.want)
			}
		})
	}
}

func TestZoteroNormalizeDateAndIdentifiers(t *testing.T) {
	dateCases := []struct {
		raw      string
		wantISO  string
		wantYear int
	}{
		{"2024-05-13", "2024-05-13", 2024},
		{"2019/05/24", "2019-05-24", 2019},
		{"May 24, 2019", "2019-05-24", 2019},
		{"24 May 2019", "2019-05-24", 2019},
		{"2023年3月15日", "2023-03-15", 2023},
		{"2021年11月", "2021-11", 2021},
		{"Thu, 07 Oct 2026 15:45:06 GMT", "2026-10-07", 2026},
		{"2016", "2016", 2016},
	}
	for _, tc := range dateCases {
		iso, yr := normalizeZoteroDate(tc.raw)
		if iso != tc.wantISO || yr == nil || *yr != tc.wantYear {
			t.Errorf("normalizeZoteroDate(%q) = (%q, %v), want (%q, %d)", tc.raw, iso, yr, tc.wantISO, tc.wantYear)
		}
	}

	if got := cleanISBN("ISBN 978-0-306-40615-7 (hardcover)"); got != "9780306406157" {
		t.Fatalf("cleanISBN 13 = %q", got)
	}
	if got := cleanISBN("0-306-40615-2"); got != "0306406152" {
		t.Fatalf("cleanISBN 10 = %q", got)
	}
	if got := cleanISBN("978-0-306-40615-0"); got != "" {
		t.Fatalf("invalid ISBN checksum must return empty, got %q", got)
	}
	if got := cleanISSN("ISSN: 2076-3387"); got != "2076-3387" {
		t.Fatalf("cleanISSN = %q", got)
	}
	if got := cleanISSN("2076-3389"); got != "" {
		t.Fatalf("invalid ISSN checksum must return empty, got %q", got)
	}
	if doi, ok := cleanZoteroDOI("https://doi.org/10.1007/978-3-540-88682-2_1"); !ok || doi != "10.1007/978-3-540-88682-2_1" {
		t.Fatalf("cleanZoteroDOI = %q, %v", doi, ok)
	}
}

func TestEmbeddedMetadata_PrecedenceAndZoteroCases(t *testing.T) {
	t.Run("highwire_overrides_dc_og_and_jsonld", func(t *testing.T) {
		rawHTML := `<!doctype html><html><head>
		<title>Site Branding - Wrong Title</title>
		<meta name="citation_title" content="Highwire Canonical Title" />
		<meta name="citation_author" content="FIRST, ALICE; BOB SMITH" />
		<meta name="citation_journal_title" content="Journal of Testing" />
		<meta name="citation_journal_abbrev" content="J. Test." />
		<meta name="citation_volume" content="12" />
		<meta name="citation_issue" content="4" />
		<meta name="citation_firstpage" content="101" />
		<meta name="citation_lastpage" content="118" />
		<meta name="citation_publication_date" content="2023/08/15" />
		<meta name="citation_doi" content="10.1000/hw-test.1" />
		<meta name="citation_pdf_url" content="/articles/123.pdf" />
		<meta name="DC.Title" content="Dublin Core Should Lose" />
		<meta name="DC.Creator" content="Nobody, DC" />
		<meta property="og:title" content="OpenGraph Should Lose" />
		<script type="application/ld+json">{"@context":"https://schema.org","@type":"ScholarlyArticle","headline":"JSONLD Title","abstract":"Rich JSON-LD abstract."}</script>
		</head><body></body></html>`
		doc, err := html.Parse(strings.NewReader(rawHTML))
		if err != nil {
			t.Fatal(err)
		}
		em := extractEmbeddedMetadata(doc, "https://example.org/article/1", SiteSpec{})
		p := em.Patch
		if p.Title != "Highwire Canonical Title" {
			t.Fatalf("title = %q, want Highwire Canonical Title", p.Title)
		}
		if p.Venue != "Journal of Testing" || p.VenueShort != "J. Test." {
			t.Fatalf("venue = (%q, %q)", p.Venue, p.VenueShort)
		}
		if p.Volume != "12" || p.Issue != "4" || p.Pages != "101-118" {
			t.Fatalf("bib = vol:%q iss:%q pp:%q", p.Volume, p.Issue, p.Pages)
		}
		if p.DOI != "10.1000/hw-test.1" || p.Date != "2023-08-15" || p.Year == nil || *p.Year != 2023 {
			t.Fatalf("doi/date = %q / %q (%v)", p.DOI, p.Date, p.Year)
		}
		if p.Abstract != "Rich JSON-LD abstract." {
			t.Fatalf("expected JSON-LD abstract fallback, got %q", p.Abstract)
		}
		if em.PDFCandidate != "https://example.org/articles/123.pdf" {
			t.Fatalf("pdfCandidate = %q", em.PDFCandidate)
		}
		if len(p.Creators) != 2 || p.Creators[0].Family != "First" || p.Creators[1].Family != "Smith" {
			t.Fatalf("creators = %+v", p.Creators)
		}
	})

	t.Run("dc_prism_eprints_bepress_and_rdfa", func(t *testing.T) {
		rawHTML := `<!doctype html><html><head>
		<meta name="DC.Title" content="Dublin Core Repository Thesis" />
		<meta name="DC.Creator" content="Öberg, Anna" />
		<meta name="DC.Date" content="2020-06-01" />
		<meta name="DC.Identifier" content="urn:isbn:9780306406157" />
		<meta name="eprints.type" content="thesis" />
		<meta name="DC.Publisher" content="Uppsala University" />
		<link rel="alternate" type="application/x-bibtex" href="/record/1.bib" />
		</head><body></body></html>`
		doc, err := html.Parse(strings.NewReader(rawHTML))
		if err != nil {
			t.Fatal(err)
		}
		em := extractEmbeddedMetadata(doc, "https://diva-portal.org/record/1", SiteSpec{})
		if em.Patch.Title != "Dublin Core Repository Thesis" || em.Patch.Publisher != "Uppsala University" {
			t.Fatalf("unexpected DC patch: %+v", em.Patch)
		}
		if len(em.Patch.Creators) != 1 || em.Patch.Creators[0].Family != "Öberg" || em.Patch.Creators[0].Given != "Anna" {
			t.Fatalf("unexpected creators: %+v", em.Patch.Creators)
		}
		if em.Patch.Extra["isbn"] != "9780306406157" {
			t.Fatalf("expected cleaned isbn extra, got %+v", em.Patch.Extra)
		}
		if len(em.ExportLinks) != 1 || em.ExportLinks[0].Format != "bibtex" || em.ExportLinks[0].URL != "https://diva-portal.org/record/1.bib" {
			t.Fatalf("unexpected export links: %+v", em.ExportLinks)
		}
	})

	t.Run("dom_helpers_selectors", func(t *testing.T) {
		rawHTML := `<div id="main" class="alpha beta"><h1 data-test="HeroTitle">Hello <span>ignored</span> World</h1><p class="abs">Body text</p></div>`
		doc, err := html.Parse(strings.NewReader(rawHTML))
		if err != nil {
			t.Fatal(err)
		}
		if got := domText(domQueryFirst(doc, `div#main.alpha[id="MAIN" i] > p.abs`)); got != "Body text" {
			t.Fatalf("domQueryFirst = %q", got)
		}
		if got := domTextExcluding(domQueryFirst(doc, "h1"), "span"); got != "Hello World" {
			t.Fatalf("domTextExcluding = %q", got)
		}
	})
}

func TestZoteroUtils_ReviewFixesAndEdgeCases(t *testing.T) {
	t.Run("stripPubTitleSuffix_invalid_utf8_no_panic", func(t *testing.T) {
		got := stripPubTitleSuffix("Title\xff - Journal\xfe", "Journal\xfe")
		if !strings.HasPrefix(got, "Title") || strings.Contains(got, "Journal") {
			t.Fatalf("stripPubTitleSuffix invalid UTF-8 = %q, want prefix Title without Journal", got)
		}
		// Exact equal invalid UTF-8 should not panic or slice out of bounds.
		_ = stripPubTitleSuffix("Journal\xfe", "Journal\xfe")
		// Valid UTF-8 case-insensitive suffix removal with colon/dash/pipe separators.
		if got := stripPubTitleSuffix("Deep Learning Study — Nature Machine Intelligence", "Nature Machine Intelligence"); got != "Deep Learning Study" {
			t.Fatalf("stripPubTitleSuffix valid = %q", got)
		}
	})

	t.Run("docTitle_suffix_stripped_on_registry_parse", func(t *testing.T) {
		reg := DefaultSiteRegistry()
		// Generic page using <title> + prism.publicationName.
		genericHTML := `<!doctype html><html><head>
		<title>Attention Is All You Need | NeurIPS Proceedings</title>
		<meta name="prism.publicationName" content="NeurIPS Proceedings" />
		<meta name="citation_author" content="Vaswani, Ashish" />
		</head><body></body></html>`
		res, err := reg.ParseHTML("https://example.org/paper/1", genericHTML)
		if err != nil {
			t.Fatal(err)
		}
		if res.Patch.Title != "Attention Is All You Need" {
			t.Fatalf("generic docTitle suffix strip = %q, want %q", res.Patch.Title, "Attention Is All You Need")
		}

		// Nature page with DefaultVenue populated and title having "| Nature" suffix.
		natureHTML := `<!doctype html><html><head>
		<title>Quantum Advantage in Benchmarking | Nature</title>
		<meta property="og:title" content="Quantum Advantage in Benchmarking | Nature" />
		<meta name="citation_author" content="Smith, Alice" />
		</head><body><h1 class="c-article-title">Quantum Advantage in Benchmarking</h1></body></html>`
		nres, err := reg.ParseHTML("https://www.nature.com/articles/s41586-024-00001-x", natureHTML)
		if err != nil {
			t.Fatal(err)
		}
		if nres.Patch.Title != "Quantum Advantage in Benchmarking" {
			t.Fatalf("nature suffix strip = %q", nres.Patch.Title)
		}
	})

	t.Run("normalizeZoteroDate_ignores_clock_time_and_long_slash_dates", func(t *testing.T) {
		iso, y := normalizeZoteroDate("Dec 2020, 4:40 p.m.")
		if iso != "2020-12" || y == nil || *y != 2020 {
			t.Fatalf("Dec 2020, 4:40 p.m. = (%q, %v), want (2020-12, 2020)", iso, y)
		}
		longStr := strings.Repeat("word ", 30) + "01/02/2023"
		if len(longStr) <= 128 {
			t.Fatal("test setup error: expected len > 128")
		}
		iso2, _ := normalizeZoteroDate(longStr)
		if iso2 == "2023-01-02" {
			t.Fatalf("long string should skip slash date heuristic, got %q", iso2)
		}
	})

	t.Run("splitSemicolonTrim_and_cjk_comma_authors", func(t *testing.T) {
		parts := splitSemicolonTrim("Alpha； Beta、Gamma ; Delta")
		if len(parts) != 4 || parts[0] != "Alpha" || parts[1] != "Beta" || parts[2] != "Gamma" || parts[3] != "Delta" {
			t.Fatalf("splitSemicolonTrim = %+v", parts)
		}

		multi := processHighwireCreators([]string{"张三,李四"}, "author", "zh")
		if len(multi) != 2 || multi[0].Literal != "张三" || multi[1].Literal != "李四" {
			t.Fatalf("multi CJK comma = %+v", multi)
		}

		single := processHighwireCreators([]string{"李, 娜"}, "author", "zh")
		if len(single) != 1 || single[0].Family != "李" || single[0].Given != "娜" {
			t.Fatalf("single CJK last, first = %+v", single)
		}
	})
}

func TestEmbeddedMetadata_PrecedenceAndDOMFixes(t *testing.T) {
	t.Run("dc_beats_jsonld_for_creators_editors_and_identifier", func(t *testing.T) {
		rawHTML := `<!doctype html><html><head>
		<meta name="DC.Title" content="Dublin Core Title" />
		<meta name="DC.Creator" content="Alice, Author" />
		<meta name="eprints.editors_name" content="Bob, Editor" />
		<meta name="DC.Identifier" content="doi:10.5555/dc.beats.jsonld" />
		<script type="application/ld+json">{
			"@context":"https://schema.org",
			"@type":"ScholarlyArticle",
			"headline":"JSON-LD Headline",
			"author":[{"@type":"Person","name":"Wrong Author"}],
			"identifier":"10.5555/jsonld.loses"
		}</script>
		</head><body></body></html>`
		doc, err := html.Parse(strings.NewReader(rawHTML))
		if err != nil {
			t.Fatal(err)
		}
		em := extractStructuredEmbeddedMetadata(doc, "https://example.org/dc-vs-jsonld", SiteSpec{})
		p := em.Patch
		if p.Title != "Dublin Core Title" {
			t.Fatalf("title = %q, want Dublin Core Title", p.Title)
		}
		if p.DOI != "10.5555/dc.beats.jsonld" {
			t.Fatalf("DOI = %q, want 10.5555/dc.beats.jsonld", p.DOI)
		}
		if len(p.Creators) != 2 || p.Creators[0].Family != "Alice" || p.Creators[0].Role != "author" ||
			p.Creators[1].Family != "Bob" || p.Creators[1].Role != "editor" {
			t.Fatalf("creators = %+v", p.Creators)
		}
	})

	t.Run("highwire_duplicate_name_editor_role_preservation", func(t *testing.T) {
		rawHTML := `<!doctype html><html><head>
		<meta name="citation_title" content="Edited Volume" />
		<meta name="citation_author" content="Kim, Alex" />
		<meta name="citation_author" content="Alex Kim" />
		<meta name="DC.Creator" content="Kim, Alex" />
		<meta name="eprints.editors_name" content="Alex Kim" />
		</head><body></body></html>`
		doc, err := html.Parse(strings.NewReader(rawHTML))
		if err != nil {
			t.Fatal(err)
		}
		em := extractStructuredEmbeddedMetadata(doc, "https://example.org/dup-role", SiteSpec{})
		if len(em.Patch.Creators) != 2 {
			t.Fatalf("expected 2 creators, got %+v", em.Patch.Creators)
		}
		if em.Patch.Creators[0].Role != "author" || em.Patch.Creators[1].Role != "editor" {
			t.Fatalf("expected duplicate normalized name to preserve RDF author+editor roles via usedRDF, got %+v", em.Patch.Creators)
		}
	})

	t.Run("og_and_description_deferred_below_html_selectors_and_enhance", func(t *testing.T) {
		reg := DefaultSiteRegistry()
		// CNKI EnhanceHTML sets full abstract from #ChDivSummary; meta description must not shadow it.
		cnkiHTML := `<!doctype html><html><head>
		<meta name="description" content="Truncated SEO snippet..." />
		<meta property="og:title" content="Truncated OG Title" />
		<meta property="og:description" content="Truncated OG Abstract" />
		</head><body>
		<div class="wx-tit"><h1>真正的中文论文标题</h1></div>
		<span id="ChDivSummary">这是一段来自中国知网页面正文的完整中文摘要内容，长度明显超过 SEO 元标签的截断文本。</span>
		</body></html>`
		cnkiRes, err := reg.ParseHTML("https://kns.cnki.net/kcms2/article/abstract?v=abc", cnkiHTML)
		if err != nil {
			t.Fatal(err)
		}
		if cnkiRes.Patch.Title != "真正的中文论文标题" {
			t.Fatalf("CNKI title shadowed = %q", cnkiRes.Patch.Title)
		}
		if !strings.Contains(cnkiRes.Patch.Abstract, "完整中文摘要内容") {
			t.Fatalf("CNKI abstract shadowed by meta description = %q", cnkiRes.Patch.Abstract)
		}

		// Custom spec with HTMLSelectors for title/abstract must beat og:title / meta[name="description"].
		customReg := NewSiteRegistry([]SiteSpec{{
			ID:          "custom-html",
			DisplayName: "Custom HTML",
			Hosts:       []string{"custom.example.org"},
			HTMLSelectors: []SiteHTMLRule{
				{Field: "title", Tag: "h1", Attr: "class", Contains: "paper-title"},
				{Field: "abstract", Tag: "div", Attr: "class", Contains: "full-abstract"},
			},
		}}, SiteRegistryConfig{})
		customHTML := `<!doctype html><html><head>
		<meta name="description" content="Short description" />
		<meta property="og:title" content="OG Title" />
		<meta property="og:description" content="OG Description" />
		</head><body>
		<h1 class="paper-title">Full Selector Title</h1>
		<div class="full-abstract">Full Selector Abstract Paragraph</div>
		</body></html>`
		cres, err := customReg.ParseHTML("https://custom.example.org/item/1", customHTML)
		if err != nil {
			t.Fatal(err)
		}
		if cres.Patch.Title != "Full Selector Title" || cres.Patch.Abstract != "Full Selector Abstract Paragraph" {
			t.Fatalf("HTMLSelectors shadowed by OG/description: title=%q abs=%q", cres.Patch.Title, cres.Patch.Abstract)
		}
	})

	t.Run("byline_fixes_and_dom_helpers", func(t *testing.T) {
		// 1. "Alice Lim and Toby Walsh": "\bby[:\s]+" must not match "by" inside "Toby".
		html1 := `<html><head><title>Byline Test</title></head><body>
		<article><h1>Byline Test</h1><div class="byline">Alice Lim and Toby Walsh</div></article></body></html>`
		doc1, _ := html.Parse(strings.NewReader(html1))
		c1 := extractBylineAuthors(doc1, "Byline Test")
		if len(c1) != 2 || c1[0].Family != "Lim" || c1[1].Given != "Toby" || c1[1].Family != "Walsh" {
			t.Fatalf("byline 'Toby' regex bug: %+v", c1)
		}

		// 2. "By Smith, John (Univ. of X)": affiliation stripped, comma single-author preserved.
		html2 := `<html><head><title>Comma Single</title></head><body>
		<article><h1>Comma Single</h1><p class="byline">By Smith, John (Univ. of X)</p></article></body></html>`
		doc2, _ := html.Parse(strings.NewReader(html2))
		c2 := extractBylineAuthors(doc2, "Comma Single")
		if len(c2) != 1 || c2[0].Family != "Smith" || c2[0].Given != "John" {
			t.Fatalf("byline comma/affiliation = %+v", c2)
		}

		// 3. Nested .byline > .vcard must not duplicate author; multiple .byline picks closest to h1.
		html3 := `<html><head><title>Target Article</title></head><body>
		<aside><div class="sidebar"><div class="byline">Distant Sidebar Author</div></div></aside>
		<main><h1>Target Article</h1><div class="byline"><span class="vcard">Jane Doe</span></div></main>
		</body></html>`
		doc3, _ := html.Parse(strings.NewReader(html3))
		c3 := extractBylineAuthors(doc3, "Target Article")
		if len(c3) != 1 || c3[0].Family != "Doe" || c3[0].Given != "Jane" {
			t.Fatalf("nested/closest byline = %+v", c3)
		}

		// 4. DOM helpers: descendant-only matching, :first-child, and class-selector exclusion.
		domHTML := `<div class="list">
		  <div class="row item"><span class="item">Child Item Text</span><span class="miner">Hidden</span></div>
		  <div class="row"><span class="item">Second Child</span></div>
		</div>`
		domDoc, _ := html.Parse(strings.NewReader(domHTML))
		row := domQueryFirst(domDoc, ".row.item")
		if row == nil {
			t.Fatal("missing .row.item")
		}
		// Must match child span.item, NOT row itself!
		childItem := domQueryFirst(row, ".item")
		if childItem == nil || childItem == row || domText(childItem) != "Child Item Text" {
			t.Fatalf("domQueryFirst matched self or wrong node: node=%v text=%q", childItem == row, domText(childItem))
		}
		firstRow := domQueryFirst(domDoc, ".list .row:first-child")
		if firstRow != row {
			t.Fatalf(":first-child mismatch")
		}
		cleaned := domTextExcluding(row, ".miner")
		if cleaned != "Child Item Text" {
			t.Fatalf("domTextExcluding(.miner) = %q, want %q", cleaned, "Child Item Text")
		}
	})
}

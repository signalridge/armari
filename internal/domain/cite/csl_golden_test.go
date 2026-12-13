package cite

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// cslGoldenEntries returns a multilingual fixture covering Western and CJK
// names, multi-author et-al truncation, editors, translators, edited volumes,
// institutional literal authors, and CJK/Western punctuation edge cases.
func cslGoldenEntries() []Entry {
	return []Entry{
		{
			ID:    "p1",
			Type:  TypeArticle,
			Title: "Deep Residual Learning for Image Recognition",
			Creators: []Creator{
				{Family: "He", Given: "Kaiming", Role: RoleAuthor},
				{Family: "Zhang", Given: "Xiangyu", Role: RoleAuthor},
				{Family: "Ren", Given: "Shaoqing", Role: RoleAuthor},
				{Family: "Sun", Given: "Jian", Role: RoleAuthor},
			},
			Year:        2016,
			Date:        "2016-06",
			Venue:       "IEEE Transactions on Pattern Analysis and Machine Intelligence",
			VenueShort:  "IEEE Trans. Pattern Anal. Mach. Intell.",
			Volume:      "38",
			Issue:       "6",
			Pages:       "1120-1134",
			DOI:         "10.1109/TPAMI.2016.0001",
			Language:    "en",
			CitationKey: "he2016deep",
		},
		{
			ID:    "p2",
			Type:  TypeConference,
			Title: "Attention Is All You Need",
			Creators: []Creator{
				{Family: "Vaswani", Given: "Ashish", Role: RoleAuthor},
				{Family: "Shazeer", Given: "Noam", Role: RoleAuthor},
				{Family: "Guyon", Given: "Isabelle", Role: RoleEditor},
				{Family: "von Luxburg", Given: "Ulrike", Role: RoleEditor},
			},
			Year:        2017,
			Date:        "2017-12",
			Venue:       "Advances in Neural Information Processing Systems",
			Pages:       "5998-6008",
			Publisher:   "Curran Associates",
			Language:    "en",
			CitationKey: "vaswani2017attention",
			Extra: map[string]any{
				"address": "Red Hook, NY",
			},
		},
		{
			ID:    "p3",
			Type:  TypeBook,
			Title: "Discipline and Punish: The Birth of the Prison",
			Creators: []Creator{
				{Family: "Foucault", Given: "Michel", Role: RoleAuthor},
				{Family: "Sheridan", Given: "Alan", Role: RoleTranslator},
			},
			Year:        1995,
			Publisher:   "Vintage Books",
			Language:    "en",
			CitationKey: "foucault1995discipline",
			Extra: map[string]any{
				"address": "New York",
				"edition": "2",
			},
		},
		{
			ID:    "p4",
			Type:  TypeBook,
			Title: "Deep Learning Foundations",
			Creators: []Creator{
				{Family: "Goodfellow", Given: "Ian", Role: RoleEditor},
				{Family: "Bengio", Given: "Yoshua", Role: RoleEditor},
			},
			Year:        2016,
			Publisher:   "MIT Press",
			Language:    "en",
			CitationKey: "goodfellow2016deep",
			Extra: map[string]any{
				"address": "Cambridge, MA",
			},
		},
		{
			ID:    "p5",
			Type:  TypeArticle,
			Title: "面向大语言模型的学术文献知识图谱构建方法",
			Creators: []Creator{
				{Family: "张", Given: "伟", Role: RoleAuthor},
				{Family: "李", Given: "娜", Role: RoleAuthor},
				{Family: "王", Given: "强", Role: RoleAuthor},
				{Family: "刘", Given: "洋", Role: RoleAuthor},
			},
			Year:        2024,
			Date:        "2024-03",
			Venue:       "计算机学报",
			Volume:      "47",
			Issue:       "3",
			Pages:       "512-528",
			DOI:         "10.11897/SP.J.1016.2024.00512",
			Language:    "zh-CN",
			CitationKey: "zhang2024mianxiang",
		},
		{
			ID:    "p6",
			Type:  TypeBook,
			Title: "计算机程序设计艺术：第1卷",
			Creators: []Creator{
				{Family: "Knuth", Given: "Donald E.", Role: RoleAuthor},
				{Family: "苏", Given: "运霖", Role: RoleTranslator},
			},
			Year:        2016,
			Publisher:   "人民邮电出版社",
			Language:    "zh-CN",
			CitationKey: "knuth2016taocp",
			Extra: map[string]any{
				"address": "北京",
				"edition": "3",
			},
		},
		{
			ID:    "p7",
			Type:  TypeChapter,
			Title: "什么是可复现的学术引用？",
			Creators: []Creator{
				{Family: "陈", Given: "明", Role: RoleAuthor},
				{Family: "赵", Given: "敏", Role: RoleAuthor},
				{Family: "周", Given: "涛", Role: RoleEditor},
			},
			Year:        2023,
			Venue:       "数字人文与科学计量学文集",
			Pages:       "45-68",
			Publisher:   "清华大学出版社",
			Language:    "zh-CN",
			CitationKey: "chen2023shenme",
			Extra: map[string]any{
				"address": "北京",
			},
		},
		{
			ID:    "p8",
			Type:  TypeChapter,
			Title: "Why Open Citation Standards Matter?",
			Creators: []Creator{
				{Literal: "World Health Organization", Role: RoleAuthor},
				{Family: "Doe", Given: "Jane", Role: RoleEditor},
			},
			Year:        2022,
			Venue:       "Handbook of Scholarly Publishing",
			Pages:       "101-125",
			Publisher:   "Academic Press",
			Language:    "en",
			CitationKey: "who2022why",
			Extra: map[string]any{
				"address": "London",
			},
		},
	}
}

func TestFormatCSLGoldenStyles(t *testing.T) {
	entries := cslGoldenEntries()

	cases := []struct {
		name       string
		style      string
		locale     string
		goldenFile string
	}{
		{
			name:       "APA 7th (en-US)",
			style:      StyleAPA,
			locale:     "en-US",
			goldenFile: "apa.en-US.bib.golden",
		},
		{
			name:       "GB/T 7714-2015 numeric (zh-CN)",
			style:      StyleGBT7714,
			locale:     "zh-CN",
			goldenFile: "gb-t-7714-2015.zh-CN.bib.golden",
		},
		{
			name:       "IEEE (en-US)",
			style:      StyleIEEE,
			locale:     "en-US",
			goldenFile: "ieee.en-US.bib.golden",
		},
		{
			name:       "Chicago 18th author-date (en-US)",
			style:      StyleChicagoAuthorDate,
			locale:     "en-US",
			goldenFile: "chicago-author-date.en-US.bib.golden",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := FormatCSL(entries, CSLFormatOptions{
				Style:  tc.style,
				Locale: tc.locale,
				Mode:   CSLModeBibliography,
			})
			if err != nil {
				t.Fatalf("FormatCSL(%s, %s): %v", tc.style, tc.locale, err)
			}

			goldenPath := filepath.Join("testdata", "csl", tc.goldenFile)
			wantBytes, err := os.ReadFile(goldenPath)
			if err != nil {
				t.Fatalf("read golden %s: %v", goldenPath, err)
			}
			want := strings.TrimSpace(string(wantBytes))
			got := strings.TrimSpace(res.Text)
			if got != want {
				t.Fatalf("bibliography mismatch for %s:\n--- GOT ---\n%s\n--- WANT ---\n%s", tc.name, got, want)
			}

			if len(res.Items) != len(entries) {
				t.Fatalf("expected %d formatted items, got %d", len(entries), len(res.Items))
			}
			if !strings.Contains(res.HTML, `class="csl-bib-body"`) || !strings.Contains(res.HTML, `class="csl-entry"`) {
				t.Fatalf("expected structured CSL HTML wrapper, got: %s", res.HTML)
			}
		})
	}
}

func TestFormatCSLInTextAndHTMLAndLocaleOverride(t *testing.T) {
	entries := cslGoldenEntries()

	// 1. APA in-text citation for 4-author English article -> (He et al., 2016)
	apaCite, err := FormatCSL(entries[:1], CSLFormatOptions{
		Style:  StyleAPA,
		Locale: "en-US",
		Mode:   CSLModeCitation,
	})
	if err != nil {
		t.Fatalf("APA in-text: %v", err)
	}
	if apaCite.Text != "(He et al., 2016)" {
		t.Fatalf("APA in-text = %q, want %q", apaCite.Text, "(He et al., 2016)")
	}

	// 2. APA in-text citation for 4-author Chinese article in zh-CN locale -> (张伟等, 2024) or (张伟 等, 2024)
	apaZhCite, err := FormatCSL([]Entry{entries[4]}, CSLFormatOptions{
		Style:  StyleAPA,
		Locale: "zh-CN",
		Mode:   CSLModeCitation,
	})
	if err != nil {
		t.Fatalf("APA zh-CN in-text: %v", err)
	}
	if !strings.Contains(apaZhCite.Text, "张伟") || !strings.Contains(apaZhCite.Text, "等") || !strings.Contains(apaZhCite.Text, "2024") {
		t.Fatalf("APA zh-CN in-text unexpected: %q", apaZhCite.Text)
	}

	// 3. GB/T 7714-2015 in-text numeric citation -> [1] and HTML <sup>[1]</sup>
	gbCite, err := FormatCSL(entries[:2], CSLFormatOptions{
		Style: StyleGBT7714,
		Mode:  CSLModeCitation,
	})
	if err != nil {
		t.Fatalf("GB/T 7714 in-text: %v", err)
	}
	if gbCite.Locale != "zh-CN" {
		t.Fatalf("GB/T 7714 default locale = %q, want zh-CN", gbCite.Locale)
	}
	if gbCite.Text != "[1,2]" && gbCite.Text != "[1–2]" && gbCite.Text != "[1-2]" {
		t.Fatalf("GB/T 7714 in-text unexpected: %q", gbCite.Text)
	}
	if !strings.Contains(gbCite.HTML, "<sup>") {
		t.Fatalf("expected superscript HTML for GB/T 7714 in-text citation, got %q", gbCite.HTML)
	}

	// 4. IEEE HTML preserves italics for journal title and escapes HTML characters safely.
	htmlTestEntry := entries[0]
	htmlTestEntry.Title = "A < B & C > D"
	ieeeRes, err := FormatCSL([]Entry{htmlTestEntry}, CSLFormatOptions{
		Style:  StyleIEEE,
		Locale: "en-US",
		Mode:   CSLModeBibliography,
	})
	if err != nil {
		t.Fatalf("IEEE HTML escape: %v", err)
	}
	if !strings.Contains(ieeeRes.HTML, "<i>IEEE Trans. Pattern Anal. Mach. Intell.</i>") {
		t.Fatalf("expected italic venue in IEEE HTML, got: %s", ieeeRes.HTML)
	}
	if !strings.Contains(ieeeRes.HTML, "A &lt; B &amp; C &gt; D") {
		t.Fatalf("expected HTML-escaped title in IEEE HTML, got: %s", ieeeRes.HTML)
	}
	if !strings.Contains(ieeeRes.Text, "A < B & C > D") {
		t.Fatalf("expected unescaped title in IEEE plain text, got: %s", ieeeRes.Text)
	}

	// 5. Listed bundled styles match all four required styles.
	styles := ListBundledCSLStyles()
	if len(styles) != 4 {
		t.Fatalf("expected 4 bundled styles, got %d", len(styles))
	}
}

func TestFormatCSLEdgeCasesAndCustomXML(t *testing.T) {
	// 1. APA 21+ authors uses et-al-use-last="true" (first 19, ellipsis, last).
	var authors22 []Creator
	for i := 1; i <= 22; i++ {
		authors22 = append(authors22, Creator{
			Family: "Author" + string(rune('A'+(i-1)%26)),
			Given:  "Test",
			Role:   RoleAuthor,
		})
	}
	res22, err := FormatCSL([]Entry{{
		ID:          "many",
		Type:        TypeArticle,
		Title:       "Large Collaboration Paper",
		Creators:    authors22,
		Year:        2025,
		Venue:       "Nature",
		CitationKey: "author2025large",
	}}, CSLFormatOptions{Style: StyleAPA, Locale: "en-US"})
	if err != nil {
		t.Fatalf("APA 22 authors: %v", err)
	}
	if !strings.Contains(res22.Text, "…") || !strings.Contains(res22.Text, "AuthorV, T.") {
		t.Fatalf("expected APA 21+ ellipsis + last author, got: %s", res22.Text)
	}

	// 2. IEEE 7+ authors truncates to 1 + italic et al.
	resIEEE7, err := FormatCSL([]Entry{{
		ID:          "ieee7",
		Type:        TypeArticle,
		Title:       "Seven Authors Study",
		Creators:    authors22[:7],
		Year:        2025,
		Venue:       "IEEE Access",
		CitationKey: "author2025seven",
	}}, CSLFormatOptions{Style: StyleIEEE, Locale: "en-US"})
	if err != nil {
		t.Fatalf("IEEE 7 authors: %v", err)
	}
	if !strings.Contains(resIEEE7.HTML, "<i>et al.</i>") {
		t.Fatalf("expected italic et al. in IEEE HTML, got: %s", resIEEE7.HTML)
	}

	// 3. Missing date renders localized no-date term in APA (en-US -> n.d., zh-CN -> 日期不详).
	noDateEntry := []Entry{{
		ID:       "nodate",
		Type:     TypeWebpage,
		Title:    "Undated Specification",
		Creators: []Creator{{Family: "Smith", Given: "Alex", Role: RoleAuthor}},
		URL:      "https://example.org/spec",
	}}
	apaNoDateEn, err := FormatCSL(noDateEntry, CSLFormatOptions{Style: StyleAPA, Locale: "en-US"})
	if err != nil {
		t.Fatalf("APA undated en-US: %v", err)
	}
	if !strings.Contains(apaNoDateEn.Text, "(n.d.)") {
		t.Fatalf("expected (n.d.) for undated APA en-US, got: %s", apaNoDateEn.Text)
	}
	apaNoDateZh, err := FormatCSL(noDateEntry, CSLFormatOptions{Style: StyleAPA, Locale: "zh-CN"})
	if err != nil {
		t.Fatalf("APA undated zh-CN: %v", err)
	}
	if !strings.Contains(apaNoDateZh.Text, "(不详)") {
		t.Fatalf("expected (不详) for undated APA zh-CN, got: %s", apaNoDateZh.Text)
	}

	// 4. All bundled locales (en-US, zh-CN, zh-TW, de-DE, ar) execute cleanly.
	for _, loc := range ListBundledCSLLocales() {
		out, err := FormatCSL(cslGoldenEntries()[:2], CSLFormatOptions{Style: StyleAPA, Locale: loc})
		if err != nil {
			t.Fatalf("FormatCSL(apa, %s): %v", loc, err)
		}
		if strings.TrimSpace(out.Text) == "" {
			t.Fatalf("FormatCSL(apa, %s) returned empty text", loc)
		}
	}

	// 5. Custom CSL 1.0.2 XML executes through FormatCSLWithXML.
	customXML := []byte(`<?xml version="1.0" encoding="utf-8"?>
<style xmlns="http://purl.org/net/xbiblio/csl" class="in-text" version="1.0">
  <info><title>Minimal Custom</title><id>custom-min</id></info>
  <bibliography>
    <layout suffix=".">
      <group delimiter=" — ">
        <names variable="author"><name form="short" and="text"/></names>
        <text variable="title" font-style="italic"/>
        <date variable="issued"><date-part name="year"/></date>
      </group>
    </layout>
  </bibliography>
</style>`)
	customOut, err := formatCSLWithXML(cslGoldenEntries()[:1], customXML, CSLFormatOptions{Style: "custom-min"})
	if err != nil {
		t.Fatalf("formatCSLWithXML: %v", err)
	}
	if customOut.Text != "He, Zhang, Ren, and Sun — Deep Residual Learning for Image Recognition — 2016." {
		t.Fatalf("unexpected custom XML output: %q", customOut.Text)
	}
	if !strings.Contains(customOut.HTML, "<i>Deep Residual Learning for Image Recognition</i>") {
		t.Fatalf("expected italic title in custom XML HTML, got: %q", customOut.HTML)
	}

	// 6. Invalid style / locale / mode return errors.
	if _, err := FormatCSL(noDateEntry, CSLFormatOptions{Style: "nonexistent"}); err == nil {
		t.Fatal("expected error for unsupported style")
	}
	if _, err := FormatCSL(noDateEntry, CSLFormatOptions{Style: StyleAPA, Locale: "xx-YY"}); err == nil {
		t.Fatal("expected error for unsupported locale")
	}
	if _, err := FormatCSL(noDateEntry, CSLFormatOptions{Style: StyleAPA, Mode: "invalid"}); err == nil {
		t.Fatal("expected error for unsupported mode")
	}

	// 7. Empty input returns empty result without error.
	emptyRes, err := FormatCSL(nil, CSLFormatOptions{Style: StyleAPA})
	if err != nil || emptyRes.Text != "" || len(emptyRes.Items) != 0 {
		t.Fatalf("unexpected empty input result: %+v err=%v", emptyRes, err)
	}
}

func TestCSLBridgeRichMetadataAndLocators(t *testing.T) {
	entry := Entry{
		ID:    "p-meta",
		Type:  TypeWebpage,
		Title: "A Treatise on Particles and Access Dates",
		Creators: []Creator{
			{
				Family:              "Beethoven",
				Given:               "Ludwig",
				NonDroppingParticle: "van",
				Suffix:              "Jr.",
				CommaSuffix:         true,
				Role:                RoleAuthor,
			},
			{
				Family:           "Humboldt",
				Given:            "Alexander",
				DroppingParticle: "von",
				Role:             RoleEditor,
			},
		},
		Year: 2024,
		Date: "2024-03-15",
		URL:  "https://example.org/treatise",
		Extra: map[string]any{
			"accessed":    "2026-11-20",
			"title_short": "Treatise",
			"event_title": "Symposium on CSL",
			"event_place": "Vienna",
			"status":      "forthcoming",
			"number":      "TR-2024-07",
		},
	}

	raw, err := ExportCSLJSON([]Entry{entry})
	if err != nil {
		t.Fatalf("ExportCSLJSON: %v", err)
	}
	jsonText := string(raw)
	for _, want := range []string{
		`"accessed"`,
		`"non-dropping-particle": "van"`,
		`"dropping-particle": "von"`,
		`"suffix": "Jr."`,
		`"comma-suffix": true`,
		`"title-short": "Treatise"`,
		`"event-title": "Symposium on CSL"`,
		`"event-place": "Vienna"`,
		`"status": "forthcoming"`,
		`"number": "TR-2024-07"`,
	} {
		if !strings.Contains(jsonText, want) {
			t.Errorf("ExportCSLJSON missing %s in:\n%s", want, jsonText)
		}
	}

	imp := ParseCSLJSONString(jsonText)
	if len(imp.Errors) > 0 || len(imp.Entries) != 1 {
		t.Fatalf("ParseCSLJSONString errors=%v len=%d", imp.Errors, len(imp.Entries))
	}
	rt := imp.Entries[0]
	if len(rt.Creators) != 2 {
		t.Fatalf("round-tripped creators len = %d, want 2", len(rt.Creators))
	}
	if rt.Creators[0].NonDroppingParticle != "van" || rt.Creators[0].Suffix != "Jr." || !rt.Creators[0].CommaSuffix {
		t.Errorf("author particles/suffix lost in round-trip: %+v", rt.Creators[0])
	}
	if rt.Creators[1].DroppingParticle != "von" {
		t.Errorf("editor dropping-particle lost in round-trip: %+v", rt.Creators[1])
	}
	for k, want := range map[string]string{
		"accessed":    "2026-11-20",
		"title_short": "Treatise",
		"event_title": "Symposium on CSL",
		"event_place": "Vienna",
		"status":      "forthcoming",
		"number":      "TR-2024-07",
	} {
		if got := rt.extraString(k); got != want {
			t.Errorf("round-trip extra[%q] = %q, want %q", k, got, want)
		}
	}

	// Verify GB/T 7714-2015 renders the accessed date [2026-11-20] for online resources.
	gbt, err := FormatCSL([]Entry{entry}, CSLFormatOptions{
		Style: StyleGBT7714,
		Mode:  CSLModeBibliography,
	})
	if err != nil {
		t.Fatalf("FormatCSL(GB/T): %v", err)
	}
	if !strings.Contains(gbt.Text, "2026-11-20") {
		t.Errorf("GB/T 7714 output missing accessed date 2026-11-20: %q", gbt.Text)
	}

	// Verify FormatCSL supports per-item locators in citation mode.
	locRes, err := FormatCSL([]Entry{entry}, CSLFormatOptions{
		Style:  StyleAPA,
		Locale: "en-US",
		Mode:   CSLModeCitation,
		Locators: map[string]CSLLocator{
			"p-meta": {Locator: "42-45", Label: "page", Prefix: "see "},
		},
	})
	if err != nil {
		t.Fatalf("FormatCSL(APA citation + locator): %v", err)
	}
	if !strings.Contains(locRes.Text, "see ") || !strings.Contains(locRes.Text, "pp. 42–45") {
		t.Errorf("APA citation with locator = %q, want prefix 'see ' and 'pp. 42–45'", locRes.Text)
	}
}

func TestFormatCSLMixedZhEnPinyinSortYearSuffixAndNumericRenumbering(t *testing.T) {
	// Deliberately pass authors out of pinyin order (张, 王, 李, 安) mixed with
	// English authors so sorting depends on locale-aware collation.
	mixedEntries := []Entry{
		{
			ID:          "zh-zhang",
			Type:        TypeArticle,
			Title:       "基于图神经网络的引文分析",
			Creators:    []Creator{{Family: "张", Given: "伟", Role: RoleAuthor}},
			Year:        2023,
			Venue:       "软件学报",
			Language:    "zh-CN",
			CitationKey: "zhang2023jiyu",
		},
		{
			ID:          "en-smith",
			Type:        TypeArticle,
			Title:       "Structured Citation Indexing",
			Creators:    []Creator{{Family: "Smith", Given: "John", Role: RoleAuthor}},
			Year:        2022,
			Venue:       "Journal of Documentation",
			Language:    "en",
			CitationKey: "smith2022structured",
		},
		{
			ID:          "zh-wang",
			Type:        TypeBook,
			Title:       "数字图书馆导论",
			Creators:    []Creator{{Family: "王", Given: "芳", Role: RoleAuthor}},
			Year:        2021,
			Publisher:   "科学出版社",
			Language:    "zh-CN",
			CitationKey: "wang2021shuzi",
		},
		{
			ID:          "en-adams",
			Type:        TypeBook,
			Title:       "Academic Knowledge Graphs",
			Creators:    []Creator{{Family: "Adams", Given: "Claire", Role: RoleAuthor}},
			Year:        2020,
			Publisher:   "MIT Press",
			Language:    "en",
			CitationKey: "adams2020academic",
		},
		{
			ID:          "zh-li",
			Type:        TypeArticle,
			Title:       "中文文献计量研究综述",
			Creators:    []Creator{{Family: "李", Given: "娜", Role: RoleAuthor}},
			Year:        2024,
			Venue:       "情报学报",
			Language:    "zh-CN",
			CitationKey: "li2024zhongwen",
		},
		{
			ID:          "zh-an",
			Type:        TypeArticle,
			Title:       "学术规范与引用格式演进",
			Creators:    []Creator{{Family: "安", Given: "明", Role: RoleAuthor}},
			Year:        2019,
			Venue:       "中国图书馆学报",
			Language:    "zh-CN",
			CitationKey: "an2019xueshu",
		},
	}

	assertPinyinAuthorOrder := func(t *testing.T, label string, items []CSLFormattedItem) {
		t.Helper()
		pos := make(map[string]int, len(items))
		for i, it := range items {
			pos[it.PaperID] = i
		}
		pinyinChain := []string{"zh-an", "zh-li", "zh-wang", "zh-zhang"}
		for i := 0; i < len(pinyinChain)-1; i++ {
			a, b := pinyinChain[i], pinyinChain[i+1]
			if pos[a] >= pos[b] {
				gotOrder := make([]string, len(items))
				for idx, it := range items {
					gotOrder[idx] = it.PaperID
				}
				t.Fatalf("%s: expected %s before %s (pinyin 安 < 李 < 王 < 张), got order %v", label, a, b, gotOrder)
			}
		}
		if pos["en-adams"] >= pos["en-smith"] {
			t.Fatalf("%s: expected en-adams before en-smith, got %d vs %d", label, pos["en-adams"], pos["en-smith"])
		}
	}

	t.Run("APA zh-CN mixed Chinese/English sorted by pinyin", func(t *testing.T) {
		res, err := FormatCSL(mixedEntries, CSLFormatOptions{
			Style:  StyleAPA,
			Locale: "zh-CN",
			Mode:   CSLModeBibliography,
		})
		if err != nil {
			t.Fatalf("FormatCSL(APA, zh-CN): %v", err)
		}
		assertPinyinAuthorOrder(t, "APA zh-CN", res.Items)
		wantOrder := []string{"en-adams", "en-smith", "zh-an", "zh-li", "zh-wang", "zh-zhang"}
		if len(res.Items) != len(wantOrder) {
			t.Fatalf("APA zh-CN items len = %d, want %d", len(res.Items), len(wantOrder))
		}
		for i, wantID := range wantOrder {
			if res.Items[i].PaperID != wantID {
				t.Fatalf("APA zh-CN item[%d] = %q, want %q (full text:\n%s)", i, res.Items[i].PaperID, wantID, res.Text)
			}
		}
		wantText := strings.Join([]string{
			"Adams, C. (2020). Academic Knowledge Graphs. MIT Press.",
			"Smith, J. (2022). Structured Citation Indexing. Journal of Documentation.",
			"安明. (2019). 学术规范与引用格式演进. 中国图书馆学报.",
			"李娜. (2024). 中文文献计量研究综述. 情报学报.",
			"王芳. (2021). 数字图书馆导论. 科学出版社.",
			"张伟. (2023). 基于图神经网络的引文分析. 软件学报.",
		}, "\n")
		if strings.TrimSpace(res.Text) != wantText {
			t.Fatalf("APA zh-CN bibliography mismatch:\n--- GOT ---\n%s\n--- WANT ---\n%s", strings.TrimSpace(res.Text), wantText)
		}
	})

	t.Run("APA zh-TW also uses pinyin collation for zh-*", func(t *testing.T) {
		res, err := FormatCSL(mixedEntries, CSLFormatOptions{
			Style:  StyleAPA,
			Locale: "zh-TW",
			Mode:   CSLModeBibliography,
		})
		if err != nil {
			t.Fatalf("FormatCSL(APA, zh-TW): %v", err)
		}
		assertPinyinAuthorOrder(t, "APA zh-TW", res.Items)
	})

	t.Run("GB/T 7714 author-sorted mixed Chinese/English sorted by pinyin", func(t *testing.T) {
		// Bundled gb-t-7714-2015 is numeric (citation-order); verify GB/T 7714
		// author-date sorting with a GB/T 7714 author-sorted stylesheet.
		const gbtAuthorDateXML = `<?xml version="1.0" encoding="utf-8"?>
<style xmlns="http://purl.org/net/xbiblio/csl" class="in-text" version="1.0" name-as-sort-order="all" sort-separator=" " initialize-with=" " initialize-with-hyphen="false" default-locale="zh-CN">
  <info><title>GB/T 7714 Author-Date</title><id>gb-t-7714-2015-author-date-test</id></info>
  <macro name="author">
    <names variable="author">
      <name delimiter=", "/>
    </names>
  </macro>
  <citation disambiguate-add-year-suffix="true">
    <layout prefix="(" suffix=")" delimiter="; ">
      <group delimiter=", ">
        <names variable="author"><name form="short"/></names>
        <date variable="issued"><date-part name="year"/></date>
      </group>
    </layout>
  </citation>
  <bibliography>
    <sort>
      <key macro="author"/>
      <key variable="issued"/>
      <key variable="title"/>
    </sort>
    <layout suffix=".">
      <group delimiter=". ">
        <text macro="author"/>
        <text variable="title"/>
        <date variable="issued"><date-part name="year"/></date>
      </group>
    </layout>
  </bibliography>
</style>`
		res, err := formatCSLWithXML(mixedEntries, []byte(gbtAuthorDateXML), CSLFormatOptions{
			Style:  "gb-t-7714-2015-author-date-test",
			Locale: "zh-CN",
			Mode:   CSLModeBibliography,
		})
		if err != nil {
			t.Fatalf("formatCSLWithXML(GB/T author-date): %v", err)
		}
		assertPinyinAuthorOrder(t, "GB/T 7714 author-date", res.Items)
		wantText := strings.Join([]string{
			"Adams C. Academic Knowledge Graphs. 2020.",
			"Smith J. Structured Citation Indexing. 2022.",
			"安明. 学术规范与引用格式演进. 2019.",
			"李娜. 中文文献计量研究综述. 2024.",
			"王芳. 数字图书馆导论. 2021.",
			"张伟. 基于图神经网络的引文分析. 2023.",
		}, "\n")
		if strings.TrimSpace(res.Text) != wantText {
			t.Fatalf("GB/T 7714 author-date mismatch:\n--- GOT ---\n%s\n--- WANT ---\n%s", strings.TrimSpace(res.Text), wantText)
		}
	})

	t.Run("Non-zh CLDR locale collation (sv-SE vs de-DE)", func(t *testing.T) {
		euEntries := []Entry{
			{
				ID:       "ozil",
				Type:     TypeBook,
				Title:    "Alpha",
				Creators: []Creator{{Family: "Özil", Given: "M.", Role: RoleAuthor}},
				Year:     2020,
			},
			{
				ID:       "ozz",
				Type:     TypeBook,
				Title:    "Beta",
				Creators: []Creator{{Family: "Ozz", Given: "A.", Role: RoleAuthor}},
				Year:     2020,
			},
			{
				ID:       "zeta",
				Type:     TypeBook,
				Title:    "Gamma",
				Creators: []Creator{{Family: "Zeta", Given: "B.", Role: RoleAuthor}},
				Year:     2020,
			},
		}
		svRes, err := FormatCSL(euEntries, CSLFormatOptions{Style: StyleAPA, Locale: "sv-SE", Mode: CSLModeBibliography})
		if err != nil {
			t.Fatalf("FormatCSL(sv-SE): %v", err)
		}
		if len(svRes.Items) != 3 || svRes.Items[0].PaperID != "ozz" || svRes.Items[1].PaperID != "zeta" || svRes.Items[2].PaperID != "ozil" {
			t.Fatalf("sv-SE order unexpected: %+v", svRes.Items)
		}

		deRes, err := FormatCSL(euEntries, CSLFormatOptions{Style: StyleAPA, Locale: "de-DE", Mode: CSLModeBibliography})
		if err != nil {
			t.Fatalf("FormatCSL(de-DE): %v", err)
		}
		if len(deRes.Items) != 3 || deRes.Items[0].PaperID != "ozil" || deRes.Items[1].PaperID != "ozz" || deRes.Items[2].PaperID != "zeta" {
			t.Fatalf("de-DE order unexpected: %+v", deRes.Items)
		}
	})

	t.Run("Same-author same-year pair 2020a/2020b", func(t *testing.T) {
		pair := []Entry{
			{
				ID:          "s-zeta",
				Type:        TypeArticle,
				Title:       "Zeta Systems",
				Creators:    []Creator{{Family: "Smith", Given: "Alice", Role: RoleAuthor}},
				Year:        2020,
				Venue:       "Journal A",
				CitationKey: "smith2020zeta",
			},
			{
				ID:          "s-alpha",
				Type:        TypeArticle,
				Title:       "Alpha Systems",
				Creators:    []Creator{{Family: "Smith", Given: "Alice", Role: RoleAuthor}},
				Year:        2020,
				Venue:       "Journal B",
				CitationKey: "smith2020alpha",
			},
		}
		bibRes, err := FormatCSL(pair, CSLFormatOptions{
			Style:  StyleAPA,
			Locale: "en-US",
			Mode:   CSLModeBibliography,
		})
		if err != nil {
			t.Fatalf("APA 2020a/2020b bib: %v", err)
		}
		if len(bibRes.Items) != 2 || bibRes.Items[0].PaperID != "s-alpha" || bibRes.Items[1].PaperID != "s-zeta" {
			t.Fatalf("expected [s-alpha, s-zeta], got %+v", bibRes.Items)
		}
		if !strings.Contains(bibRes.Items[0].Text, "(2020a)") || !strings.Contains(bibRes.Items[1].Text, "(2020b)") {
			t.Fatalf("expected 2020a and 2020b in bibliography:\n%s", bibRes.Text)
		}

		citeRes, err := FormatCSL(pair, CSLFormatOptions{
			Style:  StyleAPA,
			Locale: "en-US",
			Mode:   CSLModeCitation,
		})
		if err != nil {
			t.Fatalf("APA 2020a/2020b cite: %v", err)
		}
		if citeRes.Text != "(Smith, 2020b, 2020a)" && citeRes.Text != "(Smith, 2020a, 2020b)" {
			t.Fatalf("unexpected 2020a/2020b in-text citation: %q", citeRes.Text)
		}
		if !strings.Contains(citeRes.Text, "2020a") || !strings.Contains(citeRes.Text, "2020b") {
			t.Fatalf("missing 2020a/2020b in citation output: %q", citeRes.Text)
		}
	})

	t.Run("Numeric renumbering across multi-item formatting", func(t *testing.T) {
		p1 := mixedEntries[0] // zhang
		p2 := mixedEntries[1] // smith
		p3 := mixedEntries[2] // wang

		for _, style := range []string{StyleGBT7714, StyleIEEE} {
			first, err := FormatCSL([]Entry{p1, p2}, CSLFormatOptions{
				Style: style,
				Mode:  CSLModeCitation,
			})
			if err != nil {
				t.Fatalf("%s initial cite: %v", style, err)
			}
			if len(first.Items) != 2 || first.Items[0].PaperID != p1.ID || first.Items[0].Text != "[1]" || first.Items[1].PaperID != p2.ID || first.Items[1].Text != "[2]" {
				t.Fatalf("%s initial items unexpected: %+v", style, first.Items)
			}

			// Prepending p3 before p1 and p2 must renumber p3 -> [1], p1 -> [2], p2 -> [3].
			reordered, err := FormatCSL([]Entry{p3, p1, p2}, CSLFormatOptions{
				Style: style,
				Mode:  CSLModeCitation,
			})
			if err != nil {
				t.Fatalf("%s reordered cite: %v", style, err)
			}
			if len(reordered.Items) != 3 ||
				reordered.Items[0].PaperID != p3.ID || reordered.Items[0].Text != "[1]" ||
				reordered.Items[1].PaperID != p1.ID || reordered.Items[1].Text != "[2]" ||
				reordered.Items[2].PaperID != p2.ID || reordered.Items[2].Text != "[3]" {
				t.Fatalf("%s renumbered citation items unexpected: %+v", style, reordered.Items)
			}

			bibReordered, err := FormatCSL([]Entry{p3, p1, p2}, CSLFormatOptions{
				Style: style,
				Mode:  CSLModeBibliography,
			})
			if err != nil {
				t.Fatalf("%s reordered bib: %v", style, err)
			}
			if len(bibReordered.Items) != 3 ||
				bibReordered.Items[0].PaperID != p3.ID || !strings.HasPrefix(bibReordered.Items[0].Text, "[1]") ||
				bibReordered.Items[1].PaperID != p1.ID || !strings.HasPrefix(bibReordered.Items[1].Text, "[2]") ||
				bibReordered.Items[2].PaperID != p2.ID || !strings.HasPrefix(bibReordered.Items[2].Text, "[3]") {
				t.Fatalf("%s renumbered bibliography items unexpected: %+v", style, bibReordered.Items)
			}
		}
	})

	t.Run("Concurrent pooled collation across locales", func(t *testing.T) {
		locales := []string{"zh-CN", "zh-TW", "en-US", "de-DE", "sv-SE"}
		const workers = 12
		const iterations = 10
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				loc := locales[id%len(locales)]
				for i := 0; i < iterations; i++ {
					res, err := FormatCSL(mixedEntries, CSLFormatOptions{
						Style:  StyleAPA,
						Locale: loc,
						Mode:   CSLModeBibliography,
					})
					if err != nil {
						errCh <- err
						return
					}
					if len(res.Items) != len(mixedEntries) {
						errCh <- os.ErrInvalid
						return
					}
				}
			}(w)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent FormatCSL failed: %v", err)
		}
	})
}

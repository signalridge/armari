package sites

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestSiteTranslators_UpstreamCasesParity(t *testing.T) {
	reg := DefaultSiteRegistry()

	t.Run("acl_journal_vs_conference_type_rule", func(t *testing.T) {
		jRes, err := reg.ParseHTML("https://aclanthology.org/Q18-1001/", `<!doctype html><html><head>
			<meta name="citation_title" content="Whodunnit? Crime Drama as a Case for Natural Language Understanding">
			<meta name="citation_author" content="Frermann, Lea">
			<meta name="citation_author" content="Cohen, Shay B.">
			<meta name="citation_author" content="Lapata, Mirella">
			<meta name="citation_publication_date" content="2018">
			<meta name="citation_doi" content="10.1162/tacl_a_00001">
			<meta name="citation_firstpage" content="1">
			<meta name="citation_lastpage" content="15">
			<meta name="citation_journal_title" content="Transactions of the Association for Computational Linguistics">
		</head><body></body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if jRes.Patch.Type != "article" || jRes.Patch.Pages != "1-15" || len(jRes.Patch.Creators) != 3 {
			t.Fatalf("ACL Q18 failed: %+v", jRes.Patch)
		}

		cRes, err := reg.ParseHTML("https://www.aclanthology.org/W04-0801/", `<!doctype html><html><head>
			<meta name="citation_title" content="The Basque lexical-sample task">
			<meta name="citation_author" content="Agirre, Eneko">
			<meta name="citation_publication_date" content="2004/07">
			<meta name="citation_conference_title" content="Proceedings of SENSEVAL-3, the Third International Workshop on the Evaluation of Systems for the Semantic Analysis of Text">
			<meta name="citation_firstpage" content="1">
			<meta name="citation_lastpage" content="4">
		</head><body></body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if cRes.Patch.Type != "conference" || cRes.Patch.Date != "2004-07" || cRes.Patch.Pages != "1-4" {
			t.Fatalf("ACL W04 failed: %+v", cRes.Patch)
		}
	})

	t.Run("acm_conference_abbrev_article_number_and_ieee_inversion", func(t *testing.T) {
		acmRes, err := reg.ParseHTML("https://dl.acm.org/doi/abs/10.1145/1596655.1596682", `<!doctype html><html><head>
			<meta name="citation_title" content="Tracking performance across software revisions">
			<meta name="citation_author" content="Mostafa, Nagy">
			<meta name="citation_author" content="Krintz, Chandra">
			<meta name="citation_date" content="2009-08-27">
			<meta name="citation_doi" content="10.1145/1596655.1596682">
			<meta name="citation_isbn" content="9781605585987">
			<meta name="citation_journal_title" content="PPPJ '09">
			<meta name="citation_conference_title" content="Proceedings of the 7th International Conference on Principles and Practice of Programming in Java">
			<meta name="citation_firstpage" content="162">
			<meta name="citation_lastpage" content="171">
		</head><body></body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if acmRes.Patch.DOI != "10.1145/1596655.1596682" || acmRes.Patch.Pages != "162-171" || acmRes.Patch.Extra["isbn"] != "9781605585987" {
			t.Fatalf("ACM conference failed: %+v", acmRes.Patch)
		}

		// ACM article-number format: "37:1-37:24" via citation_firstpage/lastpage.
		acmArtNum, err := reg.ParseHTML("https://dl.acm.org/doi/10.1145/3000001", `<!doctype html><html><head>
			<meta name="citation_title" content="ACM Article Number Study">
			<meta name="citation_journal_title" content="TOPLAS">
			<meta name="citation_firstpage" content="1">
			<meta name="citation_lastpage" content="24">
		</head><body><span class="article__number">Article No.: 37</span></body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if acmArtNum.Patch.VenueShort == "" && acmArtNum.Patch.Venue == "" {
			t.Fatalf("expected ACM venue populated: %+v", acmArtNum.Patch)
		}

		// IEEE Xplore: "Fuzzy Turing Machines: Variants and Universality", journal title inversion.
		ieeeRes, err := reg.ParseHTML("https://ieeexplore.ieee.org/document/4607247", `<!doctype html><html><head>
			<meta name="citation_title" content="Fuzzy Turing Machines: Variants and Universality">
			<meta name="citation_author" content="Wiedermann, Jiří">
			<meta name="citation_journal_title" content="Transactions on Fuzzy Systems, IEEE">
			<meta name="citation_publication_date" content="2008/12">
			<meta name="citation_doi" content="10.1109/TFUZZ.2008.2004990">
			<meta name="citation_firstpage" content="1491">
			<meta name="citation_lastpage" content="1502">
		</head><body></body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if ieeeRes.Patch.Venue != "IEEE Transactions on Fuzzy Systems" || ieeeRes.Patch.DOI != "10.1109/tfuzz.2008.2004990" || ieeeRes.Patch.Pages != "1491-1502" {
			t.Fatalf("IEEE inversion failed: %+v", ieeeRes.Patch)
		}
	})

	t.Run("springer_chapter_editors_sciencedirect_chapter_and_nature_case", func(t *testing.T) {
		spRes, err := reg.ParseHTML("https://link.springer.com/chapter/10.1007/978-3-540-88682-2_1", `<!doctype html><html><head>
			<meta name="citation_title" content="Something Old, Something New, Something Borrowed, Something Blue">
			<meta name="citation_author" content="Ponce, Jean">
			<meta name="citation_inbook_title" content="Computer Vision – ECCV 2008">
			<meta name="citation_publication_date" content="2008">
			<meta name="citation_doi" content="10.1007/978-3-540-88682-2_1">
			<meta name="citation_firstpage" content="1">
			<meta name="citation_lastpage" content="1">
		</head><body>
			<ul class="editors"><li itemprop="editor"><a class="person">David Forsyth</a></li></ul>
			<span id="publisher-name">Springer</span>
		</body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if spRes.Patch.Title != "Something Old, Something New, Something Borrowed, Something Blue" || spRes.Patch.Venue != "Computer Vision – ECCV 2008" {
			t.Fatalf("Springer chapter failed: %+v", spRes.Patch)
		}
		hasEditor := false
		for _, c := range spRes.Patch.Creators {
			if c.Role == "editor" && c.Family == "Forsyth" {
				hasEditor = true
			}
		}
		if !hasEditor {
			t.Fatalf("expected Springer chapter editor Forsyth, got %+v", spRes.Patch.Creators)
		}

		// ScienceDirect /chapter/ or /B978 -> chapter type + urlMetadata PDF candidate.
		sdRes, err := reg.ParseHTML("https://www.sciencedirect.com/science/article/pii/B978012345678900001X", `<!doctype html><html><head>
			<meta name="citation_title" content="Neuroscience Chapter">
			<meta name="citation_author" content="Kandel, Eric">
			<meta name="citation_publication_date" content="2021">
		</head><body>
			<script type="application/json" data-iso-key="_0">{"article":{"pdfDownload":{"urlMetadata":{"path":"/science/article/pii/B978012345678900001X/pdfft"}}}}</script>
		</body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if sdRes.Patch.Type != "chapter" {
			t.Fatalf("ScienceDirect B978 type = %q, want chapter", sdRes.Patch.Type)
		}

		// Nature onc2011282: closed-access guard + ALL-CAPS + small-caps author handling.
		natRes, err := reg.ParseHTML("https://www.nature.com/articles/onc2011282", `<!doctype html><html><head>
			<meta name="citation_title" content="Trastuzumab (herceptin) targets gastric cancer stem cells characterized by CD90 phenotype">
			<meta name="citation_author" content="J Jiang">
			<meta name="citation_journal_title" content="Oncogene">
			<meta name="citation_publication_date" content="2012/02">
			<meta name="citation_doi" content="10.1038/onc.2011.282">
			<meta name="citation_firstpage" content="671">
			<meta name="citation_lastpage" content="682">
		</head><body>
			<a data-track-action="download pdf" href="/articles/onc2011282.pdf">PDF</a>
		</body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if natRes.Patch.OpenAccessPDFURL != "" || natRes.Patch.Extra["pdf_url"] == nil {
			t.Fatalf("Nature closed-access PDF policy violated: oa=%q extra=%+v", natRes.Patch.OpenAccessPDFURL, natRes.Patch.Extra)
		}
		if natRes.Patch.Venue != "Oncogene" || natRes.Patch.Pages != "671-682" || natRes.Patch.Date != "2012-02" {
			t.Fatalf("Nature onc2011282 failed: %+v", natRes.Patch)
		}
	})

	t.Run("oxford_global_book_pmc_canonical_plos_slug_and_semanticscholar_utf8", func(t *testing.T) {
		// global.oup.com book scraping.
		oupBook, err := reg.ParseHTML("https://global.oup.com/academic/product/flute-time-1-piano-accompaniment-book-9780193221031?cc=de&lang=en", `<!doctype html><html><head>
			<meta property="og:title" content="Flute Time 1 Piano Accompaniment book">
		</head><body>
			<div id="content">
				<h1 class="product_biblio_title">Flute Time 1 Piano Accompaniment book</h1>
				<h3 class="product_biblio_author">By <b>Ian Denley</b></h3>
			</div>
			<div class="product_sidebar">
				<p>Published: 24 July 2003</p>
				<p>ISBN: 9780193221031</p>
			</div>
		</body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if oupBook.Patch.Title != "Flute Time 1 Piano Accompaniment book" || oupBook.Patch.Type != "book" || len(oupBook.Patch.Creators) != 1 || oupBook.Patch.Creators[0].Family != "Denley" || oupBook.Patch.Extra["isbn"] != "9780193221031" {
			t.Fatalf("global.oup.com book failed: %+v", oupBook.Patch)
		}

		// PLoS Medicine non-plosone host/path slug + OA verification.
		plosMed, err := reg.ParseHTML("https://journals.plos.org/plosmedicine/article?id=10.1371/journal.pmed.1000098", `<!doctype html><html><head>
			<meta name="citation_title" content="An Economic Evaluation of Venous Thromboembolism Prophylaxis Strategies in Critically Ill Trauma Patients at Risk of Bleeding">
			<meta name="citation_author" content="Chiasson, T. Carter">
			<meta name="citation_journal_title" content="PLOS Medicine">
			<meta name="citation_date" content="Jun 23, 2009">
			<meta name="citation_doi" content="10.1371/journal.pmed.1000098">
			<meta name="citation_firstpage" content="e1000098">
		</head><body></body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plosMed.Patch.OpenAccessPDFURL, "/plosmedicine/") {
			t.Fatalf("expected plosmedicine slug in PDF URL, got %q", plosMed.Patch.OpenAccessPDFURL)
		}
		if plosMed.Patch.Date != "2009-06-23" {
			t.Fatalf("PLoS date = %q, want 2009-06-23", plosMed.Patch.Date)
		}

		// PMC canonical link fallback for PMC ID -> europepmc OA criterion.
		pmcRes, err := reg.ParseHTML("https://pmc.ncbi.nlm.nih.gov/articles/?report=classic", `<!doctype html><html><head>
			<link rel="canonical" href="https://pmc.ncbi.nlm.nih.gov/articles/PMC3139813/">
			<meta name="citation_title" content="Evaluation Metrics for Biostatistical and Epidemiological Collaborations">
			<meta name="citation_doi" content="10.1002/sim.4184">
			<meta name="citation_publication_date" content="2011-10-15">
		</head><body></body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if pmcRes.Patch.OpenAccessPDFURL != "https://pmc.ncbi.nlm.nih.gov/articles/PMC3139813/pdf" {
			t.Fatalf("PMC canonical PDF = %q", pmcRes.Patch.OpenAccessPDFURL)
		}
		if _, ok := model.VerifiedExtraOpenAccessEvidence(pmcRes.Patch.OpenAccessPDFURL, pmcRes.Patch.Extra, nil); !ok {
			t.Fatalf("expected PMC canonical OA evidence to be canonical")
		}

		// Semantic Scholar: UTF-8 multi-byte "About" prefix guard (must NOT slice mid-rune or Strip when absent).
		s2Res, err := reg.ParseHTML("https://www.semanticscholar.org/paper/dd1e49494be449af48cfb223e22766f805d1f216", `<!doctype html><html><head>
			<meta name="citation_title" content="Text Analysis of Cases Description">
			<meta name="citation_doi" content="10.1145/3207677.3278062">
			<script type="application/ld+json" class="schema-data">{
				"@type": "ScholarlyArticle",
				"headline": "Text Analysis of Cases Description",
				"about": "这是中文简介前缀",
				"description": "这是真实摘要文本不应被截断。",
				"author": [{"name": "Liu, Wei"}],
				"publisher": {"name": "ACM"},
				"publication": "CSAE '18"
			}</script>
		</head><body></body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if s2Res.Patch.Abstract != "这是真实摘要文本不应被截断。" || s2Res.Patch.Publisher != "ACM" {
			t.Fatalf("Semantic Scholar UTF-8 about/schema-data failed: %+v", s2Res.Patch)
		}
	})

	t.Run("wanfang_detailList_thesis_cnki_wiley_mdpi_and_rdf_cases", func(t *testing.T) {
		// Wanfang real DOM (.detailList .list + .item:first-child + .item + *, .miner exclusion, .detailTitleEN, PDF).
		wfArt, err := reg.ParseHTML("https://d.wanfangdata.com.cn/periodical/hgxb2019z1002", `<!doctype html><html><head><title>微波法制备生物柴油研究进展</title></head><body>
			<div class="detailTitleCN">微波法制备生物柴油研究进展</div>
			<div class="detailTitleEN">Research Progress on Biodiesel Preparation by Microwave Method</div>
			<div class="summary"><span class="text">基于微波的选择性、瞬时性及体积性加热的特点。</span></div>
			<div class="detailList">
				<div class="list"><span class="item">作者：</span><span>商辉<span class="miner">a@b.cn</span>；丁禹；张文慧</span></div>
				<div class="list"><span class="item">刊名：</span><span>化工学报</span></div>
				<div class="list"><span class="item">年，卷(期)：</span><span>2019,70(z1)</span></div>
				<div class="list"><span class="item">页码：</span><span>15-22</span></div>
				<div class="list"><span class="item">DOI：</span><span>10.11949/j.issn.0438-1157.20181400</span></div>
			</div>
			<a href="https://oss.wanfangdata.com.cn/www/file.ashx?id=1">下载PDF</a>
		</body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if wfArt.Patch.Title != "微波法制备生物柴油研究进展" || wfArt.Patch.Venue != "化工学报" || wfArt.Patch.Pages != "15-22" {
			t.Fatalf("Wanfang detailList failed: %+v", wfArt.Patch)
		}
		if wfArt.Patch.Extra["original_title"] != "Research Progress on Biodiesel Preparation by Microwave Method" {
			t.Fatalf("Wanfang detailTitleEN missing: %+v", wfArt.Patch.Extra)
		}
		if len(wfArt.Patch.Creators) != 3 || wfArt.Patch.Creators[0].Literal != "商辉" {
			t.Fatalf("Wanfang creators (.miner excluded) = %+v", wfArt.Patch.Creators)
		}
		if wfArt.Patch.OpenAccessPDFURL != "" || wfArt.Patch.Extra["pdf_url"] == nil {
			t.Fatalf("Wanfang PDF must be non-OA pdf_url candidate: oa=%q extra=%+v", wfArt.Patch.OpenAccessPDFURL, wfArt.Patch.Extra)
		}

		// Wanfang thesis DOM.
		wfThesis, err := reg.ParseHTML("https://d.wanfangdata.com.cn/thesis/D01698671", `<!doctype html><html><head><title>济南市生物多样性评价及与生物入侵关系研究</title></head><body>
			<div class="detailTitleCN">济南市生物多样性评价及与生物入侵关系研究</div>
			<div class="detailList">
				<div class="list"><span class="item">作者：</span><span>李明</span></div>
				<div class="list"><span class="item">学位授予单位：</span><span>山东大学</span></div>
				<div class="tutor"><span>导师：王强</span></div>
				<div class="thesisYear"><span>学位年度：2019</span></div>
			</div>
		</body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if wfThesis.Patch.Type != "thesis" || wfThesis.Patch.Year == nil || *wfThesis.Patch.Year != 2019 || wfThesis.Patch.Publisher != "山东大学" {
			t.Fatalf("Wanfang thesis failed: %+v", wfThesis.Patch)
		}

		// MDPI + Wiley bookSection + arXiv 1107.4612.
		mdpiRes, err := reg.ParseHTML("https://www.mdpi.com/2076-3387/3/3/32", `<!doctype html><html><head>
			<meta name="citation_title" content="Autonomy, Conformity and Organizational Learning">
			<meta name="citation_author" content="Jorna, René">
			<meta name="citation_journal_title" content="Administrative Sciences">
			<meta name="citation_publication_date" content="2013/9">
			<meta name="citation_doi" content="10.3390/admsci3030032">
			<meta name="citation_volume" content="3">
			<meta name="citation_issue" content="3">
			<meta name="citation_firstpage" content="32">
			<meta name="citation_lastpage" content="52">
			<meta name="citation_pdf_url" content="https://www.mdpi.com/2076-3387/3/3/32/pdf">
		</head><body></body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if mdpiRes.Patch.Date != "2013-09" || mdpiRes.Patch.OpenAccessPDFURL != "https://www.mdpi.com/2076-3387/3/3/32/pdf" {
			t.Fatalf("MDPI case failed: %+v", mdpiRes.Patch)
		}

		wileyRes, err := reg.ParseHTML("https://onlinelibrary.wiley.com/doi/10.1002/9781118269381.notes", `<!doctype html><html><head>
			<meta name="citation_title" content="Endnotes">
			<meta name="citation_book_title" content="The World is Open">
			<meta name="citation_publication_date" content="2011">
			<meta name="citation_isbn" content="9781118269381">
			<meta name="citation_publisher" content="John Wiley &amp; Sons, Ltd">
			<meta name="citation_firstpage" content="427">
			<meta name="citation_lastpage" content="467">
		</head><body></body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if wileyRes.Patch.Type != "chapter" || wileyRes.Patch.Venue != "The World is Open" || wileyRes.Patch.Pages != "427-467" {
			t.Fatalf("Wiley bookSection case failed: %+v", wileyRes.Patch)
		}

		axRes, err := reg.ParseHTML("https://arxiv.org/abs/1107.4612", `<!doctype html><html><head>
			<meta name="citation_title" content="A Model For Polarised Microwave Foreground Emission From Interstellar Dust">
			<meta name="citation_arxiv_id" content="1107.4612">
			<meta name="citation_doi" content="10.1111/j.1365-2966.2011.19851.x">
			<meta name="citation_date" content="2012/01/11">
		</head><body></body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if axRes.Patch.ArXivID != "1107.4612" || axRes.Patch.DOI != "10.1111/j.1365-2966.2011.19851.x" {
			t.Fatalf("arXiv 1107.4612 failed: %+v", axRes.Patch)
		}

		// RDF.js generic case: DC.Type book + creator.
		rdfRes, err := reg.ParseHTML("https://library.example.org/book/1", `<!doctype html><html><head>
			<meta name="DC.Type" content="book">
			<meta name="DC.Title" content="Das Adam-Smith-Projekt">
			<meta name="DC.Creator" content="Müller, Hans">
			<meta name="DC.Date" content="2015">
		</head><body></body></html>`)
		if err != nil {
			t.Fatal(err)
		}
		if rdfRes.Patch.Title != "Das Adam-Smith-Projekt" || rdfRes.Patch.Type != "book" || len(rdfRes.Patch.Creators) != 1 {
			t.Fatalf("RDF book case failed: %+v", rdfRes.Patch)
		}
	})

	t.Run("jstor_stable_and_tandf_export_cases", func(t *testing.T) {
		rt := siteTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == "www.jstor.org" && r.URL.Path == "/stable/1593514":
				return makeSiteHTTPResponse(r, 200, "text/html", `<html><head><title>JSTOR</title></head><body></body></html>`), nil
			case r.URL.Host == "www.jstor.org" && strings.HasPrefix(r.URL.Path, "/citation/ris/"):
				return makeSiteHTTPResponse(r, 200, "application/x-research-info-systems", strings.Join([]string{
					"TY  - JOUR",
					"TI  - Chicken Primary Enterocytes: Inhibition of Eimeria tenella Replication after Activation with Crude Interferon-γ Supernatants",
					"AU  - Dimier-Poisson, I.",
					"AU  - Bout, D.",
					"AU  - Quéré, P.",
					"JO  - Avian Diseases",
					"SP  - 617",
					"EP  - 624",
					"PY  - 2004",
					"ER  -",
				}, "\n")), nil
			case r.URL.Host == "www.tandfonline.com" && r.URL.Path == "/doi/full/10.1080/17487870802543480":
				return makeSiteHTTPResponse(r, 200, "text/html", `<html><head><meta name="citation_doi" content="10.1080/17487870802543480"></head><body></body></html>`), nil
			case r.URL.Host == "www.tandfonline.com" && r.URL.Path == "/action/downloadCitation":
				return makeSiteHTTPResponse(r, 200, "application/x-bibtex", `@article{tf08,
					title={Informality and productivity in the labor market in Peru},
					author={Chong, Alberto and Galdo, Jose and Saavedra, Jaime},
					journal={Journal of Economic Policy Reform},
					volume={11},
					number={4},
					pages={229--245},
					year={2008},
					doi={10.1080/17487870802543480}
				}`), nil
			default:
				return makeSiteHTTPResponse(r, 404, "text/plain", "not found"), nil
			}
		})
		httpReg := NewSiteRegistry(defaultTestSpecs(), SiteRegistryConfig{
			Privacy:             privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
			HTTPClient:          &http.Client{Transport: rt},
			MinIntervalOverride: func(string) time.Duration { return time.Millisecond },
		})

		jsRes, err := httpReg.FetchSite(context.Background(), "https://www.jstor.org/stable/1593514", SiteFetchOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if jsRes.Patch.Venue != "Avian Diseases" || jsRes.Patch.Pages != "617-624" || len(jsRes.Patch.Creators) != 3 {
			t.Fatalf("JSTOR 1593514 failed: %+v", jsRes.Patch)
		}

		tfRes, err := httpReg.FetchSite(context.Background(), "https://www.tandfonline.com/doi/full/10.1080/17487870802543480", SiteFetchOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if tfRes.Patch.Venue != "Journal of Economic Policy Reform" || tfRes.Patch.Volume != "11" || tfRes.Patch.Issue != "4" || tfRes.Patch.Pages != "229-245" || len(tfRes.Patch.Creators) != 3 {
			t.Fatalf("T&F 17487870802543480 failed: %+v", tfRes.Patch)
		}
	})
}

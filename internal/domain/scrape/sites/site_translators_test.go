package sites

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/privacy"
)

func TestSiteTranslators_20SitesHTML(t *testing.T) {
	reg := DefaultSiteRegistry()

	cases := []struct {
		name        string
		adapter     string
		url         string
		html        string
		wantTitle   string
		wantType    string
		wantDOI     string
		wantVenue   string
		wantYear    int
		wantCreator string // expected first Family or Literal
		wantOAPDF   string
		wantExtraPD string
	}{
		{
			name:        "ieee_xplore_conference",
			adapter:     "ieee",
			url:         "https://ieeexplore.ieee.org/document/4607247",
			html:        `<html><head><title>Title Fallback</title></head><body><script>xplGlobal.document.metadata={"title":"Test Turing Algorithms","publicationTitle":"2008 IEEE Conference","publicationYear":"2008","startPage":"10","endPage":"18","doi":"10.1109/CONF.2008.1","contentType":"Conferences","authors":[{"name":"Alan Turing"}],"isbn":[{"value":"978-0-306-40615-7"}]};</script></body></html>`,
			wantTitle:   "Test Turing Algorithms",
			wantType:    "conference",
			wantDOI:     "10.1109/conf.2008.1",
			wantVenue:   "2008 IEEE Conference",
			wantYear:    2008,
			wantCreator: "Turing",
			wantExtraPD: "https://ieeexplore.ieee.org/stampPDF/getPDF.jsp?tp=&arnumber=4607247&ref=",
		},
		{
			name:        "acm_dl_pbcontext_thesis",
			adapter:     "acm",
			url:         "https://dl.acm.org/doi/10.1145/1596655.1596682",
			html:        `<html><head><meta name="pbContext" content=";csubtype:string:conference;"><meta name="citation_title" content="Scalable Systems"><meta name="citation_author" content="Hopper, Grace"><meta name="citation_publication_date" content="2009/10/01"><meta name="citation_doi" content="10.1145/1596655.1596682"></head><body><a id="downloadPdfUrl" href="/doi/pdf/10.1145/1596655.1596682">PDF</a></body></html>`,
			wantTitle:   "Scalable Systems",
			wantType:    "conference",
			wantDOI:     "10.1145/1596655.1596682",
			wantYear:    2009,
			wantCreator: "Hopper",
			wantExtraPD: "https://dl.acm.org/doi/pdf/10.1145/1596655.1596682?download=true",
		},
		{
			name:        "sciencedirect_html_meta",
			adapter:     "sciencedirect",
			url:         "https://www.sciencedirect.com/science/article/pii/S0896627311004430",
			html:        `<html lang="en"><head><meta name="citation_title" content="Neural Circuits Review"><meta name="citation_journal_title" content="Neuron"><meta name="citation_publication_date" content="2011/06/23"><meta name="citation_doi" content="10.1016/j.neuron.2011.05.019"><meta name="citation_author" content="Hubel, David"></head><body><article role="main" lang="en"><h1><span class="title-text">Neural Circuits Review</span></h1><div class="abstract"><p>Detailed circuit analysis.</p></div><a id="pdfLink" href="/science/article/pii/S0896627311004430/pdfft">PDF</a></article></body></html>`,
			wantTitle:   "Neural Circuits Review",
			wantType:    "article",
			wantDOI:     "10.1016/j.neuron.2011.05.019",
			wantVenue:   "Neuron",
			wantYear:    2011,
			wantCreator: "Hubel",
			wantExtraPD: "https://www.sciencedirect.com/science/article/pii/S0896627311004430/pdfft",
		},
		{
			name:        "springer_chapter",
			adapter:     "springer",
			url:         "https://link.springer.com/chapter/10.1007/978-3-540-88682-2_1",
			html:        `<html><head><meta name="citation_title" content="SURF Features"><meta name="citation_author" content="Bay, Herbert"><meta name="citation_book_title" content="ECCV 2006"><meta name="citation_publication_date" content="2006"><meta name="citation_doi" content="10.1007/978-3-540-88682-2_1"></head><body><div id="Abs1-content">Fast interest point detector.</div></body></html>`,
			wantTitle:   "SURF Features",
			wantType:    "chapter",
			wantDOI:     "10.1007/978-3-540-88682-2_1",
			wantVenue:   "ECCV 2006",
			wantYear:    2006,
			wantCreator: "Bay",
			wantExtraPD: "https://link.springer.com/content/pdf/10.1007%2F978-3-540-88682-2_1.pdf",
		},
		{
			name:        "nature_article_closed_oa_guard",
			adapter:     "nature",
			url:         "https://www.nature.com/articles/onc2011282",
			html:        `<html><head><meta name="citation_title" content="Oncogene Regulation"><meta name="citation_author" content="Vogelstein, Bert"><meta name="citation_journal_title" content="Oncogene"><meta name="citation_publication_date" content="2011-08-01"><meta name="citation_doi" content="10.1038/onc.2011.282"><meta name="citation_pdf_url" content="https://www.nature.com/articles/onc2011282.pdf"></head><body></body></html>`,
			wantTitle:   "Oncogene Regulation",
			wantType:    "article",
			wantDOI:     "10.1038/onc.2011.282",
			wantVenue:   "Oncogene",
			wantYear:    2011,
			wantCreator: "Vogelstein",
			wantExtraPD: "https://www.nature.com/articles/onc2011282.pdf",
		},
		{
			name:        "wiley_pdfdirect_and_uppercase_fix",
			adapter:     "wiley",
			url:         "https://onlinelibrary.wiley.com/doi/10.1002/asi.23145",
			html:        `<html><head><meta name="citation_title" content="Information Science Study"><meta name="citation_author" content="GARFIELD, EUGENE"><meta name="citation_journal_title" content="JASIST"><meta name="citation_publication_date" content="2014"><meta name="citation_doi" content="10.1002/asi.23145"><meta name="citation_pdf_url" content="https://onlinelibrary.wiley.com/doi/pdf/10.1002/asi.23145"><meta name="citation_lastpage" content="inside_front_cover"></head><body></body></html>`,
			wantTitle:   "Information Science Study",
			wantType:    "article",
			wantDOI:     "10.1002/asi.23145",
			wantVenue:   "JASIST",
			wantYear:    2014,
			wantCreator: "Garfield",
			wantExtraPD: "https://onlinelibrary.wiley.com/doi/pdfdirect/10.1002/asi.23145",
		},
		{
			name:        "wiley_book_metadata_dom",
			adapter:     "wiley",
			url:         "https://onlinelibrary.wiley.com/book/10.1002/9781118269381",
			html:        `<html><head><title>Wiley Book</title></head><body><h1 id="productTitle">Network Science Handbook</h1><div id="metaData"><p>Author(s): Albert-Laszlo Barabasi</p><p>Published Online: 14 May 2016</p><p>Print ISBN: 978-0-306-40615-7</p><p>DOI: 10.1002/9781118269381</p></div></body></html>`,
			wantTitle:   "Network Science Handbook",
			wantType:    "book",
			wantDOI:     "10.1002/9781118269381",
			wantYear:    2016,
			wantCreator: "Barabasi",
		},
		{
			name:        "tandf_journal_article",
			adapter:     "tandf",
			url:         "https://www.tandfonline.com/doi/full/10.1080/17487870802543480",
			html:        `<html><head><meta name="citation_title" content="Economic Development Dynamics"><meta name="citation_author" content="Rodrik, Dani"><meta name="citation_journal_title" content="Journal of Economic Policy Reform"><meta name="citation_publication_date" content="2008/12/01"><meta name="citation_doi" content="10.1080/17487870802543480"></head><body><div class="abstractSection"><p>Abstract Study of industrial policy.</p></div></body></html>`,
			wantTitle:   "Economic Development Dynamics",
			wantType:    "article",
			wantDOI:     "10.1080/17487870802543480",
			wantVenue:   "Journal of Economic Policy Reform",
			wantYear:    2008,
			wantCreator: "Rodrik",
			wantExtraPD: "https://www.tandfonline.com/doi/pdf/10.1080/17487870802543480",
		},
		{
			name:        "jstor_article_jid_pdf",
			adapter:     "jstor",
			url:         "https://www.jstor.org/stable/1593514",
			html:        `<html><head><meta name="citation_title" content="Domestic Fowl History"><meta name="citation_author" content="Smith, Jane"><meta name="citation_journal_title" content="Agricultural History"><meta name="citation_publication_date" content="1980-04-01"></head><body><a id="favorites" href="/favorites/add/stable/1593514">Save</a></body></html>`,
			wantTitle:   "Domestic Fowl History",
			wantType:    "article",
			wantVenue:   "Agricultural History",
			wantYear:    1980,
			wantCreator: "Smith",
			wantExtraPD: "https://www.jstor.org/stable/pdfplus/10.2307/1593514.pdf?acceptTC=true",
		},
		{
			name:    "acl_q18_inline_bibtex",
			adapter: "acl",
			url:     "https://aclanthology.org/Q18-1001/",
			html: `<html><head><meta name="citation_title" content="Word Vectors in TACL"></head><body><pre id="citeBibtexContent">@article{bojanowski2017enriching,
  title={Enriching Word Vectors with Subword Information},
  author={Bojanowski, Piotr and Grave, Edouard and Joulin, Armand and Mikolov, Tomas},
  journal={Transactions of the Association for Computational Linguistics},
  volume={5},
  year={2017},
  pages={135--146},
  doi={10.1162/tacl_a_00051}
}</pre><a href="https://aclanthology.org/Q18-1001.pdf">PDF</a></body></html>`,
			wantTitle:   "Enriching Word Vectors with Subword Information",
			wantType:    "article",
			wantDOI:     "10.1162/tacl_a_00051",
			wantVenue:   "Transactions of the Association for Computational Linguistics",
			wantYear:    2017,
			wantCreator: "Bojanowski",
			wantOAPDF:   "https://aclanthology.org/Q18-1001.pdf",
		},
		{
			name:        "arxiv_1107_4612",
			adapter:     "arxiv",
			url:         "https://arxiv.org/abs/1107.4612",
			html:        `<html><head><meta name="citation_title" content="Quantum Optics Analysis"><meta name="citation_author" content="Aspect, Alain"><meta name="citation_date" content="2011/07/22"><meta name="citation_arxiv_id" content="1107.4612"></head><body></body></html>`,
			wantTitle:   "Quantum Optics Analysis",
			wantType:    "preprint",
			wantVenue:   "arXiv",
			wantYear:    2011,
			wantCreator: "Aspect",
			wantOAPDF:   "https://arxiv.org/pdf/1107.4612",
		},
		{
			name:        "pmc_verified_oa",
			adapter:     "pubmed",
			url:         "https://pmc.ncbi.nlm.nih.gov/articles/PMC2377243/",
			html:        `<html><head><meta name="citation_title" content="Low-dose oxygen exposure in lung"><meta name="citation_author" content="Togo, Shinsaku"><meta name="citation_journal_title" content="Respiratory Research"><meta name="citation_publication_date" content="2008/05/01"><meta name="citation_doi" content="10.1186/1465-9921-9-38"></head><body><li class="pdf-link"><a href="/articles/PMC2377243/pdf/1465-9921-9-38.pdf">PDF</a></li></body></html>`,
			wantTitle:   "Low-dose oxygen exposure in lung",
			wantType:    "article",
			wantDOI:     "10.1186/1465-9921-9-38",
			wantVenue:   "Respiratory Research",
			wantYear:    2008,
			wantCreator: "Togo",
			wantOAPDF:   "https://pmc.ncbi.nlm.nih.gov/articles/PMC2377243/pdf/1465-9921-9-38.pdf",
		},
		{
			name:        "openreview_next_data",
			adapter:     "openreview",
			url:         "https://openreview.net/forum?id=H1l0N6A9FX",
			html:        `<html><head></head><body><script id="__NEXT_DATA__" type="application/json">{"props":{"pageProps":{"forumNote":{"id":"H1l0N6A9FX","content":{"title":{"value":"Deep Representation Note"},"authors":{"value":["LeCun, Yann"]},"abstract":{"value":"OpenReview abstract text."},"venue":{"value":"ICLR 2019"},"pdf":{"value":"/pdf/abc.pdf"}}}}}}</script></body></html>`,
			wantTitle:   "Deep Representation Note",
			wantType:    "conference",
			wantVenue:   "ICLR 2019",
			wantCreator: "LeCun",
			wantOAPDF:   "https://openreview.net/pdf/abc.pdf",
		},
		{
			name:    "semanticscholar_schema_and_bibtex",
			adapter: "semanticscholar",
			url:     "https://www.semanticscholar.org/paper/dd1e49494be449af48cfb223e22766f805d1f216",
			html: `<html><head><title>S2 Paper</title></head><body><pre class="bibtex-citation">@inproceedings{liu2019text,
  title={Text Analysis of Cases Description},
  author={Liu, Wei and Song, Yu},
  booktitle={NLPCC},
  year={2019}
}</pre><script type="application/ld+json" class="schema-data">{"@graph":["x",[{"name":"Text Analysis of Cases Description","about":"Short TLDR.","abstract":"Short TLDR. Full abstract follows here.","datePublished":"2019","sameAs":"10.1007/s12345-019-0001","mainEntity":"https://pdfs.semanticscholar.org/abcd/paper.pdf"}]]}</script></body></html>`,
			wantTitle:   "Text Analysis of Cases Description",
			wantType:    "conference",
			wantDOI:     "10.1007/s12345-019-0001",
			wantVenue:   "NLPCC",
			wantYear:    2019,
			wantCreator: "Liu",
			wantExtraPD: "https://pdfs.semanticscholar.org/abcd/paper.pdf",
		},
		{
			name:        "oxford_academic_silverchair",
			adapter:     "oxford",
			url:         "https://academic.oup.com/isq/article-abstract/57/1/128/1796931",
			html:        `<html><head><meta name="citation_title" content="International Security Norms"><meta name="citation_author" content="Keohane, Robert O."><meta name="citation_journal_title" content="International Studies Quarterly"><meta name="citation_publication_date" content="2013/03/01"><meta name="citation_doi" content="10.1111/isqu.12000"></head><body><a class="article-pdfLink" href="/isq/article-pdf/57/1/128/1796931.pdf">PDF</a></body></html>`,
			wantTitle:   "International Security Norms",
			wantType:    "article",
			wantDOI:     "10.1111/isqu.12000",
			wantVenue:   "International Studies Quarterly",
			wantYear:    2013,
			wantCreator: "Keohane",
			wantExtraPD: "https://academic.oup.com/isq/article-pdf/57/1/128/1796931.pdf",
		},
		{
			name:        "iop_science",
			adapter:     "iop",
			url:         "https://iopscience.iop.org/article/10.1088/0022-3727/34/10/311/meta",
			html:        `<html><head><meta name="citation_title" content="Plasma Discharge Modeling"><meta name="citation_author" content="Doe, John"><meta name="citation_journal_title" content="Journal of Physics D: Applied Physics"><meta name="citation_publication_date" content="2001/05/21"><meta name="citation_doi" content="10.1088/0022-3727/34/10/311"></head><body></body></html>`,
			wantTitle:   "Plasma Discharge Modeling",
			wantType:    "article",
			wantDOI:     "10.1088/0022-3727/34/10/311",
			wantVenue:   "Journal of Physics D: Applied Physics",
			wantYear:    2001,
			wantCreator: "Doe",
			wantExtraPD: "https://iopscience.iop.org/article/10.1088/0022-3727/34/10/311/pdf",
		},
		{
			name:        "mdpi_double_decode_and_oa",
			adapter:     "mdpi",
			url:         "https://www.mdpi.com/2076-3387/3/3/32",
			html:        `<html><head><meta name="citation_title" content="Governance &amp;amp; Law"><meta name="citation_author" content="Meyer, Lukas"><meta name="citation_authors" content="Meyer, Lukas H."><meta name="citation_journal_title" content="Laws"><meta name="citation_publication_date" content="2014/09/01"><meta name="citation_doi" content="10.3390/laws3030032"><meta name="citation_pdf_url" content="https://www.mdpi.com/2076-3387/3/3/32/pdf"></head><body></body></html>`,
			wantTitle:   "Governance & Law",
			wantType:    "article",
			wantDOI:     "10.3390/laws3030032",
			wantVenue:   "Laws",
			wantYear:    2014,
			wantCreator: "Meyer",
			wantOAPDF:   "https://www.mdpi.com/2076-3387/3/3/32/pdf",
		},
		{
			name:        "frontiers_oa",
			adapter:     "frontiers",
			url:         "https://www.frontiersin.org/journals/psychology/articles/10.3389/fpsyg.2011.00326/full",
			html:        `<html><head><meta name="citation_title" content="Cognitive Control Systems"><meta name="citation_author" content="Miller, Earl K."><meta name="citation_journal_title" content="Frontiers in Psychology"><meta name="citation_publication_date" content="2011/11/10"><meta name="citation_doi" content="10.3389/fpsyg.2011.00326"></head><body></body></html>`,
			wantTitle:   "Cognitive Control Systems",
			wantType:    "article",
			wantDOI:     "10.3389/fpsyg.2011.00326",
			wantVenue:   "Frontiers in Psychology",
			wantYear:    2011,
			wantCreator: "Miller",
			wantOAPDF:   "https://www.frontiersin.org/articles/10.3389/fpsyg.2011.00326/pdf",
		},
		{
			name:        "plos_oa",
			adapter:     "plos",
			url:         "https://journals.plos.org/plosbiology/article?id=10.1371/journal.pbio.1001090",
			html:        `<html><head><meta name="citation_title" content="Genomic Diversity Survey"><meta name="citation_author" content="Darwin, Charles"><meta name="citation_journal_title" content="PLoS Biology"><meta name="citation_publication_date" content="2011/06/28"><meta name="citation_doi" content="10.1371/journal.pbio.1001090"><meta name="citation_pdf_url" content="https://journals.plos.org/plosbiology/article/file?id=10.1371/journal.pbio.1001090&type=printable"></head><body></body></html>`,
			wantTitle:   "Genomic Diversity Survey",
			wantType:    "article",
			wantDOI:     "10.1371/journal.pbio.1001090",
			wantVenue:   "PLoS Biology",
			wantYear:    2011,
			wantCreator: "Darwin",
			wantOAPDF:   "https://journals.plos.org/plosbiology/article/file?id=10.1371/journal.pbio.1001090&type=printable",
		},
		{
			name:        "cnki_cjk_dom",
			adapter:     "cnki",
			url:         "https://kns.cnki.net/kcms2/article/abstract?dbcode=CJFD&filename=TEST01",
			html:        `<html><head></head><body><input id="paramdbcode" value="CJFD"><div class="wx-tit"><h1>大语言模型综述<span>网络首发</span></h1></div><h3 id="authorpart"><span><a>张三</a></span><span><a>李四</a></span></h3><div class="top-tip"><a href="#">计算机学报</a> 2024,(03):12-25</div><span id="ChDivSummary">本文总结了大语言模型进展。</span><p class="keywords"><a>大语言模型;</a><a>自然语言处理;</a></p><ul><li class="top-space"><span class="rowtit">DOI：</span><p>10.11897/SP.J.1016.2024.00012</p></li></ul></body></html>`,
			wantTitle:   "大语言模型综述",
			wantType:    "article",
			wantDOI:     "10.11897/sp.j.1016.2024.00012",
			wantVenue:   "计算机学报",
			wantYear:    2024,
			wantCreator: "张三",
		},
		{
			name:        "wanfang_cjk_dom",
			adapter:     "wanfang",
			url:         "https://d.wanfangdata.com.cn/periodical/hgxb2019z1002",
			html:        `<html><head></head><body><div class="detailTitleCN">化工过程模拟进展<i class="miner">hot</i></div><div class="author detailTitle"><div class="itemUrl"><a>余敏</a><a>陈立群</a></div></div><div class="summary"><div class="item">摘要</div><div>研究化工流程仿真优化方法。</div></div><div class="publishData"><div class="item">出版日期</div><div>2019,70(z1)</div></div><div class="periodicalName">化工学报</div><div class="doiStyle"><a>10.11949/0438-1157.20190001</a></div></body></html>`,
			wantTitle:   "化工过程模拟进展",
			wantType:    "article",
			wantDOI:     "10.11949/0438-1157.20190001",
			wantVenue:   "化工学报",
			wantYear:    2019,
			wantCreator: "余敏",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := reg.ParseHTML(tc.url, tc.html)
			if err != nil {
				t.Fatalf("ParseHTML error: %v", err)
			}
			if res.Adapter != tc.adapter {
				t.Fatalf("adapter = %q, want %q", res.Adapter, tc.adapter)
			}
			if res.Patch.Title != tc.wantTitle {
				t.Fatalf("title = %q, want %q", res.Patch.Title, tc.wantTitle)
			}
			if res.Patch.Type != tc.wantType {
				t.Fatalf("type = %q, want %q", res.Patch.Type, tc.wantType)
			}
			if tc.wantDOI != "" && res.Patch.DOI != tc.wantDOI {
				t.Fatalf("doi = %q, want %q", res.Patch.DOI, tc.wantDOI)
			}
			if tc.wantVenue != "" && res.Patch.Venue != tc.wantVenue {
				t.Fatalf("venue = %q, want %q", res.Patch.Venue, tc.wantVenue)
			}
			if tc.wantYear > 0 && (res.Patch.Year == nil || *res.Patch.Year != tc.wantYear) {
				t.Fatalf("year = %v, want %d", res.Patch.Year, tc.wantYear)
			}
			if tc.wantCreator != "" {
				if len(res.Patch.Creators) == 0 {
					t.Fatalf("expected creators, got none")
				}
				c0 := res.Patch.Creators[0]
				if c0.Family != tc.wantCreator && c0.Literal != tc.wantCreator {
					t.Fatalf("first creator = %+v, want %q", c0, tc.wantCreator)
				}
			}
			if tc.wantOAPDF != "" {
				if res.Patch.OpenAccessPDFURL != tc.wantOAPDF || res.Patch.OpenAccessEvidence == nil {
					t.Fatalf("OA PDF = (%q, %+v), want %q", res.Patch.OpenAccessPDFURL, res.Patch.OpenAccessEvidence, tc.wantOAPDF)
				}
			} else if res.Patch.OpenAccessPDFURL != "" {
				t.Fatalf("closed-access adapter %q leaked OpenAccessPDFURL=%q", tc.adapter, res.Patch.OpenAccessPDFURL)
			}
			if tc.wantExtraPD != "" {
				gotExtra, _ := res.Patch.Extra["pdf_url"].(string)
				if gotExtra != tc.wantExtraPD {
					t.Fatalf("extra[pdf_url] = %q, want %q", gotExtra, tc.wantExtraPD)
				}
			}
		})
	}
}

func TestSiteTranslators_FetchExportGated(t *testing.T) {
	t.Run("secondary_export_flows_and_gate", func(t *testing.T) {
		var sawAuthHops atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/doi/10.1002/asi.9999":
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<html><head><meta name="citation_doi" content="10.1002/asi.9999"><meta name="citation_title" content="HTML Title Fallback"></head><body></body></html>`))
			case "/action/downloadCitation":
				w.Header().Set("Content-Type", "application/x-bibtex")
				_, _ = w.Write([]byte("@article{asi9999,\n  title={BibTeX Enhanced ‐ Wiley Title},\n  author={NULL, NULL and Garfield, Eugene},\n  journal={JASIST},\n  year={2018},\n  volume={69},\n  pages={101--112},\n  doi={10.1002/asi.9999}\n}\n"))
			case "/forum":
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<html><head><meta name="citation_title" content="Paper With Generic Export Link"><link rel="alternate" type="application/x-bibtex" href="/export.bib"></head><body></body></html>`))
			case "/export.bib":
				w.Header().Set("Content-Type", "application/x-bibtex")
				_, _ = w.Write([]byte("@inproceedings{or2024,\n  title={Exported Generic Paper},\n  author={Hinton, Geoffrey},\n  booktitle={ICLR},\n  year={2024}\n}\n"))
			case "/kcms2/article/abstract":
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<html><head></head><body><input id="export-url" value="/dm8/API/GetExport"><input id="export-id" value="CJFD!TEST02!1!0"><div class="wx-tit"><h1>DOM知网标题</h1></div></body></html>`))
			case "/dm8/API/GetExport":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []map[string]any{
						{
							"mode":  "EndNote",
							"value": []string{"%0 Journal Article\n%T 基于深度学习的文献分析\n%A 王五\n%J 软件学报\n%D 2023\n%V 34\n%N 2\n%P 100-115\n%R 10.13328/j.cnki.jos.006700\n%X 详细摘要文本。"},
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		reg := NewSiteRegistry(defaultTestSpecs(), SiteRegistryConfig{
			Privacy:    privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
			HTTPClient: srv.Client(),
			AuthorizeHop: func(_ context.Context, _ *url.URL, private bool) error {
				if private {
					return privacy.ErrDenied
				}
				sawAuthHops.Add(1)
				return nil
			},
			MinIntervalOverride: func(string) time.Duration { return time.Millisecond },
		})

		// 1. Wiley secondary POST export (2 hops authorized: page GET + downloadCitation POST).
		before := sawAuthHops.Load()
		resWiley, err := reg.FetchSite(context.Background(), srv.URL+"/doi/10.1002/asi.9999", SiteFetchOptions{AdapterID: "wiley"})
		if err != nil {
			t.Fatalf("FetchSite wiley failed: %v", err)
		}
		if sawAuthHops.Load()-before != 2 {
			t.Fatalf("expected 2 authorized hops (GET + export POST), got %d", sawAuthHops.Load()-before)
		}
		if !strings.Contains(resWiley.Patch.Title, "BibTeX Enhanced - Wiley Title") {
			t.Fatalf("expected BibTeX dash-normalized title, got %q", resWiley.Patch.Title)
		}
		// Null, Null author must be stripped by Wiley translator.
		if len(resWiley.Patch.Creators) != 1 || resWiley.Patch.Creators[0].Family != "Garfield" {
			t.Fatalf("expected Null Null removed, got %+v", resWiley.Patch.Creators)
		}

		// 2. CNKI EndNote export POST API.
		resCNKI, err := reg.FetchSite(context.Background(), srv.URL+"/kcms2/article/abstract?dbcode=CJFD", SiteFetchOptions{AdapterID: "cnki"})
		if err != nil {
			t.Fatalf("FetchSite cnki failed: %v", err)
		}
		if resCNKI.Patch.Title != "基于深度学习的文献分析" || resCNKI.Patch.Venue != "软件学报" || resCNKI.Patch.Volume != "34" {
			t.Fatalf("unexpected cnki export patch: %+v", resCNKI.Patch)
		}
		if len(resCNKI.Patch.Creators) != 1 || resCNKI.Patch.Creators[0].Literal != "王五" {
			t.Fatalf("unexpected cnki CJK author: %+v", resCNKI.Patch.Creators)
		}

		// 3. Generic export <link rel="alternate" type="application/x-bibtex">
		resGen, err := reg.FetchSite(context.Background(), srv.URL+"/forum", SiteFetchOptions{AdapterID: "generic"})
		if err != nil {
			t.Fatalf("FetchSite generic export link failed: %v", err)
		}
		if resGen.Patch.Title != "Exported Generic Paper" || resGen.Patch.Type != "conference" {
			t.Fatalf("unexpected generic export result: %+v", resGen.Patch)
		}

		// 4. Private flag denies outbound request cleanly before dialing.
		_, err = reg.FetchSite(context.Background(), srv.URL+"/doi/10.1002/asi.9999", SiteFetchOptions{AdapterID: "wiley", Private: true})
		if !errors.Is(err, privacy.ErrDenied) {
			t.Fatalf("expected privacy.ErrDenied on private:true, got %v", err)
		}
	})

	t.Run("all_translator_secondary_export_formats", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasPrefix(r.URL.Path, "/document/"):
				_, _ = w.Write([]byte(`<html><head><meta name="citation_title" content="HTML Title"><meta name="citation_doi" content="10.1109/5.771073"></head><body></body></html>`))
			case r.URL.Path == "/rest/search/citation/format":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{
					"data": "@null{ieee99,\n  title={Proc &amp; Algos},\n  author={Shannon, Claude},\n  journal={Proc. IEEE},\n  year={1999}\n}",
				})
			case strings.HasPrefix(r.URL.Path, "/doi/10.1145/"):
				_, _ = w.Write([]byte(`<html><head><meta name="citation_doi" content="10.1145/1596655.1596682"></head><body></body></html>`))
			case r.URL.Path == "/action/exportCiteProcCitation":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{{
						"10.1145/1596655.1596682": map[string]any{
							"type":            "PAPER_CONFERENCE",
							"title":           "Fast &amp; Scale",
							"author":          []map[string]string{{"family": "Dean", "given": "Jeff"}},
							"container-title": "SOSP",
							"volume":          "1",
							"page":            "1-12",
							"DOI":             "10.1145/1596655.1596682",
							"issued":          map[string]any{"date-parts": [][]int{{2009, 10, 1}}},
						},
					}},
				})
			case strings.HasPrefix(r.URL.Path, "/science/article/pii/"):
				_, _ = w.Write([]byte(`<html><head><meta name="citation_pii" content="S0896627311004430"><meta name="citation_title" content="Fallback"></head><body><div id="export-citation-popover"></div></body></html>`))
			case r.URL.Path == "/sdfe/arp/cite":
				_, _ = w.Write([]byte("TY  - JOUR\nTI  - Circuit Topology\nAU  - HUBEL, DAVID\nJO  - Neuron\nVL  - Volume 70\nPY  - 2011\nDO  - 10.1016/j.neuron.2011.05.019\nER  - \n"))
			case strings.HasPrefix(r.URL.Path, "/stable/"):
				_, _ = w.Write([]byte(`<html><head><meta name="citation_title" content="Chicken Origins"></head><body></body></html>`))
			case strings.HasPrefix(r.URL.Path, "/citation/ris/"):
				_, _ = w.Write([]byte("TY  - JOUR\nTI  - Domestic Fowl Notes\nAU  - Smith, Jane\nJO  - Agricultural History\nPY  - 1980\nAB  - <p>[Study of&#x20;early breeds.]</p>\nER  - \n"))
			case r.URL.Path == "/iop/article/10.1088/1/meta":
				_, _ = w.Write([]byte(`<html><head><meta name="citation_title" content="cylindricalvessel typo"></head><body><a class="btn-cit-abs-bib" href="/iop/export.bib">BibTeX</a></body></html>`))
			case r.URL.Path == "/iop/export.bib":
				_, _ = w.Write([]byte("@article{iop1,\n  title={Clean Hydrodynamical Title},\n  author={Batina, J.},\n  journal={J. Phys. D},\n  year={2001}\n}"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		reg := NewSiteRegistry(defaultTestSpecs(), SiteRegistryConfig{
			Privacy:             privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
			HTTPClient:          srv.Client(),
			MinIntervalOverride: func(string) time.Duration { return time.Millisecond },
		})

		if res, err := reg.FetchSite(context.Background(), srv.URL+"/document/4607247", SiteFetchOptions{AdapterID: "ieee"}); err != nil || res.Patch.Title != "Proc & Algos" {
			t.Fatalf("ieee export failed: err=%v patch=%+v", err, res.Patch)
		}
		if res, err := reg.FetchSite(context.Background(), srv.URL+"/doi/10.1145/1596655.1596682", SiteFetchOptions{AdapterID: "acm"}); err != nil || res.Patch.Type != "conference" || res.Patch.Date != "2009-10-01" {
			t.Fatalf("acm CSL-JSON export failed: err=%v patch=%+v", err, res.Patch)
		}
		if res, err := reg.FetchSite(context.Background(), srv.URL+"/science/article/pii/S0896627311004430", SiteFetchOptions{AdapterID: "sciencedirect"}); err != nil || res.Patch.Volume != "70" || len(res.Patch.Creators) == 0 || res.Patch.Creators[0].Family != "Hubel" {
			t.Fatalf("sciencedirect RIS export failed: err=%v patch=%+v", err, res.Patch)
		}
		if res, err := reg.FetchSite(context.Background(), srv.URL+"/stable/1593514", SiteFetchOptions{AdapterID: "jstor"}); err != nil || !strings.Contains(res.Patch.Abstract, "early breeds") {
			t.Fatalf("jstor RIS export failed: err=%v patch=%+v", err, res.Patch)
		}
		if res, err := reg.FetchSite(context.Background(), srv.URL+"/iop/article/10.1088/1/meta", SiteFetchOptions{AdapterID: "iop"}); err != nil || res.Patch.Title != "Clean Hydrodynamical Title" {
			t.Fatalf("iop bibtex export failed: err=%v patch=%+v", err, res.Patch)
		}
	})

	t.Run("cross_origin_export_blocked_graceful_fallback", func(t *testing.T) {
		var blockedHosts []string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><meta name="citation_title" content="Springer HTML Fallback Title"><meta name="citation_author" content="Hinton, Geoffrey"><meta name="citation_doi" content="10.1007/978-3-540-88682-2_1"></head><body></body></html>`))
		}))
		defer srv.Close()

		srvURL, _ := url.Parse(srv.URL)
		reg := NewSiteRegistry(defaultTestSpecs(), SiteRegistryConfig{
			Privacy:    privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
			HTTPClient: srv.Client(),
			AuthorizeHop: func(_ context.Context, target *url.URL, _ bool) error {
				if target.Host != srvURL.Host {
					blockedHosts = append(blockedHosts, target.Hostname())
					return privacy.ErrDenied
				}
				return nil
			},
			MinIntervalOverride: func(string) time.Duration { return time.Millisecond },
		})

		res, err := reg.FetchSite(context.Background(), srv.URL+"/chapter/10.1007/978-3-540-88682-2_1", SiteFetchOptions{AdapterID: "springer"})
		if err != nil {
			t.Fatalf("expected graceful fallback when cross-origin RIS is denied, got err=%v", err)
		}
		if res.Patch.Title != "Springer HTML Fallback Title" {
			t.Fatalf("unexpected fallback title: %q", res.Patch.Title)
		}
		if len(blockedHosts) != 1 || blockedHosts[0] != "citation-needed.springer.com" {
			t.Fatalf("expected cross-origin gate check for citation-needed.springer.com, got %v", blockedHosts)
		}
	})
}

func TestSiteTranslators_RealSavedHTMLGolden(t *testing.T) {
	reg := DefaultSiteRegistry()
	cases := []struct {
		fixture         string
		url             string
		wantAdapter     string
		wantType        string
		wantTitle       string
		wantDOI         string
		wantArXivID     string
		wantPMID        string
		wantVenue       string
		wantVolume      string
		wantPages       string
		wantEmptyPages  bool
		wantYear        int
		wantDatePrefix  string
		wantAuthors     int
		wantFirstFamily string
		wantAbsContains string
		wantMinAbsLen   int
		wantOA          bool
		wantVerifyOA    bool
	}{
		{
			fixture:         "acl_q18_1001.html",
			url:             "https://aclanthology.org/Q18-1001/",
			wantAdapter:     "acl",
			wantType:        "article",
			wantTitle:       "Whodunnit? Crime Drama as a Case for Natural Language Understanding",
			wantDOI:         "10.1162/tacl_a_00001",
			wantVenue:       "Transactions of the Association for Computational Linguistics",
			wantVolume:      "6",
			wantPages:       "1-15",
			wantYear:        2018,
			wantDatePrefix:  "2018",
			wantAuthors:     3,
			wantFirstFamily: "Frermann",
			wantOA:          true,
		},
		{
			fixture:         "acl_anthology.html",
			url:             "https://aclanthology.org/N19-1423/",
			wantAdapter:     "acl",
			wantType:        "conference",
			wantTitle:       "BERT: Pre-training of Deep Bidirectional Transformers for Language Understanding",
			wantDOI:         "10.18653/v1/n19-1423",
			wantPages:       "4171-4186",
			wantYear:        2019,
			wantDatePrefix:  "2019-06",
			wantAuthors:     4,
			wantFirstFamily: "Devlin",
			wantOA:          true,
		},
		{
			fixture:         "pmc_real.html",
			url:             "https://pmc.ncbi.nlm.nih.gov/articles/PMC2377243/",
			wantAdapter:     "pubmed",
			wantTitle:       "Effects of long-term low-dose oxygen supplementation on the epithelial function, collagen metabolism and interstitial fibrogenesis in the guinea pig lung",
			wantDOI:         "10.1186/1465-9921-9-37",
			wantPMID:        "18439301",
			wantVenue:       "Respiratory Research",
			wantVolume:      "9",
			wantYear:        2008,
			wantDatePrefix:  "2008",
			wantAuthors:     7,
			wantFirstFamily: "Aoki",
			wantAbsContains: "We conclude that long-term low-dose oxygen exposure",
			wantMinAbsLen:   500,
			wantOA:          true,
			wantVerifyOA:    true,
		},
		{
			fixture:         "plos_real.html",
			url:             "https://journals.plos.org/plosbiology/article?id=10.1371/journal.pbio.1001090",
			wantAdapter:     "plos",
			wantTitle:       "The Naturally Processed CD95L Elicits a c-Yes/Calcium/PI3K-Driven Cell Migration Pathway",
			wantDOI:         "10.1371/journal.pbio.1001090",
			wantVenue:       "PLOS Biology",
			wantYear:        2011,
			wantDatePrefix:  "2011",
			wantAuthors:     14,
			wantAbsContains: "CD95L",
			wantMinAbsLen:   300,
			wantOA:          true,
		},
		{
			fixture:         "frontiers_real.html",
			url:             "https://www.frontiersin.org/journals/psychology/articles/10.3389/fpsyg.2011.00326/full",
			wantAdapter:     "frontiers",
			wantTitle:       "What are the Visual Features Underlying Rapid Object Recognition?",
			wantDOI:         "10.3389/fpsyg.2011.00326",
			wantVenue:       "Frontiers in Psychology",
			wantVolume:      "2",
			wantEmptyPages:  true,
			wantYear:        2011,
			wantDatePrefix:  "2011",
			wantAuthors:     2,
			wantAbsContains: "visual features",
			wantMinAbsLen:   300,
			wantOA:          true,
		},
		{
			fixture:         "iop_real.html",
			url:             "https://iopscience.iop.org/article/10.1088/0022-3727/34/10/311/meta",
			wantAdapter:     "iop",
			wantTitle:       "Hydrodynamical simulation of the electric wind in a cylindricalvessel with positive point-to-plane device",
			wantDOI:         "10.1088/0022-3727/34/10/311",
			wantYear:        2001,
			wantDatePrefix:  "2001",
			wantAuthors:     5,
			wantAbsContains: "Electrical corona discharges",
			wantMinAbsLen:   500,
			wantOA:          false,
		},
		{
			fixture:         "nature.html",
			url:             "https://www.nature.com/articles/nature14539",
			wantAdapter:     "nature",
			wantType:        "article",
			wantTitle:       "Deep learning",
			wantDOI:         "10.1038/nature14539",
			wantVenue:       "Nature",
			wantVolume:      "521",
			wantYear:        2015,
			wantDatePrefix:  "2015-05",
			wantAuthors:     3,
			wantFirstFamily: "LeCun",
			wantMinAbsLen:   200,
			wantOA:          false,
		},
		{
			fixture:         "springer_link.html",
			url:             "https://link.springer.com/article/10.1007/s11263-024-02164-x",
			wantAdapter:     "springer",
			wantType:        "article",
			wantTitle:       "UPR-Net: A Unified Pyramid Recurrent Network for Video Frame Interpolation",
			wantDOI:         "10.1007/s11263-024-02164-x",
			wantVenue:       "International Journal of Computer Vision",
			wantVolume:      "133",
			wantYear:        2025,
			wantDatePrefix:  "2025-01",
			wantAuthors:     7,
			wantFirstFamily: "Jin",
			wantMinAbsLen:   200,
			wantOA:          false,
		},
		{
			fixture:         "arxiv_abs.html",
			url:             "https://arxiv.org/abs/1706.03762",
			wantAdapter:     "arxiv",
			wantTitle:       "Attention Is All You Need",
			wantArXivID:     "1706.03762",
			wantYear:        2017,
			wantDatePrefix:  "2017-06-12",
			wantAuthors:     8,
			wantFirstFamily: "Vaswani",
			wantAbsContains: "Transformer",
			wantMinAbsLen:   400,
			wantOA:          true,
			wantVerifyOA:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			rawHTML := loadSiteFixture(t, tc.fixture)
			res, err := reg.ParseHTML(tc.url, rawHTML)
			if err != nil {
				t.Fatalf("ParseHTML(%s) error: %v", tc.fixture, err)
			}
			if res.Adapter != tc.wantAdapter {
				t.Fatalf("adapter = %q, want %q", res.Adapter, tc.wantAdapter)
			}
			if tc.wantType != "" && res.Patch.Type != tc.wantType {
				t.Fatalf("type = %q, want %q", res.Patch.Type, tc.wantType)
			}
			if res.Patch.Title != tc.wantTitle {
				t.Fatalf("title = %q, want %q", res.Patch.Title, tc.wantTitle)
			}
			if tc.wantDOI != "" && res.Patch.DOI != tc.wantDOI {
				t.Fatalf("doi = %q, want %q", res.Patch.DOI, tc.wantDOI)
			}
			if tc.wantArXivID != "" && res.Patch.ArXivID != tc.wantArXivID {
				t.Fatalf("arxivId = %q, want %q", res.Patch.ArXivID, tc.wantArXivID)
			}
			if tc.wantPMID != "" && res.Patch.PMID != tc.wantPMID {
				t.Fatalf("pmid = %q, want %q", res.Patch.PMID, tc.wantPMID)
			}
			if tc.wantVenue != "" && res.Patch.Venue != tc.wantVenue {
				t.Fatalf("venue = %q, want %q", res.Patch.Venue, tc.wantVenue)
			}
			if tc.wantVolume != "" && res.Patch.Volume != tc.wantVolume {
				t.Fatalf("volume = %q, want %q", res.Patch.Volume, tc.wantVolume)
			}
			if tc.wantPages != "" && res.Patch.Pages != tc.wantPages {
				t.Fatalf("pages = %q, want %q", res.Patch.Pages, tc.wantPages)
			}
			if tc.wantEmptyPages && res.Patch.Pages != "" {
				t.Fatalf("pages = %q, want empty (articleID must not populate pages)", res.Patch.Pages)
			}
			if res.Patch.Year == nil || *res.Patch.Year != tc.wantYear {
				t.Fatalf("year = %v, want %d", res.Patch.Year, tc.wantYear)
			}
			if tc.wantDatePrefix != "" && !strings.HasPrefix(res.Patch.Date, tc.wantDatePrefix) {
				t.Fatalf("date = %q, want prefix %q", res.Patch.Date, tc.wantDatePrefix)
			}
			authorsCount := 0
			for _, c := range res.Patch.Creators {
				if c.Role == "" || c.Role == "author" {
					authorsCount++
				}
			}
			if authorsCount != tc.wantAuthors {
				t.Fatalf("authors count = %d (total creators %d: %+v), want %d", authorsCount, len(res.Patch.Creators), res.Patch.Creators, tc.wantAuthors)
			}
			if tc.wantFirstFamily != "" && (len(res.Patch.Creators) == 0 || res.Patch.Creators[0].Family != tc.wantFirstFamily) {
				t.Fatalf("first creator = %+v, want family %q", res.Patch.Creators, tc.wantFirstFamily)
			}
			if tc.wantAbsContains != "" && !strings.Contains(res.Patch.Abstract, tc.wantAbsContains) {
				t.Fatalf("abstract missing %q, got %q", tc.wantAbsContains, res.Patch.Abstract)
			}
			if tc.wantMinAbsLen > 0 && len(res.Patch.Abstract) < tc.wantMinAbsLen {
				t.Fatalf("abstract len = %d < %d (%q)", len(res.Patch.Abstract), tc.wantMinAbsLen, res.Patch.Abstract)
			}
			if tc.wantOA && res.Patch.OpenAccessPDFURL == "" {
				t.Fatalf("expected verified OpenAccessPDFURL for %s", tc.fixture)
			}
			if !tc.wantOA && res.Patch.OpenAccessPDFURL != "" {
				t.Fatalf("closed-access %s must not set OpenAccessPDFURL, got %q", tc.fixture, res.Patch.OpenAccessPDFURL)
			}
			if tc.wantVerifyOA {
				if _, ok := model.VerifiedExtraOpenAccessEvidence(res.Patch.OpenAccessPDFURL, res.Patch.Extra, nil); !ok {
					ev, _ := model.ParseOpenAccessEvidence(res.Patch.Extra)
					t.Fatalf("VerifiedExtraOpenAccessEvidence rejected OA for %s (criterion=%q)", tc.fixture, ev.Criterion)
				}
			}
		})
	}
}

func TestSiteTranslators_OpenAccessPolicy(t *testing.T) {
	reg := DefaultSiteRegistry()
	specs, err := LoadEmbeddedSiteSpecs()
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) < 25 {
		t.Fatalf("expected at least 25 site specs, got %d", len(specs))
	}
	// Verify every requested site adapter is registered and routable.
	expectedAdapters := []string{
		"ieee", "acm", "sciencedirect", "springer", "nature",
		"wiley", "tandf", "jstor", "acl", "arxiv",
		"pubmed", "openreview", "semanticscholar", "oxford", "iop",
		"mdpi", "frontiers", "plos", "cnki", "wanfang",
	}
	specMap := make(map[string]SiteSpec)
	for _, s := range specs {
		specMap[s.ID] = s
	}
	for _, id := range expectedAdapters {
		if _, ok := specMap[id]; !ok {
			t.Errorf("missing site spec %q in sites.json", id)
		}
		if getSiteTranslator(id) == nil {
			t.Errorf("missing siteTranslator registration for %q", id)
		}
	}
	if s, _ := reg.MatchURL("https://pmc.ncbi.nlm.nih.gov/articles/PMC12345/"); s.ID != "pubmed" {
		t.Fatalf("pmc URL matched %q, want pubmed", s.ID)
	}
	_ = model.OAEvidenceArXiv
}

func defaultTestSpecs() []SiteSpec {
	specs, err := LoadEmbeddedSiteSpecs()
	if err != nil {
		panic(err)
	}
	return specs
}

type siteTestRoundTripFunc func(*http.Request) (*http.Response, error)

func (f siteTestRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func makeSiteHTTPResponse(req *http.Request, status int, contentType, body string) *http.Response {
	h := make(http.Header)
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

type recordingSitePrivacy struct {
	base    privacy.Checker
	sources []string
}

func (p *recordingSitePrivacy) Check(meta privacy.RequestMeta, target *url.URL) error {
	p.sources = append(p.sources, meta.Source)
	return p.base.Check(meta, target)
}

func (p *recordingSitePrivacy) CheckContext(ctx context.Context, meta privacy.RequestMeta, target *url.URL) error {
	p.sources = append(p.sources, meta.Source)
	if cc, ok := p.base.(privacy.ContextChecker); ok {
		return cc.CheckContext(ctx, meta, target)
	}
	return p.base.Check(meta, target)
}

func TestSiteTranslators_FetchExportAndRegistryGates(t *testing.T) {
	pubmedXML := loadSiteFixture(t, "pubmed_20729678.xml")
	pmcJATSXML := loadSiteFixture(t, "pmc_2377243.xml")
	natureRIS := loadSiteFixture(t, "nature_14539.ris")
	aclBib := loadSiteFixture(t, "acl_q18_1001.bib")

	t.Run("translator_exports_real_payloads_and_metalless_gates", func(t *testing.T) {
		var sawSpringerPath string
		var sawFrontiersHosts []string
		rt := siteTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			// T&F + NEJM: page + BibTeX + RIS (with both DA and Y1; Y1 stripped).
			case r.URL.Host == "www.tandfonline.com" && r.URL.Path == "/doi/full/10.1080/1234.5678":
				return makeSiteHTTPResponse(r, 200, "text/html", `<!doctype html><html><head>
					<meta name="citation_doi" content="10.1080/1234.5678">
				</head><body>
					<h1>Main T&amp;F Title</h1>
					<div class="sub-title"><h2>Subtitle Part</h2></div>
					<span property="datePublished">2022</span>
				</body></html>`), nil
			case r.URL.Host == "www.tandfonline.com" && r.URL.Path == "/action/downloadCitation":
				b, _ := io.ReadAll(r.Body)
				bodyStr := string(b)
				if strings.Contains(bodyStr, "format=bibtex") {
					return makeSiteHTTPResponse(r, 200, "application/x-bibtex", `@article{tf22,
					  title={Main T\&F Title &amp; Analysis},
					  author={Doe, Jane},
					  journal={Journal of Testing},
					  volume={10},
					  pages={11–20},
					  abstract={Abstract: This study evaluates.},
					  year={2022}
					}`), nil
				}
				if strings.Contains(bodyStr, "format=ris") {
					return makeSiteHTTPResponse(r, 200, "application/x-research-info-systems", strings.Join([]string{
						"TY  - JOUR",
						"AU  - Doe, Jane",
						"DA  - 2022/04/15/",
						"Y1  - 2021",
						"PB  - Taylor & Francis",
						"SN  - 1234-5678",
						"ER  -",
					}, "\n")), nil
				}
				return makeSiteHTTPResponse(r, 400, "text/plain", "unsupported tandf format"), nil

			// arXiv: minimal HTML -> export.arxiv.org Atom XML.
			case r.URL.Host == "arxiv.org" && r.URL.Path == "/abs/2401.00001":
				return makeSiteHTTPResponse(r, 200, "text/html", `<html><head><title>arXiv minimal</title></head><body></body></html>`), nil
			case r.URL.Host == "export.arxiv.org" && r.URL.Path == "/api/query":
				return makeSiteHTTPResponse(r, 200, "application/atom+xml", `<?xml version="1.0" encoding="UTF-8"?>
				<feed xmlns="http://www.w3.org/2005/Atom">
				  <entry>
				    <title>Atom Feed Title</title>
				    <summary>Detailed Atom abstract.</summary>
				    <published>2024-01-03T00:00:00Z</published>
				    <author><name>Ada Lovelace</name></author>
				  </entry>
				</feed>`), nil

			// PubMed HTML -> eutils db=PubMed real fixture XML.
			case r.URL.Host == "pubmed.ncbi.nlm.nih.gov" && r.URL.Path == "/20729678/":
				return makeSiteHTTPResponse(r, 200, "text/html", `<html><head><meta name="citation_pmid" content="20729678"></head><body></body></html>`), nil
			case r.URL.Host == "eutils.ncbi.nlm.nih.gov" && strings.Contains(r.URL.RawQuery, "db=PubMed"):
				return makeSiteHTTPResponse(r, 200, "application/xml", pubmedXML), nil

			// PMC without citation_pmid -> eutils db=pmc real JATS XML fixture.
			case r.URL.Host == "pmc.ncbi.nlm.nih.gov" && r.URL.Path == "/articles/PMC2377243/":
				return makeSiteHTTPResponse(r, 200, "text/html", `<html><head><title>PMC2377243 shell</title></head><body></body></html>`), nil
			case r.URL.Host == "eutils.ncbi.nlm.nih.gov" && strings.Contains(r.URL.RawQuery, "db=pmc"):
				return makeSiteHTTPResponse(r, 200, "application/xml", pmcJATSXML), nil

			// Oxford Silverchair input[name="resourceId"] + .ii-pub-date + single page 4-4.
			case r.URL.Host == "academic.oup.com" && r.URL.Path == "/mind/article/130/1/4/5000001":
				return makeSiteHTTPResponse(r, 200, "text/html", `<html><head></head><body>
					<div class="citation-download-wrap"><input name="resourceId" value="5000001"><input name="resourceType" value="3"></div>
					<span class="ii-pub-date">January 1901</span>
				</body></html>`), nil
			case r.URL.Host == "academic.oup.com" && r.URL.Path == "/Citation/Download":
				return makeSiteHTTPResponse(r, 200, "application/x-research-info-systems", "TY  - JOUR\nTI  - On Denoting\nAU  - Russell, Bertrand\nJO  - Mind\nVL  - X\nSP  - 4\nEP  - 4\nPY  - 1901\nER  -"), nil

			// Frontiers same-origin /bibTex across both subdomains.
			case (r.URL.Host == "journal.frontiersin.org" || r.URL.Host == "www.frontiersin.org") && strings.HasSuffix(r.URL.Path, "/full"):
				sawFrontiersHosts = append(sawFrontiersHosts, r.URL.Host)
				return makeSiteHTTPResponse(r, 200, "text/html", `<html><head><title>Frontiers minimal</title></head><body></body></html>`), nil
			case (r.URL.Host == "journal.frontiersin.org" || r.URL.Host == "www.frontiersin.org") && r.URL.Path == "/articles/10.3389/fpsyg.2011.00326/bibTex":
				sawFrontiersHosts = append(sawFrontiersHosts, r.URL.Host)
				return makeSiteHTTPResponse(r, 200, "application/x-bibtex", `@ARTICLE{f11,
				  author={Rousselet, Guillaume},
				  title={Frontiers Same-Origin BibTeX},
				  journal={Frontiers in Psychology},
				  volume={2},
				  year={2011},
				  doi={10.3389/fpsyg.2011.00326}
				}`), nil

			// Springer citation-needed unescaped DOI slashes.
			case r.URL.Host == "link.springer.com" && r.URL.Path == "/chapter/10.1007/978-3-540-88682-2_1":
				return makeSiteHTTPResponse(r, 200, "text/html", `<html><head><meta name="citation_doi" content="10.1007/978-3-540-88682-2_1"><meta name="citation_title" content="Springer Chapter"></head><body></body></html>`), nil
			case r.URL.Host == "citation-needed.springer.com":
				sawSpringerPath = r.URL.EscapedPath()
				return makeSiteHTTPResponse(r, 200, "application/x-research-info-systems", "TY  - CHAP\nTI  - Unescaped Springer Chapter\nAU  - Dalal, Navneet\nT2  - Computer Vision – ECCV 2008\nPY  - 2008\nER  -"), nil

			// Nature RIS export via data-track-action link with real fixture.
			case r.URL.Host == "www.nature.com" && r.URL.Path == "/articles/nature14539":
				return makeSiteHTTPResponse(r, 200, "text/html", `<html><head><title>Deep learning | Nature</title></head><body>
					<a data-track-action="download article citation" href="/articles/nature14539.ris">Download citation</a>
				</body></html>`), nil
			case r.URL.Host == "www.nature.com" && r.URL.Path == "/articles/nature14539.ris":
				return makeSiteHTTPResponse(r, 200, "application/x-research-info-systems", natureRIS), nil

			// ACL .bib export with real fixture.
			case r.URL.Host == "aclanthology.org" && r.URL.Path == "/Q18-1001/":
				return makeSiteHTTPResponse(r, 200, "text/html", `<html><head><title>ACL minimal shell</title></head><body></body></html>`), nil
			case r.URL.Host == "aclanthology.org" && r.URL.Path == "/Q18-1001.bib":
				return makeSiteHTTPResponse(r, 200, "application/x-bibtex", aclBib), nil

			// Meta-less JSTOR page must STILL trigger FetchExport despite HasScholarlyMeta=false.
			case r.URL.Host == "www.jstor.org" && r.URL.Path == "/stable/1593514":
				return makeSiteHTTPResponse(r, 200, "text/html", `<html><head><title>JSTOR Shell</title></head><body><div>Article Page</div></body></html>`), nil
			case r.URL.Host == "www.jstor.org" && strings.HasPrefix(r.URL.Path, "/citation/ris/"):
				return makeSiteHTTPResponse(r, 200, "application/x-research-info-systems", "TY  - JOUR\nTI  - JSTOR Meta-less Success\nAU  - Jane Doe\nJO  - Isis\nVL  - 1\nSP  - 10\nEP  - 20\nPY  - 1995\nER  -"), nil

			// Translator FetchExport returns !ok -> falls back to generic <link rel="alternate">.
			case r.URL.Host == "onlinelibrary.wiley.com" && r.URL.Path == "/doi/10.1002/fallback.1":
				return makeSiteHTTPResponse(r, 200, "text/html", `<html><head>
					<meta name="citation_title" content="HTML Title">
					<link rel="alternate" type="application/x-bibtex" href="/alt-export.bib">
				</head><body></body></html>`), nil
			case r.URL.Host == "onlinelibrary.wiley.com" && r.URL.Path == "/alt-export.bib":
				return makeSiteHTTPResponse(r, 200, "application/x-bibtex", "@article{fb,\n  title={Generic Alternate Fallback Worked},\n  author={Turing, Alan},\n  journal={Proc. LMS},\n  year={1936}\n}"), nil
			default:
				return makeSiteHTTPResponse(r, 404, "text/plain", "not found: "+r.URL.String()), nil
			}
		})

		reg := NewSiteRegistry(defaultTestSpecs(), SiteRegistryConfig{
			Privacy:             privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
			HTTPClient:          &http.Client{Transport: rt},
			MinIntervalOverride: func(string) time.Duration { return time.Millisecond },
		})

		// 1. T&F BibTeX + RIS + subtitle + Y1 strip.
		tfRes, err := reg.FetchSite(context.Background(), "https://www.tandfonline.com/doi/full/10.1080/1234.5678", SiteFetchOptions{})
		if err != nil {
			t.Fatalf("tandf failed: %v", err)
		}
		if tfRes.Patch.Date != "2022-04-15" || tfRes.Patch.Publisher != "Taylor & Francis" || tfRes.Patch.Extra["issn"] != "1234-5678" || tfRes.Patch.Pages != "11-20" {
			t.Fatalf("tandf RIS+BibTeX merge failed: %+v", tfRes.Patch)
		}

		// 2. arXiv Atom fallback.
		axRes, err := reg.FetchSite(context.Background(), "https://arxiv.org/abs/2401.00001", SiteFetchOptions{})
		if err != nil {
			t.Fatalf("arxiv Atom failed: %v", err)
		}
		if axRes.Patch.Title != "Atom Feed Title" || axRes.Patch.Date != "2024-01-03" || len(axRes.Patch.Creators) != 1 || axRes.Patch.Creators[0].Family != "Lovelace" {
			t.Fatalf("arxiv Atom patch unexpected: %+v", axRes.Patch)
		}

		// 3. PubMed real XML fixture.
		pmRes, err := reg.FetchSite(context.Background(), "https://pubmed.ncbi.nlm.nih.gov/20729678/", SiteFetchOptions{})
		if err != nil {
			t.Fatalf("pubmed failed: %v", err)
		}
		if !strings.Contains(pmRes.Patch.Title, "Zotero") || pmRes.Patch.Pages != "205-7" || len(pmRes.Patch.Creators) != 2 || pmRes.Patch.Creators[0].Family != "Coar" {
			t.Fatalf("pubmed XML patch unexpected: %+v", pmRes.Patch)
		}

		// 4. PMC without citation_pmid -> db=pmc real JATS XML fixture.
		pmcRes, err := reg.FetchSite(context.Background(), "https://pmc.ncbi.nlm.nih.gov/articles/PMC2377243/", SiteFetchOptions{})
		if err != nil {
			t.Fatalf("pmc JATS failed: %v", err)
		}
		if pmcRes.Patch.DOI != "10.1186/1465-9921-9-37" || pmcRes.Patch.PMID != "18439301" || len(pmcRes.Patch.Creators) != 7 || pmcRes.Patch.OpenAccessPDFURL == "" {
			t.Fatalf("pmc JATS patch unexpected: %+v", pmcRes.Patch)
		}
		if _, ok := model.VerifiedExtraOpenAccessEvidence(pmcRes.Patch.OpenAccessPDFURL, pmcRes.Patch.Extra, nil); !ok {
			t.Fatalf("pmc JATS OA evidence must be verified canonical")
		}

		// 5. Oxford Silverchair resourceId + .ii-pub-date + single page collapse.
		oxRes, err := reg.FetchSite(context.Background(), "https://academic.oup.com/mind/article/130/1/4/5000001", SiteFetchOptions{})
		if err != nil {
			t.Fatalf("oxford failed: %v", err)
		}
		if oxRes.Patch.Title != "On Denoting" || oxRes.Patch.Pages != "4" || oxRes.Patch.Date != "1901-01" {
			t.Fatalf("oxford patch unexpected: %+v", oxRes.Patch)
		}

		// 6. Frontiers same-origin /bibTex across subdomains.
		for _, host := range []string{"journal.frontiersin.org", "www.frontiersin.org"} {
			frRes, err := reg.FetchSite(context.Background(), "https://"+host+"/articles/10.3389/fpsyg.2011.00326/full", SiteFetchOptions{})
			if err != nil || frRes.Patch.Title != "Frontiers Same-Origin BibTeX" {
				t.Fatalf("frontiers (%s) failed: err=%v patch=%+v", host, err, frRes.Patch)
			}
		}
		if len(sawFrontiersHosts) != 4 || sawFrontiersHosts[0] != sawFrontiersHosts[1] || sawFrontiersHosts[2] != sawFrontiersHosts[3] {
			t.Fatalf("expected same-origin Frontiers export hosts, got %v", sawFrontiersHosts)
		}

		// 7. Springer citation-needed keeps unescaped '/' in DOI path.
		spRes, err := reg.FetchSite(context.Background(), "https://link.springer.com/chapter/10.1007/978-3-540-88682-2_1", SiteFetchOptions{})
		if err != nil || spRes.Patch.Title != "Unescaped Springer Chapter" {
			t.Fatalf("springer failed: err=%v patch=%+v", err, spRes.Patch)
		}
		if sawSpringerPath != "/v2/references/10.1007/978-3-540-88682-2_1" {
			t.Fatalf("springer path escaped incorrectly: %q", sawSpringerPath)
		}

		// 8. Nature real RIS fixture via download article citation selector.
		natRes, err := reg.FetchSite(context.Background(), "https://www.nature.com/articles/nature14539", SiteFetchOptions{})
		if err != nil || natRes.Patch.Title != "Deep learning" || natRes.Patch.Pages != "436-444" || len(natRes.Patch.Creators) != 3 {
			t.Fatalf("nature RIS failed: err=%v patch=%+v", err, natRes.Patch)
		}

		// 9. ACL real BibTeX fixture.
		aclRes, err := reg.FetchSite(context.Background(), "https://aclanthology.org/Q18-1001/", SiteFetchOptions{})
		if err != nil || aclRes.Patch.Publisher != "MIT Press" || len(aclRes.Patch.Creators) < 7 {
			t.Fatalf("acl BibTeX failed: err=%v creators=%d patch=%+v", err, len(aclRes.Patch.Creators), aclRes.Patch)
		}

		// 10. Meta-less JSTOR still triggers FetchExport.
		jsRes, err := reg.FetchSite(context.Background(), "https://www.jstor.org/stable/1593514", SiteFetchOptions{})
		if err != nil || jsRes.Patch.Title != "JSTOR Meta-less Success" {
			t.Fatalf("jstor meta-less failed: err=%v patch=%+v", err, jsRes.Patch)
		}

		// 11. Generic ExportLinks fallback when translator FetchExport returns !ok.
		fbRes, err := reg.FetchSite(context.Background(), "https://onlinelibrary.wiley.com/doi/10.1002/fallback.1", SiteFetchOptions{})
		if err != nil || fbRes.Patch.Title != "Generic Alternate Fallback Worked" {
			t.Fatalf("generic ExportLinks fallback failed: err=%v patch=%+v", err, fbRes.Patch)
		}
	})

	t.Run("redirect_finalSpec_rate_limiter_and_cookie_jar_nil", func(t *testing.T) {
		var sawCookieOnExport atomic.Bool
		privRec := &recordingSitePrivacy{
			base: privacy.NewManager(privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)),
		}
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/start":
				http.Redirect(w, r, "https://www.jstor.org/stable/9990001", http.StatusFound)
			case "/article/1":
				http.SetCookie(w, &http.Cookie{Name: "session_track", Value: "secret"})
				_, _ = w.Write([]byte(`<html><head><link rel="alternate" type="application/x-bibtex" href="/export.bib"></head><body></body></html>`))
			case "/export.bib":
				if len(r.Cookies()) > 0 || r.Header.Get("Cookie") != "" {
					sawCookieOnExport.Store(true)
				}
				_, _ = w.Write([]byte(`@article{ck, title={Cookie-Free Export}, author={Doe, Jane}, year={2024}}`))
			}
		}))
		defer srv.Close()

		// Wrap srv.Client() transport to also handle post-redirect https://www.jstor.org.
		baseRT := srv.Client().Transport
		rt := siteTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "www.jstor.org" && r.URL.Path == "/stable/9990001" {
				return makeSiteHTTPResponse(r, 200, "text/html", `<html><head><meta name="citation_title" content="JSTOR After Redirect"></head><body></body></html>`), nil
			}
			if r.URL.Host == "www.jstor.org" && strings.HasPrefix(r.URL.Path, "/citation/ris/") {
				return makeSiteHTTPResponse(r, 200, "application/x-research-info-systems", "TY  - JOUR\nTI  - JSTOR Export Under Redirected Spec\nAU  - Doe, Jane\nPY  - 2024\nER  -"), nil
			}
			return baseRT.RoundTrip(r)
		})

		specs := defaultTestSpecs()
		reg := NewSiteRegistry(specs, SiteRegistryConfig{
			Privacy:             privRec,
			HTTPClient:          &http.Client{Transport: rt},
			MinIntervalOverride: func(string) time.Duration { return time.Millisecond },
		})

		// Redirect from unknown host (generic) to www.jstor.org -> export must use finalSpec "jstor".
		privRec.sources = nil
		redRes, err := reg.FetchSite(context.Background(), srv.URL+"/start", SiteFetchOptions{})
		if err != nil || redRes.Adapter != "jstor" || redRes.Patch.Title != "JSTOR Export Under Redirected Spec" {
			t.Fatalf("redirected FetchSite failed: err=%v adapter=%q patch=%+v", err, redRes.Adapter, redRes.Patch)
		}
		if len(privRec.sources) < 2 || privRec.sources[0] != "site:generic" || privRec.sources[len(privRec.sources)-1] != "site:jstor" {
			t.Fatalf("expected initial site:generic and export site:jstor, got %v", privRec.sources)
		}
		reg.limiterMu.Lock()
		_, hasJSTORRate := reg.limiters["jstor"]
		reg.limiterMu.Unlock()
		if !hasJSTORRate {
			t.Fatalf("expected reg.limiters to record post-redirect jstor export rate limit slot")
		}

		// client.Jar must be cleared even when server sends Set-Cookie.
		ckRes, err := reg.FetchSite(context.Background(), srv.URL+"/article/1", SiteFetchOptions{})
		if err != nil || ckRes.Patch.Title != "Cookie-Free Export" {
			t.Fatalf("cookie check FetchSite failed: err=%v patch=%+v", err, ckRes.Patch)
		}
		if sawCookieOnExport.Load() {
			t.Fatalf("HTTP client sent Cookie back on secondary request; expected Jar == nil")
		}
	})
}

func TestSiteTranslators_OptionalOfflineFixtures(t *testing.T) {
	reg := DefaultSiteRegistry()
	optional := []struct {
		file    string
		url     string
		adapter string
	}{
		{"ieee_xplore.html", "https://ieeexplore.ieee.org/document/8954524", "ieee"},
		{"acm_dl.html", "https://dl.acm.org/doi/10.1145/1596655.1596682", "acm"},
		{"sciencedirect.html", "https://www.sciencedirect.com/science/article/pii/S0896627311004430", "sciencedirect"},
		{"wiley.html", "https://onlinelibrary.wiley.com/doi/10.1002/asi.20892", "wiley"},
		{"tandf.html", "https://www.tandfonline.com/doi/full/10.1080/01621459.2016.1228536", "tandf"},
		{"jstor.html", "https://www.jstor.org/stable/1593514", "jstor"},
		{"pubmed.html", "https://pubmed.ncbi.nlm.nih.gov/20729678/", "pubmed"},
		{"openreview.html", "https://openreview.net/forum?id=rJgzzzZ0tu", "openreview"},
		{"semantic_scholar.html", "https://www.semanticscholar.org/paper/204e3073870fae3d05bcbc2f6a8e263d9b72e776", "semanticscholar"},
		{"oup_academic.html", "https://academic.oup.com/bioinformatics/article/36/1/325/5524653", "oxford"},
		{"mdpi.html", "https://www.mdpi.com/2072-4292/15/1/200", "mdpi"},
		{"cnki.html", "https://kns.cnki.net/kcms2/article/abstract?dbcode=CJFD&dbname=CJFDLAST2023&filename=RJXB202301001", "cnki"},
		{"wanfang.html", "https://d.wanfangdata.com.cn/periodical/jsjxb202301001", "wanfang"},
	}

	for _, tc := range optional {
		t.Run(tc.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Skipf("optional WAF-gated fixture %s not present locally: %v", tc.file, err)
			}
			res, err := reg.ParseHTML(tc.url, string(raw))
			if errors.Is(err, ErrAntiBotChallenge) {
				t.Skipf("fixture %s is an anti-bot challenge capture", tc.file)
			}
			if err != nil {
				t.Fatalf("ParseHTML(%s) error: %v", tc.file, err)
			}
			if res.Adapter != tc.adapter {
				t.Fatalf("adapter = %q, want %q", res.Adapter, tc.adapter)
			}
		})
	}
}

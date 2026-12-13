package parse

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
)

var (
	_ Parser         = (*GROBIDParser)(nil)
	_ DetailedParser = (*GROBIDParser)(nil)
)

const sampleGROBIDTEI = `<?xml version="1.0" encoding="UTF-8"?>
<TEI xmlns="http://www.tei-c.org/ns/1.0">
  <teiHeader>
    <fileDesc>
      <titleStmt>
        <title level="a" type="main">Attention Is All You Need</title>
      </titleStmt>
      <publicationStmt>
        <publisher>Curran Associates</publisher>
        <date type="published" when="2017-06-12">2017</date>
      </publicationStmt>
      <sourceDesc>
        <biblStruct>
          <analytic>
            <author>
              <persName><forename type="first">Ashish</forename><surname>Vaswani</surname></persName>
            </author>
            <author>
              <persName><forename type="first">Noam</forename><surname>Shazeer</surname></persName>
            </author>
            <idno type="DOI">10.5555/3295222.3295349</idno>
          </analytic>
          <monogr>
            <title level="m">Advances in Neural Information Processing Systems</title>
            <imprint>
              <biblScope unit="volume">30</biblScope>
              <biblScope unit="page" from="5998" to="6008"/>
            </imprint>
          </monogr>
        </biblStruct>
      </sourceDesc>
    </fileDesc>
    <encodingDesc>
      <appInfo>
        <application version="0.9.1" ident="GROBID"/>
      </appInfo>
    </encodingDesc>
    <profileDesc>
      <abstract>
        <p>The dominant sequence transduction models are based on complex recurrent neural networks.</p>
      </abstract>
    </profileDesc>
  </teiHeader>
  <text>
    <body>
      <div>
        <head n="1" coords="1,72.0,300.0,120.0,14.0">Introduction</head>
        <p coords="1,72.0,320.0,220.0,45.0">Recurrent models factor computation along symbol positions.</p>
        <formula xml:id="formula_0" coords="2,100.0,200.0,300.0,24.0">Attention(Q, K, V) = softmax(QK^T / sqrt(d_k))V</formula>
        <figure type="table" xml:id="tab_0" coords="2,72.0,400.0,450.0,80.0">
          <head>Table 1:</head>
          <figDesc>Maximum path lengths.</figDesc>
          <table>
            <row><cell>Layer</cell><cell>Complexity</cell></row>
            <row><cell>Self-Attention</cell><cell>O(n^2 d)</cell></row>
          </table>
        </figure>
      </div>
    </body>
    <back>
      <div>
        <listBibl>
          <biblStruct xml:id="b0" coords="3,72.0,500.0,450.0,24.0">
            <analytic>
              <title level="a" type="main">Neural Machine Translation by Jointly Learning to Align and Translate</title>
              <author><persName><forename type="first">Dzmitry</forename><surname>Bahdanau</surname></persName></author>
              <idno type="DOI">10.48550/arXiv.1409.0473</idno>
            </analytic>
            <monogr>
              <title level="m">ICLR</title>
              <imprint><date type="published" when="2015">2015</date></imprint>
            </monogr>
            <note type="raw_reference">D. Bahdanau, K. Cho, and Y. Bengio. Neural machine translation. ICLR 2015.</note>
          </biblStruct>
        </listBibl>
      </div>
    </back>
  </text>
</TEI>`

func TestGROBIDParserHTTPAndTEI(t *testing.T) {
	var gotCoords []string
	var gotRawCit string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/isalive":
			_, _ = w.Write([]byte("true"))
		case "/api/version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"0.9.1","revision":"0.9.1"}`))
		case "/api/processFulltextDocument":
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f, _, err := r.FormFile("input")
			if err != nil {
				http.Error(w, "missing input", http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(f)
			f.Close()
			if len(data) == 0 {
				http.Error(w, "empty input", http.StatusBadRequest)
				return
			}
			gotCoords = r.MultipartForm.Value["teiCoordinates"]
			gotRawCit = r.FormValue("includeRawCitations")
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(sampleGROBIDTEI))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parser := NewGROBIDParser(GROBIDConfig{BaseURL: srv.URL})
	if !parser.Available(context.Background()) {
		t.Fatalf("expected GROBID Available() = true")
	}
	ver, err := parser.Version(context.Background())
	if err != nil || ver != "0.9.1" {
		t.Fatalf("Version() = (%q, %v), want (0.9.1, nil)", ver, err)
	}

	pdfPath := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	out, err := parser.ParseDetailed(context.Background(), pdfPath)
	if err != nil {
		t.Fatalf("ParseDetailed: %v", err)
	}

	if gotRawCit != "1" || len(gotCoords) == 0 {
		t.Fatalf("expected teiCoordinates and includeRawCitations=1, got coords=%v rawCit=%q", gotCoords, gotRawCit)
	}
	if out.Metadata == nil || out.Metadata.Title != "Attention Is All You Need" {
		t.Fatalf("unexpected Metadata: %+v", out.Metadata)
	}
	if len(out.Metadata.Authors) != 2 || out.Metadata.Authors[0].Family != "Vaswani" {
		t.Fatalf("unexpected Authors: %+v", out.Metadata.Authors)
	}
	if out.Metadata.DOI != "10.5555/3295222.3295349" {
		t.Fatalf("unexpected DOI: %q", out.Metadata.DOI)
	}
	if out.Metadata.Year == nil || *out.Metadata.Year != 2017 {
		t.Fatalf("unexpected Year: %v", out.Metadata.Year)
	}
	if len(out.References) != 1 || out.References[0].DOI != "10.48550/arXiv.1409.0473" {
		t.Fatalf("unexpected References: %+v", out.References)
	}

	if !out.Stats.Capabilities.HasSections || !out.Stats.Capabilities.HasCoords || !out.Stats.Capabilities.HasTables || !out.Stats.Capabilities.HasEquations {
		t.Fatalf("unexpected Capabilities: %+v", out.Stats.Capabilities)
	}
	if out.Stats.Status != StatusOK {
		t.Fatalf("Status = %q, want ok", out.Stats.Status)
	}
	if err := out.Result.Doc.Validate(); err != nil {
		t.Fatalf("Doc.Validate(): %v", err)
	}

	// Verify 1-based GROBID page/coords converted to 0-based page and [x1,y1,x2,y2].
	var foundPara bool
	for _, b := range out.Result.Doc.Blocks {
		if b.Type == docjson.BlockParagraph && strings.Contains(b.Text, "Recurrent models") {
			foundPara = true
			if len(b.SectionPath) != 1 || b.SectionPath[0] != "1 Introduction" {
				t.Fatalf("paragraph SectionPath = %v, want [1 Introduction]", b.SectionPath)
			}
			if len(b.Spans) != 1 || b.Spans[0].Page != 0 || b.Spans[0].Rect == nil || *b.Spans[0].Rect != (model.Rect{72, 320, 292, 365}) {
				t.Fatalf("paragraph Spans = %+v, want page 0 rect [72 320 292 365]", b.Spans)
			}
		}
	}
	if !foundPara {
		t.Fatalf("expected paragraph block not found in %+v", out.Result.Doc.Blocks)
	}
	// Also test Parser.Parse returns valid *Result.
	res, err := parser.Parse(context.Background(), pdfPath)
	if err != nil {
		t.Fatalf("Parser.Parse: %v", err)
	}
	if res.RawExt != "tei.xml" || len(res.Raw) == 0 {
		t.Fatalf("unexpected Raw/RawExt: %q (%d bytes)", res.RawExt, len(res.Raw))
	}
	if _, err := WriteArtifacts(t.TempDir(), res); err != nil {
		t.Fatalf("WriteArtifacts(grobid): %v", err)
	}
}

func TestGROBIDReplayRealArxivFixtures(t *testing.T) {
	fixtures := []struct {
		file       string
		wantTitle  string
		wantMinRef int
		wantPages  int
		wantW      float64
		wantH      float64
		wantTables bool
		wantEqs    bool
	}{
		{
			file:       "distilbert.grobid.tei.xml",
			wantTitle:  "DistilBERT, a distilled version of BERT: smaller, faster, cheaper and lighter",
			wantMinRef: 20,
			wantPages:  5,
			wantW:      612,
			wantH:      792,
			wantTables: true,
			wantEqs:    true,
		},
		{
			file:       "xgboost.grobid.tei.xml",
			wantTitle:  "XGBoost: A Scalable Tree Boosting System",
			wantMinRef: 24,
			wantPages:  13,
			wantW:      612,
			wantH:      792,
			wantTables: true,
			wantEqs:    true,
		},
		{
			file:       "bert.grobid.tei.xml",
			wantTitle:  "BERT: Pre-training of Deep Bidirectional Transformers for Language Understanding",
			wantMinRef: 30,
			wantPages:  16,
			wantW:      595.276,
			wantH:      841.89,
			wantTables: true,
			wantEqs:    false,
		},
	}

	dummyPDF := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")

	for _, tc := range fixtures {
		t.Run(tc.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", "external", tc.file))
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/isalive":
					_, _ = w.Write([]byte("true"))
				case "/api/version":
					_, _ = w.Write([]byte(`{"version":"0.9.1","revision":"0.9.1"}`))
				case "/api/processFulltextDocument":
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write(raw)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			parser := NewGROBIDParser(GROBIDConfig{BaseURL: srv.URL})
			out, err := parser.ParseDetailed(context.Background(), dummyPDF)
			if err != nil {
				t.Fatalf("ParseDetailed: %v", err)
			}
			// Also test ParseGROBIDTEI without PDF boxes to verify <facsimile><surface> fallback.
			noBoxOut, err := ParseGROBIDTEI(raw, "sha", "0.9.1", "cfg", nil)
			if err != nil {
				t.Fatalf("ParseGROBIDTEI: %v", err)
			}

			if out.Metadata == nil || out.Metadata.Title != tc.wantTitle {
				t.Fatalf("Title = %q, want %q", out.Metadata.Title, tc.wantTitle)
			}
			if len(out.References) < tc.wantMinRef {
				t.Fatalf("len(References) = %d, want >= %d", len(out.References), tc.wantMinRef)
			}
			if len(noBoxOut.Result.Doc.Pages) != tc.wantPages {
				t.Fatalf("len(Pages) = %d, want %d", len(noBoxOut.Result.Doc.Pages), tc.wantPages)
			}
			if noBoxOut.Result.Doc.Pages[0].Width != tc.wantW || noBoxOut.Result.Doc.Pages[0].Height != tc.wantH {
				t.Fatalf("page 0 size = (%v, %v), want (%v, %v)", noBoxOut.Result.Doc.Pages[0].Width, noBoxOut.Result.Doc.Pages[0].Height, tc.wantW, tc.wantH)
			}
			if err := noBoxOut.Result.Doc.Validate(); err != nil {
				t.Fatalf("Doc.Validate(): %v", err)
			}
			if out.Stats.Status != StatusOK || !out.Stats.Capabilities.HasSections || !out.Stats.Capabilities.HasCoords {
				t.Fatalf("unexpected capabilities: %+v", out.Stats)
			}
			if out.Stats.Capabilities.HasTables != tc.wantTables {
				t.Fatalf("HasTables = %v, want %v", out.Stats.Capabilities.HasTables, tc.wantTables)
			}
			if tc.wantEqs && !out.Stats.Capabilities.HasEquations {
				t.Fatalf("expected HasEquations=true")
			}

			// Verify synthetic foot_N placeholder was stripped from DistilBERT prose.
			if tc.file == "distilbert.grobid.tei.xml" {
				for _, b := range noBoxOut.Result.Doc.Blocks {
					if strings.Contains(b.Text, "foot_0") {
						t.Fatalf("unexpected foot_0 artifact in block text: %q", b.Text)
					}
				}
				// Verify hierarchical section path: 4 Experiments -> 4.1 Downstream task benchmark.
				var foundSub bool
				for _, b := range noBoxOut.Result.Doc.Blocks {
					if b.Type == docjson.BlockHeading && strings.Contains(b.Text, "Downstream task benchmark") {
						foundSub = true
						if len(b.SectionPath) != 2 || b.SectionPath[0] != "4 Experiments" {
							t.Fatalf("subsection SectionPath = %v, want [4 Experiments, 4.1 ...]", b.SectionPath)
						}
						if b.Spans[0].Rect == nil || !approxRect(*b.Spans[0].Rect, model.Rect{108, 596.38, 255.77, 605.34}, 0.05) {
							t.Fatalf("heading rect = %v, want [108 596.38 255.77 605.34]", b.Spans[0].Rect)
						}
					}
				}
				if !foundSub {
					t.Fatalf("expected 4.1 subsection heading not found")
				}
			}

			// Verify XGBoost known coordinate on heading "1. INTRODUCTION" and keywords.
			if tc.file == "xgboost.grobid.tei.xml" {
				if len(out.Metadata.Keywords) == 0 || out.Metadata.Keywords[0] != "Large-scale Machine Learning" {
					t.Fatalf("unexpected Keywords: %v", out.Metadata.Keywords)
				}
				var foundIntro bool
				for _, b := range noBoxOut.Result.Doc.Blocks {
					if b.Type == docjson.BlockHeading && b.Text == "1. INTRODUCTION" {
						foundIntro = true
						if b.Spans[0].Rect == nil || !approxRect(*b.Spans[0].Rect, model.Rect{53.80, 390.29, 170.00, 401.04}, 0.05) {
							t.Fatalf("1. INTRODUCTION rect = %v, want [53.80 390.29 170.00 401.04]", b.Spans[0].Rect)
						}
					}
				}
				if !foundIntro {
					t.Fatalf("expected heading 1. INTRODUCTION not found")
				}
			}
		})
	}
}

func TestGROBIDEmptyAndErrorResponses(t *testing.T) {
	emptyTEI := `<?xml version="1.0" encoding="UTF-8"?><TEI xmlns="http://www.tei-c.org/ns/1.0"><teiHeader/><text><body/></text></TEI>`
	out, err := ParseGROBIDTEI([]byte(emptyTEI), "abc", "0.9.1", "cfg", nil)
	if err != nil {
		t.Fatalf("ParseGROBIDTEI empty: %v", err)
	}
	if out.Stats.Status != StatusEmpty {
		t.Fatalf("Status = %q, want empty", out.Stats.Status)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "service overloaded", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	parser := NewGROBIDParser(GROBIDConfig{BaseURL: srv.URL})
	if parser.Available(context.Background()) {
		t.Fatalf("expected Available() = false on 503")
	}
	pdfPath := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	if _, err := parser.Parse(context.Background(), pdfPath); err == nil {
		t.Fatalf("expected error on 503 processFulltextDocument")
	}
}

func approxRect(got, want model.Rect, tol float64) bool {
	for i := 0; i < 4; i++ {
		if math.Abs(got[i]-want[i]) > tol {
			return false
		}
	}
	return true
}

func TestParseGROBIDHeaderTEIReadsDOIAndArXiv(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "external", "header-doi-arxiv.grobid.tei.xml"))
	if err != nil {
		t.Fatal(err)
	}
	h, err := ParseGROBIDHeaderTEI(raw)
	if err != nil {
		t.Fatal(err)
	}
	if h.Title != "Attention Is All You Need" || h.DOI != "10.48550/arXiv.1706.03762" || h.ArXivID != "arXiv:1706.03762v7" || len(h.Authors) != 2 {
		t.Fatalf("header = %+v", h)
	}
	if _, err := ParseGROBIDHeaderTEI([]byte("<html/>")); err == nil {
		t.Fatal("non-TEI root accepted")
	}
}

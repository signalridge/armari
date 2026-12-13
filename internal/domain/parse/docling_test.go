package parse

import (
	"context"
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
	_ Parser         = (*DoclingParser)(nil)
	_ DetailedParser = (*DoclingParser)(nil)
)

const sampleDoclingResponse = `{
  "status": "success",
  "document": {
    "filename": "sample_paper.pdf",
    "json_content": {
      "schema_name": "DoclingDocument",
      "version": "1.2.0",
      "pages": {
        "1": { "page_no": 1, "size": { "width": 612, "height": 792 } }
      },
      "body": {
        "self_ref": "#/body",
        "children": [
          { "$ref": "#/texts/0" },
          { "$ref": "#/texts/1" },
          { "$ref": "#/texts/2" },
          { "$ref": "#/texts/3" },
          { "$ref": "#/tables/0" },
          { "$ref": "#/pictures/0" }
        ]
      },
      "texts": [
        {
          "self_ref": "#/texts/0",
          "label": "title",
          "text": "Sample Paper Title",
          "prov": [{ "page_no": 1, "bbox": { "l": 72, "t": 720, "r": 540, "b": 680, "coord_origin": "BOTTOMLEFT" } }]
        },
        {
          "self_ref": "#/texts/1",
          "label": "section_header",
          "text": "1 Introduction",
          "level": 1,
          "prov": [{ "page_no": 1, "bbox": { "l": 72, "t": 640, "r": 200, "b": 620, "coord_origin": "BOTTOMLEFT" } }]
        },
        {
          "self_ref": "#/texts/2",
          "label": "text",
          "text": "We present a unified document parser.",
          "prov": [{ "page_no": 1, "bbox": { "l": 72, "t": 600, "r": 540, "b": 560, "coord_origin": "BOTTOMLEFT" } }]
        },
        {
          "self_ref": "#/texts/3",
          "label": "formula",
          "text": "E = mc^2",
          "prov": [{ "page_no": 1, "bbox": { "l": 200, "t": 500, "r": 350, "b": 480, "coord_origin": "BOTTOMLEFT" } }]
        },
        {
          "self_ref": "#/texts/4",
          "label": "caption",
          "text": "Table 1: Accuracy comparison.",
          "prov": [{ "page_no": 1, "bbox": { "l": 72, "t": 440, "r": 400, "b": 420, "coord_origin": "BOTTOMLEFT" } }]
        },
        {
          "self_ref": "#/texts/5",
          "label": "caption",
          "text": "Figure 1: System overview.",
          "prov": [{ "page_no": 1, "bbox": { "l": 72, "t": 220, "r": 400, "b": 200, "coord_origin": "BOTTOMLEFT" } }]
        }
      ],
      "tables": [
        {
          "self_ref": "#/tables/0",
          "label": "table",
          "prov": [{ "page_no": 1, "bbox": { "l": 72, "t": 400, "r": 500, "b": 300, "coord_origin": "BOTTOMLEFT" } }],
          "captions": [{ "$ref": "#/texts/4" }],
          "data": {
            "num_rows": 2,
            "num_cols": 2,
            "grid": [
              [{ "text": "Model" }, { "text": "F1" }],
              [{ "text": "Armari" }, { "text": "98.5" }]
            ]
          }
        }
      ],
      "pictures": [
        {
          "self_ref": "#/pictures/0",
          "label": "picture",
          "prov": [{ "page_no": 1, "bbox": { "l": 72, "t": 190, "r": 500, "b": 100, "coord_origin": "BOTTOMLEFT" } }],
          "captions": [{ "$ref": "#/texts/5" }]
        }
      ]
    }
  }
}`

func TestDoclingParserHTTPAndCoordinates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/version":
			_, _ = w.Write([]byte(`{"docling-serve":"1.41.0","docling":"2.155.0"}`))
		case "/v1/convert/file":
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f, _, err := r.FormFile("files")
			if err != nil {
				http.Error(w, "missing files", http.StatusBadRequest)
				return
			}
			f.Close()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(sampleDoclingResponse))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parser := NewDoclingParser(DoclingConfig{BaseURL: srv.URL})
	if !parser.Available(context.Background()) {
		t.Fatalf("expected Docling Available() = true")
	}

	pdfPath := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	out, err := parser.ParseDetailed(context.Background(), pdfPath)
	if err != nil {
		t.Fatalf("ParseDetailed: %v", err)
	}

	if out.Result.Doc.ParserVersion != "1.41.0" {
		t.Fatalf("ParserVersion = %q, want 1.41.0", out.Result.Doc.ParserVersion)
	}
	if !out.Stats.Capabilities.HasSections || !out.Stats.Capabilities.HasCoords || !out.Stats.Capabilities.HasTables || !out.Stats.Capabilities.HasEquations {
		t.Fatalf("unexpected Capabilities: %+v", out.Stats.Capabilities)
	}
	if err := out.Result.Doc.Validate(); err != nil {
		t.Fatalf("Doc.Validate(): %v", err)
	}

	// Verify BOTTOMLEFT -> TOPLEFT conversion on 792pt tall page:
	// texts[2] bbox l=72, t=600, r=540, b=560 -> y1 = 792-600 = 192, y2 = 792-560 = 232.
	var foundPara, foundTable bool
	for _, b := range out.Result.Doc.Blocks {
		if b.Type == docjson.BlockParagraph && b.Text == "We present a unified document parser." {
			foundPara = true
			if len(b.SectionPath) != 1 || b.SectionPath[0] != "1 Introduction" {
				t.Fatalf("paragraph SectionPath = %v", b.SectionPath)
			}
			if len(b.Spans) != 1 || b.Spans[0].Rect == nil || *b.Spans[0].Rect != (model.Rect{72, 192, 540, 232}) {
				t.Fatalf("paragraph Spans = %+v, want rect [72 192 540 232]", b.Spans)
			}
		}
		if b.Type == docjson.BlockTable {
			foundTable = true
			if b.Markdown == "" || b.Markdown[0] != '|' {
				t.Fatalf("expected Markdown table, got %q", b.Markdown)
			}
		}
	}
	if !foundPara || !foundTable {
		t.Fatalf("missing expected blocks (para=%v, table=%v)", foundPara, foundTable)
	}
	res, err := parser.Parse(context.Background(), pdfPath)
	if err != nil {
		t.Fatalf("Parser.Parse: %v", err)
	}
	if res.RawExt != "json" || len(res.Raw) == 0 {
		t.Fatalf("unexpected Raw/RawExt: %q (%d bytes)", res.RawExt, len(res.Raw))
	}
	if _, err := WriteArtifacts(t.TempDir(), res); err != nil {
		t.Fatalf("WriteArtifacts(docling): %v", err)
	}
}

func TestDoclingReplayRealArxivFixtures(t *testing.T) {
	fixtures := []struct {
		file      string
		wantPages int
		wantEqs   bool
	}{
		{"distilbert.docling.json", 5, false},
		{"xgboost.docling.json", 13, true},
		{"bert.docling.json", 16, false},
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
				case "/health":
					_, _ = w.Write([]byte(`{"status":"ok"}`))
				case "/version":
					_, _ = w.Write([]byte(`{"docling-serve":"1.41.0","docling":"2.155.0"}`))
				case "/v1/convert/file":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(raw)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			parser := NewDoclingParser(DoclingConfig{BaseURL: srv.URL})
			out, err := parser.ParseDetailed(context.Background(), dummyPDF)
			if err != nil {
				t.Fatalf("ParseDetailed: %v", err)
			}

			noBoxOut, err := ParseDoclingJSON(raw, "sha", "1.41.0", "cfg", nil)
			if err != nil {
				t.Fatalf("ParseDoclingJSON: %v", err)
			}

			if len(noBoxOut.Result.Doc.Pages) != tc.wantPages {
				t.Fatalf("len(Pages) = %d, want %d", len(noBoxOut.Result.Doc.Pages), tc.wantPages)
			}
			if err := noBoxOut.Result.Doc.Validate(); err != nil {
				t.Fatalf("Doc.Validate(): %v", err)
			}
			if out.Stats.Status != StatusOK || !out.Stats.Capabilities.HasSections || !out.Stats.Capabilities.HasCoords || !out.Stats.Capabilities.HasTables {
				t.Fatalf("unexpected Capabilities: %+v", out.Stats)
			}
			if out.Stats.Capabilities.HasEquations != tc.wantEqs {
				t.Fatalf("HasEquations = %v, want %v", out.Stats.Capabilities.HasEquations, tc.wantEqs)
			}

			// Verify page_header furniture is excluded and known coords match §5.6.
			if tc.file == "distilbert.docling.json" {
				var foundIntro, foundAuthors, foundRef bool
				for _, b := range noBoxOut.Result.Doc.Blocks {
					if strings.Contains(b.Text, "arXiv:1910.01108v4") {
						t.Fatalf("unexpected furniture page_header in blocks: %q", b.Text)
					}
					if b.Type == docjson.BlockHeading && b.Text == "1 Introduction" {
						foundIntro = true
						if b.Spans[0].Rect == nil || !approxRect(*b.Spans[0].Rect, model.Rect{108.00, 451.51, 190.81, 462.25}, 0.05) {
							t.Fatalf("1 Introduction rect = %v, want [108.00 451.51 190.81 462.25]", b.Spans[0].Rect)
						}
					}
					if b.Type == docjson.BlockParagraph && strings.HasPrefix(b.Text, "Victor SANH") {
						foundAuthors = true
						if b.Spans[0].Rect == nil || !approxRect(*b.Spans[0].Rect, model.Rect{154.30, 181.86, 457.70, 190.82}, 0.05) {
							t.Fatalf("authors rect = %v, want [154.30 181.86 457.70 190.82]", b.Spans[0].Rect)
						}
					}
					if b.Type == docjson.BlockReference {
						foundRef = true
					}
				}
				if !foundIntro || !foundAuthors || !foundRef {
					t.Fatalf("missing expected elements (intro=%v, authors=%v, ref=%v)", foundIntro, foundAuthors, foundRef)
				}
			}

			if tc.file == "xgboost.docling.json" {
				// Formula texts in Docling have empty text and populated orig; verify equation block & coords.
				var foundEq bool
				for _, b := range noBoxOut.Result.Doc.Blocks {
					if b.Type == docjson.BlockEquation && strings.Contains(b.Text, "φ(xi)") {
						foundEq = true
						if len(b.Spans) == 0 || b.Spans[0].Page != 1 {
							t.Fatalf("equation spans = %+v, want page 1", b.Spans)
						}
						if b.Spans[0].Rect == nil || !approxRect(*b.Spans[0].Rect, model.Rect{106.29, 591.35, 292.90, 618.36}, 0.05) {
							t.Fatalf("equation rect = %v, want [106.29 591.35 292.90 618.36]", b.Spans[0].Rect)
						}
					}
				}
				if !foundEq {
					t.Fatalf("expected XGBoost equation block not found")
				}
			}
		})
	}
}

func TestDoclingEmptyAndErrorResponses(t *testing.T) {
	emptyJSON := `{"status":"success","document":{"json_content":{"schema_name":"DoclingDocument","version":"1.2.0","pages":{"1":{"page_no":1,"size":{"width":612,"height":792}}},"texts":[]}}}`
	out, err := ParseDoclingJSON([]byte(emptyJSON), "sha", "1.41.0", "cfg", nil)
	if err != nil {
		t.Fatalf("ParseDoclingJSON empty: %v", err)
	}
	if out.Stats.Status != StatusEmpty {
		t.Fatalf("Status = %q, want empty", out.Stats.Status)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}))
	defer srv.Close()

	parser := NewDoclingParser(DoclingConfig{BaseURL: srv.URL})
	if parser.Available(context.Background()) {
		t.Fatalf("expected Available() = false on 500")
	}
	pdfPath := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	if _, err := parser.Parse(context.Background(), pdfPath); err == nil {
		t.Fatalf("expected error on 500 convert")
	}
}

package parse

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/model"
)

var (
	_ Parser         = (*MinerUParser)(nil)
	_ DetailedParser = (*MinerUParser)(nil)
)

const sampleMinerUAPIResponse = `{
  "version": "2.1.0",
  "results": {
    "sample_paper": {
      "middle_json": {
        "_version_name": "2.1.0",
        "pdf_info": [
          {
            "page_idx": 0,
            "page_size": [612, 792],
            "para_blocks": [
              {
                "type": "title",
                "level": 1,
                "bbox": [72, 60, 540, 96],
                "lines": [
                  { "spans": [{ "type": "text", "content": "MinerU Parsed Paper" }] }
                ]
              },
              {
                "type": "title",
                "level": 1,
                "bbox": [72, 120, 220, 140],
                "lines": [
                  { "spans": [{ "type": "text", "content": "1 Method" }] }
                ]
              },
              {
                "type": "text",
                "bbox": [72, 150, 540, 210],
                "lines": [
                  { "spans": [{ "type": "text", "content": "Our method runs locally on CPU or Apple Silicon." }] }
                ]
              },
              {
                "type": "interline_equation",
                "bbox": [180, 230, 420, 260],
                "lines": [
                  { "spans": [{ "type": "interline_equation", "content": "$$y = Wx + b$$" }] }
                ]
              },
              {
                "type": "table",
                "bbox": [72, 300, 520, 420],
                "blocks": [
                  {
                    "type": "table_caption",
                    "bbox": [72, 280, 320, 296],
                    "lines": [{ "spans": [{ "type": "text", "content": "Table 1: Latency." }] }]
                  },
                  {
                    "type": "table_body",
                    "bbox": [72, 300, 520, 420],
                    "html": "<table><tr><th>Backend</th><th>ms</th></tr><tr><td>Pipeline</td><td>420</td></tr></table>"
                  }
                ]
              }
            ]
          }
        ]
      }
    }
  }
}`

func TestMinerUParserHTTPAndContentList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/version":
			_, _ = w.Write([]byte(`{"version":"2.1.0"}`))
		case "/file_parse":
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
			_, _ = w.Write([]byte(sampleMinerUAPIResponse))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parser := NewMinerUParser(MinerUConfig{BaseURL: srv.URL, Backend: "pipeline"})
	if !parser.Available(context.Background()) {
		t.Fatalf("expected MinerU Available() = true")
	}

	pdfPath := filepath.Join("..", "..", "..", "testdata", "pdf", "sample_paper.pdf")
	out, err := parser.ParseDetailed(context.Background(), pdfPath)
	if err != nil {
		t.Fatalf("ParseDetailed: %v", err)
	}
	if !out.Stats.Capabilities.HasSections || !out.Stats.Capabilities.HasCoords || !out.Stats.Capabilities.HasTables || !out.Stats.Capabilities.HasEquations {
		t.Fatalf("unexpected Capabilities: %+v", out.Stats.Capabilities)
	}
	if err := out.Result.Doc.Validate(); err != nil {
		t.Fatalf("Doc.Validate(): %v", err)
	}
	res, err := parser.Parse(context.Background(), pdfPath)
	if err != nil {
		t.Fatalf("Parser.Parse: %v", err)
	}
	if res.RawExt != "json" || len(res.Raw) == 0 {
		t.Fatalf("unexpected Raw/RawExt: %q (%d bytes)", res.RawExt, len(res.Raw))
	}

	// Verify content_list.json 0..1000 normalized coordinate scaling against 600x800 page.
	clJSON := `[
		{"type": "text", "text": "1 Background", "text_level": 1, "page_idx": 0, "bbox": [100, 100, 500, 150]},
		{"type": "text", "text": "Normalized coordinates scale to PDF points.", "page_idx": 0, "bbox": [100, 200, 900, 300]}
	]`
	boxes := []PageBox{
		PageBox{
			Index:    0,
			MediaBox: PDFRect{X1: 0, Y1: 0, X2: 600, Y2: 800},
		}.Normalize(),
	}
	clOut, err := ParseMinerUJSON([]byte(clJSON), "deadbeef", "2.1.0", "cfg", boxes)
	if err != nil {
		t.Fatalf("ParseMinerUJSON content_list: %v", err)
	}
	if len(clOut.Result.Doc.Blocks) != 2 {
		t.Fatalf("len(Blocks) = %d, want 2", len(clOut.Result.Doc.Blocks))
	}
	if err := clOut.Result.Doc.Validate(); err != nil {
		t.Fatalf("content_list Doc.Validate(): %v", err)
	}
	if clOut.Result.Doc.Blocks[1].Type != docjson.BlockParagraph {
		t.Fatalf("block 1 type = %q, want paragraph", clOut.Result.Doc.Blocks[1].Type)
	}
	wantRect := model.Rect{60, 160, 540, 240}
	if clOut.Result.Doc.Blocks[1].Spans[0].Rect == nil || *clOut.Result.Doc.Blocks[1].Spans[0].Rect != wantRect {
		t.Fatalf("scaled rect = %v, want %v", clOut.Result.Doc.Blocks[1].Spans[0].Rect, wantRect)
	}

	// Empty MinerU output must yield StatusEmpty.
	emptyOut, err := ParseMinerUJSON([]byte(`{"pdf_info":[{"page_idx":0,"page_size":[612,792],"para_blocks":[]}]}`), "deadbeef", "2.1.0", "cfg", nil)
	if err != nil {
		t.Fatalf("ParseMinerUJSON empty: %v", err)
	}
	if emptyOut.Stats.Status != StatusEmpty {
		t.Fatalf("Status = %q, want empty", emptyOut.Stats.Status)
	}
}

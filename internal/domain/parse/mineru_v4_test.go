package parse

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/signalridge/armari/internal/domain/docjson"
)

// v4-middle.json is a hand-written, redacted docvortex.middle document (the
// MinerU 4.x middle_json.json). Its shape comes from the docvortex 0.8 schema
// (docvortex/schema.py) and MinerU's docs/en/reference/output_files.md:
// normalized [0,1] bboxes, InlineSpan content, visual parents with
// body/caption/footnote children, page size in extensions.docvortex_layout.
func loadV4Fixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "mineru", "v4-middle.json"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func letterBoxes() []PageBox {
	return []PageBox{
		PageBox{Index: 0, MediaBox: PDFRect{X1: 0, Y1: 0, X2: 612, Y2: 792}}.Normalize(),
		PageBox{Index: 1, MediaBox: PDFRect{X1: 0, Y1: 0, X2: 612, Y2: 792}}.Normalize(),
	}
}

type blockSummary struct {
	Type  string
	Level int
	Text  string
}

func summarize(doc *docjson.Document) []blockSummary {
	out := make([]blockSummary, 0, len(doc.Blocks))
	for _, b := range doc.Blocks {
		out = append(out, blockSummary{b.Type, b.Level, b.Text})
	}
	return out
}

func TestParseMinerUJSONDocvortexMiddleKeepsStructureAndOrder(t *testing.T) {
	out, err := ParseMinerUJSON(loadV4Fixture(t), "deadbeef", "1", "cfg", letterBoxes())
	if err != nil {
		t.Fatalf("ParseMinerUJSON: %v", err)
	}
	doc := out.Result.Doc
	if err := doc.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// The producer version in the document wins over whatever the gateway reports.
	if doc.ParserVersion != "4.4.2" {
		t.Fatalf("ParserVersion = %q, want 4.4.2", doc.ParserVersion)
	}
	want := []blockSummary{
		{docjson.BlockTitle, 0, "Cloud and Local Parsing"},
		{docjson.BlockParagraph, 0, "We study how layout models handle x<y and read the docs with mineru-kit."},
		{docjson.BlockHeading, 1, "1 Method"},
		{docjson.BlockParagraph, 0, "The method runs on a text layer first."},
		{docjson.BlockHeading, 2, "1.1 Training"},
		{docjson.BlockEquation, 0, `E = mc^2 \tag{1}`},
		{docjson.BlockList, 0, "- first item\n  - nested item\n- second item"},
		{docjson.BlockFigure, 0, ""},
		{docjson.BlockCaption, 0, "Figure 1: The pipeline."},
		{docjson.BlockFootnote, 0, "Source: authors."},
		{docjson.BlockCaption, 0, "Table 1: Latency."},
		{docjson.BlockTable, 0, "Backend\tms\nStandard\t420"},
		{docjson.BlockFootnote, 0, "ms per page."},
		{docjson.BlockFigure, 0, "x\ty\n1\t2"},
		{docjson.BlockCaption, 0, "Figure 2: Throughput."},
		{docjson.BlockParagraph, 0, "def total(xs):\n    return sum(xs)"},
		{docjson.BlockCaption, 0, "Listing 1: A sum."},
		{docjson.BlockParagraph, 0, "while queue not empty do\n    merge(a, b)\nend while"},
		{docjson.BlockCaption, 0, "Algorithm 1: Greedy merge."},
		{docjson.BlockParagraph, 0, "Later text continues the earlier paragraph."},
		{docjson.BlockHeading, 1, "References"},
		{docjson.BlockParagraph, 0, "[1] A. Author. A paper. 2024."},
		{docjson.BlockFootnote, 0, "Work done during an internship."},
	}
	got := summarize(doc)
	if len(got) != len(want) {
		t.Fatalf("got %d blocks, want %d:\n%+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("block %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	// Page furniture is dropped, like discarded_blocks in the old schema.
	for _, b := range doc.Blocks {
		for _, bad := range []string{"Running header", "Running footer", "margin stamp"} {
			if strings.Contains(b.Text, bad) {
				t.Errorf("page furniture leaked: %+v", b)
			}
		}
	}
	// Section paths follow the heading levels (paragraph_title level 2 is the top section).
	if sp := doc.Blocks[4].SectionPath; len(sp) != 2 || sp[0] != "1 Method" || sp[1] != "1.1 Training" {
		t.Errorf("section path = %v", sp)
	}
	if sp := doc.Blocks[20].SectionPath; len(sp) != 1 || sp[0] != "References" {
		t.Errorf("section path after References = %v", sp)
	}
	// Tables keep their markdown; code keeps a fence.
	if md := doc.Blocks[11].Markdown; !strings.Contains(md, "| Backend | ms |") {
		t.Errorf("table markdown = %q", md)
	}
	if md := doc.Blocks[15].Markdown; !strings.HasPrefix(md, "```\ndef total") {
		t.Errorf("code markdown = %q", md)
	}
}

func TestParseMinerUJSONDocvortexScalesNormalizedBBoxToPDFPoints(t *testing.T) {
	check := func(t *testing.T, boxes []PageBox) {
		t.Helper()
		out, err := ParseMinerUJSON(loadV4Fixture(t), "deadbeef", "", "cfg", boxes)
		if err != nil {
			t.Fatal(err)
		}
		doc := out.Result.Doc
		// bbox [0.1, 0.14, 0.9, 0.20] on a 612x792 page.
		sp := doc.Blocks[1].Spans
		if len(sp) != 1 || sp[0].Page != 0 || sp[0].Rect == nil {
			t.Fatalf("spans = %+v", sp)
		}
		want := [4]float64{61.2, 110.88, 550.8, 158.4}
		for i, v := range *sp[0].Rect {
			if math.Abs(v-want[i]) > 0.01 {
				t.Fatalf("rect = %v, want %v", *sp[0].Rect, want)
			}
		}
		// The table is on the second page.
		for _, b := range doc.Blocks {
			if b.Type == docjson.BlockTable {
				if len(b.Spans) != 1 || b.Spans[0].Page != 1 || b.Spans[0].Rect == nil {
					t.Fatalf("table spans = %+v", b.Spans)
				}
			}
		}
		if len(doc.Pages) != 2 || doc.Pages[0].Width != 612 || doc.Pages[1].Height != 792 {
			t.Fatalf("pages = %+v", doc.Pages)
		}
	}
	t.Run("page size from the PDF", func(t *testing.T) { check(t, letterBoxes()) })
	t.Run("page size from docvortex_layout when the PDF is unavailable", func(t *testing.T) { check(t, nil) })
}

func TestParseMinerUJSONDocvortexWithoutAnyPageSizeHasNoCoordinates(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(loadV4Fixture(t), &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc["extensions"].(map[string]any), "docvortex_layout")
	raw, _ := json.Marshal(doc)
	out, err := ParseMinerUJSON(raw, "deadbeef", "", "cfg", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Result.Doc.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, b := range out.Result.Doc.Blocks {
		for _, sp := range b.Spans {
			// A normalized 0..1 box must never be stored as if it were PDF points.
			if sp.Rect != nil {
				t.Fatalf("block %+v carries a rect without a page size", b)
			}
		}
	}
	if len(out.Result.Doc.Blocks) == 0 {
		t.Fatal("text must survive without coordinates")
	}
}

func TestParseMinerUJSONDocvortexRefusesOtherSchemas(t *testing.T) {
	for name, body := range map[string]string{
		"model json":      `{"schema":"docvortex.model","schema_version":"2.0","metadata":{"file_suffix":"pdf","producer":{"name":"mineru","version":"4.4.2"}},"pages":[[]],"page_index_map":[]}`,
		"future version":  `{"schema":"docvortex.middle","schema_version":"3.0","metadata":{"file_suffix":"pdf","producer":{"name":"mineru","version":"5.0.0"}},"pages":[],"is_full_document":true}`,
		"unknown family":  `{"schema":"other.middle","schema_version":"2.0","pages":[]}`,
		"bad block shape": `{"schema":"docvortex.middle","schema_version":"2.0","metadata":{"file_suffix":"pdf","producer":{"name":"mineru","version":"4.4.2"}},"pages":[{"page_idx":0,"blocks":[{"type":"text","content":42}]}],"is_full_document":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseMinerUJSON([]byte(body), "deadbeef", "", "cfg", nil); err == nil {
				t.Fatal("want an error, not an empty or wrong document")
			}
		})
	}
}

func TestParseMinerUJSONDocvortexInsideLegacyEnvelope(t *testing.T) {
	env := fmt.Sprintf(`{"version":"4.4.2","results":{"p":{"middle_json":%s}}}`, loadV4Fixture(t))
	out, err := ParseMinerUJSON([]byte(env), "deadbeef", "", "cfg", letterBoxes())
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Result.Doc.Blocks) < 10 {
		t.Fatalf("blocks = %d", len(out.Result.Doc.Blocks))
	}
}

func TestParseMinerUJSONLegacyStillWorksAfterSchemaDetection(t *testing.T) {
	out, err := ParseMinerUJSON([]byte(sampleMinerUAPIResponse), "deadbeef", "", "cfg", nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.Doc.ParserVersion != "2.1.0" || len(out.Result.Doc.Blocks) == 0 {
		t.Fatalf("legacy doc = %+v", out.Result.Doc)
	}
}

// ---- local 4.x server (mineru-kit file-parse-server) ----

const v4OpenAPI = `{"openapi":"3.1.0","info":{"title":"MinerU File Parse","version":"1"},"paths":{"/v1/file_parse":{"post":{}},"/v1/file_parse/{request_id}":{"get":{}},"/v1/file_parse/{request_id}/result":{"get":{}}}}`

func v4Zip(t *testing.T, extra map[string][]byte) []byte {
	t.Helper()
	files := map[string][]byte{
		"markdown.md":               []byte("# Cloud and Local Parsing\n"),
		"middle_json.json":          loadV4Fixture(t),
		"structured_content.json":   []byte(`{"pages":[]}`),
		"images/page_0_image_8.jpg": []byte("jpg"),
	}
	for k, v := range extra {
		files[k] = v
	}
	return buildZip(t, files)
}

type fakeV4 struct {
	srv *httptest.Server

	mu       sync.Mutex
	fields   map[string]string
	fileName string
	oldPosts int
	statuses []string // GET status answers, consumed in order; the last repeats
	posts    int
	results  int
	failMsg  string
	zip      []byte
	first202 bool
}

func newFakeV4(t *testing.T, openapi string) *fakeV4 {
	t.Helper()
	f := &fakeV4{zip: v4Zip(t, nil)}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/openapi.json":
			_, _ = io.WriteString(w, openapi)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/file_parse":
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f.mu.Lock()
			f.posts++
			f.fields = map[string]string{}
			for k, v := range r.MultipartForm.Value {
				f.fields[k] = strings.Join(v, ",")
			}
			if fh := r.MultipartForm.File["file"]; len(fh) == 1 {
				f.fileName = fh[0].Filename
			} else {
				f.fileName = ""
			}
			first := f.first202
			rid := f.fields["request_id"]
			f.mu.Unlock()
			if first {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				_, _ = fmt.Fprintf(w, `{"request_id":%q,"task_id":"job_1","status":"running","status_url":"http://wrong.example/v1/file_parse/%s","result_url":null,"output_formats":["default"],"error":null}`, rid, rid)
				return
			}
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(f.zip)
		case r.Method == http.MethodPost && r.URL.Path == "/file_parse":
			f.mu.Lock()
			f.oldPosts++
			f.mu.Unlock()
			http.NotFound(w, r)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/file_parse/") && strings.HasSuffix(r.URL.Path, "/result"):
			f.mu.Lock()
			f.results++
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(f.zip)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/file_parse/"):
			f.mu.Lock()
			st := "completed"
			if len(f.statuses) > 0 {
				st = f.statuses[0]
				if len(f.statuses) > 1 {
					f.statuses = f.statuses[1:]
				}
			}
			msg := f.failMsg
			f.mu.Unlock()
			errJSON := "null"
			if msg != "" {
				errJSON = fmt.Sprintf(`{"code":"parse_failed","message":%q,"upstream_status":null}`, msg)
			}
			_, _ = fmt.Fprintf(w, `{"request_id":"x","task_id":"job_1","status":%q,"status_url":"u","result_url":null,"output_formats":["default"],"error":%s}`, st, errJSON)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func TestMinerU4SyncServerReturnsZipThatParses(t *testing.T) {
	f := newFakeV4(t, v4OpenAPI)
	p := NewMinerUParser(MinerUConfig{BaseURL: f.srv.URL, Backend: "standard"})
	out, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if err != nil {
		t.Fatalf("ParseDetailed: %v", err)
	}
	if err := out.Result.Doc.Validate(); err != nil {
		t.Fatal(err)
	}
	if out.Result.Doc.ParserVersion != "4.4.2" {
		t.Fatalf("ParserVersion = %q", out.Result.Doc.ParserVersion)
	}
	if !bytes.Contains(out.Result.Raw, []byte("docvortex.middle")) || out.Result.RawExt != "json" {
		t.Fatalf("raw is not the middle json (%q)", out.Result.RawExt)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.oldPosts != 0 || f.posts != 1 {
		t.Fatalf("old-API posts %d, 4.x posts %d", f.oldPosts, f.posts)
	}
	if f.fileName != "sample_paper.pdf" {
		t.Fatalf("file part name = %q (4.x calls the field file, not files)", f.fileName)
	}
	if f.fields["tier"] != "standard" {
		t.Fatalf("tier = %q", f.fields["tier"])
	}
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`).MatchString(f.fields["request_id"]) {
		t.Fatalf("request_id = %q", f.fields["request_id"])
	}
	if _, ok := f.fields["files"]; ok {
		t.Fatal("legacy field sent")
	}
}

func TestMinerU4OmitsTierForLegacyBackendNames(t *testing.T) {
	f := newFakeV4(t, v4OpenAPI)
	p := NewMinerUParser(MinerUConfig{BaseURL: f.srv.URL, Backend: "vlm-transformers"})
	if _, err := p.ParseDetailed(context.Background(), cloudSamplePDF); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.fields["tier"]; ok {
		t.Fatalf("tier %q must not be guessed from a 3.x backend name", f.fields["tier"])
	}
}

func TestMinerU4PollsStatusURLWhenTheWaitExpires(t *testing.T) {
	f := newFakeV4(t, v4OpenAPI)
	f.first202 = true
	f.statuses = []string{"running", "pending", "completed"}
	p := NewMinerUParser(MinerUConfig{BaseURL: f.srv.URL})
	p.v4PollInterval = 1
	out, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if err != nil {
		t.Fatalf("ParseDetailed: %v", err)
	}
	if len(out.Result.Doc.Blocks) == 0 {
		t.Fatal("no blocks")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// One submission, however long the wait; the status URL in the answer
	// (another host) is not followed.
	if f.posts != 1 || f.results != 1 {
		t.Fatalf("posts %d results %d", f.posts, f.results)
	}
}

func TestMinerU4FailedTaskReportsTheServerMessage(t *testing.T) {
	f := newFakeV4(t, v4OpenAPI)
	f.first202 = true
	f.statuses = []string{"failed"}
	f.failMsg = "page limit exceeded"
	p := NewMinerUParser(MinerUConfig{BaseURL: f.srv.URL})
	p.v4PollInterval = 1
	_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if err == nil || !strings.Contains(err.Error(), "page limit exceeded") {
		t.Fatalf("err = %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.posts != 1 {
		t.Fatalf("a failed task must not be resubmitted (posts %d)", f.posts)
	}
}

func TestMinerU4TasksOnlyServerSaysWhichServiceToUse(t *testing.T) {
	f := newFakeV4(t, `{"info":{"title":"MinerU API","version":"4.4.2"},"paths":{"/v1/tasks":{"post":{}},"/v1/tasks/{task_id}":{"get":{}}}}`)
	p := NewMinerUParser(MinerUConfig{BaseURL: f.srv.URL})
	_, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if err == nil || !strings.Contains(err.Error(), "file-parse-server") {
		t.Fatalf("err = %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.posts != 0 || f.oldPosts != 0 {
		t.Fatal("the PDF must not be sent to a server that cannot parse it synchronously")
	}
}

func TestMinerU4LegacyOpenAPIKeepsUsingFileParse(t *testing.T) {
	var gotFiles bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/openapi.json":
			_, _ = io.WriteString(w, `{"info":{"title":"MinerU API","version":"3.4.5"},"paths":{"/file_parse":{"post":{}},"/health":{"get":{}}}}`)
		case "/file_parse":
			_ = r.ParseMultipartForm(8 << 20)
			_, _, err := r.FormFile("files")
			gotFiles = err == nil
			_, _ = io.WriteString(w, sampleMinerUAPIResponse)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	out, err := NewMinerUParser(MinerUConfig{BaseURL: srv.URL}).ParseDetailed(context.Background(), cloudSamplePDF)
	if err != nil || !gotFiles || len(out.Result.Doc.Blocks) == 0 {
		t.Fatalf("legacy server: err %v files %v", err, gotFiles)
	}
}

func TestMinerU4RefusesAResultSplitByLongPagePagination(t *testing.T) {
	f := newFakeV4(t, v4OpenAPI)
	f.zip = v4Zip(t, map[string][]byte{"pagination/plan.json": []byte(`{}`), "pagination/source.pdf": []byte("%PDF")})
	_, err := NewMinerUParser(MinerUConfig{BaseURL: f.srv.URL}).ParseDetailed(context.Background(), cloudSamplePDF)
	if err == nil || !strings.Contains(err.Error(), "paginat") {
		t.Fatalf("err = %v (page indices would not match the PDF)", err)
	}
}

func TestMinerU4ZipWithoutMiddleJSONFails(t *testing.T) {
	f := newFakeV4(t, v4OpenAPI)
	f.zip = buildZip(t, map[string][]byte{"markdown.md": []byte("# x")})
	_, err := NewMinerUParser(MinerUConfig{BaseURL: f.srv.URL}).ParseDetailed(context.Background(), cloudSamplePDF)
	if err == nil || !strings.Contains(err.Error(), "middle") {
		t.Fatalf("err = %v", err)
	}
}

func TestMinerU4HealthAndVersionWorkWithoutHealthRoute(t *testing.T) {
	f := newFakeV4(t, v4OpenAPI)
	p := NewMinerUParser(MinerUConfig{BaseURL: f.srv.URL})
	if err := p.CheckHealth(context.Background()); err != nil {
		t.Fatalf("CheckHealth: %v", err)
	}
	if v, err := p.Version(context.Background()); err != nil || !strings.Contains(v, "file-parse") {
		t.Fatalf("Version = %q, %v", v, err)
	}
}

func TestMinerU4CLIBinaryNameSelectsKitArguments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in CLI is a shell script")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "mineru-kit")
	// A stand-in for mineru-kit: records its arguments and writes the middle json to -o.
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> " + filepath.Join(dir, "args.txt") + "\nout=\"\"\nwhile [ $# -gt 0 ]; do if [ \"$1\" = \"-o\" ]; then out=\"$2\"; fi; shift; done\n[ -n \"$out\" ] && cp " + filepath.Join("testdata", "mineru", "v4-middle.json") + " \"$out\"\nexit 0\n"
	abs, _ := filepath.Abs(filepath.Join("testdata", "mineru", "v4-middle.json"))
	body = strings.Replace(body, filepath.Join("testdata", "mineru", "v4-middle.json"), abs, 1)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	p := NewMinerUParser(MinerUConfig{CLIPath: script, Backend: "basic"})
	out, err := p.ParseDetailed(context.Background(), cloudSamplePDF)
	if err != nil {
		t.Fatalf("ParseDetailed: %v", err)
	}
	if out.Result.Doc.ParserVersion != "4.4.2" || len(out.Result.Doc.Blocks) == 0 {
		t.Fatalf("doc = %+v", out.Result.Doc.ParserVersion)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args.txt"))
	for _, want := range []string{"parse", "--format", "middle_json", "--tier", "basic"} {
		if !strings.Contains(string(args), want+"\n") {
			t.Errorf("args %q miss %q", args, want)
		}
	}
}

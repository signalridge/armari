package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/eval/metadataeval"
	"github.com/signalridge/armari/internal/app/eval/searcheval"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/transport/cli"
)

func TestMainEvalSearchAndMetadataCommands(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}

	execMainCLI := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), cli.Options{
			Registry: reg,
			Stdout:   &stdout,
			Stderr:   &stderr,
			Version:  "0.1.0",
		}, args)
		return code, stdout.String(), stderr.String()
	}

	// 1. `armari eval search` reports keyword, semantic, hybrid (§9.5) and perf (§9.6).
	code, out, errOut := execMainCLI(
		"eval", "search",
		"--mode", "all",
		"--papers", "40",
		"--fulltext", "24",
		"--chunks-per-paper", "6",
		"--iters", "3",
		"--json",
	)
	if code != 0 {
		t.Fatalf("eval search exited %d: out=%s err=%s", code, out, errOut)
	}
	var srep searcheval.FullReport
	if err := json.Unmarshal([]byte(out), &srep); err != nil {
		t.Fatalf("unmarshal search eval report: %v\n%s", err, out)
	}
	if srep.Quality == nil || len(srep.Quality.Modes) < 4 || srep.Perf == nil {
		t.Fatalf("expected 4 quality modes and perf report, got %+v", srep)
	}
	modes := map[string]bool{}
	for _, m := range srep.Quality.Modes {
		modes[m.Mode] = true
	}
	for _, want := range []string{"keyword", "semantic", "hybrid"} {
		if !modes[want] {
			t.Fatalf("missing retrieval mode %q in report: %+v", want, srep.Quality.Modes)
		}
	}

	// 2. Invalid --mode exits 2 with empty stdout.
	code, out, errOut = execMainCLI("eval", "search", "--mode", "bogus")
	if code != 2 || out != "" || !strings.Contains(errOut, "invalidArgument") {
		t.Fatalf("eval search invalid mode expected exit 2, got code=%d out=%q err=%q", code, out, errOut)
	}

	// 3. `armari eval metadata` runs §6.2 offline replay and meets targets.
	code, out, errOut = execMainCLI("eval", "metadata", "--json")
	if code != 0 {
		t.Fatalf("eval metadata exited %d: out=%s err=%s", code, out, errOut)
	}
	var mrep metadataeval.EvalReport
	if err := json.Unmarshal([]byte(out), &mrep); err != nil {
		t.Fatalf("unmarshal metadata eval report: %v\n%s", err, out)
	}
	if !mrep.MeetsTargets() || mrep.PositiveTotal < 50 || mrep.NegativeTotal < 15 {
		t.Fatalf("metadata eval did not meet §6.2 targets: %+v", mrep)
	}

	// 4. Unknown subcommands on eval/library/config exit 2 with empty stdout and usage on stderr.
	for _, args := range [][]string{
		{"eval", "bogus"},
		{"library", "bogus"},
		{"config", "bogus"},
	} {
		code, out, errOut = execMainCLI(args...)
		if code != 2 || out != "" || !strings.Contains(errOut, "Usage:") || !strings.Contains(errOut, "unknown command") {
			t.Fatalf("%v expected exit 2 with empty stdout and Usage+unknown command on stderr, got code=%d out=%q err=%q", args, code, out, errOut)
		}
	}
}

func TestMainEvalSearchLiveEmbedderNonTruncatableModelAndProvenance(t *testing.T) {
	reg, err := ops.ContractRegistry()
	if err != nil {
		t.Fatalf("ContractRegistry: %v", err)
	}
	execMainCLI := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), cli.Options{
			Registry: reg,
			Stdout:   &stdout,
			Stderr:   &stderr,
			Version:  "0.1.0",
		}, args)
		return code, stdout.String(), stderr.String()
	}

	vecFor := func(text string) []float32 {
		v := make([]float32, 1024)
		if strings.Contains(strings.ToLower(text), "alpha") || strings.Contains(strings.ToLower(text), "first") {
			v[0] = 1.0
		} else {
			v[1] = 1.0
		}
		return v
	}

	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{{"name": "bge-m3", "digest": "sha256:bgem3"}},
			})
		case "/api/embed":
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			embs := make([][]float32, len(req.Input))
			for i, s := range req.Input {
				embs[i] = vecFor(s)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": embs})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ollamaSrv.Close()

	ds := searcheval.ExternalDataset{
		Papers: []searcheval.ExternalPaper{
			{ID: "p1", Title: "Alpha Study", Abstract: "Neutral", Year: 2025, Venue: "ICLR", Chunks: []string{"first passage"}},
			{ID: "p2", Title: "Beta Study", Abstract: "Neutral", Year: 2025, Venue: "NeurIPS", Chunks: []string{"second passage"}},
		},
		Queries: []searcheval.EvalQuery{
			{ID: "q1", Category: "semantic", Query: "alpha", RelevantPapers: []string{"p1"}, ExpectedQuotes: []string{"first passage"}},
		},
	}
	rawDS, _ := json.Marshal(ds)
	dsPath := filepath.Join(t.TempDir(), "ds.json")
	if err := os.WriteFile(dsPath, rawDS, 0o644); err != nil {
		t.Fatal(err)
	}

	// Default --dim must come from bge-m3 (1024), NOT hardcoded 256 (which fails truncation).
	code, out, errOut := execMainCLI(
		"eval", "search",
		"--mode", "quality",
		"--dataset", dsPath,
		"--ollama-url", ollamaSrv.URL,
		"--ollama-model", "bge-m3",
		"--json",
	)
	if code != 0 {
		t.Fatalf("armari eval search with bge-m3 without --dim failed: code=%d out=%s err=%s", code, out, errOut)
	}

	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("unmarshal report: %v\n%s", err, out)
	}
	if syn, ok := parsed["synthetic"].(bool); !ok || syn {
		t.Fatalf("expected synthetic=false in live CLI report, got %v", parsed)
	}

	// Verify OpenAI-compatible --embed-url flags also exist on `armari eval search`.
	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i, s := range req.Input {
			data[i] = item{Index: i, Embedding: vecFor(s)}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer oaiSrv.Close()

	code, out, errOut = execMainCLI(
		"eval", "search",
		"--mode", "quality",
		"--dataset", dsPath,
		"--embed-url", oaiSrv.URL,
		"--embed-model", "text-embedding-3-small",
		"--dim", "1024",
		"--json",
	)
	if code != 0 {
		t.Fatalf("armari eval search --embed-url failed: code=%d out=%s err=%s", code, out, errOut)
	}
}

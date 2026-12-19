// Command parse_pdfs parses downloaded arXiv PDFs using armari's builtin
// PDFium + DocJSON + chunk pipeline and writes per-paper chunk JSON files.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/eval/evalpaths"
	"github.com/signalridge/armari/internal/domain/docjson"
	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/domain/pdftext"
)

type manifestFile struct {
	Papers []manifestPaper `json:"papers"`
}

type manifestPaper struct {
	ID      string `json:"id"`
	ArXivID string `json:"arxiv_id"`
	Title   string `json:"title"`
}

type chunkRecord struct {
	SectionPath string `json:"section_path"`
	PageStart   int    `json:"page_start"`
	PageEnd     int    `json:"page_end"`
	Text        string `json:"text"`
}

type paperChunksFile struct {
	ID            string        `json:"id"`
	ArXivID       string        `json:"arxiv_id"`
	PageCount     int           `json:"page_count"`
	SectionChunks []chunkRecord `json:"section_chunks"`
}

func main() {
	pdftext.MaybeRunWorker()

	manifestPath := flag.String("manifest", filepath.Join("eval", "datasets", "bilingual_arxiv", "manifest.json"), "path to manifest.json")
	pdfDir := flag.String("pdf-dir", evalpaths.PDFsDir(), "directory containing <arxiv_id>.pdf files (default: $ARMARI_EVAL_PDFS or <user cache>/armari-eval/pdfs-1k)")
	outDir := flag.String("out-dir", filepath.Join("eval", "datasets", "bilingual_arxiv", "papers"), "output directory for per-paper JSON files")
	maxPages := flag.Int("max-pages", 0, "optional page limit per PDF (0 = all pages)")
	skipExisting := flag.Bool("skip-existing", false, "keep an existing <arxiv_id>.json in -out-dir instead of reparsing (chunk cache for large corpora)")
	skipErrors := flag.Bool("skip-errors", false, "log and continue when a PDF is missing, unparsable or yields no chunks (the paper simply has no cache file)")
	flag.Parse()

	if err := run(*manifestPath, *pdfDir, *outDir, *maxPages, *skipExisting, *skipErrors); err != nil {
		fmt.Fprintf(os.Stderr, "parse_pdfs: %v\n", err)
		os.Exit(1)
	}
}

func run(manifestPath, pdfDir, outDir string, maxPages int, skipExisting, skipErrors bool) error {
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	var mf manifestFile
	if err := json.Unmarshal(raw, &mf); err != nil {
		return fmt.Errorf("parse manifest: %w", err)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", outDir, err)
	}

	ext, err := pdftext.NewPDFiumExtractorWithOptions(
		context.Background(),
		pdftext.WithMaxWorkers(2),
		pdftext.WithCallTimeout(90*time.Second),
	)
	if err != nil {
		return fmt.Errorf("init pdfium extractor: %w", err)
	}
	defer func() { _ = ext.Close() }()

	parser := parse.NewBuiltin(ext)

	failed := 0
	for i, p := range mf.Papers {
		if err := parseOne(parser, p, i, len(mf.Papers), pdfDir, outDir, maxPages, skipExisting); err != nil {
			if !skipErrors {
				return err
			}
			failed++
			fmt.Fprintf(os.Stderr, "[%d/%d] SKIPPED %s: %v\n", i+1, len(mf.Papers), p.ArXivID, err)
		}
	}
	if failed > 0 {
		fmt.Fprintf(os.Stderr, "parse_pdfs: %d of %d papers skipped\n", failed, len(mf.Papers))
	}
	return nil
}

func parseOne(parser parse.Parser, p manifestPaper, i, total int, pdfDir, outDir string, maxPages int, skipExisting bool) error {
	dest := filepath.Join(outDir, p.ArXivID+".json")
	if skipExisting {
		if st, err := os.Stat(dest); err == nil && st.Size() > 0 {
			return nil
		}
	}
	pdfPath := filepath.Join(pdfDir, p.ArXivID+".pdf")
	if _, err := os.Stat(pdfPath); err != nil {
		return fmt.Errorf("missing PDF for %s at %s: %w", p.ArXivID, pdfPath, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	res, parseErr := parser.Parse(ctx, pdfPath)
	cancel()
	if parseErr != nil {
		return fmt.Errorf("parse %s: %w", p.ArXivID, parseErr)
	}

	built := docjson.BuildTextAndOutline(res.Doc)
	recs := make([]chunkRecord, 0, len(built.Outline.Nodes))
	for _, nd := range built.Outline.Nodes {
		if nd.Kind == docjson.OutlineKindRefs {
			continue
		}
		if nd.Off < 0 || nd.Off+nd.Len > len(built.Text) {
			continue
		}
		txt := strings.TrimSpace(strings.ToValidUTF8(built.Text[nd.Off:nd.Off+nd.Len], "\uFFFD"))
		if txt == "" {
			continue
		}
		ps, pe := nd.Pages[0], nd.Pages[1]
		if maxPages > 0 && ps >= maxPages {
			continue
		}
		sec := strings.TrimSpace(nd.Title)
		if sec == "" {
			sec = fmt.Sprintf("Page %d", ps+1)
		}
		recs = append(recs, chunkRecord{
			SectionPath: sec,
			PageStart:   ps,
			PageEnd:     pe,
			Text:        txt,
		})
	}

	outFile := paperChunksFile{
		ID:            p.ID,
		ArXivID:       p.ArXivID,
		PageCount:     len(res.Doc.Pages),
		SectionChunks: recs,
	}
	encoded, err := json.MarshalIndent(outFile, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(dest, append(encoded, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "[%d/%d] parsed %s: %d pages, %d chunks (%d bytes)\n",
		i+1, total, p.ArXivID, len(res.Doc.Pages), len(recs), len(encoded))
	return nil
}

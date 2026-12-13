package searcheval

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/vindex"
)

// TestDeriveLangOffsets regenerates internal/domain/embed/langcenter_potion.go from an
// uncentered fast-profile eval database (XLING_DB, built by an evalsearch build without
// langOffsets) and writes it to the path in XLING_DERIVE. Skipped otherwise.
// XLING_EXCLUDE optionally names a file of paper ids (one per line, e.g. the gold
// papers of the eval dataset) whose chunks are left out of the means, so the offsets
// can be derived without any text the eval queries are labelled against.
func TestDeriveLangOffsets(t *testing.T) {
	if os.Getenv("XLING_DERIVE") == "" {
		t.Skip("set XLING_DERIVE=<output file>")
	}
	db, err := openEvalDB(os.Getenv("XLING_DB"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exclude := map[string]bool{}
	if path := os.Getenv("XLING_EXCLUDE"); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range strings.Fields(string(raw)) {
			exclude[id] = true
		}
	}
	rows, err := db.Query(`SELECT c.paper_id, p.title, c.section_path, c.text, e.vec FROM chunks c JOIN papers p ON p.id=c.paper_id JOIN embeddings e ON e.chunk_id=c.id`)
	if err != nil {
		t.Fatal(err)
	}
	sums := map[string][]float64{}
	counts := map[string]int{}
	for rows.Next() {
		var pid, title, sp, text string
		var blob []byte
		if err := rows.Scan(&pid, &title, &sp, &text, &blob); err != nil {
			t.Fatal(err)
		}
		if exclude[pid] {
			continue
		}
		cl := embed.LangClass(embed.FormatChunkInput(title, sp, text), false)
		if cl == "" {
			cl = "latin"
		}
		v := embed.DequantizeInt8(vindex.DecodeInt8(blob))
		if sums[cl] == nil {
			sums[cl] = make([]float64, len(v))
		}
		for i, x := range v {
			sums[cl][i] += float64(x)
		}
		counts[cl]++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	t.Logf("counts=%v", counts)
	var b strings.Builder
	b.WriteString("package embed\n\nimport \"github.com/signalridge/armari/internal/platform/modelstore\"\n\n")
	b.WriteString(`// langOffsetsFor returns the language offsets shipped for a built-in model at
// the given dimension, or nil when the model has none.
func langOffsetsFor(canonicalID string, dim int) langOffsets {
	if canonicalID == modelstore.DefaultFastModel && dim == potionLangOffsetDim {
		return potionLangOffsets
	}
	return nil
}

const potionLangOffsetDim = 256

// potionLangOffsets holds mean(language) - mean(latin) of the L2-normalised
// potion-multilingual-128M vectors (256 dims). They are derived from the 1099
// distractor papers of the bilingual eval corpus only (53,437 Latin chunks, 113 ja,
// 247 zh, 6 ko ignored); the 84 gold papers the eval queries are labelled against
// are excluded so the offsets cannot leak answers.
// Regenerate with TestDeriveLangOffsets (XLING_EXCLUDE) in internal/app/eval/searcheval.
var potionLangOffsets = langOffsets{
`)
	lat := sums["latin"]
	for _, cl := range []string{"ja", "zh"} {
		fmt.Fprintf(&b, "\t%q: {", cl)
		for i := range lat {
			d := sums[cl][i]/float64(counts[cl]) - lat[i]/float64(counts["latin"])
			if i%8 == 0 {
				b.WriteString("\n\t\t")
			} else {
				b.WriteString(" ")
			}
			fmt.Fprintf(&b, "%.6g,", d)
		}
		b.WriteString("\n\t},\n")
	}
	b.WriteString("}\n")
	if err := os.WriteFile(os.Getenv("XLING_DERIVE"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

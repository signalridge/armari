package searcheval

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// DistractorSpec points at an optional pool of extra papers that are added to the
// corpus without gold labels, so the gold queries run against a realistically large
// library. The manifest is metadata only (id, title, category, year); the chunk
// cache holds one <arxiv_id>.json per paper in the format eval/datasets/bilingual_arxiv/parse_pdfs.go
// writes, so reruns never reparse PDFs.
type DistractorSpec struct {
	ManifestPath string
	ChunksDir    string
}

// LoadDistractors returns the distractor papers that have parsed chunks in the cache.
// Entries without a chunk file (PDF not downloaded or not parsable) are counted as
// skipped, not treated as errors. A distractor that repeats a gold paper id is an error:
// it would silently dilute the gold labels.
func LoadDistractors(spec DistractorSpec, gold []ExternalPaper) ([]ExternalPaper, int, error) {
	if spec.ChunksDir == "" {
		return nil, 0, errors.New("distractors: chunk cache directory is required")
	}
	raw, err := os.ReadFile(spec.ManifestPath)
	if err != nil {
		return nil, 0, fmt.Errorf("read distractor manifest %s: %w", spec.ManifestPath, err)
	}
	var manifest struct {
		Papers []struct {
			ID      string `json:"id"`
			ArXivID string `json:"arxiv_id"`
			Title   string `json:"title"`
			Year    int    `json:"year"`
		} `json:"papers"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, 0, fmt.Errorf("parse distractor manifest %s: %w", spec.ManifestPath, err)
	}
	if len(manifest.Papers) == 0 {
		return nil, 0, fmt.Errorf("distractor manifest %s has no papers", spec.ManifestPath)
	}

	seen := make(map[string]bool, len(gold)*2)
	for _, g := range gold {
		seen[g.ID] = true
		if g.ArXivID != "" {
			seen[g.ArXivID] = true
		}
	}

	var out []ExternalPaper
	skipped := 0
	for _, m := range manifest.Papers {
		id := strings.TrimSpace(m.ArXivID)
		if !isSafeDatasetPaperKey(id) {
			return nil, 0, fmt.Errorf("distractor %q: invalid arxiv_id", m.ID)
		}
		if m.ID == "" || seen[m.ID] || seen[id] {
			return nil, 0, fmt.Errorf("distractor %q (%s) is empty or duplicates another paper", m.ID, id)
		}
		seen[m.ID], seen[id] = true, true

		chunkRaw, err := os.ReadFile(filepath.Join(spec.ChunksDir, id+".json"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				skipped++
				continue
			}
			return nil, 0, fmt.Errorf("read distractor chunks %s: %w", id, err)
		}
		var pf ExternalPaper
		if err := json.Unmarshal(chunkRaw, &pf); err != nil {
			return nil, 0, fmt.Errorf("parse distractor chunks %s: %w", id, err)
		}
		if len(pf.SectionChunks) == 0 {
			skipped++
			continue
		}
		out = append(out, ExternalPaper{
			ID:            m.ID,
			ArXivID:       id,
			Title:         m.Title,
			Year:          m.Year,
			Venue:         "arXiv",
			SectionChunks: pf.SectionChunks,
		})
	}
	return out, skipped, nil
}

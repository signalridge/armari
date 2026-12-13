package main

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	_ "modernc.org/sqlite" // pure-Go driver, same one the armari library uses
)

// fixturePaper is one imported paper as the citation seeding sees it.
type fixturePaper struct {
	ID    string
	Title string
}

// citationFixture lists, per citing paper, the library papers it truly cites (keys are
// lower-case title fragments) and a few bibliography entries that are not in the library.
// The structure follows the real reference lists of the corpus papers, so the multi-year
// graph and timeline show a realistic hub-and-spoke citation shape.
var citationFixture = []struct {
	citing string
	cites  []string
}{
	{"bert:", []string{"attention is all you need"}},
	{"exploring the limits of transfer", []string{"attention is all you need", "bert:"}},
	{"an image is worth 16x16", []string{"attention is all you need", "bert:", "deep residual learning"}},
	{"swin transformer", []string{"attention is all you need", "an image is worth 16x16", "deep residual learning"}},
	{"masked autoencoders", []string{"an image is worth 16x16", "bert:", "swin transformer", "deep residual learning", "attention is all you need"}},
	{"mobilenetv2", []string{"deep residual learning"}},
	{"retrieval-augmented generation", []string{"bert:", "attention is all you need", "exploring the limits of transfer"}},
	{"mistral 7b", []string{"attention is all you need"}},
	{"mixtral of experts", []string{"mistral 7b", "attention is all you need"}},
	{"era of 1-bit", []string{"attention is all you need", "bert:", "mixtral of experts"}},
	{"tree of thoughts", []string{"gpt-4 technical report", "attention is all you need"}},
}

// unmatchedRefs are older works cited by the library papers that are not themselves imported;
// they become the external (outlined) nodes and fill the early years of the timeline.
var unmatchedRefs = []struct {
	citing  string
	title   string
	authors string
	year    int
}{
	{"attention is all you need", "Neural Machine Translation by Jointly Learning to Align and Translate", "Bahdanau, Cho, Bengio", 2014},
	{"attention is all you need", "Layer Normalization", "Ba, Kiros, Hinton", 2016},
	{"bert:", "Deep Contextualized Word Representations", "Peters, Neumann, Iyyer", 2018},
	{"deep residual learning", "ImageNet Classification with Deep Convolutional Neural Networks", "Krizhevsky, Sutskever, Hinton", 2012},
	{"an image is worth 16x16", "Adam: A Method for Stochastic Optimization", "Kingma, Ba", 2015},
	{"mobilenetv2", "Rethinking the Inception Architecture for Computer Vision", "Szegedy, Vanhoucke, Ioffe", 2016},
}

// minCitationEdges is how many library-to-library edges the seeding must create.
const minCitationEdges = 12

// seedCitationEdges writes the fixture bibliography straight into the library database
// (the offline fixture has no GROBID/OpenAlex, so parsing alone never produces references)
// and returns the number of library-to-library edges created. It fails when too few of the
// fixture papers are present, so a changed corpus cannot silently empty the graph.
func seedCitationEdges(ctx context.Context, dataDir string, papers []fixturePaper) (int, error) {
	find := func(frag string) string {
		for _, p := range papers {
			if strings.Contains(strings.ToLower(p.Title), frag) {
				return p.ID
			}
		}
		return ""
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "armari.db")+"?_pragma=busy_timeout(10000)")
	if err != nil {
		return 0, fmt.Errorf("open library db: %w", err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin refs tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	ordinals := map[string]int{}
	insert := func(paperID, raw, title, authors string, year int, matched string) error {
		id, err := uuid.NewV7()
		if err != nil {
			return err
		}
		ordinals[paperID]++
		var y, m any
		if year > 0 {
			y = year
		}
		if matched != "" {
			m = matched
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO refs (id, paper_id, ordinal, raw, title, authors, year, matched_paper_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id.String(), paperID, ordinals[paperID], raw, title, authors, y, m)
		return err
	}
	edges := 0
	for _, c := range citationFixture {
		from := find(c.citing)
		if from == "" {
			continue
		}
		for _, frag := range c.cites {
			to := find(frag)
			if to == "" {
				continue
			}
			if err := insert(from, frag, frag, "", 0, to); err != nil {
				return 0, fmt.Errorf("insert ref %q -> %q: %w", c.citing, frag, err)
			}
			edges++
		}
	}
	for _, u := range unmatchedRefs {
		from := find(u.citing)
		if from == "" {
			continue
		}
		raw := fmt.Sprintf("%s. %s (%d).", u.authors, u.title, u.year)
		if err := insert(from, raw, u.title, u.authors, u.year, ""); err != nil {
			return 0, fmt.Errorf("insert unmatched ref %q: %w", u.title, err)
		}
	}
	if edges < minCitationEdges {
		return 0, fmt.Errorf("only %d of the fixture citation edges resolved against the imported papers (want >= %d)", edges, minCitationEdges)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit refs: %w", err)
	}
	return edges, nil
}

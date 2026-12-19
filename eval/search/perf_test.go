package main

import (
	"database/sql"
	"flag"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/eval/searcheval"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/paperdoc"
	"github.com/signalridge/armari/internal/domain/search"
	"github.com/signalridge/armari/internal/domain/vindex"
	"github.com/signalridge/armari/internal/platform/store"
)

var perfDB = flag.String("perf-db", "", "existing eval/search SQLite fixture to snapshot for benchmarks")

func check(tb testing.TB, err error) {
	tb.Helper()
	if err != nil {
		tb.Fatal(err)
	}
}

// Each run owns its copy, including the write benchmarks and schema marker.
func perfStore(tb testing.TB) *store.DB {
	tb.Helper()
	dir := tb.TempDir()
	path := filepath.Join(dir, "armari.db")
	if *perfDB == "" {
		_, _, err := searcheval.SeedSyntheticCorpus(tb.Context(), path, searcheval.CorpusConfig{})
		check(tb, err)
	} else {
		abs, err := filepath.Abs(*perfDB)
		check(tb, err)
		u := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(abs), "/"), RawQuery: "mode=ro"}
		src, err := sql.Open("sqlite", u.String())
		check(tb, err)
		defer src.Close()
		_, err = src.Exec("VACUUM INTO ?", path)
		check(tb, err)
	}
	seed, err := sql.Open("sqlite", path)
	check(tb, err)
	fp, err := store.InitSchemaFingerprint()
	check(tb, err)
	_, err = seed.Exec("INSERT OR IGNORE INTO meta(key,value) VALUES ('schema_fingerprint', ?)", fp)
	check(tb, err)
	_, err = seed.Exec("INSERT OR IGNORE INTO meta(key,value) VALUES ('schema_version','1')")
	check(tb, err)
	check(tb, seed.Close())
	db, err := store.Open(tb.Context(), dir, store.Options{})
	check(tb, err)
	tb.Cleanup(func() { check(tb, db.Close()) })
	return db
}

func BenchmarkCorpus(b *testing.B) {
	db := perfStore(b)
	lib, err := library.New(db)
	check(b, err)
	for _, tc := range []struct {
		name, query string
		sort        library.Sort
		offset      int
	}{
		{"Recent", "", library.SortDefault, 0},
		{"Deep", "", library.SortAddedAsc, 9000},
		{"Title", "", library.SortTitleAsc, 0},
		{"Year", "year:>=2022", library.SortYearDesc, 500},
		{"Rating", "tag:rag", library.SortRatingDesc, 0},
		{"FTS", "tabular", library.SortRelevance, 0},
	} {
		b.Run("List/"+tc.name, func(b *testing.B) {
			for b.Loop() {
				page, _, err := lib.List(b.Context(), tc.query, tc.sort, tc.offset, 50)
				check(b, err)
				if len(page) != 50 {
					b.Fatalf("got %d papers", len(page))
				}
			}
		})
	}
	b.Run("Search", func(b *testing.B) {
		s, err := search.New(db.Reader(), search.Options{LibraryDir: b.TempDir(), Embedder: searcheval.NewCachedEmbedder(searcheval.NewSynthEmbedder(256))})
		check(b, err)
		for _, tc := range []struct {
			name, query             string
			keywordOnly, vectorOnly bool
		}{
			{"All", "", false, false},
			{"Filter", "year:>=2022", false, false},
			{"Keyword", "tabular", true, false},
			{"Vector", "tabular", false, true},
			{"Hybrid", "tabular", false, false},
		} {
			b.Run(tc.name, func(b *testing.B) {
				run := func() {
					r, err := s.SearchPapers(b.Context(), search.PaperSearchRequest{Query: tc.query, Limit: 20, DisableSemantic: tc.keywordOnly, DisableKeyword: tc.vectorOnly})
					check(b, err)
					if len(r.Hits) == 0 || (!tc.keywordOnly && !r.SemanticAvailable) {
						b.Fatalf("unexpected result: %d hits, %s", len(r.Hits), r.DegradedReason)
					}
				}
				run()
				for b.Loop() {
					run()
				}
			})
		}
		b.Run("Related", func(b *testing.B) {
			var id string
			check(b, db.Reader().QueryRow("SELECT id FROM papers WHERE seq=1").Scan(&id))
			run := func() {
				r, err := s.FindRelated(b.Context(), search.RelatedRequest{PaperID: id, Limit: 10})
				check(b, err)
				if !r.SemanticAvailable || len(r.Hits) == 0 {
					b.Fatalf("related: %s", r.DegradedReason)
				}
			}
			run()
			for b.Loop() {
				run()
			}
		})
	})
	b.Run("RebuildPapers", func(b *testing.B) {
		for b.Loop() {
			check(b, lib.RebuildPaperFTS(b.Context()))
		}
	})
	b.Run("RebuildPaperBodies", func(b *testing.B) {
		for b.Loop() {
			check(b, db.WithTx(b.Context(), func(tx *sql.Tx) error {
				if err := ftsindex.ClearPaperBodies(b.Context(), tx); err != nil {
					return err
				}
				rows, err := tx.Query("SELECT seq, text_z FROM paper_docs WHERE status='ok' ORDER BY seq")
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var seq int64
					var textZ []byte
					if err := rows.Scan(&seq, &textZ); err != nil {
						return err
					}
					body, err := paperdoc.DecompressText(textZ)
					if err != nil {
						return err
					}
					if err := ftsindex.InsertPaperBody(b.Context(), tx, seq, ftsindex.PaperBodyDoc{Body: body}); err != nil {
						return err
					}
				}
				return rows.Err()
			}))
		}
	})
	b.Run("EnsureLoaded", func(b *testing.B) {
		model := searcheval.NewSynthEmbedder(256).ModelID()
		idx := vindex.NewFlat(0)
		src := vindex.NewSQLSource(db.Reader())
		check(b, idx.Load(b.Context(), src, model))
		for b.Loop() {
			check(b, idx.EnsureLoaded(b.Context(), src, model))
		}
	})
}

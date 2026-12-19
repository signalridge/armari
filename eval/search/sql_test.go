package main

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/signalridge/armari/internal/app/eval/searcheval"
	"github.com/signalridge/armari/internal/domain/ftsindex"
	"github.com/signalridge/armari/internal/platform/store"
)

// Measure the tokenizer and FTS write in one transaction, independently of
// PDF parsing, embedding and the rest of the synthetic import.
func BenchmarkFTSImport(b *testing.B) {
	for _, kind := range []string{"Paper", "PaperBody"} {
		b.Run(kind, func(b *testing.B) {
			db, err := store.Open(b.Context(), b.TempDir(), store.Options{})
			check(b, err)
			defer db.Close()
			title, abstract, venue, tag, bodyText := searcheval.SamplePaperFields()
			doc := ftsindex.PaperDoc{Title: title, Abstract: abstract, Venue: venue, Tags: tag, Creators: "Author0 Scholar0"}
			bodyDoc := ftsindex.PaperBodyDoc{Headings: "1 Introduction\n2 Method", Body: bodyText}
			var id int64
			for b.Loop() {
				check(b, db.WithTx(b.Context(), func(tx *sql.Tx) error {
					for range 10000 {
						id++
						var err error
						if kind == "Paper" {
							err = ftsindex.InsertPaper(b.Context(), tx, id, doc)
						} else {
							err = ftsindex.InsertPaperBody(b.Context(), tx, id, bodyDoc)
						}
						if err != nil {
							return err
						}
					}
					return nil
				}))
			}
		})
	}
}

func explain(b *testing.B, db *sql.DB, query string, args ...any) {
	b.Helper()
	rows, err := db.QueryContext(b.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	check(b, err)
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var detail string
		check(b, rows.Scan(&id, &parent, &unused, &detail))
		b.Log(detail)
	}
	check(b, rows.Err())
}

func BenchmarkPlans(b *testing.B) {
	db := perfStore(b)
	conn := db.Writer()
	model := searcheval.NewSynthEmbedder(256).ModelID()
	var paper string
	check(b, conn.QueryRow("SELECT id FROM papers WHERE seq=1").Scan(&paper))
	for _, tc := range []struct {
		name, query, index string
		args               []any
	}{
		{"HasPDF", "SELECT COUNT(*) FROM papers WHERE deleted_at IS NULL AND rating>=4 AND EXISTS (SELECT 1 FROM attachments att WHERE att.paper_id=papers.id AND att.content_type='application/pdf')", "CREATE INDEX perf_attachment ON attachments(paper_id,content_type)", nil},
		{"PaperVec", "SELECT length(e.vec) FROM paper_embeddings e WHERE e.model_id=? AND e.paper_id=?", "", []any{model, paper}},
		{"Recent", "SELECT COUNT(*) FROM (SELECT id FROM papers WHERE deleted_at IS NULL ORDER BY added_at DESC,seq DESC LIMIT 50)", "CREATE INDEX perf_order ON papers(added_at,seq) WHERE deleted_at IS NULL", nil},
		{"FTS", "SELECT count(*) FROM paper_fts WHERE paper_fts MATCH 'tabular'", "", nil},
	} {
		b.Run(tc.name, func(b *testing.B) {
			run := func(b *testing.B) {
				explain(b, conn, tc.query, tc.args...)
				var n int64
				for b.Loop() {
					check(b, conn.QueryRowContext(b.Context(), tc.query, tc.args...).Scan(&n))
				}
				b.Log("result", n)
			}
			b.Run("Baseline", run)
			if tc.index != "" {
				_, err := conn.Exec(tc.index)
				check(b, err)
				b.Run("Indexed", run)
			}
		})
	}
}

func BenchmarkReadPool(b *testing.B) {
	db := perfStore(b)
	for _, pool := range []int{1, 4} {
		for _, settings := range []struct{ cache, mmap int }{{-2000, 0}, {-65536, 0}, {-2000, 268435456}} {
			b.Run(fmt.Sprintf("pool%d/cache%d/mmap%d", pool, settings.cache, settings.mmap), func(b *testing.B) {
				reader := db.Reader()
				reader.SetMaxIdleConns(0)
				reader.SetMaxOpenConns(pool)
				reader.SetMaxIdleConns(pool)
				// PRAGMAs are per connection. Hold every slot until configured.
				const scan = "SELECT sum(rating) FROM papers WHERE deleted_at IS NULL AND year>=2022"
				var conns []*sql.Conn
				for slot := range pool {
					conn, err := reader.Conn(b.Context())
					check(b, err)
					conns = append(conns, conn)
					_, err = conn.ExecContext(b.Context(), fmt.Sprintf("PRAGMA cache_size=%d", settings.cache))
					check(b, err)
					_, err = conn.ExecContext(b.Context(), fmt.Sprintf("PRAGMA mmap_size=%d", settings.mmap))
					check(b, err)
					for _, name := range []string{"cache_size", "mmap_size"} {
						var n int
						err := conn.QueryRowContext(b.Context(), "PRAGMA "+name).Scan(&n)
						if err == sql.ErrNoRows {
							b.Log(name, "unsupported")
							continue
						}
						check(b, err)
						if slot == 0 {
							b.Logf("%s=%d", name, n)
						}
					}
					var n int
					check(b, conn.QueryRowContext(b.Context(), scan).Scan(&n))
				}
				for _, c := range conns {
					check(b, c.Close())
				}
				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					var n int
					for pb.Next() {
						if err := reader.QueryRowContext(b.Context(), scan).Scan(&n); err != nil {
							b.Error(err)
							return
						}
					}
				})
			})
		}
	}
}

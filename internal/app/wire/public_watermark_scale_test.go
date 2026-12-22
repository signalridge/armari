package wire

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

// The watermark runs on every polled database change, so on a large library it
// has to stay cheap: a slow read would otherwise be an error, and an error must
// not be able to hide (or force) remote ticks. The graph clause once scanned
// papers for every expansion (seconds at 50k papers); it now probes the doi and
// arxiv indexes.
func TestPublicWatermarkIsFastOnLargeLibraryAndUsesPaperIndexes(t *testing.T) {
	ctx := context.Background()
	c, _, _ := openLocalTestContainer(t, nil)
	const papers, expansions, jobs = 20000, 3000, 20000
	if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error {
		stmts := []string{
			`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 20000)
			 INSERT INTO papers (id, seq, status, type, title, year, citation_key, doi, arxiv_id, private, added_at, updated_at)
			 SELECT 'p' || i, i, 'ok', 'article', 'T', 2024, 'k' || i, '10.1/' || i, '2401.' || i, (i % 10 = 0), 1000, 1000 FROM n`,
			`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 3000)
			 INSERT INTO graph_expansions (seed_key, provider, direction, fetched_at)
			 SELECT CASE WHEN i % 2 = 0 THEN 'doi:10.1/' || i ELSE 'arxiv:2401.' || i END, 'openalex', 'both', 500 FROM n`,
			`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 20000)
			 INSERT INTO river_job (kind, state, finalized_at, args)
			 SELECT 'identify', 'completed', CURRENT_TIMESTAMP, jsonb('{}') FROM n`,
		}
		for _, q := range stmts {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	start := time.Now()
	base, err := c.publicWatermark(ctx)
	if err != nil {
		t.Fatalf("publicWatermark: %v", err)
	}
	// The race detector slows SQLite far too much for a time limit to mean anything; the plan check below still runs.
	if took := time.Since(start); !raceDetector && took > publicWatermarkTimeout()/5 {
		t.Fatalf("watermark took %v on %d papers, %d expansions, %d jobs; want well under the %v timeout", took, papers, expansions, jobs, publicWatermarkTimeout())
	}

	// The graph clause must probe the paper indexes, not scan papers per row.
	rows, err := c.DB.Reader().QueryContext(ctx, "EXPLAIN QUERY PLAN "+publicWatermarkQuery)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	rows.Close()
	joined := strings.Join(plan, "\n")
	for _, idx := range []string{"papers_doi", "papers_arxiv"} {
		if !strings.Contains(joined, idx) {
			t.Fatalf("plan does not use %s:\n%s", idx, joined)
		}
	}

	// Semantics: an expansion seeded from a private paper (i=10, doi) does not
	// move the watermark, one seeded from a public paper (i=4, doi) does.
	exec := func(q string) {
		t.Helper()
		if err := c.DB.WithTx(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, q); return err }); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE graph_expansions SET fetched_at = 9000 WHERE seed_key = 'doi:10.1/10'`)
	if got, _ := c.publicWatermark(ctx); got != base {
		t.Fatalf("expansion of a private paper moved the watermark: %s -> %s", base, got)
	}
	exec(`UPDATE graph_expansions SET fetched_at = 9000 WHERE seed_key = 'doi:10.1/4'`)
	if got, _ := c.publicWatermark(ctx); got == base {
		t.Fatal("expansion of a public paper did not move the watermark")
	}
}

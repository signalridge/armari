package wire

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"
)

// defaultPublicWatermarkTimeout bounds one watermark read.
const defaultPublicWatermarkTimeout = 5 * time.Second

// publicWatermarkTimeoutNS overrides the timeout (nanoseconds) for tests;
// zero means defaultPublicWatermarkTimeout.
var publicWatermarkTimeoutNS atomic.Int64

func publicWatermarkTimeout() time.Duration {
	if ns := publicWatermarkTimeoutNS.Load(); ns > 0 {
		return time.Duration(ns)
	}
	return defaultPublicWatermarkTimeout
}

// publicWatermarkQuery summarises the public part of the library in a single
// row. Private papers, the jobs of private work and graph expansions seeded
// from private papers contribute nothing, so a write that touches only private
// items leaves the row unchanged (M-R-09). The query only runs when the polled
// data_version moved.
//
// The graph clause compares an indexed column with a substring of the seed key
// (no expression over p.doi, no OR), so each expansion is one index probe
// instead of a scan of papers; the earlier form took seconds on 50k papers.
// Seeds keyed by openalex:/s2: ids have no paper column to match, as in the
// privacy classifier. river_job is scanned once.
const publicWatermarkQuery = `
WITH pj AS (
  SELECT rj.id AS id, rj.state AS state FROM river_job rj
    LEFT JOIN sched_jobs sj ON sj.river_job_id = rj.id
    LEFT JOIN papers p ON p.id = sj.paper_id
    WHERE COALESCE(p.private, 0) = 0
      AND COALESCE(json_extract(json(rj.args), '$.private'), 0) IN (0, 'false')
), jw AS (
  SELECT COALESCE(MAX(id), 0) AS max_id,
         COALESCE(SUM(state IN ('completed', 'discarded', 'cancelled')), 0) AS done,
         COALESCE(SUM(state = 'running'), 0) AS running
  FROM pj
)
SELECT
  (SELECT COALESCE(MAX(updated_at), 0) FROM papers WHERE private = 0),
  (SELECT COUNT(*) FROM papers WHERE private = 0),
  (SELECT max_id FROM jw),
  (SELECT done FROM jw),
  (SELECT running FROM jw),
  (SELECT COALESCE(MAX(ge.fetched_at), 0) FROM graph_expansions ge
     WHERE NOT EXISTS (SELECT 1 FROM papers p WHERE p.private = 1
             AND ge.seed_key LIKE 'doi:%' AND p.doi = substr(ge.seed_key, 5))
       AND NOT EXISTS (SELECT 1 FROM papers p WHERE p.private = 1
             AND ge.seed_key LIKE 'arxiv:%' AND p.arxiv_id = substr(ge.seed_key, 7))),
  (SELECT COALESCE(MAX(fetched_at), 0) FROM feed_entries),
  (SELECT COUNT(*) FROM feed_entries WHERE read_at IS NULL)`

// publicWatermark returns an opaque fingerprint of the public data of this
// library. Two equal fingerprints mean no public paper, job, graph expansion
// or feed entry changed in between.
func (c *Container) publicWatermark(ctx context.Context) (string, error) {
	if c == nil || c.DB == nil {
		return "", fmt.Errorf("public watermark: no database")
	}
	ctx, cancel := context.WithTimeout(ctx, publicWatermarkTimeout())
	defer cancel()
	var v [8]int64
	if err := c.DB.Reader().QueryRowContext(ctx, publicWatermarkQuery).
		Scan(&v[0], &v[1], &v[2], &v[3], &v[4], &v[5], &v[6], &v[7]); err != nil {
		return "", fmt.Errorf("public watermark: %w", err)
	}
	return fmt.Sprint(v), nil
}

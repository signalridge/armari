package wire

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/platform/event"
)

const eventPrivacyChunk = 400

// classifyEventPrivacy implements event.PrivacyClassifier for this library
// (M-R-09). It marks which of ids name private papers (DomainPaper) or jobs
// belonging to private work (DomainJob) so the bus can keep those events away
// from remote callers. A lookup that fails, or an id that no longer resolves
// (a purged paper), counts as private: unknown is never treated as public.
func (c *Container) classifyEventPrivacy(domain event.Domain, ids []string) map[string]bool {
	out := make(map[string]bool)
	if c == nil || c.DB == nil {
		for _, id := range ids {
			if id != "" {
				out[id] = true
			}
		}
		return out
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	switch domain {
	case event.DomainPaper:
		c.markPrivatePapers(ctx, ids, out)
	case event.DomainJob:
		var paperIDs, jobIDs []string
		jobKey := make(map[int64]string)
		for _, id := range ids {
			switch {
			case strings.HasPrefix(id, "river:"):
				n, err := strconv.ParseInt(strings.TrimPrefix(id, "river:"), 10, 64)
				if err != nil || n <= 0 {
					continue
				}
				jobKey[n] = id
				jobIDs = append(jobIDs, strconv.FormatInt(n, 10))
			case strings.HasPrefix(id, "paper:"):
				paperIDs = append(paperIDs, strings.TrimPrefix(id, "paper:"))
			}
		}
		paperOut := make(map[string]bool)
		c.markPrivatePapers(ctx, paperIDs, paperOut)
		for _, p := range paperIDs {
			if paperOut[p] {
				out["paper:"+p] = true
			}
		}
		c.markPrivateJobs(ctx, jobIDs, jobKey, out)
	}
	return out
}

// markPrivatePapers sets out[id] for every id that is a private paper or that
// cannot be found.
func (c *Container) markPrivatePapers(ctx context.Context, ids []string, out map[string]bool) {
	clean := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			clean = append(clean, id)
		}
	}
	for start := 0; start < len(clean); start += eventPrivacyChunk {
		chunk := clean[start:min(start+eventPrivacyChunk, len(clean))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		public := make(map[string]bool, len(chunk))
		rows, err := c.DB.Reader().QueryContext(ctx,
			`SELECT id FROM papers WHERE private = 0 AND id IN (`+placeholders(len(chunk))+`)`, args...)
		if err == nil {
			for rows.Next() {
				var id string
				if scanErr := rows.Scan(&id); scanErr != nil {
					err = scanErr
					break
				}
				public[id] = true
			}
			if rerr := rows.Err(); err == nil {
				err = rerr
			}
			_ = rows.Close()
		}
		for _, id := range chunk {
			if err != nil || !public[id] {
				out[id] = true
			}
		}
	}
}

// markPrivateJobs sets out[key] for jobs of a private paper, jobs whose args
// say private, and jobs that cannot be found.
func (c *Container) markPrivateJobs(ctx context.Context, jobIDs []string, key map[int64]string, out map[string]bool) {
	for start := 0; start < len(jobIDs); start += eventPrivacyChunk {
		chunk := jobIDs[start:min(start+eventPrivacyChunk, len(jobIDs))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		public := make(map[int64]bool, len(chunk))
		rows, err := c.DB.Reader().QueryContext(ctx, `
			SELECT rj.id
			FROM river_job rj
			LEFT JOIN sched_jobs sj ON sj.river_job_id = rj.id
			LEFT JOIN papers p ON p.id = sj.paper_id
			WHERE COALESCE(p.private, 0) = 0
			  AND COALESCE(json_extract(json(rj.args), '$.private'), 0) IN (0, 'false')
			  AND rj.id IN (`+placeholders(len(chunk))+`)`, args...)
		if err == nil {
			for rows.Next() {
				var id int64
				if scanErr := rows.Scan(&id); scanErr != nil {
					err = scanErr
					break
				}
				public[id] = true
			}
			if rerr := rows.Err(); err == nil {
				err = rerr
			}
			_ = rows.Close()
		}
		for _, raw := range chunk {
			n, _ := strconv.ParseInt(raw, 10, 64)
			if err != nil || !public[n] {
				out[key[n]] = true
			}
		}
	}
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

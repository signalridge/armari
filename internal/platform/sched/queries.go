package sched

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// VisibilityJobClause builds a SQL predicate filtering jobs by paper visibility
// and job-level private flags (e.g. private Zotero imports whose paper_id is empty).
func VisibilityJobClause(excludePrivate, excludeTrash bool) string {
	if !excludePrivate && !excludeTrash {
		return ""
	}
	var conds []string
	if excludeTrash {
		conds = append(conds, `p.deleted_at IS NULL`)
	}
	if excludePrivate {
		conds = append(conds, `p.private = 0`)
	}
	paperClause := `(COALESCE(sj.paper_id, '') = '' OR EXISTS (SELECT 1 FROM papers p WHERE p.id = sj.paper_id AND ` + strings.Join(conds, ` AND `) + `))`
	if excludePrivate {
		return `(COALESCE(json_extract(json(rj.args), '$.private'), 0) = 0 AND ` + paperClause + `)`
	}
	return paperClause
}

// GetJob returns the JobView for jobID.
func (s *Scheduler) GetJob(ctx context.Context, jobID int64) (JobView, error) {
	if s == nil {
		return JobView{}, errors.New("sched: scheduler is nil")
	}
	row, err := s.client.JobGet(ctx, jobID)
	if err != nil {
		if errors.Is(err, rivertype.ErrNotFound) {
			return JobView{}, ErrJobNotFound
		}
		return JobView{}, fmt.Errorf("sched: get job %d: %w", jobID, err)
	}
	views := []JobView{viewFromRiverRow(row)}
	s.enrichJobViews(ctx, views)
	return views[0], nil
}

// ListJobs returns jobs matching filter ordered by newest first.
func (s *Scheduler) ListJobs(ctx context.Context, filter ListFilter) ([]JobView, error) {
	if s == nil {
		return nil, errors.New("sched: scheduler is nil")
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}

	var conds []string
	var args []any
	if len(filter.Kinds) > 0 {
		ph := strings.Repeat("?,", len(filter.Kinds)-1) + "?"
		conds = append(conds, "rj.kind IN ("+ph+")")
		for _, k := range filter.Kinds {
			args = append(args, k)
		}
	}
	if len(filter.States) > 0 {
		ph := strings.Repeat("?,", len(filter.States)-1) + "?"
		conds = append(conds, "rj.state IN ("+ph+")")
		for _, st := range filter.States {
			args = append(args, st)
		}
	}
	if len(filter.UIStatuses) > 0 {
		if clause, sargs := UIStatusSQLClause(filter.UIStatuses); clause != "" {
			conds = append(conds, clause)
			args = append(args, sargs...)
		}
	}
	if vis := VisibilityJobClause(filter.ExcludePrivate, filter.ExcludeTrash); vis != "" {
		conds = append(conds, vis)
	}
	if filter.PaperID != "" {
		conds = append(conds, "sj.paper_id = ?")
		args = append(args, filter.PaperID)
	}
	if filter.BeforeCreatedAt != nil {
		conds = append(conds, "(COALESCE(sj.created_at, 0) < ? OR (COALESCE(sj.created_at, 0) = ? AND rj.id < ?))")
		args = append(args, *filter.BeforeCreatedAt, *filter.BeforeCreatedAt, filter.BeforeCreatedAtID)
	} else if filter.BeforeID > 0 {
		conds = append(conds, "rj.id < ?")
		args = append(args, filter.BeforeID)
	}

	where := ""
	if len(conds) > 0 {
		where = "WHERE " + strings.Join(conds, " AND ")
	}
	orderBy := "ORDER BY rj.id DESC"
	if filter.OrderCreatedDesc || filter.BeforeCreatedAt != nil {
		orderBy = "ORDER BY COALESCE(sj.created_at, 0) DESC, rj.id DESC"
	}
	args = append(args, limit, max(0, filter.Offset))

	query := fmt.Sprintf(`
		SELECT
			rj.id, rj.kind, rj.queue, rj.state, rj.priority, rj.attempt, rj.max_attempts,
			COALESCE(sj.created_at, 0), rj.created_at, rj.attempted_at, rj.finalized_at,
			COALESCE(sj.paper_id, ''), COALESCE(sj.doc_key, ''), COALESCE(sj.dedupe_key, ''),
			COALESCE(sj.error_class, ''), COALESCE(sj.skip_reason, ''),
			json(rj.errors), json(rj.metadata),
			COALESCE(json_extract(json(rj.args), '$.private'), 0)
		FROM river_job rj
		LEFT JOIN sched_jobs sj ON sj.river_job_id = rj.id
		%s
		%s
		LIMIT ? OFFSET ?
	`, where, orderBy)

	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("sched: list jobs: %w", err)
	}
	defer rows.Close()

	var out []JobView
	for rows.Next() {
		var (
			v         JobView
			sjCreated int64
			created   string
			attempted sql.NullString
			finalized sql.NullString
			errsRaw   sql.NullString
			metaRaw   sql.NullString
			privFlag  int
		)
		if err := rows.Scan(
			&v.ID, &v.Kind, &v.Queue, &v.State, &v.Priority, &v.Attempt, &v.MaxAttempts,
			&sjCreated, &created, &attempted, &finalized,
			&v.PaperID, &v.DocKey, &v.DedupeKey, &v.ErrorClass, &v.SkipReason,
			&errsRaw, &metaRaw, &privFlag,
		); err != nil {
			return nil, fmt.Errorf("sched: scan job row: %w", err)
		}
		v.IsPrivate = privFlag != 0
		v.CreatedAt = sjCreated
		if v.CreatedAt <= 0 {
			v.CreatedAt = parseSQLiteTimestamp(created)
		}
		if attempted.Valid {
			ts := parseSQLiteTimestamp(attempted.String)
			v.AttemptedAt = &ts
		}
		if finalized.Valid {
			ts := parseSQLiteTimestamp(finalized.String)
			v.FinalizedAt = &ts
		}
		if errsRaw.Valid {
			v.LastError = extractLastErrorFromJSON(errsRaw.String)
		}
		if metaRaw.Valid {
			v.Progress = extractProgressFromMetadata([]byte(metaRaw.String))
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sched: iterate jobs: %w", err)
	}
	return out, nil
}

// Stats returns aggregate job counts across River states.
func (s *Scheduler) Stats(ctx context.Context) (Stats, error) {
	return s.StatsFiltered(ctx, StatsFilter{})
}

// StatsFiltered returns aggregate job counts visible under filter.
func (s *Scheduler) StatsFiltered(ctx context.Context, filter StatsFilter) (Stats, error) {
	if s == nil {
		return Stats{}, errors.New("sched: scheduler is nil")
	}
	var conds []string
	var args []any
	if vis := VisibilityJobClause(filter.ExcludePrivate, filter.ExcludeTrash); vis != "" {
		conds = append(conds, vis)
	}
	if len(filter.Kinds) > 0 {
		conds = append(conds, "rj.kind IN ("+strings.Repeat("?,", len(filter.Kinds)-1)+"?)")
		for _, k := range filter.Kinds {
			args = append(args, k)
		}
	}
	q := `
		SELECT rj.state, COALESCE(sj.error_class, ''), COUNT(*)
		FROM river_job rj
		LEFT JOIN sched_jobs sj ON sj.river_job_id = rj.id`
	if len(conds) > 0 {
		q += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	q += ` GROUP BY rj.state, COALESCE(sj.error_class, '')`
	rows, err := s.reader.QueryContext(ctx, q, args...)
	if err != nil {
		return Stats{}, fmt.Errorf("sched: query stats: %w", err)
	}
	defer rows.Close()

	var st Stats
	for rows.Next() {
		var state, errClass string
		var cnt int
		if err := rows.Scan(&state, &errClass, &cnt); err != nil {
			return Stats{}, fmt.Errorf("sched: scan stats: %w", err)
		}
		st.Total += cnt
		switch rivertype.JobState(state) {
		case rivertype.JobStateAvailable:
			st.Available += cnt
		case rivertype.JobStateRunning:
			st.Running += cnt
		case rivertype.JobStateScheduled:
			st.Scheduled += cnt
		case rivertype.JobStateRetryable:
			st.Retryable += cnt
		case rivertype.JobStatePending:
			st.Pending += cnt
		case rivertype.JobStateCompleted:
			if errClass == string(ClassSkipped) {
				st.Skipped += cnt
			} else {
				st.Completed += cnt
			}
		case rivertype.JobStateCancelled:
			if errClass == string(ClassNeedsUser) || errClass == string(ClassPermanent) {
				st.Discarded += cnt
			} else {
				st.Cancelled += cnt
			}
		case rivertype.JobStateDiscarded:
			st.Discarded += cnt
		}
	}
	if err := rows.Err(); err != nil {
		return Stats{}, fmt.Errorf("sched: iterate stats: %w", err)
	}
	paused, err := s.IsUserPaused(ctx)
	if err != nil {
		return Stats{}, err
	}
	st.Paused = paused
	return st, nil
}

// PruneOrphanedJobs removes sched_jobs rows whose corresponding river_job row
// has been deleted (for instance, by River's built-in JobCleaner).
func (s *Scheduler) PruneOrphanedJobs(ctx context.Context) (int64, error) {
	if s == nil {
		return 0, errors.New("sched: scheduler is nil")
	}
	if s.cfg.ReadOnly {
		return 0, ErrReadOnly
	}
	var deleted int64
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			DELETE FROM sched_jobs
			WHERE NOT EXISTS (SELECT 1 FROM river_job rj WHERE rj.id = sched_jobs.river_job_id)
		`)
		if err != nil {
			return fmt.Errorf("sched: prune orphaned sched_jobs: %w", err)
		}
		deleted, _ = res.RowsAffected()
		return nil
	})
	return deleted, err
}

type pruneOrphanedJobsArgs struct{}

func (pruneOrphanedJobsArgs) Kind() string { return "sched_prune_orphans" }

type pruneOrphanedJobsWorker struct {
	river.WorkerDefaults[pruneOrphanedJobsArgs]
	sched *Scheduler
}

func (w *pruneOrphanedJobsWorker) Work(ctx context.Context, _ *river.Job[pruneOrphanedJobsArgs]) error {
	if w.sched == nil {
		return nil
	}
	w.sched.inFlight.Add(1)
	defer w.sched.inFlight.Add(-1)
	_, err := w.sched.PruneOrphanedJobs(ctx)
	return err
}

func (s *Scheduler) enrichJobViews(ctx context.Context, views []JobView) {
	for i := range views {
		var paperID, docKey, dedupeKey, errClass, skipReason string
		err := s.reader.QueryRowContext(ctx, `
			SELECT paper_id, doc_key, dedupe_key, error_class, skip_reason
			FROM sched_jobs WHERE river_job_id = ?
		`, views[i].ID).Scan(&paperID, &docKey, &dedupeKey, &errClass, &skipReason)
		if err == nil {
			views[i].PaperID = paperID
			views[i].DocKey = docKey
			views[i].DedupeKey = dedupeKey
			views[i].ErrorClass = errClass
			views[i].SkipReason = skipReason
		}
	}
}

func viewFromRiverRow(r *rivertype.JobRow) JobView {
	v := JobView{
		ID:          r.ID,
		Kind:        r.Kind,
		Queue:       r.Queue,
		PaperID:     extractPaperTag(r.Tags),
		State:       string(r.State),
		Priority:    r.Priority,
		Attempt:     r.Attempt,
		MaxAttempts: r.MaxAttempts,
		CreatedAt:   r.CreatedAt.UnixMilli(),
	}
	if r.AttemptedAt != nil {
		ts := r.AttemptedAt.UnixMilli()
		v.AttemptedAt = &ts
	}
	if r.FinalizedAt != nil {
		ts := r.FinalizedAt.UnixMilli()
		v.FinalizedAt = &ts
	}
	if len(r.Errors) > 0 {
		v.LastError = r.Errors[len(r.Errors)-1].Error
	}
	v.IsPrivate = extractPrivateFromArgs(r.EncodedArgs)
	v.Progress = extractProgressFromMetadata(r.Metadata)
	return v
}

func extractPrivateFromArgs(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var env struct {
		Private bool `json:"private"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return false
	}
	return env.Private
}

// UpdateJobProgress persists incremental progress metadata on river_job.metadata
// without altering River's own keys and emits a coalesced progress notification.
func (s *Scheduler) UpdateJobProgress(ctx context.Context, jobID int64, p JobProgress) error {
	if s == nil {
		return errors.New("sched: scheduler is nil")
	}
	if s.cfg.ReadOnly {
		return ErrReadOnly
	}
	if jobID <= 0 {
		return ErrInvalidArgument
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("sched: marshal job progress: %w", err)
	}
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `
			UPDATE river_job
			SET metadata = jsonb_set(
				CASE WHEN typeof(metadata) <> 'text' OR json_valid(metadata) THEN metadata ELSE jsonb('{}') END,
				'$.armari_progress',
				jsonb(?)
			)
			WHERE id = ?
		`, string(raw), jobID)
		return execErr
	}); err != nil {
		return fmt.Errorf("sched: update job %d progress: %w", jobID, err)
	}
	if s.coalescer != nil {
		s.coalescer.Emit(rawProgressEvent{kind: "progress", jobID: jobID})
	}
	return nil
}

func extractProgressFromMetadata(raw []byte) *JobProgress {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return nil
	}
	var env struct {
		Progress *JobProgress `json:"armari_progress"`
	}
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil || env.Progress == nil {
		return nil
	}
	return env.Progress
}

func extractPaperTag(tags []string) string {
	for _, t := range tags {
		if p, ok := strings.CutPrefix(t, "paper-"); ok {
			return p
		}
	}
	return ""
}

func parseSQLiteTimestamp(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().UnixMilli()
		}
	}
	return 0
}

func isSQLiteUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "SQLITE_CONSTRAINT_UNIQUE") ||
		strings.Contains(msg, "SQLITE_CONSTRAINT_PRIMARYKEY")
}

func extractLastErrorFromJSON(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return ""
	}
	var errs []struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(raw), &errs); err != nil || len(errs) == 0 {
		return ""
	}
	return errs[len(errs)-1].Error
}

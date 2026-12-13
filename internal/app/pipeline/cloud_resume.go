package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/signalridge/armari/internal/domain/parse"
	"github.com/signalridge/armari/internal/platform/store"
)

// cloudResumeTTL is how long an unused remote job id is kept. The remote
// services drop their results within days; an older id would only 404.
const cloudResumeTTL = 7 * 24 * time.Hour

// cloudResumeRetry is the pause before a cloud parse whose poll the privacy
// policy denied asks again; no attempt is used.
const cloudResumeRetry = 2 * time.Minute

// cloudResumeStore keeps the remote job ids of cloud parses in cloud_parse_jobs.
type cloudResumeStore struct{ db *store.DB }

func (s cloudResumeStore) LoadRemoteJob(ctx context.Context, engine, fileSHA256 string) (string, bool, error) {
	var id string
	err := s.db.Reader().QueryRowContext(ctx,
		`SELECT remote_id FROM cloud_parse_jobs WHERE engine = ? AND file_sha256 = ? AND created_at >= ?`,
		engine, fileSHA256, time.Now().Add(-cloudResumeTTL).UnixMilli()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("cloud resume: load: %w", err)
	}
	return id, true, nil
}

func (s cloudResumeStore) SaveRemoteJob(ctx context.Context, engine, fileSHA256, id string) error {
	now := time.Now().UnixMilli()
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM cloud_parse_jobs WHERE created_at < ?`, now-cloudResumeTTL.Milliseconds()); err != nil {
			return fmt.Errorf("cloud resume: prune: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO cloud_parse_jobs(engine, file_sha256, remote_id, created_at) VALUES (?, ?, ?, ?)
			ON CONFLICT(engine, file_sha256) DO UPDATE SET remote_id = excluded.remote_id, created_at = excluded.created_at`,
			engine, fileSHA256, id, now); err != nil {
			return fmt.Errorf("cloud resume: save: %w", err)
		}
		return nil
	})
}

func (s cloudResumeStore) ClearRemoteJob(ctx context.Context, engine, fileSHA256 string) error {
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM cloud_parse_jobs WHERE engine = ? AND file_sha256 = ?`, engine, fileSHA256)
		if err != nil {
			return fmt.Errorf("cloud resume: clear: %w", err)
		}
		return nil
	})
}

// resumeStore returns the store for cloud parses, nil when there is no database.
func (d Deps) resumeStore() parse.CloudResumeStore {
	if d.DB == nil {
		return nil
	}
	return cloudResumeStore{db: d.DB}
}

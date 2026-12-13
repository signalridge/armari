package device

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

const (
	// DefaultAuditRetention is the retention period for audit log entries (90 days, M-R-24).
	DefaultAuditRetention = 90 * 24 * time.Hour
	// DefaultAuthFailureAddrRetention is the retention period for auth-failure source addresses (7 days, M-R-24).
	DefaultAuthFailureAddrRetention = 7 * 24 * time.Hour
	// periodicPruneInterval throttles opportunistic audit/auth-state pruning.
	periodicPruneInterval = time.Hour
)

// AuditEntry represents a privacy-safe audit log record in device.db (M-R-24).
// It intentionally excludes queries, paper titles, body text, object IDs, machine paths, and tokens.
type AuditEntry struct {
	ID          string `json:"id"`
	CreatedAt   int64  `json:"createdAt"`
	LibraryID   string `json:"libraryId,omitempty"`
	Subject     string `json:"subject,omitempty"`
	TokenID     string `json:"tokenId,omitempty"`
	ClientID    string `json:"clientId,omitempty"`
	OpName      string `json:"opName"`
	OutcomeCode string `json:"outcomeCode"`
	DurationMs  int64  `json:"durationMs"`
	RequestID   string `json:"requestId,omitempty"`
	AuthFailed  bool   `json:"authFailed,omitempty"`
	SourceAddr  string `json:"sourceAddr,omitempty"` // populated only on AuthFailed; cleared after 7 days
}

// AuditFilter narrows QueryAuditLogs results.
type AuditFilter struct {
	LibraryID  string
	AuthFailed *bool
	Limit      int
}

// PruneResult summarizes rows removed or scrubbed by PruneAuditLogs.
type PruneResult struct {
	DeletedEntries     int64
	ScrubbedSourceAddr int64
}

// RecordAudit writes an audit entry into device.db. SourceAddr is stripped unless AuthFailed is true.
func (s *Store) RecordAudit(ctx context.Context, entry AuditEntry) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	if entry.DurationMs < 0 {
		return fmt.Errorf("%w: negative duration_ms", ErrInvalidArgument)
	}
	id := strings.TrimSpace(entry.ID)
	if id == "" {
		var err error
		id, err = newID()
		if err != nil {
			return err
		}
	}
	createdAt := entry.CreatedAt
	if createdAt <= 0 {
		createdAt = s.nowMs()
	}

	authFailedInt := 0
	var sourceAddr sql.NullString
	if entry.AuthFailed {
		authFailedInt = 1
		if addr := strings.TrimSpace(entry.SourceAddr); addr != "" {
			sourceAddr = sql.NullString{String: addr, Valid: true}
		}
	}

	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO audit_logs(
			   id, created_at, library_id, subject, token_id, client_id,
			   op_name, outcome_code, duration_ms, request_id, auth_failed, source_addr
			 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id,
			createdAt,
			strings.TrimSpace(entry.LibraryID),
			strings.TrimSpace(entry.Subject),
			strings.TrimSpace(entry.TokenID),
			strings.TrimSpace(entry.ClientID),
			strings.TrimSpace(entry.OpName),
			strings.TrimSpace(entry.OutcomeCode),
			entry.DurationMs,
			strings.TrimSpace(entry.RequestID),
			authFailedInt,
			sourceAddr,
		); err != nil {
			return fmt.Errorf("device: insert audit log: %w", err)
		}
		return nil
	})
	if err == nil {
		s.maybePruneExpired(ctx)
	}
	return err
}

// maybePruneExpired opportunistically runs PruneExpiredAuthState at most once per
// periodicPruneInterval so M-R-24 retention and expired auth cleanup stay enforced
// in long-running daemons without per-request write overhead.
func (s *Store) maybePruneExpired(ctx context.Context) {
	if s.requireWritable() != nil {
		return
	}
	nowMs := s.nowMs()
	prev := s.lastPruneMs.Load()
	if prev != 0 && nowMs-prev < periodicPruneInterval.Milliseconds() {
		return
	}
	if s.lastPruneMs.CompareAndSwap(prev, nowMs) {
		_, _ = s.PruneExpiredAuthState(ctx)
	}
}

// PruneExpiredAuthState enforces M-R-24 audit retention (90d entries, 7d failure
// source_addr) and removes expired single-use auth codes, expired bootstrap links,
// and expired/revoked owner sessions.
func (s *Store) PruneExpiredAuthState(ctx context.Context) (PruneResult, error) {
	if err := s.requireWritable(); err != nil {
		return PruneResult{}, err
	}
	now := s.now()
	nowMs := now.UnixMilli()
	s.lastPruneMs.Store(nowMs)

	res, err := s.PruneAuditLogsAt(ctx, now)
	if err != nil {
		return PruneResult{}, err
	}
	_ = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		_, _ = tx.ExecContext(ctx, `DELETE FROM oauth_auth_codes WHERE expires_at < ?`, nowMs)
		_, _ = tx.ExecContext(ctx, `DELETE FROM owner_sessions WHERE expires_at < ? OR (revoked_at IS NOT NULL AND revoked_at < ?)`, nowMs, nowMs-24*time.Hour.Milliseconds())
		_, _ = tx.ExecContext(ctx, `DELETE FROM bootstrap_links WHERE expires_at < ? OR (used_at IS NOT NULL AND used_at < ?)`, nowMs, nowMs-24*time.Hour.Milliseconds())
		return nil
	})
	return res, nil
}

// PruneAuditLogs enforces M-R-24 retention at the store's current clock:
//   - deletes audit log entries older than 90 days
//   - scrubs source_addr on auth-failure entries older than 7 days
func (s *Store) PruneAuditLogs(ctx context.Context) (PruneResult, error) {
	if err := s.requireWritable(); err != nil {
		return PruneResult{}, err
	}
	return s.PruneAuditLogsAt(ctx, s.now())
}

// PruneAuditLogsAt enforces M-R-24 retention relative to now.
func (s *Store) PruneAuditLogsAt(ctx context.Context, now time.Time) (PruneResult, error) {
	if err := s.requireWritable(); err != nil {
		return PruneResult{}, err
	}
	nowMs := now.UnixMilli()
	entryCutoff := nowMs - DefaultAuditRetention.Milliseconds()
	addrCutoff := nowMs - DefaultAuthFailureAddrRetention.Milliseconds()

	var res PruneResult
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		delRes, err := tx.ExecContext(ctx, `DELETE FROM audit_logs WHERE created_at < ?`, entryCutoff)
		if err != nil {
			return fmt.Errorf("device: delete expired audit logs: %w", err)
		}
		res.DeletedEntries, err = delRes.RowsAffected()
		if err != nil {
			return fmt.Errorf("device: deleted audit rows: %w", err)
		}

		scrubRes, err := tx.ExecContext(
			ctx,
			`UPDATE audit_logs SET source_addr = NULL WHERE created_at < ? AND source_addr IS NOT NULL`,
			addrCutoff,
		)
		if err != nil {
			return fmt.Errorf("device: scrub expired source_addr: %w", err)
		}
		res.ScrubbedSourceAddr, err = scrubRes.RowsAffected()
		if err != nil {
			return fmt.Errorf("device: scrubbed source_addr rows: %w", err)
		}
		return nil
	})
	if err != nil {
		return PruneResult{}, err
	}
	return res, nil
}

// QueryAuditLogs lists recent audit log entries matching filter.
func (s *Store) QueryAuditLogs(ctx context.Context, filter AuditFilter) ([]AuditEntry, error) {
	if err := s.requireReadable(); err != nil {
		return nil, err
	}
	s.maybePruneExpired(ctx)
	var conds []string
	var args []any
	if libID := strings.TrimSpace(filter.LibraryID); libID != "" {
		conds = append(conds, "library_id = ?")
		args = append(args, libID)
	}
	if filter.AuthFailed != nil {
		v := 0
		if *filter.AuthFailed {
			v = 1
		}
		conds = append(conds, "auth_failed = ?")
		args = append(args, v)
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 200
	}

	query := `SELECT id, created_at, library_id, subject, token_id, client_id,
	                 op_name, outcome_code, duration_ms, request_id, auth_failed, source_addr
	          FROM audit_logs`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY created_at DESC, id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("device: query audit logs: %w", err)
	}
	defer rows.Close()

	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var authInt int
		var srcAddr sql.NullString
		if err := rows.Scan(
			&e.ID, &e.CreatedAt, &e.LibraryID, &e.Subject, &e.TokenID, &e.ClientID,
			&e.OpName, &e.OutcomeCode, &e.DurationMs, &e.RequestID, &authInt, &srcAddr,
		); err != nil {
			return nil, fmt.Errorf("device: scan audit log: %w", err)
		}
		e.AuthFailed = authInt != 0
		if srcAddr.Valid {
			e.SourceAddr = srcAddr.String
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("device: iterate audit logs: %w", err)
	}
	return out, nil
}

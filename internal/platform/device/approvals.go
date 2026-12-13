package device

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/signalridge/armari/internal/platform/netutil"
)

// Outbound purpose identifiers (M-C-20).
const (
	PurposeParse      = "parse"
	PurposeEmbed      = "embed"
	PurposeRerank     = "rerank"
	PurposeLLM        = "llm"
	PurposeMetadata   = "metadata"
	PurposeDiscover   = "discover"
	PurposeFeed       = "feed"
	PurposeGraph      = "graph"
	PurposeOAPDF      = "oa_pdf"
	PurposeSiteScrape = "site_scrape"
	PurposeSync       = "sync"
)

// OutboundApproval records an explicit per-library, per-purpose, per-origin
// permission to transmit data to an external service (M-C-20).
type OutboundApproval struct {
	ID               string `json:"id"`
	LibraryID        string `json:"libraryId"`
	Purpose          string `json:"purpose"`
	NormalizedOrigin string `json:"normalizedOrigin"`
	CreatedAt        int64  `json:"createdAt"`
	RevokedAt        *int64 `json:"revokedAt,omitempty"`
}

// NormalizeOrigin canonicalizes rawURL into "scheme://host:port" (lowercased,
// explicit default port 80/443, bracketed IPv6, no userinfo) via netutil so
// privacy checks and persisted outbound approvals agree on origin boundaries.
func NormalizeOrigin(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty URL", ErrInvalidArgument)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: parse URL %q: %v", ErrInvalidArgument, rawURL, err)
	}
	origin, err := netutil.NormalizeApprovalOrigin(u)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	return origin, nil
}

// ApproveOutbound grants (or returns an existing active) outbound approval for
// (libraryID, purpose, normalizedOrigin) and bumps policy_revision when newly created.
func (s *Store) ApproveOutbound(ctx context.Context, libraryID, purpose, rawURL string) (OutboundApproval, error) {
	if err := s.requireWritable(); err != nil {
		return OutboundApproval{}, err
	}
	libID := strings.TrimSpace(libraryID)
	purp := normalizePurpose(purpose)
	if libID == "" || purp == "" {
		return OutboundApproval{}, fmt.Errorf("%w: libraryID and purpose are required", ErrInvalidArgument)
	}
	origin, err := NormalizeOrigin(rawURL)
	if err != nil {
		return OutboundApproval{}, err
	}

	var out OutboundApproval
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(
			ctx,
			`SELECT id, library_id, purpose, normalized_origin, created_at, revoked_at
			 FROM outbound_approvals
			 WHERE library_id = ? AND purpose = ? AND normalized_origin = ? AND revoked_at IS NULL`,
			libID, purp, origin,
		)
		existing, scanErr := scanApproval(row)
		if scanErr == nil {
			out = existing
			return nil
		}
		if !errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("device: check existing approval: %w", scanErr)
		}

		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM library_bindings WHERE id = ?`, libID).Scan(&exists); err != nil {
			return fmt.Errorf("device: check library %q: %w", libID, err)
		}
		if exists == 0 {
			return fmt.Errorf("%w: library %q", ErrNotFound, libID)
		}

		id, err := newID()
		if err != nil {
			return err
		}
		now := s.nowMs()
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO outbound_approvals(id, library_id, purpose, normalized_origin, created_at)
			 VALUES (?, ?, ?, ?, ?)`,
			id, libID, purp, origin, now,
		); err != nil {
			return fmt.Errorf("device: insert outbound approval: %w", err)
		}
		if _, err := bumpPolicyRevisionTx(ctx, tx); err != nil {
			return err
		}
		out = OutboundApproval{
			ID:               id,
			LibraryID:        libID,
			Purpose:          purp,
			NormalizedOrigin: origin,
			CreatedAt:        now,
		}
		return nil
	})
	if err != nil {
		return OutboundApproval{}, err
	}
	return out, nil
}

// IsOutboundApproved reports whether (libraryID, purpose, rawURL's normalized origin)
// currently has an active, unrevoked approval.
func (s *Store) IsOutboundApproved(ctx context.Context, libraryID, purpose, rawURL string) (bool, error) {
	if err := s.requireReadable(); err != nil {
		return false, err
	}
	libID := strings.TrimSpace(libraryID)
	purp := normalizePurpose(purpose)
	if libID == "" || purp == "" {
		return false, fmt.Errorf("%w: libraryID and purpose are required", ErrInvalidArgument)
	}
	origin, err := NormalizeOrigin(rawURL)
	if err != nil {
		return false, err
	}
	var count int
	if err := s.db.Reader().QueryRowContext(
		ctx,
		`SELECT count(*) FROM outbound_approvals
		 WHERE library_id = ? AND purpose = ? AND normalized_origin = ? AND revoked_at IS NULL`,
		libID, purp, origin,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("device: check outbound approval: %w", err)
	}
	return count > 0, nil
}

// ListOutboundApprovals lists approvals for libraryID (or all libraries if libraryID == "").
func (s *Store) ListOutboundApprovals(ctx context.Context, libraryID string, includeRevoked bool) ([]OutboundApproval, error) {
	if err := s.requireReadable(); err != nil {
		return nil, err
	}
	var conds []string
	var args []any
	if libID := strings.TrimSpace(libraryID); libID != "" {
		conds = append(conds, "library_id = ?")
		args = append(args, libID)
	}
	if !includeRevoked {
		conds = append(conds, "revoked_at IS NULL")
	}
	query := `SELECT id, library_id, purpose, normalized_origin, created_at, revoked_at FROM outbound_approvals`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY created_at ASC, id ASC"

	rows, err := s.db.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("device: list outbound approvals: %w", err)
	}
	defer rows.Close()

	var out []OutboundApproval
	for rows.Next() {
		a, err := scanApproval(rows)
		if err != nil {
			return nil, fmt.Errorf("device: scan outbound approval: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("device: iterate outbound approvals: %w", err)
	}
	return out, nil
}

// RevokeOutboundApproval revokes a single approval by ID and bumps policy_revision.
func (s *Store) RevokeOutboundApproval(ctx context.Context, approvalID string) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	id := strings.TrimSpace(approvalID)
	if id == "" {
		return fmt.Errorf("%w: approvalID is required", ErrInvalidArgument)
	}
	now := s.nowMs()
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE outbound_approvals SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`,
			now, id,
		)
		if err != nil {
			return fmt.Errorf("device: revoke outbound approval: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("device: rows affected: %w", err)
		}
		if n == 0 {
			var exists int
			if qErr := tx.QueryRowContext(ctx, `SELECT count(*) FROM outbound_approvals WHERE id = ?`, id).Scan(&exists); qErr == nil && exists > 0 {
				return nil // already revoked
			}
			return ErrNotFound
		}
		_, err = bumpPolicyRevisionTx(ctx, tx)
		return err
	})
}

// RevokeOutboundByTarget revokes the active approval matching (libraryID, purpose, rawURL),
// returning true if an active approval was revoked.
func (s *Store) RevokeOutboundByTarget(ctx context.Context, libraryID, purpose, rawURL string) (bool, error) {
	if err := s.requireWritable(); err != nil {
		return false, err
	}
	libID := strings.TrimSpace(libraryID)
	purp := normalizePurpose(purpose)
	if libID == "" || purp == "" {
		return false, fmt.Errorf("%w: libraryID and purpose are required", ErrInvalidArgument)
	}
	origin, err := NormalizeOrigin(rawURL)
	if err != nil {
		return false, err
	}
	now := s.nowMs()
	var revoked bool
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE outbound_approvals
			 SET revoked_at = ?
			 WHERE library_id = ? AND purpose = ? AND normalized_origin = ? AND revoked_at IS NULL`,
			now, libID, purp, origin,
		)
		if err != nil {
			return fmt.Errorf("device: revoke outbound approval by target: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("device: rows affected: %w", err)
		}
		if n > 0 {
			revoked = true
			if _, err := bumpPolicyRevisionTx(ctx, tx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return revoked, nil
}

// DenyOutbound records that (libraryID, purpose, rawURL's origin) is denied, in
// one transaction. An active approval is revoked in place; with no row at all a
// row that is already revoked (revoked_at = created_at) is inserted so the
// denial is visible and, for mode-gated flows, blocks the origin; an origin
// whose newest record is already revoked is left alone. It never creates an
// active row, so there is no moment at which the origin is approved. It
// returns true when it changed anything and bumps policy_revision then.
func (s *Store) DenyOutbound(ctx context.Context, libraryID, purpose, rawURL string) (bool, error) {
	if err := s.requireWritable(); err != nil {
		return false, err
	}
	libID := strings.TrimSpace(libraryID)
	purp := normalizePurpose(purpose)
	if libID == "" || purp == "" {
		return false, fmt.Errorf("%w: libraryID and purpose are required", ErrInvalidArgument)
	}
	origin, err := NormalizeOrigin(rawURL)
	if err != nil {
		return false, err
	}
	var changed bool
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		now := s.nowMs()
		res, err := tx.ExecContext(
			ctx,
			`UPDATE outbound_approvals SET revoked_at = ?
			 WHERE library_id = ? AND purpose = ? AND normalized_origin = ? AND revoked_at IS NULL`,
			now, libID, purp, origin,
		)
		if err != nil {
			return fmt.Errorf("device: deny outbound approval: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("device: rows affected: %w", err)
		}
		if n == 0 {
			var any int
			if err := tx.QueryRowContext(
				ctx,
				`SELECT count(*) FROM outbound_approvals WHERE library_id = ? AND purpose = ? AND normalized_origin = ?`,
				libID, purp, origin,
			).Scan(&any); err != nil {
				return fmt.Errorf("device: check existing approval: %w", err)
			}
			if any > 0 {
				return nil // already denied
			}
			var exists int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM library_bindings WHERE id = ?`, libID).Scan(&exists); err != nil {
				return fmt.Errorf("device: check library %q: %w", libID, err)
			}
			if exists == 0 {
				return fmt.Errorf("%w: library %q", ErrNotFound, libID)
			}
			id, err := newID()
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO outbound_approvals(id, library_id, purpose, normalized_origin, created_at, revoked_at)
				 VALUES (?, ?, ?, ?, ?, ?)`,
				id, libID, purp, origin, now, now,
			); err != nil {
				return fmt.Errorf("device: insert denied approval: %w", err)
			}
		}
		changed = true
		_, err = bumpPolicyRevisionTx(ctx, tx)
		return err
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

func normalizePurpose(purpose string) string {
	return strings.ToLower(strings.TrimSpace(purpose))
}

func scanApproval(s rowScanner) (OutboundApproval, error) {
	var a OutboundApproval
	var revoked sql.NullInt64
	if err := s.Scan(&a.ID, &a.LibraryID, &a.Purpose, &a.NormalizedOrigin, &a.CreatedAt, &revoked); err != nil {
		return OutboundApproval{}, err
	}
	if revoked.Valid {
		v := revoked.Int64
		a.RevokedAt = &v
	}
	return a, nil
}

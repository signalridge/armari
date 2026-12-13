package device

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultBootstrapTTL is the default lifetime for a one-time bootstrap link (M-R-21).
	DefaultBootstrapTTL = 15 * time.Minute
	// MaxBootstrapTTL is the maximum lifetime for a one-time bootstrap link.
	MaxBootstrapTTL = 24 * time.Hour
)

// PasskeyRecord stores metadata and serialized WebAuthn credential data for an
// owner passkey bound to a specific owner credential hash (M-R-21).
type PasskeyRecord struct {
	ID             string `json:"id"`
	CredentialID   string `json:"credentialId"`
	OwnerCredHash  string `json:"ownerCredHash"`
	Label          string `json:"label,omitempty"`
	CredentialJSON []byte `json:"-"`
	CreatedAt      int64  `json:"createdAt"`
	LastUsedAt     *int64 `json:"lastUsedAt,omitempty"`
	RevokedAt      *int64 `json:"revokedAt,omitempty"`
}

// StorePasskeyInput configures StorePasskey.
type StorePasskeyInput struct {
	CredentialID   string
	OwnerCredHash  string
	Label          string
	CredentialJSON []byte
}

// OwnerSessionRecord describes a persisted hashed owner Web UI / OAuth consent session (M-R-25).
type OwnerSessionRecord struct {
	ID            string `json:"id"`
	OwnerCredHash string `json:"ownerCredHash"`
	PasskeyID     string `json:"passkeyId,omitempty"`
	CreatedAt     int64  `json:"createdAt"`
	ExpiresAt     int64  `json:"expiresAt"`
	LastUsedAt    *int64 `json:"lastUsedAt,omitempty"`
	RevokedAt     *int64 `json:"revokedAt,omitempty"`
}

// BootstrapLinkRecord describes a locally-issued one-time link for initial owner
// login and passkey enrollment (M-R-21).
type BootstrapLinkRecord struct {
	ID            string `json:"id"`
	OwnerCredHash string `json:"-"`
	Label         string `json:"label,omitempty"`
	CreatedAt     int64  `json:"createdAt"`
	ExpiresAt     int64  `json:"expiresAt"`
	UsedAt        *int64 `json:"usedAt,omitempty"`
}

// IssuedBootstrapLink pairs non-secret metadata with the one-time token and path.
type IssuedBootstrapLink struct {
	Record BootstrapLinkRecord
	Token  string
	Path   string
}

// OwnerCredentialHash returns the current SHA-256 hex digest of the bound owner
// credential, or "" if not yet initialized.
func (s *Store) OwnerCredentialHash(ctx context.Context) (string, error) {
	if err := s.requireReadable(); err != nil {
		return "", err
	}
	return readOwnerCredHash(ctx, s.db.Reader())
}

func readOwnerCredHash(ctx context.Context, q singleRowQuerier) (string, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaKeyOwnerCredHash).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("device: read owner credential hash: %w", err)
	}
	return strings.TrimSpace(raw), nil
}

// SetOwnerCredentialHash atomically rotates the bound owner credential hash,
// invalidating all passkeys and owner sessions bound to any previous credential
// hash and bumping policy_revision (M-R-21).
func (s *Store) SetOwnerCredentialHash(ctx context.Context, credHash string) (int64, error) {
	if err := s.requireWritable(); err != nil {
		return 0, err
	}
	norm, err := validateSHA256Hex(credHash)
	if err != nil {
		return 0, fmt.Errorf("%w: owner_cred_hash: %v", ErrInvalidArgument, err)
	}
	now := s.nowMs()
	var nextRev int64
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		prev, err := readOwnerCredHash(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO meta(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			metaKeyOwnerCredHash, norm,
		); err != nil {
			return fmt.Errorf("device: set owner credential hash: %w", err)
		}
		if prev != norm {
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE passkeys SET revoked_at = ? WHERE revoked_at IS NULL AND owner_cred_hash <> ?`,
				now, norm,
			); err != nil {
				return fmt.Errorf("device: revoke stale passkeys: %w", err)
			}
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE owner_sessions SET revoked_at = ? WHERE revoked_at IS NULL AND owner_cred_hash <> ?`,
				now, norm,
			); err != nil {
				return fmt.Errorf("device: revoke stale owner sessions: %w", err)
			}
			// OAuth grants were approved by sessions of the old credential (M-R-21):
			// revoke every OAuth access and refresh token with it.
			if err := revokeAllOAuthTokensTx(ctx, tx, now, "owner_credential_rotated"); err != nil {
				return err
			}
			// Invalidate unused bootstrap links bound to any previous or empty owner credential.
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE bootstrap_links SET used_at = ? WHERE used_at IS NULL AND owner_cred_hash <> ?`,
				now, norm,
			); err != nil {
				return fmt.Errorf("device: invalidate stale bootstrap links: %w", err)
			}
		}
		rev, err := bumpPolicyRevisionTx(ctx, tx)
		if err != nil {
			return err
		}
		nextRev = rev
		return nil
	})
	return nextRev, err
}

// StorePasskey persists a new WebAuthn passkey bound to the current owner credential hash.
func (s *Store) StorePasskey(ctx context.Context, in StorePasskeyInput) (PasskeyRecord, error) {
	if err := s.requireWritable(); err != nil {
		return PasskeyRecord{}, err
	}
	credID := strings.TrimSpace(in.CredentialID)
	if credID == "" {
		return PasskeyRecord{}, fmt.Errorf("%w: credential_id is required", ErrInvalidArgument)
	}
	ownerHash, err := validateSHA256Hex(in.OwnerCredHash)
	if err != nil {
		return PasskeyRecord{}, fmt.Errorf("%w: owner_cred_hash: %v", ErrInvalidArgument, err)
	}
	if len(in.CredentialJSON) == 0 || !json.Valid(in.CredentialJSON) {
		return PasskeyRecord{}, fmt.Errorf("%w: credential_json must be valid JSON", ErrInvalidArgument)
	}
	id, err := newID()
	if err != nil {
		return PasskeyRecord{}, err
	}
	now := s.nowMs()
	label := strings.TrimSpace(in.Label)

	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		curHash, err := readOwnerCredHash(ctx, tx)
		if err != nil {
			return err
		}
		if curHash == "" {
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO meta(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
				metaKeyOwnerCredHash, ownerHash,
			); err != nil {
				return fmt.Errorf("device: initialize owner credential hash: %w", err)
			}
		} else if curHash != ownerHash {
			return ErrOwnerCredentialChanged
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO passkeys(id, credential_id, owner_cred_hash, label, credential_json, created_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			id, credID, ownerHash, label, string(in.CredentialJSON), now,
		); err != nil {
			if isSQLiteConstraint(err) {
				return fmt.Errorf("%w: %v", ErrAlreadyExists, err)
			}
			return fmt.Errorf("device: insert passkey: %w", err)
		}
		return nil
	})
	if err != nil {
		return PasskeyRecord{}, err
	}

	copied := append([]byte(nil), in.CredentialJSON...)
	return PasskeyRecord{
		ID:             id,
		CredentialID:   credID,
		OwnerCredHash:  ownerHash,
		Label:          label,
		CredentialJSON: copied,
		CreatedAt:      now,
	}, nil
}

// ListPasskeys lists passkeys. When includeRevoked is false, only active passkeys
// matching the current owner credential hash are returned.
func (s *Store) ListPasskeys(ctx context.Context, includeRevoked bool) ([]PasskeyRecord, error) {
	if err := s.requireReadable(); err != nil {
		return nil, err
	}
	curHash, err := readOwnerCredHash(ctx, s.db.Reader())
	if err != nil {
		return nil, err
	}
	query := `SELECT id, credential_id, owner_cred_hash, label, credential_json, created_at, last_used_at, revoked_at
	          FROM passkeys`
	var args []any
	if !includeRevoked {
		if curHash == "" {
			return nil, nil
		}
		query += ` WHERE revoked_at IS NULL AND owner_cred_hash = ?`
		args = append(args, curHash)
	}
	query += ` ORDER BY created_at ASC, id ASC`

	rows, err := s.db.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("device: list passkeys: %w", err)
	}
	defer rows.Close()

	var out []PasskeyRecord
	for rows.Next() {
		rec, err := scanPasskeyRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("device: scan passkey: %w", err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("device: iterate passkeys: %w", err)
	}
	return out, nil
}

// GetPasskeyByCredentialID returns an active passkey matching credentialID and the
// current owner credential hash.
func (s *Store) GetPasskeyByCredentialID(ctx context.Context, credentialID string) (PasskeyRecord, error) {
	if err := s.requireReadable(); err != nil {
		return PasskeyRecord{}, err
	}
	credID := strings.TrimSpace(credentialID)
	if credID == "" {
		return PasskeyRecord{}, fmt.Errorf("%w: credential_id is required", ErrInvalidArgument)
	}
	row := s.db.Reader().QueryRowContext(
		ctx,
		`SELECT id, credential_id, owner_cred_hash, label, credential_json, created_at, last_used_at, revoked_at
		 FROM passkeys WHERE credential_id = ?`,
		credID,
	)
	rec, err := scanPasskeyRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return PasskeyRecord{}, ErrNotFound
	}
	if err != nil {
		return PasskeyRecord{}, fmt.Errorf("device: get passkey: %w", err)
	}
	if rec.RevokedAt != nil {
		return PasskeyRecord{}, ErrTokenRevoked
	}
	curHash, err := readOwnerCredHash(ctx, s.db.Reader())
	if err != nil {
		return PasskeyRecord{}, err
	}
	if curHash == "" || rec.OwnerCredHash != curHash {
		return PasskeyRecord{}, ErrOwnerCredentialChanged
	}
	return rec, nil
}

// UpdatePasskeyCredential updates stored WebAuthn credential bytes (e.g. sign count)
// and last_used_at after a successful authentication ceremony.
func (s *Store) UpdatePasskeyCredential(ctx context.Context, id string, credentialJSON []byte) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: passkey id is required", ErrInvalidArgument)
	}
	if len(credentialJSON) == 0 || !json.Valid(credentialJSON) {
		return fmt.Errorf("%w: credential_json must be valid JSON", ErrInvalidArgument)
	}
	now := s.nowMs()
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE passkeys SET credential_json = ?, last_used_at = ? WHERE id = ? AND revoked_at IS NULL`,
			string(credentialJSON), now, id,
		)
		if err != nil {
			return fmt.Errorf("device: update passkey: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// revokeAllOAuthTokensTx revokes every live OAuth access and refresh token.
func revokeAllOAuthTokensTx(ctx context.Context, tx *sql.Tx, now int64, reason string) error {
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE tokens SET revoked_at = ?, revoke_reason = ?
		 WHERE kind IN ('oauth_access','oauth_refresh') AND revoked_at IS NULL`,
		now, reason,
	); err != nil {
		return fmt.Errorf("device: revoke oauth tokens: %w", err)
	}
	// Codes minted just before the revocation must not be redeemable after it.
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_auth_codes WHERE used_at IS NULL`); err != nil {
		return fmt.Errorf("device: drop unused oauth auth codes: %w", err)
	}
	return nil
}

// RevokePasskey revokes passkey id, immediately revokes all owner sessions
// created by that passkey, revokes every OAuth grant, and bumps policy_revision.
func (s *Store) RevokePasskey(ctx context.Context, id string) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: passkey id is required", ErrInvalidArgument)
	}
	now := s.nowMs()
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM passkeys WHERE id = ?`, id).Scan(&exists); err != nil {
			return fmt.Errorf("device: check passkey: %w", err)
		}
		if exists == 0 {
			return ErrNotFound
		}
		res, err := tx.ExecContext(
			ctx,
			`UPDATE passkeys SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`,
			now, id,
		)
		if err != nil {
			return fmt.Errorf("device: revoke passkey: %w", err)
		}
		// Immediately revoke any active owner sessions issued by this passkey.
		sessRes, err := tx.ExecContext(
			ctx,
			`UPDATE owner_sessions SET revoked_at = ? WHERE passkey_id = ? AND revoked_at IS NULL`,
			now, id,
		)
		if err != nil {
			return fmt.Errorf("device: revoke passkey sessions: %w", err)
		}
		n1, _ := res.RowsAffected()
		n2, _ := sessRes.RowsAffected()
		if n1 > 0 {
			// A passkey was compromised or retired: grants approved by owner
			// sessions are no longer trustworthy, so revoke all OAuth grants.
			if err := revokeAllOAuthTokensTx(ctx, tx, now, "passkey_revoked"); err != nil {
				return err
			}
		}
		if n1 > 0 || n2 > 0 {
			if _, err := bumpPolicyRevisionTx(ctx, tx); err != nil {
				return err
			}
		}
		return nil
	})
}

// IssueBootstrapLink is the single canonical implementation for creating a
// locally-issued one-time owner bootstrap link bound to the current owner credential hash.
func (s *Store) IssueBootstrapLink(ctx context.Context, label string, ttl time.Duration, dryRun bool) (IssuedBootstrapLink, error) {
	if err := s.requireReadable(); err != nil {
		return IssuedBootstrapLink{}, err
	}
	if ttl == 0 {
		ttl = DefaultBootstrapTTL
	}
	if ttl < 0 || ttl > MaxBootstrapTTL {
		return IssuedBootstrapLink{}, fmt.Errorf("%w: bootstrap link ttl must be between 1s and %s", ErrInvalidArgument, MaxBootstrapTTL)
	}
	expiresAt := s.now().Add(ttl).UnixMilli()
	if dryRun {
		return IssuedBootstrapLink{
			Record: BootstrapLinkRecord{
				Label:     strings.TrimSpace(label),
				ExpiresAt: expiresAt,
			},
		}, nil
	}
	curHash, err := s.OwnerCredentialHash(ctx)
	if err != nil {
		return IssuedBootstrapLink{}, err
	}
	if curHash == "" {
		seed, err := GenerateOpaqueToken(OwnerSeedPrefix)
		if err != nil {
			return IssuedBootstrapLink{}, err
		}
		if _, err := s.SetOwnerCredentialHash(ctx, HashToken(seed)); err != nil {
			return IssuedBootstrapLink{}, err
		}
	}
	plain, err := GenerateOpaqueToken(BootstrapPrefix)
	if err != nil {
		return IssuedBootstrapLink{}, err
	}
	rec, err := s.CreateBootstrapLink(ctx, HashToken(plain), label, expiresAt)
	if err != nil {
		return IssuedBootstrapLink{}, err
	}
	return IssuedBootstrapLink{
		Record: rec,
		Token:  plain,
		Path:   "/auth/bootstrap?token=" + url.QueryEscape(plain),
	}, nil
}

// CreateBootstrapLink stores a single-use bootstrap link token hash bound to the
// current owner credential hash (M-R-21).
func (s *Store) CreateBootstrapLink(ctx context.Context, tokenHash, label string, expiresAt int64) (BootstrapLinkRecord, error) {
	if err := s.requireWritable(); err != nil {
		return BootstrapLinkRecord{}, err
	}
	hash, err := validateSHA256Hex(tokenHash)
	if err != nil {
		return BootstrapLinkRecord{}, err
	}
	now := s.nowMs()
	if expiresAt <= now {
		return BootstrapLinkRecord{}, fmt.Errorf("%w: expires_at must be in the future", ErrInvalidArgument)
	}
	id, err := newID()
	if err != nil {
		return BootstrapLinkRecord{}, err
	}
	cleanLabel := strings.TrimSpace(label)
	var ownerHash string
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		curHash, err := readOwnerCredHash(ctx, tx)
		if err != nil {
			return err
		}
		ownerHash = curHash
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO bootstrap_links(id, token_hash, owner_cred_hash, label, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
			id, hash, ownerHash, cleanLabel, now, expiresAt,
		); err != nil {
			if isSQLiteConstraint(err) {
				return fmt.Errorf("%w: %v", ErrAlreadyExists, err)
			}
			return fmt.Errorf("device: insert bootstrap link: %w", err)
		}
		return nil
	})
	if err != nil {
		return BootstrapLinkRecord{}, err
	}
	return BootstrapLinkRecord{
		ID:            id,
		OwnerCredHash: ownerHash,
		Label:         cleanLabel,
		CreatedAt:     now,
		ExpiresAt:     expiresAt,
	}, nil
}

// ConsumeBootstrapLink atomically consumes a single-use bootstrap link token hash,
// verifying it still matches the current owner credential hash.
func (s *Store) ConsumeBootstrapLink(ctx context.Context, tokenHash string) (BootstrapLinkRecord, error) {
	if err := s.requireWritable(); err != nil {
		return BootstrapLinkRecord{}, err
	}
	hash, err := validateSHA256Hex(tokenHash)
	if err != nil {
		return BootstrapLinkRecord{}, err
	}
	now := s.nowMs()
	var rec BootstrapLinkRecord
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var usedAt sql.NullInt64
		qErr := tx.QueryRowContext(
			ctx,
			`SELECT id, owner_cred_hash, label, created_at, expires_at, used_at FROM bootstrap_links WHERE token_hash = ?`,
			hash,
		).Scan(&rec.ID, &rec.OwnerCredHash, &rec.Label, &rec.CreatedAt, &rec.ExpiresAt, &usedAt)
		if errors.Is(qErr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("device: lookup bootstrap link: %w", qErr)
		}
		if usedAt.Valid {
			return ErrTokenReused
		}
		if now >= rec.ExpiresAt {
			return ErrTokenExpired
		}
		curHash, err := readOwnerCredHash(ctx, tx)
		if err != nil {
			return err
		}
		if curHash != "" && rec.OwnerCredHash != curHash {
			return ErrOwnerCredentialChanged
		}
		res, err := tx.ExecContext(
			ctx,
			`UPDATE bootstrap_links SET used_at = ? WHERE id = ? AND used_at IS NULL`,
			now, rec.ID,
		)
		if err != nil {
			return fmt.Errorf("device: consume bootstrap link: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrTokenReused
		}
		rec.UsedAt = &now
		return nil
	})
	if err != nil {
		return BootstrapLinkRecord{}, err
	}
	return rec, nil
}

// CreateOwnerSession persists a hashed owner session cookie record bound to ownerCredHash (M-R-25).
func (s *Store) CreateOwnerSession(ctx context.Context, sessionHash, ownerCredHash, passkeyID string, expiresAt int64) (OwnerSessionRecord, error) {
	if err := s.requireWritable(); err != nil {
		return OwnerSessionRecord{}, err
	}
	hash, err := validateSHA256Hex(sessionHash)
	if err != nil {
		return OwnerSessionRecord{}, err
	}
	ownerHash, err := validateSHA256Hex(ownerCredHash)
	if err != nil {
		return OwnerSessionRecord{}, fmt.Errorf("%w: owner_cred_hash: %v", ErrInvalidArgument, err)
	}
	now := s.nowMs()
	if expiresAt <= now {
		return OwnerSessionRecord{}, fmt.Errorf("%w: expires_at must be in the future", ErrInvalidArgument)
	}
	id, err := newID()
	if err != nil {
		return OwnerSessionRecord{}, err
	}
	pkID := strings.TrimSpace(passkeyID)
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		curHash, err := readOwnerCredHash(ctx, tx)
		if err != nil {
			return err
		}
		if curHash == "" {
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO meta(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
				metaKeyOwnerCredHash, ownerHash,
			); err != nil {
				return fmt.Errorf("device: initialize owner credential hash: %w", err)
			}
		} else if curHash != ownerHash {
			return ErrOwnerCredentialChanged
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO owner_sessions(id, session_hash, owner_cred_hash, passkey_id, created_at, expires_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			id, hash, ownerHash, pkID, now, expiresAt,
		); err != nil {
			if isSQLiteConstraint(err) {
				return fmt.Errorf("%w: %v", ErrAlreadyExists, err)
			}
			return fmt.Errorf("device: insert owner session: %w", err)
		}
		return nil
	})
	if err != nil {
		return OwnerSessionRecord{}, err
	}
	return OwnerSessionRecord{
		ID:            id,
		OwnerCredHash: ownerHash,
		PasskeyID:     pkID,
		CreatedAt:     now,
		ExpiresAt:     expiresAt,
	}, nil
}

// LookupOwnerSession verifies a hashed session cookie, ensuring it is not revoked,
// not expired, and still matches the current owner credential hash.
func (s *Store) LookupOwnerSession(ctx context.Context, sessionHash string) (OwnerSessionRecord, error) {
	if err := s.requireReadable(); err != nil {
		return OwnerSessionRecord{}, err
	}
	hash, err := validateSHA256Hex(sessionHash)
	if err != nil {
		return OwnerSessionRecord{}, err
	}
	row := s.db.Reader().QueryRowContext(
		ctx,
		`SELECT id, owner_cred_hash, passkey_id, created_at, expires_at, last_used_at, revoked_at
		 FROM owner_sessions WHERE session_hash = ?`,
		hash,
	)
	rec, err := scanOwnerSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return OwnerSessionRecord{}, ErrNotFound
	}
	if err != nil {
		return OwnerSessionRecord{}, fmt.Errorf("device: lookup owner session: %w", err)
	}
	if rec.RevokedAt != nil {
		return OwnerSessionRecord{}, ErrTokenRevoked
	}
	if s.nowMs() >= rec.ExpiresAt {
		return OwnerSessionRecord{}, ErrTokenExpired
	}
	curHash, err := readOwnerCredHash(ctx, s.db.Reader())
	if err != nil {
		return OwnerSessionRecord{}, err
	}
	if curHash == "" || rec.OwnerCredHash != curHash {
		return OwnerSessionRecord{}, ErrOwnerCredentialChanged
	}
	// If this session was created by a passkey, ensure that passkey is still active.
	if rec.PasskeyID != "" {
		var pkRevoked sql.NullInt64
		pErr := s.db.Reader().QueryRowContext(ctx, `SELECT revoked_at FROM passkeys WHERE id = ?`, rec.PasskeyID).Scan(&pkRevoked)
		if errors.Is(pErr, sql.ErrNoRows) || (pErr == nil && pkRevoked.Valid) {
			return OwnerSessionRecord{}, ErrTokenRevoked
		}
		if pErr != nil {
			return OwnerSessionRecord{}, fmt.Errorf("device: verify session passkey: %w", pErr)
		}
	}
	return rec, nil
}

// RotateOwnerSession atomically revokes oldSessionHash (if present) and creates
// a new session record with newSessionHash (M-R-25).
func (s *Store) RotateOwnerSession(ctx context.Context, oldSessionHash, newSessionHash, ownerCredHash, passkeyID string, newExpiresAt int64) (OwnerSessionRecord, error) {
	if err := s.requireWritable(); err != nil {
		return OwnerSessionRecord{}, err
	}
	newHash, err := validateSHA256Hex(newSessionHash)
	if err != nil {
		return OwnerSessionRecord{}, err
	}
	ownerHash, err := validateSHA256Hex(ownerCredHash)
	if err != nil {
		return OwnerSessionRecord{}, fmt.Errorf("%w: owner_cred_hash: %v", ErrInvalidArgument, err)
	}
	now := s.nowMs()
	if newExpiresAt <= now {
		return OwnerSessionRecord{}, fmt.Errorf("%w: expires_at must be in the future", ErrInvalidArgument)
	}
	var oldHash string
	if strings.TrimSpace(oldSessionHash) != "" {
		oldHash, err = validateSHA256Hex(oldSessionHash)
		if err != nil {
			return OwnerSessionRecord{}, err
		}
	}
	id, err := newID()
	if err != nil {
		return OwnerSessionRecord{}, err
	}
	pkID := strings.TrimSpace(passkeyID)
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		curHash, err := readOwnerCredHash(ctx, tx)
		if err != nil {
			return err
		}
		if curHash == "" {
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO meta(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
				metaKeyOwnerCredHash, ownerHash,
			); err != nil {
				return fmt.Errorf("device: initialize owner credential hash: %w", err)
			}
		} else if curHash != ownerHash {
			return ErrOwnerCredentialChanged
		}
		if oldHash != "" {
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE owner_sessions SET revoked_at = ? WHERE session_hash = ? AND revoked_at IS NULL`,
				now, oldHash,
			); err != nil {
				return fmt.Errorf("device: revoke old owner session: %w", err)
			}
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO owner_sessions(id, session_hash, owner_cred_hash, passkey_id, created_at, expires_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			id, newHash, ownerHash, pkID, now, newExpiresAt,
		); err != nil {
			return fmt.Errorf("device: insert rotated owner session: %w", err)
		}
		return nil
	})
	if err != nil {
		return OwnerSessionRecord{}, err
	}
	return OwnerSessionRecord{
		ID:            id,
		OwnerCredHash: ownerHash,
		PasskeyID:     pkID,
		CreatedAt:     now,
		ExpiresAt:     newExpiresAt,
	}, nil
}

// RevokeOwnerSession revokes a single owner session by its SHA-256 hash.
func (s *Store) RevokeOwnerSession(ctx context.Context, sessionHash string) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	hash, err := validateSHA256Hex(sessionHash)
	if err != nil {
		return err
	}
	now := s.nowMs()
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(
			ctx,
			`UPDATE owner_sessions SET revoked_at = ? WHERE session_hash = ? AND revoked_at IS NULL`,
			now, hash,
		)
		return err
	})
}

func scanPasskeyRecord(s rowScanner) (PasskeyRecord, error) {
	var rec PasskeyRecord
	var credRaw string
	var lastUsed, revokedAt sql.NullInt64
	if err := s.Scan(
		&rec.ID,
		&rec.CredentialID,
		&rec.OwnerCredHash,
		&rec.Label,
		&credRaw,
		&rec.CreatedAt,
		&lastUsed,
		&revokedAt,
	); err != nil {
		return PasskeyRecord{}, err
	}
	rec.CredentialJSON = []byte(credRaw)
	if lastUsed.Valid {
		v := lastUsed.Int64
		rec.LastUsedAt = &v
	}
	if revokedAt.Valid {
		v := revokedAt.Int64
		rec.RevokedAt = &v
	}
	return rec, nil
}

func scanOwnerSession(s rowScanner) (OwnerSessionRecord, error) {
	var rec OwnerSessionRecord
	var lastUsed, revokedAt sql.NullInt64
	if err := s.Scan(
		&rec.ID,
		&rec.OwnerCredHash,
		&rec.PasskeyID,
		&rec.CreatedAt,
		&rec.ExpiresAt,
		&lastUsed,
		&revokedAt,
	); err != nil {
		return OwnerSessionRecord{}, err
	}
	if lastUsed.Valid {
		v := lastUsed.Int64
		rec.LastUsedAt = &v
	}
	if revokedAt.Valid {
		v := revokedAt.Int64
		rec.RevokedAt = &v
	}
	return rec, nil
}

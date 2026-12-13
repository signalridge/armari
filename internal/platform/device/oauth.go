package device

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// ValidateOAuthRedirectURI validates an OAuth 2.1 redirect URI (non-empty, no
// fragment, https with host, loopback http, or disallowed-scheme-free custom URI).
func ValidateOAuthRedirectURI(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" || strings.Contains(s, "#") {
		return fmt.Errorf("%w: redirect_uri must be non-empty and must not contain a fragment", ErrInvalidArgument)
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" {
		return fmt.Errorf("%w: invalid redirect_uri", ErrInvalidArgument)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
		if u.Host == "" {
			return fmt.Errorf("%w: https redirect_uri requires host", ErrInvalidArgument)
		}
		return nil
	case "http":
		h := u.Hostname()
		if strings.EqualFold(h, "localhost") {
			return nil
		}
		if ip, err := netip.ParseAddr(h); err == nil && ip.IsLoopback() {
			return nil
		}
		return fmt.Errorf("%w: http redirect_uri is only permitted for loopback addresses", ErrInvalidArgument)
	default:
		if scheme == "javascript" || scheme == "data" || scheme == "vbscript" {
			return fmt.Errorf("%w: disallowed redirect_uri scheme", ErrInvalidArgument)
		}
		return nil
	}
}

// NormalizeOAuthRedirectURIs validates and deduplicates OAuth redirect URIs.
func NormalizeOAuthRedirectURIs(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: at least one redirect_uri is required", ErrInvalidArgument)
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, ruri := range raw {
		trimmed := strings.TrimSpace(ruri)
		if err := ValidateOAuthRedirectURI(trimmed); err != nil {
			return nil, err
		}
		if _, dup := seen[trimmed]; !dup {
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return out, nil
}

// OAuthClientKind distinguishes how an OAuth client was registered (M-R-20).
type OAuthClientKind string

const (
	// OAuthClientPreregistered is a locally pre-registered client.
	OAuthClientPreregistered OAuthClientKind = "preregistered"
	// OAuthClientCIMD is a client resolved from an HTTPS Client ID Metadata Document.
	OAuthClientCIMD OAuthClientKind = "cimd"
	// OAuthClientDCR is a client created via Dynamic Client Registration (off by default).
	OAuthClientDCR OAuthClientKind = "dcr"

	// MaxCachedCIMDClients bounds cached CIMD rows in oauth_clients.
	MaxCachedCIMDClients = 256
	// MaxActiveDCRClients bounds active DCR rows in oauth_clients.
	MaxActiveDCRClients = 64
)

// Valid reports whether k is a recognized OAuthClientKind.
func (k OAuthClientKind) Valid() bool {
	switch k {
	case OAuthClientPreregistered, OAuthClientCIMD, OAuthClientDCR:
		return true
	default:
		return false
	}
}

// OAuthClientRecord describes a registered or cached OAuth 2.1 client in device.db.
type OAuthClientRecord struct {
	ClientID                string          `json:"clientId"`
	Kind                    OAuthClientKind `json:"kind"`
	Name                    string          `json:"name,omitempty"`
	RedirectURIs            []string        `json:"redirectUris"`
	SecretHash              string          `json:"-"`
	TokenEndpointAuthMethod string          `json:"tokenEndpointAuthMethod"`
	GrantTypes              []string        `json:"grantTypes"`
	ResponseTypes           []string        `json:"responseTypes"`
	Scopes                  []string        `json:"scopes,omitempty"`
	MetadataURL             string          `json:"metadataUrl,omitempty"`
	CachedUntil             *int64          `json:"cachedUntil,omitempty"`
	CreatedAt               int64           `json:"createdAt"`
	UpdatedAt               int64           `json:"updatedAt"`
	RevokedAt               *int64          `json:"revokedAt,omitempty"`
}

// OAuthAuthCodeInput configures StoreOAuthAuthCode.
type OAuthAuthCodeInput struct {
	CodeHash            string
	ClientID            string
	LibraryID           string
	RedirectURI         string
	Resource            string
	Scopes              []string
	WantRefresh         bool
	CodeChallenge       string
	CodeChallengeMethod string
	FamilyID            string
	ExpiresAt           int64
}

// OAuthAuthCodeRecord describes a stored single-use OAuth 2.1 authorization code.
type OAuthAuthCodeRecord struct {
	CodeHash            string
	ClientID            string
	LibraryID           string
	RedirectURI         string
	Resource            string
	Scopes              []string
	WantRefresh         bool
	CodeChallenge       string
	CodeChallengeMethod string
	FamilyID            string
	CreatedAt           int64
	ExpiresAt           int64
	UsedAt              *int64
}

type preparedOAuthClient struct {
	clientID    string
	kind        OAuthClientKind
	name        string
	redirJSON   string
	secretHash  string
	authMethod  string
	grantsJSON  string
	respJSON    string
	scopesJSON  string
	metaURL     string
	cachedUntil sql.NullInt64
}

func prepareOAuthClientWrite(in OAuthClientRecord) (preparedOAuthClient, error) {
	clientID := strings.TrimSpace(in.ClientID)
	if clientID == "" {
		return preparedOAuthClient{}, fmt.Errorf("%w: client_id is required", ErrInvalidArgument)
	}
	if !in.Kind.Valid() {
		return preparedOAuthClient{}, fmt.Errorf("%w: invalid oauth client kind %q", ErrInvalidArgument, in.Kind)
	}
	redirects, err := NormalizeOAuthRedirectURIs(in.RedirectURIs)
	if err != nil {
		return preparedOAuthClient{}, err
	}
	authMethod := strings.TrimSpace(in.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = "none"
	}
	switch authMethod {
	case "none", "client_secret_post", "client_secret_basic":
	default:
		return preparedOAuthClient{}, fmt.Errorf("%w: unsupported token_endpoint_auth_method %q", ErrInvalidArgument, authMethod)
	}
	secretHash := strings.TrimSpace(in.SecretHash)
	if secretHash != "" {
		secretHash, err = validateSHA256Hex(secretHash)
		if err != nil {
			return preparedOAuthClient{}, fmt.Errorf("%w: secret_hash: %v", ErrInvalidArgument, err)
		}
	}
	grants := normalizeNonEmptySet(in.GrantTypes)
	if len(grants) == 0 {
		grants = []string{"authorization_code", "refresh_token"}
	}
	respTypes := normalizeNonEmptySet(in.ResponseTypes)
	if len(respTypes) == 0 {
		respTypes = []string{"code"}
	}
	scopes := normalizeNonEmptySet(in.Scopes)

	redirJSON, err := json.Marshal(redirects)
	if err != nil {
		return preparedOAuthClient{}, fmt.Errorf("device: marshal redirect_uris: %w", err)
	}
	grantsJSON, err := json.Marshal(grants)
	if err != nil {
		return preparedOAuthClient{}, fmt.Errorf("device: marshal grant_types: %w", err)
	}
	respJSON, err := json.Marshal(respTypes)
	if err != nil {
		return preparedOAuthClient{}, fmt.Errorf("device: marshal response_types: %w", err)
	}
	scopesJSON, err := json.Marshal(scopes)
	if err != nil {
		return preparedOAuthClient{}, fmt.Errorf("device: marshal scopes: %w", err)
	}

	var cachedUntil sql.NullInt64
	if in.CachedUntil != nil {
		cachedUntil = sql.NullInt64{Int64: *in.CachedUntil, Valid: true}
	}

	return preparedOAuthClient{
		clientID:    clientID,
		kind:        in.Kind,
		name:        strings.TrimSpace(in.Name),
		redirJSON:   string(redirJSON),
		secretHash:  secretHash,
		authMethod:  authMethod,
		grantsJSON:  string(grantsJSON),
		respJSON:    string(respJSON),
		scopesJSON:  string(scopesJSON),
		metaURL:     strings.TrimSpace(in.MetadataURL),
		cachedUntil: cachedUntil,
	}, nil
}

func enforceOAuthClientQuotasTx(ctx context.Context, tx *sql.Tx, kind OAuthClientKind, clientID string, now int64) error {
	// Enforce bounded storage for CIMD cache and DCR clients without ever
	// deleting revoked tombstones or clients with live tokens/auth codes.
	switch kind {
	case OAuthClientCIMD:
		_, _ = tx.ExecContext(ctx,
			`DELETE FROM oauth_clients
			 WHERE kind = 'cimd'
			   AND revoked_at IS NULL
			   AND cached_until IS NOT NULL AND cached_until < ?
			   AND NOT EXISTS (
			     SELECT 1 FROM tokens t
			     WHERE t.client_id = oauth_clients.client_id
			       AND t.revoked_at IS NULL
			       AND t.expires_at > ?
			   )
			   AND NOT EXISTS (
			     SELECT 1 FROM oauth_auth_codes c
			     WHERE c.client_id = oauth_clients.client_id
			       AND c.used_at IS NULL
			       AND c.expires_at > ?
			   )`,
			now, now, now,
		)
		var count int
		if qErr := tx.QueryRowContext(ctx, `SELECT count(*) FROM oauth_clients WHERE kind = 'cimd' AND revoked_at IS NULL AND client_id <> ?`, clientID).Scan(&count); qErr == nil && count >= MaxCachedCIMDClients {
			evict := count - MaxCachedCIMDClients + 1
			res, execErr := tx.ExecContext(ctx,
				`DELETE FROM oauth_clients WHERE client_id IN (
				   SELECT client_id FROM oauth_clients
				   WHERE kind = 'cimd'
				     AND revoked_at IS NULL
				     AND client_id <> ?
				     AND NOT EXISTS (
				       SELECT 1 FROM tokens t
				       WHERE t.client_id = oauth_clients.client_id
				         AND t.revoked_at IS NULL
				         AND t.expires_at > ?
				     )
				     AND NOT EXISTS (
				       SELECT 1 FROM oauth_auth_codes c
				       WHERE c.client_id = oauth_clients.client_id
				         AND c.used_at IS NULL
				         AND c.expires_at > ?
				     )
				   ORDER BY updated_at ASC LIMIT ?
				 )`, clientID, now, now, evict)
			if execErr != nil {
				return fmt.Errorf("device: evict cached CIMD OAuth clients: %w", execErr)
			}
			evicted, rowsErr := res.RowsAffected()
			if rowsErr != nil {
				return fmt.Errorf("device: count evicted CIMD OAuth clients: %w", rowsErr)
			}
			if count-int(evicted) >= MaxCachedCIMDClients {
				return fmt.Errorf("%w: maximum active CIMD OAuth clients (%d) reached", ErrQuotaExceeded, MaxCachedCIMDClients)
			}
		}
	case OAuthClientDCR:
		var count int
		if qErr := tx.QueryRowContext(ctx, `SELECT count(*) FROM oauth_clients WHERE kind = 'dcr' AND revoked_at IS NULL AND client_id <> ?`, clientID).Scan(&count); qErr == nil && count >= MaxActiveDCRClients {
			return fmt.Errorf("%w: maximum dynamic OAuth clients (%d) reached", ErrQuotaExceeded, MaxActiveDCRClients)
		}
	}
	return nil
}

// CreateOAuthClient inserts a new OAuth client record in device.db and returns
// ErrAlreadyExists if client_id already exists (active or revoked).
func (s *Store) CreateOAuthClient(ctx context.Context, in OAuthClientRecord) (OAuthClientRecord, error) {
	if err := s.requireWritable(); err != nil {
		return OAuthClientRecord{}, err
	}
	prep, err := prepareOAuthClientWrite(in)
	if err != nil {
		return OAuthClientRecord{}, err
	}
	now := s.nowMs()
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var exists int
		if qErr := tx.QueryRowContext(ctx, `SELECT count(*) FROM oauth_clients WHERE client_id = ?`, prep.clientID).Scan(&exists); qErr != nil {
			return fmt.Errorf("device: check existing oauth client: %w", qErr)
		}
		if exists > 0 {
			return fmt.Errorf("%w: oauth client %q already exists", ErrAlreadyExists, prep.clientID)
		}
		if err := enforceOAuthClientQuotasTx(ctx, tx, prep.kind, prep.clientID, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO oauth_clients(
			   client_id, kind, name, redirect_uris, secret_hash,
			   token_endpoint_auth_method, grant_types, response_types, scopes,
			   metadata_url, cached_until, created_at, updated_at, revoked_at
			 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)`,
			prep.clientID, string(prep.kind), prep.name, prep.redirJSON, prep.secretHash,
			prep.authMethod, prep.grantsJSON, prep.respJSON, prep.scopesJSON,
			prep.metaURL, prep.cachedUntil, now, now,
		); err != nil {
			return fmt.Errorf("device: create oauth client: %w", err)
		}
		return nil
	})
	if err != nil {
		return OAuthClientRecord{}, err
	}
	return s.GetOAuthClient(ctx, prep.clientID)
}

// UpsertOAuthClient inserts or updates an OAuth client record in device.db without
// ever resurrecting a revoked client record.
func (s *Store) UpsertOAuthClient(ctx context.Context, in OAuthClientRecord) (OAuthClientRecord, error) {
	if err := s.requireWritable(); err != nil {
		return OAuthClientRecord{}, err
	}
	prep, err := prepareOAuthClientWrite(in)
	if err != nil {
		return OAuthClientRecord{}, err
	}
	now := s.nowMs()
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var existingRevoked sql.NullInt64
		if qErr := tx.QueryRowContext(ctx, `SELECT revoked_at FROM oauth_clients WHERE client_id = ?`, prep.clientID).Scan(&existingRevoked); qErr == nil && existingRevoked.Valid {
			return ErrTokenRevoked
		}
		if err := enforceOAuthClientQuotasTx(ctx, tx, prep.kind, prep.clientID, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO oauth_clients(
			   client_id, kind, name, redirect_uris, secret_hash,
			   token_endpoint_auth_method, grant_types, response_types, scopes,
			   metadata_url, cached_until, created_at, updated_at, revoked_at
			 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
			 ON CONFLICT(client_id) DO UPDATE SET
			   kind = excluded.kind,
			   name = excluded.name,
			   redirect_uris = excluded.redirect_uris,
			   secret_hash = excluded.secret_hash,
			   token_endpoint_auth_method = excluded.token_endpoint_auth_method,
			   grant_types = excluded.grant_types,
			   response_types = excluded.response_types,
			   scopes = excluded.scopes,
			   metadata_url = excluded.metadata_url,
			   cached_until = excluded.cached_until,
			   updated_at = excluded.updated_at,
			   revoked_at = oauth_clients.revoked_at`,
			prep.clientID, string(prep.kind), prep.name, prep.redirJSON, prep.secretHash,
			prep.authMethod, prep.grantsJSON, prep.respJSON, prep.scopesJSON,
			prep.metaURL, prep.cachedUntil, now, now,
		); err != nil {
			return fmt.Errorf("device: upsert oauth client: %w", err)
		}
		return nil
	})
	if err != nil {
		return OAuthClientRecord{}, err
	}
	return s.GetOAuthClient(ctx, prep.clientID)
}

// GetOAuthClient returns an OAuth client record by clientID.
func (s *Store) GetOAuthClient(ctx context.Context, clientID string) (OAuthClientRecord, error) {
	if err := s.requireReadable(); err != nil {
		return OAuthClientRecord{}, err
	}
	id := strings.TrimSpace(clientID)
	if id == "" {
		return OAuthClientRecord{}, fmt.Errorf("%w: client_id is required", ErrInvalidArgument)
	}
	row := s.db.Reader().QueryRowContext(
		ctx,
		`SELECT client_id, kind, name, redirect_uris, secret_hash,
		        token_endpoint_auth_method, grant_types, response_types, scopes,
		        metadata_url, cached_until, created_at, updated_at, revoked_at
		 FROM oauth_clients WHERE client_id = ?`,
		id,
	)
	rec, err := scanOAuthClient(row)
	if errors.Is(err, sql.ErrNoRows) {
		return OAuthClientRecord{}, ErrNotFound
	}
	if err != nil {
		return OAuthClientRecord{}, fmt.Errorf("device: get oauth client: %w", err)
	}
	return rec, nil
}

// ListOAuthClients lists registered OAuth clients.
func (s *Store) ListOAuthClients(ctx context.Context, includeRevoked bool) ([]OAuthClientRecord, error) {
	if err := s.requireReadable(); err != nil {
		return nil, err
	}
	query := `SELECT client_id, kind, name, redirect_uris, secret_hash,
	                 token_endpoint_auth_method, grant_types, response_types, scopes,
	                 metadata_url, cached_until, created_at, updated_at, revoked_at
	          FROM oauth_clients`
	if !includeRevoked {
		query += ` WHERE revoked_at IS NULL`
	}
	query += ` ORDER BY created_at ASC, client_id ASC`
	rows, err := s.db.Reader().QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("device: list oauth clients: %w", err)
	}
	defer rows.Close()
	var out []OAuthClientRecord
	for rows.Next() {
		rec, err := scanOAuthClient(rows)
		if err != nil {
			return nil, fmt.Errorf("device: scan oauth client: %w", err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("device: iterate oauth clients: %w", err)
	}
	return out, nil
}

// RevokeOAuthClientResult summarizes an atomic client revocation and affected token/family IDs.
type RevokeOAuthClientResult struct {
	ClientID     string
	RevokedCount int64
	TokenIDs     []string
	FamilyIDs    []string
}

// RevokeOAuthClient revokes clientID and all tokens issued to it, bumping policy_revision.
func (s *Store) RevokeOAuthClient(ctx context.Context, clientID string) error {
	_, err := s.RevokeOAuthClientWithResult(ctx, clientID)
	return err
}

// RevokeOAuthClientWithResult atomically revokes clientID and all active tokens issued to it,
// returning the revoked token and family IDs from inside the SQLite transaction so callers
// can cancel live streams reliably without TOCTOU races.
func (s *Store) RevokeOAuthClientWithResult(ctx context.Context, clientID string) (RevokeOAuthClientResult, error) {
	if err := s.requireWritable(); err != nil {
		return RevokeOAuthClientResult{}, err
	}
	id := strings.TrimSpace(clientID)
	if id == "" {
		return RevokeOAuthClientResult{}, fmt.Errorf("%w: client_id is required", ErrInvalidArgument)
	}
	now := s.nowMs()
	out := RevokeOAuthClientResult{ClientID: id}
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM oauth_clients WHERE client_id = ?`, id).Scan(&exists); err != nil {
			return fmt.Errorf("device: check oauth client: %w", err)
		}
		if exists == 0 {
			return ErrNotFound
		}
		rows, err := tx.QueryContext(
			ctx,
			`SELECT id, COALESCE(family_id, '') FROM tokens WHERE client_id = ? AND revoked_at IS NULL`,
			id,
		)
		if err != nil {
			return fmt.Errorf("device: list client tokens for revocation: %w", err)
		}
		seenFam := make(map[string]struct{})
		for rows.Next() {
			var tokID, famID string
			if scanErr := rows.Scan(&tokID, &famID); scanErr != nil {
				_ = rows.Close()
				return fmt.Errorf("device: scan client token for revocation: %w", scanErr)
			}
			out.TokenIDs = append(out.TokenIDs, tokID)
			if famID != "" {
				if _, ok := seenFam[famID]; !ok {
					seenFam[famID] = struct{}{}
					out.FamilyIDs = append(out.FamilyIDs, famID)
				}
			}
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return fmt.Errorf("device: iterate client tokens for revocation: %w", rErr)
		}
		_ = rows.Close()

		if _, err := tx.ExecContext(
			ctx,
			`UPDATE oauth_clients SET revoked_at = ?, updated_at = ? WHERE client_id = ? AND revoked_at IS NULL`,
			now, now, id,
		); err != nil {
			return fmt.Errorf("device: revoke oauth client: %w", err)
		}
		res, err := tx.ExecContext(
			ctx,
			`UPDATE tokens SET revoked_at = ?, revoke_reason = 'client_revoked' WHERE client_id = ? AND revoked_at IS NULL`,
			now, id,
		)
		if err != nil {
			return fmt.Errorf("device: revoke client tokens: %w", err)
		}
		out.RevokedCount, _ = res.RowsAffected()
		_, err = bumpPolicyRevisionTx(ctx, tx)
		return err
	})
	if err != nil {
		return RevokeOAuthClientResult{}, err
	}
	return out, nil
}

// StoreOAuthAuthCode persists a single-use PKCE S256 authorization code hash bound to resource and library.
func (s *Store) StoreOAuthAuthCode(ctx context.Context, in OAuthAuthCodeInput) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	codeHash, err := validateSHA256Hex(in.CodeHash)
	if err != nil {
		return err
	}
	if strings.TrimSpace(in.ClientID) == "" ||
		strings.TrimSpace(in.LibraryID) == "" ||
		strings.TrimSpace(in.RedirectURI) == "" ||
		strings.TrimSpace(in.Resource) == "" ||
		strings.TrimSpace(in.CodeChallenge) == "" ||
		strings.TrimSpace(in.FamilyID) == "" {
		return fmt.Errorf("%w: missing required authorization code fields", ErrInvalidArgument)
	}
	if in.CodeChallengeMethod != "S256" {
		return fmt.Errorf("%w: code_challenge_method must be S256", ErrInvalidArgument)
	}
	scopes := normalizeNonEmptySet(in.Scopes)
	if len(scopes) == 0 {
		return fmt.Errorf("%w: at least one scope is required", ErrInvalidArgument)
	}
	for _, sc := range scopes {
		if !ValidScope(sc) {
			return fmt.Errorf("%w: unsupported scope %q", ErrInvalidArgument, sc)
		}
	}
	scopesJSON, err := json.Marshal(scopes)
	if err != nil {
		return fmt.Errorf("device: marshal auth code scopes: %w", err)
	}
	now := s.nowMs()
	if in.ExpiresAt <= now {
		return fmt.Errorf("%w: expires_at must be in the future", ErrInvalidArgument)
	}

	wantRefreshInt := 0
	if in.WantRefresh {
		wantRefreshInt = 1
	}

	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO oauth_auth_codes(
			   code_hash, client_id, library_id, redirect_uri, resource,
			   scopes, want_refresh, code_challenge, code_challenge_method, family_id,
			   created_at, expires_at
			 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			codeHash,
			strings.TrimSpace(in.ClientID),
			strings.TrimSpace(in.LibraryID),
			strings.TrimSpace(in.RedirectURI),
			strings.TrimSpace(in.Resource),
			string(scopesJSON),
			wantRefreshInt,
			strings.TrimSpace(in.CodeChallenge),
			in.CodeChallengeMethod,
			strings.TrimSpace(in.FamilyID),
			now,
			in.ExpiresAt,
		); err != nil {
			if isSQLiteConstraint(err) {
				return fmt.Errorf("%w: %v", ErrAlreadyExists, err)
			}
			return fmt.Errorf("device: insert oauth auth code: %w", err)
		}
		return nil
	})
}

// ConsumeOAuthAuthCode atomically marks an authorization code as used.
// If the code was already used, it revokes the entire token family (replay defense)
// and returns ErrTokenReused along with the record (carrying FamilyID).
func (s *Store) ConsumeOAuthAuthCode(ctx context.Context, codeHash string) (OAuthAuthCodeRecord, error) {
	if err := s.requireWritable(); err != nil {
		return OAuthAuthCodeRecord{}, err
	}
	hash, err := validateSHA256Hex(codeHash)
	if err != nil {
		return OAuthAuthCodeRecord{}, err
	}
	now := s.nowMs()
	var rec OAuthAuthCodeRecord
	var reused bool
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var cErr error
		rec, reused, cErr = consumeAuthCodeTx(ctx, tx, hash, now)
		return cErr
	})
	if err != nil {
		return OAuthAuthCodeRecord{}, err
	}
	if reused {
		return rec, ErrTokenReused
	}
	return rec, nil
}

// consumeAuthCodeTx marks the code used inside tx. When the code was already
// used it revokes the grant family and reports reused=true.
func consumeAuthCodeTx(ctx context.Context, tx *sql.Tx, hash string, now int64) (rec OAuthAuthCodeRecord, reused bool, err error) {
	var scopesRaw string
	var wantRefreshInt int
	var usedAt sql.NullInt64
	qErr := tx.QueryRowContext(
		ctx,
		`SELECT code_hash, client_id, library_id, redirect_uri, resource,
		        scopes, want_refresh, code_challenge, code_challenge_method, family_id,
		        created_at, expires_at, used_at
		 FROM oauth_auth_codes WHERE code_hash = ?`,
		hash,
	).Scan(
		&rec.CodeHash, &rec.ClientID, &rec.LibraryID, &rec.RedirectURI, &rec.Resource,
		&scopesRaw, &wantRefreshInt, &rec.CodeChallenge, &rec.CodeChallengeMethod, &rec.FamilyID,
		&rec.CreatedAt, &rec.ExpiresAt, &usedAt,
	)
	rec.WantRefresh = wantRefreshInt != 0
	if errors.Is(qErr, sql.ErrNoRows) {
		return rec, false, ErrNotFound
	}
	if qErr != nil {
		return rec, false, fmt.Errorf("device: lookup oauth auth code: %w", qErr)
	}
	if err := json.Unmarshal([]byte(scopesRaw), &rec.Scopes); err != nil {
		return rec, false, fmt.Errorf("device: decode auth code scopes: %w", err)
	}
	if usedAt.Valid {
		v := usedAt.Int64
		rec.UsedAt = &v
		// Replay of authorization code -> revoke entire grant family per RFC 6749 §10.5.
		if rec.FamilyID != "" {
			if _, rErr := tx.ExecContext(
				ctx,
				`UPDATE tokens SET revoked_at = ?, revoke_reason = 'auth_code_reuse'
				 WHERE family_id = ? AND revoked_at IS NULL`,
				now, rec.FamilyID,
			); rErr != nil {
				return rec, false, fmt.Errorf("device: revoke family on code reuse: %w", rErr)
			}
			if _, bErr := bumpPolicyRevisionTx(ctx, tx); bErr != nil {
				return rec, false, bErr
			}
		}
		return rec, true, nil
	}
	if now >= rec.ExpiresAt {
		return rec, false, ErrTokenExpired
	}
	res, err := tx.ExecContext(
		ctx,
		`UPDATE oauth_auth_codes SET used_at = ? WHERE code_hash = ? AND used_at IS NULL`,
		now, hash,
	)
	if err != nil {
		return rec, false, fmt.Errorf("device: mark auth code used: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return rec, true, nil
	}
	rec.UsedAt = &now
	return rec, false, nil
}

// ExchangeOAuthCodeInput drives ExchangeOAuthAuthCode.
type ExchangeOAuthCodeInput struct {
	CodeHash string
	// Mint validates the code's bindings (client, redirect_uri, PKCE, resource)
	// and returns the tokens to store. A non-nil error leaves the code consumed
	// and stores nothing; it is reported in ExchangeOAuthCodeResult.MintErr.
	Mint func(rec OAuthAuthCodeRecord) ([]StoreTokenInput, error)
}

// ExchangeOAuthCodeResult reports the redeemed code and the stored tokens.
type ExchangeOAuthCodeResult struct {
	Code    OAuthAuthCodeRecord
	Tokens  []TokenRecord
	MintErr error
}

// ExchangeOAuthAuthCode consumes an authorization code and stores the tokens it
// yields in ONE transaction, so a concurrent replay of the same code either
// loses the race (and finds nothing to revoke yet is rejected) or runs after the
// tokens exist and revokes them with the family. A replay returns ErrTokenReused
// with the family ID in Code.
func (s *Store) ExchangeOAuthAuthCode(ctx context.Context, in ExchangeOAuthCodeInput) (ExchangeOAuthCodeResult, error) {
	if err := s.requireWritable(); err != nil {
		return ExchangeOAuthCodeResult{}, err
	}
	hash, err := validateSHA256Hex(in.CodeHash)
	if err != nil {
		return ExchangeOAuthCodeResult{}, err
	}
	now := s.nowMs()
	var out ExchangeOAuthCodeResult
	var reused bool
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		rec, wasReused, cErr := consumeAuthCodeTx(ctx, tx, hash, now)
		out.Code = rec
		if cErr != nil {
			return cErr
		}
		if wasReused {
			reused = true
			return nil
		}
		inputs, mErr := in.Mint(rec)
		if mErr != nil {
			out.MintErr = mErr
			return nil // keep the code consumed
		}
		for _, ti := range inputs {
			p, pErr := prepareTokenInsert(ti, now)
			if pErr != nil {
				return pErr
			}
			tr, iErr := insertTokenTx(ctx, tx, p)
			if iErr != nil {
				return iErr
			}
			out.Tokens = append(out.Tokens, tr)
		}
		return nil
	})
	if err != nil {
		return ExchangeOAuthCodeResult{Code: out.Code}, err
	}
	if reused {
		return out, ErrTokenReused
	}
	return out, nil
}

// RotateOAuthRefreshInput supplies the hashes and expiry for the rotated access and refresh tokens.
type RotateOAuthRefreshInput struct {
	RefreshTokenHash  string
	ExpectedClientID  string
	ExpectedResource  string // optional; if non-empty, must match token's bound resource
	RequestedScopes   []string
	NewAccessHash     string
	NewAccessExpires  int64
	NewRefreshHash    string
	NewRefreshExpires int64
	// MaxFamilyAgeMs, when positive, is the absolute lifetime of the grant
	// family measured from its first redemption. Rotation past it revokes the
	// family and returns ErrTokenExpired; earlier rotations cap the new refresh
	// token's expiry at that deadline (RFC 9700 §4.14.2).
	MaxFamilyAgeMs int64
}

// RotateOAuthRefreshResult returns the rotated token records and grant family ID.
type RotateOAuthRefreshResult struct {
	AccessToken  TokenRecord
	RefreshToken TokenRecord
	FamilyID     string
}

// RotateOAuthRefreshToken atomically verifies an OAuth refresh token, detects replay
// of an already-rotated refresh token (revoking the entire grant family immediately),
// marks the old refresh token rotated, and persists fresh access + refresh token hashes (M-R-17).
func (s *Store) RotateOAuthRefreshToken(ctx context.Context, in RotateOAuthRefreshInput) (RotateOAuthRefreshResult, error) {
	if err := s.requireWritable(); err != nil {
		return RotateOAuthRefreshResult{}, err
	}
	oldHash, err := validateSHA256Hex(in.RefreshTokenHash)
	if err != nil {
		return RotateOAuthRefreshResult{}, err
	}
	newAccessHash, err := validateSHA256Hex(in.NewAccessHash)
	if err != nil {
		return RotateOAuthRefreshResult{}, err
	}
	newRefreshHash, err := validateSHA256Hex(in.NewRefreshHash)
	if err != nil {
		return RotateOAuthRefreshResult{}, err
	}
	expectedClient := strings.TrimSpace(in.ExpectedClientID)
	if expectedClient == "" {
		return RotateOAuthRefreshResult{}, fmt.Errorf("%w: expected_client_id is required", ErrInvalidArgument)
	}
	now := s.nowMs()
	if in.NewAccessExpires <= now || in.NewRefreshExpires <= now {
		return RotateOAuthRefreshResult{}, fmt.Errorf("%w: rotated token expiry must be in the future", ErrInvalidArgument)
	}

	accessID, err := newID()
	if err != nil {
		return RotateOAuthRefreshResult{}, err
	}
	refreshID, err := newID()
	if err != nil {
		return RotateOAuthRefreshResult{}, err
	}

	var out RotateOAuthRefreshResult
	var reused bool
	var reusedFamily string
	var familyExpired bool

	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(
			ctx,
			`SELECT id, kind, library_id, library_uuid, label, scopes, tool_allowlist,
			        client_id, resource, family_id, parent_id, created_at, expires_at,
			        last_used_at, revoked_at, revoke_reason
			 FROM tokens WHERE token_hash = ?`,
			oldHash,
		)
		cur, qErr := scanTokenRecord(row)
		if errors.Is(qErr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if qErr != nil {
			return fmt.Errorf("device: lookup refresh token: %w", qErr)
		}
		if cur.Kind != TokenKindOAuthRefresh {
			return ErrNotFound
		}
		if cur.ClientID != expectedClient {
			return ErrNotFound
		}
		var curLibUUID string
		if lErr := tx.QueryRowContext(ctx, `SELECT library_uuid FROM library_bindings WHERE id = ?`, cur.LibraryID).Scan(&curLibUUID); lErr != nil || strings.TrimSpace(curLibUUID) == "" || strings.TrimSpace(curLibUUID) != cur.LibraryUUID {
			return ErrTokenRevoked
		}

		// Reuse detection: if this refresh token was already rotated, revoke the entire grant family!
		if cur.RevokedAt != nil {
			if cur.RevokeReason == "rotated" && cur.FamilyID != "" {
				if _, rErr := tx.ExecContext(
					ctx,
					`UPDATE tokens SET revoked_at = ?, revoke_reason = 'refresh_token_reuse'
					 WHERE family_id = ? AND revoked_at IS NULL`,
					now, cur.FamilyID,
				); rErr != nil {
					return fmt.Errorf("device: revoke family on refresh reuse: %w", rErr)
				}
				if _, bErr := bumpPolicyRevisionTx(ctx, tx); bErr != nil {
					return bErr
				}
				reused = true
				reusedFamily = cur.FamilyID
				return nil
			}
			return ErrTokenRevoked
		}
		if now >= cur.ExpiresAt {
			return ErrTokenExpired
		}
		var famStarted int64
		if qErr := tx.QueryRowContext(ctx, `SELECT family_started_at FROM tokens WHERE id = ?`, cur.ID).Scan(&famStarted); qErr != nil {
			return fmt.Errorf("device: read family start: %w", qErr)
		}
		if famStarted <= 0 {
			famStarted = cur.CreatedAt
		}
		newRefreshExpires := in.NewRefreshExpires
		if in.MaxFamilyAgeMs > 0 {
			deadline := famStarted + in.MaxFamilyAgeMs
			if now >= deadline {
				if _, rErr := tx.ExecContext(
					ctx,
					`UPDATE tokens SET revoked_at = ?, revoke_reason = 'family_expired'
					 WHERE family_id = ? AND revoked_at IS NULL`,
					now, cur.FamilyID,
				); rErr != nil {
					return fmt.Errorf("device: revoke expired family: %w", rErr)
				}
				if _, bErr := bumpPolicyRevisionTx(ctx, tx); bErr != nil {
					return bErr
				}
				familyExpired = true
				reusedFamily = cur.FamilyID
				return nil
			}
			if newRefreshExpires > deadline {
				newRefreshExpires = deadline
			}
		}
		if expRes := strings.TrimSpace(in.ExpectedResource); expRes != "" && cur.Resource != expRes {
			return fmt.Errorf("%w: resource mismatch", ErrInvalidArgument)
		}

		scopes := cur.Scopes
		var rawClientScopes string
		var clientRevoked sql.NullInt64
		if cErr := tx.QueryRowContext(ctx, `SELECT scopes, revoked_at FROM oauth_clients WHERE client_id = ?`, cur.ClientID).Scan(&rawClientScopes, &clientRevoked); cErr == nil {
			if clientRevoked.Valid {
				return ErrTokenRevoked
			}
			var regScopes []string
			if uErr := json.Unmarshal([]byte(rawClientScopes), &regScopes); uErr != nil {
				return fmt.Errorf("device: decode client scopes: %w", uErr)
			}
			if len(regScopes) > 0 {
				var inter []string
				for _, sc := range scopes {
					if slices.Contains(regScopes, sc) {
						inter = append(inter, sc)
					}
				}
				if len(inter) == 0 {
					return fmt.Errorf("%w: no scopes remain permitted for client", ErrScopeDisallowed)
				}
				scopes = inter
			}
		}
		if len(in.RequestedScopes) > 0 {
			reqNorm := normalizeNonEmptySet(in.RequestedScopes)
			if !isStringSubset(reqNorm, scopes) {
				return fmt.Errorf("%w: requested scopes exceed original grant or client scopes", ErrScopeDisallowed)
			}
			scopes = reqNorm
		}
		scopesJSON, mErr := json.Marshal(scopes)
		if mErr != nil {
			return fmt.Errorf("device: marshal rotated scopes: %w", mErr)
		}
		var allowJSON sql.NullString
		if cur.ToolAllowlist != nil {
			b, aErr := json.Marshal(cur.ToolAllowlist)
			if aErr != nil {
				return fmt.Errorf("device: marshal rotated tool_allowlist: %w", aErr)
			}
			allowJSON = sql.NullString{String: string(b), Valid: true}
		}

		// Mark old refresh token as rotated.
		res, err := tx.ExecContext(
			ctx,
			`UPDATE tokens SET revoked_at = ?, revoke_reason = 'rotated', last_used_at = ?
			 WHERE id = ? AND revoked_at IS NULL`,
			now, now, cur.ID,
		)
		if err != nil {
			return fmt.Errorf("device: mark refresh token rotated: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			reused = true
			reusedFamily = cur.FamilyID
			return nil
		}

		// Insert new access token.
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO tokens(
			   id, kind, library_id, library_uuid, label, token_hash,
			   scopes, tool_allowlist, client_id, resource, family_id, family_started_at, parent_id,
			   created_at, expires_at
			 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)`,
			accessID, string(TokenKindOAuthAccess), cur.LibraryID, cur.LibraryUUID, cur.Label, newAccessHash,
			string(scopesJSON), allowJSON, cur.ClientID, cur.Resource, cur.FamilyID, famStarted,
			now, in.NewAccessExpires,
		); err != nil {
			return fmt.Errorf("device: insert rotated access token: %w", err)
		}

		// Insert new refresh token.
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO tokens(
			   id, kind, library_id, library_uuid, label, token_hash,
			   scopes, tool_allowlist, client_id, resource, family_id, family_started_at, parent_id,
			   created_at, expires_at
			 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)`,
			refreshID, string(TokenKindOAuthRefresh), cur.LibraryID, cur.LibraryUUID, cur.Label, newRefreshHash,
			string(scopesJSON), allowJSON, cur.ClientID, cur.Resource, cur.FamilyID, famStarted,
			now, newRefreshExpires,
		); err != nil {
			return fmt.Errorf("device: insert rotated refresh token: %w", err)
		}

		out = RotateOAuthRefreshResult{
			FamilyID: cur.FamilyID,
			AccessToken: TokenRecord{
				ID:            accessID,
				Kind:          TokenKindOAuthAccess,
				LibraryID:     cur.LibraryID,
				LibraryUUID:   cur.LibraryUUID,
				Label:         cur.Label,
				Scopes:        scopes,
				ToolAllowlist: cur.ToolAllowlist,
				ClientID:      cur.ClientID,
				Resource:      cur.Resource,
				FamilyID:      cur.FamilyID,
				CreatedAt:     now,
				ExpiresAt:     in.NewAccessExpires,
			},
			RefreshToken: TokenRecord{
				ID:            refreshID,
				Kind:          TokenKindOAuthRefresh,
				LibraryID:     cur.LibraryID,
				LibraryUUID:   cur.LibraryUUID,
				Label:         cur.Label,
				Scopes:        scopes,
				ToolAllowlist: cur.ToolAllowlist,
				ClientID:      cur.ClientID,
				Resource:      cur.Resource,
				FamilyID:      cur.FamilyID,
				CreatedAt:     now,
				ExpiresAt:     newRefreshExpires,
			},
		}
		return nil
	})
	if err != nil {
		return RotateOAuthRefreshResult{}, err
	}
	if familyExpired {
		return RotateOAuthRefreshResult{FamilyID: reusedFamily}, ErrTokenExpired
	}
	if reused {
		return RotateOAuthRefreshResult{FamilyID: reusedFamily}, ErrTokenReused
	}
	return out, nil
}

// LookupTokenForRevocation returns token metadata by hash regardless of expiration or
// revocation status, for RFC 7009 revocation handling.
func (s *Store) LookupTokenForRevocation(ctx context.Context, tokenHash string) (TokenRecord, error) {
	if err := s.requireReadable(); err != nil {
		return TokenRecord{}, err
	}
	hash, err := validateSHA256Hex(tokenHash)
	if err != nil {
		return TokenRecord{}, err
	}
	row := s.db.Reader().QueryRowContext(
		ctx,
		`SELECT id, kind, library_id, library_uuid, label, scopes, tool_allowlist,
		        client_id, resource, family_id, parent_id, created_at, expires_at,
		        last_used_at, revoked_at, revoke_reason
		 FROM tokens WHERE token_hash = ?`,
		hash,
	)
	rec, err := scanTokenRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return TokenRecord{}, ErrNotFound
	}
	if err != nil {
		return TokenRecord{}, fmt.Errorf("device: lookup token for revocation: %w", err)
	}
	return rec, nil
}

func scanOAuthClient(s rowScanner) (OAuthClientRecord, error) {
	var rec OAuthClientRecord
	var kind, redirRaw, grantsRaw, respRaw, scopesRaw string
	var cachedUntil, revokedAt sql.NullInt64
	if err := s.Scan(
		&rec.ClientID,
		&kind,
		&rec.Name,
		&redirRaw,
		&rec.SecretHash,
		&rec.TokenEndpointAuthMethod,
		&grantsRaw,
		&respRaw,
		&scopesRaw,
		&rec.MetadataURL,
		&cachedUntil,
		&rec.CreatedAt,
		&rec.UpdatedAt,
		&revokedAt,
	); err != nil {
		return OAuthClientRecord{}, err
	}
	rec.Kind = OAuthClientKind(kind)
	if cachedUntil.Valid {
		v := cachedUntil.Int64
		rec.CachedUntil = &v
	}
	if revokedAt.Valid {
		v := revokedAt.Int64
		rec.RevokedAt = &v
	}
	if err := json.Unmarshal([]byte(redirRaw), &rec.RedirectURIs); err != nil {
		return OAuthClientRecord{}, fmt.Errorf("decode redirect_uris: %w", err)
	}
	if err := json.Unmarshal([]byte(grantsRaw), &rec.GrantTypes); err != nil {
		return OAuthClientRecord{}, fmt.Errorf("decode grant_types: %w", err)
	}
	if err := json.Unmarshal([]byte(respRaw), &rec.ResponseTypes); err != nil {
		return OAuthClientRecord{}, fmt.Errorf("decode response_types: %w", err)
	}
	if err := json.Unmarshal([]byte(scopesRaw), &rec.Scopes); err != nil {
		return OAuthClientRecord{}, fmt.Errorf("decode scopes: %w", err)
	}
	return rec, nil
}

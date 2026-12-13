package device

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// TokenKind identifies the stored credential token type.
type TokenKind string

const (
	// TokenKindPAT is a personal access token hash (M-R-14).
	TokenKindPAT TokenKind = "pat"
	// TokenKindOAuthAccess is an OAuth access token hash (M-R-17, M-R-19).
	TokenKindOAuthAccess TokenKind = "oauth_access"
	// TokenKindOAuthRefresh is an OAuth refresh token hash (M-R-17, M-R-19).
	TokenKindOAuthRefresh TokenKind = "oauth_refresh"
)

// Fixed scope set permitted for stored remote tokens (spec §22.3, M-R-06..08).
const (
	ScopeRead    = "armari:read"
	ScopeContent = "armari:content"
	ScopeOnline  = "armari:online"
	ScopeWrite   = "armari:write"

	// PATPrefix prefixes personal access tokens and derived short-lived tokens (M-R-14).
	PATPrefix = "armp_"
	// OAuthAccessPrefix prefixes opaque OAuth 2.1 access tokens (M-R-19).
	OAuthAccessPrefix = "armoa_"
	// OAuthRefreshPrefix prefixes opaque OAuth 2.1 refresh tokens (M-R-19).
	OAuthRefreshPrefix = "armr_"
	// BootstrapPrefix prefixes locally-issued one-time owner bootstrap links (M-R-21).
	BootstrapPrefix = "armb_"
	// OAuthCodePrefix prefixes OAuth 2.1 authorization codes.
	OAuthCodePrefix = "armc_"
	// OAuthClientIDPrefix prefixes dynamically registered OAuth client IDs.
	OAuthClientIDPrefix = "armcid_"
	// OAuthClientSecretPrefix prefixes dynamically registered OAuth client secrets.
	OAuthClientSecretPrefix = "armcs_"
	// OwnerSeedPrefix prefixes initial owner credential seeds.
	OwnerSeedPrefix = "armown_"
	// OwnerSessionPrefix prefixes WebAuthn owner session tokens.
	OwnerSessionPrefix = "arms_"

	// DefaultPATTTL is the default PAT expiration (90 days, M-R-14).
	DefaultPATTTL = 90 * 24 * time.Hour
	// MaxPATTTL is the maximum PAT expiration (1 year, M-R-14).
	MaxPATTTL = 365 * 24 * time.Hour
	// MinPATTTL is the minimum PAT expiration (1 minute).
	MinPATTTL = time.Minute
)

// OpaqueTokenPrefixes lists every Armari-issued opaque credential/identifier prefix
// so log redaction stays synchronized with token generators.
var OpaqueTokenPrefixes = []string{
	PATPrefix,
	OAuthAccessPrefix,
	OAuthRefreshPrefix,
	BootstrapPrefix,
	OAuthCodePrefix,
	OAuthClientIDPrefix,
	OAuthClientSecretPrefix,
	OwnerSeedPrefix,
	OwnerSessionPrefix,
}

// GenerateOpaqueToken generates a cryptographically random 32-byte token with prefix.
func GenerateOpaqueToken(prefix string) (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("device: read random bytes: %w", err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// Valid reports whether k is a recognized TokenKind.
func (k TokenKind) Valid() bool {
	switch k {
	case TokenKindPAT, TokenKindOAuthAccess, TokenKindOAuthRefresh:
		return true
	default:
		return false
	}
}

// ValidScope reports whether scope belongs to the fixed remote token scope set.
func ValidScope(scope string) bool {
	switch scope {
	case ScopeRead, ScopeContent, ScopeOnline, ScopeWrite:
		return true
	default:
		return false
	}
}

// TokenRecord describes metadata for a stored token hash (never includes plaintext or hash).
// ToolAllowlist distinguishes nil (unrestricted at this level) from an explicit
// non-nil empty slice []string{} (deny all tools).
type TokenRecord struct {
	ID            string    `json:"id"`
	Kind          TokenKind `json:"kind"`
	LibraryID     string    `json:"libraryId"`
	LibraryUUID   string    `json:"libraryUuid,omitempty"`
	Label         string    `json:"label,omitempty"`
	Scopes        []string  `json:"scopes"`
	ToolAllowlist []string  `json:"toolAllowlist"`
	ClientID      string    `json:"clientId,omitempty"`
	Resource      string    `json:"resource,omitempty"`
	FamilyID      string    `json:"familyId,omitempty"`
	ParentID      string    `json:"parentId,omitempty"`
	AncestorIDs   []string  `json:"-"`
	CreatedAt     int64     `json:"createdAt"`
	ExpiresAt     int64     `json:"expiresAt"`
	LastUsedAt    *int64    `json:"lastUsedAt,omitempty"`
	RevokedAt     *int64    `json:"revokedAt,omitempty"`
	RevokeReason  string    `json:"revokeReason,omitempty"`
}

// StoreTokenInput configures StoreTokenHash for pre-hashed PAT or OAuth tokens.
type StoreTokenInput struct {
	Kind          TokenKind
	LibraryID     string
	Label         string
	TokenHash     string
	Scopes        []string
	ToolAllowlist []string // nil = unrestricted; non-nil empty slice = deny all tools
	ClientID      string
	Resource      string
	FamilyID      string
	// FamilyStartedAt is the Unix-ms time the OAuth grant family began (the
	// original code redemption); 0 means "now". It bounds the absolute refresh
	// lifetime of the family.
	FamilyStartedAt int64
	ParentID        string
	ExpiresAt       int64
}

// HashToken returns the lowercase hex SHA-256 digest of a raw bearer or refresh token.
func HashToken(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

func validateSHA256Hex(digest string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(digest))
	if len(norm) != sha256.Size*2 {
		return "", fmt.Errorf("%w: token_hash must be a 64-character SHA-256 hex digest", ErrInvalidArgument)
	}
	if _, err := hex.DecodeString(norm); err != nil {
		return "", fmt.Errorf("%w: token_hash is not valid hex", ErrInvalidArgument)
	}
	return norm, nil
}

// StoreTokenHash persists a validated SHA-256 token digest bound to a library
// with a non-empty library_uuid, fixed-set scopes, explicit expiry, and optional
// parent/tool-allowlist bounds.
func (s *Store) StoreTokenHash(ctx context.Context, in StoreTokenInput) (TokenRecord, error) {
	if err := s.requireWritable(); err != nil {
		return TokenRecord{}, err
	}
	p, err := prepareTokenInsert(in, s.nowMs())
	if err != nil {
		return TokenRecord{}, err
	}
	var rec TokenRecord
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var iErr error
		rec, iErr = insertTokenTx(ctx, tx, p)
		return iErr
	})
	if err != nil {
		return TokenRecord{}, err
	}
	return rec, nil
}

// preparedTokenInsert is a validated StoreTokenInput ready for insertTokenTx.
type preparedTokenInsert struct {
	in         StoreTokenInput
	hash       string
	scopes     []string
	scopesJSON []byte
	allowJSON  sql.NullString
	allowCopy  []string
	parentID   string
	now        int64
}

func prepareTokenInsert(in StoreTokenInput, now int64) (preparedTokenInsert, error) {
	if !in.Kind.Valid() {
		return preparedTokenInsert{}, fmt.Errorf("%w: invalid token kind %q", ErrInvalidArgument, in.Kind)
	}
	if strings.TrimSpace(in.LibraryID) == "" {
		return preparedTokenInsert{}, fmt.Errorf("%w: library_id is required", ErrInvalidArgument)
	}
	hash, err := validateSHA256Hex(in.TokenHash)
	if err != nil {
		return preparedTokenInsert{}, err
	}
	scopes := normalizeNonEmptySet(in.Scopes)
	if len(scopes) == 0 {
		return preparedTokenInsert{}, fmt.Errorf("%w: at least one scope is required", ErrInvalidArgument)
	}
	for _, sc := range scopes {
		if !ValidScope(sc) {
			return preparedTokenInsert{}, fmt.Errorf("%w: unsupported token scope %q", ErrInvalidArgument, sc)
		}
	}
	scopesJSON, err := json.Marshal(scopes)
	if err != nil {
		return preparedTokenInsert{}, fmt.Errorf("device: marshal scopes: %w", err)
	}
	if in.ExpiresAt <= now {
		return preparedTokenInsert{}, fmt.Errorf("%w: expires_at must be in the future", ErrInvalidArgument)
	}
	p := preparedTokenInsert{
		in:         in,
		hash:       hash,
		scopes:     scopes,
		scopesJSON: scopesJSON,
		parentID:   strings.TrimSpace(in.ParentID),
		now:        now,
	}
	if in.ToolAllowlist != nil {
		p.allowCopy = normalizeStringListPreserveNonNil(in.ToolAllowlist)
		b, err := json.Marshal(p.allowCopy)
		if err != nil {
			return preparedTokenInsert{}, fmt.Errorf("device: marshal tool_allowlist: %w", err)
		}
		p.allowJSON = sql.NullString{String: string(b), Valid: true}
	}
	return p, nil
}

// insertTokenTx checks the library binding and parent bounds, then inserts the
// token row inside tx.
func insertTokenTx(ctx context.Context, tx *sql.Tx, p preparedTokenInsert) (TokenRecord, error) {
	in := p.in
	now := p.now
	libID := strings.TrimSpace(in.LibraryID)
	allowCopy := p.allowCopy
	allowJSON := p.allowJSON
	scopes := p.scopes
	var parentNS sql.NullString
	if p.parentID != "" {
		parentNS = sql.NullString{String: p.parentID, Valid: true}
	}
	id, err := newID()
	if err != nil {
		return TokenRecord{}, err
	}
	label := strings.TrimSpace(in.Label)
	clientID := strings.TrimSpace(in.ClientID)
	resource := strings.TrimSpace(in.Resource)
	familyID := strings.TrimSpace(in.FamilyID)
	expiresAt := in.ExpiresAt
	familyStarted := int64(0)
	if familyID != "" {
		familyStarted = in.FamilyStartedAt
		if familyStarted <= 0 {
			familyStarted = now
		}
	}

	var libUUID string
	qErr := tx.QueryRowContext(ctx, `SELECT library_uuid FROM library_bindings WHERE id = ?`, libID).Scan(&libUUID)
	if errors.Is(qErr, sql.ErrNoRows) {
		return TokenRecord{}, fmt.Errorf("%w: library %q", ErrNotFound, libID)
	}
	if qErr != nil {
		return TokenRecord{}, fmt.Errorf("device: check library %q: %w", libID, qErr)
	}
	libUUID = strings.TrimSpace(libUUID)
	if libUUID == "" {
		return TokenRecord{}, fmt.Errorf("%w: library %q has no bound library_uuid", ErrInvalidArgument, libID)
	}

	if p.parentID != "" {
		parent, err := getTokenByID(ctx, tx, p.parentID)
		if err != nil {
			return TokenRecord{}, err
		}
		if parent.LibraryID != libID || parent.LibraryUUID != libUUID {
			return TokenRecord{}, fmt.Errorf("%w: derived token library mismatch", ErrInvalidArgument)
		}
		if parent.RevokedAt != nil {
			return TokenRecord{}, ErrTokenRevoked
		}
		if now >= parent.ExpiresAt {
			return TokenRecord{}, ErrTokenExpired
		}
		if expiresAt > parent.ExpiresAt {
			return TokenRecord{}, fmt.Errorf("%w: derived token expiration exceeds parent", ErrInvalidArgument)
		}
		if !isStringSubset(scopes, parent.Scopes) {
			return TokenRecord{}, fmt.Errorf("%w: derived token scopes exceed parent", ErrInvalidArgument)
		}
		if parent.ToolAllowlist != nil {
			if allowCopy == nil {
				allowCopy = make([]string, len(parent.ToolAllowlist))
				copy(allowCopy, parent.ToolAllowlist)
				b, mErr := json.Marshal(allowCopy)
				if mErr != nil {
					return TokenRecord{}, fmt.Errorf("device: marshal tool_allowlist: %w", mErr)
				}
				allowJSON = sql.NullString{String: string(b), Valid: true}
			} else if !isStringSubset(allowCopy, parent.ToolAllowlist) {
				return TokenRecord{}, fmt.Errorf("%w: derived token tool allowlist exceeds parent", ErrInvalidArgument)
			}
		}
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO tokens(
		   id, kind, library_id, library_uuid, label, token_hash,
		   scopes, tool_allowlist, client_id, resource, family_id, family_started_at, parent_id,
		   created_at, expires_at
		 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, string(in.Kind), libID, libUUID, label, p.hash,
		string(p.scopesJSON), allowJSON, clientID, resource, familyID, familyStarted, parentNS,
		now, expiresAt,
	); err != nil {
		if isSQLiteConstraint(err) {
			return TokenRecord{}, fmt.Errorf("%w: %v", ErrAlreadyExists, err)
		}
		return TokenRecord{}, fmt.Errorf("device: insert token: %w", err)
	}
	return TokenRecord{
		ID:            id,
		Kind:          in.Kind,
		LibraryID:     libID,
		LibraryUUID:   libUUID,
		Label:         label,
		Scopes:        scopes,
		ToolAllowlist: allowCopy,
		ClientID:      clientID,
		Resource:      resource,
		FamilyID:      familyID,
		ParentID:      p.parentID,
		CreatedAt:     now,
		ExpiresAt:     expiresAt,
	}, nil
}

// LookupTokenByHash looks up a stored token by its SHA-256 hex digest,
// verifying expectedKind (if non-empty), revocation, expiration, and any
// parent token boundaries.
func (s *Store) LookupTokenByHash(ctx context.Context, tokenHash string, expectedKind ...TokenKind) (TokenRecord, error) {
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
		 FROM tokens
		 WHERE token_hash = ?`,
		hash,
	)
	rec, err := scanTokenRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return TokenRecord{}, ErrNotFound
	}
	if err != nil {
		return TokenRecord{}, fmt.Errorf("device: lookup token: %w", err)
	}
	if len(expectedKind) > 0 {
		matched := false
		for _, k := range expectedKind {
			if rec.Kind == k {
				matched = true
				break
			}
		}
		if !matched {
			return TokenRecord{}, ErrNotFound
		}
	}
	if rec.RevokedAt != nil {
		return TokenRecord{}, ErrTokenRevoked
	}
	now := s.nowMs()
	if now >= rec.ExpiresAt {
		return TokenRecord{}, ErrTokenExpired
	}
	// Verify bound library still exists and its library_uuid matches the token's
	// recorded library_uuid (spec.md §20.3, §22.2).
	var curLibUUID string
	if lErr := s.db.Reader().QueryRowContext(ctx, `SELECT library_uuid FROM library_bindings WHERE id = ?`, rec.LibraryID).Scan(&curLibUUID); lErr != nil {
		return TokenRecord{}, ErrTokenRevoked
	}
	curLibUUID = strings.TrimSpace(curLibUUID)
	if curLibUUID == "" || rec.LibraryUUID == "" || curLibUUID != rec.LibraryUUID {
		return TokenRecord{}, ErrTokenRevoked
	}
	rec.AncestorIDs = nil
	if rec.ParentID != "" {
		if err := s.applyParentBounds(ctx, &rec, now); err != nil {
			return TokenRecord{}, err
		}
	}
	return rec, nil
}

func (s *Store) applyParentBounds(ctx context.Context, rec *TokenRecord, nowMs int64) error {
	seen := map[string]bool{rec.ID: true}
	curParentID := rec.ParentID
	for curParentID != "" {
		if seen[curParentID] {
			return fmt.Errorf("%w: cyclic token parent chain", ErrTokenRevoked)
		}
		seen[curParentID] = true
		parent, err := getTokenByID(ctx, s.db.Reader(), curParentID)
		if err != nil {
			return err
		}
		if parent.RevokedAt != nil {
			return ErrTokenRevoked
		}
		if nowMs >= parent.ExpiresAt {
			return ErrTokenExpired
		}
		if parent.LibraryID != rec.LibraryID || parent.LibraryUUID != rec.LibraryUUID {
			return ErrTokenRevoked
		}
		if parent.ExpiresAt < rec.ExpiresAt {
			rec.ExpiresAt = parent.ExpiresAt
		}
		rec.Scopes = intersectStrings(rec.Scopes, parent.Scopes)
		if parent.ToolAllowlist != nil {
			if rec.ToolAllowlist == nil {
				copied := make([]string, len(parent.ToolAllowlist))
				copy(copied, parent.ToolAllowlist)
				rec.ToolAllowlist = copied
			} else {
				rec.ToolAllowlist = intersectStrings(rec.ToolAllowlist, parent.ToolAllowlist)
			}
		}
		rec.AncestorIDs = append(rec.AncestorIDs, parent.ID)
		curParentID = parent.ParentID
	}
	return nil
}

type singleRowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// GetTokenByID returns token metadata by ID (never includes plaintext or hash).
func (s *Store) GetTokenByID(ctx context.Context, id string) (TokenRecord, error) {
	if err := s.requireReadable(); err != nil {
		return TokenRecord{}, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return TokenRecord{}, fmt.Errorf("%w: token id is required", ErrInvalidArgument)
	}
	return getTokenByID(ctx, s.db.Reader(), id)
}

func getTokenByID(ctx context.Context, q singleRowQuerier, id string) (TokenRecord, error) {
	row := q.QueryRowContext(
		ctx,
		`SELECT id, kind, library_id, library_uuid, label, scopes, tool_allowlist,
		        client_id, resource, family_id, parent_id, created_at, expires_at,
		        last_used_at, revoked_at, revoke_reason
		 FROM tokens
		 WHERE id = ?`,
		id,
	)
	rec, err := scanTokenRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return TokenRecord{}, ErrNotFound
	}
	if err != nil {
		return TokenRecord{}, fmt.Errorf("device: lookup token %q: %w", id, err)
	}
	return rec, nil
}

// TouchTokenLastUsed updates last_used_at for tokenID.
func (s *Store) TouchTokenLastUsed(ctx context.Context, tokenID string) error {
	if err := s.requireWritable(); err != nil {
		return err
	}
	now := s.nowMs()
	return s.db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE tokens SET last_used_at = ? WHERE id = ?`, now, strings.TrimSpace(tokenID))
		return err
	})
}

// ListTokens lists stored token metadata (never hashes or plaintext) for libraryID
// (or all libraries when libraryID == "").
func (s *Store) ListTokens(ctx context.Context, libraryID string, includeRevoked bool) ([]TokenRecord, error) {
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
	query := `SELECT id, kind, library_id, library_uuid, label, scopes, tool_allowlist,
	                 client_id, resource, family_id, parent_id, created_at, expires_at,
	                 last_used_at, revoked_at, revoke_reason
	          FROM tokens`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY created_at ASC, id ASC"

	rows, err := s.db.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("device: list tokens: %w", err)
	}
	defer rows.Close()

	var out []TokenRecord
	for rows.Next() {
		rec, err := scanTokenRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("device: scan token: %w", err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("device: iterate tokens: %w", err)
	}
	return out, nil
}

// RevokeTokenResult reports the tokens affected by RevokeToken.
type RevokeTokenResult struct {
	RevokedCount int64
	FamilyID     string
}

// RevokeToken immediately revokes tokenID, all multi-hop derived descendants,
// and (when tokenID belongs to an OAuth grant family) all sibling tokens in
// that family, bumping policy_revision and returning the affected count and family ID.
func (s *Store) RevokeToken(ctx context.Context, tokenID, reason string) (RevokeTokenResult, error) {
	if err := s.requireWritable(); err != nil {
		return RevokeTokenResult{}, err
	}
	id := strings.TrimSpace(tokenID)
	if id == "" {
		return RevokeTokenResult{}, fmt.Errorf("%w: tokenID is required", ErrInvalidArgument)
	}
	now := s.nowMs()
	cleanReason := strings.TrimSpace(reason)

	var out RevokeTokenResult
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var familyID string
		err := tx.QueryRowContext(ctx, `SELECT family_id FROM tokens WHERE id = ?`, id).Scan(&familyID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("device: check token %q: %w", id, err)
		}
		out.FamilyID = strings.TrimSpace(familyID)

		res, err := tx.ExecContext(
			ctx,
			`WITH RECURSIVE descendants(id) AS (
			   SELECT id FROM tokens WHERE id = ?
			   UNION ALL
			   SELECT t.id FROM tokens t JOIN descendants d ON t.parent_id = d.id
			 )
			 UPDATE tokens
			 SET revoked_at = ?, revoke_reason = ?
			 WHERE (id IN (SELECT id FROM descendants) OR (? <> '' AND family_id = ?))
			   AND revoked_at IS NULL`,
			id, now, cleanReason, out.FamilyID, out.FamilyID,
		)
		if err != nil {
			return fmt.Errorf("device: revoke token: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("device: revoke rows affected: %w", err)
		}
		out.RevokedCount = n
		if n > 0 {
			if _, err := bumpPolicyRevisionTx(ctx, tx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return RevokeTokenResult{}, err
	}
	return out, nil
}

// RevokeTokenFamily revokes all tokens belonging to familyID and returns the count revoked.
func (s *Store) RevokeTokenFamily(ctx context.Context, familyID, reason string) (int64, error) {
	if err := s.requireWritable(); err != nil {
		return 0, err
	}
	fam := strings.TrimSpace(familyID)
	if fam == "" {
		return 0, fmt.Errorf("%w: familyID is required", ErrInvalidArgument)
	}
	now := s.nowMs()
	cleanReason := strings.TrimSpace(reason)

	var count int64
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE tokens
			 SET revoked_at = ?, revoke_reason = ?
			 WHERE family_id = ? AND revoked_at IS NULL`,
			now, cleanReason, fam,
		)
		if err != nil {
			return fmt.Errorf("device: revoke token family: %w", err)
		}
		count, err = res.RowsAffected()
		if err != nil {
			return fmt.Errorf("device: rows affected: %w", err)
		}
		if count > 0 {
			if _, err := bumpPolicyRevisionTx(ctx, tx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func scanTokenRecord(s rowScanner) (TokenRecord, error) {
	var rec TokenRecord
	var kind, scopesRaw string
	var allowRaw, parentID sql.NullString
	var lastUsed, revokedAt sql.NullInt64

	if err := s.Scan(
		&rec.ID,
		&kind,
		&rec.LibraryID,
		&rec.LibraryUUID,
		&rec.Label,
		&scopesRaw,
		&allowRaw,
		&rec.ClientID,
		&rec.Resource,
		&rec.FamilyID,
		&parentID,
		&rec.CreatedAt,
		&rec.ExpiresAt,
		&lastUsed,
		&revokedAt,
		&rec.RevokeReason,
	); err != nil {
		return TokenRecord{}, err
	}
	rec.Kind = TokenKind(kind)
	if parentID.Valid {
		rec.ParentID = parentID.String
	}
	if lastUsed.Valid {
		v := lastUsed.Int64
		rec.LastUsedAt = &v
	}
	if revokedAt.Valid {
		v := revokedAt.Int64
		rec.RevokedAt = &v
	}
	if err := json.Unmarshal([]byte(scopesRaw), &rec.Scopes); err != nil {
		return TokenRecord{}, fmt.Errorf("decode token scopes: %w", err)
	}
	if allowRaw.Valid {
		var allow []string
		if err := json.Unmarshal([]byte(allowRaw.String), &allow); err != nil {
			return TokenRecord{}, fmt.Errorf("decode tool allowlist: %w", err)
		}
		if allow == nil {
			allow = []string{}
		}
		rec.ToolAllowlist = allow
	}
	return rec, nil
}

func normalizeNonEmptySet(items []string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, it := range items {
		trimmed := strings.TrimSpace(it)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}

func normalizeStringListPreserveNonNil(items []string) []string {
	if items == nil {
		return nil
	}
	return normalizeNonEmptySet(items)
}

func isStringSubset(sub, sup []string) bool {
	set := make(map[string]bool, len(sup))
	for _, s := range sup {
		set[s] = true
	}
	for _, s := range sub {
		if !set[s] {
			return false
		}
	}
	return true
}

func intersectStrings(a, b []string) []string {
	set := make(map[string]bool, len(b))
	for _, s := range b {
		set[s] = true
	}
	out := make([]string, 0, len(a))
	for _, s := range a {
		if set[s] {
			out = append(out, s)
		}
	}
	return out
}

// ErrScopeDisallowed indicates a valid scope is currently disabled by remote policy (M-R-11).
var ErrScopeDisallowed = errors.New("device: scope disabled by remote policy")

// IssuePATInput configures the canonical PAT creation flow shared by ops and authn (M-R-14).
type IssuePATInput struct {
	LibraryID       string
	Label           string
	Scopes          []string
	ToolAllowlist   []string // nil = unrestricted; non-nil empty = deny all MCP tools
	TTL             time.Duration
	AllowWriteScope bool
	AllowOnline     bool
	DryRun          bool
}

// IssueDerivedPATInput configures the canonical short-lived derived token flow (M-R-14).
type IssueDerivedPATInput struct {
	ParentTokenID   string
	ParentPlaintext string
	Label           string
	Scopes          []string // optional; defaults to parent scopes, must be subset
	ToolAllowlist   []string // optional; must not exceed parent allowlist
	TTL             time.Duration
	AllowWriteScope bool
	AllowOnline     bool
	DryRun          bool
}

// IssuedPAT pairs non-secret token metadata with the one-time plaintext token.
type IssuedPAT struct {
	Record    TokenRecord
	Plaintext string
}

// ValidateRemoteScopes verifies scopes against the fixed scope set and remote policy (M-R-07, M-R-11).
func ValidateRemoteScopes(scopes []string, allowWrite, allowOnline bool) ([]string, error) {
	norm := normalizeNonEmptySet(scopes)
	if len(norm) == 0 {
		return nil, fmt.Errorf("%w: at least one scope is required", ErrInvalidArgument)
	}
	for _, sc := range norm {
		if sc == "admin" || !ValidScope(sc) {
			return nil, fmt.Errorf("%w: unsupported scope %q", ErrInvalidArgument, sc)
		}
		if sc == ScopeWrite && !allowWrite {
			return nil, fmt.Errorf("%w: %s", ErrScopeDisallowed, sc)
		}
		if sc == ScopeOnline && !allowOnline {
			return nil, fmt.Errorf("%w: %s", ErrScopeDisallowed, sc)
		}
	}
	return norm, nil
}

// IssuePAT is the single canonical implementation for creating a personal access
// token (armp_ + 32 random bytes) bound to a library UUID, fixed scopes, and expiry.
// When DryRun is true, all library, TTL, and scope validations still run and no DB write occurs.
func (s *Store) IssuePAT(ctx context.Context, in IssuePATInput) (IssuedPAT, error) {
	if err := s.requireReadable(); err != nil {
		return IssuedPAT{}, err
	}
	libID := strings.TrimSpace(in.LibraryID)
	if libID == "" {
		return IssuedPAT{}, fmt.Errorf("%w: library_id is required", ErrInvalidArgument)
	}
	ttl := in.TTL
	if ttl == 0 {
		ttl = DefaultPATTTL
	}
	if ttl < MinPATTTL || ttl > MaxPATTTL {
		return IssuedPAT{}, fmt.Errorf("%w: PAT ttl must be between %s and %s", ErrInvalidArgument, MinPATTTL, MaxPATTTL)
	}
	scopes, err := ValidateRemoteScopes(in.Scopes, in.AllowWriteScope, in.AllowOnline)
	if err != nil {
		return IssuedPAT{}, err
	}
	lib, err := s.GetLibrary(ctx, libID)
	if err != nil {
		return IssuedPAT{}, err
	}
	if strings.TrimSpace(lib.LibraryUUID) == "" {
		return IssuedPAT{}, fmt.Errorf("%w: library %q has no bound library_uuid", ErrInvalidArgument, libID)
	}

	expiresAt := s.now().Add(ttl).UnixMilli()
	allowCopy := normalizeStringListPreserveNonNil(in.ToolAllowlist)
	if in.DryRun {
		return IssuedPAT{
			Record: TokenRecord{
				Kind:          TokenKindPAT,
				LibraryID:     lib.ID,
				LibraryUUID:   lib.LibraryUUID,
				Label:         strings.TrimSpace(in.Label),
				Scopes:        scopes,
				ToolAllowlist: allowCopy,
				ClientID:      "pat",
				ExpiresAt:     expiresAt,
			},
		}, nil
	}

	plain, err := GenerateOpaqueToken(PATPrefix)
	if err != nil {
		return IssuedPAT{}, err
	}
	rec, err := s.StoreTokenHash(ctx, StoreTokenInput{
		Kind:          TokenKindPAT,
		LibraryID:     lib.ID,
		Label:         in.Label,
		TokenHash:     HashToken(plain),
		Scopes:        scopes,
		ToolAllowlist: allowCopy,
		ClientID:      "pat",
		ExpiresAt:     expiresAt,
	})
	if err != nil {
		return IssuedPAT{}, err
	}
	return IssuedPAT{Record: rec, Plaintext: plain}, nil
}

// IssueDerivedPAT is the single canonical implementation for deriving a short-lived
// token from an existing PAT. Parent status, lifetime, scope subset, and tool
// allowlist subset are validated even when DryRun is true.
func (s *Store) IssueDerivedPAT(ctx context.Context, in IssueDerivedPATInput) (IssuedPAT, error) {
	if err := s.requireReadable(); err != nil {
		return IssuedPAT{}, err
	}
	if in.TTL <= 0 {
		return IssuedPAT{}, fmt.Errorf("%w: derived token ttl must be positive", ErrInvalidArgument)
	}

	var parent TokenRecord
	var err error
	switch {
	case strings.TrimSpace(in.ParentTokenID) != "":
		parent, err = s.GetTokenByID(ctx, in.ParentTokenID)
	case strings.TrimSpace(in.ParentPlaintext) != "":
		raw := strings.TrimSpace(in.ParentPlaintext)
		if !strings.HasPrefix(raw, PATPrefix) {
			return IssuedPAT{}, fmt.Errorf("%w: invalid parent PAT format", ErrTokenRevoked)
		}
		parent, err = s.LookupTokenByHash(ctx, HashToken(raw), TokenKindPAT)
	default:
		return IssuedPAT{}, fmt.Errorf("%w: parentTokenId or parentToken is required", ErrInvalidArgument)
	}
	if err != nil {
		return IssuedPAT{}, err
	}
	if parent.Kind != TokenKindPAT {
		return IssuedPAT{}, fmt.Errorf("%w: derived tokens may only be issued from a PAT", ErrInvalidArgument)
	}
	if parent.RevokedAt != nil {
		return IssuedPAT{}, ErrTokenRevoked
	}
	nowMs := s.nowMs()
	if nowMs >= parent.ExpiresAt {
		return IssuedPAT{}, ErrTokenExpired
	}
	if parent.ParentID != "" {
		if err := s.applyParentBounds(ctx, &parent, nowMs); err != nil {
			return IssuedPAT{}, err
		}
	}

	reqScopes := in.Scopes
	if len(reqScopes) == 0 {
		reqScopes = append([]string(nil), parent.Scopes...)
	}
	scopes, err := ValidateRemoteScopes(reqScopes, in.AllowWriteScope, in.AllowOnline)
	if err != nil {
		return IssuedPAT{}, err
	}
	if !isStringSubset(scopes, parent.Scopes) {
		return IssuedPAT{}, fmt.Errorf("%w: derived token scopes exceed parent", ErrInvalidArgument)
	}

	expiresAt := s.now().Add(in.TTL).UnixMilli()
	if expiresAt > parent.ExpiresAt {
		return IssuedPAT{}, fmt.Errorf("%w: derived token expiration exceeds parent", ErrInvalidArgument)
	}

	allowCopy := normalizeStringListPreserveNonNil(in.ToolAllowlist)
	if parent.ToolAllowlist != nil {
		if allowCopy == nil {
			allowCopy = append([]string(nil), parent.ToolAllowlist...)
		} else if !isStringSubset(allowCopy, parent.ToolAllowlist) {
			return IssuedPAT{}, fmt.Errorf("%w: derived token tool allowlist exceeds parent", ErrInvalidArgument)
		}
	}

	label := strings.TrimSpace(in.Label)
	if label == "" && parent.Label != "" {
		label = parent.Label + " (derived)"
	}

	if in.DryRun {
		return IssuedPAT{
			Record: TokenRecord{
				Kind:          TokenKindPAT,
				LibraryID:     parent.LibraryID,
				LibraryUUID:   parent.LibraryUUID,
				Label:         label,
				Scopes:        scopes,
				ToolAllowlist: allowCopy,
				ClientID:      "pat-derived",
				ParentID:      parent.ID,
				ExpiresAt:     expiresAt,
			},
		}, nil
	}

	plain, err := GenerateOpaqueToken(PATPrefix)
	if err != nil {
		return IssuedPAT{}, err
	}
	rec, err := s.StoreTokenHash(ctx, StoreTokenInput{
		Kind:          TokenKindPAT,
		LibraryID:     parent.LibraryID,
		Label:         label,
		TokenHash:     HashToken(plain),
		Scopes:        scopes,
		ToolAllowlist: allowCopy,
		ClientID:      "pat-derived",
		ParentID:      parent.ID,
		ExpiresAt:     expiresAt,
	})
	if err != nil {
		return IssuedPAT{}, err
	}
	return IssuedPAT{Record: rec, Plaintext: plain}, nil
}

package ops

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

// AuthDeviceStore abstracts device.db token, passkey, bootstrap link, OAuth client,
// and audit storage for local-only auth management operations (spec.md §22.2–22.5).
type AuthDeviceStore interface {
	PolicyRevision(ctx context.Context) (int64, error)
	IssuePAT(ctx context.Context, in device.IssuePATInput) (device.IssuedPAT, error)
	IssueDerivedPAT(ctx context.Context, in device.IssueDerivedPATInput) (device.IssuedPAT, error)
	ListTokens(ctx context.Context, libraryID string, includeRevoked bool) ([]device.TokenRecord, error)
	RevokeToken(ctx context.Context, tokenID, reason string) (device.RevokeTokenResult, error)
	RevokeTokenFamily(ctx context.Context, familyID, reason string) (int64, error)
	ListPasskeys(ctx context.Context, includeRevoked bool) ([]device.PasskeyRecord, error)
	RevokePasskey(ctx context.Context, id string) error
	IssueBootstrapLink(ctx context.Context, label string, ttl time.Duration, dryRun bool) (device.IssuedBootstrapLink, error)
	QueryAuditLogs(ctx context.Context, filter device.AuditFilter) ([]device.AuditEntry, error)
	GetOAuthClient(ctx context.Context, clientID string) (device.OAuthClientRecord, error)
	CreateOAuthClient(ctx context.Context, in device.OAuthClientRecord) (device.OAuthClientRecord, error)
	ListOAuthClients(ctx context.Context, includeRevoked bool) ([]device.OAuthClientRecord, error)
	RevokeOAuthClientWithResult(ctx context.Context, clientID string) (device.RevokeOAuthClientResult, error)
}

// AuthDeps holds dependencies for token.*, passkey.*, and audit.* operations.
type AuthDeps struct {
	Device           AuthDeviceStore
	DB               *store.DB
	Receipts         op.ReceiptStore
	AllowWriteScope  bool
	AllowOnline      bool
	OnTokenRevoked   func(tokenID string)
	OnFamilyRevoked  func(familyID string)
	OnPasskeyRevoked func(passkeyID string)
	memReceipts      *memReceiptStore
}

// TokenCreateIn is the input for token.create (M-R-14).
type TokenCreateIn struct {
	IdempotentMeta
	LibraryID     string   `json:"libraryId,omitzero" jsonschema:"Target library ID (defaults to caller library)"`
	Label         string   `json:"label,omitzero" jsonschema:"Human-readable label for this token"`
	Scopes        []string `json:"scopes" jsonschema:"Granted scopes (e.g. armari:read, armari:content)"`
	ToolAllowlist []string `json:"toolAllowlist,omitempty" jsonschema:"Optional MCP tool allowlist; omit for unrestricted"`
	TTLDays       int      `json:"ttlDays,omitzero" jsonschema:"Lifetime in days (default 90, max 365)"`
}

// TokenCreateOut is returned by token.create and token.issue.
// Plaintext is returned only once to the initial local caller and is never persisted.
type TokenCreateOut struct {
	Token     device.TokenRecord `json:"token"`
	Plaintext string             `json:"plaintext,omitzero"`
	DryRun    bool               `json:"dryRun,omitzero"`
}

// TokenIssueIn is the input for token.issue (derived short-lived token, M-R-14).
type TokenIssueIn struct {
	IdempotentMeta
	ParentTokenID string   `json:"parentTokenId" jsonschema:"Parent PAT ID whose bounds this token inherits"`
	Label         string   `json:"label,omitzero" jsonschema:"Optional label for derived token"`
	Scopes        []string `json:"scopes,omitempty" jsonschema:"Optional narrower scope subset (defaults to parent scopes)"`
	ToolAllowlist []string `json:"toolAllowlist,omitempty" jsonschema:"Optional narrower MCP tool allowlist"`
	TTLSeconds    int64    `json:"ttlSeconds" jsonschema:"Short-lived token lifetime in seconds"`
}

// TokenListIn is the input for token.list.
type TokenListIn struct {
	LibraryID      string `json:"libraryId,omitzero" jsonschema:"Optional library ID filter"`
	IncludeRevoked bool   `json:"includeRevoked,omitzero" jsonschema:"Include revoked tokens"`
}

// TokenListOut is the output for token.list (never includes plaintext or hashes).
type TokenListOut struct {
	Items []device.TokenRecord `json:"items"`
}

// TokenRevokeIn is the input for token.revoke.
type TokenRevokeIn struct {
	IdempotentMeta
	TokenID  string `json:"tokenId,omitzero" jsonschema:"Token ID to revoke (also revokes derived tokens and OAuth grant family)"`
	FamilyID string `json:"familyId,omitzero" jsonschema:"OAuth token family ID to revoke entirely"`
	Reason   string `json:"reason,omitzero" jsonschema:"Optional revocation reason"`
}

// TokenRevokeOut is the output for token.revoke.
type TokenRevokeOut struct {
	Revoked        bool  `json:"revoked"`
	RevokedCount   int64 `json:"revokedCount,omitzero"`
	PolicyRevision int64 `json:"policyRevision,omitzero"`
	DryRun         bool  `json:"dryRun,omitzero"`
}

// PasskeyListIn is the input for passkey.list.
type PasskeyListIn struct {
	IncludeRevoked bool `json:"includeRevoked,omitzero" jsonschema:"Include revoked passkeys"`
}

// PasskeyView is a non-secret view of an enrolled owner passkey.
type PasskeyView struct {
	ID           string `json:"id"`
	CredentialID string `json:"credentialId"`
	Label        string `json:"label,omitzero"`
	CreatedAt    int64  `json:"createdAt"`
	LastUsedAt   *int64 `json:"lastUsedAt,omitzero"`
	RevokedAt    *int64 `json:"revokedAt,omitzero"`
}

// PasskeyListOut is the output for passkey.list.
type PasskeyListOut struct {
	Items []PasskeyView `json:"items"`
}

// PasskeyRevokeIn is the input for passkey.revoke.
type PasskeyRevokeIn struct {
	IdempotentMeta
	PasskeyID string `json:"passkeyId" jsonschema:"Passkey ID to revoke"`
}

// PasskeyRevokeOut is the output for passkey.revoke.
type PasskeyRevokeOut struct {
	PasskeyID      string `json:"passkeyId"`
	Revoked        bool   `json:"revoked"`
	PolicyRevision int64  `json:"policyRevision,omitzero"`
	DryRun         bool   `json:"dryRun,omitzero"`
}

// PasskeyBootstrapIn is the input for passkey.bootstrap (one-time local link, M-R-21).
type PasskeyBootstrapIn struct {
	IdempotentMeta
	Label      string `json:"label,omitzero" jsonschema:"Optional label describing the device being enrolled"`
	TTLSeconds int64  `json:"ttlSeconds,omitzero" jsonschema:"Link validity in seconds (default 900, max 86400)"`
}

// PasskeyBootstrapOut is returned by passkey.bootstrap. Token and Path are returned
// only once and never stored in receipts.
type PasskeyBootstrapOut struct {
	Link   device.BootstrapLinkRecord `json:"link"`
	Token  string                     `json:"token,omitzero"`
	Path   string                     `json:"path,omitzero"`
	DryRun bool                       `json:"dryRun,omitzero"`
}

// AuditListIn is the input for audit.list (M-R-24).
type AuditListIn struct {
	LibraryID  string `json:"libraryId,omitzero" jsonschema:"Optional library ID filter"`
	AuthFailed *bool  `json:"authFailed,omitzero" jsonschema:"Filter by auth failure entries"`
	Limit      int    `json:"limit,omitzero" jsonschema:"Maximum entries to return (default 200, max 1000)"`
}

// AuditListOut is the output for audit.list.
type AuditListOut struct {
	Items []device.AuditEntry `json:"items"`
}

// OAuthClientListIn is the input for oauth-client.list (M-R-20).
type OAuthClientListIn struct {
	IncludeRevoked bool `json:"includeRevoked,omitzero" jsonschema:"Include revoked OAuth clients"`
}

// OAuthClientListOut is the output for oauth-client.list (never includes secret hashes).
type OAuthClientListOut struct {
	Items []device.OAuthClientRecord `json:"items"`
}

// OAuthClientCreateIn is the input for oauth-client.create (M-R-20).
type OAuthClientCreateIn struct {
	IdempotentMeta
	ClientID                string   `json:"clientId,omitzero" jsonschema:"Optional custom client ID; generated automatically when omitted"`
	Name                    string   `json:"name" jsonschema:"Human-readable OAuth client name"`
	RedirectURIs            []string `json:"redirectUris" jsonschema:"Registered redirect URIs (https, loopback http, or custom scheme)"`
	Confidential            *bool    `json:"confidential,omitzero" jsonschema:"Create a confidential client and generate a one-time client secret (defaults to public PKCE)"`
	TokenEndpointAuthMethod string   `json:"tokenEndpointAuthMethod,omitzero" jsonschema:"Optional auth method: none, client_secret_post, or client_secret_basic"`
	Scopes                  []string `json:"scopes,omitempty" jsonschema:"Allowed OAuth scopes (defaults to armari:read and armari:content)"`
}

// OAuthClientCreateOut is returned by oauth-client.create.
// ClientSecret is returned only once for confidential clients and never persisted in receipts.
type OAuthClientCreateOut struct {
	Client       device.OAuthClientRecord `json:"client"`
	ClientSecret string                   `json:"clientSecret,omitzero"`
	DryRun       bool                     `json:"dryRun,omitzero"`
}

// OAuthClientRevokeIn is the input for oauth-client.revoke (M-R-20).
type OAuthClientRevokeIn struct {
	IdempotentMeta
	ClientID string `json:"clientId" jsonschema:"OAuth client ID to revoke (also revokes issued tokens)"`
}

// OAuthClientRevokeOut is the output for oauth-client.revoke.
type OAuthClientRevokeOut struct {
	ClientID       string `json:"clientId"`
	Revoked        bool   `json:"revoked"`
	PolicyRevision int64  `json:"policyRevision,omitzero"`
	DryRun         bool   `json:"dryRun,omitzero"`
}

// RegisterAuth registers local-only token.*, passkey.*, and audit.* operations on r.
func RegisterAuth(r *op.Registry, deps AuthDeps) error {
	if deps.memReceipts == nil {
		deps.memReceipts = newMemReceiptStore()
	}
	localOnlySurfaces := op.Surfaces{
		Desktop: op.On(),
		CLI:     op.On(),
		MCP:     op.Off(op.ReasonSecurity),
		HTTP:    op.LocalOnly(),
	}

	if err := op.Register(r, op.Spec{
		Name:           "token.create",
		Description:    "Create a personal access token (armp_) bound to a library with fixed scopes and expiry.",
		Surfaces:       localOnlySurfaces,
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in TokenCreateIn) (TokenCreateOut, error) {
		return handleTokenCreate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "token.issue",
		Description:    "Derive a short-lived token bounded by an existing PAT's lifetime, scopes, and tool allowlist.",
		Surfaces:       localOnlySurfaces,
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in TokenIssueIn) (TokenCreateOut, error) {
		return handleTokenIssue(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "token.list",
		Description:    "List stored remote token metadata without returning token values or hashes.",
		Surfaces:       localOnlySurfaces,
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in TokenListIn) (TokenListOut, error) {
		if deps.Device == nil {
			return TokenListOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
		}
		libID, err := resolveAuthLibraryID(ctx, deps.Device, caller, in.LibraryID, false)
		if err != nil {
			return TokenListOut{}, err
		}
		items, err := deps.Device.ListTokens(ctx, libID, in.IncludeRevoked)
		if err != nil {
			return TokenListOut{}, mapAuthDeviceErr(err)
		}
		if items == nil {
			items = []device.TokenRecord{}
		}
		return TokenListOut{Items: items}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "token.revoke",
		Description:    "Immediately revoke a remote token (and derived children) or an entire OAuth grant family.",
		Surfaces:       localOnlySurfaces,
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
		Destructive:    true,
	}, func(ctx context.Context, caller op.Caller, in TokenRevokeIn) (TokenRevokeOut, error) {
		return handleTokenRevoke(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "passkey.list",
		Description:    "List enrolled owner WebAuthn passkey metadata.",
		Surfaces:       localOnlySurfaces,
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, _ op.Caller, in PasskeyListIn) (PasskeyListOut, error) {
		if deps.Device == nil {
			return PasskeyListOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
		}
		recs, err := deps.Device.ListPasskeys(ctx, in.IncludeRevoked)
		if err != nil {
			return PasskeyListOut{}, mapAuthDeviceErr(err)
		}
		out := make([]PasskeyView, 0, len(recs))
		for _, rec := range recs {
			out = append(out, PasskeyView{
				ID:           rec.ID,
				CredentialID: rec.CredentialID,
				Label:        rec.Label,
				CreatedAt:    rec.CreatedAt,
				LastUsedAt:   rec.LastUsedAt,
				RevokedAt:    rec.RevokedAt,
			})
		}
		return PasskeyListOut{Items: out}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "passkey.revoke",
		Description:    "Revoke an enrolled owner WebAuthn passkey.",
		Surfaces:       localOnlySurfaces,
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
		Destructive:    true,
	}, func(ctx context.Context, caller op.Caller, in PasskeyRevokeIn) (PasskeyRevokeOut, error) {
		return handlePasskeyRevoke(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "passkey.bootstrap",
		Description:    "Generate a locally-issued one-time link for initial owner login and passkey enrollment.",
		Surfaces:       localOnlySurfaces,
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in PasskeyBootstrapIn) (PasskeyBootstrapOut, error) {
		return handlePasskeyBootstrap(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "audit.list",
		Description:    "Query privacy-safe remote access and authentication audit log records.",
		Surfaces:       localOnlySurfaces,
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, caller op.Caller, in AuditListIn) (AuditListOut, error) {
		if deps.Device == nil {
			return AuditListOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 200
		}
		if limit > 1000 {
			limit = 1000
		}
		libID, err := resolveAuthLibraryID(ctx, deps.Device, caller, in.LibraryID, false)
		if err != nil {
			return AuditListOut{}, err
		}
		items, err := deps.Device.QueryAuditLogs(ctx, device.AuditFilter{
			LibraryID:  libID,
			AuthFailed: in.AuthFailed,
			Limit:      limit,
		})
		if err != nil {
			return AuditListOut{}, mapAuthDeviceErr(err)
		}
		if items == nil {
			items = []device.AuditEntry{}
		}
		return AuditListOut{Items: items}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "oauth-client.list",
		Description:    "List pre-registered, CIMD, and DCR OAuth 2.1 clients without returning secret hashes.",
		Surfaces:       localOnlySurfaces,
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, _ op.Caller, in OAuthClientListIn) (OAuthClientListOut, error) {
		if deps.Device == nil {
			return OAuthClientListOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
		}
		items, err := deps.Device.ListOAuthClients(ctx, in.IncludeRevoked)
		if err != nil {
			return OAuthClientListOut{}, mapAuthDeviceErr(err)
		}
		if items == nil {
			items = []device.OAuthClientRecord{}
		}
		return OAuthClientListOut{Items: items}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "oauth-client.create",
		Description:    "Pre-register a local OAuth 2.1 client (public PKCE or confidential with one-time client secret).",
		Surfaces:       localOnlySurfaces,
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in OAuthClientCreateIn) (OAuthClientCreateOut, error) {
		return handleOAuthClientCreate(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "oauth-client.revoke",
		Description:    "Revoke an OAuth 2.1 client and all tokens issued to it.",
		Surfaces:       localOnlySurfaces,
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
		Destructive:    true,
	}, func(ctx context.Context, caller op.Caller, in OAuthClientRevokeIn) (OAuthClientRevokeOut, error) {
		return handleOAuthClientRevoke(ctx, deps, caller, in)
	})
}

func handleTokenCreate(ctx context.Context, deps AuthDeps, caller op.Caller, in TokenCreateIn) (TokenCreateOut, error) {
	if deps.Device == nil {
		return TokenCreateOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
	}
	libID, err := resolveAuthLibraryID(ctx, deps.Device, caller, in.LibraryID, true)
	if err != nil {
		return TokenCreateOut{}, err
	}
	if in.TTLDays < 0 {
		return TokenCreateOut{}, errs.New(errs.CodeInvalidArgument, "ttlDays must be positive").WithCommitState(errs.CommitNotCommitted)
	}
	ttl := time.Duration(in.TTLDays) * 24 * time.Hour

	issueIn := device.IssuePATInput{
		LibraryID:       libID,
		Label:           in.Label,
		Scopes:          in.Scopes,
		ToolAllowlist:   in.ToolAllowlist,
		TTL:             ttl,
		AllowWriteScope: deps.AllowWriteScope,
		AllowOnline:     deps.AllowOnline,
		DryRun:          in.DryRun,
	}
	if in.DryRun {
		issued, err := deps.Device.IssuePAT(ctx, issueIn)
		if err != nil {
			return TokenCreateOut{}, mapAuthDeviceErr(err)
		}
		return TokenCreateOut{Token: issued.Record, DryRun: true}, nil
	}

	inputHash, err := hashOpInput(struct {
		LibraryID     string
		Label         string
		Scopes        []string
		ToolAllowlist []string
		TTLDays       int
	}{libID, strings.TrimSpace(in.Label), in.Scopes, in.ToolAllowlist, in.TTLDays})
	if err != nil {
		return TokenCreateOut{}, err
	}

	out, _, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		deps.memReceipts,
		newIdempotentReceiptKey(caller, "token.create", in.IdempotentMeta),
		inputHash,
		func() (TokenCreateOut, TokenCreateOut, error) {
			issued, err := deps.Device.IssuePAT(ctx, issueIn)
			if err != nil {
				return TokenCreateOut{}, TokenCreateOut{}, mapAuthDeviceErr(err)
			}
			sanitized := TokenCreateOut{Token: issued.Record}
			resp := TokenCreateOut{Token: issued.Record, Plaintext: issued.Plaintext}
			return resp, sanitized, nil
		},
	)
	return out, err
}

func handleTokenIssue(ctx context.Context, deps AuthDeps, caller op.Caller, in TokenIssueIn) (TokenCreateOut, error) {
	if deps.Device == nil {
		return TokenCreateOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
	}
	issueIn := device.IssueDerivedPATInput{
		ParentTokenID:   in.ParentTokenID,
		Label:           in.Label,
		Scopes:          in.Scopes,
		ToolAllowlist:   in.ToolAllowlist,
		TTL:             time.Duration(in.TTLSeconds) * time.Second,
		AllowWriteScope: deps.AllowWriteScope,
		AllowOnline:     deps.AllowOnline,
		DryRun:          in.DryRun,
	}
	if in.DryRun {
		issued, err := deps.Device.IssueDerivedPAT(ctx, issueIn)
		if err != nil {
			return TokenCreateOut{}, mapAuthDeviceErr(err)
		}
		return TokenCreateOut{Token: issued.Record, DryRun: true}, nil
	}

	inputHash, err := hashOpInput(struct {
		ParentTokenID string
		Label         string
		Scopes        []string
		ToolAllowlist []string
		TTLSeconds    int64
	}{strings.TrimSpace(in.ParentTokenID), strings.TrimSpace(in.Label), in.Scopes, in.ToolAllowlist, in.TTLSeconds})
	if err != nil {
		return TokenCreateOut{}, err
	}

	out, _, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		deps.memReceipts,
		newIdempotentReceiptKey(caller, "token.issue", in.IdempotentMeta),
		inputHash,
		func() (TokenCreateOut, TokenCreateOut, error) {
			issued, err := deps.Device.IssueDerivedPAT(ctx, issueIn)
			if err != nil {
				return TokenCreateOut{}, TokenCreateOut{}, mapAuthDeviceErr(err)
			}
			sanitized := TokenCreateOut{Token: issued.Record}
			resp := TokenCreateOut{Token: issued.Record, Plaintext: issued.Plaintext}
			return resp, sanitized, nil
		},
	)
	return out, err
}

func handleTokenRevoke(ctx context.Context, deps AuthDeps, caller op.Caller, in TokenRevokeIn) (TokenRevokeOut, error) {
	if deps.Device == nil {
		return TokenRevokeOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
	}
	tokenID := strings.TrimSpace(in.TokenID)
	familyID := strings.TrimSpace(in.FamilyID)
	if (tokenID == "") == (familyID == "") {
		return TokenRevokeOut{}, errs.New(errs.CodeInvalidArgument, "specify exactly one of tokenId or familyId").WithCommitState(errs.CommitNotCommitted)
	}
	if in.DryRun {
		return TokenRevokeOut{Revoked: false, DryRun: true}, nil
	}
	inputHash, err := hashOpInput(struct {
		TokenID  string
		FamilyID string
		Reason   string
	}{tokenID, familyID, strings.TrimSpace(in.Reason)})
	if err != nil {
		return TokenRevokeOut{}, err
	}

	out, _, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		deps.memReceipts,
		newIdempotentReceiptKey(caller, "token.revoke", in.IdempotentMeta),
		inputHash,
		func() (TokenRevokeOut, TokenRevokeOut, error) {
			var count int64
			if tokenID != "" {
				revRes, err := deps.Device.RevokeToken(ctx, tokenID, in.Reason)
				if err != nil {
					return TokenRevokeOut{}, TokenRevokeOut{}, mapAuthDeviceErr(err)
				}
				count = revRes.RevokedCount
				if deps.OnTokenRevoked != nil {
					deps.OnTokenRevoked(tokenID)
				}
				if revRes.FamilyID != "" && deps.OnFamilyRevoked != nil {
					deps.OnFamilyRevoked(revRes.FamilyID)
				}
			} else {
				var err error
				count, err = deps.Device.RevokeTokenFamily(ctx, familyID, in.Reason)
				if err != nil {
					return TokenRevokeOut{}, TokenRevokeOut{}, mapAuthDeviceErr(err)
				}
				if deps.OnFamilyRevoked != nil {
					deps.OnFamilyRevoked(familyID)
				}
			}
			rev, _ := deps.Device.PolicyRevision(ctx)
			res := TokenRevokeOut{Revoked: true, RevokedCount: count, PolicyRevision: rev}
			return res, res, nil
		},
	)
	return out, err
}

func handlePasskeyRevoke(ctx context.Context, deps AuthDeps, caller op.Caller, in PasskeyRevokeIn) (PasskeyRevokeOut, error) {
	if deps.Device == nil {
		return PasskeyRevokeOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
	}
	id := strings.TrimSpace(in.PasskeyID)
	if id == "" {
		return PasskeyRevokeOut{}, errs.New(errs.CodeInvalidArgument, "passkeyId is required").WithCommitState(errs.CommitNotCommitted)
	}
	if in.DryRun {
		return PasskeyRevokeOut{PasskeyID: id, Revoked: false, DryRun: true}, nil
	}
	inputHash, err := hashOpInput(struct{ PasskeyID string }{id})
	if err != nil {
		return PasskeyRevokeOut{}, err
	}
	out, _, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		deps.memReceipts,
		newIdempotentReceiptKey(caller, "passkey.revoke", in.IdempotentMeta),
		inputHash,
		func() (PasskeyRevokeOut, PasskeyRevokeOut, error) {
			if err := deps.Device.RevokePasskey(ctx, id); err != nil {
				return PasskeyRevokeOut{}, PasskeyRevokeOut{}, mapAuthDeviceErr(err)
			}
			if deps.OnPasskeyRevoked != nil {
				deps.OnPasskeyRevoked(id)
			}
			rev, _ := deps.Device.PolicyRevision(ctx)
			res := PasskeyRevokeOut{PasskeyID: id, Revoked: true, PolicyRevision: rev}
			return res, res, nil
		},
	)
	return out, err
}

func handlePasskeyBootstrap(ctx context.Context, deps AuthDeps, caller op.Caller, in PasskeyBootstrapIn) (PasskeyBootstrapOut, error) {
	if deps.Device == nil {
		return PasskeyBootstrapOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
	}
	if in.TTLSeconds < 0 {
		return PasskeyBootstrapOut{}, errs.New(errs.CodeInvalidArgument, "ttlSeconds must be positive").WithCommitState(errs.CommitNotCommitted)
	}
	ttl := time.Duration(in.TTLSeconds) * time.Second
	if in.DryRun {
		issued, err := deps.Device.IssueBootstrapLink(ctx, in.Label, ttl, true)
		if err != nil {
			return PasskeyBootstrapOut{}, mapAuthDeviceErr(err)
		}
		return PasskeyBootstrapOut{Link: issued.Record, DryRun: true}, nil
	}

	inputHash, err := hashOpInput(struct {
		Label      string
		TTLSeconds int64
	}{strings.TrimSpace(in.Label), in.TTLSeconds})
	if err != nil {
		return PasskeyBootstrapOut{}, err
	}
	out, _, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		deps.memReceipts,
		newIdempotentReceiptKey(caller, "passkey.bootstrap", in.IdempotentMeta),
		inputHash,
		func() (PasskeyBootstrapOut, PasskeyBootstrapOut, error) {
			issued, err := deps.Device.IssueBootstrapLink(ctx, in.Label, ttl, false)
			if err != nil {
				return PasskeyBootstrapOut{}, PasskeyBootstrapOut{}, mapAuthDeviceErr(err)
			}
			sanitized := PasskeyBootstrapOut{Link: issued.Record}
			resp := PasskeyBootstrapOut{
				Link:  issued.Record,
				Token: issued.Token,
				Path:  issued.Path,
			}
			return resp, sanitized, nil
		},
	)
	return out, err
}

func resolveOAuthClientAuthMethod(confidential *bool, rawMethod string) (string, error) {
	authMethod := strings.TrimSpace(rawMethod)
	switch authMethod {
	case "":
		if confidential != nil && *confidential {
			return "client_secret_post", nil
		}
		return "none", nil
	case "none":
		if confidential != nil && *confidential {
			return "", errs.New(errs.CodeInvalidArgument, "confidential OAuth client cannot use tokenEndpointAuthMethod 'none'").WithCommitState(errs.CommitNotCommitted)
		}
		return "none", nil
	case "client_secret_post", "client_secret_basic":
		if confidential != nil && !*confidential {
			return "", errs.New(errs.CodeInvalidArgument, "non-confidential OAuth client cannot use confidential tokenEndpointAuthMethod").WithCommitState(errs.CommitNotCommitted)
		}
		return authMethod, nil
	default:
		return "", errs.New(errs.CodeInvalidArgument, "unsupported tokenEndpointAuthMethod").WithCommitState(errs.CommitNotCommitted)
	}
}

func handleOAuthClientCreate(ctx context.Context, deps AuthDeps, caller op.Caller, in OAuthClientCreateIn) (OAuthClientCreateOut, error) {
	if deps.Device == nil {
		return OAuthClientCreateOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return OAuthClientCreateOut{}, errs.New(errs.CodeInvalidArgument, "name is required").WithCommitState(errs.CommitNotCommitted)
	}
	requestedClientID := strings.TrimSpace(in.ClientID)
	if requestedClientID != "" && (len(requestedClientID) > 256 || strings.ContainsAny(requestedClientID, " \t\r\n")) {
		return OAuthClientCreateOut{}, errs.New(errs.CodeInvalidArgument, "invalid clientId").WithCommitState(errs.CommitNotCommitted)
	}
	redirects, err := device.NormalizeOAuthRedirectURIs(in.RedirectURIs)
	if err != nil {
		return OAuthClientCreateOut{}, mapAuthDeviceErr(err)
	}
	authMethod, err := resolveOAuthClientAuthMethod(in.Confidential, in.TokenEndpointAuthMethod)
	if err != nil {
		return OAuthClientCreateOut{}, err
	}
	scopes := in.Scopes
	if len(scopes) == 0 {
		scopes = []string{device.ScopeRead, device.ScopeContent}
	}
	normScopes, err := device.ValidateRemoteScopes(scopes, deps.AllowWriteScope, deps.AllowOnline)
	if err != nil {
		return OAuthClientCreateOut{}, mapAuthDeviceErr(err)
	}

	previewID := requestedClientID
	if previewID == "" {
		previewID = "dry-run"
	}
	if in.DryRun {
		if requestedClientID != "" {
			if _, gErr := deps.Device.GetOAuthClient(ctx, requestedClientID); gErr == nil {
				return OAuthClientCreateOut{}, errs.New(errs.CodeAlreadyExists, "oauth client already exists").WithCommitState(errs.CommitNotCommitted)
			} else if !errors.Is(gErr, device.ErrNotFound) {
				return OAuthClientCreateOut{}, mapAuthDeviceErr(gErr)
			}
		}
		return OAuthClientCreateOut{
			Client: device.OAuthClientRecord{
				ClientID:                previewID,
				Kind:                    device.OAuthClientPreregistered,
				Name:                    name,
				RedirectURIs:            redirects,
				TokenEndpointAuthMethod: authMethod,
				GrantTypes:              []string{"authorization_code", "refresh_token"},
				ResponseTypes:           []string{"code"},
				Scopes:                  normScopes,
			},
			DryRun: true,
		}, nil
	}

	inputHash, err := hashOpInput(struct {
		ClientID                string
		Name                    string
		RedirectURIs            []string
		TokenEndpointAuthMethod string
		Scopes                  []string
	}{requestedClientID, name, redirects, authMethod, normScopes})
	if err != nil {
		return OAuthClientCreateOut{}, err
	}

	out, _, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		deps.memReceipts,
		newIdempotentReceiptKey(caller, "oauth-client.create", in.IdempotentMeta),
		inputHash,
		func() (OAuthClientCreateOut, OAuthClientCreateOut, error) {
			clientID := requestedClientID
			if clientID == "" {
				var err error
				clientID, err = device.GenerateOpaqueToken(device.OAuthClientIDPrefix)
				if err != nil {
					return OAuthClientCreateOut{}, OAuthClientCreateOut{}, errs.Wrap(errs.CodeInternal, "generate client id", err)
				}
			}
			var clientSecret, secretHash string
			if authMethod != "none" {
				var err error
				clientSecret, err = device.GenerateOpaqueToken(device.OAuthClientSecretPrefix)
				if err != nil {
					return OAuthClientCreateOut{}, OAuthClientCreateOut{}, errs.Wrap(errs.CodeInternal, "generate client secret", err)
				}
				secretHash = device.HashToken(clientSecret)
			}
			rec, err := deps.Device.CreateOAuthClient(ctx, device.OAuthClientRecord{
				ClientID:                clientID,
				Kind:                    device.OAuthClientPreregistered,
				Name:                    name,
				RedirectURIs:            redirects,
				SecretHash:              secretHash,
				TokenEndpointAuthMethod: authMethod,
				GrantTypes:              []string{"authorization_code", "refresh_token"},
				ResponseTypes:           []string{"code"},
				Scopes:                  normScopes,
			})
			if err != nil {
				return OAuthClientCreateOut{}, OAuthClientCreateOut{}, mapAuthDeviceErr(err)
			}
			sanitized := OAuthClientCreateOut{Client: rec}
			resp := OAuthClientCreateOut{Client: rec, ClientSecret: clientSecret}
			return resp, sanitized, nil
		},
	)
	return out, err
}

func handleOAuthClientRevoke(ctx context.Context, deps AuthDeps, caller op.Caller, in OAuthClientRevokeIn) (OAuthClientRevokeOut, error) {
	if deps.Device == nil {
		return OAuthClientRevokeOut{}, errs.New(errs.CodeUnavailable, "device store is not configured")
	}
	clientID := strings.TrimSpace(in.ClientID)
	if clientID == "" {
		return OAuthClientRevokeOut{}, errs.New(errs.CodeInvalidArgument, "clientId is required").WithCommitState(errs.CommitNotCommitted)
	}
	if in.DryRun {
		if _, err := deps.Device.GetOAuthClient(ctx, clientID); err != nil {
			return OAuthClientRevokeOut{}, mapAuthDeviceErr(err)
		}
		return OAuthClientRevokeOut{ClientID: clientID, Revoked: false, DryRun: true}, nil
	}
	inputHash, err := hashOpInput(struct{ ClientID string }{clientID})
	if err != nil {
		return OAuthClientRevokeOut{}, err
	}
	out, _, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		deps.memReceipts,
		newIdempotentReceiptKey(caller, "oauth-client.revoke", in.IdempotentMeta),
		inputHash,
		func() (OAuthClientRevokeOut, OAuthClientRevokeOut, error) {
			revRes, err := deps.Device.RevokeOAuthClientWithResult(ctx, clientID)
			if err != nil {
				return OAuthClientRevokeOut{}, OAuthClientRevokeOut{}, mapAuthDeviceErr(err)
			}
			if deps.OnTokenRevoked != nil {
				for _, tokID := range revRes.TokenIDs {
					deps.OnTokenRevoked(tokID)
				}
			}
			if deps.OnFamilyRevoked != nil {
				for _, famID := range revRes.FamilyIDs {
					deps.OnFamilyRevoked(famID)
				}
			}
			rev, _ := deps.Device.PolicyRevision(ctx)
			res := OAuthClientRevokeOut{ClientID: clientID, Revoked: true, PolicyRevision: rev}
			return res, res, nil
		},
	)
	return out, err
}

func resolveAuthLibraryID(ctx context.Context, dev AuthDeviceStore, caller op.Caller, explicit string, required bool) (string, error) {
	callerRaw := strings.TrimSpace(caller.LibraryID)
	explicitRaw := strings.TrimSpace(explicit)
	resolver, hasResolver := dev.(interface {
		GetLibrary(ctx context.Context, idOrName string) (device.LibraryBinding, error)
	})

	var callerCanonical string
	if callerRaw != "" {
		if hasResolver {
			cb, err := resolver.GetLibrary(ctx, callerRaw)
			if err == nil {
				callerCanonical = cb.ID
			} else if !errors.Is(err, device.ErrNotFound) {
				return "", mapAuthDeviceErr(err)
			} else if required && explicitRaw == "" {
				return "", mapAuthDeviceErr(err)
			}
		} else {
			callerCanonical = callerRaw
		}
	}

	if explicitRaw != "" {
		if hasResolver {
			eb, err := resolver.GetLibrary(ctx, explicitRaw)
			if err != nil {
				return "", mapAuthDeviceErr(err)
			}
			if callerCanonical != "" && eb.ID != callerCanonical {
				return "", errs.New(errs.CodePolicyDenied, "libraryId does not match caller library").WithCommitState(errs.CommitNotCommitted)
			}
			if callerRaw != "" && callerCanonical == "" && explicitRaw != callerRaw && eb.ID != callerRaw {
				return "", errs.New(errs.CodePolicyDenied, "libraryId does not match caller library").WithCommitState(errs.CommitNotCommitted)
			}
			return eb.ID, nil
		}
		if callerCanonical != "" && explicitRaw != callerCanonical {
			return "", errs.New(errs.CodePolicyDenied, "libraryId does not match caller library").WithCommitState(errs.CommitNotCommitted)
		}
		return explicitRaw, nil
	}

	if required {
		if callerCanonical == "" {
			return "", errs.New(errs.CodeInvalidArgument, "libraryId is required").WithCommitState(errs.CommitNotCommitted)
		}
		return callerCanonical, nil
	}
	return "", nil
}

func mapAuthDeviceErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, device.ErrScopeDisallowed):
		return errs.Wrap(errs.CodePolicyDenied, err.Error(), err).WithCommitState(errs.CommitNotCommitted)
	case errors.Is(err, device.ErrInvalidArgument):
		return errs.Wrap(errs.CodeInvalidArgument, err.Error(), err).WithCommitState(errs.CommitNotCommitted)
	case errors.Is(err, device.ErrNotFound):
		return errs.Wrap(errs.CodeNotFound, err.Error(), err).WithCommitState(errs.CommitNotCommitted)
	case errors.Is(err, device.ErrAlreadyExists):
		return errs.Wrap(errs.CodeAlreadyExists, err.Error(), err).WithCommitState(errs.CommitNotCommitted)
	case errors.Is(err, device.ErrTokenExpired), errors.Is(err, device.ErrTokenRevoked):
		return errs.Wrap(errs.CodeUnauthenticated, err.Error(), err).WithCommitState(errs.CommitNotCommitted)
	default:
		return errs.Wrap(errs.CodeInternal, err.Error(), err)
	}
}

package device_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/device"
)

func openAuthTestDeviceStore(t *testing.T, clock *time.Time) (*device.Store, device.LibraryBinding) {
	t.Helper()
	dir := t.TempDir()
	st, err := device.Open(context.Background(), dir, device.Options{
		Now: func() time.Time { return *clock },
	})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	lib, err := st.RegisterLibrary(context.Background(), device.RegisterLibraryInput{
		Name:          "main",
		LibraryUUID:   "01950000-0000-7000-8000-000000000001",
		DBPath:        filepath.Join(dir, "lib.sqlite"),
		AttachmentDir: filepath.Join(dir, "files"),
		NetworkMode:   device.NetworkNoUpstream,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}
	return st, lib
}

func TestPasskeysOwnerCredentialRotationInvalidatesAll(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	st, _ := openAuthTestDeviceStore(t, &now)
	ctx := context.Background()

	hash1 := device.HashToken("owner-secret-1")
	if _, err := st.SetOwnerCredentialHash(ctx, hash1); err != nil {
		t.Fatalf("SetOwnerCredentialHash: %v", err)
	}

	pk, err := st.StorePasskey(ctx, device.StorePasskeyInput{
		CredentialID:   "cred-1",
		OwnerCredHash:  hash1,
		Label:          "MacBook TouchID",
		CredentialJSON: []byte(`{"id":"Y3JlZC0x"}`),
	})
	if err != nil {
		t.Fatalf("StorePasskey: %v", err)
	}

	sessHash := device.HashToken("session-1")
	if _, err := st.CreateOwnerSession(ctx, sessHash, hash1, pk.ID, now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatalf("CreateOwnerSession: %v", err)
	}

	if _, err := st.LookupOwnerSession(ctx, sessHash); err != nil {
		t.Fatalf("LookupOwnerSession before rotation: %v", err)
	}
	if _, err := st.GetPasskeyByCredentialID(ctx, "cred-1"); err != nil {
		t.Fatalf("GetPasskeyByCredentialID before rotation: %v", err)
	}

	// Rotate owner credential -> all passkeys and owner sessions must immediately fail (M-R-21).
	hash2 := device.HashToken("owner-secret-2")
	if _, err := st.SetOwnerCredentialHash(ctx, hash2); err != nil {
		t.Fatalf("SetOwnerCredentialHash rotate: %v", err)
	}

	if _, err := st.GetPasskeyByCredentialID(ctx, "cred-1"); !errors.Is(err, device.ErrTokenRevoked) {
		t.Fatalf("expected ErrTokenRevoked after owner credential change, got %v", err)
	}
	if _, err := st.LookupOwnerSession(ctx, sessHash); !errors.Is(err, device.ErrTokenRevoked) {
		t.Fatalf("expected ErrTokenRevoked for session after owner credential change, got %v", err)
	}
	active, err := st.ListPasskeys(ctx, false)
	if err != nil {
		t.Fatalf("ListPasskeys: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("expected 0 active passkeys after owner credential rotation, got %d", len(active))
	}
}

func TestBootstrapLinkSingleUseAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	st, _ := openAuthTestDeviceStore(t, &now)
	ctx := context.Background()

	h1 := device.HashToken("boot-1")
	if _, err := st.CreateBootstrapLink(ctx, h1, "laptop", now.Add(10*time.Minute).UnixMilli()); err != nil {
		t.Fatalf("CreateBootstrapLink: %v", err)
	}
	if _, err := st.ConsumeBootstrapLink(ctx, h1); err != nil {
		t.Fatalf("ConsumeBootstrapLink 1st: %v", err)
	}
	if _, err := st.ConsumeBootstrapLink(ctx, h1); !errors.Is(err, device.ErrTokenReused) {
		t.Fatalf("ConsumeBootstrapLink 2nd: want ErrTokenReused, got %v", err)
	}

	h2 := device.HashToken("boot-2")
	if _, err := st.CreateBootstrapLink(ctx, h2, "expired", now.Add(5*time.Minute).UnixMilli()); err != nil {
		t.Fatalf("CreateBootstrapLink 2: %v", err)
	}
	now = now.Add(6 * time.Minute)
	if _, err := st.ConsumeBootstrapLink(ctx, h2); !errors.Is(err, device.ErrTokenExpired) {
		t.Fatalf("ConsumeBootstrapLink expired: want ErrTokenExpired, got %v", err)
	}
}

func TestOAuthRefreshRotationReuseDetectionAndAuthCodeReplay(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	st, lib := openAuthTestDeviceStore(t, &now)
	ctx := context.Background()

	fam := "fam-1"
	codeHash := device.HashToken("code-1")
	if err := st.StoreOAuthAuthCode(ctx, device.OAuthAuthCodeInput{
		CodeHash:            codeHash,
		ClientID:            "cli-1",
		LibraryID:           lib.ID,
		RedirectURI:         "http://127.0.0.1:9999/cb",
		Resource:            "https://armari.example.com/mcp",
		Scopes:              []string{device.ScopeRead},
		CodeChallenge:       "challenge-abc",
		CodeChallengeMethod: "S256",
		FamilyID:            fam,
		ExpiresAt:           now.Add(time.Minute).UnixMilli(),
	}); err != nil {
		t.Fatalf("StoreOAuthAuthCode: %v", err)
	}

	if _, err := st.ConsumeOAuthAuthCode(ctx, codeHash); err != nil {
		t.Fatalf("ConsumeOAuthAuthCode 1st: %v", err)
	}

	a1 := device.HashToken("access-1")
	r1 := device.HashToken("refresh-1")
	if _, err := st.StoreTokenHash(ctx, device.StoreTokenInput{
		Kind:      device.TokenKindOAuthAccess,
		LibraryID: lib.ID,
		TokenHash: a1,
		Scopes:    []string{device.ScopeRead},
		ClientID:  "cli-1",
		Resource:  "https://armari.example.com/mcp",
		FamilyID:  fam,
		ExpiresAt: now.Add(15 * time.Minute).UnixMilli(),
	}); err != nil {
		t.Fatalf("StoreTokenHash access: %v", err)
	}
	if _, err := st.StoreTokenHash(ctx, device.StoreTokenInput{
		Kind:      device.TokenKindOAuthRefresh,
		LibraryID: lib.ID,
		TokenHash: r1,
		Scopes:    []string{device.ScopeRead},
		ClientID:  "cli-1",
		Resource:  "https://armari.example.com/mcp",
		FamilyID:  fam,
		ExpiresAt: now.Add(24 * time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatalf("StoreTokenHash refresh: %v", err)
	}

	// Rotate r1 -> (a2, r2).
	a2 := device.HashToken("access-2")
	r2 := device.HashToken("refresh-2")
	rot, err := st.RotateOAuthRefreshToken(ctx, device.RotateOAuthRefreshInput{
		RefreshTokenHash:  r1,
		ExpectedClientID:  "cli-1",
		ExpectedResource:  "https://armari.example.com/mcp",
		NewAccessHash:     a2,
		NewAccessExpires:  now.Add(15 * time.Minute).UnixMilli(),
		NewRefreshHash:    r2,
		NewRefreshExpires: now.Add(24 * time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("RotateOAuthRefreshToken: %v", err)
	}
	if rot.FamilyID != fam {
		t.Fatalf("family = %q, want %q", rot.FamilyID, fam)
	}

	// a2 and r2 are valid right now.
	if _, err := st.LookupTokenByHash(ctx, a2, device.TokenKindOAuthAccess); err != nil {
		t.Fatalf("LookupTokenByHash a2: %v", err)
	}

	// Replay r1 -> must detect reuse and revoke entire family (including a2 and r2)!
	a3 := device.HashToken("access-3")
	r3 := device.HashToken("refresh-3")
	reuseRes, err := st.RotateOAuthRefreshToken(ctx, device.RotateOAuthRefreshInput{
		RefreshTokenHash:  r1,
		ExpectedClientID:  "cli-1",
		NewAccessHash:     a3,
		NewAccessExpires:  now.Add(15 * time.Minute).UnixMilli(),
		NewRefreshHash:    r3,
		NewRefreshExpires: now.Add(24 * time.Hour).UnixMilli(),
	})
	if !errors.Is(err, device.ErrTokenReused) {
		t.Fatalf("expected ErrTokenReused on rotated refresh replay, got %v", err)
	}
	if reuseRes.FamilyID != fam {
		t.Fatalf("reuse family = %q, want %q", reuseRes.FamilyID, fam)
	}
	if _, err := st.LookupTokenByHash(ctx, a2, device.TokenKindOAuthAccess); !errors.Is(err, device.ErrTokenRevoked) {
		t.Fatalf("expected a2 revoked after refresh reuse, got %v", err)
	}
	if _, err := st.LookupTokenByHash(ctx, r2, device.TokenKindOAuthRefresh); !errors.Is(err, device.ErrTokenRevoked) {
		t.Fatalf("expected r2 revoked after refresh reuse, got %v", err)
	}

	// Auth code replay returns ErrTokenReused as well.
	if _, err := st.ConsumeOAuthAuthCode(ctx, codeHash); !errors.Is(err, device.ErrTokenReused) {
		t.Fatalf("ConsumeOAuthAuthCode replay: want ErrTokenReused, got %v", err)
	}
}

func TestPruneExpiredAuthStateAndClientCaps(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	st, lib := openAuthTestDeviceStore(t, &now)
	ctx := context.Background()

	// Seed an auth-failure row, an auth code, an owner session, and a bootstrap link at t0.
	if err := st.RecordAudit(ctx, device.AuditEntry{
		LibraryID:   lib.ID,
		Subject:     "anon",
		OpName:      "auth.failed",
		OutcomeCode: "unauthenticated",
		AuthFailed:  true,
		SourceAddr:  "203.0.113.5",
	}); err != nil {
		t.Fatalf("RecordAudit 1: %v", err)
	}
	if err := st.StoreOAuthAuthCode(ctx, device.OAuthAuthCodeInput{
		CodeHash:            device.HashToken("old-code"),
		ClientID:            "cli-old",
		LibraryID:           lib.ID,
		RedirectURI:         "http://127.0.0.1:9999/cb",
		Resource:            "https://armari.example.com/mcp",
		Scopes:              []string{device.ScopeRead},
		CodeChallenge:       "ch",
		CodeChallengeMethod: "S256",
		FamilyID:            "fam-old",
		ExpiresAt:           now.Add(time.Minute).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	ownerHash := device.HashToken("owner-prune-secret")
	if _, err := st.SetOwnerCredentialHash(ctx, ownerHash); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateOwnerSession(ctx, device.HashToken("old-sess"), ownerHash, "", now.Add(time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateBootstrapLink(ctx, device.HashToken("old-boot"), "old", now.Add(time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// Advance clock by 8 days so source_addr (>7d) and ephemeral auth state expire.
	now = now.Add(8 * 24 * time.Hour)
	if err := st.RecordAudit(ctx, device.AuditEntry{
		LibraryID:   lib.ID,
		Subject:     "pat:1",
		OpName:      "paper.get",
		OutcomeCode: "ok",
	}); err != nil {
		t.Fatalf("RecordAudit 2: %v", err)
	}
	// Insert a 95-day-old row directly.
	if _, err := st.DB().Writer().ExecContext(ctx, `INSERT INTO audit_logs (id, created_at, library_id, subject, op_name, outcome_code, duration_ms, auth_failed) VALUES ('old-95d', ?, ?, 'pat:old', 'paper.get', 'ok', 1, 0)`,
		now.Add(-95*24*time.Hour).UnixMilli(), lib.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := st.PruneExpiredAuthState(ctx); err != nil {
		t.Fatalf("PruneExpiredAuthState: %v", err)
	}

	rows, err := st.QueryAuditLogs(ctx, device.AuditFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ID == "old-95d" {
			t.Fatal("expected 95-day-old audit row to be pruned")
		}
		if r.OpName == "auth.failed" && r.SourceAddr != "" {
			t.Fatalf("expected >7d auth.failed source_addr to be cleared, got %q", r.SourceAddr)
		}
	}
	for _, table := range []string{"oauth_auth_codes", "owner_sessions", "bootstrap_links"} {
		var cnt int
		if err := st.DB().Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&cnt); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if cnt != 0 {
			t.Fatalf("expected 0 expired rows remaining in %s, got %d", table, cnt)
		}
	}

	// Verify DCR client cap (MaxActiveDCRClients) fails with ErrQuotaExceeded.
	for i := 0; i < device.MaxActiveDCRClients; i++ {
		if _, err := st.UpsertOAuthClient(ctx, device.OAuthClientRecord{
			ClientID:     "dcr-" + string(rune('A'+i/26)) + string(rune('a'+i%26)),
			Kind:         device.OAuthClientDCR,
			Name:         "DCR",
			RedirectURIs: []string{"http://127.0.0.1:9999/cb"},
		}); err != nil {
			t.Fatalf("UpsertOAuthClient %d: %v", i, err)
		}
	}
	_, err = st.UpsertOAuthClient(ctx, device.OAuthClientRecord{
		ClientID:     "dcr-overflow",
		Kind:         device.OAuthClientDCR,
		Name:         "Overflow",
		RedirectURIs: []string{"http://127.0.0.1:9999/cb"},
	})
	if !errors.Is(err, device.ErrQuotaExceeded) {
		t.Fatalf("DCR client cap overflow: got %v, want ErrQuotaExceeded", err)
	}

	// Verify CreateOAuthClient is insert-only, enforces redirect URI validation, and RevokeOAuthClientWithResult returns affected tokens/families atomically.
	if _, err := st.CreateOAuthClient(ctx, device.OAuthClientRecord{
		ClientID:     "bad-redir",
		Kind:         device.OAuthClientPreregistered,
		Name:         "Bad",
		RedirectURIs: []string{"http://remote.example.com/cb"},
	}); !errors.Is(err, device.ErrInvalidArgument) {
		t.Fatalf("CreateOAuthClient invalid redirect: got %v, want ErrInvalidArgument", err)
	}
	if _, err := st.CreateOAuthClient(ctx, device.OAuthClientRecord{
		ClientID:     "create-only-1",
		Kind:         device.OAuthClientPreregistered,
		Name:         "Created Once",
		RedirectURIs: []string{"https://app.example.com/cb"},
		Scopes:       []string{device.ScopeRead},
	}); err != nil {
		t.Fatalf("CreateOAuthClient initial: %v", err)
	}
	if _, err := st.CreateOAuthClient(ctx, device.OAuthClientRecord{
		ClientID:     "create-only-1",
		Kind:         device.OAuthClientPreregistered,
		Name:         "Overwrite",
		RedirectURIs: []string{"https://evil.example.com/cb"},
	}); !errors.Is(err, device.ErrAlreadyExists) {
		t.Fatalf("CreateOAuthClient overwrite: got %v, want ErrAlreadyExists", err)
	}
	if _, err := st.RevokeOAuthClientWithResult(ctx, "create-only-1"); err != nil {
		t.Fatalf("RevokeOAuthClientWithResult: %v", err)
	}
	if _, err := st.CreateOAuthClient(ctx, device.OAuthClientRecord{
		ClientID:     "create-only-1",
		Kind:         device.OAuthClientPreregistered,
		Name:         "Resurrect",
		RedirectURIs: []string{"https://app.example.com/cb"},
	}); !errors.Is(err, device.ErrAlreadyExists) {
		t.Fatalf("CreateOAuthClient resurrect revoked: got %v, want ErrAlreadyExists", err)
	}
}

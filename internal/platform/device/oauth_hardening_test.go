package device_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/signalridge/armari/internal/platform/device"
)

const hardenRes = "https://armari.example.com/mcp"

func storeCode(t *testing.T, st *device.Store, lib device.LibraryBinding, now time.Time, name, fam string) string {
	t.Helper()
	h := device.HashToken(name)
	if err := st.StoreOAuthAuthCode(context.Background(), device.OAuthAuthCodeInput{
		CodeHash: h, ClientID: "cli-1", LibraryID: lib.ID, RedirectURI: "http://127.0.0.1:9/cb", Resource: hardenRes,
		Scopes: []string{device.ScopeRead}, CodeChallenge: "c", CodeChallengeMethod: "S256", FamilyID: fam,
		ExpiresAt: now.Add(time.Minute).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	return h
}

func mintFor(lib device.LibraryBinding, now time.Time, tag string) func(device.OAuthAuthCodeRecord) ([]device.StoreTokenInput, error) {
	return func(rec device.OAuthAuthCodeRecord) ([]device.StoreTokenInput, error) {
		mk := func(kind device.TokenKind, suffix string, ttl time.Duration) device.StoreTokenInput {
			return device.StoreTokenInput{
				Kind: kind, LibraryID: lib.ID, TokenHash: device.HashToken(tag + suffix), Scopes: []string{device.ScopeRead},
				ClientID: rec.ClientID, Resource: rec.Resource, FamilyID: rec.FamilyID,
				ExpiresAt: now.Add(ttl).UnixMilli(), FamilyStartedAt: now.UnixMilli(),
			}
		}
		return []device.StoreTokenInput{mk(device.TokenKindOAuthAccess, "-a", 15*time.Minute), mk(device.TokenKindOAuthRefresh, "-r", 30*24*time.Hour)}, nil
	}
}

func TestExchangeOAuthAuthCodeStoresTokensAndReplayRevokesFamily(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	st, lib := openAuthTestDeviceStore(t, &now)
	ctx := context.Background()
	h := storeCode(t, st, lib, now, "code", "fam-x")

	res, err := st.ExchangeOAuthAuthCode(ctx, device.ExchangeOAuthCodeInput{CodeHash: h, Mint: mintFor(lib, now, "t1")})
	if err != nil || res.MintErr != nil || len(res.Tokens) != 2 {
		t.Fatalf("exchange: %v %v %d", err, res.MintErr, len(res.Tokens))
	}
	if _, err := st.LookupTokenByHash(ctx, device.HashToken("t1-a"), device.TokenKindOAuthAccess); err != nil {
		t.Fatalf("access token not stored: %v", err)
	}
	if _, err := st.ExchangeOAuthAuthCode(ctx, device.ExchangeOAuthCodeInput{CodeHash: h, Mint: mintFor(lib, now, "t2")}); !errors.Is(err, device.ErrTokenReused) {
		t.Fatalf("replay: want ErrTokenReused, got %v", err)
	}
	if _, err := st.LookupTokenByHash(ctx, device.HashToken("t1-a"), device.TokenKindOAuthAccess); !errors.Is(err, device.ErrTokenRevoked) {
		t.Fatalf("replay must revoke the first redemption's tokens, got %v", err)
	}
	if _, err := st.LookupTokenByHash(ctx, device.HashToken("t2-a"), device.TokenKindOAuthAccess); err == nil {
		t.Fatal("replay must not mint tokens")
	}
}

func TestExchangeOAuthAuthCodeMintErrorConsumesCodeAndStoresNothing(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	st, lib := openAuthTestDeviceStore(t, &now)
	ctx := context.Background()
	h := storeCode(t, st, lib, now, "code", "fam-y")
	boom := errors.New("pkce mismatch")
	res, err := st.ExchangeOAuthAuthCode(ctx, device.ExchangeOAuthCodeInput{CodeHash: h, Mint: func(device.OAuthAuthCodeRecord) ([]device.StoreTokenInput, error) { return nil, boom }})
	if err != nil || !errors.Is(res.MintErr, boom) || len(res.Tokens) != 0 {
		t.Fatalf("got err=%v mint=%v tokens=%d", err, res.MintErr, len(res.Tokens))
	}
	if _, err := st.ExchangeOAuthAuthCode(ctx, device.ExchangeOAuthCodeInput{CodeHash: h, Mint: mintFor(lib, now, "t")}); !errors.Is(err, device.ErrTokenReused) {
		t.Fatalf("code must stay consumed after a failed mint, got %v", err)
	}
}

func TestExchangeOAuthAuthCodeConcurrentRedemptionLeavesNoLiveToken(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	st, lib := openAuthTestDeviceStore(t, &now)
	ctx := context.Background()
	for i := 0; i < 20; i++ {
		h := storeCode(t, st, lib, now, "code"+string(rune('a'+i)), "fam-"+string(rune('a'+i)))
		var wg sync.WaitGroup
		errsOut := make([]error, 2)
		for j := range errsOut {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errsOut[j] = st.ExchangeOAuthAuthCode(ctx, device.ExchangeOAuthCodeInput{CodeHash: h, Mint: mintFor(lib, now, "r"+string(rune('a'+i))+string(rune('0'+j)))})
			}()
		}
		wg.Wait()
		ok, reused := 0, 0
		for _, e := range errsOut {
			switch {
			case e == nil:
				ok++
			case errors.Is(e, device.ErrTokenReused):
				reused++
			default:
				t.Fatalf("unexpected error: %v", e)
			}
		}
		if ok != 1 || reused != 1 {
			t.Fatalf("iteration %d: ok=%d reused=%d, want 1/1", i, ok, reused)
		}
	}
}

func TestRotateOAuthRefreshEnforcesAbsoluteFamilyLifetime(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	st, lib := openAuthTestDeviceStore(t, &now)
	ctx := context.Background()
	h := storeCode(t, st, lib, now, "code", "fam-z")
	if _, err := st.ExchangeOAuthAuthCode(ctx, device.ExchangeOAuthCodeInput{CodeHash: h, Mint: mintFor(lib, now, "g0")}); err != nil {
		t.Fatal(err)
	}
	maxAge := (48 * time.Hour).Milliseconds()
	rotate := func(from, to string, at time.Time) (device.RotateOAuthRefreshResult, error) {
		return st.RotateOAuthRefreshToken(ctx, device.RotateOAuthRefreshInput{
			RefreshTokenHash: device.HashToken(from), ExpectedClientID: "cli-1",
			NewAccessHash: device.HashToken(to + "-a"), NewAccessExpires: at.Add(15 * time.Minute).UnixMilli(),
			NewRefreshHash: device.HashToken(to + "-r"), NewRefreshExpires: at.Add(30 * 24 * time.Hour).UnixMilli(),
			MaxFamilyAgeMs: maxAge,
		})
	}
	now = now.Add(24 * time.Hour)
	res, err := rotate("g0-r", "g1", now)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).Add(48 * time.Hour).UnixMilli()
	if res.RefreshToken.ExpiresAt > deadline {
		t.Fatalf("rotated refresh expiry %d exceeds the family deadline %d", res.RefreshToken.ExpiresAt, deadline)
	}
	now = now.Add(25 * time.Hour) // 49h after start
	_, err = rotate("g1-r", "g2", now)
	if !errors.Is(err, device.ErrTokenExpired) {
		t.Fatalf("rotation past the family lifetime: err=%v, want ErrTokenExpired", err)
	}
	if _, err := st.LookupTokenByHash(ctx, device.HashToken("g1-r"), device.TokenKindOAuthRefresh); err == nil {
		t.Fatal("family must be revoked once its lifetime is exceeded")
	}
}

func TestOwnerCredentialRotationAndPasskeyRevokeRevokeOAuthTokens(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	ctx := context.Background()
	for _, how := range []string{"rotate", "revoke"} {
		t.Run(how, func(t *testing.T) {
			st, lib := openAuthTestDeviceStore(t, &now)
			h1 := device.HashToken("owner-1")
			if _, err := st.SetOwnerCredentialHash(ctx, h1); err != nil {
				t.Fatal(err)
			}
			pk, err := st.StorePasskey(ctx, device.StorePasskeyInput{CredentialID: "c1", OwnerCredHash: h1, Label: "k", CredentialJSON: []byte(`{}`)})
			if err != nil {
				t.Fatal(err)
			}
			h := storeCode(t, st, lib, now, "code", "fam-m")
			if _, err := st.ExchangeOAuthAuthCode(ctx, device.ExchangeOAuthCodeInput{CodeHash: h, Mint: mintFor(lib, now, "m")}); err != nil {
				t.Fatal(err)
			}
			pending := storeCode(t, st, lib, now, "pending-code", "fam-pending")
			if how == "rotate" {
				_, err = st.SetOwnerCredentialHash(ctx, device.HashToken("owner-2"))
			} else {
				err = st.RevokePasskey(ctx, pk.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range []struct {
				name string
				kind device.TokenKind
			}{{"m-a", device.TokenKindOAuthAccess}, {"m-r", device.TokenKindOAuthRefresh}} {
				if _, err := st.LookupTokenByHash(ctx, device.HashToken(k.name), k.kind); !errors.Is(err, device.ErrTokenRevoked) {
					t.Fatalf("%s after %s: %v, want ErrTokenRevoked", k.name, how, err)
				}
			}
			if _, err := st.ConsumeOAuthAuthCode(ctx, pending); err == nil {
				t.Fatalf("unused auth code must not be redeemable after %s", how)
			}
		})
	}
}

func TestUpsertOAuthClientHandlesEvictionExecErrorWithoutPanic(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	st, err := device.Open(ctx, dir, device.Options{
		AppVersion: "1.0.0-test",
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	for i := range device.MaxCachedCIMDClients {
		if _, err := st.UpsertOAuthClient(ctx, device.OAuthClientRecord{
			ClientID:                fmt.Sprintf("https://client-%03d.example.com/meta.json", i),
			Kind:                    device.OAuthClientCIMD,
			Name:                    fmt.Sprintf("CIMD %d", i),
			RedirectURIs:            []string{"https://client.example.com/cb"},
			TokenEndpointAuthMethod: "none",
		}); err != nil {
			t.Fatalf("seed CIMD client %d: %v", i, err)
		}
	}

	// Install a trigger that fails the DELETE inside enforceOAuthClientLimitTx
	// so tx.ExecContext returns a nil sql.Result and an error; UpsertOAuthClient
	// must return that error instead of panicking on res.RowsAffected().
	rawDB, err := sql.Open("sqlite", filepath.Join(dir, "device.db"))
	if err != nil {
		t.Fatalf("open raw device.db: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if _, err := rawDB.ExecContext(ctx, `
		CREATE TRIGGER fail_cimd_evict BEFORE DELETE ON oauth_clients
		WHEN OLD.client_id LIKE 'https://client-000.%'
		BEGIN
			SELECT RAISE(ABORT, 'forced eviction failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	_, err = st.UpsertOAuthClient(ctx, device.OAuthClientRecord{
		ClientID:                "https://client-overflow.example.com/meta.json",
		Kind:                    device.OAuthClientCIMD,
		Name:                    "Overflow CIMD",
		RedirectURIs:            []string{"https://client.example.com/cb"},
		TokenEndpointAuthMethod: "none",
	})
	if err == nil {
		t.Fatal("expected error from forced eviction failure, got nil")
	}
}

package ops_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
)

func TestAuthOpsThroughRegistryLocalOnlyAndNoPlaintextReceipts(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	devStore, err := device.Open(ctx, dir, device.Options{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	defer devStore.Close()

	lib, err := devStore.RegisterLibrary(ctx, device.RegisterLibraryInput{
		Name:          "research",
		LibraryUUID:   "01950000-0000-7000-8000-000000000010",
		DBPath:        filepath.Join(dir, "lib.sqlite"),
		AttachmentDir: filepath.Join(dir, "attachments"),
		NetworkMode:   device.NetworkNoUpstream,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}

	var revokedTokenIDs []string
	var revokedFamilyIDs []string
	var revokedPasskeyIDs []string
	reg := op.NewRegistry()
	if err := ops.RegisterAuth(reg, ops.AuthDeps{
		Device: devStore,
		OnTokenRevoked: func(id string) {
			revokedTokenIDs = append(revokedTokenIDs, id)
		},
		OnFamilyRevoked: func(fam string) {
			revokedFamilyIDs = append(revokedFamilyIDs, fam)
		},
		OnPasskeyRevoked: func(pk string) {
			revokedPasskeyIDs = append(revokedPasskeyIDs, pk)
		},
	}); err != nil {
		t.Fatalf("RegisterAuth: %v", err)
	}

	localCaller := op.Caller{
		Transport:    op.TransportCLI,
		Locality:     op.LocalityLocal,
		LibraryID:    lib.ID,
		Principal:    "local-owner",
		ClientID:     "cli",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true},
		AllowPrivate: true,
	}
	remoteCaller := op.Caller{
		Transport: op.TransportHTTP,
		Locality:  op.LocalityRemote,
		LibraryID: lib.ID,
		Principal: "pat:1234",
		ClientID:  "remote-client",
		Scopes:    op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite),
	}

	// M-R-05: Remote callers must be denied on every auth management op with CodePolicyDenied.
	for _, opName := range []string{
		"token.create", "token.issue", "token.list", "token.revoke",
		"passkey.list", "passkey.revoke", "passkey.bootstrap", "audit.list",
		"oauth-client.list", "oauth-client.create", "oauth-client.revoke",
	} {
		_, err := reg.Invoke(ctx, remoteCaller, opName, []byte(`{}`))
		e, ok := errs.As(err)
		if !ok || e.Code != errs.CodePolicyDenied {
			t.Fatalf("remote invoke %s: got err=%v, want CodePolicyDenied", opName, err)
		}
	}

	// 1. token.create with admin or armari:write is rejected in v1 read-only remote policy.
	if _, err := reg.Invoke(ctx, localCaller, "token.create", []byte(`{"scopes":["admin"]}`)); err == nil {
		t.Fatal("expected admin scope to be rejected")
	}
	if _, err := reg.Invoke(ctx, localCaller, "token.create", []byte(`{"scopes":["armari:write"]}`)); err == nil {
		t.Fatal("expected armari:write to be rejected when AllowWriteScope=false")
	}

	// 2. token.create succeeds and returns plaintext ONCE; idempotent replay must NOT return plaintext.
	createReq := `{"requestId":"req-pat-1","label":"laptop-read","scopes":["armari:read","armari:content"],"toolAllowlist":["get_paper","list_papers"],"ttlDays":30}`
	res1, err := reg.Invoke(ctx, localCaller, "token.create", []byte(createReq))
	if err != nil {
		t.Fatalf("token.create: %v", err)
	}
	var out1 ops.TokenCreateOut
	if err := json.Unmarshal(res1.JSON, &out1); err != nil {
		t.Fatalf("unmarshal token.create: %v", err)
	}
	if !strings.HasPrefix(out1.Plaintext, "armp_") || len(out1.Plaintext) < 40 {
		t.Fatalf("unexpected PAT plaintext format: %q", out1.Plaintext)
	}

	resReplay, err := reg.Invoke(ctx, localCaller, "token.create", []byte(createReq))
	if err != nil {
		t.Fatalf("token.create replay: %v", err)
	}
	var outReplay ops.TokenCreateOut
	if err := json.Unmarshal(resReplay.JSON, &outReplay); err != nil {
		t.Fatalf("unmarshal replay: %v", err)
	}
	if outReplay.Plaintext != "" {
		t.Fatalf("idempotent replay leaked plaintext PAT!")
	}
	if outReplay.Token.ID != out1.Token.ID {
		t.Fatalf("idempotent replay token ID = %q, want %q", outReplay.Token.ID, out1.Token.ID)
	}

	// 3. token.issue derives a narrower short-lived token; exceeding parent bounds fails.
	exceedTTL, _ := json.Marshal(map[string]any{
		"parentTokenId": out1.Token.ID,
		"ttlSeconds":    int64(40 * 24 * 3600),
	})
	if _, err := reg.Invoke(ctx, localCaller, "token.issue", exceedTTL); err == nil {
		t.Fatal("expected derived token exceeding parent TTL to fail")
	}

	issueReq, _ := json.Marshal(map[string]any{
		"requestId":     "req-derived-1",
		"parentTokenId": out1.Token.ID,
		"scopes":        []string{"armari:read"},
		"toolAllowlist": []string{"get_paper"},
		"ttlSeconds":    3600,
	})
	resIssue, err := reg.Invoke(ctx, localCaller, "token.issue", issueReq)
	if err != nil {
		t.Fatalf("token.issue: %v", err)
	}
	var outIssue ops.TokenCreateOut
	if err := json.Unmarshal(resIssue.JSON, &outIssue); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(outIssue.Plaintext, "armp_") || outIssue.Token.ParentID != out1.Token.ID {
		t.Fatalf("unexpected derived token: %+v", outIssue)
	}

	// 4. token.list returns metadata without plaintext or hashes.
	listRes, err := reg.Invoke(ctx, localCaller, "token.list", []byte(`{}`))
	if err != nil {
		t.Fatalf("token.list: %v", err)
	}
	if strings.Contains(string(listRes.JSON), out1.Plaintext) || strings.Contains(string(listRes.JSON), device.HashToken(out1.Plaintext)) {
		t.Fatal("token.list leaked plaintext or hash")
	}

	// 5. token.revoke revokes parent + multi-hop descendants (T0 -> T1 -> T2), returns accurate RevokedCount, and fires OnTokenRevoked.
	issueT2Req, _ := json.Marshal(map[string]any{
		"requestId":     "req-derived-2",
		"parentTokenId": outIssue.Token.ID,
		"scopes":        []string{"armari:read"},
		"toolAllowlist": []string{"get_paper"},
		"ttlSeconds":    1800,
	})
	resT2, err := reg.Invoke(ctx, localCaller, "token.issue", issueT2Req)
	if err != nil {
		t.Fatalf("token.issue T2: %v", err)
	}
	var outT2 ops.TokenCreateOut
	_ = json.Unmarshal(resT2.JSON, &outT2)

	revokeReq, _ := json.Marshal(map[string]any{"tokenId": out1.Token.ID, "reason": "rotated"})
	revRes, err := reg.Invoke(ctx, localCaller, "token.revoke", revokeReq)
	if err != nil {
		t.Fatalf("token.revoke: %v", err)
	}
	var revOut ops.TokenRevokeOut
	_ = json.Unmarshal(revRes.JSON, &revOut)
	if revOut.RevokedCount != 3 {
		t.Fatalf("RevokedCount = %d, want 3 (T0+T1+T2)", revOut.RevokedCount)
	}
	if len(revokedTokenIDs) != 1 || revokedTokenIDs[0] != out1.Token.ID {
		t.Fatalf("OnTokenRevoked = %v, want [%s]", revokedTokenIDs, out1.Token.ID)
	}
	if _, err := devStore.LookupTokenByHash(ctx, device.HashToken(outIssue.Plaintext)); err == nil {
		t.Fatal("expected derived child token T1 to be revoked with parent")
	}
	if _, err := devStore.LookupTokenByHash(ctx, device.HashToken(outT2.Plaintext)); err == nil {
		t.Fatal("expected grandchild token T2 to be revoked with root parent")
	}
	// Regression: token.issue dryRun MUST fail closed on a revoked parent or escalated scopes.
	dryOnRevoked, _ := json.Marshal(map[string]any{
		"parentTokenId": out1.Token.ID,
		"scopes":        []string{"armari:read", "armari:content"},
		"ttlSeconds":    600,
		"dryRun":        true,
	})
	if _, err := reg.Invoke(ctx, localCaller, "token.issue", dryOnRevoked); err == nil {
		t.Fatal("expected token.issue dryRun on revoked parent to fail")
	}

	// Regression: token.revoke by tokenId on an OAuth token revokes entire family and fires OnFamilyRevoked.
	oauthAccess, err := devStore.StoreTokenHash(ctx, device.StoreTokenInput{
		Kind:      device.TokenKindOAuthAccess,
		LibraryID: lib.ID,
		TokenHash: device.HashToken("armoa_family_test_access"),
		Scopes:    []string{device.ScopeRead},
		ClientID:  "cli-fam",
		Resource:  "https://example.com/mcp",
		FamilyID:  "fam-ops-1",
		ExpiresAt: now.Add(time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := devStore.StoreTokenHash(ctx, device.StoreTokenInput{
		Kind:      device.TokenKindOAuthRefresh,
		LibraryID: lib.ID,
		TokenHash: device.HashToken("armr_family_test_refresh"),
		Scopes:    []string{device.ScopeRead},
		ClientID:  "cli-fam",
		Resource:  "https://example.com/mcp",
		FamilyID:  "fam-ops-1",
		ExpiresAt: now.Add(24 * time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	revOAuthReq, _ := json.Marshal(map[string]any{"tokenId": oauthAccess.ID, "reason": "owner_revoked"})
	revOAuthRes, err := reg.Invoke(ctx, localCaller, "token.revoke", revOAuthReq)
	if err != nil {
		t.Fatalf("token.revoke oauth tokenId: %v", err)
	}
	var revOAuthOut ops.TokenRevokeOut
	_ = json.Unmarshal(revOAuthRes.JSON, &revOAuthOut)
	if revOAuthOut.RevokedCount != 2 {
		t.Fatalf("oauth token.revoke count = %d, want 2 (access+refresh)", revOAuthOut.RevokedCount)
	}
	if len(revokedFamilyIDs) != 1 || revokedFamilyIDs[0] != "fam-ops-1" {
		t.Fatalf("OnFamilyRevoked = %v, want [fam-ops-1]", revokedFamilyIDs)
	}
	if _, err := devStore.LookupTokenByHash(ctx, device.HashToken("armr_family_test_refresh")); err == nil {
		t.Fatal("sibling OAuth refresh token survived token.revoke by access tokenId")
	}

	// Regression: passkey.revoke fires OnPasskeyRevoked and invalidates sessions created by that passkey.
	ownerHash := device.HashToken("ops-owner-cred")
	_, _ = devStore.SetOwnerCredentialHash(ctx, ownerHash)
	pk, err := devStore.StorePasskey(ctx, device.StorePasskeyInput{
		CredentialID:   "ops-pk-1",
		OwnerCredHash:  ownerHash,
		Label:          "Laptop",
		CredentialJSON: []byte(`{"id":"b3Bz"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	pkSessHash := device.HashToken("arms_pk_sess_1")
	if _, err := devStore.CreateOwnerSession(ctx, pkSessHash, ownerHash, pk.ID, now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	revPKReq, _ := json.Marshal(map[string]any{"passkeyId": pk.ID})
	if _, err := reg.Invoke(ctx, localCaller, "passkey.revoke", revPKReq); err != nil {
		t.Fatalf("passkey.revoke: %v", err)
	}
	if len(revokedPasskeyIDs) != 1 || revokedPasskeyIDs[0] != pk.ID {
		t.Fatalf("OnPasskeyRevoked = %v, want [%s]", revokedPasskeyIDs, pk.ID)
	}
	if _, err := devStore.LookupOwnerSession(ctx, pkSessHash); err == nil {
		t.Fatal("owner session survived passkey.revoke")
	}

	// 6. passkey.bootstrap generates one-time token without storing plaintext in receipts.
	bootRes, err := reg.Invoke(ctx, localCaller, "passkey.bootstrap", []byte(`{"requestId":"req-boot-1","label":"iphone","ttlSeconds":600}`))
	if err != nil {
		t.Fatalf("passkey.bootstrap: %v", err)
	}
	var bootOut ops.PasskeyBootstrapOut
	if err := json.Unmarshal(bootRes.JSON, &bootOut); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(bootOut.Token, "armb_") || !strings.Contains(bootOut.Path, "/auth/bootstrap?token=") {
		t.Fatalf("unexpected bootstrap output: %+v", bootOut)
	}
	bootReplay, err := reg.Invoke(ctx, localCaller, "passkey.bootstrap", []byte(`{"requestId":"req-boot-1","label":"iphone","ttlSeconds":600}`))
	if err != nil {
		t.Fatalf("passkey.bootstrap replay: %v", err)
	}
	var bootReplayOut ops.PasskeyBootstrapOut
	_ = json.Unmarshal(bootReplay.JSON, &bootReplayOut)
	if bootReplayOut.Token != "" {
		t.Fatal("bootstrap replay leaked one-time token")
	}

	// 7. audit.list queries privacy-safe audit entries.
	_ = devStore.RecordAudit(ctx, device.AuditEntry{
		LibraryID:   lib.ID,
		Subject:     "pat:test",
		OpName:      "paper.get",
		OutcomeCode: "ok",
		DurationMs:  12,
	})
	auditRes, err := reg.Invoke(ctx, localCaller, "audit.list", []byte(`{"limit":10}`))
	if err != nil {
		t.Fatalf("audit.list: %v", err)
	}
	var auditOut ops.AuditListOut
	if err := json.Unmarshal(auditRes.JSON, &auditOut); err != nil {
		t.Fatal(err)
	}
	if len(auditOut.Items) != 1 || auditOut.Items[0].OpName != "paper.get" {
		t.Fatalf("unexpected audit.list output: %+v", auditOut)
	}

	// 8. oauth-client.create / oauth-client.list / oauth-client.revoke (M-R-20).
	// 8a. Reject invalid redirect URIs and dryRun does not persist.
	for _, badURI := range []string{"http://remote.example.com/cb", "javascript:alert(1)", "https://app.example.com/cb#frag"} {
		badReq, _ := json.Marshal(map[string]any{
			"name":         "Bad Client",
			"redirectUris": []string{badURI},
		})
		if _, err := reg.Invoke(ctx, localCaller, "oauth-client.create", badReq); err == nil {
			t.Fatalf("expected invalid redirectUri %q to fail", badURI)
		}
	}
	dryCreateRes, err := reg.Invoke(ctx, localCaller, "oauth-client.create", []byte(`{"name":"DryClient","redirectUris":["http://127.0.0.1:8787/cb"],"confidential":true,"dryRun":true}`))
	if err != nil {
		t.Fatalf("oauth-client.create dryRun: %v", err)
	}
	var dryCreateOut ops.OAuthClientCreateOut
	_ = json.Unmarshal(dryCreateRes.JSON, &dryCreateOut)
	if !dryCreateOut.DryRun || dryCreateOut.ClientSecret != "" {
		t.Fatalf("unexpected dryRun create output: %+v", dryCreateOut)
	}

	// 8b. Public PKCE client creation (no secret returned).
	pubClientRes, err := reg.Invoke(ctx, localCaller, "oauth-client.create", []byte(`{"requestId":"req-oc-pub","name":"CLI Public","redirectUris":["http://localhost:8080/callback"]}`))
	if err != nil {
		t.Fatalf("oauth-client.create public: %v", err)
	}
	var pubClientOut ops.OAuthClientCreateOut
	_ = json.Unmarshal(pubClientRes.JSON, &pubClientOut)
	if pubClientOut.Client.TokenEndpointAuthMethod != "none" || pubClientOut.ClientSecret != "" || pubClientOut.Client.Kind != device.OAuthClientPreregistered {
		t.Fatalf("unexpected public oauth client output: %+v", pubClientOut)
	}

	// 8c. Confidential client creation returns one-time secret and replay omits secret from receipt.
	confReq := []byte(`{"requestId":"req-oc-conf","name":"Confidential Companion","redirectUris":["https://companion.example.com/oauth/cb"],"confidential":true,"scopes":["armari:read","armari:content"]}`)
	confRes, err := reg.Invoke(ctx, localCaller, "oauth-client.create", confReq)
	if err != nil {
		t.Fatalf("oauth-client.create confidential: %v", err)
	}
	var confOut ops.OAuthClientCreateOut
	_ = json.Unmarshal(confRes.JSON, &confOut)
	if !strings.HasPrefix(confOut.ClientSecret, "armcs_") || confOut.Client.TokenEndpointAuthMethod != "client_secret_post" {
		t.Fatalf("unexpected confidential client output: %+v", confOut)
	}
	confReplay, err := reg.Invoke(ctx, localCaller, "oauth-client.create", confReq)
	if err != nil {
		t.Fatalf("oauth-client.create replay: %v", err)
	}
	var confReplayOut ops.OAuthClientCreateOut
	_ = json.Unmarshal(confReplay.JSON, &confReplayOut)
	if confReplayOut.ClientSecret != "" {
		t.Fatal("confidential client replay leaked one-time secret")
	}

	// 8d. oauth-client.list returns both registered clients and never exposes secret hash.
	ocListRes, err := reg.Invoke(ctx, localCaller, "oauth-client.list", []byte(`{}`))
	if err != nil {
		t.Fatalf("oauth-client.list: %v", err)
	}
	if strings.Contains(string(ocListRes.JSON), "secretHash") || strings.Contains(string(ocListRes.JSON), confOut.ClientSecret) {
		t.Fatalf("oauth-client.list leaked secret material: %s", string(ocListRes.JSON))
	}
	var ocListOut ops.OAuthClientListOut
	_ = json.Unmarshal(ocListRes.JSON, &ocListOut)
	if len(ocListOut.Items) != 2 {
		t.Fatalf("oauth-client.list len = %d, want 2", len(ocListOut.Items))
	}

	// 8e. oauth-client.revoke revokes client, issued tokens, and notifies callbacks.
	ocTokHash := device.HashToken("armat_oauth_client_tok_1")
	ocTok, err := devStore.StoreTokenHash(ctx, device.StoreTokenInput{
		Kind:      device.TokenKindOAuthAccess,
		LibraryID: lib.ID,
		TokenHash: ocTokHash,
		Scopes:    []string{device.ScopeRead},
		ClientID:  confOut.Client.ClientID,
		Resource:  "https://example.com/mcp",
		FamilyID:  "fam-oc-1",
		ExpiresAt: now.Add(time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("StoreIssuedToken oauth client: %v", err)
	}
	revClientReq, _ := json.Marshal(map[string]any{"clientId": confOut.Client.ClientID})
	revClientRes, err := reg.Invoke(ctx, localCaller, "oauth-client.revoke", revClientReq)
	if err != nil {
		t.Fatalf("oauth-client.revoke: %v", err)
	}
	var revClientOut ops.OAuthClientRevokeOut
	_ = json.Unmarshal(revClientRes.JSON, &revClientOut)
	if !revClientOut.Revoked || revClientOut.ClientID != confOut.Client.ClientID {
		t.Fatalf("unexpected oauth-client.revoke output: %+v", revClientOut)
	}
	if _, err := devStore.LookupTokenByHash(ctx, ocTokHash); err == nil {
		t.Fatal("oauth client token survived oauth-client.revoke")
	}
	foundRevokedTok, foundRevokedFam := false, false
	for _, tid := range revokedTokenIDs {
		if tid == ocTok.ID {
			foundRevokedTok = true
		}
	}
	for _, fid := range revokedFamilyIDs {
		if fid == "fam-oc-1" {
			foundRevokedFam = true
		}
	}
	if !foundRevokedTok || !foundRevokedFam {
		t.Fatalf("expected OnTokenRevoked (%v) and OnFamilyRevoked (%v) for revoked client token", revokedTokenIDs, revokedFamilyIDs)
	}

	// 8f. Reject duplicate clientId (active or revoked CIMD tombstone), contradictory auth flags, and dryRun revoke on missing ID.
	_, err = reg.Invoke(ctx, localCaller, "oauth-client.create", []byte(`{"name":"Dup","redirectUris":["http://localhost:8080/cb"],"confidential":false,"tokenEndpointAuthMethod":"client_secret_basic"}`))
	if coded, ok := errs.As(err); !ok || coded.Code != errs.CodeInvalidArgument {
		t.Fatalf("contradictory confidential=false + client_secret_basic: got err=%v, want CodeInvalidArgument", err)
	}

	dupReq := []byte(`{"requestId":"req-dup-1","clientId":"fixed-client-1","name":"Fixed","redirectUris":["https://fixed.example.com/cb"]}`)
	if _, err := reg.Invoke(ctx, localCaller, "oauth-client.create", dupReq); err != nil {
		t.Fatalf("create fixed-client-1: %v", err)
	}
	if _, err := reg.Invoke(ctx, localCaller, "oauth-client.create", []byte(`{"requestId":"req-dup-dry","clientId":"fixed-client-1","name":"Fixed2","redirectUris":["https://fixed.example.com/cb"],"dryRun":true}`)); err == nil {
		t.Fatal("expected dryRun create with existing clientId to fail with CodeAlreadyExists")
	} else if coded, ok := errs.As(err); !ok || coded.Code != errs.CodeAlreadyExists {
		t.Fatalf("dryRun duplicate clientId: got err=%v, want CodeAlreadyExists", err)
	}
	if _, err := reg.Invoke(ctx, localCaller, "oauth-client.create", []byte(`{"requestId":"req-dup-2","clientId":"fixed-client-1","name":"Fixed2","redirectUris":["https://fixed.example.com/cb"]}`)); err == nil {
		t.Fatal("expected create with existing clientId to fail with CodeAlreadyExists")
	} else if coded, ok := errs.As(err); !ok || coded.Code != errs.CodeAlreadyExists {
		t.Fatalf("duplicate clientId: got err=%v, want CodeAlreadyExists", err)
	}

	// Revoked CIMD tombstone cannot be resurrected via oauth-client.create.
	cimdID := "https://revoked-cimd.example.com/client.json"
	if _, err := devStore.UpsertOAuthClient(ctx, device.OAuthClientRecord{
		ClientID:                cimdID,
		Kind:                    device.OAuthClientCIMD,
		Name:                    "Revoked CIMD",
		RedirectURIs:            []string{"https://revoked-cimd.example.com/cb"},
		TokenEndpointAuthMethod: "none",
	}); err != nil {
		t.Fatalf("seed CIMD: %v", err)
	}
	if _, err := devStore.RevokeOAuthClientWithResult(ctx, cimdID); err != nil {
		t.Fatalf("revoke CIMD: %v", err)
	}
	resurrectReq, _ := json.Marshal(map[string]any{
		"requestId":    "req-resurrect-cimd",
		"clientId":     cimdID,
		"name":         "Resurrected",
		"redirectUris": []string{"https://revoked-cimd.example.com/cb"},
	})
	if _, err := reg.Invoke(ctx, localCaller, "oauth-client.create", resurrectReq); err == nil {
		t.Fatal("expected oauth-client.create on revoked CIMD tombstone to fail")
	} else if coded, ok := errs.As(err); !ok || coded.Code != errs.CodeAlreadyExists {
		t.Fatalf("resurrect revoked CIMD: got err=%v, want CodeAlreadyExists", err)
	}

	// oauth-client.revoke dryRun checks existence and does not revoke.
	if _, err := reg.Invoke(ctx, localCaller, "oauth-client.revoke", []byte(`{"clientId":"nonexistent-client","dryRun":true}`)); err == nil {
		t.Fatal("expected dryRun revoke of nonexistent clientId to fail")
	} else if coded, ok := errs.As(err); !ok || coded.Code != errs.CodeNotFound {
		t.Fatalf("dryRun revoke nonexistent client: got err=%v, want CodeNotFound", err)
	}
	dryRevRes, err := reg.Invoke(ctx, localCaller, "oauth-client.revoke", []byte(`{"clientId":"fixed-client-1","dryRun":true}`))
	if err != nil {
		t.Fatalf("dryRun revoke active client: %v", err)
	}
	var dryRevOut ops.OAuthClientRevokeOut
	_ = json.Unmarshal(dryRevRes.JSON, &dryRevOut)
	if !dryRevOut.DryRun || dryRevOut.Revoked {
		t.Fatalf("unexpected dryRun revoke output: %+v", dryRevOut)
	}
	if rec, gErr := devStore.GetOAuthClient(ctx, "fixed-client-1"); gErr != nil || rec.RevokedAt != nil {
		t.Fatalf("dryRun revoke mutated client: rec=%+v err=%v", rec, gErr)
	}

	// Revoking unknown clientId returns CodeNotFound.
	_, err = reg.Invoke(ctx, localCaller, "oauth-client.revoke", []byte(`{"clientId":"nonexistent-client"}`))
	if coded, ok := errs.As(err); !ok || coded.Code != errs.CodeNotFound {
		t.Fatalf("revoke nonexistent client: got err=%v, want CodeNotFound", err)
	}
}

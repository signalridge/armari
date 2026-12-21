package device

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/signalridge/armari/internal/platform/store"
	devicemigrations "github.com/signalridge/armari/migrations/device"
)

func defaultDeviceSQL(t *testing.T) string {
	t.Helper()
	raw, err := fs.ReadFile(devicemigrations.FS, "0001_init.sql")
	if err != nil {
		t.Fatalf("read device 0001_init.sql: %v", err)
	}
	return string(raw)
}

func TestOpenCoexistsWithLibraryDBAndEnforcesSchemaFingerprint(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()

	// Both armari.db and device.db coexist in the same dataDir with independent locks.
	libDB, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer libDB.Close()

	dev, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	if dev.DBPath() != filepath.Join(dataDir, DBFileName) {
		t.Fatalf("DBPath = %q, want %q", dev.DBPath(), filepath.Join(dataDir, DBFileName))
	}
	if len(dev.SchemaFingerprint()) != 64 {
		t.Fatalf("SchemaFingerprint = %q, want 64 hex chars", dev.SchemaFingerprint())
	}
	if err := dev.Close(); err != nil {
		t.Fatalf("device.Close: %v", err)
	}

	// Contiguous incremental migrations auto-upgrade device.db; non-contiguous gaps are rejected.
	migDir := t.TempDir()
	baseDev, err := Open(ctx, migDir, Options{})
	if err != nil {
		t.Fatalf("device.Open base for migration: %v", err)
	}
	_ = baseDev.Close()

	multiFS := fstest.MapFS{
		"0001_init.sql":  &fstest.MapFile{Data: []byte(defaultDeviceSQL(t))},
		"0002_extra.sql": &fstest.MapFile{Data: []byte("CREATE TABLE extra (id TEXT PRIMARY KEY);")},
	}
	upgradedDev, err := Open(ctx, migDir, Options{Migrations: multiFS})
	if err != nil {
		t.Fatalf("expected Open to auto-migrate contiguous 0002_extra.sql, got %v", err)
	}
	_ = upgradedDev.Close()

	gapFS := fstest.MapFS{
		"0001_init.sql": &fstest.MapFile{Data: []byte(defaultDeviceSQL(t))},
		"0003_gap.sql":  &fstest.MapFile{Data: []byte("CREATE TABLE gap (id TEXT PRIMARY KEY);")},
	}
	if _, err := Open(ctx, t.TempDir(), Options{Migrations: gapFS}); err == nil {
		t.Fatal("expected Open to reject non-contiguous migration file 0003_gap.sql")
	}

	// Schema mismatch must return ErrSchemaMismatch without deleting or altering device.db.
	beforeBytes, err := os.ReadFile(filepath.Join(dataDir, DBFileName))
	if err != nil {
		t.Fatalf("ReadFile device.db before: %v", err)
	}
	changedFS := fstest.MapFS{
		"0001_init.sql": &fstest.MapFile{Data: []byte(defaultDeviceSQL(t) + "\nCREATE TABLE extra_dev (id TEXT PRIMARY KEY);\n")},
	}
	_, err = Open(ctx, dataDir, Options{Migrations: changedFS})
	if !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("Open mismatched schema err = %v, want ErrSchemaMismatch", err)
	}
	if !strings.Contains(err.Error(), dataDir) {
		t.Fatalf("ErrSchemaMismatch %q must contain dataDir %q", err.Error(), dataDir)
	}
	afterBytes, err := os.ReadFile(filepath.Join(dataDir, DBFileName))
	if err != nil {
		t.Fatalf("ReadFile device.db after: %v", err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatal("device.db bytes modified after ErrSchemaMismatch")
	}
}

func TestLibraryBindingsAndOutboundApprovals(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dev, err := Open(ctx, dataDir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer dev.Close()

	libPath := filepath.Join(t.TempDir(), "armari.db")
	attDir := filepath.Join(t.TempDir(), "attachments")
	binding, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "default",
		LibraryUUID:   "lib-uuid-1",
		DBPath:        libPath,
		AttachmentDir: attDir,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}
	if binding.NetworkMode != NetworkOffline {
		t.Fatalf("default NetworkMode = %q, want offline", binding.NetworkMode)
	}

	// Duplicate name or same DBPath rejected.
	if _, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "default",
		DBPath:        filepath.Join(t.TempDir(), "armari.db"),
		AttachmentDir: t.TempDir(),
	}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate name err = %v, want ErrAlreadyExists", err)
	}
	if _, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "alias",
		DBPath:        libPath,
		AttachmentDir: t.TempDir(),
	}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate db_path err = %v, want ErrAlreadyExists", err)
	}

	newAtt := filepath.Join(t.TempDir(), "moved-attachments")
	if err := dev.UpdateLibraryAttachmentDir(ctx, binding.ID, newAtt); err != nil {
		t.Fatalf("UpdateLibraryAttachmentDir: %v", err)
	}
	wantAtt, err := resolveCanonicalPath(newAtt)
	if err != nil {
		t.Fatalf("resolveCanonicalPath: %v", err)
	}
	gotLib, err := dev.GetLibrary(ctx, "default")
	if err != nil || gotLib.AttachmentDir != wantAtt {
		t.Fatalf("GetLibrary after relocate = (%+v, %v), want %q", gotLib, err, wantAtt)
	}

	rev0, err := dev.PolicyRevision(ctx)
	if err != nil {
		t.Fatalf("PolicyRevision: %v", err)
	}
	if err := dev.UpdateLibraryNetworkMode(ctx, binding.ID, NetworkIdentifiersOnly); err != nil {
		t.Fatalf("UpdateLibraryNetworkMode: %v", err)
	}
	rev1, err := dev.PolicyRevision(ctx)
	if err != nil || rev1 <= rev0 {
		t.Fatalf("PolicyRevision did not advance: before=%d after=%d err=%v", rev0, rev1, err)
	}

	// Outbound approval keyed by (library, purpose, normalized origin).
	app, err := dev.ApproveOutbound(ctx, binding.ID, PurposeLLM, "HTTPS://API.OpenAI.COM:443/v1/chat")
	if err != nil {
		t.Fatalf("ApproveOutbound: %v", err)
	}
	if app.NormalizedOrigin != "https://api.openai.com:443" {
		t.Fatalf("NormalizedOrigin = %q, want https://api.openai.com:443", app.NormalizedOrigin)
	}
	// Normalized match succeeds.
	ok, err := dev.IsOutboundApproved(ctx, binding.ID, PurposeLLM, "https://api.openai.com/v1/models")
	if err != nil || !ok {
		t.Fatalf("IsOutboundApproved normalized = (%v, %v), want (true, nil)", ok, err)
	}
	// Different purpose or changed host/port/scheme must fail.
	if ok, err := dev.IsOutboundApproved(ctx, binding.ID, PurposeEmbed, "https://api.openai.com"); err != nil || ok {
		t.Fatalf("different purpose approved = (%v, %v), want false", ok, err)
	}
	if ok, err := dev.IsOutboundApproved(ctx, binding.ID, PurposeLLM, "https://api.openai.com:8443"); err != nil || ok {
		t.Fatalf("changed port approved = (%v, %v), want false", ok, err)
	}
	if ok, err := dev.IsOutboundApproved(ctx, binding.ID, PurposeLLM, "http://api.openai.com"); err != nil || ok {
		t.Fatalf("changed scheme approved = (%v, %v), want false", ok, err)
	}
	// Userinfo in URL rejected.
	if _, err := NormalizeOrigin("https://user:pass@api.openai.com"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("userinfo URL err = %v, want ErrInvalidArgument", err)
	}

	// Revoke invalidates immediately and advances policy revision.
	revBeforeRevoke, _ := dev.PolicyRevision(ctx)
	if err := dev.RevokeOutboundApproval(ctx, app.ID); err != nil {
		t.Fatalf("RevokeOutboundApproval: %v", err)
	}
	revAfterRevoke, _ := dev.PolicyRevision(ctx)
	if revAfterRevoke <= revBeforeRevoke {
		t.Fatalf("expected policy revision bump on revoke (%d -> %d)", revBeforeRevoke, revAfterRevoke)
	}
	if ok, err := dev.IsOutboundApproved(ctx, binding.ID, PurposeLLM, "https://api.openai.com"); err != nil || ok {
		t.Fatalf("still approved after revoke = (%v, %v)", ok, err)
	}

	// Re-approving after revoke creates a new active row cleanly.
	app2, err := dev.ApproveOutbound(ctx, binding.ID, PurposeLLM, "https://api.openai.com")
	if err != nil {
		t.Fatalf("re-ApproveOutbound: %v", err)
	}
	if app2.ID == app.ID {
		t.Fatal("expected new approval ID on re-approve")
	}
	if revoked, err := dev.RevokeOutboundByTarget(ctx, binding.ID, PurposeLLM, "https://api.openai.com"); err != nil || !revoked {
		t.Fatalf("RevokeOutboundByTarget = (%v, %v), want (true, nil)", revoked, err)
	}
}

func TestPhysicalLibraryAndAttachmentDirUniqueness(t *testing.T) {
	ctx := context.Background()
	dev, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer dev.Close()

	realDir := t.TempDir()
	realDB := filepath.Join(realDir, "armari.db")
	if err := os.WriteFile(realDB, []byte("db"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}
	realAtt := filepath.Join(t.TempDir(), "att1")
	if err := os.MkdirAll(realAtt, 0o755); err != nil {
		t.Fatalf("mkdir att1: %v", err)
	}

	b1, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "lib1",
		LibraryUUID:   "uuid-1",
		DBPath:        realDB,
		AttachmentDir: realAtt,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary lib1: %v", err)
	}

	// Symlink to the exact same physical DB file must be rejected.
	symDir := t.TempDir()
	symDB := filepath.Join(symDir, "alias.db")
	if err := os.Symlink(realDB, symDB); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "lib-symlink",
		LibraryUUID:   "uuid-1",
		DBPath:        symDB,
		AttachmentDir: t.TempDir(),
	}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("symlink DB RegisterLibrary err = %v, want ErrAlreadyExists", err)
	}

	// Reusing another library's attachment directory must be rejected on register and move.
	if _, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "lib2",
		LibraryUUID:   "uuid-2",
		DBPath:        filepath.Join(t.TempDir(), "armari.db"),
		AttachmentDir: realAtt,
	}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate attachment_dir RegisterLibrary err = %v, want ErrAlreadyExists", err)
	}

	att2 := filepath.Join(t.TempDir(), "att2")
	b2, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "lib2",
		LibraryUUID:   "uuid-2",
		DBPath:        filepath.Join(t.TempDir(), "armari.db"),
		AttachmentDir: att2,
	})
	if err != nil {
		t.Fatalf("RegisterLibrary lib2: %v", err)
	}
	if err := dev.UpdateLibraryAttachmentDir(ctx, b2.ID, realAtt); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("UpdateLibraryAttachmentDir to lib1's dir err = %v, want ErrAlreadyExists", err)
	}

	// Symlink to lib1's attachment directory must also be rejected on register and move.
	symAtt := filepath.Join(t.TempDir(), "sym-att1")
	if err := os.Symlink(realAtt, symAtt); err == nil {
		if _, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
			Name:          "lib-sym-att",
			LibraryUUID:   "uuid-3",
			DBPath:        filepath.Join(t.TempDir(), "armari.db"),
			AttachmentDir: symAtt,
		}); !errors.Is(err, ErrAlreadyExists) {
			t.Fatalf("symlink attachment_dir RegisterLibrary err = %v, want ErrAlreadyExists", err)
		}
		if err := dev.UpdateLibraryAttachmentDir(ctx, b2.ID, symAtt); !errors.Is(err, ErrAlreadyExists) {
			t.Fatalf("UpdateLibraryAttachmentDir to symlink err = %v, want ErrAlreadyExists", err)
		}
	}

	// Deliberately rebound backup copy with same library_uuid at distinct paths succeeds.
	if _, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "lib1-backup-copy",
		LibraryUUID:   "uuid-1",
		DBPath:        filepath.Join(t.TempDir(), "backup-copy.db"),
		AttachmentDir: filepath.Join(t.TempDir(), "backup-copy-att"),
	}); err != nil {
		t.Fatalf("RegisterLibrary rebound backup copy: %v", err)
	}
	_ = b1
}

func TestTokenValidationAndEmptyAllowlist(t *testing.T) {
	ctx := context.Background()
	dev, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer dev.Close()

	// Library without UUID must be rejected when storing token hashes.
	noUUIDLib, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "no-uuid",
		DBPath:        filepath.Join(t.TempDir(), "no-uuid.db"),
		AttachmentDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("RegisterLibrary no-uuid: %v", err)
	}
	exp := time.Now().Add(24 * time.Hour).UnixMilli()
	if _, err := dev.StoreTokenHash(ctx, StoreTokenInput{
		Kind:      TokenKindPAT,
		LibraryID: noUUIDLib.ID,
		TokenHash: HashToken("tok-no-uuid"),
		Scopes:    []string{ScopeRead},
		ExpiresAt: exp,
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("StoreTokenHash with empty library_uuid err = %v, want ErrInvalidArgument", err)
	}

	uuidLib, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "with-uuid",
		LibraryUUID:   "lib-uuid-123",
		DBPath:        filepath.Join(t.TempDir(), "with-uuid.db"),
		AttachmentDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("RegisterLibrary with-uuid: %v", err)
	}

	// Non-SHA256 digest must be rejected on both StoreTokenHash and LookupTokenByHash.
	if _, err := dev.StoreTokenHash(ctx, StoreTokenInput{
		Kind:      TokenKindPAT,
		LibraryID: uuidLib.ID,
		TokenHash: "not-a-sha256-digest",
		Scopes:    []string{ScopeRead},
		ExpiresAt: exp,
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("StoreTokenHash bad digest err = %v, want ErrInvalidArgument", err)
	}
	if _, err := dev.LookupTokenByHash(ctx, "not-a-sha256-digest"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("LookupTokenByHash bad digest err = %v, want ErrInvalidArgument", err)
	}

	// Scope outside fixed set (e.g. admin) must be rejected.
	if _, err := dev.StoreTokenHash(ctx, StoreTokenInput{
		Kind:      TokenKindPAT,
		LibraryID: uuidLib.ID,
		TokenHash: HashToken("tok-admin"),
		Scopes:    []string{"armari:admin"},
		ExpiresAt: exp,
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("StoreTokenHash invalid scope err = %v, want ErrInvalidArgument", err)
	}

	// Explicit empty ToolAllowlist ([]string{}) = deny-all must survive creation,
	// parent->child inheritance, DB lookup, and JSON serialization.
	parentDigest := HashToken("parent-deny-all")
	parent, err := dev.StoreTokenHash(ctx, StoreTokenInput{
		Kind:          TokenKindPAT,
		LibraryID:     uuidLib.ID,
		TokenHash:     parentDigest,
		Scopes:        []string{ScopeRead},
		ToolAllowlist: []string{},
		ExpiresAt:     exp,
	})
	if err != nil {
		t.Fatalf("StoreTokenHash parent: %v", err)
	}
	if parent.ToolAllowlist == nil || len(parent.ToolAllowlist) != 0 {
		t.Fatalf("parent.ToolAllowlist = %#v, want non-nil empty []string{}", parent.ToolAllowlist)
	}
	childDigest := HashToken("child-of-deny-all")
	child, err := dev.StoreTokenHash(ctx, StoreTokenInput{
		Kind:      TokenKindPAT,
		LibraryID: uuidLib.ID,
		TokenHash: childDigest,
		Scopes:    []string{ScopeRead},
		ParentID:  parent.ID,
		ExpiresAt: exp,
	})
	if err != nil {
		t.Fatalf("StoreTokenHash child: %v", err)
	}
	if child.ToolAllowlist == nil || len(child.ToolAllowlist) != 0 {
		t.Fatalf("child.ToolAllowlist = %#v, want non-nil empty []string{}", child.ToolAllowlist)
	}
	lookedUp, err := dev.LookupTokenByHash(ctx, childDigest, TokenKindPAT)
	if err != nil {
		t.Fatalf("LookupTokenByHash child: %v", err)
	}
	if lookedUp.ToolAllowlist == nil || len(lookedUp.ToolAllowlist) != 0 {
		t.Fatalf("lookedUp.ToolAllowlist = %#v, want non-nil empty []string{}", lookedUp.ToolAllowlist)
	}
	wireJSON, err := json.Marshal(lookedUp)
	if err != nil {
		t.Fatalf("json.Marshal lookedUp: %v", err)
	}
	if !strings.Contains(string(wireJSON), `"toolAllowlist":[]`) {
		t.Fatalf("expected explicit empty toolAllowlist in JSON, got %s", wireJSON)
	}

	// Nil ToolAllowlist (unrestricted) must remain nil and serialize as null.
	unrestrictedDigest := HashToken("unrestricted-tok")
	if _, err := dev.StoreTokenHash(ctx, StoreTokenInput{
		Kind:      TokenKindPAT,
		LibraryID: uuidLib.ID,
		TokenHash: unrestrictedDigest,
		Scopes:    []string{ScopeRead},
		ExpiresAt: exp,
	}); err != nil {
		t.Fatalf("StoreTokenHash unrestricted: %v", err)
	}
	unrestricted, err := dev.LookupTokenByHash(ctx, unrestrictedDigest)
	if err != nil {
		t.Fatalf("LookupTokenByHash unrestricted: %v", err)
	}
	if unrestricted.ToolAllowlist != nil {
		t.Fatalf("unrestricted.ToolAllowlist = %#v, want nil", unrestricted.ToolAllowlist)
	}
	unresJSON, _ := json.Marshal(unrestricted)
	if !strings.Contains(string(unresJSON), `"toolAllowlist":null`) {
		t.Fatalf("expected null toolAllowlist in JSON, got %s", unresJSON)
	}
}

func TestTokenHashStorageLookupAndRevocation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	cur := now
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}

	dev, err := Open(ctx, t.TempDir(), Options{Now: nowFn})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer dev.Close()

	lib, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "main",
		LibraryUUID:   "lib-uuid-main",
		DBPath:        filepath.Join(t.TempDir(), "armari.db"),
		AttachmentDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}

	parentDigest := HashToken("secret-parent-token")
	parentExp := nowFn().Add(24 * time.Hour).UnixMilli()
	created, err := dev.StoreTokenHash(ctx, StoreTokenInput{
		Kind:          TokenKindPAT,
		LibraryID:     lib.ID,
		Label:         "laptop",
		TokenHash:     parentDigest,
		Scopes:        []string{ScopeRead, ScopeContent},
		ToolAllowlist: []string{"search_papers"},
		ExpiresAt:     parentExp,
	})
	if err != nil {
		t.Fatalf("StoreTokenHash parent: %v", err)
	}

	auth, err := dev.LookupTokenByHash(ctx, parentDigest, TokenKindPAT)
	if err != nil {
		t.Fatalf("LookupTokenByHash: %v", err)
	}
	if auth.ID != created.ID || len(auth.Scopes) != 2 || len(auth.ToolAllowlist) != 1 {
		t.Fatalf("lookup record mismatch: %+v", auth)
	}

	// Derived child token cannot exceed parent scopes, allowlist, or expiry.
	if _, err := dev.StoreTokenHash(ctx, StoreTokenInput{
		Kind:      TokenKindPAT,
		LibraryID: lib.ID,
		TokenHash: HashToken("child-bad-scope"),
		Scopes:    []string{ScopeWrite},
		ExpiresAt: nowFn().Add(time.Hour).UnixMilli(),
		ParentID:  created.ID,
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("derived scope escalation err = %v, want ErrInvalidArgument", err)
	}
	if _, err := dev.StoreTokenHash(ctx, StoreTokenInput{
		Kind:      TokenKindPAT,
		LibraryID: lib.ID,
		TokenHash: HashToken("child-bad-exp"),
		Scopes:    []string{ScopeRead},
		ExpiresAt: nowFn().Add(48 * time.Hour).UnixMilli(),
		ParentID:  created.ID,
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("derived TTL escalation err = %v, want ErrInvalidArgument", err)
	}

	// Derived child token inherits parent's tool allowlist and is revoked when parent is revoked.
	childDigest := HashToken("secret-child-token")
	child, err := dev.StoreTokenHash(ctx, StoreTokenInput{
		Kind:      TokenKindPAT,
		LibraryID: lib.ID,
		Label:     "derived",
		TokenHash: childDigest,
		Scopes:    []string{ScopeRead},
		ExpiresAt: nowFn().Add(time.Hour).UnixMilli(),
		ParentID:  created.ID,
	})
	if err != nil {
		t.Fatalf("StoreTokenHash child: %v", err)
	}
	childAuth, err := dev.LookupTokenByHash(ctx, childDigest, TokenKindPAT)
	if err != nil {
		t.Fatalf("LookupTokenByHash child: %v", err)
	}
	if childAuth.ID != child.ID || len(childAuth.ToolAllowlist) != 1 || childAuth.ToolAllowlist[0] != "search_papers" {
		t.Fatalf("derived child allowlist = %v, want [search_papers]", childAuth.ToolAllowlist)
	}
	if _, err := dev.RevokeToken(ctx, created.ID, "compromised"); err != nil {
		t.Fatalf("RevokeToken: %v", err)
	}
	if _, err := dev.LookupTokenByHash(ctx, parentDigest, TokenKindPAT); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("revoked parent err = %v, want ErrTokenRevoked", err)
	}
	if _, err := dev.LookupTokenByHash(ctx, childDigest, TokenKindPAT); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("revoked child err = %v, want ErrTokenRevoked", err)
	}

	// Expiration check.
	shortDigest := HashToken("short-token")
	if _, err := dev.StoreTokenHash(ctx, StoreTokenInput{
		Kind:      TokenKindPAT,
		LibraryID: lib.ID,
		TokenHash: shortDigest,
		Scopes:    []string{ScopeRead},
		ExpiresAt: nowFn().Add(time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatalf("StoreTokenHash short: %v", err)
	}
	advance(2 * time.Hour)
	if _, err := dev.LookupTokenByHash(ctx, shortDigest); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expired token err = %v, want ErrTokenExpired", err)
	}

	// OAuth token family revocation.
	expFuture := nowFn().Add(24 * time.Hour).UnixMilli()
	if _, err := dev.StoreTokenHash(ctx, StoreTokenInput{
		Kind:      TokenKindOAuthRefresh,
		LibraryID: lib.ID,
		TokenHash: HashToken("refresh-1"),
		Scopes:    []string{ScopeRead},
		ClientID:  "cli-app",
		FamilyID:  "fam-1",
		ExpiresAt: expFuture,
	}); err != nil {
		t.Fatalf("StoreTokenHash refresh-1: %v", err)
	}
	if _, err := dev.StoreTokenHash(ctx, StoreTokenInput{
		Kind:      TokenKindOAuthAccess,
		LibraryID: lib.ID,
		TokenHash: HashToken("access-1"),
		Scopes:    []string{ScopeRead},
		ClientID:  "cli-app",
		FamilyID:  "fam-1",
		ExpiresAt: expFuture,
	}); err != nil {
		t.Fatalf("StoreTokenHash access-1: %v", err)
	}
	nRevoked, err := dev.RevokeTokenFamily(ctx, "fam-1", "refresh_reuse")
	if err != nil || nRevoked != 2 {
		t.Fatalf("RevokeTokenFamily = (%d, %v), want (2, nil)", nRevoked, err)
	}
	if _, err := dev.LookupTokenByHash(ctx, HashToken("access-1"), TokenKindOAuthAccess); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("revoked family access err = %v, want ErrTokenRevoked", err)
	}
}

func TestSerializedQuotaFlushesAndLifecycle(t *testing.T) {
	ctx := context.Background()
	dev, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer dev.Close()

	tracker, err := NewQuotaTracker(ctx, dev)
	if err != nil {
		t.Fatalf("NewQuotaTracker: %v", err)
	}

	if err := tracker.Reserve("crossref", "acct", ReserveOptions{}); err != nil {
		t.Fatalf("Reserve 1: %v", err)
	}

	paused := make(chan struct{})
	release := make(chan struct{})
	var flushCalls atomic.Int32
	tracker.beforeSave = func(_ context.Context, _ []QuotaCounter) {
		if flushCalls.Add(1) == 1 {
			close(paused)
			<-release
		}
	}

	flush1Err := make(chan error, 1)
	go func() {
		flush1Err <- tracker.Flush(ctx)
	}()
	<-paused

	// Reservations must not block while Flush 1 is paused on disk I/O.
	if err := tracker.Reserve("crossref", "acct", ReserveOptions{}); err != nil {
		close(release)
		t.Fatalf("Reserve 2 while flush 1 paused: %v", err)
	}

	flush2Err := make(chan error, 1)
	go func() {
		flush2Err <- tracker.Flush(ctx)
	}()

	// Let Flush 1 complete; Flush 2 runs after it and commits count 2.
	time.Sleep(20 * time.Millisecond)
	close(release)
	if err := <-flush1Err; err != nil {
		t.Fatalf("Flush 1: %v", err)
	}
	if err := <-flush2Err; err != nil {
		t.Fatalf("Flush 2: %v", err)
	}
	if err := tracker.Flush(ctx); err != nil {
		t.Fatalf("Flush 3: %v", err)
	}

	persisted, ok, err := dev.GetQuota(ctx, "crossref", "acct")
	if err != nil || !ok {
		t.Fatalf("GetQuota = (%+v, %v, %v)", persisted, ok, err)
	}
	if persisted.RequestCount != 2 {
		t.Fatalf("persisted RequestCount = %d, want 2 (older flush rolled back newer count)", persisted.RequestCount)
	}

	// Start/Stop cycling must cleanly finish without races or waiting on a newer loop.
	tracker.beforeSave = nil
	for i := 0; i < 5; i++ {
		tracker.StartPeriodicFlush(ctx, 5*time.Millisecond)
		if err := tracker.Stop(ctx); err != nil {
			t.Fatalf("Stop cycle %d: %v", i, err)
		}
	}
}

func TestQuotaTrackerPeriodicPersistenceAndWindowStatesAndAuditRetention(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	cur := now
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}

	dev, err := Open(ctx, dataDir, Options{Now: nowFn})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	tracker, err := NewQuotaTracker(ctx, dev)
	if err != nil {
		t.Fatalf("NewQuotaTracker: %v", err)
	}
	tracker.StartPeriodicFlush(ctx, 20*time.Millisecond)

	opts := ReserveOptions{DailyRequestLimit: 2, DailyTokenLimit: 100, Tokens: 40, MinInterval: 500 * time.Millisecond}
	if err := tracker.Reserve("OpenAlex", "acct-1", opts); err != nil {
		t.Fatalf("Reserve 1: %v", err)
	}
	if err := tracker.Reserve("OpenAlex", "acct-1", opts); !errors.Is(err, ErrCooldownActive) {
		t.Fatalf("Reserve within minInterval err = %v, want ErrCooldownActive", err)
	}
	advance(time.Second)
	if err := tracker.Reserve("OpenAlex", "acct-1", opts); err != nil {
		t.Fatalf("Reserve 2: %v", err)
	}
	advance(time.Second)
	if err := tracker.Reserve("OpenAlex", "acct-1", opts); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("Reserve 3 over daily limit err = %v, want ErrQuotaExceeded", err)
	}
	if err := tracker.RecordRetryAfter("OpenAlex", "acct-1", 10*time.Second); err != nil {
		t.Fatalf("RecordRetryAfter: %v", err)
	}
	if err := tracker.Stop(ctx); err != nil {
		t.Fatalf("tracker.Stop: %v", err)
	}

	// Re-open device.db and verify quota persisted across restarts.
	_ = dev.Close()
	dev2, err := Open(ctx, dataDir, Options{Now: nowFn})
	if err != nil {
		t.Fatalf("reopen device.db: %v", err)
	}
	defer dev2.Close()

	tracker2, err := NewQuotaTracker(ctx, dev2)
	if err != nil {
		t.Fatalf("NewQuotaTracker reload: %v", err)
	}
	snap, ok := tracker2.Snapshot("openalex", "acct-1")
	if !ok || snap.RequestCount != 2 || snap.TokenCount != 80 {
		t.Fatalf("reloaded quota snapshot = (%+v, %v), want req=2 tok=80", snap, ok)
	}
	if err := tracker2.Reserve("openalex", "acct-1", ReserveOptions{}); !errors.Is(err, ErrCooldownActive) {
		t.Fatalf("Reserve during persisted Retry-After cooldown err = %v, want ErrCooldownActive", err)
	}

	// Advance to next UTC day: daily count resets once cooldown expires.
	advance(25 * time.Hour)
	if err := tracker2.Reserve("openalex", "acct-1", ReserveOptions{DailyRequestLimit: 2}); err != nil {
		t.Fatalf("Reserve next UTC day: %v", err)
	}

	// Window states round-trip.
	wantWin := map[string]WindowState{
		"main": {X: 100, Y: 50, Width: 1280, Height: 800, Maximized: true, PixelWidth: 2560, PixelHeight: 1600},
	}
	if err := dev2.SaveWindowStates(ctx, wantWin); err != nil {
		t.Fatalf("SaveWindowStates: %v", err)
	}
	gotWin, err := dev2.LoadWindowStates(ctx)
	if err != nil || gotWin["main"] != wantWin["main"] {
		t.Fatalf("LoadWindowStates = (%+v, %v), want %+v", gotWin, err, wantWin)
	}
	if err := dev2.SaveWindowStates(ctx, nil); err != nil {
		t.Fatalf("clear window states: %v", err)
	}
	if emptyWin, err := dev2.LoadWindowStates(ctx); err != nil || len(emptyWin) != 0 {
		t.Fatalf("expected empty window states, got (%+v, %v)", emptyWin, err)
	}

	// Audit log retention: 90 days for entries, 7 days for auth-failure source_addr.
	base := nowFn().UnixMilli()
	// 1. Non-auth-failure must strip source_addr even if passed.
	if err := dev2.RecordAudit(ctx, AuditEntry{
		CreatedAt:   base - (2 * 24 * time.Hour).Milliseconds(),
		OpName:      "paper.list",
		OutcomeCode: "ok",
		AuthFailed:  false,
		SourceAddr:  "203.0.113.10",
	}); err != nil {
		t.Fatalf("RecordAudit ok: %v", err)
	}
	// 2. Recent auth failure (2 days ago): keep entry and source_addr.
	if err := dev2.RecordAudit(ctx, AuditEntry{
		CreatedAt:   base - (2 * 24 * time.Hour).Milliseconds(),
		OpName:      "auth.token",
		OutcomeCode: "unauthorized",
		AuthFailed:  true,
		SourceAddr:  "203.0.113.20",
	}); err != nil {
		t.Fatalf("RecordAudit recent fail: %v", err)
	}
	// 3. 10-day-old auth failure: keep entry, scrub source_addr.
	if err := dev2.RecordAudit(ctx, AuditEntry{
		CreatedAt:   base - (10 * 24 * time.Hour).Milliseconds(),
		OpName:      "auth.token",
		OutcomeCode: "unauthorized",
		AuthFailed:  true,
		SourceAddr:  "203.0.113.30",
	}); err != nil {
		t.Fatalf("RecordAudit 10d fail: %v", err)
	}
	// 4. 95-day-old entry: delete entirely.
	if err := dev2.RecordAudit(ctx, AuditEntry{
		CreatedAt:   base - (95 * 24 * time.Hour).Milliseconds(),
		OpName:      "paper.get",
		OutcomeCode: "ok",
	}); err != nil {
		t.Fatalf("RecordAudit 95d: %v", err)
	}

	pruned, err := dev2.PruneAuditLogs(ctx)
	if err != nil {
		t.Fatalf("PruneAuditLogs: %v", err)
	}
	if pruned.DeletedEntries != 1 || pruned.ScrubbedSourceAddr != 1 {
		t.Fatalf("PruneResult = %+v, want {DeletedEntries:1 ScrubbedSourceAddr:1}", pruned)
	}

	entries, err := dev2.QueryAuditLogs(ctx, AuditFilter{})
	if err != nil {
		t.Fatalf("QueryAuditLogs: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 remaining audit entries, got %d", len(entries))
	}
	for _, e := range entries {
		if e.OpName == "paper.list" && e.SourceAddr != "" {
			t.Fatalf("non-auth-failure entry leaked source_addr %q", e.SourceAddr)
		}
		if e.OutcomeCode == "unauthorized" && e.CreatedAt == base-(2*24*time.Hour).Milliseconds() && e.SourceAddr != "203.0.113.20" {
			t.Fatalf("recent auth failure lost source_addr: %+v", e)
		}
		if e.OutcomeCode == "unauthorized" && e.CreatedAt == base-(10*24*time.Hour).Milliseconds() && e.SourceAddr != "" {
			t.Fatalf("10d-old auth failure should have scrubbed source_addr: %+v", e)
		}
	}

	// #6: PruneAuditLogsAt after reopening handles 8-day source_addr and 91-day entry expiry.
	pruned8, err := dev2.PruneAuditLogsAt(ctx, nowFn().Add(8*24*time.Hour))
	if err != nil {
		t.Fatalf("PruneAuditLogsAt(+8d): %v", err)
	}
	if pruned8.ScrubbedSourceAddr != 1 || pruned8.DeletedEntries != 0 {
		t.Fatalf("PruneAuditLogsAt(+8d) = %+v, want {DeletedEntries:0 ScrubbedSourceAddr:1}", pruned8)
	}
	pruned91, err := dev2.PruneAuditLogsAt(ctx, nowFn().Add(91*24*time.Hour))
	if err != nil {
		t.Fatalf("PruneAuditLogsAt(+91d): %v", err)
	}
	if pruned91.DeletedEntries != 3 {
		t.Fatalf("PruneAuditLogsAt(+91d) = %+v, want DeletedEntries:3", pruned91)
	}
}

// A persisted provider cooldown never exceeds an hour, whatever Retry-After said.
func TestQuotaTrackerRecordRetryAfterIsBounded(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	dev, err := Open(ctx, t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer dev.Close()
	tracker, err := NewQuotaTracker(ctx, dev)
	if err != nil {
		t.Fatalf("NewQuotaTracker: %v", err)
	}
	if err := tracker.RecordRetryAfter("OpenAlex", "", 366*24*time.Hour); err != nil {
		t.Fatalf("RecordRetryAfter: %v", err)
	}
	snap, ok := tracker.Snapshot("OpenAlex", "")
	if !ok {
		t.Fatal("no snapshot")
	}
	if got := time.UnixMilli(snap.CooldownUntil).Sub(now); got != time.Hour {
		t.Fatalf("cooldown = %v, want 1h", got)
	}
}

func TestDenyOutboundIsAtomicIdempotentAndNeverApproves(t *testing.T) {
	ctx := context.Background()
	dev, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer dev.Close()
	lib, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "deny-lib",
		LibraryUUID:   "deny-uuid",
		DBPath:        filepath.Join(t.TempDir(), "armari.db"),
		AttachmentDir: filepath.Join(t.TempDir(), "attachments"),
	})
	if err != nil {
		t.Fatalf("RegisterLibrary: %v", err)
	}
	const target = "https://api.example.org/v1"

	// Never recorded: a single revoked row appears and nothing is approved.
	rev0, _ := dev.PolicyRevision(ctx)
	changed, err := dev.DenyOutbound(ctx, lib.ID, PurposeMetadata, target)
	if err != nil || !changed {
		t.Fatalf("DenyOutbound = (%v, %v), want (true, nil)", changed, err)
	}
	if ok, _ := dev.IsOutboundApproved(ctx, lib.ID, PurposeMetadata, target); ok {
		t.Fatal("origin approved after deny")
	}
	rows, err := dev.ListOutboundApprovals(ctx, lib.ID, true)
	if err != nil || len(rows) != 1 || rows[0].RevokedAt == nil || *rows[0].RevokedAt != rows[0].CreatedAt {
		t.Fatalf("rows = %+v err=%v, want one row revoked at creation", rows, err)
	}
	rev1, _ := dev.PolicyRevision(ctx)
	if rev1 <= rev0 {
		t.Fatalf("policy revision did not advance: %d -> %d", rev0, rev1)
	}
	if active, _ := dev.ListOutboundApprovals(ctx, lib.ID, false); len(active) != 0 {
		t.Fatalf("active rows after deny: %+v", active)
	}

	// Idempotent: a second deny changes nothing and does not bump.
	changed, err = dev.DenyOutbound(ctx, lib.ID, PurposeMetadata, target)
	if err != nil || changed {
		t.Fatalf("second DenyOutbound = (%v, %v), want (false, nil)", changed, err)
	}
	if rev2, _ := dev.PolicyRevision(ctx); rev2 != rev1 {
		t.Fatalf("idempotent deny bumped revision: %d -> %d", rev1, rev2)
	}
	if rows, _ := dev.ListOutboundApprovals(ctx, lib.ID, true); len(rows) != 1 {
		t.Fatalf("idempotent deny added rows: %+v", rows)
	}

	// An active approval is revoked in place (same row, never a second one).
	app, err := dev.ApproveOutbound(ctx, lib.ID, PurposeLLM, target)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := dev.DenyOutbound(ctx, lib.ID, PurposeLLM, target); err != nil || !changed {
		t.Fatalf("DenyOutbound active = (%v, %v)", changed, err)
	}
	if ok, _ := dev.IsOutboundApproved(ctx, lib.ID, PurposeLLM, target); ok {
		t.Fatal("still approved after deny of active row")
	}
	llm := 0
	all, _ := dev.ListOutboundApprovals(ctx, lib.ID, true)
	for _, a := range all {
		if a.Purpose == PurposeLLM {
			llm++
			if a.ID != app.ID || a.RevokedAt == nil {
				t.Fatalf("llm row = %+v, want %s revoked in place", a, app.ID)
			}
		}
	}
	if llm != 1 {
		t.Fatalf("llm rows = %d, want 1", llm)
	}

	// Unknown library and bad URL are rejected without writing.
	if _, err := dev.DenyOutbound(ctx, "missing-lib", PurposeLLM, target); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown library err = %v, want ErrNotFound", err)
	}
	if _, err := dev.DenyOutbound(ctx, lib.ID, PurposeLLM, "ftp://x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("bad url err = %v, want ErrInvalidArgument", err)
	}
}

func TestRenameLibrary(t *testing.T) {
	ctx := context.Background()
	dev, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer dev.Close()
	a, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "default",
		LibraryUUID:   "uuid-a",
		DBPath:        filepath.Join(t.TempDir(), "a.db"),
		AttachmentDir: filepath.Join(t.TempDir(), "att-a"),
	})
	if err != nil {
		t.Fatalf("RegisterLibrary a: %v", err)
	}
	b, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "research",
		LibraryUUID:   "uuid-b",
		DBPath:        filepath.Join(t.TempDir(), "b.db"),
		AttachmentDir: filepath.Join(t.TempDir(), "att-b"),
	})
	if err != nil {
		t.Fatalf("RegisterLibrary b: %v", err)
	}

	rev0, _ := dev.PolicyRevision(ctx)
	renamed, err := dev.RenameLibrary(ctx, b.ID, "papers")
	if err != nil {
		t.Fatalf("RenameLibrary: %v", err)
	}
	if renamed.Name != "papers" || renamed.ID != b.ID {
		t.Fatalf("renamed = %+v", renamed)
	}
	rev1, _ := dev.PolicyRevision(ctx)
	if rev1 <= rev0 {
		t.Fatalf("policy revision did not advance: %d -> %d", rev0, rev1)
	}

	// No-op rename to current name succeeds without bumping policy revision.
	same, err := dev.RenameLibrary(ctx, b.ID, "papers")
	if err != nil || same.Name != "papers" {
		t.Fatalf("idempotent rename = (%+v, %v)", same, err)
	}
	if rev2, _ := dev.PolicyRevision(ctx); rev2 != rev1 {
		t.Fatalf("no-op rename bumped revision: %d -> %d", rev1, rev2)
	}

	// Duplicate name is rejected.
	if _, err := dev.RenameLibrary(ctx, b.ID, a.Name); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate rename err = %v, want ErrAlreadyExists", err)
	}
	// Renaming to another binding's ID or LibraryUUID is rejected so IDs cannot be hijacked.
	if _, err := dev.RenameLibrary(ctx, b.ID, a.ID); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("rename to sibling ID err = %v, want ErrAlreadyExists", err)
	}
	if _, err := dev.RenameLibrary(ctx, b.ID, a.LibraryUUID); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("rename to sibling UUID err = %v, want ErrAlreadyExists", err)
	}
	// Unknown ID returns ErrNotFound.
	if _, err := dev.RenameLibrary(ctx, "missing", "other"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing id err = %v, want ErrNotFound", err)
	}
}

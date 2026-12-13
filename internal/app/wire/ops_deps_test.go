package wire

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
)

// TestReproR2D_6_OpsDepsReadLiveLibraryDirScrapersAndCapabilities verifies review #6:
// BuildOpsDeps / RegisterOps must read LibraryDir, scrapers, and capability flags
// (HasLLM / HasEmbed) dynamically rather than freezing them at registration time.
func TestReproR2D_6_OpsDepsReadLiveLibraryDirScrapersAndCapabilities(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = resolved
	}
	dataDir := filepath.Join(tmp, "data")
	oldLibDir := filepath.Join(tmp, "lib-old")
	newLibDir := filepath.Join(tmp, "lib-new")
	cfgPath := filepath.Join(tmp, "config.toml")

	bus := event.NewBus(event.Options{})
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	devStore, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	secStore := secret.NewStore(secret.NewMemoryBackend())
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: oldLibDir,
		AppVersion: "1.0.0-test",
		Config:     cfgMgr,
		Device:     devStore,
		Secrets:    secStore,
		Events:     bus,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	reg := op.NewRegistry()
	if err := c.RegisterOps(ctx, reg, OpsDepsOptions{
		AppVersion: "1.0.0-test",
		MCPCLIPath: "armari",
		MCPConfigGen: func(opts ops.MCPClientGenOptions) []ops.MCPClientSnippetDTO {
			return []ops.MCPClientSnippetDTO{{
				Client:    "test",
				Transport: "stdio",
				Content:   opts.LibraryDir,
			}}
		},
	}); err != nil {
		t.Fatalf("RegisterOps: %v", err)
	}

	caller := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    c.LibraryID,
		Principal:    "owner",
		ClientID:     "live-deps-test",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}

	invokeAppGet := func() ops.AppGetOut {
		t.Helper()
		res, ierr := reg.Invoke(ctx, caller, "app.get", []byte(`{}`))
		if ierr != nil {
			t.Fatalf("app.get: %v", ierr)
		}
		var out ops.AppGetOut
		if uerr := json.Unmarshal(res.JSON, &out); uerr != nil {
			t.Fatalf("unmarshal app.get: %v", uerr)
		}
		return out
	}

	// 1. Baseline: oldLibDir, HasLLM=false, HasEmbed=true (F-12 builtin default).
	before := invokeAppGet()
	if before.LibraryDir != oldLibDir {
		t.Fatalf("initial app.get libraryDir = %q, want %q", before.LibraryDir, oldLibDir)
	}
	if before.Capabilities.LLM || !before.Capabilities.SemanticSearch {
		t.Fatalf("initial capabilities = %+v, want llm=false semanticSearch=true", before.Capabilities)
	}

	// 2. ChangeLibraryDir -> app.get reflects newLibDir live without re-registering ops.
	if err := c.ChangeLibraryDir(ctx, newLibDir, false); err != nil {
		t.Fatalf("ChangeLibraryDir: %v", err)
	}
	afterDir := invokeAppGet()
	if afterDir.LibraryDir != newLibDir {
		t.Fatalf("app.get libraryDir after ChangeLibraryDir = %q, want %q", afterDir.LibraryDir, newLibDir)
	}

	// 3. ReconfigureServices enabling LLM and Embedding -> app.get flips live, then back to false when disabled.
	rev := cfgMgr.Snapshot().Revision
	applyRes, err := cfgMgr.Apply(ctx, map[string]any{
		"services.llm.provider":       "ollama",
		"services.llm.url":            "http://127.0.0.1:11434",
		"services.llm.model":          "llama3",
		"services.embedding.provider": "ollama",
		"services.embedding.url":      "http://127.0.0.1:11434",
		"services.embedding.model":    "nomic-embed-text",
		"privacy.crossref_mailto":     "live-reloaded@example.com",
	}, rev)
	if err != nil {
		t.Fatalf("cfgMgr.Apply enable services: %v", err)
	}
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices enable: %v", err)
	}

	afterEnable := invokeAppGet()
	if !afterEnable.Capabilities.LLM || !afterEnable.Capabilities.SemanticSearch {
		t.Fatalf("capabilities after ReconfigureServices(enable) = %+v, want llm=true semanticSearch=true", afterEnable.Capabilities)
	}

	// 4. ScrapeDeps.ScrapersFn rebuilds scrapers dynamically with updated privacy.crossref_mailto.
	if err := devStore.UpdateLibraryNetworkMode(ctx, c.LibraryID, device.NetworkIdentifiersOnly); err != nil {
		t.Fatalf("UpdateLibraryNetworkMode: %v", err)
	}
	var seenUA string
	c.httpTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r != nil && strings.Contains(strings.ToLower(r.URL.Hostname()), "crossref") {
			seenUA = r.Header.Get("User-Agent")
		}
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       http.NoBody,
		}, nil
	})
	_, _ = reg.Invoke(ctx, caller, "scrape.search", []byte(`{"doi":"10.1000/live-mailto-check","sources":["crossref"]}`))
	if !strings.Contains(seenUA, "live-reloaded@example.com") {
		t.Fatalf("scrape.search did not pick up updated crossref_mailto live; User-Agent=%q", seenUA)
	}

	// 5. Disable services again -> capabilities flip back to false live.
	if _, err := cfgMgr.Apply(ctx, map[string]any{
		"services.llm.provider":       "",
		"services.embedding.provider": "",
	}, applyRes.Revision); err != nil {
		t.Fatalf("cfgMgr.Apply disable services: %v", err)
	}
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices disable: %v", err)
	}
	afterDisable := invokeAppGet()
	if afterDisable.Capabilities.LLM || afterDisable.Capabilities.SemanticSearch {
		t.Fatalf("capabilities after ReconfigureServices(disable) = %+v, want llm=false semanticSearch=false", afterDisable.Capabilities)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestBuildOpsDepsAuthFailClosedAndRevocationHooks verifies that BuildOpsDeps
// fails closed when Container.Device is nil (no fallback device store) and forwards
// revocation hooks cleanly into ops.AuthDeps when configured.
func TestBuildOpsDepsAuthFailClosedAndRevocationHooks(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")

	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    dataDir,
		LibraryDir: libDir,
		AppVersion: "1.0.0-test",
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	// Explicitly nil Device -> auth ops MUST fail closed with CodeUnavailable.
	c.Device = nil
	reg := op.NewRegistry()
	if err := c.RegisterOps(ctx, reg, OpsDepsOptions{AppVersion: "1.0.0-test"}); err != nil {
		t.Fatalf("RegisterOps: %v", err)
	}
	caller := op.Caller{
		Transport:    op.TransportCLI,
		Locality:     op.LocalityLocal,
		Principal:    "owner",
		ClientID:     "fail-closed-test",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}
	for _, tc := range []struct {
		name  string
		input string
	}{
		{"token.list", `{}`},
		{"passkey.list", `{}`},
		{"audit.list", `{}`},
		{"passkey.bootstrap", `{"label":"x"}`},
	} {
		_, invErr := reg.Invoke(ctx, caller, tc.name, []byte(tc.input))
		if coded, ok := errs.As(invErr); !ok || coded.Code != errs.CodeUnavailable {
			t.Fatalf("%s with nil Device: err=%v, want CodeUnavailable", tc.name, invErr)
		}
	}

	// Verify revocation callbacks pass straight through BuildOpsDeps.
	var gotTok, gotFam, gotPK string
	deps, err := c.BuildOpsDeps(ctx, OpsDepsOptions{
		AppVersion:       "1.0.0-test",
		OnTokenRevoked:   func(id string) { gotTok = id },
		OnFamilyRevoked:  func(id string) { gotFam = id },
		OnPasskeyRevoked: func(id string) { gotPK = id },
	})
	if err != nil {
		t.Fatalf("BuildOpsDeps: %v", err)
	}
	if deps.Auth.Device != nil {
		t.Fatal("expected nil Auth.Device when Container.Device is nil (no fallback)")
	}
	deps.Auth.OnTokenRevoked("tok-1")
	deps.Auth.OnFamilyRevoked("fam-1")
	deps.Auth.OnPasskeyRevoked("pk-1")
	if gotTok != "tok-1" || gotFam != "fam-1" || gotPK != "pk-1" {
		t.Fatalf("revocation hooks mismatch: tok=%q fam=%q pk=%q", gotTok, gotFam, gotPK)
	}
}

func TestBuildOpsDepsFailClosed(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.toml")
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	secStore := secret.NewStore(secret.NewMemoryBackend())
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    filepath.Join(tmp, "data"),
		LibraryDir: filepath.Join(tmp, "lib"),
		AppVersion: "1.0.0-test",
		Config:     cfgMgr,
		Secrets:    secStore,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	// Save original fields and verify nil required deps fail closed.
	origCfg := c.Config
	c.Config = nil
	if _, err := c.BuildOpsDeps(ctx, OpsDepsOptions{}); err == nil {
		t.Fatal("expected BuildOpsDeps to fail closed when Config is nil")
	}
	c.Config = origCfg

	origSec := c.Secrets
	c.Secrets = nil
	if _, err := c.BuildOpsDeps(ctx, OpsDepsOptions{}); err == nil {
		t.Fatal("expected BuildOpsDeps to fail closed when Secrets is nil")
	}
	c.Secrets = origSec

	origSched := c.Sched
	c.Sched = nil
	if _, err := c.BuildOpsDeps(ctx, OpsDepsOptions{}); err == nil {
		t.Fatal("expected BuildOpsDeps to fail closed when Sched is nil on writable container")
	}
	c.Sched = origSched

	if _, err := c.BuildOpsDeps(ctx, OpsDepsOptions{}); err != nil {
		t.Fatalf("BuildOpsDeps with complete container failed: %v", err)
	}
}

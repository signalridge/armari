package wire

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
)

func TestServiceProbeIncludesLLMAndEmbeddingAndRespectsOffline(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")

	const llmURL = "https://llm.example.com"
	const embURL = "https://emb.example.com"
	var llmHits atomic.Int32
	var embHits atomic.Int32

	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{}`
		switch r.URL.Hostname() {
		case "llm.example.com":
			llmHits.Add(1)
			body = `{"models":[]}`
		case "emb.example.com":
			if r.URL.Path != "/v1/models" {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       http.NoBody,
				}, nil
			}
			embHits.Add(1)
			body = `{"data":[]}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	bus := event.NewBus(event.Options{})
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	if _, err := cfgMgr.Apply(ctx, map[string]any{
		"services.llm.provider":       "ollama",
		"services.llm.url":            llmURL,
		"services.llm.model":          "llama3.2",
		"services.embedding.provider": "openai-compatible",
		"services.embedding.url":      embURL,
		"services.embedding.model":    "text-embedding-3-small",
	}, cfgMgr.Snapshot().Revision); err != nil {
		t.Fatalf("config Apply: %v", err)
	}

	devStore, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	secStore := secret.NewStore(secret.NewMemoryBackend())
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       dataDir,
		LibraryDir:    libDir,
		AppVersion:    "1.0.0-test",
		Config:        cfgMgr,
		Device:        devStore,
		Secrets:       secStore,
		Events:        bus,
		HTTPTransport: transport,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	reg := op.NewRegistry()
	if err := c.RegisterOps(ctx, reg, OpsDepsOptions{
		AppVersion: "1.0.0-test",
		MCPCLIPath: "armari",
	}); err != nil {
		t.Fatalf("RegisterOps: %v", err)
	}

	caller := op.Caller{
		Transport:    op.TransportDesktop,
		Locality:     op.LocalityLocal,
		LibraryID:    c.LibraryID,
		Principal:    "owner",
		ClientID:     "probe-test",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: true},
		AllowPrivate: true,
		AllowTrash:   true,
	}

	// 1. In offline mode (default), non-loopback probing must make zero outbound calls.
	resOff, err := reg.Invoke(ctx, caller, "service.probe", []byte(`{}`))
	if err != nil {
		t.Fatalf("service.probe offline: %v", err)
	}
	if llmHits.Load() != 0 || embHits.Load() != 0 {
		t.Fatalf("offline service.probe made outbound calls: llm=%d emb=%d", llmHits.Load(), embHits.Load())
	}
	var offOut ops.ServiceProbeOut
	if err := json.Unmarshal(resOff.JSON, &offOut); err != nil {
		t.Fatalf("unmarshal offline ServiceProbeOut: %v", err)
	}
	seenOff := map[string]bool{}
	for _, it := range offOut.Items {
		seenOff[it.Service] = true
		if (it.Service == "llm" || it.Service == "embedding") && it.Available {
			t.Fatalf("expected %s unavailable in offline mode, got %+v", it.Service, it)
		}
	}
	if !seenOff["llm"] || !seenOff["embedding"] {
		t.Fatalf("expected llm and embedding in service.probe output, got %+v", offOut.Items)
	}

	// 2. Online mode without outbound approval still keeps non-loopback endpoints blocked.
	if err := devStore.UpdateLibraryNetworkMode(ctx, c.LibraryID, device.NetworkIdentifiersOnly); err != nil {
		t.Fatalf("UpdateLibraryNetworkMode: %v", err)
	}
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatalf("ReconfigureNetwork: %v", err)
	}
	if _, err := reg.Invoke(ctx, caller, "service.probe", []byte(`{}`)); err != nil {
		t.Fatalf("service.probe unapproved: %v", err)
	}
	if llmHits.Load() != 0 || embHits.Load() != 0 {
		t.Fatalf("unapproved non-loopback service.probe made outbound calls: llm=%d emb=%d", llmHits.Load(), embHits.Load())
	}

	// 3. Approve non-loopback endpoints and probe again -> llm and embedding are probed and available.
	if _, err := devStore.ApproveOutbound(ctx, c.LibraryID, device.PurposeLLM, llmURL); err != nil {
		t.Fatalf("ApproveOutbound llm: %v", err)
	}
	if _, err := devStore.ApproveOutbound(ctx, c.LibraryID, device.PurposeEmbed, embURL); err != nil {
		t.Fatalf("ApproveOutbound embedding: %v", err)
	}
	if err := c.ReconfigureNetwork(ctx); err != nil {
		t.Fatalf("ReconfigureNetwork approved: %v", err)
	}

	resOn, err := reg.Invoke(ctx, caller, "service.probe", []byte(`{}`))
	if err != nil {
		t.Fatalf("service.probe online: %v", err)
	}
	var onOut ops.ServiceProbeOut
	if err := json.Unmarshal(resOn.JSON, &onOut); err != nil {
		t.Fatalf("unmarshal online ServiceProbeOut: %v", err)
	}
	var llmReady, embReady bool
	for _, it := range onOut.Items {
		if it.Service == "llm" && it.Available && it.Confirmed {
			llmReady = true
		}
		if it.Service == "embedding" && it.Available && it.Confirmed {
			embReady = true
		}
	}
	if !llmReady || !embReady || llmHits.Load() == 0 || embHits.Load() == 0 {
		t.Fatalf("expected llm and embedding available after probe: llmReady=%v embReady=%v hits=(%d,%d) items=%+v",
			llmReady, embReady, llmHits.Load(), embHits.Load(), onOut.Items)
	}
}

// TestServiceProbeAnthropicUsesAnthropicEndpointAndNeverLeaksKeyToLoopbackDefault covers the regression:
// switching services.llm.provider="anthropic" while leaving default services.llm.url="http://127.0.0.1:11434"
// must not probe 127.0.0.1:11434 with the Anthropic API key, and non-loopback plain HTTP must be rejected.
func TestServiceProbeAnthropicUsesAnthropicEndpointAndNeverLeaksKeyToLoopbackDefault(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")

	var loopbackKeyLeaked atomic.Bool
	var httpsAnthHits atomic.Int32
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() == "127.0.0.1" && r.Header.Get("x-api-key") != "" {
			loopbackKeyLeaked.Store(true)
		}
		if r.URL.Hostname() == "anth.example.com" {
			httpsAnthHits.Add(1)
			if r.URL.Path != "/v1/models" {
				t.Errorf("unexpected anthropic probe path %q", r.URL.Path)
			}
			if r.Header.Get("x-api-key") != "sk-ant-top-secret" {
				t.Errorf("missing expected Anthropic API key on approved HTTPS probe")
			}
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"data":[]}`)),
		}, nil
	})

	bus := event.NewBus(event.Options{})
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	// Set provider="anthropic" without clearing default services.llm.url ("http://127.0.0.1:11434").
	if _, err := cfgMgr.Apply(ctx, map[string]any{
		"services.llm.provider":  "anthropic",
		"services.anthropic.url": "http://anth.example.com",
	}, cfgMgr.Snapshot().Revision); err != nil {
		t.Fatalf("config Apply http anthropic: %v", err)
	}

	devStore, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	secStore := secret.NewStore(secret.NewMemoryBackend())
	if err := secStore.Set(ctx, secret.SlotAnthropicAPIKey, "sk-ant-top-secret"); err != nil {
		t.Fatalf("secStore.Set: %v", err)
	}

	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       dataDir,
		LibraryDir:    libDir,
		AppVersion:    "1.0.0-test",
		Config:        cfgMgr,
		Device:        devStore,
		Secrets:       secStore,
		Events:        bus,
		HTTPTransport: transport,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	reg := op.NewRegistry()
	if err := c.RegisterOps(ctx, reg, OpsDepsOptions{AppVersion: "1.0.0-test", MCPCLIPath: "armari"}); err != nil {
		t.Fatalf("RegisterOps: %v", err)
	}
	caller := op.Caller{
		Transport: op.TransportDesktop, Locality: op.LocalityLocal,
		LibraryID: c.LibraryID, Principal: "owner", ClientID: "anth-probe-test",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		AllowPrivate: true, AllowTrash: true,
	}

	// Offline mode: zero requests and never leaks key to 127.0.0.1 default llm.url.
	if _, err := reg.Invoke(ctx, caller, "service.probe", []byte(`{}`)); err != nil {
		t.Fatalf("offline probe: %v", err)
	}
	if loopbackKeyLeaked.Load() {
		t.Fatalf("offline service.probe leaked Anthropic API key to 127.0.0.1")
	}

	// Plain HTTP non-loopback endpoint rejected even in online+approved mode.
	_ = devStore.UpdateLibraryNetworkMode(ctx, c.LibraryID, device.NetworkIdentifiersOnly)
	_, _ = devStore.ApproveOutbound(ctx, c.LibraryID, device.PurposeLLM, "http://anth.example.com")
	_ = c.ReconfigureNetwork(ctx)
	resPlain, err := reg.Invoke(ctx, caller, "service.probe", []byte(`{}`))
	if err != nil {
		t.Fatalf("plain http probe: %v", err)
	}
	var plainOut ops.ServiceProbeOut
	_ = json.Unmarshal(resPlain.JSON, &plainOut)
	for _, it := range plainOut.Items {
		if it.Service == "llm" && !strings.Contains(it.Error, "https") {
			t.Fatalf("expected https error for plain http non-loopback endpoint, got %+v", it)
		}
	}

	// Valid HTTPS approved endpoint probes once and succeeds.
	if _, err := cfgMgr.Apply(ctx, map[string]any{
		"services.anthropic.url": "https://anth.example.com",
	}, cfgMgr.Snapshot().Revision); err != nil {
		t.Fatalf("config Apply https anthropic: %v", err)
	}
	_, _ = devStore.ApproveOutbound(ctx, c.LibraryID, device.PurposeLLM, "https://anth.example.com")
	_ = c.ReconfigureNetwork(ctx)

	resOK, err := reg.Invoke(ctx, caller, "service.probe", []byte(`{}`))
	if err != nil {
		t.Fatalf("https probe: %v", err)
	}
	var okOut ops.ServiceProbeOut
	_ = json.Unmarshal(resOK.JSON, &okOut)
	if httpsAnthHits.Load() != 1 {
		t.Fatalf("expected exactly 1 HTTPS probe to anth.example.com, got %d", httpsAnthHits.Load())
	}
	if loopbackKeyLeaked.Load() {
		t.Fatalf("Anthropic API key leaked to 127.0.0.1 during probe")
	}
	var sawLLMReady bool
	for _, it := range okOut.Items {
		if it.Service == "llm" && it.Available && it.URL == "https://anth.example.com" {
			sawLLMReady = true
		}
	}
	if !sawLLMReady {
		t.Fatalf("expected llm status ready at https://anth.example.com, got %+v", okOut.Items)
	}
}

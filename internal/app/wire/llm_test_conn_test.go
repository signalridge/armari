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

	"github.com/signalridge/armari/internal/app/actions"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
)

func TestContainer_TestLLMConnectionAndServiceProbe(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "lib")
	cfgPath := filepath.Join(tmp, "config.toml")

	const customToken = "ocg_live_custom_secret_987654321"
	var hits atomic.Int32
	var sawAuthHeader atomic.Bool
	var sawSessionHeader atomic.Bool
	var returnModelMissing atomic.Bool
	var force404EchoSecret atomic.Bool

	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		if r.Header.Get("Authorization") == "Bearer "+customToken {
			sawAuthHeader.Store(true)
		}
		if r.Header.Get("x-opencode-session") != "" {
			sawSessionHeader.Store(true)
		}
		if r.URL.Path == "/zen/go/v1/models" {
			if force404EchoSecret.Load() {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{}`)),
				}, nil
			}
			body := `{"data":[{"id":"deepseek-v4.1-flash"},{"id":"glm-5.3"}]}`
			if returnModelMissing.Load() {
				body = `{"data":[{"id":"deepseek-v4.1-flash"}]}`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}
		if force404EchoSecret.Load() {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"Authentication failed for key ` + customToken + `"}}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"data":[]}`)),
		}, nil
	})

	bus := event.NewBus(event.Options{})
	cfgMgr, err := config.Open(config.Options{ConfigPath: cfgPath, Validator: actions.ValidateConfig, EventBus: bus})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	t.Cleanup(func() { _ = cfgMgr.Close() })

	// Offline mode test uses a locked backend to verify Secrets is NEVER read when offline/unapproved.
	lockedStore := secret.NewStore(secret.NewMemoryBackend())
	if err := lockedStore.Set(ctx, secret.SlotLLMAPIKey, customToken); err != nil {
		t.Fatal(err)
	}

	devStore, err := device.Open(ctx, dataDir, device.Options{AppVersion: "1.0.0-test"})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	t.Cleanup(func() { _ = devStore.Close() })

	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       dataDir,
		LibraryDir:    libDir,
		AppVersion:    "1.0.0-test",
		Config:        cfgMgr,
		Device:        devStore,
		Secrets:       lockedStore,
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
	caller := desktopOwnerCaller(c.LibraryID)

	// 1. service.probe must NOT include duplicate "anthropic" row.
	resProbe, err := reg.Invoke(ctx, caller, "service.probe", []byte(`{}`))
	if err != nil {
		t.Fatalf("service.probe: %v", err)
	}
	var probeOut ops.ServiceProbeOut
	_ = json.Unmarshal(resProbe.JSON, &probeOut)
	for _, it := range probeOut.Items {
		if it.Service == "anthropic" {
			t.Fatalf("service.probe emitted duplicate anthropic row: %+v", probeOut.Items)
		}
	}

	// 2. Rejects empty model, unknown OpenCode Go model ("glm-5"), and inline URL credentials without network calls.
	if res, err := reg.Invoke(ctx, caller, "llm.test", []byte(`{"provider":"openai-compatible","preset":"opencodego","model":""}`)); err != nil {
		t.Fatalf("llm.test empty model: %v", err)
	} else if strings.Contains(string(res.JSON), `"ok":true`) {
		t.Fatalf("expected llm.test to reject empty model, got %s", string(res.JSON))
	}
	if res, err := reg.Invoke(ctx, caller, "llm.test", []byte(`{"provider":"openai-compatible","preset":"opencodego","model":"glm-5"}`)); err != nil {
		t.Fatalf("llm.test invented glm-5: %v", err)
	} else if strings.Contains(string(res.JSON), `"ok":true`) {
		t.Fatalf("expected llm.test to reject invented glm-5, got %s", string(res.JSON))
	}
	if res, err := reg.Invoke(ctx, caller, "llm.test", []byte(`{"provider":"openai-compatible","baseUrl":"https://u:p@example.com/v1","model":"x"}`)); err != nil {
		t.Fatalf("llm.test cred URL: %v", err)
	} else if strings.Contains(string(res.JSON), `"ok":true`) || strings.Contains(string(res.JSON), "u:p@") {
		t.Fatalf("expected URL credentials rejected without echoing, got %s", string(res.JSON))
	}
	// Save-time ValidateConfig also rejects empty model & unknown opencodego model ("glm-5").
	if _, err := cfgMgr.Apply(ctx, map[string]any{
		"services.llm.provider": "openai-compatible",
		"services.llm.preset":   "opencodego",
		"services.llm.model":    "glm-5",
	}, cfgMgr.Snapshot().Revision); err == nil {
		t.Fatalf("expected setting apply to reject invented opencodego model glm-5")
	}
	// Uniform preset/api validation when provider omitted in llm.test.
	if _, err := reg.Invoke(ctx, caller, "llm.test", []byte(`{"preset":"opencodego"}`)); err == nil {
		t.Fatalf("expected partial draft incompatible preset rejected")
	}

	// 3. Offline mode blocks non-loopback llm.test with zero HTTP hits and HasSecret=false (never reads keyring).
	testPayload := `{"provider":"openai-compatible","preset":"opencodego","baseUrl":"https://opencode.ai/zen/go/v1","model":"deepseek-v4.1-flash"}`
	resOff, err := reg.Invoke(ctx, caller, "llm.test", []byte(testPayload))
	if err != nil {
		t.Fatalf("llm.test offline: %v", err)
	}
	var outOff ops.LLMTestOut
	_ = json.Unmarshal(resOff.JSON, &outOff)
	if outOff.OK || outOff.HasSecret || hits.Load() != 0 {
		t.Fatalf("expected offline llm.test blocked with 0 hits & no secret lookup, got out=%+v hits=%d", outOff, hits.Load())
	}

	// 4. Online + approved sends bearer key + session header, validates /models catalog, and scrubs 401 token echoes.
	_ = devStore.UpdateLibraryNetworkMode(ctx, c.LibraryID, device.NetworkIdentifiersOnly)
	if _, err := devStore.ApproveOutbound(ctx, c.LibraryID, device.PurposeLLM, "https://opencode.ai/zen/go/v1"); err != nil {
		t.Fatalf("ApproveOutbound: %v", err)
	}
	_ = c.ReconfigureNetwork(ctx)

	resOK, err := reg.Invoke(ctx, caller, "llm.test", []byte(`{"provider":"openai-compatible","preset":"opencodego","baseUrl":"https://opencode.ai/zen/go/v1","model":"glm-5.3"}`))
	if err != nil {
		t.Fatalf("llm.test approved: %v", err)
	}
	if strings.Contains(string(resOK.JSON), customToken) {
		t.Fatalf("llm.test echoed secret!")
	}
	var outOK ops.LLMTestOut
	_ = json.Unmarshal(resOK.JSON, &outOK)
	if !outOK.OK || !outOK.Approved || !outOK.HasSecret || !sawAuthHeader.Load() || !sawSessionHeader.Load() {
		t.Fatalf("unexpected approved llm.test outcome: %+v", outOK)
	}

	// 4b. When /models does not list target model, TestLLMConnection reports failure.
	returnModelMissing.Store(true)
	resMiss, _ := reg.Invoke(ctx, caller, "llm.test", []byte(`{"provider":"openai-compatible","preset":"opencodego","baseUrl":"https://opencode.ai/zen/go/v1","model":"glm-5.3"}`))
	var outMiss ops.LLMTestOut
	_ = json.Unmarshal(resMiss.JSON, &outMiss)
	if outMiss.OK || !strings.Contains(outMiss.Error, "not listed") {
		t.Fatalf("expected unlisted model rejection from /models catalog, got %+v", outMiss)
	}
	returnModelMissing.Store(false)

	// 4c. On 404 fallback -> 401 echoing custom ocg_ token, Error must redact plaintext token.
	force404EchoSecret.Store(true)
	resLeak, err := reg.Invoke(ctx, caller, "llm.test", []byte(`{"provider":"openai-compatible","preset":"opencodego","baseUrl":"https://opencode.ai/zen/go/v1","model":"glm-5.3"}`))
	if err != nil {
		t.Fatalf("llm.test fallback 401: %v", err)
	}
	if strings.Contains(string(resLeak.JSON), customToken) {
		t.Fatalf("BUG: llm.test leaked custom secret in error response: %s", string(resLeak.JSON))
	}
}

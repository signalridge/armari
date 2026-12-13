package wire

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/secret"
)

type wireRoundTripFunc func(*http.Request) (*http.Response, error)

func (f wireRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRegression_ReconfigureServicesUnapprovedSiblingIsolationAndSearcherRebuild(t *testing.T) {
	ctx := context.Background()
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Secrets:       secret.NewStore(secret.NewMemoryBackend()),
		HTTPTransport: noopHTTPTransport{},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	// Configure an unapproved remote embedding service alongside a valid local Ollama LLM.
	snap := c.Config.Snapshot()
	if _, err := c.Config.Apply(ctx, map[string]any{
		"services.embedding.provider": "openai",
		"services.embedding.model":    "text-embedding-3-small",
		"services.llm.provider":       "ollama",
		"services.llm.url":            "http://127.0.0.1:11434",
		"services.llm.model":          "qwen3:8b",
		"services.rerank.provider":    "cohere",
		"services.rerank.model":       "rerank-v3.5",
	}, snap.Revision); err != nil {
		t.Fatalf("Config.Apply: %v", err)
	}

	// Approve ONLY rerank; leave embedding unapproved.
	if _, err := c.Device.ApproveOutbound(ctx, c.LibraryID, device.PurposeRerank, "https://api.cohere.com"); err != nil {
		t.Fatalf("ApproveOutbound rerank: %v", err)
	}

	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices with unapproved sibling returned error: %v", err)
	}

	c.mu.RLock()
	gotLLM := c.llmClient
	gotEmbed := c.embedder
	gotRerank := c.reranker
	prevSearcher := c.searcher
	c.mu.RUnlock()

	if gotEmbed != nil {
		t.Fatalf("expected unapproved remote embedder to stay inactive (nil)")
	}
	if gotLLM == nil {
		t.Fatalf("unapproved services.embedding prevented local Ollama LLM from being configured")
	}
	if gotRerank == nil {
		t.Fatalf("unapproved services.embedding prevented approved Cohere reranker from being configured")
	}

	// Revoking rerank approval must clear c.reranker AND rebuild c.searcher even while embedding remains unapproved.
	approvals, err := c.Device.ListOutboundApprovals(ctx, c.LibraryID, false)
	if err != nil || len(approvals) == 0 {
		t.Fatalf("ListOutboundApprovals: %v (len=%d)", err, len(approvals))
	}
	if err := c.Device.RevokeOutboundApproval(ctx, approvals[0].ID); err != nil {
		t.Fatalf("RevokeOutboundApproval: %v", err)
	}
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices after revoke: %v", err)
	}

	c.mu.RLock()
	afterRerank := c.reranker
	afterSearcher := c.searcher
	c.mu.RUnlock()

	if afterRerank != nil {
		t.Fatalf("expected revoked reranker to be cleared immediately")
	}
	if afterSearcher == prevSearcher {
		t.Fatalf("expected Searcher to be rebuilt after rerank revocation even with unapproved embedding")
	}
}

func TestRegression_SecretLifecycleWithoutRestartAndCloudEmbedMissingKey(t *testing.T) {
	ctx := context.Background()

	var lastAuth atomic.Value
	lastAuth.Store("")
	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     "cmpl-local",
			"object": "chat.completion",
			"model":  "local-vllm",
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": `{"ok":true}`},
			}},
			"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8},
		})
	}))
	defer vllmSrv.Close()

	var cloudEmbedHits atomic.Int32
	rt := wireRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == "api.openai.com" {
			cloudEmbedHits.Add(1)
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"unauthorized"}}`)),
				Request:    req,
			}, nil
		}
		return http.DefaultTransport.RoundTrip(req)
	})

	secStore := secret.NewStore(secret.NewMemoryBackend())
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Secrets:       secStore,
		HTTPTransport: rt,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	if err := c.Device.UpdateLibraryNetworkMode(ctx, c.LibraryID, device.NetworkIdentifiersOnly); err != nil {
		t.Fatalf("UpdateLibraryNetworkMode: %v", err)
	}
	if _, err := c.Device.ApproveOutbound(ctx, c.LibraryID, device.PurposeEmbed, "https://api.openai.com"); err != nil {
		t.Fatalf("ApproveOutbound embed: %v", err)
	}

	// Configure optional-key local vLLM + cloud OpenAI embedder BEFORE setting any secrets.
	snap := c.Config.Snapshot()
	if _, err := c.Config.Apply(ctx, map[string]any{
		"services.llm.provider":       "openai-compatible",
		"services.llm.preset":         "vllm",
		"services.llm.url":            vllmSrv.URL + "/v1",
		"services.llm.model":          "local-vllm",
		"services.embedding.provider": "openai",
		"services.embedding.model":    "text-embedding-3-small",
	}, snap.Revision); err != nil {
		t.Fatalf("Config.Apply: %v", err)
	}
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices: %v", err)
	}

	// 1. vLLM works without key, then picks up newly saved secret WITHOUT calling ReconfigureServices,
	//    then continues working after secret.Delete.
	c.mu.RLock()
	llmClient := c.llmClient
	embClient := c.embedder
	c.mu.RUnlock()

	req := llm.Request{
		Prompt: "ping",
		Schema: json.RawMessage(`{"type":"object","required":["ok"],"properties":{"ok":{"type":"boolean"}}}`),
	}
	if _, _, err := llmClient.Generate(ctx, req); err != nil {
		t.Fatalf("vLLM generate before secret.Set: %v", err)
	}
	if got := lastAuth.Load().(string); got != "" {
		t.Fatalf("expected empty Authorization before secret.Set, got %q", got)
	}

	if err := secStore.Set(ctx, secret.SlotLLMAPIKey, "sk-saved-via-op"); err != nil {
		t.Fatalf("secStore.Set: %v", err)
	}
	if _, _, err := llmClient.Generate(ctx, req); err != nil {
		t.Fatalf("vLLM generate after secret.Set: %v", err)
	}
	if got := lastAuth.Load().(string); got != "Bearer sk-saved-via-op" {
		t.Fatalf("secret lifecycle regression: expected Authorization=%q without restart, got %q", "Bearer sk-saved-via-op", got)
	}

	if err := secStore.Delete(ctx, secret.SlotLLMAPIKey); err != nil {
		t.Fatalf("secStore.Delete: %v", err)
	}
	if _, _, err := llmClient.Generate(ctx, req); err != nil {
		t.Fatalf("vLLM generate after secret.Delete should still work for optional-key local provider: %v", err)
	}
	if got := lastAuth.Load().(string); got != "" {
		t.Fatalf("expected empty Authorization after secret.Delete, got %q", got)
	}

	// 2. Cloud OpenAI embedder with empty secret slot fails locally with ErrMissingAPIKey and sends 0 HTTP requests.
	if _, err := embClient.EmbedDocuments(ctx, []string{"test chunk"}); !errors.Is(err, embed.ErrMissingAPIKey) {
		t.Fatalf("expected embed.ErrMissingAPIKey for unpopulated cloud OpenAI embedder, got %v", err)
	}
	if cloudEmbedHits.Load() != 0 {
		t.Fatalf("cloud OpenAI embedder without key sent %d unauthenticated HTTP requests, want 0", cloudEmbedHits.Load())
	}
}

func TestRegression_ProbeJinaAndVoyageUseServiceEndpoint(t *testing.T) {
	ctx := context.Background()
	var paths []string
	rt := wireRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Host+req.URL.Path)
		if req.Header.Get("Authorization") != "Bearer test-key" {
			return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
		}
		// Real Jina/Voyage POST-only endpoints reply 405 Method Not Allowed to GET.
		return &http.Response{StatusCode: http.StatusMethodNotAllowed, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
	})

	secStore := secret.NewStore(secret.NewMemoryBackend())
	_ = secStore.Set(ctx, secret.SlotEmbeddingAPIKey, "test-key")
	_ = secStore.Set(ctx, secret.SlotRerankAPIKey, "test-key")

	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:       t.TempDir(),
		LibraryDir:    t.TempDir(),
		Secrets:       secStore,
		HTTPTransport: rt,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	if err := c.Device.UpdateLibraryNetworkMode(ctx, c.LibraryID, device.NetworkIdentifiersOnly); err != nil {
		t.Fatal(err)
	}
	_, _ = c.Device.ApproveOutbound(ctx, c.LibraryID, device.PurposeEmbed, "https://api.jina.ai")
	_, _ = c.Device.ApproveOutbound(ctx, c.LibraryID, device.PurposeRerank, "https://api.voyageai.com")

	snap := c.Config.Snapshot()
	if _, err := c.Config.Apply(ctx, map[string]any{
		"services.embedding.provider": "jina",
		"services.embedding.model":    "jina-embeddings-v3",
		"services.embedding.dim":      1024,
		"services.rerank.provider":    "voyage",
		"services.rerank.model":       "rerank-2",
	}, snap.Revision); err != nil {
		t.Fatal(err)
	}
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatal(err)
	}

	statuses := c.ProbeAllServices(ctx)
	var jinaOK, voyageOK bool
	for _, st := range statuses {
		if st.Service == "embedding" && st.Available {
			jinaOK = true
		}
		if st.Service == "rerank" && st.Available {
			voyageOK = true
		}
	}
	if !jinaOK || !voyageOK {
		t.Fatalf("expected jina embedding and voyage rerank probes available on HTTP 405, got %+v (paths=%v)", statuses, paths)
	}
	for _, p := range paths {
		if strings.HasSuffix(p, "/models") {
			t.Fatalf("jina/voyage probe must not hit non-existent /models endpoint, got paths=%v", paths)
		}
	}
}

func TestRegression_UnifiedBuiltinAndRemoteRerankerSwitch(t *testing.T) {
	ctx := context.Background()
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	// 1. Default config activates built-in fast embedder and leaves reranker off.
	c.mu.RLock()
	hasBuiltinEmb := c.embedder != nil && c.embedSpec != nil && c.embedSpec.Provider == "builtin"
	initialRR := c.reranker
	c.mu.RUnlock()
	if !hasBuiltinEmb {
		t.Fatalf("expected default built-in embedder to be active")
	}
	if initialRR != nil {
		t.Fatalf("expected reranker disabled by default")
	}

	// 2. Enable built-in reranker via services.rerank.provider = "builtin".
	snap := c.Config.Snapshot()
	if _, err := c.Config.Apply(ctx, map[string]any{
		"services.rerank.provider": "builtin",
		"services.rerank.top_n":    12,
	}, snap.Revision); err != nil {
		t.Fatalf("Config.Apply builtin rerank: %v", err)
	}
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices builtin rerank: %v", err)
	}
	c.mu.RLock()
	builtinRR := c.reranker
	builtinTopK := c.rerankTopK
	c.mu.RUnlock()
	if builtinRR == nil || builtinTopK != 12 {
		t.Fatalf("expected built-in reranker active with topK=12, got rr=%T topK=%d", builtinRR, builtinTopK)
	}

	// 3. Switch seamlessly to approved remote Cohere reranker on the same container.
	if err := c.Device.UpdateLibraryNetworkMode(ctx, c.LibraryID, device.NetworkIdentifiersOnly); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Device.ApproveOutbound(ctx, c.LibraryID, device.PurposeRerank, "https://api.cohere.com"); err != nil {
		t.Fatal(err)
	}
	snap = c.Config.Snapshot()
	if _, err := c.Config.Apply(ctx, map[string]any{
		"services.rerank.provider": "cohere",
		"services.rerank.model":    "rerank-v3.5",
		"services.rerank.top_n":    8,
	}, snap.Revision); err != nil {
		t.Fatalf("Config.Apply cohere rerank: %v", err)
	}
	if err := c.ReconfigureServices(ctx); err != nil {
		t.Fatalf("ReconfigureServices cohere rerank: %v", err)
	}
	c.mu.RLock()
	remoteRR := c.reranker
	remoteTopK := c.rerankTopK
	c.mu.RUnlock()
	if remoteRR == nil || remoteTopK != 8 {
		t.Fatalf("expected remote Cohere reranker active with topK=8, got rr=%T topK=%d", remoteRR, remoteTopK)
	}
	if _, isAdapter := remoteRR.(rerankSearchAdapter); !isAdapter {
		t.Fatalf("expected rerankSearchAdapter for remote reranker, got %T", remoteRR)
	}
}

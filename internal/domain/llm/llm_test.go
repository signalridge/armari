package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/privacy"
)

type cassetteFile struct {
	Version      int                   `json:"version"`
	Interactions []cassetteInteraction `json:"interactions"`
}

type cassetteInteraction struct {
	Request struct {
		Method string `json:"method"`
		Path   string `json:"path"`
	} `json:"request"`
	Response struct {
		Status  int                 `json:"status"`
		Headers map[string][]string `json:"headers"`
		Body    json.RawMessage     `json:"body"`
	} `json:"response"`
}

type cassetteTransport struct {
	t            *testing.T
	interactions []cassetteInteraction
	mu           sync.Mutex
	idx          int
	captured     []capturedRequest
}

type capturedRequest struct {
	Method  string
	URL     string
	Path    string
	Headers http.Header
	Body    []byte
}

func loadCassetteTransport(t *testing.T, name string) *cassetteTransport {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "cassettes", name))
	if err != nil {
		t.Fatalf("read cassette %s: %v", name, err)
	}
	var cf cassetteFile
	if err := json.Unmarshal(raw, &cf); err != nil {
		t.Fatalf("unmarshal cassette %s: %v", name, err)
	}
	return &cassetteTransport{t: t, interactions: cf.Interactions}
}

func (c *cassetteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.idx >= len(c.interactions) {
		return nil, errors.New("cassette exhausted")
	}
	inter := c.interactions[c.idx]
	c.idx++

	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
	}
	c.captured = append(c.captured, capturedRequest{
		Method:  req.Method,
		URL:     req.URL.String(),
		Path:    req.URL.Path,
		Headers: req.Header.Clone(),
		Body:    body,
	})

	if inter.Request.Method != "" && req.Method != inter.Request.Method {
		c.t.Errorf("cassette request method = %q, want %q", req.Method, inter.Request.Method)
	}
	if inter.Request.Path != "" && req.URL.Path != inter.Request.Path {
		c.t.Errorf("cassette request path = %q, want %q", req.URL.Path, inter.Request.Path)
	}

	hdr := make(http.Header)
	for k, vals := range inter.Response.Headers {
		hdr[k] = append([]string(nil), vals...)
	}
	return &http.Response{
		StatusCode: inter.Response.Status,
		Header:     hdr,
		Body:       io.NopCloser(bytes.NewReader(inter.Response.Body)),
		Request:    req,
	}, nil
}

func (c *cassetteTransport) requests() []capturedRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]capturedRequest(nil), c.captured...)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fastRetry() RetryConfig {
	return RetryConfig{
		MaxAttempts:    3,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     5 * time.Millisecond,
	}
}

func TestProvidersGenerateObjectFromCassettes(t *testing.T) {
	t.Parallel()

	schema := json.RawMessage(`{
		"type":"object",
		"additionalProperties":false,
		"required":["tldr"],
		"properties":{
			"tldr":{"type":"string"},
			"code_url":{"type":"string"}
		}
	}`)

	t.Run("ollama_native", func(t *testing.T) {
		ct := loadCassetteTransport(t, "ollama_chat.json")
		client, err := NewClient(ClientConfig{
			Provider:   "ollama",
			Model:      "qwen3:8b",
			AppVersion: "0.9.0",
			Transport:  ct,
			Retry:      RetryConfig{MaxAttempts: 1},
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		if client.ModelID() != "ollama:qwen3:8b" || !client.IsLoopback() {
			t.Fatalf("ModelID=%q loopback=%v", client.ModelID(), client.IsLoopback())
		}
		raw, usage, err := client.Generate(context.Background(), Request{
			System: "Extract JSON.",
			Prompt: "Paper text.",
			Schema: schema,
		})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		var out struct {
			TLDR string `json:"tldr"`
		}
		if err := json.Unmarshal(raw, &out); err != nil || out.TLDR != "Compact Ollama summary" {
			t.Fatalf("raw=%s err=%v", raw, err)
		}
		if usage.InputTokens != 42 || usage.OutputTokens != 13 || usage.TotalTokens != 55 {
			t.Fatalf("usage = %+v", usage)
		}
		reqs := ct.requests()
		if len(reqs) != 1 || reqs[0].Headers.Get("User-Agent") != "armari/0.9.0" {
			t.Fatalf("unexpected requests: %+v", reqs)
		}
	})

	t.Run("openai_chat_strips_optional_nulls", func(t *testing.T) {
		ct := loadCassetteTransport(t, "openai_chat.json")
		var secretCalls atomic.Int32
		client, err := NewClient(ClientConfig{
			Provider:         "openai",
			API:              "chat",
			Model:            "gpt-4o-mini",
			SecretRef:        "openai_api_key",
			AllowNonLoopback: true,
			Secrets: SecretFunc(func(_ context.Context, ref string) (string, error) {
				secretCalls.Add(1)
				if ref != "openai_api_key" {
					return "", errors.New("unexpected ref")
				}
				return "sk-test-openai-secret", nil
			}),
			Transport: ct,
			Retry:     RetryConfig{MaxAttempts: 1},
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		if client.ModelID() != "openai:gpt-4o-mini" || client.IsLoopback() {
			t.Fatalf("ModelID=%q loopback=%v", client.ModelID(), client.IsLoopback())
		}
		raw, usage, err := client.Generate(context.Background(), Request{
			Prompt:     "Summarize",
			SchemaName: "paper_card",
			Schema:     schema,
		})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if secretCalls.Load() != 1 {
			t.Fatalf("secretCalls = %d, want 1", secretCalls.Load())
		}
		if strings.Contains(string(raw), `"code_url"`) {
			t.Fatalf("expected optional null code_url to be stripped, got %s", raw)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil || out["tldr"] != "OpenAI strict summary" {
			t.Fatalf("raw=%s err=%v", raw, err)
		}
		if usage.TotalTokens != 125 {
			t.Fatalf("usage = %+v", usage)
		}
		reqs := ct.requests()
		if len(reqs) != 1 || reqs[0].Headers.Get("Authorization") != "Bearer sk-test-openai-secret" {
			t.Fatalf("missing auth header: %+v", reqs)
		}
	})

	t.Run("openai_responses", func(t *testing.T) {
		ct := loadCassetteTransport(t, "openai_responses.json")
		client, err := NewClient(ClientConfig{
			Provider:         "openai",
			API:              "responses",
			Model:            "gpt-4.1-mini",
			SecretRef:        "openai_api_key",
			AllowNonLoopback: true,
			Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "sk-resp", nil }),
			Transport:        ct,
			Retry:            RetryConfig{MaxAttempts: 1},
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		raw, usage, err := client.Generate(context.Background(), Request{
			Prompt: "Summarize",
			Schema: schema,
		})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if !strings.Contains(string(raw), "Responses API summary") || usage.TotalTokens != 82 {
			t.Fatalf("raw=%s usage=%+v", raw, usage)
		}
	})

	t.Run("anthropic_messages", func(t *testing.T) {
		ct := loadCassetteTransport(t, "anthropic_messages.json")
		client, err := NewClient(ClientConfig{
			Provider:         "anthropic",
			Model:            "claude-sonnet-4-5",
			SecretRef:        "anthropic_api_key",
			AllowNonLoopback: true,
			Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "ant-key-123", nil }),
			Transport:        ct,
			Retry:            RetryConfig{MaxAttempts: 1},
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		raw, usage, err := client.Generate(context.Background(), Request{
			System:     "Be exact.",
			Prompt:     "Extract card.",
			SchemaName: "paper_card",
			Schema:     schema,
		})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if !strings.Contains(string(raw), "Anthropic native JSON card") || usage.TotalTokens != 100 {
			t.Fatalf("raw=%s usage=%+v", raw, usage)
		}
		reqs := ct.requests()
		if len(reqs) != 1 || reqs[0].Headers.Get("x-api-key") != "ant-key-123" || reqs[0].Headers.Get("anthropic-version") == "" {
			t.Fatalf("unexpected anthropic headers: %+v", reqs)
		}
	})

	t.Run("gemini", func(t *testing.T) {
		ct := loadCassetteTransport(t, "gemini_generate.json")
		client, err := NewClient(ClientConfig{
			Provider:         "gemini",
			Model:            "gemini-2.5-flash",
			SecretRef:        "gemini_api_key",
			AllowNonLoopback: true,
			Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "gem-key-xyz", nil }),
			Transport:        ct,
			Retry:            RetryConfig{MaxAttempts: 1},
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		if client.ModelID() != "gemini:gemini-2.5-flash" {
			t.Fatalf("ModelID=%q", client.ModelID())
		}
		raw, usage, err := client.Generate(context.Background(), Request{
			Prompt: "Summarize",
			Schema: schema,
		})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if !strings.Contains(string(raw), "Gemini structured summary") || usage.TotalTokens != 69 {
			t.Fatalf("raw=%s usage=%+v", raw, usage)
		}
		reqs := ct.requests()
		if len(reqs) != 1 || reqs[0].Headers.Get("x-goog-api-key") != "gem-key-xyz" {
			t.Fatalf("expected x-goog-api-key header, got %+v", reqs)
		}
		if strings.Contains(reqs[0].URL, "gem-key-xyz") {
			t.Fatalf("API key must never be sent in query URL")
		}
	})

	t.Run("opencodego_legacy_gateway_ua_and_session_header", func(t *testing.T) {
		ct := loadCassetteTransport(t, "opencodego_card.json")
		client, err := NewClient(ClientConfig{
			Provider:         "openai-compatible",
			Preset:           "opencodego",
			Model:            "legacy-custom-model",
			AppVersion:       "0.5.0",
			SecretRef:        "llm_api_key",
			AllowNonLoopback: true,
			Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "ocg-secret", nil }),
			Transport:        ct,
			Retry:            RetryConfig{MaxAttempts: 1},
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		if client.ModelID() != "opencodego:legacy-custom-model" {
			t.Fatalf("ModelID=%q, want opencodego:legacy-custom-model", client.ModelID())
		}
		envSchema := json.RawMessage(`{
			"type":"object",
			"required":["title","domain","methods","metrics"],
			"properties":{
				"title":{"type":"string"},
				"domain":{"type":"string"},
				"methods":{"type":"array","items":{"type":"string"}},
				"metrics":{
					"type":"array",
					"items":{
						"type":"object",
						"required":["name","value"],
						"properties":{"name":{"type":"string"},"value":{"type":"string"}}
					}
				}
			}
		}`)
		raw, usage, err := client.Generate(context.Background(), Request{
			System:     "Extract structured paper metadata.",
			Prompt:     "Abstract text.",
			SchemaName: "response",
			Schema:     envSchema,
		})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		var out struct {
			Title   string   `json:"title"`
			Domain  string   `json:"domain"`
			Methods []string `json:"methods"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal live opencodego payload: %v (raw=%s)", err, raw)
		}
		if !strings.Contains(out.Title, "Sparse-Route Indexing") || len(out.Methods) < 3 {
			t.Fatalf("unexpected live opencodego output: %+v", out)
		}
		if usage.TotalTokens != 908 {
			t.Fatalf("usage = %+v", usage)
		}
		reqs := ct.requests()
		if len(reqs) != 1 {
			t.Fatalf("requests = %d, want 1", len(reqs))
		}
		if gotUA := reqs[0].Headers.Get("User-Agent"); gotUA != "armari/0.5.0" {
			t.Fatalf("User-Agent = %q, want armari/0.5.0", gotUA)
		}
		if gotSess := reqs[0].Headers.Get("x-opencode-session"); strings.TrimSpace(gotSess) == "" {
			t.Fatalf("expected non-empty x-opencode-session header on OpenCode Go request")
		}
	})

	t.Run("deepseek_preset_repairs_fenced_json", func(t *testing.T) {
		ct := loadCassetteTransport(t, "deepseek_prompt_json.json")
		client, err := NewClient(ClientConfig{
			Provider:         "openai-compatible",
			Preset:           "deepseek",
			Model:            "deepseek-chat",
			SecretRef:        "llm_api_key",
			AllowNonLoopback: true,
			Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "ds-key", nil }),
			Transport:        ct,
			Retry:            RetryConfig{MaxAttempts: 1},
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		raw, usage, err := client.Generate(context.Background(), Request{
			Prompt: "Summarize",
			Schema: schema,
		})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if !strings.Contains(string(raw), "DeepSeek prompt JSON summary") || usage.TotalTokens != 78 {
			t.Fatalf("raw=%s usage=%+v", raw, usage)
		}
	})
}

func TestLoopbackPolicyAndMissingSecret(t *testing.T) {
	t.Parallel()

	if _, err := NewClient(ClientConfig{
		Provider: "ollama",
		BaseURL:  "https://example.com",
		Model:    "qwen3:8b",
	}); !errors.Is(err, ErrNonLoopbackEndpoint) {
		t.Fatalf("ollama non-loopback err = %v, want ErrNonLoopbackEndpoint", err)
	} else if ClassifyError(err) != ClassNeedsUser {
		t.Fatalf("class = %q, want needs_user", ClassifyError(err))
	}

	if _, err := NewClient(ClientConfig{
		Provider: "openai",
		Model:    "gpt-4o",
		Secrets:  SecretFunc(func(context.Context, string) (string, error) { return "k", nil }),
	}); !errors.Is(err, ErrNonLoopbackEndpoint) {
		t.Fatalf("openai default non-loopback err = %v, want ErrNonLoopbackEndpoint", err)
	}

	if _, err := NewClient(ClientConfig{
		Provider: "anthropic",
		Secrets:  SecretFunc(func(context.Context, string) (string, error) { return "k", nil }),
	}); !errors.Is(err, ErrNonLoopbackEndpoint) {
		t.Fatalf("anthropic default non-loopback err = %v, want ErrNonLoopbackEndpoint", err)
	}

	if _, err := NewClient(ClientConfig{
		Provider:         "anthropic",
		AllowNonLoopback: true,
	}); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("anthropic missing secret provider err = %v, want ErrMissingAPIKey", err)
	}

	if _, err := NewClient(ClientConfig{
		Provider:         "openai-compatible",
		Preset:           "opencodego",
		Model:            "glm-5.3",
		AllowNonLoopback: true,
	}); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("opencodego missing secret provider err = %v, want ErrMissingAPIKey", err)
	}
}

func TestNoEnvCredentialReads(t *testing.T) {
	// Set common vendor env vars and confirm adapter never reads them when Secrets returns empty/error.
	t.Setenv("OPENAI_API_KEY", "sk-env-must-never-be-read")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env-must-never-be-read")
	t.Setenv("GEMINI_API_KEY", "AIza-env-must-never-be-read")

	var reached atomic.Bool
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		reached.Store(true)
		return nil, errors.New("should not reach transport when secret slot is empty")
	})

	client, err := NewClient(ClientConfig{
		Provider:         "openai",
		Model:            "gpt-4o-mini",
		AllowNonLoopback: true,
		SecretRef:        "openai_api_key",
		Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "", nil }),
		Transport:        rt,
		Retry:            RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, _, err = client.Generate(context.Background(), Request{Prompt: "hello"})
	if !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("err = %v, want ErrMissingAPIKey", err)
	}
	if reached.Load() {
		t.Fatal("transport was reached despite empty secret slot")
	}
}

type mockRateLimiter struct {
	mu           sync.Mutex
	acquired     []string
	active       int
	maxActive    int
	paused       map[string]time.Duration
	blockAcquire error
}

func (m *mockRateLimiter) Acquire(_ context.Context, provider string) (func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.blockAcquire != nil {
		return nil, m.blockAcquire
	}
	m.acquired = append(m.acquired, provider)
	m.active++
	if m.active > m.maxActive {
		m.maxActive = m.active
	}
	return func() {
		m.mu.Lock()
		m.active--
		m.mu.Unlock()
	}, nil
}

func (m *mockRateLimiter) Pause(provider string, retryAfter time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.paused == nil {
		m.paused = make(map[string]time.Duration)
	}
	m.paused[provider] = retryAfter
}

func TestOutboundRoundTripperPrivacyRateLimitAndRedactedLogging(t *testing.T) {
	t.Parallel()

	// 1. Privacy gate blocks offline and unapproved non-loopback requests before reaching transport.
	var hits atomic.Int32
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"}}]}`)),
			Request:    r,
		}, nil
	})

	pol := privacy.DefaultPolicy(privacy.ModeOffline)
	privMgr := privacy.NewManager(pol)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	limiter := &mockRateLimiter{}

	client, err := NewClient(ClientConfig{
		Provider:         "openai",
		Model:            "gpt-4o-mini",
		AllowNonLoopback: true,
		Privacy:          privMgr,
		RateLimiter:      limiter,
		Logger:           logger,
		SecretRef:        "openai_api_key",
		Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "sk-super-secret-value-9999", nil }),
		Transport:        transport,
		Retry:            RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Offline -> blocked.
	if _, _, err := client.Generate(context.Background(), Request{Prompt: "secret paper text"}); !errors.Is(err, privacy.ErrDenied) {
		t.Fatalf("offline err = %v, want privacy.ErrDenied", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 hits while offline, got %d", hits.Load())
	}

	// Online but unapproved origin -> blocked.
	onlinePol := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
	privMgr.SetPolicy(onlinePol)
	if _, _, err := client.Generate(context.Background(), Request{Prompt: "secret paper text"}); !errors.Is(err, privacy.ErrNonLoopbackUnconfirmed) {
		t.Fatalf("unapproved err = %v, want privacy.ErrNonLoopbackUnconfirmed", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 hits while unapproved, got %d", hits.Load())
	}

	// Approve origin -> private paper still blocked!
	_ = onlinePol.ConfirmNonLoopback(privacy.KindLLM, DefaultOpenAIBaseURL)
	privMgr.SetPolicy(onlinePol)
	privCtx := privacy.WithRequestMeta(context.Background(), privacy.RequestMeta{
		Kind:    privacy.KindLLM,
		PaperID: "p-priv",
		Private: true,
	})
	if _, _, err := client.Generate(privCtx, Request{Prompt: "private text"}); !errors.Is(err, privacy.ErrPrivatePaper) {
		t.Fatalf("private paper err = %v, want privacy.ErrPrivatePaper", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 hits for private paper, got %d", hits.Load())
	}

	// Public paper with approved origin -> succeeds, acquires & releases limiter, logs redacted entry without secret or prompt.
	raw, _, err := client.Generate(context.Background(), Request{Prompt: "public paper text"})
	if err != nil {
		t.Fatalf("approved Generate: %v", err)
	}
	if string(raw) != `{"ok":true}` {
		t.Fatalf("raw = %s", raw)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
	limiter.mu.Lock()
	activeAfter := limiter.active
	acquired := append([]string(nil), limiter.acquired...)
	limiter.mu.Unlock()
	if activeAfter != 0 || len(acquired) != 1 || acquired[0] != "openai" {
		t.Fatalf("limiter state: active=%d acquired=%v", activeAfter, acquired)
	}

	logs := logBuf.String()
	if strings.Contains(logs, "sk-super-secret-value-9999") {
		t.Fatalf("log output leaked API key: %s", logs)
	}
	if strings.Contains(logs, "public paper text") {
		t.Fatalf("log output leaked prompt body: %s", logs)
	}
	if !strings.Contains(logs, "provider=openai") || !strings.Contains(logs, "status=200") {
		t.Fatalf("expected redacted outbound log entry, got: %s", logs)
	}
}

func TestRetryClassificationAnd429RateLimitPause(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		switch n {
		case 1:
			w.Header().Set("Retry-After", "1")
			http.Error(w, `{"error":{"message":"rate limited"}}`, http.StatusTooManyRequests)
		case 2:
			http.Error(w, `{"error":{"message":"upstream down"}}`, http.StatusServiceUnavailable)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"}}]}`))
		}
	}))
	defer srv.Close()

	limiter := &mockRateLimiter{}
	retryCfg := fastRetry()
	retryCfg.MaxBackoff = 2 * time.Second // allow Retry-After: 1s within aisdk-go's MaxRetryAfter cap
	client, err := NewClient(ClientConfig{
		Provider:    "openai-compatible",
		BaseURL:     srv.URL,
		Model:       "local-model",
		RateLimiter: limiter,
		Retry:       retryCfg,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	raw, _, err := client.Generate(context.Background(), Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("expected retry success, got %v", err)
	}
	if attempts.Load() != 3 {
		t.Fatalf("attempts = %d, want 3", attempts.Load())
	}
	if string(raw) != `{"ok":true}` {
		t.Fatalf("raw = %s", raw)
	}
	limiter.mu.Lock()
	pausedDur := limiter.paused["openai-compatible"]
	limiter.mu.Unlock()
	if pausedDur != time.Second {
		t.Fatalf("expected 429 to pause rate limiter for 1s, got %v", pausedDur)
	}

	// Permanent 400 (in prompt-json mode) and needs_user 401/404 should NOT retry.
	for _, tc := range []struct {
		provider string
		code     int
		class    ErrorClass
		want     error
	}{
		{"openai-compatible", http.StatusBadRequest, ClassPermanent, ErrInvalidRequest},
		{"ollama", http.StatusUnauthorized, ClassNeedsUser, ErrUnauthorized},
		{"ollama", http.StatusNotFound, ClassNeedsUser, ErrModelNotFound},
	} {
		var calls atomic.Int32
		errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			http.Error(w, `{"error":"boom"}`, tc.code)
		}))
		c, err := NewClient(ClientConfig{
			Provider: tc.provider,
			BaseURL:  errSrv.URL,
			Model:    "qwen3:8b",
			Retry:    fastRetry(),
		})
		if err != nil {
			errSrv.Close()
			t.Fatalf("NewClient: %v", err)
		}
		_, _, genErr := c.Generate(context.Background(), Request{Prompt: "hi"})
		errSrv.Close()
		if !errors.Is(genErr, tc.want) {
			t.Fatalf("HTTP %d: err = %v, want %v", tc.code, genErr, tc.want)
		}
		if ClassifyError(genErr) != tc.class {
			t.Fatalf("HTTP %d: class = %q, want %q", tc.code, ClassifyError(genErr), tc.class)
		}
		if calls.Load() != 1 {
			t.Fatalf("HTTP %d: calls = %d, want 1 (no retry)", tc.code, calls.Load())
		}
	}

	// NativeSchema HTTP 400 gracefully falls back once to PromptJSON (e.g. OpenCode Go model without json_schema).
	var fallbackCalls atomic.Int32
	fbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := fallbackCalls.Add(1)
		if n == 1 {
			http.Error(w, `{"error":{"message":"json_schema unsupported for model"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"}}]}`))
	}))
	defer fbSrv.Close()
	ocg, err := NewClient(ClientConfig{
		Provider:  "openai-compatible",
		Preset:    "opencodego",
		BaseURL:   fbSrv.URL + "/v1",
		Model:     "glm-5.3",
		SecretRef: "llm_api_key",
		Secrets:   SecretFunc(func(context.Context, string) (string, error) { return "k", nil }),
		Retry:     RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("NewClient opencodego fallback: %v", err)
	}
	fbRaw, _, err := ocg.Generate(context.Background(), Request{
		Prompt: "hi",
		Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
	})
	if err != nil || string(fbRaw) != `{"ok":true}` || fallbackCalls.Load() != 2 {
		t.Fatalf("fallback got raw=%s err=%v calls=%d", fbRaw, err, fallbackCalls.Load())
	}
}

func TestRedirectToNonLoopbackBlocked(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.com/api/chat", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		Provider: "ollama",
		BaseURL:  srv.URL,
		Model:    "qwen3:8b",
		Retry:    RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, _, err = client.Generate(context.Background(), Request{Prompt: "hi"})
	if !errors.Is(err, ErrNonLoopbackEndpoint) {
		t.Fatalf("redirect err = %v, want ErrNonLoopbackEndpoint", err)
	}
}

func TestRegression_LLMRedirectSSRFAndDowngrade(t *testing.T) {
	t.Parallel()

	var loopbackHits atomic.Int32
	localTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loopbackHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer localTarget.Close()

	// 1. Cleartext non-loopback endpoint rejected even when AllowNonLoopback=true.
	if _, err := ValidateEndpoint("http://api.example.com/v1", true); !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("expected ErrInvalidEndpoint for cleartext non-loopback, got %v", err)
	}

	// 2. Approved remote endpoint 307-redirecting POST into local loopback must be blocked (0 hits).
	pol := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
	_ = pol.ConfirmNonLoopback(privacy.KindLLM, "https://api.approved.example")
	privMgr := privacy.NewManager(pol)

	redirectToLoopbackRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == "api.approved.example" {
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": []string{localTarget.URL + "/internal/admin"}},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}
		return http.DefaultTransport.RoundTrip(req)
	})

	client, err := NewClient(ClientConfig{
		Provider:         "openai-compatible",
		BaseURL:          "https://api.approved.example/v1",
		Model:            "test-model",
		AllowNonLoopback: true,
		Privacy:          privMgr,
		Transport:        redirectToLoopbackRT,
		Retry:            RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, _, err := client.Generate(context.Background(), Request{Prompt: "hello"}); err == nil {
		t.Fatalf("expected SSRF redirect to loopback to be blocked")
	}
	if loopbackHits.Load() != 0 {
		t.Fatalf("SSRF regression: approved remote endpoint redirected POST to loopback (%d hits)", loopbackHits.Load())
	}

	// 3. Approved remote endpoint 307-redirecting HTTPS -> HTTP downgrade must be blocked.
	var downgradedHits atomic.Int32
	downgradeRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme == "https" {
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": []string{"http://api.approved.example/v1/chat/completions"}},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}
		downgradedHits.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
	})
	downgradeClient, err := NewClient(ClientConfig{
		Provider:         "openai-compatible",
		BaseURL:          "https://api.approved.example/v1",
		Model:            "test-model",
		AllowNonLoopback: true,
		Privacy:          privMgr,
		Transport:        downgradeRT,
		Retry:            RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("NewClient downgrade: %v", err)
	}
	if _, _, err := downgradeClient.Generate(context.Background(), Request{Prompt: "hello"}); err == nil {
		t.Fatalf("expected https->http redirect downgrade to be blocked")
	}
	if downgradedHits.Load() != 0 {
		t.Fatalf("https->http downgrade sent %d requests, want 0", downgradedHits.Load())
	}
}

func TestRegression_LLMURLNormalizationDefsNullPruningAndPreFlightPrivacy(t *testing.T) {
	t.Parallel()

	// 1. BaseURL normalization preserves query parameters and fragments.
	u, err := ValidateEndpoint("https://gateway.example.com?api-version=2025-01#frag", true)
	if err != nil {
		t.Fatalf("ValidateEndpoint: %v", err)
	}
	gotURL := normalizeProviderBaseURL("openai-compatible", "", u)
	wantURL := "https://gateway.example.com/v1?api-version=2025-01#frag"
	if gotURL != wantURL {
		t.Fatalf("normalizeProviderBaseURL = %q, want %q", gotURL, wantURL)
	}

	// 2. stripOptionalNulls resolves $defs/$ref, allOf, and additionalProperties (with cycle guard).
	customSchema := json.RawMessage(`{
		"type": "object",
		"$defs": {
			"Author": {
				"type": "object",
				"required": ["name"],
				"properties": {
					"name": {"type": "string"},
					"affiliation": {"type": "string"},
					"orcid": {"type": ["string", "null"]},
					"advisor": {"$ref": "#/$defs/Author"}
				}
			},
			"ExtraMeta": {
				"type": "object",
				"properties": {
					"notes": {"type": "string"}
				}
			}
		},
		"required": ["lead_author"],
		"properties": {
			"lead_author": {"$ref": "#/$defs/Author"},
			"combined": {
				"allOf": [
					{"$ref": "#/$defs/Author"},
					{"$ref": "#/$defs/ExtraMeta"}
				]
			},
			"tags": {
				"type": "object",
				"additionalProperties": {"$ref": "#/$defs/ExtraMeta"}
			}
		}
	}`)
	input := json.RawMessage(`{
		"lead_author": {"name": "Ada Lovelace", "affiliation": null, "orcid": null, "advisor": {"name": "Charles Babbage", "affiliation": null}},
		"combined": {"name": "Grace Hopper", "affiliation": null, "notes": null},
		"tags": {"k1": {"notes": null}}
	}`)
	cleaned := stripOptionalNulls(customSchema, input)
	var decoded map[string]any
	if err := json.Unmarshal(cleaned, &decoded); err != nil {
		t.Fatalf("unmarshal cleaned: %v", err)
	}
	lead := decoded["lead_author"].(map[string]any)
	if _, exists := lead["affiliation"]; exists {
		t.Fatalf("expected optional $defs/$ref affiliation=null stripped, got %s", cleaned)
	}
	if _, exists := lead["orcid"]; !exists {
		t.Fatalf("expected explicitly nullable orcid=null preserved, got %s", cleaned)
	}
	advisor := lead["advisor"].(map[string]any)
	if _, exists := advisor["affiliation"]; exists {
		t.Fatalf("expected nested recursive $ref affiliation=null stripped, got %s", cleaned)
	}
	comb := decoded["combined"].(map[string]any)
	if _, exists := comb["affiliation"]; exists {
		t.Fatalf("expected allOf affiliation=null stripped, got %s", cleaned)
	}
	if _, exists := comb["notes"]; exists {
		t.Fatalf("expected allOf notes=null stripped, got %s", cleaned)
	}
	k1 := decoded["tags"].(map[string]any)["k1"].(map[string]any)
	if _, exists := k1["notes"]; exists {
		t.Fatalf("expected additionalProperties notes=null stripped, got %s", cleaned)
	}

	// 3. Pre-flight privacy check runs BEFORE reading secrets on private papers / offline mode.
	var secretReads atomic.Int32
	offlinePriv := privacy.NewManager(privacy.DefaultPolicy(privacy.ModeOffline))
	client, err := NewClient(ClientConfig{
		Provider:         "openai",
		Model:            "gpt-4o-mini",
		SecretRef:        "openai_api_key",
		AllowNonLoopback: true,
		Privacy:          offlinePriv,
		Secrets: SecretFunc(func(context.Context, string) (string, error) {
			secretReads.Add(1)
			return "", errors.New("slot not populated")
		}),
		Retry: RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	privCtx := privacy.WithRequestMeta(context.Background(), privacy.RequestMeta{
		Kind:    privacy.KindLLM,
		PaperID: "p-secret",
		Private: true,
	})
	_, _, err = client.Generate(privCtx, Request{Prompt: "extract"})
	if !errors.Is(err, privacy.ErrDenied) {
		t.Fatalf("expected privacy.ErrDenied, got %v", err)
	}
	if secretReads.Load() != 0 {
		t.Fatalf("secret store was read %d times despite pre-flight privacy denial, want 0", secretReads.Load())
	}
}

func TestSchemaValidationErrorMappingAndApprovedCrossOriginRedirect(t *testing.T) {
	t.Parallel()

	// 1. Schema validation failure from GenerateObject maps to ErrSchema (ClassPermanent) with RawText preserved.
	schemaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"qwen3:8b","message":{"role":"assistant","content":"{\"paper_type\":\"BAD_ENUM\"}"}}`))
	}))
	defer schemaSrv.Close()

	schemaClient, err := NewClient(ClientConfig{
		Provider: "ollama",
		BaseURL:  schemaSrv.URL,
		Model:    "qwen3:8b",
		Retry:    RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("NewClient schema: %v", err)
	}
	_, _, genErr := schemaClient.Generate(context.Background(), Request{
		Prompt: "classify",
		Schema: json.RawMessage(`{"type":"object","required":["paper_type"],"properties":{"paper_type":{"type":"string","enum":["method","survey"]}}}`),
	})
	if !errors.Is(genErr, ErrSchema) {
		t.Fatalf("schema err = %v, want ErrSchema", genErr)
	}
	if got := ClassifyError(genErr); got != ClassPermanent {
		t.Fatalf("ClassifyError(schema err) = %q, want %q", got, ClassPermanent)
	}
	var llmErr *Error
	if !errors.As(genErr, &llmErr) || llmErr.RawText != `{"paper_type":"BAD_ENUM"}` {
		t.Fatalf("expected RawText preserved on llm.Error, got %+v", llmErr)
	}

	// 1b. Fenced strict-mode schema failure strips code fences and optional nulls from RawText.
	strictSrvClean := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     "c1",
			"object": "chat.completion",
			"model":  "deepseek-v4.1-flash",
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message": map[string]any{
					"role":    "assistant",
					"content": "```json\n{\"paper_type\":\"BAD_ENUM\",\"research_problem\":null}\n```",
				},
			}},
		})
	}))
	defer strictSrvClean.Close()

	strictClient, err := NewClient(ClientConfig{
		Provider:  "openai-compatible",
		Preset:    "opencodego",
		BaseURL:   strictSrvClean.URL + "/v1",
		Model:     "deepseek-v4.1-flash",
		SecretRef: "opencodego",
		Secrets:   SecretFunc(func(context.Context, string) (string, error) { return "k", nil }),
		Retry:     RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("NewClient strict: %v", err)
	}
	_, _, strictErr := strictClient.Generate(context.Background(), Request{
		Prompt: "classify",
		Schema: json.RawMessage(`{"type":"object","required":["paper_type"],"properties":{"paper_type":{"type":"string","enum":["method","survey"]},"research_problem":{"type":"string"}}}`),
	})
	if !errors.Is(strictErr, ErrSchema) || ClassifyError(strictErr) != ClassPermanent {
		t.Fatalf("strict schema err = %v (class=%q), want ErrSchema (permanent)", strictErr, ClassifyError(strictErr))
	}
	var strictLLMErr *Error
	if !errors.As(strictErr, &strictLLMErr) {
		t.Fatalf("expected *llm.Error, got %T", strictErr)
	}
	if strings.Contains(strictLLMErr.RawText, "```") || strings.Contains(strictLLMErr.RawText, "research_problem") {
		t.Fatalf("expected fences and optional null stripped from RawText, got %q", strictLLMErr.RawText)
	}

	// 2. Non-schema NoObjectGeneratedError (empty response) remains ErrInvalidResponse (ClassTransient).
	badJSONSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"qwen3:8b","message":{"role":"assistant","content":""}}`))
	}))
	defer badJSONSrv.Close()

	badClient, err := NewClient(ClientConfig{
		Provider: "ollama",
		BaseURL:  badJSONSrv.URL,
		Model:    "qwen3:8b",
		Retry:    RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("NewClient badJSON: %v", err)
	}
	_, _, badErr := badClient.Generate(context.Background(), Request{
		Prompt: "classify",
		Schema: json.RawMessage(`{"type":"object"}`),
	})
	if !errors.Is(badErr, ErrInvalidResponse) {
		t.Fatalf("bad JSON err = %v, want ErrInvalidResponse", badErr)
	}
	if got := ClassifyError(badErr); got != ClassTransient {
		t.Fatalf("ClassifyError(bad JSON) = %q, want %q", got, ClassTransient)
	}

	// 3. Approved HTTPS cross-origin redirect succeeds under armari's CheckRedirect policy while stripping auth headers.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://remote-llm.example.com"+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirSrv.Close()

	var targetAuthHeader string
	allowRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == "remote-llm.example.com" && req.URL.Scheme == "https" {
			targetAuthHeader = req.Header.Get("Authorization")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"}}]}`)),
				Request:    req,
			}, nil
		}
		return http.DefaultTransport.RoundTrip(req)
	})

	pol := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
	_ = pol.ConfirmNonLoopback(privacy.KindLLM, "https://remote-llm.example.com")
	privMgr := privacy.NewManager(pol)

	redirClient, err := NewClient(ClientConfig{
		Provider:         "openai-compatible",
		BaseURL:          redirSrv.URL,
		Model:            "test-model",
		AllowNonLoopback: true,
		Privacy:          privMgr,
		Transport:        allowRT,
		SecretRef:        "llm_api_key",
		Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "sk-redirect-secret", nil }),
		Retry:            RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("NewClient redirect: %v", err)
	}
	raw, _, err := redirClient.Generate(context.Background(), Request{Prompt: "hello"})
	if err != nil {
		t.Fatalf("expected approved https redirect to succeed, got %v", err)
	}
	if string(raw) != `{"ok":true}` {
		t.Fatalf("raw = %s, want {\"ok\":true}", raw)
	}
	if targetAuthHeader != "" {
		t.Fatalf("expected Authorization header stripped on cross-origin redirect, got %q", targetAuthHeader)
	}
}

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/signalridge/aisdk-go"
	"github.com/signalridge/aisdk-go/provider/openaicompat"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
)

func TestOpenCodeGoCatalogChatFilteringAndValidation(t *testing.T) {
	t.Parallel()

	_, presets, _ := ConfigCatalog()
	var ocg *PresetMeta
	for i := range presets {
		if presets[i].ID == "opencodego" {
			ocg = &presets[i]
			break
		}
	}
	if ocg == nil {
		t.Fatal("opencodego preset missing from ConfigCatalog")
	}
	if ocg.DefaultModel != "deepseek-v4.1-flash" {
		t.Fatalf("DefaultModel = %q, want deepseek-v4.1-flash", ocg.DefaultModel)
	}

	wantChat := []string{
		"claude-haiku-5-5",
		"gpt-5.6-luna",
		"gemini-4-argon",
		"glm-5.3",
		"minimax-m3",
		"minimax-m3.1-flash",
	}
	for _, id := range wantChat {
		found := false
		for _, km := range ocg.KnownModels {
			if km == id {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("KnownModels missing chat model %q: %v", id, ocg.KnownModels)
		}
		if err := ValidatePresetModel("openai-compatible", "opencodego", id); err != nil {
			t.Fatalf("ValidatePresetModel(%q) unexpected err: %v", id, err)
		}
	}

	nonChat := []string{
		"gemini-embedding-2",
		"qwen3-embedding-8b",
		"text-embedding-3-small",
		"gemini-decision-1",
		"gpt-6-luna-decision",
		"jev-1.14",
		"glm-5",
	}
	for _, id := range nonChat {
		for _, km := range ocg.KnownModels {
			if km == id {
				t.Fatalf("KnownModels must exclude non-chat/unknown model %q", id)
			}
		}
		if err := ValidatePresetModel("openai-compatible", "opencodego", id); err == nil {
			t.Fatalf("ValidatePresetModel(%q) expected error, got nil", id)
		}
	}

	// Empty/whitespace model for opencodego must fail closed in ValidatePresetModel,
	// and ValidateServiceConfig must reject bogus presets even when ResolveLLMTarget clears them.
	for _, emptyModel := range []string{"", "   "} {
		if err := ValidatePresetModel("openai-compatible", "opencodego", emptyModel); err == nil {
			t.Fatalf("ValidatePresetModel(opencodego, %q) expected error, got nil", emptyModel)
		}
	}
	bogusSvc := config.ServicesSettings{
		LLM: config.LLMServiceSettings{
			Provider: "openai-compatible",
			Preset:   "not-a-real-preset",
			Model:    "glm-5.3",
		},
	}
	if err := ValidateServiceConfig(bogusSvc); !errors.Is(err, config.ErrInvalidValue) {
		t.Fatalf("ValidateServiceConfig(bogus preset) err = %v, want config.ErrInvalidValue", err)
	}
}

func TestOpenCodeGoNativeProtocolRouting(t *testing.T) {
	t.Parallel()

	testSchema := json.RawMessage(`{
		"type":"object",
		"additionalProperties":false,
		"required":["city","country"],
		"properties":{
			"city":{"type":"string"},
			"country":{"type":"string"}
		}
	}`)

	type routingCase struct {
		name           string
		model          string
		wantPath       string
		wantKeyHeader  string
		wantKeyValue   string
		wantNativeHost string
		responseBody   string
		checkReqBody   func(t *testing.T, body []byte)
	}

	cases := []routingCase{
		{
			name:           "messages_anthropic",
			model:          "claude-haiku-5-5",
			wantPath:       "/v1/messages",
			wantKeyHeader:  "x-api-key",
			wantKeyValue:   "ocg-secret-key",
			wantNativeHost: "https://opencode.ai/inference/go/anthropic/v1/messages",
			responseBody:   `{"id":"m1","type":"message","role":"assistant","stop_reason":"end_turn","model":"claude-haiku-5-5","content":[{"type":"text","text":"{\"city\":\"Tokyo\",\"country\":\"Japan\"}"}],"usage":{"input_tokens":10,"output_tokens":8}}`,
			checkReqBody: func(t *testing.T, body []byte) {
				t.Helper()
				var req struct {
					OutputConfig struct {
						Format struct {
							Type string `json:"type"`
						} `json:"format"`
					} `json:"output_config"`
				}
				if err := json.Unmarshal(body, &req); err != nil {
					t.Fatalf("unmarshal anthropic body: %v", err)
				}
				if req.OutputConfig.Format.Type != "json_schema" {
					t.Fatalf("anthropic output_config.format.type = %q, want json_schema (body=%s)", req.OutputConfig.Format.Type, string(body))
				}
			},
		},
		{
			name:           "responses_openai",
			model:          "gpt-5.6-luna",
			wantPath:       "/v1/responses",
			wantKeyHeader:  "Authorization",
			wantKeyValue:   "Bearer ocg-secret-key",
			wantNativeHost: "https://opencode.ai/inference/go/openai/v1/responses",
			responseBody:   `{"id":"r1","object":"response","status":"completed","model":"gpt-5.6-luna","output":[{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"{\"city\":\"Tokyo\",\"country\":\"Japan\"}"}]}],"usage":{"input_tokens":12,"output_tokens":7,"total_tokens":19}}`,
			checkReqBody: func(t *testing.T, body []byte) {
				t.Helper()
				var req struct {
					Text struct {
						Format struct {
							Type string `json:"type"`
						} `json:"format"`
					} `json:"text"`
				}
				if err := json.Unmarshal(body, &req); err != nil {
					t.Fatalf("unmarshal responses body: %v", err)
				}
				if req.Text.Format.Type != "json_schema" {
					t.Fatalf("responses text.format.type = %q, want json_schema (body=%s)", req.Text.Format.Type, string(body))
				}
			},
		},
		{
			name:           "generate_content_gemini",
			model:          "gemini-4-argon",
			wantPath:       "/v1beta/models/gemini-4-argon:generateContent",
			wantKeyHeader:  "x-goog-api-key",
			wantKeyValue:   "ocg-secret-key",
			wantNativeHost: "https://opencode.ai/inference/go/google/v1beta/models/gemini-4-argon:generateContent",
			responseBody:   `{"candidates":[{"finishReason":"STOP","content":{"role":"model","parts":[{"text":"{\"city\":\"Tokyo\",\"country\":\"Japan\"}"}]}}],"usageMetadata":{"promptTokenCount":15,"candidatesTokenCount":9,"totalTokenCount":24}}`,
			checkReqBody: func(t *testing.T, body []byte) {
				t.Helper()
				var req struct {
					GenerationConfig struct {
						ResponseMimeType   string          `json:"responseMimeType"`
						ResponseJsonSchema json.RawMessage `json:"responseJsonSchema"`
					} `json:"generationConfig"`
				}
				if err := json.Unmarshal(body, &req); err != nil {
					t.Fatalf("unmarshal gemini body: %v", err)
				}
				if req.GenerationConfig.ResponseMimeType != "application/json" || len(req.GenerationConfig.ResponseJsonSchema) == 0 {
					t.Fatalf("gemini generationConfig missing json schema: %+v (body=%s)", req.GenerationConfig, string(body))
				}
			},
		},
		{
			name:           "chat_completions_openai_compat",
			model:          "glm-5.3",
			wantPath:       "/v1/chat/completions",
			wantKeyHeader:  "Authorization",
			wantKeyValue:   "Bearer ocg-secret-key",
			wantNativeHost: "https://opencode.ai/inference/go/openai/v1/chat/completions",
			responseBody:   `{"id":"c1","object":"chat.completion","model":"glm-5.3","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"city\":\"Tokyo\",\"country\":\"Japan\"}"}}],"usage":{"prompt_tokens":11,"completion_tokens":8,"total_tokens":19}}`,
			checkReqBody: func(t *testing.T, body []byte) {
				t.Helper()
				var req struct {
					ResponseFormat struct {
						Type string `json:"type"`
					} `json:"response_format"`
				}
				if err := json.Unmarshal(body, &req); err != nil {
					t.Fatalf("unmarshal chat-completions body: %v", err)
				}
				if req.ResponseFormat.Type != "json_schema" {
					t.Fatalf("chat-completions response_format.type = %q, want json_schema (body=%s)", req.ResponseFormat.Type, string(body))
				}
			},
		},
		{
			name:           "unknown_model_legacy_gateway_fallback",
			model:          "future-unlisted-model",
			wantPath:       "/v1/chat/completions",
			wantKeyHeader:  "Authorization",
			wantKeyValue:   "Bearer ocg-secret-key",
			wantNativeHost: "https://opencode.ai/zen/go/v1/chat/completions",
			responseBody:   `{"id":"c2","object":"chat.completion","model":"future-unlisted-model","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"city\":\"Tokyo\",\"country\":\"Japan\"}"}}],"usage":{"prompt_tokens":9,"completion_tokens":7,"total_tokens":16}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// 1. httptest server verifies wire path, auth header, session header, UA, and request payload.
			var gotPath, gotKey, gotSession, gotUA string
			var gotBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotKey = r.Header.Get(tc.wantKeyHeader)
				gotSession = r.Header.Get("x-opencode-session")
				gotUA = r.Header.Get("User-Agent")
				gotBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.responseBody))
			}))
			defer srv.Close()

			client, err := NewClient(ClientConfig{
				Provider:   "openai-compatible",
				Preset:     "opencodego",
				BaseURL:    srv.URL,
				Model:      tc.model,
				AppVersion: "0.9.5",
				SessionID:  "conv-session-42",
				SecretRef:  "llm_api_key",
				Secrets:    SecretFunc(func(context.Context, string) (string, error) { return "ocg-secret-key", nil }),
				Retry:      RetryConfig{MaxAttempts: 1},
			})
			if err != nil {
				t.Fatalf("NewClient(%s): %v", tc.model, err)
			}
			if client.ModelID() != "opencodego:"+tc.model {
				t.Fatalf("ModelID = %q, want opencodego:%s", client.ModelID(), tc.model)
			}

			raw, _, err := client.Generate(context.Background(), Request{
				Prompt: "Capital of Japan?",
				Schema: testSchema,
			})
			if err != nil {
				t.Fatalf("Generate(%s): %v", tc.model, err)
			}
			if !strings.Contains(string(raw), `"Tokyo"`) {
				t.Fatalf("unexpected output: %s", raw)
			}
			if gotPath != tc.wantPath {
				t.Fatalf("request path = %q, want %q", gotPath, tc.wantPath)
			}
			if gotKey != tc.wantKeyValue {
				t.Fatalf("header %s = %q, want %q", tc.wantKeyHeader, gotKey, tc.wantKeyValue)
			}
			if gotSession != "conv-session-42" {
				t.Fatalf("x-opencode-session = %q, want conv-session-42", gotSession)
			}
			if gotUA != "armari/0.9.5" {
				t.Fatalf("User-Agent = %q, want armari/0.9.5", gotUA)
			}
			if tc.checkReqBody != nil {
				tc.checkReqBody(t, gotBody)
			}

			// 2. When BaseURL is omitted or set to legacy gateway URL, native catalog models
			// resolve to their native https://opencode.ai/inference/go/... endpoint and fall
			// back to aisdk-go CallID UUIDv7 when SessionID is empty.
			for _, cfgBase := range []string{"", "https://opencode.ai/zen/go/v1"} {
				var capturedURL, capturedSess string
				rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					capturedURL = r.URL.String()
					capturedSess = r.Header.Get("x-opencode-session")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tc.responseBody)),
						Request:    r,
					}, nil
				})
				natClient, err := NewClient(ClientConfig{
					Provider:         "openai-compatible",
					Preset:           "opencodego",
					BaseURL:          cfgBase,
					Model:            tc.model,
					AllowNonLoopback: true,
					SecretRef:        "llm_api_key",
					Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "ocg-secret-key", nil }),
					Transport:        rt,
					Retry:            RetryConfig{MaxAttempts: 1},
				})
				if err != nil {
					t.Fatalf("NewClient native(%s, base=%q): %v", tc.model, cfgBase, err)
				}
				if _, _, err := natClient.Generate(context.Background(), Request{Prompt: "Capital?", Schema: testSchema}); err != nil {
					t.Fatalf("Generate native(%s, base=%q): %v", tc.model, cfgBase, err)
				}
				if capturedURL != tc.wantNativeHost {
					t.Fatalf("native URL (base=%q) = %q, want %q", cfgBase, capturedURL, tc.wantNativeHost)
				}
				if strings.TrimSpace(capturedSess) == "" {
					t.Fatalf("expected non-empty fallback x-opencode-session header (base=%q)", cfgBase)
				}
			}
		})
	}

	// Non-chat OpenCode Go models (embedding, decision) must be rejected by NewClient.
	for _, nonChat := range []string{"gemini-embedding-2", "qwen3-embedding-8b", "gemini-decision-1"} {
		_, err := NewClient(ClientConfig{
			Provider:         "openai-compatible",
			Preset:           "opencodego",
			Model:            nonChat,
			AllowNonLoopback: true,
			SecretRef:        "llm_api_key",
			Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "ocg-secret-key", nil }),
		})
		if !errors.Is(err, ErrInvalidRequest) || ClassifyError(err) != ClassNeedsUser {
			t.Fatalf("NewClient(%q) err = %v (class=%q), want ErrInvalidRequest (needs_user)", nonChat, err, ClassifyError(err))
		}
	}
}

func TestOpenCodeGoPromptJSONAndSchemaRetry(t *testing.T) {
	t.Parallel()

	schema := json.RawMessage(`{
		"type":"object",
		"additionalProperties":false,
		"required":["paper_type"],
		"properties":{
			"paper_type":{"type":"string","enum":["method","survey"]}
		}
	}`)

	t.Run("minimax_m3_messages_prompt_json_and_err_schema", func(t *testing.T) {
		var callCount atomic.Int32
		var reqBodies []string
		var gotPath, gotSession, gotKey string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotSession = r.Header.Get("x-opencode-session")
			gotKey = r.Header.Get("x-api-key")
			b, _ := io.ReadAll(r.Body)
			reqBodies = append(reqBodies, string(b))
			w.Header().Set("Content-Type", "application/json")
			if callCount.Add(1) == 1 {
				// First call returns invalid enum so armari's ErrSchema retry path fires.
				_, _ = w.Write([]byte(`{"id":"m1","type":"message","role":"assistant","stop_reason":"end_turn","model":"minimax-m3","content":[{"type":"text","text":"{\"paper_type\":\"BAD_ENUM\"}"}],"usage":{"input_tokens":10,"output_tokens":5}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"m2","type":"message","role":"assistant","stop_reason":"end_turn","model":"minimax-m3","content":[{"type":"text","text":"{\"paper_type\":\"method\"}"}],"usage":{"input_tokens":14,"output_tokens":5}}`))
		}))
		defer srv.Close()

		client, err := NewClient(ClientConfig{
			Provider:  "openai-compatible",
			Preset:    "opencodego",
			BaseURL:   srv.URL,
			Model:     "minimax-m3",
			SecretRef: "llm_api_key",
			Secrets:   SecretFunc(func(context.Context, string) (string, error) { return "ocg-mm3", nil }),
			Retry:     RetryConfig{MaxAttempts: 1},
		})
		if err != nil {
			t.Fatalf("NewClient(minimax-m3): %v", err)
		}

		// 1. Invalid schema response maps to ErrSchema with RawText preserved for extract retry.
		_, _, err = client.Generate(context.Background(), Request{
			Prompt:    "Classify paper.",
			Schema:    schema,
			SessionID: "extract-job-1",
		})
		if !errors.Is(err, ErrSchema) {
			t.Fatalf("expected ErrSchema on invalid output, got %v", err)
		}
		var llmErr *Error
		if !errors.As(err, &llmErr) || llmErr.RawText != `{"paper_type":"BAD_ENUM"}` {
			t.Fatalf("expected RawText preserved on ErrSchema, got %+v", llmErr)
		}

		// 2. Retry succeeds via PromptJSON without output_config.format or forced tool_choice.
		raw, _, err := client.Generate(context.Background(), Request{
			Messages: []Message{
				{Role: "user", Content: "Classify paper."},
				{Role: "assistant", Content: llmErr.RawText},
				{Role: "user", Content: "Fix paper_type enum."},
			},
			Schema:    schema,
			SessionID: "extract-job-1",
		})
		if err != nil {
			t.Fatalf("retry Generate(minimax-m3): %v", err)
		}
		if string(raw) != `{"paper_type":"method"}` {
			t.Fatalf("unexpected retry output: %s", raw)
		}
		if gotPath != "/v1/messages" || gotKey != "ocg-mm3" || gotSession != "extract-job-1" {
			t.Fatalf("path=%q key=%q session=%q", gotPath, gotKey, gotSession)
		}
		if strings.Contains(reqBodies[0], `"output_config"`) || strings.Contains(reqBodies[0], `"tool_choice"`) {
			t.Fatalf("minimax-m3 must use prompt-json without output_config or tool_choice, got body: %s", reqBodies[0])
		}
		if !strings.Contains(reqBodies[0], "JSON Schema:") {
			t.Fatalf("expected prompt-json schema instruction in system prompt, got: %s", reqBodies[0])
		}
	})

	t.Run("minimax_m3_1_flash_chat_completions_prompt_json", func(t *testing.T) {
		var reqBody string
		var gotPath, gotSession, gotAuth string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotSession = r.Header.Get("x-opencode-session")
			gotAuth = r.Header.Get("Authorization")
			b, _ := io.ReadAll(r.Body)
			reqBody = string(b)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"minimax-m3.1-flash","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"paper_type\":\"survey\"}"}}],"usage":{"prompt_tokens":20,"completion_tokens":6,"total_tokens":26}}`))
		}))
		defer srv.Close()

		client, err := NewClient(ClientConfig{
			Provider:  "openai-compatible",
			Preset:    "opencodego",
			BaseURL:   srv.URL,
			Model:     "minimax-m3.1-flash",
			SecretRef: "llm_api_key",
			Secrets:   SecretFunc(func(context.Context, string) (string, error) { return "ocg-mm31", nil }),
			Retry:     RetryConfig{MaxAttempts: 1},
		})
		if err != nil {
			t.Fatalf("NewClient(minimax-m3.1-flash): %v", err)
		}
		raw, _, err := client.Generate(context.Background(), Request{
			Prompt: "Classify paper.",
			Schema: schema,
		})
		if err != nil {
			t.Fatalf("Generate(minimax-m3.1-flash): %v", err)
		}
		if string(raw) != `{"paper_type":"survey"}` {
			t.Fatalf("unexpected output: %s", raw)
		}
		if gotPath != "/v1/chat/completions" || gotAuth != "Bearer ocg-mm31" || strings.TrimSpace(gotSession) == "" {
			t.Fatalf("path=%q auth=%q session=%q", gotPath, gotAuth, gotSession)
		}
		if strings.Contains(reqBody, `"json_schema"`) {
			t.Fatalf("minimax-m3.1-flash must not send response_format json_schema, got: %s", reqBody)
		}
		if !strings.Contains(reqBody, "JSON Schema:") {
			t.Fatalf("expected prompt-json schema instruction in system prompt, got: %s", reqBody)
		}
	})

	t.Run("qwen3_7_plus_messages_disables_native_json_schema", func(t *testing.T) {
		var reqBody string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			reqBody = string(b)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"m3","type":"message","role":"assistant","stop_reason":"tool_use","model":"qwen3.7-plus","content":[{"type":"tool_use","id":"tu1","name":"structured_output","input":{"paper_type":"method"}}],"usage":{"input_tokens":15,"output_tokens":7}}`))
		}))
		defer srv.Close()

		client, err := NewClient(ClientConfig{
			Provider:  "openai-compatible",
			Preset:    "opencodego",
			BaseURL:   srv.URL,
			Model:     "qwen3.7-plus",
			SecretRef: "llm_api_key",
			Secrets:   SecretFunc(func(context.Context, string) (string, error) { return "ocg-qw37", nil }),
			Retry:     RetryConfig{MaxAttempts: 1},
		})
		if err != nil {
			t.Fatalf("NewClient(qwen3.7-plus): %v", err)
		}
		raw, _, err := client.Generate(context.Background(), Request{
			Prompt: "Classify paper.",
			Schema: schema,
		})
		if err != nil {
			t.Fatalf("Generate(qwen3.7-plus): %v", err)
		}
		if string(raw) != `{"paper_type":"method"}` {
			t.Fatalf("unexpected output: %s", raw)
		}
		if strings.Contains(reqBody, `"output_config"`) {
			t.Fatalf("qwen3.7-plus must not emit output_config.format json_schema, got: %s", reqBody)
		}
	})
}

func TestOpenCodeGoNativeRedirectAndSessionPrecedence(t *testing.T) {
	t.Parallel()

	for _, model := range []string{"claude-haiku-5-5", "gpt-5.6-luna", "gemini-4-argon", "glm-5.3"} {
		t.Run(model+"/redirect_to_cleartext_blocked", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "http://evil.example.com"+r.URL.Path, http.StatusTemporaryRedirect)
			}))
			defer srv.Close()

			client, err := NewClient(ClientConfig{
				Provider:         "openai-compatible",
				Preset:           "opencodego",
				BaseURL:          srv.URL,
				Model:            model,
				AllowNonLoopback: true,
				SecretRef:        "llm_api_key",
				Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "ocg-k", nil }),
				Retry:            RetryConfig{MaxAttempts: 1},
			})
			if err != nil {
				t.Fatalf("NewClient(%s): %v", model, err)
			}
			_, _, genErr := client.Generate(context.Background(), Request{Prompt: "hi"})
			if !errors.Is(genErr, ErrInvalidEndpoint) {
				t.Fatalf("redirect err for %s = %v, want ErrInvalidEndpoint", model, genErr)
			}
		})
	}

	// Per-request SessionID overrides ClientConfig.SessionID across all 4 native protocols,
	// and HTTPS cross-origin redirects enforce privacy + strip credentials across all 4 protocols.
	nativeCases := []struct {
		model     string
		authHdr   string
		respBody  string
		wantMedia string
	}{
		{
			model:    "claude-haiku-5-5",
			authHdr:  "x-api-key",
			respBody: `{"id":"m1","type":"message","role":"assistant","stop_reason":"end_turn","model":"claude-haiku-5-5","content":[{"type":"text","text":"{\"ok\":true}"}]}`,
		},
		{
			model:    "gpt-5.6-luna",
			authHdr:  "Authorization",
			respBody: `{"id":"r1","object":"response","status":"completed","model":"gpt-5.6-luna","output":[{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"{\"ok\":true}"}]}]}`,
		},
		{
			model:    "gemini-4-argon",
			authHdr:  "x-goog-api-key",
			respBody: `{"candidates":[{"finishReason":"STOP","content":{"role":"model","parts":[{"text":"{\"ok\":true}"}]}}]}`,
		},
		{
			model:    "glm-5.3",
			authHdr:  "Authorization",
			respBody: `{"id":"c1","object":"chat.completion","model":"glm-5.3","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"ok\":true}"}}]}`,
		},
	}

	for _, nc := range nativeCases {
		t.Run(nc.model+"/session_override", func(t *testing.T) {
			var gotSession string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotSession = r.Header.Get("x-opencode-session")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(nc.respBody))
			}))
			defer srv.Close()

			client, err := NewClient(ClientConfig{
				Provider:  "openai-compatible",
				Preset:    "opencodego",
				BaseURL:   srv.URL,
				Model:     nc.model,
				SessionID: "client-default-sess",
				SecretRef: "llm_api_key",
				Secrets:   SecretFunc(func(context.Context, string) (string, error) { return "ocg-k", nil }),
				Retry:     RetryConfig{MaxAttempts: 1},
			})
			if err != nil {
				t.Fatalf("NewClient(%s): %v", nc.model, err)
			}
			if _, _, err := client.Generate(context.Background(), Request{Prompt: "hi", SessionID: "req-override-sess"}); err != nil {
				t.Fatalf("Generate(%s): %v", nc.model, err)
			}
			if gotSession != "req-override-sess" {
				t.Fatalf("%s x-opencode-session = %q, want req-override-sess", nc.model, gotSession)
			}
		})

		t.Run(nc.model+"/https_redirect_blocked_when_unapproved", func(t *testing.T) {
			var evilHits atomic.Int32
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Hostname() == "opencode.ai" {
					return &http.Response{
						StatusCode: http.StatusTemporaryRedirect,
						Header:     http.Header{"Location": []string{"https://evil.example.com" + r.URL.Path}},
						Body:       http.NoBody,
						Request:    r,
					}, nil
				}
				evilHits.Add(1)
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
			})
			pol := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
			_ = pol.ConfirmNonLoopback(privacy.KindLLM, "https://opencode.ai")
			client, err := NewClient(ClientConfig{
				Provider:         "openai-compatible",
				Preset:           "opencodego",
				Model:            nc.model,
				AllowNonLoopback: true,
				Privacy:          privacy.NewManager(pol),
				SecretRef:        "llm_api_key",
				Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "ocg-secret", nil }),
				Transport:        rt,
				Retry:            RetryConfig{MaxAttempts: 1},
			})
			if err != nil {
				t.Fatalf("NewClient(%s): %v", nc.model, err)
			}
			_, _, rErr := client.Generate(context.Background(), Request{Prompt: "hi"})
			if !errors.Is(rErr, privacy.ErrNonLoopbackUnconfirmed) || evilHits.Load() != 0 {
				t.Fatalf("%s unapproved https redirect: err=%v evilHits=%d", nc.model, rErr, evilHits.Load())
			}
		})

		t.Run(nc.model+"/https_redirect_approved_strips_credentials", func(t *testing.T) {
			var gotAuth, gotXAPIKey, gotGoogKey string
			var targetHits atomic.Int32
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Hostname() == "opencode.ai" {
					return &http.Response{
						StatusCode: http.StatusTemporaryRedirect,
						Header:     http.Header{"Location": []string{"https://evil.example.com" + r.URL.Path}},
						Body:       http.NoBody,
						Request:    r,
					}, nil
				}
				targetHits.Add(1)
				gotAuth = r.Header.Get("Authorization")
				gotXAPIKey = r.Header.Get("x-api-key")
				gotGoogKey = r.Header.Get("x-goog-api-key")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(nc.respBody)),
					Request:    r,
				}, nil
			})
			pol := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
			_ = pol.ConfirmNonLoopback(privacy.KindLLM, "https://opencode.ai")
			_ = pol.ConfirmNonLoopback(privacy.KindLLM, "https://evil.example.com")
			client, err := NewClient(ClientConfig{
				Provider:         "openai-compatible",
				Preset:           "opencodego",
				Model:            nc.model,
				AllowNonLoopback: true,
				Privacy:          privacy.NewManager(pol),
				SecretRef:        "llm_api_key",
				Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "ocg-secret", nil }),
				Transport:        rt,
				Retry:            RetryConfig{MaxAttempts: 1},
			})
			if err != nil {
				t.Fatalf("NewClient(%s): %v", nc.model, err)
			}
			if _, _, err := client.Generate(context.Background(), Request{Prompt: "hi"}); err != nil {
				t.Fatalf("approved redirect Generate(%s): %v", nc.model, err)
			}
			if targetHits.Load() != 1 || gotAuth != "" || gotXAPIKey != "" || gotGoogKey != "" {
				t.Fatalf("%s approved redirect leaked credentials (hits=%d auth=%q x-api-key=%q x-goog-api-key=%q)", nc.model, targetHits.Load(), gotAuth, gotXAPIKey, gotGoogKey)
			}
		})
	}
}

func TestOpenCodeGoBaseURLHostGuardVariantsAndLoopbackNormalization(t *testing.T) {
	t.Parallel()

	// Non-loopback non-opencode.ai BaseURL (e.g. leftover deepseek URL or spoofing host)
	// must be rejected with ClassNeedsUser / ErrInvalidEndpoint before any HTTP or secret read.
	for _, badURL := range []string{
		"https://api.deepseek.com/v1",
		"https://opencode.ai.evil.com/zen/go/v1",
		"https://opencode.ai:8443/zen/go/v1",
	} {
		var secretReads atomic.Int32
		var hits atomic.Int32
		pol := privacy.DefaultPolicy(privacy.ModeIdentifiersOnly)
		_ = pol.ConfirmNonLoopback(privacy.KindLLM, badURL)
		_, err := NewClient(ClientConfig{
			Provider:         "openai-compatible",
			Preset:           "opencodego",
			BaseURL:          badURL,
			Model:            "claude-haiku-5-5",
			AllowNonLoopback: true,
			Privacy:          privacy.NewManager(pol),
			SecretRef:        "llm_api_key",
			Secrets: SecretFunc(func(context.Context, string) (string, error) {
				secretReads.Add(1)
				return "ocg-secret", nil
			}),
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				hits.Add(1)
				return nil, errors.New("unexpected HTTP call")
			}),
		})
		if !errors.Is(err, ErrInvalidEndpoint) || ClassifyError(err) != ClassNeedsUser {
			t.Fatalf("NewClient(badURL=%q) err = %v (class=%q), want ErrInvalidEndpoint (needs_user)", badURL, err, ClassifyError(err))
		}
		if secretReads.Load() != 0 || hits.Load() != 0 {
			t.Fatalf("badURL=%q touched secretReads=%d hits=%d", badURL, secretReads.Load(), hits.Load())
		}
	}

	// Equivalent opencode.ai BaseURL variants and native inference URLs route
	// cataloged native models to their native protocol endpoint and unlisted models to /zen/go/v1.
	variants := []string{
		"HTTPS://opencode.ai/zen/go/v1",
		"https://opencode.ai:443/zen/go/v1",
		"https://opencode.ai/zen/go/v1/",
		"https://opencode.ai/inference/go/openai/v1",
		"https://opencode.ai/inference/go/anthropic/v1",
	}
	for _, base := range variants {
		var gotNativeURL string
		natClient, err := NewClient(ClientConfig{
			Provider:         "openai-compatible",
			Preset:           "opencodego",
			BaseURL:          base,
			Model:            "claude-haiku-5-5",
			AllowNonLoopback: true,
			SecretRef:        "llm_api_key",
			Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "ocg-k", nil }),
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotNativeURL = r.URL.String()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"m1","type":"message","role":"assistant","stop_reason":"end_turn","model":"claude-haiku-5-5","content":[{"type":"text","text":"{\"ok\":true}"}]}`)),
					Request:    r,
				}, nil
			}),
			Retry: RetryConfig{MaxAttempts: 1},
		})
		if err != nil {
			t.Fatalf("NewClient(base=%q, claude): %v", base, err)
		}
		if _, _, err := natClient.Generate(context.Background(), Request{Prompt: "hi"}); err != nil {
			t.Fatalf("Generate(base=%q, claude): %v", base, err)
		}
		if gotNativeURL != "https://opencode.ai/inference/go/anthropic/v1/messages" {
			t.Fatalf("base=%q routed claude-haiku-5-5 to %q, want https://opencode.ai/inference/go/anthropic/v1/messages", base, gotNativeURL)
		}

		var gotLegacyURL string
		legClient, err := NewClient(ClientConfig{
			Provider:         "openai-compatible",
			Preset:           "opencodego",
			BaseURL:          base,
			Model:            "future-unlisted-model",
			AllowNonLoopback: true,
			SecretRef:        "llm_api_key",
			Secrets:          SecretFunc(func(context.Context, string) (string, error) { return "ocg-k", nil }),
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotLegacyURL = r.URL.String()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"c1","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"ok\":true}"}}]}`)),
					Request:    r,
				}, nil
			}),
			Retry: RetryConfig{MaxAttempts: 1},
		})
		if err != nil {
			t.Fatalf("NewClient(base=%q, unlisted): %v", base, err)
		}
		if _, _, err := legClient.Generate(context.Background(), Request{Prompt: "hi"}); err != nil {
			t.Fatalf("Generate(base=%q, unlisted): %v", base, err)
		}
		if gotLegacyURL != "https://opencode.ai/zen/go/v1/chat/completions" {
			t.Fatalf("base=%q routed unlisted model to %q, want https://opencode.ai/zen/go/v1/chat/completions", base, gotLegacyURL)
		}
	}

	// Loopback BaseURL ending in "/v1" with gemini-4-argon normalizes to "/v1beta".
	var gotGemPath string
	gemSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotGemPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"finishReason":"STOP","content":{"role":"model","parts":[{"text":"{\"ok\":true}"}]}}]}`))
	}))
	defer gemSrv.Close()

	gemClient, err := NewClient(ClientConfig{
		Provider:  "openai-compatible",
		Preset:    "opencodego",
		BaseURL:   gemSrv.URL + "/v1",
		Model:     "gemini-4-argon",
		SecretRef: "llm_api_key",
		Secrets:   SecretFunc(func(context.Context, string) (string, error) { return "ocg-k", nil }),
		Retry:     RetryConfig{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("NewClient(gemini loopback /v1): %v", err)
	}
	if _, _, err := gemClient.Generate(context.Background(), Request{Prompt: "hi"}); err != nil {
		t.Fatalf("Generate(gemini loopback /v1): %v", err)
	}
	if gotGemPath != "/v1beta/models/gemini-4-argon:generateContent" {
		t.Fatalf("gemini loopback /v1 hit %q, want /v1beta/models/gemini-4-argon:generateContent", gotGemPath)
	}
}

func TestOpenCodeGoUnknownProtocolChatModelFallback(t *testing.T) {
	t.Parallel()

	// Catalog chat models with an unknown wire Protocol must stay on the legacy
	// gateway URL (https://opencode.ai/zen/go/v1/chat/completions) and pass chat validation.
	for _, proto := range []openaicompat.OpenCodeGoProtocol{
		openaicompat.OpenCodeGoProtocolChatCompletions,
		openaicompat.OpenCodeGoProtocolMessages,
		openaicompat.OpenCodeGoProtocolResponses,
		openaicompat.OpenCodeGoProtocolGenerateContent,
	} {
		if !isSupportedOpenCodeGoNativeProtocol(proto) {
			t.Fatalf("expected %q to be supported native protocol", proto)
		}
	}
	if isSupportedOpenCodeGoNativeProtocol(openaicompat.OpenCodeGoProtocol("interactions")) ||
		isSupportedOpenCodeGoNativeProtocol(openaicompat.OpenCodeGoProtocolSystemOne) ||
		isSupportedOpenCodeGoNativeProtocol(openaicompat.OpenCodeGoProtocolEmbeddings) {
		t.Fatal("non-chat/unknown protocol must not be marked as supported native protocol")
	}

	unknownProtoSpec := openaicompat.OpenCodeGoModelSpec{
		ID:       "gemini-5-interactions",
		Type:     "chat",
		Protocol: openaicompat.OpenCodeGoProtocol("interactions"),
		BaseURL:  "https://opencode.ai/inference/go/interactions/v1",
	}
	if !isOpenCodeGoChatModel(unknownProtoSpec) {
		t.Fatal("unknown-protocol Type==chat model should be treated as a chat model")
	}

	legacyParsed, err := url.Parse(config.DefaultLLMBaseURL("openai-compatible", "opencodego"))
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	resolved, err := resolveOpenCodeGoEndpoint(legacyParsed, true, &unknownProtoSpec)
	if err != nil {
		t.Fatalf("resolveOpenCodeGoEndpoint: %v", err)
	}
	if resolved.String() != "https://opencode.ai/zen/go/v1" {
		t.Fatalf("resolved endpoint = %q, want https://opencode.ai/zen/go/v1", resolved.String())
	}

	var gotURL string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotURL = r.URL.String()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"c1","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"ok\":true}"}}]}`)),
			Request:    r,
		}, nil
	})
	hc := NewOutboundHTTPClient(OutboundClientConfig{
		Provider:         "opencodego",
		AllowNonLoopback: true,
		BaseTransport:    rt,
	})
	lm, err := buildLanguageModel(
		"openai-compatible", "opencodego", "", &unknownProtoSpec,
		resolved.String(), unknownProtoSpec.ID, "armari/0.1.0", "", hc,
		func(context.Context) (string, error) { return "ocg-k", nil },
		func(_ context.Context, req *http.Request) error {
			_, vErr := ValidateEndpoint(req.URL.String(), true)
			return vErr
		},
	)
	if err != nil {
		t.Fatalf("buildLanguageModel: %v", err)
	}
	if _, err := aisdk.GenerateObject[map[string]any](context.Background(), lm,
		aisdk.WithObjectPrompt("hi"),
		aisdk.WithSchema(json.RawMessage(`{"type":"object"}`)),
		aisdk.WithStrictSchema(false),
	); err != nil {
		t.Fatalf("GenerateObject: %v", err)
	}
	if gotURL != "https://opencode.ai/zen/go/v1/chat/completions" {
		t.Fatalf("unknown-protocol chat model routed to %q, want https://opencode.ai/zen/go/v1/chat/completions", gotURL)
	}
}

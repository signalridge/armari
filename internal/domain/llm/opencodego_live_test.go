//go:build live

package llm

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// TestOpenCodeGoNativeLiveProtocols exercises armari's llm.NewClient across all four
// OpenCode Go native protocols and PromptJSON fallback models against the live API.
//
// Run explicitly with:
//
//	OPENCODE_API_KEY=... CGO_ENABLED=0 go test -tags live -v -run TestOpenCodeGoNativeLiveProtocols ./internal/domain/llm
func TestOpenCodeGoNativeLiveProtocols(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("OPENCODE_API_KEY"))
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("OPENCODE_GO_API_KEY"))
	}
	if apiKey == "" {
		t.Skip("OPENCODE_API_KEY not set; skipping live OpenCode Go native protocol test")
	}

	schema := json.RawMessage(`{
		"type":"object",
		"additionalProperties":false,
		"required":["city","country"],
		"properties":{
			"city":{"type":"string"},
			"country":{"type":"string"}
		}
	}`)

	models := []string{
		"claude-haiku-5-5",
		"gpt-5.6-luna",
		"gemini-4-argon",
		"deepseek-v4.1-flash",
		"minimax-m3",
		"minimax-m3.1-flash",
	}

	for _, model := range models {
		t.Run(model, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()

			client, err := NewClient(ClientConfig{
				Provider:         "openai-compatible",
				Preset:           "opencodego",
				Model:            model,
				AppVersion:       "0.1.0",
				SecretRef:        "opencodego-live",
				Secrets:          SecretFunc(func(context.Context, string) (string, error) { return apiKey, nil }),
				AllowNonLoopback: true,
			})
			if err != nil {
				t.Fatalf("NewClient(%s): %v", model, err)
			}

			raw, usage, err := client.Generate(ctx, Request{
				Prompt:     "Return the capital city of Japan.",
				SchemaName: "capital_info",
				Schema:     schema,
				MaxTokens:  2048,
			})
			if err != nil {
				t.Fatalf("Generate(%s): %v", model, err)
			}
			var out struct {
				City    string `json:"city"`
				Country string `json:"country"`
			}
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatalf("unmarshal(%s): %v (raw=%s)", model, err, string(raw))
			}
			if !strings.EqualFold(out.City, "Tokyo") || !strings.EqualFold(out.Country, "Japan") {
				t.Fatalf("unexpected output(%s): %+v", model, out)
			}
			t.Logf("model=%s endpoint=%s output=%+v usage=%+v", model, client.baseURL, out, usage)
		})
	}
}

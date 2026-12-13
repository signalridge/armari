package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/domain/aihttp"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
)

const (
	// DefaultTimeout is the per-attempt HTTP/generation timeout applied when
	// no custom timeout is configured.
	DefaultTimeout = 120 * time.Second

	// DefaultMaxAttempts is the default total number of attempts (1 initial + 2 retries)
	// for transient transport or server failures.
	DefaultMaxAttempts = 3

	// DefaultInitialBackoff is the initial wait before the first retry.
	DefaultInitialBackoff = 500 * time.Millisecond

	// DefaultMaxBackoff caps retry backoff duration.
	DefaultMaxBackoff = 10 * time.Second

	// DefaultAppVersion is the fallback armari version included in User-Agent
	// headers when no build version is injected.
	DefaultAppVersion = "0.1.0"

	// DefaultOllamaBaseURL is the default local Ollama server URL (spec.md §10.1, §13.3).
	DefaultOllamaBaseURL = config.DefaultOllamaBaseURL
	// DefaultOpenAIBaseURL is the default OpenAI API base URL.
	DefaultOpenAIBaseURL = config.DefaultOpenAIBaseURL
	// DefaultAnthropicBaseURL is the default Anthropic Messages API base URL.
	DefaultAnthropicBaseURL = config.DefaultAnthropicBaseURL
	// DefaultGeminiBaseURL is the default Google Gemini API base URL.
	DefaultGeminiBaseURL = config.DefaultGeminiBaseURL
	// DefaultAnthropicModel is the default configurable Anthropic model ID.
	DefaultAnthropicModel = "claude-sonnet-4-5"
)

// ErrorClass classifies LLM errors so job runners (e.g. jobs.error_class) can
// decide whether to retry, pause for user intervention, or fail permanently.
type ErrorClass string

const (
	// ClassTransient indicates a temporary failure worth retrying (429, 5xx, network timeout).
	ClassTransient ErrorClass = "transient"
	// ClassNeedsUser indicates missing credentials, unpermitted non-loopback endpoint, or bad config/model.
	ClassNeedsUser ErrorClass = "needs_user"
	// ClassPermanent indicates an invalid request or unrecoverable failure.
	ClassPermanent ErrorClass = "permanent"
)

var (
	// ErrNonLoopbackEndpoint is returned when a non-loopback URL is used without AllowNonLoopback.
	ErrNonLoopbackEndpoint = errors.New("llm: non-loopback endpoint requires explicit permission")
	// ErrInvalidEndpoint is returned when the configured endpoint URL is malformed.
	ErrInvalidEndpoint = errors.New("llm: invalid endpoint URL")
	// ErrMissingAPIKey is returned when a provider requires a secret key but none was provided.
	ErrMissingAPIKey = errors.New("llm: missing API key")
	// ErrUnauthorized is returned on HTTP 401/403 authentication failures.
	ErrUnauthorized = errors.New("llm: unauthorized")
	// ErrModelNotFound is returned on HTTP 404 when the endpoint or model does not exist.
	ErrModelNotFound = errors.New("llm: model or endpoint not found")
	// ErrRateLimited is returned on HTTP 429 rate limits.
	ErrRateLimited = errors.New("llm: rate limited")
	// ErrServerError is returned on HTTP 5xx server/overload failures.
	ErrServerError = errors.New("llm: server error")
	// ErrInvalidRequest is returned when Request validation fails or the server returns HTTP 400/413/422.
	ErrInvalidRequest = errors.New("llm: invalid request")
	// ErrInvalidResponse is returned when the provider returns malformed or non-JSON output.
	ErrInvalidResponse = errors.New("llm: invalid response")
	// ErrSchema is returned when the provider returns JSON that fails JSON Schema validation.
	ErrSchema = errors.New("llm: schema validation failed")
)

// LLM generates structured JSON conforming to a JSON Schema (spec.md §10.1).
type LLM interface {
	ModelID() string
	// Generate requests output conforming to req.Schema.
	Generate(ctx context.Context, req Request) (json.RawMessage, Usage, error)
}

// Message is one turn in a chat prompt.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Request describes a structured generation call.
type Request struct {
	System      string          `json:"system,omitempty"`
	Prompt      string          `json:"prompt,omitempty"`
	Messages    []Message       `json:"messages,omitempty"`
	SchemaName  string          `json:"schema_name,omitempty"`
	Schema      json.RawMessage `json:"schema,omitempty"`
	Temperature *float64        `json:"temperature,omitempty"`
	MaxTokens   int             `json:"max_tokens,omitempty"`
	SessionID   string          `json:"session_id,omitempty"`
}

// Usage records token counts reported by the provider.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens,omitempty"`
}

// SecretProvider retrieves API keys on demand (for example from armari's secret
// store) so keys are never stored in provider structs or configuration tables
// and never read from process environment variables directly (spec.md §13.3, §20.5).
type SecretProvider interface {
	GetSecret(ctx context.Context, ref string) (string, error)
}

// SecretFunc adapts a function to SecretProvider.
type SecretFunc func(ctx context.Context, ref string) (string, error)

// GetSecret invokes f(ctx, ref).
func (f SecretFunc) GetSecret(ctx context.Context, ref string) (string, error) {
	return f(ctx, ref)
}

// RateLimiter enforces per-provider concurrency limits and 429 cooldown pauses.
type RateLimiter = aihttp.RateLimiter

// RetryConfig controls transient retry behavior.
type RetryConfig struct {
	// MaxAttempts is total attempts including the first call (<= 0 uses DefaultMaxAttempts).
	// Set to 1 to disable retries.
	MaxAttempts    int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
}

// Error is a classified LLM error.
type Error struct {
	Class      ErrorClass
	Provider   string
	StatusCode int
	RetryAfter time.Duration
	Err        error
	Message    string
	RawText    string
}

// Error implements error.
func (e *Error) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("llm/%s (%s, HTTP %d): %s", e.Provider, e.Class, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("llm/%s (%s): %s", e.Provider, e.Class, e.Message)
}

// Unwrap returns the underlying sentinel or cause error.
func (e *Error) Unwrap() error {
	return e.Err
}

// ClassifyError returns the ErrorClass for err.
func ClassifyError(err error) ErrorClass {
	if err == nil {
		return ""
	}
	var llmErr *Error
	if errors.As(err, &llmErr) && llmErr.Class != "" {
		return llmErr.Class
	}
	switch {
	case errors.Is(err, privacy.ErrDenied),
		errors.Is(err, ErrNonLoopbackEndpoint),
		errors.Is(err, ErrInvalidEndpoint),
		errors.Is(err, ErrMissingAPIKey),
		errors.Is(err, ErrUnauthorized),
		errors.Is(err, ErrModelNotFound):
		return ClassNeedsUser
	case errors.Is(err, ErrRateLimited),
		errors.Is(err, ErrServerError),
		errors.Is(err, ErrInvalidResponse):
		return ClassTransient
	case errors.Is(err, ErrInvalidRequest),
		errors.Is(err, ErrSchema),
		errors.Is(err, context.Canceled):
		return ClassPermanent
	case errors.Is(err, context.DeadlineExceeded):
		return ClassTransient
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return ClassTransient
	}
	return ClassPermanent
}

// ValidateEndpoint parses rawURL, checks that its scheme is http or https, and
// enforces loopback-only restriction unless allowNonLoopback is true.
func ValidateEndpoint(rawURL string, allowNonLoopback bool) (*url.URL, error) {
	return aihttp.ValidateEndpointWithErrors(rawURL, allowNonLoopback, ErrInvalidEndpoint, ErrNonLoopbackEndpoint)
}

// UserAgent returns the armari User-Agent string ("armari/<version>").
func UserAgent(appVersion string) string {
	v := strings.TrimSpace(appVersion)
	if v == "" {
		v = DefaultAppVersion
	}
	return "armari/" + v
}

func validateRequest(provider string, req Request) (string, []Message, string, error) {
	var messages []Message
	sys := strings.TrimSpace(req.System)
	for _, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		content := strings.TrimSpace(m.Content)
		if content == "" {
			continue
		}
		if role == "system" {
			if sys == "" {
				sys = content
			} else {
				sys += "\n\n" + content
			}
			continue
		}
		if role == "" {
			role = "user"
		}
		messages = append(messages, Message{Role: role, Content: m.Content})
	}
	if strings.TrimSpace(req.Prompt) != "" {
		messages = append(messages, Message{Role: "user", Content: req.Prompt})
	}
	if len(messages) == 0 {
		return "", nil, "", &Error{
			Class:    ClassPermanent,
			Provider: provider,
			Err:      ErrInvalidRequest,
			Message:  "prompt or messages must be non-empty",
		}
	}

	if len(req.Schema) > 0 {
		trimmed := bytes.TrimSpace(req.Schema)
		if !json.Valid(trimmed) || len(trimmed) == 0 || trimmed[0] != '{' {
			return "", nil, "", &Error{
				Class:    ClassPermanent,
				Provider: provider,
				Err:      ErrInvalidRequest,
				Message:  "schema must be a valid JSON object",
			}
		}
	}

	schemaName := strings.TrimSpace(req.SchemaName)
	if schemaName == "" {
		schemaName = "structured_output"
	}
	return sys, messages, schemaName, nil
}

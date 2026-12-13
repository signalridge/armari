package secret

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// EnvBackend is a read-only secret backend reading ARMARI_SECRET_<NAME>
// environment variables for the fixed built-in device slots (M-C-21).
// Arbitrary names must use explicit {env="..."} config references.
type EnvBackend struct {
	getenv func(string) string
}

// NewEnvBackend constructs an EnvBackend using getenv (or os.Getenv when nil).
func NewEnvBackend(getenv func(string) string) *EnvBackend {
	if getenv == nil {
		getenv = os.Getenv
	}
	return &EnvBackend{getenv: getenv}
}

// Name returns "env".
func (b *EnvBackend) Name() string {
	return "env"
}

// EnvVarName maps a built-in device slot to its exact ARMARI_SECRET_* variable name.
// Arbitrary/dynamic slot names return ErrInvalidSlot so distinct names cannot
// collide through lossy punctuation mapping; callers must use {env="..."} refs.
func EnvVarName(slot string) (string, error) {
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return "", err
	}
	switch norm {
	case SlotEmbeddingAPIKey:
		return "ARMARI_SECRET_EMBEDDING_API_KEY", nil
	case SlotLLMAPIKey:
		return "ARMARI_SECRET_LLM_API_KEY", nil
	case SlotOpenAIAPIKey:
		return "ARMARI_SECRET_OPENAI_API_KEY", nil
	case SlotAnthropicAPIKey:
		return "ARMARI_SECRET_ANTHROPIC_API_KEY", nil
	case SlotGeminiAPIKey:
		return "ARMARI_SECRET_GEMINI_API_KEY", nil
	case SlotRerankAPIKey:
		return "ARMARI_SECRET_RERANK_API_KEY", nil
	case SlotMCPHTTPToken:
		return "ARMARI_SECRET_MCP_HTTP_TOKEN", nil
	case SlotSemanticScholarAPIKey:
		return "ARMARI_SECRET_SEMANTICSCHOLAR_API_KEY", nil
	case SlotOpenAlexAPIKey:
		return "ARMARI_SECRET_OPENALEX_API_KEY", nil
	case SlotPubMedAPIKey:
		return "ARMARI_SECRET_PUBMED_API_KEY", nil
	case SlotAlphaXivAPIKey:
		return "ARMARI_SECRET_ALPHAXIV_API_KEY", nil
	case SlotMinerUAPIToken:
		return "ARMARI_SECRET_MINERU_API_TOKEN", nil
	case SlotPaddleOCRAPIToken:
		return "ARMARI_SECRET_PADDLEOCR_API_TOKEN", nil
	default:
		return "", fmt.Errorf("%w: slot %q has no automatic env mapping (use explicit {env=...} reference)", ErrInvalidSlot, slot)
	}
}

// Get reads the secret from the slot's ARMARI_SECRET_* environment variable.
func (b *EnvBackend) Get(ctx context.Context, slot string) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	if _, err := NormalizeSlot(slot); err != nil {
		return "", err
	}
	envName, err := EnvVarName(slot)
	if err != nil {
		return "", ErrNotFound
	}
	getenv := os.Getenv
	if b != nil && b.getenv != nil {
		getenv = b.getenv
	}
	val := stripSingleTrailingLineEnding(getenv(envName))
	if strings.TrimSpace(val) == "" {
		return "", ErrNotFound
	}
	if len(val) > MaxSecretSize {
		return "", fmt.Errorf("%w: env %s exceeds max size (%d bytes)", ErrInvalidValue, envName, MaxSecretSize)
	}
	return val, nil
}

// Set always returns ErrReadOnly for EnvBackend.
func (b *EnvBackend) Set(context.Context, string, string) error {
	return ErrReadOnly
}

// Delete always returns ErrReadOnly for EnvBackend.
func (b *EnvBackend) Delete(context.Context, string) error {
	return ErrReadOnly
}

// Status reports whether the slot's environment variable is set and valid.
func (b *EnvBackend) Status(ctx context.Context, slot string) (SlotStatus, error) {
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return SlotStatus{}, err
	}
	_, err = b.Get(ctx, norm)
	return statusFromErr(norm, b.Name(), err)
}

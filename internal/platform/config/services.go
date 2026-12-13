package config

import (
	"strings"

	"github.com/signalridge/armari/internal/platform/secret"
)

const (
	// DefaultOllamaBaseURL is the default local Ollama API base URL (spec.md §9.4, §10.1).
	DefaultOllamaBaseURL = "http://127.0.0.1:11434"
	// DefaultOpenAIBaseURL is the default OpenAI API base URL.
	DefaultOpenAIBaseURL = "https://api.openai.com/v1"
	// DefaultAnthropicBaseURL is the default Anthropic Messages API base URL.
	DefaultAnthropicBaseURL = "https://api.anthropic.com"
	// DefaultGeminiBaseURL is the default Google Gemini API base URL.
	DefaultGeminiBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	// DefaultCohereBaseURL is the default Cohere Rerank API base URL.
	DefaultCohereBaseURL = "https://api.cohere.com"
	// DefaultJinaBaseURL is the default Jina AI API base URL.
	DefaultJinaBaseURL = "https://api.jina.ai/v1"
	// DefaultVoyageBaseURL is the default Voyage AI API base URL.
	DefaultVoyageBaseURL = "https://api.voyageai.com/v1"
	// DefaultSiliconFlowBaseURL is the default SiliconFlow API base URL.
	DefaultSiliconFlowBaseURL = "https://api.siliconflow.cn/v1"
	// DefaultSiliconFlowGlobalBaseURL is the default global SiliconFlow API base URL.
	DefaultSiliconFlowGlobalBaseURL = "https://api.siliconflow.com/v1"
	// DefaultAnthropicModel is the default Anthropic Messages API model identifier.
	DefaultAnthropicModel = "claude-sonnet-4-5"
)

// OpenAICompatPresetInfo describes one built-in OpenAI-compatible provider preset (spec.md §10.1).
type OpenAICompatPresetInfo struct {
	ID             string
	DefaultBaseURL string
	LocalDefault   bool
	SessionHeader  string
}

var openAICompatPresets = map[string]OpenAICompatPresetInfo{
	"deepseek": {
		ID:             "deepseek",
		DefaultBaseURL: "https://api.deepseek.com/v1",
	},
	"dashscope": {
		ID:             "dashscope",
		DefaultBaseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1",
	},
	"dashscope-intl": {
		ID:             "dashscope-intl",
		DefaultBaseURL: "https://dashscope-intl.aliyuncs.com/compatible-mode/v1",
	},
	"moonshot": {
		ID:             "moonshot",
		DefaultBaseURL: "https://api.moonshot.cn/v1",
	},
	"moonshot-global": {
		ID:             "moonshot-global",
		DefaultBaseURL: "https://api.moonshot.ai/v1",
	},
	"zhipu": {
		ID:             "zhipu",
		DefaultBaseURL: "https://open.bigmodel.cn/api/paas/v4",
	},
	"siliconflow": {
		ID:             "siliconflow",
		DefaultBaseURL: DefaultSiliconFlowBaseURL,
	},
	"siliconflow-global": {
		ID:             "siliconflow-global",
		DefaultBaseURL: DefaultSiliconFlowGlobalBaseURL,
	},
	"openrouter": {
		ID:             "openrouter",
		DefaultBaseURL: "https://openrouter.ai/api/v1",
	},
	"opencodego": {
		ID:             "opencodego",
		DefaultBaseURL: "https://opencode.ai/zen/go/v1",
		SessionHeader:  "x-opencode-session",
	},
	"vllm": {
		ID:             "vllm",
		DefaultBaseURL: "http://localhost:8000/v1",
		LocalDefault:   true,
	},
	"lmstudio": {
		ID:             "lmstudio",
		DefaultBaseURL: "http://localhost:1234/v1",
		LocalDefault:   true,
	},
	"llamacpp": {
		ID:             "llamacpp",
		DefaultBaseURL: "http://localhost:8080/v1",
		LocalDefault:   true,
	},
}

var openAICompatPresetAliases = map[string]string{
	"qwen":        "dashscope",
	"kimi":        "moonshot",
	"opencode-go": "opencodego",
	"opencode_go": "opencodego",
	"lm-studio":   "lmstudio",
	"llama.cpp":   "llamacpp",
	"llama-cpp":   "llamacpp",
}

// CanonicalOpenAICompatPreset normalizes a preset identifier and returns its metadata.
// Empty or "custom" returns ("", OpenAICompatPresetInfo{}, true).
func CanonicalOpenAICompatPreset(raw string) (string, OpenAICompatPresetInfo, bool) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if norm == "" || norm == "custom" {
		return "", OpenAICompatPresetInfo{}, true
	}
	if alias, ok := openAICompatPresetAliases[norm]; ok {
		norm = alias
	}
	info, ok := openAICompatPresets[norm]
	if !ok {
		return "", OpenAICompatPresetInfo{}, false
	}
	return info.ID, info, true
}

// KnownOpenAICompatPresets returns all canonical OpenAI-compatible preset IDs in stable order.
func KnownOpenAICompatPresets() []string {
	return []string{
		"deepseek",
		"dashscope",
		"dashscope-intl",
		"moonshot",
		"moonshot-global",
		"zhipu",
		"siliconflow",
		"siliconflow-global",
		"openrouter",
		"opencodego",
		"vllm",
		"lmstudio",
		"llamacpp",
	}
}

// IsValidLLMProvider reports whether raw is a recognized services.llm.provider value.
func IsValidLLMProvider(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none", "ollama", "openai", "anthropic", "gemini", "openai-compatible":
		return true
	default:
		return false
	}
}

// IsValidLLMAPI reports whether raw is a recognized services.llm.api value.
func IsValidLLMAPI(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "chat", "responses":
		return true
	default:
		return false
	}
}

// IsValidEmbeddingProvider reports whether raw is a recognized services.embedding.provider value.
func IsValidEmbeddingProvider(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none", "builtin", "ollama", "openai", "gemini", "jina", "voyage", "openai-compatible":
		return true
	default:
		return false
	}
}

// IsValidRerankProvider reports whether raw is a recognized services.rerank.provider value.
func IsValidRerankProvider(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none", "builtin", "cohere", "jina", "voyage", "siliconflow", "siliconflow-global", "rerank-compatible":
		return true
	default:
		return false
	}
}

// DefaultLLMBaseURL returns the canonical default endpoint URL for a provider and optional preset.
func DefaultLLMBaseURL(provider, preset string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "ollama":
		return DefaultOllamaBaseURL
	case "openai":
		return DefaultOpenAIBaseURL
	case "anthropic":
		return DefaultAnthropicBaseURL
	case "gemini":
		return DefaultGeminiBaseURL
	case "openai-compatible":
		if _, info, ok := CanonicalOpenAICompatPreset(preset); ok {
			return info.DefaultBaseURL
		}
		return ""
	default:
		return ""
	}
}

// DefaultEmbeddingBaseURL returns the canonical default endpoint URL for an embedding provider.
func DefaultEmbeddingBaseURL(provider, preset string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "ollama":
		return DefaultOllamaBaseURL
	case "openai":
		return DefaultOpenAIBaseURL
	case "gemini":
		return DefaultGeminiBaseURL
	case "jina":
		return DefaultJinaBaseURL
	case "voyage":
		return DefaultVoyageBaseURL
	case "openai-compatible":
		if _, info, ok := CanonicalOpenAICompatPreset(preset); ok {
			return info.DefaultBaseURL
		}
		return ""
	default:
		return ""
	}
}

// DefaultRerankBaseURL returns the canonical default endpoint URL for a reranking provider.
func DefaultRerankBaseURL(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "cohere":
		return DefaultCohereBaseURL
	case "jina":
		return DefaultJinaBaseURL
	case "voyage":
		return DefaultVoyageBaseURL
	case "siliconflow":
		return DefaultSiliconFlowBaseURL
	case "siliconflow-global":
		return DefaultSiliconFlowGlobalBaseURL
	default:
		return ""
	}
}

// ResolvedLLMTarget holds normalized effective settings for services.llm (+ legacy services.anthropic).
type ResolvedLLMTarget struct {
	Enabled      bool
	Provider     string
	Preset       string
	API          string // "chat" or "responses" (for openai)
	URL          string
	Model        string
	APIKey       SecretRef
	DefaultSlot  string
	FallbackSlot string
}

// ResolveLLMTarget resolves the effective LLM configuration from ServicesSettings,
// ensuring switching from the default Ollama loopback URL to a cloud provider or preset
// never accidentally routes credentials to http://127.0.0.1:11434.
func ResolveLLMTarget(svc ServicesSettings) ResolvedLLMTarget {
	provider := strings.ToLower(strings.TrimSpace(svc.LLM.Provider))
	if provider == "" || provider == "none" || provider == "disabled" {
		return ResolvedLLMTarget{Provider: provider}
	}

	preset, presetInfo, _ := CanonicalOpenAICompatPreset(svc.LLM.Preset)
	api := strings.ToLower(strings.TrimSpace(svc.LLM.API))
	rawURL := strings.TrimSpace(svc.LLM.URL)
	modelName := strings.TrimSpace(svc.LLM.Model)
	apiKeyRef := svc.LLM.APIKey
	defaultSlot := secret.SlotLLMAPIKey
	fallbackSlot := ""

	switch provider {
	case "anthropic":
		rawURL = strings.TrimSpace(svc.Anthropic.URL)
		if rawURL == "" {
			if u := strings.TrimSpace(svc.LLM.URL); u != "" && u != DefaultOllamaBaseURL {
				rawURL = u
			} else {
				rawURL = DefaultAnthropicBaseURL
			}
		}
		if m := strings.TrimSpace(svc.Anthropic.Model); m != "" {
			modelName = m
		}
		if modelName == "" {
			modelName = DefaultAnthropicModel
		}
		if !svc.Anthropic.APIKey.IsZero() {
			apiKeyRef = svc.Anthropic.APIKey
		}
		defaultSlot = secret.SlotAnthropicAPIKey
	case "openai":
		if rawURL == "" || rawURL == DefaultOllamaBaseURL {
			rawURL = DefaultOpenAIBaseURL
		}
		if api == "" {
			api = "chat"
		}
		defaultSlot = secret.SlotOpenAIAPIKey
		fallbackSlot = secret.SlotLLMAPIKey
	case "gemini":
		if rawURL == "" || rawURL == DefaultOllamaBaseURL {
			rawURL = DefaultGeminiBaseURL
		}
		defaultSlot = secret.SlotGeminiAPIKey
		fallbackSlot = secret.SlotLLMAPIKey
	case "ollama":
		if rawURL == "" {
			rawURL = DefaultOllamaBaseURL
		}
	case "openai-compatible":
		if preset != "" && (rawURL == "" || rawURL == DefaultOllamaBaseURL) {
			rawURL = presetInfo.DefaultBaseURL
		}
	}

	return ResolvedLLMTarget{
		Enabled:      true,
		Provider:     provider,
		Preset:       preset,
		API:          api,
		URL:          rawURL,
		Model:        modelName,
		APIKey:       apiKeyRef,
		DefaultSlot:  defaultSlot,
		FallbackSlot: fallbackSlot,
	}
}

// ResolvedEmbeddingTarget holds normalized effective settings for services.embedding.
type ResolvedEmbeddingTarget struct {
	Enabled      bool
	Provider     string
	Preset       string
	Profile      string
	URL          string
	Model        string
	Dim          int
	APIKey       SecretRef
	DefaultSlot  string
	FallbackSlot string
}

// ResolveEmbeddingTarget resolves effective built-in or remote embedding settings from ServicesSettings.
func ResolveEmbeddingTarget(svc ServicesSettings) ResolvedEmbeddingTarget {
	provider := strings.ToLower(strings.TrimSpace(svc.Embedding.Provider))
	if provider == "" || provider == "none" || provider == "disabled" {
		return ResolvedEmbeddingTarget{Provider: provider}
	}
	if provider == "builtin" {
		profile := strings.ToLower(strings.TrimSpace(svc.Embedding.Profile))
		if profile == "" {
			profile = "fast"
		}
		return ResolvedEmbeddingTarget{
			Enabled:  true,
			Provider: "builtin",
			Profile:  profile,
			Model:    strings.TrimSpace(svc.Embedding.Model),
			Dim:      svc.Embedding.Dim,
		}
	}

	preset, presetInfo, _ := CanonicalOpenAICompatPreset(svc.Embedding.Preset)
	rawURL := strings.TrimSpace(svc.Embedding.URL)
	defaultSlot := secret.SlotEmbeddingAPIKey
	fallbackSlot := ""

	switch provider {
	case "ollama":
		if rawURL == "" {
			rawURL = DefaultOllamaBaseURL
		}
	case "openai":
		if rawURL == "" || rawURL == DefaultOllamaBaseURL {
			rawURL = DefaultOpenAIBaseURL
		}
		fallbackSlot = secret.SlotOpenAIAPIKey
	case "gemini":
		if rawURL == "" || rawURL == DefaultOllamaBaseURL {
			rawURL = DefaultGeminiBaseURL
		}
		fallbackSlot = secret.SlotGeminiAPIKey
	case "jina":
		if rawURL == "" || rawURL == DefaultOllamaBaseURL {
			rawURL = DefaultJinaBaseURL
		}
	case "voyage":
		if rawURL == "" || rawURL == DefaultOllamaBaseURL {
			rawURL = DefaultVoyageBaseURL
		}
	case "openai-compatible":
		if preset != "" && (rawURL == "" || rawURL == DefaultOllamaBaseURL) {
			rawURL = presetInfo.DefaultBaseURL
		}
	}

	return ResolvedEmbeddingTarget{
		Enabled:      true,
		Provider:     provider,
		Preset:       preset,
		URL:          rawURL,
		Model:        strings.TrimSpace(svc.Embedding.Model),
		Dim:          svc.Embedding.Dim,
		APIKey:       svc.Embedding.APIKey,
		DefaultSlot:  defaultSlot,
		FallbackSlot: fallbackSlot,
	}
}

// DefaultBuiltinRerankModel is the default local cross-encoder reranker model ID.
const DefaultBuiltinRerankModel = "BAAI/bge-reranker-base"

// ResolvedRerankTarget holds normalized effective settings for unified built-in or remote reranking.
type ResolvedRerankTarget struct {
	Enabled     bool
	Provider    string
	URL         string
	Model       string
	TopN        int
	APIKey      SecretRef
	DefaultSlot string
}

// ResolveRerankTarget resolves effective reranking settings from ServicesSettings,
// unifying services.rerank.* (builtin or remote provider) and services.embedding.rerank_*.
func ResolveRerankTarget(svc ServicesSettings) ResolvedRerankTarget {
	provider := strings.ToLower(strings.TrimSpace(svc.Rerank.Provider))
	if provider == "" || provider == "none" || provider == "disabled" {
		if !svc.Embedding.RerankEnabled {
			return ResolvedRerankTarget{Provider: provider}
		}
		modelName := strings.TrimSpace(svc.Embedding.RerankModel)
		if modelName == "" {
			modelName = DefaultBuiltinRerankModel
		}
		return ResolvedRerankTarget{
			Enabled:  true,
			Provider: "builtin",
			Model:    modelName,
			TopN:     svc.Embedding.EffectiveRerankTopK(),
		}
	}

	topN := svc.Rerank.TopN
	if topN <= 0 {
		topN = svc.Embedding.EffectiveRerankTopK()
	}
	if topN > 30 {
		topN = 30
	}

	if provider == "builtin" {
		modelName := strings.TrimSpace(svc.Rerank.Model)
		if modelName == "" {
			modelName = strings.TrimSpace(svc.Embedding.RerankModel)
		}
		if modelName == "" {
			modelName = DefaultBuiltinRerankModel
		}
		return ResolvedRerankTarget{
			Enabled:  true,
			Provider: "builtin",
			Model:    modelName,
			TopN:     topN,
		}
	}

	rawURL := strings.TrimSpace(svc.Rerank.URL)
	if rawURL == "" {
		rawURL = DefaultRerankBaseURL(provider)
	}
	return ResolvedRerankTarget{
		Enabled:     true,
		Provider:    provider,
		URL:         rawURL,
		Model:       strings.TrimSpace(svc.Rerank.Model),
		TopN:        topN,
		APIKey:      svc.Rerank.APIKey,
		DefaultSlot: secret.SlotRerankAPIKey,
	}
}

// EffectiveLLMModelID returns the canonical "<provider>[:<preset>]:<model>" identifier
// matching llm.LLM.ModelID().
func EffectiveLLMModelID(provider, preset, model string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	m := strings.TrimSpace(model)
	if p == "" || m == "" {
		return ""
	}
	if p == "openai-compatible" {
		if canon, _, ok := CanonicalOpenAICompatPreset(preset); ok && canon != "" {
			return canon + ":" + m
		}
	}
	return p + ":" + m
}

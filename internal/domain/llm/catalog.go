package llm

import (
	"fmt"
	"slices"
	"strings"

	"github.com/signalridge/aisdk-go/provider/openaicompat"
	"github.com/signalridge/armari/internal/platform/config"
)

// ProviderMeta describes one supported LLM provider from the authoritative
// backend configuration and aisdk-go adapter definitions.
type ProviderMeta struct {
	ID             string
	DefaultBaseURL string
	DefaultModel   string
	RequiresAPIKey bool
	SupportsAPI    bool
	DefaultAPI     string
}

// PresetMeta describes one OpenAI-compatible preset derived from aisdk-go
// openaicompat.PresetSpecs and armari's canonical preset catalog.
type PresetMeta struct {
	ID             string
	DefaultBaseURL string
	DefaultModel   string
	KnownModels    []string
	RequiresAPIKey bool
	Aliases        []string
}

// ConfigCatalog returns the single-source-of-truth LLM providers, presets, and
// canonical preset aliases used by validation, connection testing, and UI settings.
func ConfigCatalog() ([]ProviderMeta, []PresetMeta, map[string]string) {
	providers := []ProviderMeta{
		{ID: "none"},
		{
			ID:             "ollama",
			DefaultBaseURL: config.DefaultOllamaBaseURL,
		},
		{
			ID:             "openai",
			DefaultBaseURL: config.DefaultOpenAIBaseURL,
			RequiresAPIKey: true,
			SupportsAPI:    true,
			DefaultAPI:     "chat",
		},
		{
			ID:             "anthropic",
			DefaultBaseURL: config.DefaultAnthropicBaseURL,
			DefaultModel:   DefaultAnthropicModel,
			RequiresAPIKey: true,
		},
		{
			ID:             "gemini",
			DefaultBaseURL: config.DefaultGeminiBaseURL,
			RequiresAPIKey: true,
		},
		{
			ID:             "openai-compatible",
			RequiresAPIKey: true,
		},
	}

	knownIDs := config.KnownOpenAICompatPresets()
	aliasesByCanonical := map[string][]string{
		"dashscope":  {"qwen"},
		"moonshot":   {"kimi"},
		"opencodego": {"opencode-go", "opencode_go"},
		"lmstudio":   {"lm-studio"},
		"llamacpp":   {"llama.cpp", "llama-cpp"},
	}
	flatAliases := make(map[string]string)
	for canon, al := range aliasesByCanonical {
		for _, a := range al {
			flatAliases[a] = canon
		}
	}

	presets := make([]PresetMeta, 0, len(knownIDs))
	for _, id := range knownIDs {
		_, cfgInfo, _ := config.CanonicalOpenAICompatPreset(id)
		baseURL := cfgInfo.DefaultBaseURL
		if ps, ok := openaicompat.PresetSpecs[id]; ok && ps.BaseURL != "" {
			baseURL = ps.BaseURL
		}
		var knownModels []string
		var defaultModel string
		if id == "opencodego" {
			knownModels = openCodeGoChatModels()
			if slices.Contains(knownModels, openaicompat.OpenCodeGoModelDeepSeekV41Flash) {
				defaultModel = openaicompat.OpenCodeGoModelDeepSeekV41Flash
			} else if len(knownModels) > 0 {
				defaultModel = knownModels[0]
			}
		}
		presets = append(presets, PresetMeta{
			ID:             id,
			DefaultBaseURL: baseURL,
			DefaultModel:   defaultModel,
			KnownModels:    knownModels,
			RequiresAPIKey: !cfgInfo.LocalDefault,
			Aliases:        slices.Clone(aliasesByCanonical[id]),
		})
	}
	return providers, presets, flatAliases
}

func openCodeGoChatModels() []string {
	ids := openaicompat.OpenCodeGoModelIDs()
	chat := make([]string, 0, len(ids))
	for _, id := range ids {
		if specInfo, ok := openaicompat.LookupOpenCodeGoModel(id); ok && isOpenCodeGoChatModel(specInfo) {
			chat = append(chat, id)
		}
	}
	if len(chat) == 0 {
		return slices.Clone(openaicompat.OpenCodeGoModels)
	}
	return chat
}

func isOpenCodeGoChatModel(specInfo openaicompat.OpenCodeGoModelSpec) bool {
	return specInfo.Type == "chat"
}

func isSupportedOpenCodeGoNativeProtocol(proto openaicompat.OpenCodeGoProtocol) bool {
	switch proto {
	case openaicompat.OpenCodeGoProtocolChatCompletions,
		openaicompat.OpenCodeGoProtocolMessages,
		openaicompat.OpenCodeGoProtocolResponses,
		openaicompat.OpenCodeGoProtocolGenerateContent:
		return true
	default:
		return false
	}
}

// ValidatePresetModel enforces known model ID rules for presets backed by a
// published static catalog in aisdk-go (such as opencodego).
func ValidatePresetModel(provider, preset, modelName string) error {
	prov := strings.ToLower(strings.TrimSpace(provider))
	canon, _, ok := config.CanonicalOpenAICompatPreset(preset)
	if !ok {
		return fmt.Errorf("unsupported openai-compatible preset %q", preset)
	}
	m := strings.TrimSpace(modelName)
	if prov == "openai-compatible" && canon == "opencodego" {
		if m == "" {
			return fmt.Errorf("model is required for OpenCode Go preset")
		}
		if specInfo, exists := openaicompat.LookupOpenCodeGoModel(m); exists && !isOpenCodeGoChatModel(specInfo) {
			return fmt.Errorf("OpenCode Go model %q (type %q) is not a chat model", m, specInfo.Type)
		}
		supported := openCodeGoChatModels()
		if !slices.Contains(supported, m) {
			return fmt.Errorf("unknown OpenCode Go model %q (supported: %s)", m, strings.Join(supported, ", "))
		}
	}
	return nil
}

// ValidateServiceConfig validates ServicesSettings LLM configuration against
// aisdk-go preset catalogs and required model rules.
func ValidateServiceConfig(svc config.ServicesSettings) error {
	target := config.ResolveLLMTarget(svc)
	if !target.Enabled || target.Provider == "" || target.Provider == "none" || target.Provider == "disabled" {
		return nil
	}
	if strings.TrimSpace(target.Model) == "" {
		return fmt.Errorf("%w: services.llm.model is required when services.llm.provider = %q", config.ErrInvalidValue, target.Provider)
	}
	presetArg := target.Preset
	if target.Provider == "openai-compatible" {
		presetArg = svc.LLM.Preset
	}
	if err := ValidatePresetModel(target.Provider, presetArg, target.Model); err != nil {
		return fmt.Errorf("%w: %s", config.ErrInvalidValue, err.Error())
	}
	return nil
}

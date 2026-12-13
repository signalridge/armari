package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/llm"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/logging"
	"github.com/signalridge/armari/internal/platform/sched"
	"github.com/signalridge/armari/internal/platform/secret"
)

const maxModelsListResponseBytes = 512 * 1024

func hasSensitiveURLParts(u *url.URL) bool {
	if u == nil {
		return false
	}
	if u.User != nil {
		return true
	}
	for k := range u.Query() {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "key", "api_key", "apikey", "token", "access_token", "secret", "password", "auth":
			return true
		}
	}
	return false
}

func sanitizeLLMError(errStr, apiKey string) string {
	s := strings.TrimSpace(errStr)
	if s == "" {
		return ""
	}
	if k := strings.TrimSpace(apiKey); k != "" {
		s = strings.ReplaceAll(s, k, "[REDACTED]")
	}
	return logging.RedactString(s)
}

func checkModelInEndpointCatalog(provider, wantModel string, body []byte) (listed bool, found bool) {
	want := strings.TrimSpace(wantModel)
	if want == "" || len(body) == 0 {
		return false, false
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			Name  string `json:"name"`
			ID    string `json:"id"`
			Model string `json:"model"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return false, false
	}
	var candidates []string
	for _, d := range payload.Data {
		if id := strings.TrimSpace(d.ID); id != "" {
			candidates = append(candidates, id)
		}
	}
	for _, m := range payload.Models {
		if id := strings.TrimSpace(m.ID); id != "" {
			candidates = append(candidates, id)
		}
		if name := strings.TrimSpace(m.Name); name != "" {
			candidates = append(candidates, name)
		}
		if model := strings.TrimSpace(m.Model); model != "" {
			candidates = append(candidates, model)
		}
	}
	if len(candidates) == 0 {
		return false, false
	}

	wantNorm := strings.TrimPrefix(want, "models/")
	for _, cand := range candidates {
		candNorm := strings.TrimPrefix(cand, "models/")
		if cand == want || candNorm == wantNorm {
			return true, true
		}
		if provider == "ollama" && !strings.Contains(wantNorm, ":") && candNorm == wantNorm+":latest" {
			return true, true
		}
	}
	return true, false
}

// TestLLMConnection verifies connectivity and credentials for either the supplied
// draft LLM configuration or the currently saved config, enforcing §13.3 privacy
// gates and outbound endpoint approvals before any secret lookup or HTTP call.
func (c *Container) TestLLMConnection(ctx context.Context, req ops.LLMTestRequest) (ops.LLMTestResult, error) {
	if c == nil {
		return ops.LLMTestResult{}, errs.New(errs.CodeUnavailable, "container is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var svc config.ServicesSettings
	if c.Config != nil {
		svc = c.Config.Snapshot().Config.Services
	}

	var target config.ResolvedLLMTarget
	if strings.TrimSpace(req.Provider) != "" {
		prov := strings.ToLower(strings.TrimSpace(req.Provider))
		if !config.IsValidLLMProvider(prov) {
			return ops.LLMTestResult{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported LLM provider %q", req.Provider))
		}
		if prov == "none" {
			return ops.LLMTestResult{OK: false, Provider: "none", Error: "LLM provider is disabled"}, nil
		}
		preset, _, presetOK := config.CanonicalOpenAICompatPreset(req.Preset)
		if !presetOK {
			return ops.LLMTestResult{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported openai-compatible preset %q", req.Preset))
		}
		apiMode := strings.ToLower(strings.TrimSpace(req.API))
		if !config.IsValidLLMAPI(apiMode) {
			return ops.LLMTestResult{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported LLM API mode %q", req.API))
		}

		rawURL := strings.TrimSpace(req.BaseURL)
		if rawURL == "" {
			rawURL = config.DefaultLLMBaseURL(prov, preset)
		}
		modelName := strings.TrimSpace(req.Model)
		if prov == "anthropic" && modelName == "" {
			modelName = llm.DefaultAnthropicModel
		}
		var apiKeyRef config.SecretRef
		defaultSlot := secret.SlotLLMAPIKey
		fallbackSlot := ""
		switch prov {
		case "anthropic":
			defaultSlot = secret.SlotAnthropicAPIKey
			if strings.EqualFold(svc.LLM.Provider, "anthropic") {
				apiKeyRef = svc.Anthropic.APIKey
				if apiKeyRef.IsZero() {
					apiKeyRef = svc.LLM.APIKey
				}
			}
		case "openai":
			defaultSlot = secret.SlotOpenAIAPIKey
			fallbackSlot = secret.SlotLLMAPIKey
			if apiMode == "" {
				apiMode = "chat"
			}
			if strings.EqualFold(svc.LLM.Provider, "openai") {
				apiKeyRef = svc.LLM.APIKey
			}
		case "gemini":
			defaultSlot = secret.SlotGeminiAPIKey
			fallbackSlot = secret.SlotLLMAPIKey
			if strings.EqualFold(svc.LLM.Provider, "gemini") {
				apiKeyRef = svc.LLM.APIKey
			}
		case "openai-compatible":
			if strings.EqualFold(svc.LLM.Provider, "openai-compatible") {
				apiKeyRef = svc.LLM.APIKey
			}
		}
		target = config.ResolvedLLMTarget{
			Enabled:      true,
			Provider:     prov,
			Preset:       preset,
			API:          apiMode,
			URL:          rawURL,
			Model:        modelName,
			APIKey:       apiKeyRef,
			DefaultSlot:  defaultSlot,
			FallbackSlot: fallbackSlot,
		}
	} else {
		target = config.ResolveLLMTarget(svc)
		if strings.TrimSpace(req.BaseURL) != "" {
			target.URL = strings.TrimSpace(req.BaseURL)
		}
		if strings.TrimSpace(req.Model) != "" {
			target.Model = strings.TrimSpace(req.Model)
		}
		if strings.TrimSpace(req.Preset) != "" {
			preset, _, ok := config.CanonicalOpenAICompatPreset(req.Preset)
			if !ok {
				return ops.LLMTestResult{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported openai-compatible preset %q", req.Preset))
			}
			target.Preset = preset
		}
		if strings.TrimSpace(req.API) != "" {
			apiMode := strings.ToLower(strings.TrimSpace(req.API))
			if !config.IsValidLLMAPI(apiMode) {
				return ops.LLMTestResult{}, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unsupported LLM API mode %q", req.API))
			}
			target.API = apiMode
		}
	}

	// Enforce preset and API compatibility uniformly across both draft and saved branches.
	if target.Preset != "" && target.Provider != "openai-compatible" {
		return ops.LLMTestResult{}, errs.New(errs.CodeInvalidArgument, "preset is only valid for openai-compatible provider")
	}
	if strings.EqualFold(target.API, "responses") && target.Provider != "openai" {
		return ops.LLMTestResult{}, errs.New(errs.CodeInvalidArgument, "responses API mode is only valid for openai provider")
	}

	res := ops.LLMTestResult{
		Provider: target.Provider,
		Preset:   target.Preset,
		Model:    target.Model,
	}
	if !target.Enabled || target.Provider == "" || target.Provider == "none" {
		res.Error = "LLM provider is not configured"
		return res, nil
	}
	if strings.TrimSpace(target.URL) == "" {
		res.Error = "endpoint URL is required"
		return res, nil
	}

	u, err := llm.ValidateEndpoint(target.URL, true)
	if err != nil {
		res.Error = sanitizeLLMError(err.Error(), "")
		return res, nil
	}
	if hasSensitiveURLParts(u) {
		res.Error = "URL must not contain embedded credentials or secret query parameters"
		return res, nil
	}
	res.BaseURL = strings.TrimSpace(target.URL)
	res.Loopback = privacy.IsLoopbackHost(u.Hostname())
	res.NormalizedOrigin = strings.ToLower(u.Scheme + "://" + u.Host)
	res.Approved = res.Loopback || c.isOutboundApproved(ctx, device.PurposeLLM, target.URL)

	if strings.TrimSpace(target.Model) == "" {
		res.Error = "model is required"
		return res, nil
	}
	if err := llm.ValidatePresetModel(target.Provider, target.Preset, target.Model); err != nil {
		res.Error = err.Error()
		return res, nil
	}

	if !res.Loopback && !strings.EqualFold(u.Scheme, "https") {
		res.Error = "non-loopback endpoint requires https"
		return res, nil
	}

	probeURL := buildHealthProbeURL(target.URL, target.Provider, "llm")
	probeParsed, err := url.Parse(probeURL)
	if err != nil {
		res.Error = sanitizeLLMError(err.Error(), "")
		return res, nil
	}

	pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	pctx = privacy.WithRequestMeta(pctx, privacy.RequestMeta{
		Kind:   privacy.KindLLM,
		Source: "llm.test:" + target.Provider,
	})
	pctx = sched.WithPriority(pctx, sched.PriorityInteractive)

	// Enforce §13.3 privacy and outbound host policy BEFORE accessing the Secrets store.
	if c.Privacy != nil {
		if err := c.Privacy.CheckContext(pctx, privacy.RequestMeta{
			Kind:   privacy.KindLLM,
			Source: "llm.test:" + target.Provider,
		}, probeParsed); err != nil {
			res.Error = sanitizeLLMError(err.Error(), "")
			return res, nil
		}
	}

	var apiKey string
	if target.Provider != "ollama" {
		if val, sErr := c.resolveServiceSecretWithFallback(pctx, target.APIKey, target.DefaultSlot, target.FallbackSlot); sErr == nil && strings.TrimSpace(val) != "" {
			apiKey = strings.TrimSpace(val)
			res.HasSecret = true
		}
	}

	requireKey := false
	switch target.Provider {
	case "openai", "anthropic", "gemini":
		requireKey = true
	case "openai-compatible":
		_, presetInfo, _ := config.CanonicalOpenAICompatPreset(target.Preset)
		requireKey = target.Preset != "" && !presetInfo.LocalDefault
	}
	if requireKey && !res.HasSecret {
		res.Error = llm.ErrMissingAPIKey.Error()
		return res, nil
	}

	httpReq, err := http.NewRequestWithContext(pctx, http.MethodGet, probeParsed.String(), nil)
	if err != nil {
		res.Error = sanitizeLLMError(err.Error(), apiKey)
		return res, nil
	}
	httpReq.Header.Set("User-Agent", llm.UserAgent(c.appVersion))
	if target.Provider == "openai-compatible" && target.Preset == "opencodego" {
		httpReq.Header.Set("x-opencode-session", "armari-connection-test")
	}
	if apiKey != "" {
		switch target.Provider {
		case "anthropic":
			httpReq.Header.Set("x-api-key", apiKey)
			httpReq.Header.Set("anthropic-version", "2023-06-01")
		case "gemini":
			httpReq.Header.Set("x-goog-api-key", apiKey)
		default:
			httpReq.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}

	privClient := privacy.WrapClient(&http.Client{
		Timeout:   8 * time.Second,
		Transport: c.httpTransport,
	}, c.Privacy)

	started := time.Now()
	resp, err := privClient.Do(httpReq)
	res.LatencyMs = time.Since(started).Milliseconds()
	if err != nil {
		res.Error = sanitizeLLMError(err.Error(), apiKey)
		return res, nil
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxModelsListResponseBytes))
	_ = resp.Body.Close()
	res.StatusCode = resp.StatusCode

	runMinimalPing := false
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		listed, found := checkModelInEndpointCatalog(target.Provider, target.Model, bodyBytes)
		if listed {
			if found {
				res.OK = true
				return res, nil
			}
			res.Error = fmt.Sprintf("model %q is not listed by endpoint", target.Model)
			return res, nil
		}
		// Endpoint returned 2xx on /models with an empty/non-catalog body; verify model via minimal completion.
		runMinimalPing = true
	} else if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		runMinimalPing = true
	}

	if runMinimalPing {
		var secretProvider llm.SecretProvider
		if target.Provider != "ollama" {
			secretProvider = c.llmSecretProvider(target.APIKey, target.DefaultSlot, target.FallbackSlot, requireKey)
		}
		client, cErr := llm.NewClient(llm.ClientConfig{
			Provider:         target.Provider,
			Preset:           target.Preset,
			API:              target.API,
			BaseURL:          target.URL,
			Model:            target.Model,
			AppVersion:       c.appVersion,
			SessionID:        "armari-connection-test",
			SecretRef:        target.DefaultSlot,
			Secrets:          secretProvider,
			AllowNonLoopback: res.Approved,
			Privacy:          c.Privacy,
			RateLimiter:      c.aiRateLimiter(),
			Logger:           c.logger(),
			Transport:        c.httpTransport,
			Timeout:          8 * time.Second,
			Retry:            llm.RetryConfig{MaxAttempts: 1},
		})
		if cErr != nil {
			res.Error = sanitizeLLMError(cErr.Error(), apiKey)
			return res, nil
		}
		genStart := time.Now()
		_, _, gErr := client.Generate(pctx, llm.Request{
			Prompt:     `Reply with JSON {"ok": true}.`,
			SchemaName: "connection_test",
			Schema:     json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`),
			MaxTokens:  16,
		})
		res.LatencyMs = time.Since(genStart).Milliseconds()
		if gErr == nil {
			res.OK = true
			res.StatusCode = http.StatusOK
			return res, nil
		}
		var llmErr *llm.Error
		if errors.As(gErr, &llmErr) && llmErr.StatusCode > 0 {
			res.StatusCode = llmErr.StatusCode
		}
		res.Error = sanitizeLLMError(gErr.Error(), apiKey)
		return res, nil
	}

	res.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
	return res, nil
}

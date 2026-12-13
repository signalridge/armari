import type { useMessages } from "../../../i18n/i18n";

type Messages = ReturnType<typeof useMessages>["m"];

export function formatServiceProviderMeta(
  m: Messages,
  svc: { provider?: string; preset?: string; api?: string; model?: string; baseUrl?: string; topN?: number },
): string {
  const providerLabels: Record<string, () => string> = {
    none: () => m.settingsProviderNone(),
    builtin: () => m.settingsProviderBuiltin(),
    ollama: () => m.settingsProviderOllama(),
    openai: () => m.settingsProviderOpenai(),
    anthropic: () => m.settingsProviderAnthropic(),
    gemini: () => m.settingsProviderGemini(),
    "openai-compatible": () => m.settingsProviderOpenaiCompatible(),
    jina: () => m.settingsProviderJina(),
    voyage: () => m.settingsProviderVoyage(),
    cohere: () => m.settingsProviderCohere(),
    "rerank-compatible": () => m.settingsProviderRerankCompatible(),
  };
  const presetLabels: Record<string, () => string> = {
    deepseek: () => m.settingsPresetDeepseek(),
    dashscope: () => m.settingsPresetDashscope(),
    "dashscope-intl": () => m.settingsPresetDashscopeIntl(),
    moonshot: () => m.settingsPresetMoonshot(),
    "moonshot-global": () => m.settingsPresetMoonshotGlobal(),
    zhipu: () => m.settingsPresetZhipu(),
    siliconflow: () => m.settingsPresetSiliconflow(),
    "siliconflow-global": () => m.settingsPresetSiliconflowGlobal(),
    openrouter: () => m.settingsPresetOpenrouter(),
    opencodego: () => m.settingsPresetOpencodego(),
    vllm: () => m.settingsPresetVllm(),
    lmstudio: () => m.settingsPresetLmstudio(),
    llamacpp: () => m.settingsPresetLlamacpp(),
  };
  const rawProv = (svc.provider || "").trim().toLowerCase();
  let provText = providerLabels[rawProv]?.() ?? (svc.provider || "—");
  const rawPreset = (svc.preset || "").trim().toLowerCase();
  if (rawPreset) {
    provText += ` · ${m.settingsPreset()}: ${presetLabels[rawPreset]?.() ?? svc.preset}`;
  } else if (rawProv === "openai-compatible") {
    provText += ` · ${m.settingsPreset()}: ${m.settingsPresetCustom()}`;
  }
  const rawAPI = (svc.api || "").trim().toLowerCase();
  if (rawAPI === "responses") {
    provText += ` · ${m.settingsApiMode()}: ${m.settingsApiModeResponses()}`;
  } else if (rawAPI === "chat") {
    provText += ` · ${m.settingsApiMode()}: ${m.settingsApiModeChat()}`;
  }
  const parts = [provText];
  if (svc.model) {
    parts.push(svc.model);
  }
  if (typeof svc.topN === "number" && svc.topN > 0) {
    parts.push(`${m.settingsTopN()}: ${svc.topN}`);
  }
  if (svc.baseUrl) {
    parts.push(svc.baseUrl);
  } else if (rawProv !== "" && rawProv !== "none" && rawProv !== "builtin") {
    parts.push(m.serviceLoopbackLabel());
  }
  return parts.join(" · ");
}

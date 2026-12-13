import type {
  LLMCatalogView,
  LLMPresetMetaView,
  LLMProviderMetaView,
  ModelInfoView,
  SlotStatus,
} from "../../../api/ops.gen";
import type { SelectOption } from "../../../ui/select";
import { useMessages } from "../../../i18n/i18n";

export type Messages = ReturnType<typeof useMessages>["m"];

interface BuiltinProfileSpec {
  profile: "fast" | "quality" | "max";
  id: string;
  dimension: number;
}

export const BUILTIN_PROFILES: BuiltinProfileSpec[] = [
  {
    profile: "fast",
    id: "minishlab/potion-multilingual-128M",
    dimension: 256,
  },
  {
    profile: "quality",
    id: "intfloat/multilingual-e5-small",
    dimension: 384,
  },
  {
    profile: "max",
    id: "BAAI/bge-m3",
    dimension: 1024,
  },
];

export const RERANKER_MODEL_ID = "BAAI/bge-reranker-base";

export function strCfg(items: Record<string, unknown>, key: string): string {
  const val = items[key];
  return typeof val === "string" ? val.trim() : "";
}

export function boolCfg(items: Record<string, unknown>, key: string): boolean {
  return items[key] === true;
}

export function findProviderMeta(catalog: LLMCatalogView | null, id: string): LLMProviderMetaView | undefined {
  const norm = id.trim().toLowerCase();
  return catalog?.providers?.find((p) => p.id.toLowerCase() === norm);
}

export function canonicalizePreset(catalog: LLMCatalogView | null, raw: string): string {
  const norm = raw.trim().toLowerCase();
  if (!norm || norm === "custom") return "";
  return catalog?.presetAliases?.[norm] ?? norm;
}

export function findPresetMeta(catalog: LLMCatalogView | null, rawPreset: string): LLMPresetMetaView | undefined {
  const canon = canonicalizePreset(catalog, rawPreset);
  if (!canon) return undefined;
  return catalog?.presets?.find((p) => p.id.toLowerCase() === canon);
}

export function isLoopbackEndpointUrl(rawUrl: string): boolean {
  const trimmed = rawUrl.trim();
  if (!trimmed) return false;
  try {
    const host = new URL(trimmed).hostname.replace(/^\[|\]$/g, "").toLowerCase();
    return host === "localhost" || host === "127.0.0.1" || host === "::1" || host.startsWith("127.");
  } catch {
    return false;
  }
}

export function defaultBaseUrlFor(catalog: LLMCatalogView | null, provider: string, preset: string): string {
  if (provider === "openai-compatible") {
    return findPresetMeta(catalog, preset)?.defaultBaseUrl ?? "";
  }
  return findProviderMeta(catalog, provider)?.defaultBaseUrl ?? "";
}

export function collectCatalogDefaultUrls(catalog: LLMCatalogView | null): Set<string> {
  const set = new Set<string>();
  for (const p of catalog?.providers ?? []) {
    if (p.defaultBaseUrl) set.add(p.defaultBaseUrl);
  }
  for (const pr of catalog?.presets ?? []) {
    if (pr.defaultBaseUrl) set.add(pr.defaultBaseUrl);
  }
  return set;
}

export function collectCatalogDefaultModels(catalog: LLMCatalogView | null): Set<string> {
  const set = new Set<string>();
  for (const p of catalog?.providers ?? []) {
    if (p.defaultModel) set.add(p.defaultModel);
  }
  for (const pr of catalog?.presets ?? []) {
    if (pr.defaultModel) set.add(pr.defaultModel);
  }
  return set;
}

export function resolveInitialLlmConfig(
  items: Record<string, unknown>,
  catalog: LLMCatalogView | null,
): {
  provider: string;
  preset: string;
  api: string;
  baseUrl: string;
  model: string;
} {
  let provider = strCfg(items, "services.llm.provider").toLowerCase();
  const anthropicUrl = strCfg(items, "services.anthropic.url");
  const anthropicModel = strCfg(items, "services.anthropic.model");
  let baseUrl = strCfg(items, "services.llm.url");
  let model = strCfg(items, "services.llm.model");

  if (!provider) {
    if (anthropicUrl || anthropicModel) {
      provider = "anthropic";
    } else {
      provider = "none";
    }
  }
  if (provider === "anthropic") {
    model = anthropicModel || model || findProviderMeta(catalog, "anthropic")?.defaultModel || "";
    baseUrl = anthropicUrl || baseUrl;
  }
  const preset =
    provider === "openai-compatible" ? canonicalizePreset(catalog, strCfg(items, "services.llm.preset")) : "";
  const api = provider === "openai" ? strCfg(items, "services.llm.api").toLowerCase() || "chat" : "";
  if (!baseUrl) {
    baseUrl = defaultBaseUrlFor(catalog, provider, preset);
  }
  return { provider, preset, api, baseUrl, model };
}


export function primarySecretSlotForLLM(provider: string): string {
  switch (provider) {
    case "openai":
      return "openai_api_key";
    case "anthropic":
      return "anthropic_api_key";
    case "gemini":
      return "gemini_api_key";
    case "openai-compatible":
    case "ollama":
      return "llm_api_key";
    default:
      return "";
  }
}

export function resolveLlmSecretStatus(
  secrets: SlotStatus[],
  provider: string,
): {
  slot: string;
  configuredSlots: string[];
  status: "configured" | "reauth_required" | "unconfigured";
  error?: string;
} {
  const primary = primarySecretSlotForLLM(provider);
  if (!primary) return { slot: "", configuredSlots: [], status: "unconfigured" };
  const findSlot = (name: string) => secrets.find((s) => s.slot === name);
  const candidateSlots =
    provider === "openai" || provider === "gemini" ? [primary, "llm_api_key"] : [primary];
  const configuredSlots = candidateSlots.filter((name) => findSlot(name)?.status === "configured");
  if (configuredSlots.length > 0) {
    return { slot: configuredSlots[0]!, configuredSlots, status: "configured" };
  }
  const primaryRec = findSlot(primary);
  if (primaryRec?.status === "reauth_required") {
    return { slot: primary, configuredSlots: [], status: "reauth_required", error: primaryRec.error };
  }
  return { slot: primary, configuredSlots: [], status: "unconfigured" };
}

export function activeBuiltinProfile(items: Record<string, unknown>): "fast" | "quality" | "max" | null {
  const provider = (strCfg(items, "services.embedding.provider") || "builtin").toLowerCase();
  if (provider !== "builtin" && provider !== "") {
    return null;
  }
  const explicitModel = strCfg(items, "services.embedding.model").toLowerCase();
  if (explicitModel) {
    if (explicitModel.includes("potion-multilingual-128m") || explicitModel === "fast") return "fast";
    if (explicitModel.includes("multilingual-e5-small") || explicitModel === "quality") return "quality";
    if (explicitModel.includes("bge-m3") || explicitModel === "max") return "max";
    return null;
  }
  const prof = (strCfg(items, "services.embedding.profile") || "fast").toLowerCase();
  if (prof === "quality" || prof === "max") return prof;
  return "fast";
}

export function profileTitleAndDesc(
  m: Messages,
  profile: BuiltinProfileSpec["profile"],
): { title: string; desc: string } {
  switch (profile) {
    case "fast":
      return { title: m.settingsEmbedProfileFast(), desc: m.settingsEmbedProfileFastDesc() };
    case "quality":
      return { title: m.settingsEmbedProfileQuality(), desc: m.settingsEmbedProfileQualityDesc() };
    case "max":
      return { title: m.settingsEmbedProfileMax(), desc: m.settingsEmbedProfileMaxDesc() };
  }
}

export function computeProgressPercent(model: ModelInfoView | undefined): number {
  const dl = model?.download;
  if (!dl) return 0;
  const total = dl.bytesTotal || model?.totalBytes || 0;
  const done = dl.bytesDone || 0;
  if (total > 0) {
    return Math.min(100, Math.max(0, Math.round((done * 100) / total)));
  }
  const ft = dl.filesTotal || 0;
  const fd = dl.filesDone || 0;
  return ft > 0 ? Math.min(100, Math.round((fd * 100) / ft)) : 0;
}

export function isDownloadActiveState(state: string | undefined): boolean {
  return state === "checking" || state === "downloading" || state === "verifying";
}


export function displayModelId(raw: string | undefined | null): string {
  return (raw ?? "")
    .trim()
    .replace(/^builtin[:/]/i, "")
    .replace(/#.*$/, "");
}


export function buildProviderOptions(m: Messages, catalog: LLMCatalogView | null): SelectOption<string>[] {
  const labels: Record<string, () => string> = {
    none: () => m.settingsProviderNone(),
    ollama: () => m.settingsProviderOllama(),
    openai: () => m.settingsProviderOpenai(),
    anthropic: () => m.settingsProviderAnthropic(),
    gemini: () => m.settingsProviderGemini(),
    "openai-compatible": () => m.settingsProviderOpenaiCompatible(),
  };
  const ids =
    catalog?.providers?.map((p) => p.id) ?? [
      "none",
      "ollama",
      "openai",
      "anthropic",
      "gemini",
      "openai-compatible",
    ];
  return ids.map((id) => ({ value: id, label: labels[id]?.() ?? id }));
}

function formatPresetOptionLabel(m: Messages, id: string): string {
  const map: Record<string, () => string> = {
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
  return map[id]?.() ?? id;
}

export function buildPresetOptions(m: Messages, catalog: LLMCatalogView | null): SelectOption<string>[] {
  const presetIds = catalog?.presets?.map((p) => p.id) ?? [];
  return [
    { value: "", label: m.settingsPresetCustom() },
    ...presetIds.map((id) => ({ value: id, label: formatPresetOptionLabel(m, id) })),
  ];
}

export function buildApiOptions(m: Messages): SelectOption<string>[] {
  return [
    { value: "chat", label: m.settingsApiModeChat() },
    { value: "responses", label: m.settingsApiModeResponses() },
  ];
}

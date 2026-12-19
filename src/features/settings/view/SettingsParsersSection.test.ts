import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient } from "../../../api/ops.gen";
import { appStore } from "../../../shell/app";
import { settingsStore } from "../state/settings";
import { parseDockerStore, resetParseDockerState } from "../state/parseDocker";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import { renderParsersSection, resetParsersSectionDrafts } from "./SettingsParsersSection";

interface CapturedControl {
  kind: "button" | "select" | "input" | "toggle";
  label: string;
  placeholder?: string;
  onClick?: () => void;
  onChange?: (val: string) => void;
  onInput?: (val: string) => void;
  onToggle?: () => void;
}

function renderTemplateToText(tpl: unknown): string {
  if (tpl == null || typeof tpl === "symbol") return "";
  if (typeof tpl === "string" || typeof tpl === "number" || typeof tpl === "boolean") {
    return String(tpl);
  }
  if (Array.isArray(tpl)) return tpl.map(renderTemplateToText).join("");
  if (typeof tpl === "object") {
    const maybe = tpl as Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };
    if (Array.isArray(maybe.strings)) {
      let out = "";
      for (let i = 0; i < maybe.strings.length; i++) {
        out += maybe.strings[i] ?? "";
        if (maybe.values && i < maybe.values.length) {
          out += renderTemplateToText(maybe.values[i]);
        }
      }
      return out;
    }
  }
  return "";
}

function collectControls(tpl: unknown, out: CapturedControl[] = []): CapturedControl[] {
  if (tpl == null || typeof tpl !== "object") return out;
  if (Array.isArray(tpl)) {
    for (const item of tpl) collectControls(item, out);
    return out;
  }
  const maybe = tpl as Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };
  if (!Array.isArray(maybe.strings) || !Array.isArray(maybe.values)) return out;

  const joined = maybe.strings.join(" ");
  if (joined.includes("<button") && joined.includes("@click=")) {
    const clickIdx = maybe.strings.findIndex((s) => s.includes("@click="));
    const ariaIdx = maybe.strings.findIndex((s) => s.includes("aria-label="));
    const roleSwitch = joined.includes('role="switch"');
    const handler = clickIdx >= 0 ? maybe.values[clickIdx] : undefined;
    const aria = ariaIdx >= 0 ? String(maybe.values[ariaIdx] ?? "") : "";
    if (typeof handler === "function") {
      if (roleSwitch) {
        out.push({ kind: "toggle", label: aria || joined, onToggle: handler as () => void });
      } else {
        const text = renderTemplateToText(tpl);
        out.push({ kind: "button", label: text.trim(), onClick: handler as () => void });
      }
    }
  } else if (joined.includes("<select") && joined.includes("@change=")) {
    const changeIdx = maybe.strings.findIndex((s) => s.includes("@change="));
    const ariaIdx = maybe.strings.findIndex((s) => s.includes("aria-label="));
    const handler = changeIdx >= 0 ? maybe.values[changeIdx] : undefined;
    const aria = ariaIdx >= 0 ? String(maybe.values[ariaIdx] ?? "") : "";
    if (typeof handler === "function") {
      out.push({
        kind: "select",
        label: aria,
        onChange: (val: string) =>
          (handler as (e: Event) => void)({ target: { value: val } } as unknown as Event),
      });
    }
  } else if (joined.includes("<input") && joined.includes("@input=")) {
    const inputIdx = maybe.strings.findIndex((s) => s.includes("@input="));
    const ariaIdx = maybe.strings.findIndex((s) => s.includes("aria-label="));
    const handler = inputIdx >= 0 ? maybe.values[inputIdx] : undefined;
    const aria = ariaIdx >= 0 ? String(maybe.values[ariaIdx] ?? "") : "";
    if (typeof handler === "function") {
      out.push({
        kind: "input",
        label: aria,
        onInput: (val: string) =>
          (handler as (e: InputEvent) => void)({ target: { value: val } } as unknown as InputEvent),
      });
    }
  }

  for (const v of maybe.values) {
    collectControls(v, out);
  }
  return out;
}

describe("SettingsParsersSection", () => {
  const initialApp = appStore.get();
  const initialSettings = settingsStore.get();

  afterEach(() => {
    resetParsersSectionDrafts();
    appStore.set(initialApp);
    settingsStore.set(initialSettings);
    resetOpClient();
    setActiveCatalogLocale("en");
  });

  test("renders profiles, triggers consent download, switches profile with reindex banner, and edits LLM with write-only secret", async () => {
    setActiveCatalogLocale("en");
    const calls: Array<{ op: string; input: unknown }> = [];
    let configItems: Record<string, unknown> = {
      "services.embedding.provider": "builtin",
      "services.embedding.profile": "fast",
      "services.embedding.rerank_enabled": false,
      "services.llm.provider": "none",
    };
    let secrets: Array<{ slot: string; service: string; backend: string; status: string }> = [];

    let qualityInstalled = false;
    let reindexNeeded = false;
    let activeModel = "builtin:minishlab/potion-multilingual-128M";
    let targetModel = "builtin:minishlab/potion-multilingual-128M";

    const testCatalog = {
      providers: [
        {
          id: "none",
          defaultBaseUrl: "",
          defaultModel: "",
          requiresApiKey: false,
          supportsApi: false,
        },
        {
          id: "anthropic",
          defaultBaseUrl: "https://api.anthropic.com",
          defaultModel: "claude-sonnet-4-5",
          requiresApiKey: true,
          supportsApi: false,
        },
        {
          id: "openai-compatible",
          defaultBaseUrl: "",
          defaultModel: "",
          requiresApiKey: true,
          supportsApi: true,
          defaultApi: "openai",
        },
      ],
      presets: [
        {
          id: "opencodego",
          defaultBaseUrl: "https://opencode.ai/zen/go/v1",
          defaultModel: "deepseek-v4.1-flash",
          knownModels: ["deepseek-v4.1-flash", "glm-5.3"],
          requiresApiKey: true,
        },
      ],
    };

    setOpClientForTests({
      setting: {
        get: async () => ({
          revision: "rev-1",
          generation: 1,
          fileExists: true,
          higherVersion: false,
          warnings: [],
          sectionErrors: {},
          items: { ...configItems },
        }),
        apply: async (input: { changes?: Record<string, unknown>; expectedRevision?: string }) => {
          calls.push({ op: "setting.apply", input });
          configItems = { ...configItems, ...(input.changes ?? {}) };
          if (input.changes?.["services.embedding.profile"] === "quality") {
            targetModel = "builtin:intfloat/multilingual-e5-small";
            reindexNeeded = true;
          }
          return {
            revision: `rev-${calls.length + 1}`,
            previousRevision: input.expectedRevision,
            generation: calls.length + 1,
            results: {},
            restartRequired: false,
          };
        },
      },
      privacy: {
        get: async () => ({
          defaultNetworkMode: "unrestricted",
          effectiveMode: "unrestricted",
          configRevision: "rev-1",
          policyRevision: 1,
          features: {
            scrapeIdentifier: true,
            scrapeTitle: true,
            downloadPdf: true,
            layoutParse: true,
            embedding: true,
            extract: true,
            updateCheck: true,
          },
        }),
      },
      approval: {
        list: async () => ({ items: [] }),
        grant: async (input: { purpose: string; targetUrl: string }) => {
          calls.push({ op: "approval.grant", input });
          return { policyRevision: 2 };
        },
      },
      service: {
        list: async () => ({
          items: [
            { name: "embedding", kind: "embedding", provider: "builtin", model: "minishlab/potion-multilingual-128M", enabled: true, loopback: true, hasSecret: false },
            { name: "llm", kind: "llm", provider: "anthropic", baseUrl: "https://api.anthropic.com", enabled: true, loopback: false, hasSecret: true },
          ],
        }),
        probe: async () => ({ items: [] }),
      },
      mcpClient: { list: async () => ({ items: [] }) },
      secret: {
        list: async () => ({ items: [...secrets] }),
        set: async (input: { slot: string; value: string }) => {
          calls.push({ op: "secret.set", input });
          secrets = [{ slot: input.slot, service: "llm", backend: "memory", status: "configured" }];
          return { slot: input.slot, status: "configured" };
        },
        delete: async (input: { slot: string }) => {
          calls.push({ op: "secret.delete", input });
          secrets = [];
          return { slot: input.slot, deleted: true };
        },
      },
      librarySetting: {
        get: async () => ({ items: { "indexing.semantic_enabled": true } }),
        set: async (input: { key: string; value: unknown }) => {
          calls.push({ op: "library-setting.set", input });
          return { key: input.key, value: input.value };
        },
      },
      model: {
        list: async () => ({
          models: [
            { id: "minishlab/potion-multilingual-128M", profile: "fast", kind: "embedding", dimension: 256, totalBytes: 530_977_962, installed: true, verified: true },
            { id: "intfloat/multilingual-e5-small", profile: "quality", kind: "embedding", dimension: 384, totalBytes: 487_352_520, installed: qualityInstalled, verified: qualityInstalled },
            { id: "BAAI/bge-m3", profile: "max", kind: "embedding", dimension: 1024, totalBytes: 2_292_372_580, installed: false, verified: false },
            { id: "BAAI/bge-reranker-base", kind: "reranker", totalBytes: 1_126_273_923, installed: false, verified: false },
          ],
          embeddingIndex: {
            activeModelId: activeModel,
            targetModelId: targetModel,
            configuredModelId: targetModel,
            configuredModelInstalled: targetModel.includes("potion") || qualityInstalled,
            reindexing: false,
            needsReindex: reindexNeeded,
            totalChunks: 10,
            indexedTargetChunks: reindexNeeded ? 0 : 10,
            progressPercent: reindexNeeded ? 0 : 100,
            pendingEmbedJobs: 0,
            skippedEmbedJobs: 0,
          },
          llmCatalog: testCatalog,
        }),
        download: async (input: { model: string; consent: boolean; force?: boolean }) => {
          calls.push({ op: "model.download", input });
          if (input.model === "intfloat/multilingual-e5-small" || input.model === "quality") {
            qualityInstalled = true;
          }
          return { model: input.model, state: "completed", totalBytes: 487_352_520, downloading: false, alreadyInstalled: false };
        },
        cancel: async (input: { model: string }) => ({ model: input.model, canceled: true }),
        validate: async (input: { model: string; full?: boolean }) => ({ model: input.model, installed: true, verified: true, verifiedFiles: 3, expectedFiles: 3 }),
        reindex: async () => {
          calls.push({ op: "model.reindex", input: {} });
          return { enqueued: true, targetModelId: "builtin:intfloat/multilingual-e5-small", pendingEmbedJobs: 10 };
        },
      },
      llm: {
        test: async (input: { provider?: string; preset?: string; api?: string; baseUrl?: string; model?: string }) => {
          calls.push({ op: "llm.test", input });
          return {
            ok: true,
            provider: input.provider,
            preset: input.preset,
            model: input.model,
            baseUrl: input.baseUrl,
            loopback: false,
            approved: true,
            hasSecret: true,
            statusCode: 200,
            latencyMs: 42,
          };
        },
      },
    } as unknown as OpClient);

    settingsStore.set({
      ...initialSettings,
      configRevision: "rev-1",
      configItems,
      privacy: {
        defaultNetworkMode: "unrestricted",
        effectiveMode: "unrestricted",
        configRevision: "rev-1",
        policyRevision: 1,
        features: {
          scrapeIdentifier: true,
          scrapeTitle: true,
          downloadPdf: true,
          layoutParse: true,
          embedding: true,
          extract: true,
          updateCheck: true,
        },
      },
      services: [
        { name: "embedding", kind: "embedding", provider: "builtin", model: "minishlab/potion-multilingual-128M", enabled: true, loopback: true, hasSecret: false },
        { name: "llm", kind: "llm", provider: "anthropic", baseUrl: "https://api.anthropic.com", enabled: true, loopback: false, hasSecret: true },
      ],
      models: [
        { id: "minishlab/potion-multilingual-128M", profile: "fast", kind: "embedding", dimension: 256, totalBytes: 530_977_962, installed: true, verified: true },
        { id: "intfloat/multilingual-e5-small", profile: "quality", kind: "embedding", dimension: 384, totalBytes: 487_352_520, installed: false, verified: false },
        { id: "BAAI/bge-m3", profile: "max", kind: "embedding", dimension: 1024, totalBytes: 2_292_372_580, installed: false, verified: false },
        { id: "BAAI/bge-reranker-base", kind: "reranker", totalBytes: 1_126_273_923, installed: false, verified: false },
      ],
      llmCatalog: testCatalog,
      embeddingIndex: {
        activeModelId: "builtin/minishlab/potion-multilingual-128M#d=256",
        targetModelId: "builtin/minishlab/potion-multilingual-128M#d=256",
        configuredModelId: "builtin/minishlab/potion-multilingual-128M#d=256",
        configuredModelInstalled: true,
        reindexing: false,
        needsReindex: false,
        totalChunks: 10,
        indexedTargetChunks: 10,
        progressPercent: 100,
        pendingEmbedJobs: 0,
        skippedEmbedJobs: 0,
      },
    });

    // 1. Initial render checks profiles, dims, single LLM endpoint row (no duplicate anthropic).
    const tpl1 = renderParsersSection();
    const html1 = renderTemplateToText(tpl1);
    expect(html1).toContain("minishlab/potion-multilingual-128M");
    expect(html1).toContain("256d");
    expect(html1).toContain("384d");
    expect(html1).toContain("1024d");
    expect(html1).toContain("BAAI/bge-reranker-base");
    expect(html1).toContain("Installed & verified");
    expect(html1).not.toContain("anthropic (LLM)");

    // 2. Click Download for 'quality' -> opens explicit consent modal -> Confirm calls model.download with consent=true.
    const controls1 = collectControls(tpl1);
    const downloadBtns = controls1.filter((c) => c.kind === "button" && c.label.includes("Download"));
    expect(downloadBtns.length).toBeGreaterThanOrEqual(2);
    downloadBtns[0]!.onClick?.();

    const tplModal = renderParsersSection();
    const modalText = renderTemplateToText(tplModal);
    expect(modalText).toContain("Confirm Model Download");
    expect(modalText).toContain("huggingface.co");
    expect(modalText).toContain("SHA-256");

    const modalControls = collectControls(tplModal);
    const approveDl = modalControls.find((c) => c.kind === "button" && c.label.includes("Allow & Download"));
    expect(approveDl).toBeDefined();
    approveDl!.onClick?.();
    await Promise.resolve();
    await Promise.resolve();
    const dlCall = calls.find((c) => c.op === "model.download");
    expect(dlCall?.input).toEqual({ model: "intfloat/multilingual-e5-small", consent: true, force: false });

    // 3. Click Use Profile for 'quality' -> clears model/dim/preset and displays re-index banner.
    const tplAfterDl = renderParsersSection();
    const useBtns = collectControls(tplAfterDl).filter((c) => c.kind === "button" && c.label.includes("Use Profile"));
    expect(useBtns.length).toBe(2); // quality + max
    useBtns[0]!.onClick?.();
    await new Promise((r) => setTimeout(r, 10));
    const profCall = calls.find(
      (c) =>
        c.op === "setting.apply" &&
        (c.input as { changes?: Record<string, unknown> }).changes?.["services.embedding.profile"] === "quality",
    );
    expect((profCall?.input as { changes: Record<string, unknown> }).changes).toEqual({
      "services.embedding.provider": "builtin",
      "services.embedding.profile": "quality",
      "services.embedding.model": "",
      "services.embedding.dim": 0,
      "services.embedding.preset": "",
    });
    const reindexHtml = renderTemplateToText(renderParsersSection());
    expect(reindexHtml).toContain("Background Re-index Ready");
    expect(reindexHtml).toContain("Re-index in Background");
    expect(reindexHtml).not.toContain("#d=256");

    // 4. Configure LLM provider = openai-compatible, preset = opencodego, dummy key, save, and verify key never echoes.
    const llmControls1 = collectControls(renderParsersSection());
    const provSelect = llmControls1.find((c) => c.kind === "select" && c.label === "Provider");
    expect(provSelect).toBeDefined();
    provSelect!.onChange?.("openai-compatible");

    const llmControls2 = collectControls(renderParsersSection());
    const presetSelect = llmControls2.find((c) => c.kind === "select" && c.label === "Preset");
    expect(presetSelect).toBeDefined();
    presetSelect!.onChange?.("opencodego");

    const llmControls3 = collectControls(renderParsersSection());
    const modelInput = llmControls3.find((c) => c.kind === "input" && c.label === "Model ID");
    const keyInput = llmControls3.find((c) => c.kind === "input" && c.label === "API Key (write-only Secrets store)");
    expect(modelInput).toBeDefined();
    expect(keyInput).toBeDefined();
    modelInput!.onInput?.("glm-5.3");
    keyInput!.onInput?.("sk-opencode-dummy-987654");

    // Unsaved key draft disables Test Connection and shows save-first hint until saved.
    const draftHtml = renderTemplateToText(renderParsersSection());
    expect(draftHtml).toContain("Save configuration to apply the new API key before testing");

    const saveBtn = collectControls(renderParsersSection()).find(
      (c) => c.kind === "button" && c.label.includes("Save Configuration"),
    );
    expect(saveBtn).toBeDefined();
    saveBtn!.onClick?.();
    await new Promise((r) => setTimeout(r, 20));

    // Secret MUST be saved before setting.apply!
    const secretSetIdx = calls.findIndex((c) => c.op === "secret.set");
    const settingApplyIdx = calls.findIndex(
      (c) =>
        c.op === "setting.apply" &&
        (c.input as { changes?: Record<string, unknown> }).changes?.["services.llm.provider"] === "openai-compatible",
    );
    expect(secretSetIdx).toBeGreaterThanOrEqual(0);
    expect(settingApplyIdx).toBeGreaterThan(secretSetIdx);

    const llmSaveCall = calls[settingApplyIdx];
    expect((llmSaveCall?.input as { changes: Record<string, unknown> }).changes).toEqual({
      "services.llm.provider": "openai-compatible",
      "services.llm.preset": "opencodego",
      "services.llm.api": "",
      "services.llm.url": "https://opencode.ai/zen/go/v1",
      "services.llm.model": "glm-5.3",
    });
    const secretCall = calls[secretSetIdx];
    expect(secretCall?.input).toEqual({ slot: "llm_api_key", value: "sk-opencode-dummy-987654" });

    // Re-render after saving: plaintext key MUST NOT be echoed anywhere in HTML!
    const afterSaveHtml = renderTemplateToText(renderParsersSection());
    expect(afterSaveHtml).not.toContain("sk-opencode-dummy-987654");
    expect(afterSaveHtml).toContain("Configured");

    // 5. Click Test Connection and verify inline result renders cleanly.
    const testBtn = collectControls(renderParsersSection()).find(
      (c) => c.kind === "button" && c.label.includes("Test Connection"),
    );
    expect(testBtn).toBeDefined();
    testBtn!.onClick?.();
    await new Promise((r) => setTimeout(r, 10));
    const afterTestHtml = renderTemplateToText(renderParsersSection());
    expect(afterTestHtml).toContain("Connected (42 ms)");
  });

  test("regression: consent gate for uninstalled profile/reranker, Download required state, Clear Key fallback, resetParsersSectionDrafts, empty library reindex suppression", async () => {
    setActiveCatalogLocale("en");
    const calls: Array<{ op: string; input: unknown }> = [];
    let configItems: Record<string, unknown> = {
      "services.embedding.provider": "builtin",
      "services.embedding.profile": "fast",
      "services.embedding.rerank_enabled": false,
      "services.llm.provider": "openai",
      "services.llm.model": "gpt-4o-mini",
    };
    let qualityInstalled = false;

    setOpClientForTests({
      setting: {
        get: async () => ({
          revision: "rev-mf",
          generation: 1,
          fileExists: true,
          higherVersion: false,
          warnings: [],
          sectionErrors: {},
          items: { ...configItems },
        }),
        apply: async (input: { changes?: Record<string, unknown> }) => {
          calls.push({ op: "setting.apply", input });
          configItems = { ...configItems, ...(input.changes ?? {}) };
          return { revision: "rev-mf-2", previousRevision: "rev-mf", generation: 2, results: {}, restartRequired: false };
        },
      },
      privacy: {
        get: async () => ({
          defaultNetworkMode: "offline",
          effectiveMode: "offline",
          configRevision: "rev-mf",
          policyRevision: 1,
          features: { scrapeIdentifier: true, scrapeTitle: true, downloadPdf: true, layoutParse: true, embedding: true, extract: true, updateCheck: true },
        }),
      },
      approval: { list: async () => ({ items: [] }) },
      service: { list: async () => ({ items: [] }), probe: async () => ({ items: [] }) },
      mcpClient: { list: async () => ({ items: [] }) },
      secret: {
        list: async () => ({ items: [{ slot: "llm_api_key", service: "llm", backend: "memory", status: "configured" }] }),
        delete: async (input: { slot: string }) => {
          calls.push({ op: "secret.delete", input });
          return { slot: input.slot, deleted: true };
        },
      },
      librarySetting: {
        get: async () => ({ items: { "indexing.semantic_enabled": true } }),
        set: async (input: { key: string; value: unknown }) => {
          calls.push({ op: "library-setting.set", input });
          return { key: input.key, value: input.value };
        },
      },
      model: {
        list: async () => ({
          models: [
            { id: "minishlab/potion-multilingual-128M", profile: "fast", kind: "embedding", dimension: 256, totalBytes: 530_977_962, installed: false, verified: false },
            { id: "intfloat/multilingual-e5-small", profile: "quality", kind: "embedding", dimension: 384, totalBytes: 487_352_520, installed: qualityInstalled, verified: qualityInstalled },
            { id: "BAAI/bge-m3", profile: "max", kind: "embedding", dimension: 1024, totalBytes: 2_292_372_580, installed: false, verified: false },
            { id: "BAAI/bge-reranker-base", kind: "reranker", totalBytes: 1_126_273_923, installed: false, verified: false },
          ],
          embeddingIndex: {
            activeModelId: "builtin:minishlab/potion-multilingual-128M",
            targetModelId: "builtin:minishlab/potion-multilingual-128M",
            configuredModelId: "builtin:minishlab/potion-multilingual-128M",
            configuredModelInstalled: false,
            reindexing: false,
            needsReindex: true,
            totalChunks: 0,
            indexedTargetChunks: 0,
            progressPercent: 100,
            pendingEmbedJobs: 0,
            skippedEmbedJobs: 0,
          },
          llmCatalog: null,
        }),
        download: async (input: { model: string; consent: boolean }) => {
          calls.push({ op: "model.download", input });
          qualityInstalled = true;
          return { model: input.model, state: "downloading", totalBytes: 487_352_520, downloading: true };
        },
      },
      llm: {
        test: async () => ({
          ok: false,
          provider: "openai",
          model: "gpt-4o-mini",
          baseUrl: "https://api.openai.com/v1",
          loopback: false,
          approved: false,
          hasSecret: true,
          error: "privacy: network mode is offline",
          latencyMs: 1,
        }),
      },
    } as unknown as OpClient);

    settingsStore.set({
      ...initialSettings,
      configRevision: "rev-mf",
      configItems,
      privacy: {
        defaultNetworkMode: "offline",
        effectiveMode: "offline",
        configRevision: "rev-mf",
        policyRevision: 1,
        features: { scrapeIdentifier: true, scrapeTitle: true, downloadPdf: true, layoutParse: true, embedding: true, extract: true, updateCheck: true },
      },
      secrets: [{ slot: "llm_api_key", service: "llm", backend: "memory", status: "configured" }],
      services: [
        { name: "embedding", kind: "embedding", provider: "builtin", model: "minishlab/potion-multilingual-128M", enabled: true, loopback: true, hasSecret: false },
      ],
      models: [
        { id: "minishlab/potion-multilingual-128M", profile: "fast", kind: "embedding", dimension: 256, totalBytes: 530_977_962, installed: false, verified: false },
        { id: "intfloat/multilingual-e5-small", profile: "quality", kind: "embedding", dimension: 384, totalBytes: 487_352_520, installed: false, verified: false },
        { id: "BAAI/bge-m3", profile: "max", kind: "embedding", dimension: 1024, totalBytes: 2_292_372_580, installed: false, verified: false },
        { id: "BAAI/bge-reranker-base", kind: "reranker", totalBytes: 1_126_273_923, installed: false, verified: false },
      ],
      embeddingIndex: {
        activeModelId: "builtin:minishlab/potion-multilingual-128M",
        targetModelId: "builtin:minishlab/potion-multilingual-128M",
        configuredModelId: "builtin:minishlab/potion-multilingual-128M",
        configuredModelInstalled: false,
        reindexing: false,
        needsReindex: true,
        totalChunks: 0,
        indexedTargetChunks: 0,
        progressPercent: 100,
        pendingEmbedJobs: 0,
        skippedEmbedJobs: 0,
      },
      llmTestResult: {
        ok: false,
        provider: "openai",
        model: "gpt-4o-mini",
        baseUrl: "https://api.openai.com/v1",
        loopback: false,
        approved: false,
        hasSecret: true,
        normalizedOrigin: "https://api.openai.com",
        error: "privacy: network mode is offline",
        latencyMs: 1,
      },
    });

    const tpl = renderParsersSection();
    const html = renderTemplateToText(tpl);
    // Configured fast missing model shows Download required warning instead of Active, and Configured Endpoints shows Not installed.
    expect(html).toContain("Download required");
    expect(html).toContain("Not installed");
    // 0-chunk library suppresses reindex banner even when needsReindex=true.
    expect(html).not.toContain("Background Re-index Ready");
    // Raw privacy error is localized cleanly and Approve Host is hidden in Offline mode.
    expect(html).not.toContain("privacy: network mode is offline");
    expect(html).toContain("Blocked by privacy or network mode");
    expect(html).toContain("Offline mode");
    expect(html).not.toContain("Approve Host");

    // Clicking Use Profile on uninstalled quality opens consent modal WITHOUT calling setting.apply immediately!
    const useQuality = collectControls(tpl).filter((c) => c.kind === "button" && c.label.includes("Use Profile"))[0];
    expect(useQuality).toBeDefined();
    useQuality!.onClick?.();
    expect(calls.some((c) => c.op === "setting.apply")).toBe(false);
    expect(renderTemplateToText(renderParsersSection())).toContain("Confirm Model Download");

    // Close modal via Cancel, then verify toggling uninstalled reranker ALSO opens consent modal without setting.apply.
    const cancelModal = collectControls(renderParsersSection()).find((c) => c.kind === "button" && c.label.includes("Cancel"));
    cancelModal!.onClick?.();
    const rerankToggle = collectControls(renderParsersSection()).find((c) => c.kind === "toggle" && c.label.includes("Cross-encoder reranking"));
    expect(rerankToggle).toBeDefined();
    rerankToggle!.onToggle?.();
    expect(calls.some((c) => c.op === "setting.apply")).toBe(false);
    expect(renderTemplateToText(renderParsersSection())).toContain("Confirm Model Download");

    // Toggling per-library semantic index calls library-setting.set for indexing.semantic_enabled.
    const cancelModal2 = collectControls(renderParsersSection()).find((c) => c.kind === "button" && c.label.includes("Cancel"));
    cancelModal2!.onClick?.();
    const semToggle = collectControls(renderParsersSection()).find((c) => c.kind === "toggle" && c.label.includes("Semantic Vector Index"));
    expect(semToggle).toBeDefined();
    semToggle!.onToggle?.();
    await new Promise((r) => setTimeout(r, 10));
    expect(calls.some((c) => c.op === "library-setting.set" && (c.input as { key: string; value: unknown }).key === "indexing.semantic_enabled" && (c.input as { value: unknown }).value === false)).toBe(true);

    // Clear Key on openai when llm_api_key fallback is configured deletes llm_api_key.
    const clearBtn = collectControls(renderParsersSection()).find((c) => c.kind === "button" && c.label.includes("Clear Key"));
    expect(clearBtn).toBeDefined();
    clearBtn!.onClick?.();
    await new Promise((r) => setTimeout(r, 10));
    expect(calls.some((c) => c.op === "secret.delete" && (c.input as { slot: string }).slot === "llm_api_key")).toBe(true);

    // Typing unsaved key then calling resetParsersSectionDrafts clears the draft.
    const keyInput = collectControls(renderParsersSection()).find((c) => c.kind === "input" && c.label === "API Key (write-only Secrets store)");
    keyInput!.onInput?.("ocg_unsaved_secret");
    expect(renderTemplateToText(renderParsersSection())).toContain("Save configuration to apply the new API key before testing");
    resetParsersSectionDrafts();
    expect(renderTemplateToText(renderParsersSection())).not.toContain("Save configuration to apply the new API key before testing");
  });
});

describe("parse services Docker row", () => {
  beforeEach(() => resetParseDockerState());
  afterEach(() => resetParseDockerState());

  test("is hidden without Docker (web host) and shown with a calm notice states when Docker is found", () => {
    expect(renderTemplateToText(renderParsersSection())).not.toContain("Start parse services");

    parseDockerStore.update((s) => ({ ...s, checked: true, docker: "ready" }));
    expect(renderTemplateToText(renderParsersSection())).toContain("Start parse services");

    parseDockerStore.update((s) => ({ ...s, docker: "not_running" }));
    expect(renderTemplateToText(renderParsersSection())).toContain("Docker is installed but not running");

    parseDockerStore.update((s) => ({ ...s, docker: "ready", last: "failed", output: "pull access denied" }));
    expect(renderTemplateToText(renderParsersSection())).toContain("pull access denied");

    parseDockerStore.update((s) => ({ ...s, last: null, busy: true }));
    expect(renderTemplateToText(renderParsersSection())).toContain("Pulling images can take several minutes");
  });
});

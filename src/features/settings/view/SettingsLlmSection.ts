import { html, nothing, type TemplateResult } from "lit-html";
import { navigate, showToast } from "../../../shell/app";
import {
  applySettingsChanges,
  clearLlmTestResult,
  deleteSecretSlots,
  grantApproval,
  setSecretValue,
  settingsStore,
  testLlmConnection,
} from "../state/settings";
import { badge } from "../../../ui/badge";
import { button, textInput } from "../../../ui/controls";
import { fieldRow, propertyList } from "../../../ui/propertyList";
import { card, section } from "../../../ui/section";
import { select } from "../../../ui/select";
import { createStore } from "../../../ui/store";
import { formatJobMessageLabel, formatPrivacyModeLabel, useMessages } from "../../../i18n/i18n";
import {
  isOutboundBlockedMode,
  isServiceOriginApproved,
  resolveEffectiveNetworkMode,
} from "../settingsPrivacyRules";
import {
  buildApiOptions,
  buildPresetOptions,
  buildProviderOptions,
  canonicalizePreset,
  collectCatalogDefaultModels,
  collectCatalogDefaultUrls,
  defaultBaseUrlFor,
  findPresetMeta,
  findProviderMeta,
  isLoopbackEndpointUrl,
  primarySecretSlotForLLM,
  resolveInitialLlmConfig,
  resolveLlmSecretStatus,
  type Messages,
} from "./parsersHelpers";

interface LlmDraftState {
  llmDraftRevision: string | null;
  llmDraftDirty: boolean;
  llmProviderDraft: string;
  llmPresetDraft: string;
  llmApiDraft: string;
  llmBaseUrlDraft: string;
  llmModelDraft: string;
  llmApiKeyInputDraft: string;
}

const llmDraftStore = createStore<LlmDraftState>({
  llmDraftRevision: null,
  llmDraftDirty: false,
  llmProviderDraft: "none",
  llmPresetDraft: "",
  llmApiDraft: "",
  llmBaseUrlDraft: "",
  llmModelDraft: "",
  llmApiKeyInputDraft: "",
});

export function resetLlmSectionDrafts(): void {
  llmDraftStore.reset();
  clearLlmTestResult();
}

function syncLlmDrafts(force = false): void {
  const st = settingsStore.get();
  const draft = llmDraftStore.get();
  if (!force && (draft.llmDraftDirty || (st.configRevision && st.configRevision === draft.llmDraftRevision))) {
    return;
  }
  const resolved = resolveInitialLlmConfig(st.configItems ?? {}, st.llmCatalog);
  llmDraftStore.set({
    llmProviderDraft: resolved.provider,
    llmPresetDraft: resolved.preset,
    llmApiDraft: resolved.api,
    llmBaseUrlDraft: resolved.baseUrl,
    llmModelDraft: resolved.model,
    llmApiKeyInputDraft: "",
    llmDraftRevision: st.configRevision || null,
    llmDraftDirty: false,
  });
}

async function saveLlmConfig(m: Messages, onRefresh: () => void): Promise<void> {
  const st = settingsStore.get();
  const draft = llmDraftStore.get();
  const catalog = st.llmCatalog;
  const provider = draft.llmProviderDraft.trim().toLowerCase() || "none";
  const preset = provider === "openai-compatible" ? canonicalizePreset(catalog, draft.llmPresetDraft) : "";
  const providerMeta = findProviderMeta(catalog, provider);
  const api = provider === "openai" ? draft.llmApiDraft.trim().toLowerCase() || "chat" : "";
  const baseUrl = provider === "none" ? "" : draft.llmBaseUrlDraft.trim();
  const model =
    provider === "none"
      ? ""
      : draft.llmModelDraft.trim() || providerMeta?.defaultModel || "";

  if (provider !== "none" && !model) {
    showToast(m.settingsLlmModelRequiredErr(), "warn");
    return;
  }

  const slot = primarySecretSlotForLLM(provider);
  const rawSecret = draft.llmApiKeyInputDraft.trim();
  if (slot && rawSecret) {
    const ok = await setSecretValue(slot, rawSecret);
    if (!ok) return;
  }

  const changes: Record<string, unknown> = {
    "services.llm.provider": provider,
    "services.llm.preset": preset,
    "services.llm.api": api,
    "services.llm.url": baseUrl,
    "services.llm.model": model,
  };
  if (provider === "anthropic") {
    changes["services.anthropic.url"] = baseUrl;
    changes["services.anthropic.model"] = model;
  }

  const savedConfig = await applySettingsChanges(changes);
  if (!savedConfig) return;

  llmDraftStore.update((d) => ({ ...d, llmApiKeyInputDraft: "", llmDraftDirty: false }));
  syncLlmDrafts(true);
  onRefresh();
  showToast(m.settingsLlmSavedToast(), "ok");
}

function renderLlmPrivacyBanner(
  m: Messages,
  providerDraft: string,
  effectiveUrl: string,
  loopback: boolean,
): TemplateResult | typeof nothing {
  const st = settingsStore.get();
  if (providerDraft === "none") return nothing;
  if (loopback) {
    return card({
      tone: "subtle",
      padding: "sm",
      children: html`<div class="set-desc">${m.settingsLlmPrivacyLoopback()}</div>`,
    });
  }
  if (effectiveUrl.toLowerCase().startsWith("http://")) {
    return card({
      tone: "danger",
      padding: "sm",
      children: html`<div class="set-desc">${m.settingsLlmHttpsRequired()}</div>`,
    });
  }
  const mode = resolveEffectiveNetworkMode(st.privacy);
  if (isOutboundBlockedMode(mode)) {
    return card({
      tone: "warn",
      padding: "sm",
      children: html`<div class="set-ai-banner">
        <span class="set-desc">${m.settingsLlmPrivacyBlockedMode(formatPrivacyModeLabel(mode, m))}</span>
        ${button({
          label: m.settingsLlmOpenPrivacyBtn(),
          size: "sm",
          variant: "secondary",
          onClick: () => navigate({ name: "settings", section: "privacy" }),
        })}
      </div>`,
    });
  }
  if (st.privacy && !st.privacy.features.extract) {
    return card({
      tone: "warn",
      padding: "sm",
      children: html`<div class="set-ai-banner">
        <span class="set-desc">${m.settingsLlmPrivacyExtractDisabled()}</span>
        ${button({
          label: m.settingsLlmOpenPrivacyBtn(),
          size: "sm",
          variant: "secondary",
          onClick: () => navigate({ name: "settings", section: "privacy" }),
        })}
      </div>`,
    });
  }
  const approved = isServiceOriginApproved(
    {
      kind: "llm",
      provider: providerDraft,
      baseUrl: effectiveUrl,
      loopback,
    },
    st.approvals,
  );
  if (!approved && effectiveUrl) {
    return card({
      tone: "warn",
      padding: "sm",
      children: html`<div class="set-ai-banner">
        <span class="set-desc">${m.settingsLlmPrivacyApprovalNeeded()}</span>
        ${button({
          label: m.settingsLlmApproveHostBtn(),
          size: "sm",
          variant: "secondary",
          onClick: () => void grantApproval("llm", effectiveUrl),
        })}
      </div>`,
    });
  }
  if (approved && effectiveUrl) {
    return card({
      tone: "subtle",
      padding: "sm",
      children: html`<div class="set-desc">${m.settingsLlmPrivacyApproved()}</div>`,
    });
  }
  return nothing;
}

export function renderLlmSection(onRefresh: () => void = () => {}): TemplateResult {
  syncLlmDrafts();
  const st = settingsStore.get();
  const draft = llmDraftStore.get();
  const { m } = useMessages();
  const catalog = st.llmCatalog;
  const enabled = draft.llmProviderDraft !== "none";
  const defaultUrl = defaultBaseUrlFor(catalog, draft.llmProviderDraft, draft.llmPresetDraft);
  const effectiveUrl = draft.llmBaseUrlDraft.trim() || defaultUrl;
  const loopback = isLoopbackEndpointUrl(effectiveUrl);
  const secretState = resolveLlmSecretStatus(st.secrets, draft.llmProviderDraft);
  const presetMeta =
    draft.llmProviderDraft === "openai-compatible"
      ? findPresetMeta(catalog, draft.llmPresetDraft)
      : undefined;
  const knownModels = presetMeta?.knownModels ?? [];
  const hasUnsavedKeyDraft = draft.llmApiKeyInputDraft.trim() !== "";
  const testRes = st.llmTestResult;
  const mode = resolveEffectiveNetworkMode(st.privacy);
  const canShowApproveHost =
    Boolean(testRes && !testRes.ok && !testRes.loopback && !testRes.approved && testRes.normalizedOrigin) &&
    !isOutboundBlockedMode(mode) &&
    (st.privacy?.features?.extract ?? true) &&
    !effectiveUrl.toLowerCase().startsWith("http://");

  const defaultUrls = collectCatalogDefaultUrls(catalog);
  const defaultModels = collectCatalogDefaultModels(catalog);

  const updateLlmDraft = (patch: Partial<LlmDraftState>, clearTest = false): void => {
    llmDraftStore.update((d) => ({ ...d, ...patch, llmDraftDirty: true }));
    if (clearTest) clearLlmTestResult();
    onRefresh();
  };

  const rows: Array<TemplateResult | typeof nothing> = [
    fieldRow({
      label: m.settingsProvider(),
      interactive: true,
      value: select({
        id: "llm-provider-select",
        ariaLabel: m.settingsProvider(),
        size: "sm",
        value: draft.llmProviderDraft,
        options: buildProviderOptions(m, catalog),
        disabled: st.saving || st.unavailable,
        onChange: (next) => {
          const cur = llmDraftStore.get();
          const prevDefaultUrl = defaultBaseUrlFor(catalog, cur.llmProviderDraft, cur.llmPresetDraft);
          const nextPreset = next !== "openai-compatible" ? "" : cur.llmPresetDraft;
          const nextApi = next !== "openai" ? "" : cur.llmApiDraft;
          const nextDefaultUrl = defaultBaseUrlFor(catalog, next, nextPreset);
          const nextBaseUrl =
            !cur.llmBaseUrlDraft.trim() ||
            cur.llmBaseUrlDraft.trim() === prevDefaultUrl ||
            defaultUrls.has(cur.llmBaseUrlDraft.trim())
              ? nextDefaultUrl
              : cur.llmBaseUrlDraft;
          const nextProviderModel = findProviderMeta(catalog, next)?.defaultModel ?? "";
          let nextModel = cur.llmModelDraft;
          if (next === "none") {
            nextModel = "";
          } else if (nextProviderModel && (!cur.llmModelDraft.trim() || defaultModels.has(cur.llmModelDraft.trim()))) {
            nextModel = nextProviderModel;
          }
          updateLlmDraft(
            {
              llmProviderDraft: next,
              llmPresetDraft: nextPreset,
              llmApiDraft: nextApi,
              llmBaseUrlDraft: nextBaseUrl,
              llmModelDraft: nextModel,
            },
            true,
          );
        },
      }),
    }),
  ];

  if (draft.llmProviderDraft === "openai-compatible") {
    rows.push(
      fieldRow({
        label: m.settingsPreset(),
        interactive: true,
        value: select({
          id: "llm-preset-select",
          ariaLabel: m.settingsPreset(),
          size: "sm",
          value: draft.llmPresetDraft,
          options: buildPresetOptions(m, catalog),
          disabled: st.saving || st.unavailable,
          onChange: (next) => {
            const cur = llmDraftStore.get();
            const nextDefaultUrl = defaultBaseUrlFor(catalog, "openai-compatible", next);
            const nextBaseUrl =
              !cur.llmBaseUrlDraft.trim() || defaultUrls.has(cur.llmBaseUrlDraft.trim())
                ? nextDefaultUrl
                : cur.llmBaseUrlDraft;
            const nextPresetModel = findPresetMeta(catalog, next)?.defaultModel ?? "";
            const nextModel =
              nextPresetModel && (!cur.llmModelDraft.trim() || defaultModels.has(cur.llmModelDraft.trim()))
                ? nextPresetModel
                : cur.llmModelDraft;
            updateLlmDraft(
              {
                llmPresetDraft: next,
                llmBaseUrlDraft: nextBaseUrl,
                llmModelDraft: nextModel,
              },
              true,
            );
          },
        }),
      }),
    );
  }

  if (draft.llmProviderDraft === "openai") {
    rows.push(
      fieldRow({
        label: m.settingsApiMode(),
        interactive: true,
        value: select({
          id: "llm-api-select",
          ariaLabel: m.settingsApiMode(),
          size: "sm",
          value: draft.llmApiDraft || "chat",
          options: buildApiOptions(m),
          disabled: st.saving || st.unavailable,
          onChange: (next) => updateLlmDraft({ llmApiDraft: next }, true),
        }),
      }),
    );
  }

  if (enabled) {
    rows.push(
      fieldRow({
        label: m.settingsModelName(),
        interactive: true,
        value: html`<div class="set-ai-stack">
          ${textInput({
            value: draft.llmModelDraft,
            size: "sm",
            ariaLabel: m.settingsModelName(),
            placeholder:
              presetMeta?.defaultModel ||
              findProviderMeta(catalog, draft.llmProviderDraft)?.defaultModel ||
              m.settingsLlmModelPlaceholder(),
            disabled: st.saving || st.unavailable,
            onInput: (val) => updateLlmDraft({ llmModelDraft: val }, true),
          })}
          ${knownModels.length > 0
            ? html`<div class="set-ai-inline">
                ${knownModels.map((km) =>
                  button({
                    label: km,
                    size: "sm",
                    variant: draft.llmModelDraft.trim() === km ? "primary" : "secondary",
                    onClick: () => updateLlmDraft({ llmModelDraft: km }, true),
                  }),
                )}
              </div>`
            : nothing}
        </div>`,
      }),
      fieldRow({
        label: m.settingsLlmBaseUrlLabel(),
        interactive: true,
        value: textInput({
          value: draft.llmBaseUrlDraft,
          size: "sm",
          ariaLabel: m.settingsLlmBaseUrlLabel(),
          placeholder: defaultUrl || "https://",
          disabled: st.saving || st.unavailable,
          onInput: (val) => updateLlmDraft({ llmBaseUrlDraft: val }, true),
        }),
      }),
      fieldRow({
        label: m.settingsLlmApiKeyLabel(),
        interactive: true,
        value: html`<div class="set-ai-inline">
          ${textInput({
            type: "password",
            size: "sm",
            value: draft.llmApiKeyInputDraft,
            ariaLabel: m.settingsLlmApiKeyLabel(),
            placeholder:
              secretState.status === "configured"
                ? m.settingsSecretPlaceholderOverwrite()
                : m.settingsSecretPlaceholderNew(),
            disabled: st.saving || st.unavailable,
            onInput: (val) => updateLlmDraft({ llmApiKeyInputDraft: val }),
          })}
          ${secretState.status === "configured"
            ? badge({ label: m.settingsSecretConfigured(), tone: "ok" })
            : secretState.status === "reauth_required"
              ? badge({ label: m.settingsSecretReauthBadge(), tone: "warn" })
              : badge({
                  label: loopback ? m.settingsLlmApiKeyOptionalNote() : m.settingsSecretUnconfigured(),
                  tone: "default",
                })}
        </div>`,
        description: hasUnsavedKeyDraft
          ? m.settingsLlmTestSaveFirstHint()
          : secretState.error || (secretState.slot ? secretState.slot : undefined),
        actions:
          secretState.status === "configured" && secretState.configuredSlots.length > 0
            ? button({
                label: m.settingsLlmClearKeyBtn(),
                size: "sm",
                variant: "secondary",
                disabled: st.saving || st.unavailable,
                onClick: () => void deleteSecretSlots(secretState.configuredSlots),
              })
            : nothing,
      }),
    );
  }

  const localizedTestErr = testRes && !testRes.ok ? formatJobMessageLabel(testRes.error, m) : "";

  return section({
    title: m.settingsLlmConfigTitle(),
    subtitle: m.settingsLlmConfigSub(),
    children: html`<div class="set-ai-stack">
      ${card({
        padding: "md",
        children: propertyList({
          divided: true,
          rows,
        }),
      })}
      <div class="set-form-footer">
        ${enabled
          ? button({
              label: st.llmTesting ? m.settingsLlmTestingBtn() : m.settingsLlmTestBtn(),
              size: "sm",
              variant: "secondary",
              disabled: st.llmTesting || st.unavailable || hasUnsavedKeyDraft,
              onClick: () =>
                void testLlmConnection({
                  provider: draft.llmProviderDraft,
                  preset: draft.llmProviderDraft === "openai-compatible" ? draft.llmPresetDraft : "",
                  api: draft.llmProviderDraft === "openai" ? draft.llmApiDraft || "chat" : "",
                  baseUrl: draft.llmBaseUrlDraft.trim(),
                  model: draft.llmModelDraft.trim(),
                }),
            })
          : nothing}
        ${button({
          label: m.settingsLlmSaveKeyBtn(),
          size: "sm",
          variant: "primary",
          disabled: st.saving || st.unavailable || !draft.llmDraftDirty,
          onClick: () => void saveLlmConfig(m, onRefresh),
        })}
      </div>
      ${renderLlmPrivacyBanner(m, draft.llmProviderDraft, effectiveUrl, loopback)}
      ${testRes
        ? card({
            tone: testRes.ok ? "subtle" : "danger",
            padding: "sm",
            children: html`<div class="set-ai-banner">
              <div class="set-ai-stack">
                <div class="set-ai-inline">
                  ${badge({
                    label: testRes.ok
                      ? m.settingsLlmTestOk(testRes.latencyMs ?? 0)
                      : m.settingsLlmTestFail(localizedTestErr || ""),
                    tone: testRes.ok ? "ok" : "danger",
                    truncate: true,
                  })}
                  ${testRes.statusCode ? badge({ label: `HTTP ${testRes.statusCode}` }) : nothing}
                </div>
                ${!testRes.ok && localizedTestErr
                  ? html`<div class="set-desc">${localizedTestErr}</div>`
                  : nothing}
              </div>
              ${canShowApproveHost
                ? button({
                    label: m.settingsLlmApproveHostBtn(),
                    size: "sm",
                    variant: "secondary",
                    onClick: () => void grantApproval("llm", testRes.normalizedOrigin || ""),
                  })
                : nothing}
            </div>`,
          })
        : nothing}
    </div>`,
  });
}

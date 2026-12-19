import { html, nothing, type TemplateResult } from "lit-html";
import type { EmbeddingIndexStatusView, ModelInfoView } from "../../../api/ops.gen";
import { navigate } from "../../../shell/app";
import {
  applySettingsChanges,
  cancelModelDownload,
  downloadModel,
  reindexEmbeddings,
  setLibrarySemanticEnabled,
  settingsStore,
  validateModel,
  type PendingDownloadAction,
} from "../state/settings";
import { badge } from "../../../ui/badge";
import { button, toggle } from "../../../ui/controls";
import { dialog } from "../../../ui/dialog";
import { fieldRow, propertyList } from "../../../ui/propertyList";
import { card, section } from "../../../ui/section";
import { formatBytesLocale } from "../../../ui/format";
import { createStore } from "../../../ui/store";
import { registerModalOverlay } from "../../../ui/overlay";
import {
  formatJobMessageLabel,
  formatPrivacyModeLabel,
  useMessages,
} from "../../../i18n/i18n";
import {
  isOutboundBlockedMode,
  resolveEffectiveNetworkMode,
} from "../settingsPrivacyRules";
import {
  BUILTIN_PROFILES,
  RERANKER_MODEL_ID,
  activeBuiltinProfile,
  boolCfg,
  computeProgressPercent,
  displayModelId,
  isDownloadActiveState,
  profileTitleAndDesc,
  strCfg,
  type Messages,
} from "./parsersHelpers";

interface EmbeddingDraftState {
  consentModalModel: string | null;
  consentPendingAction: PendingDownloadAction | null;
  lastProfileSwitchModel: string | null;
}

const embeddingDraftStore = createStore<EmbeddingDraftState>({
  consentModalModel: null,
  consentPendingAction: null,
  lastProfileSwitchModel: null,
});

export function resetEmbeddingSectionDrafts(): void {
  embeddingDraftStore.reset();
}

registerModalOverlay(
  "settings.parsersConsent",
  () => embeddingDraftStore.get().consentModalModel !== null,
);

function renderModelStatusBadge(m: Messages, info: ModelInfoView | undefined): TemplateResult {
  const dl = info?.download;
  if (dl) {
    switch (dl.state) {
      case "checking":
        return badge({ label: m.settingsModelChecking(), tone: "accent" });
      case "downloading":
        return badge({ label: m.settingsModelDownloading(computeProgressPercent(info)), tone: "accent" });
      case "verifying":
        return badge({ label: m.settingsModelVerifying(), tone: "accent" });
      case "canceled":
        return badge({ label: m.settingsModelCanceled(), tone: "warn" });
      case "failed":
        return badge({
          label: dl.error ? formatJobMessageLabel(dl.error, m) : m.settingsModelVerifyFailed(),
          tone: "danger",
          truncate: true,
        });
    }
  }
  if (info?.installed) {
    if (info.verified) {
      return badge({ label: m.settingsModelInstalled(), tone: "ok" });
    }
    return badge({ label: m.settingsModelVerifyFailed(), tone: "warn" });
  }
  return badge({ label: m.settingsModelNotInstalled(), tone: "default" });
}

function renderModelControls(
  m: Messages,
  modelId: string,
  info: ModelInfoView | undefined,
  onRefresh: () => void,
  extraActions?: TemplateResult | typeof nothing,
): TemplateResult {
  const dlState = info?.download?.state;
  const active = isDownloadActiveState(dlState);
  return html`<div class="set-ai-inline">
    ${extraActions ?? nothing}
    ${active
      ? button({
          label: m.settingsModelCancelDownloadBtn(),
          size: "sm",
          variant: "secondary",
          iconName: "x",
          onClick: () => void cancelModelDownload(modelId),
        })
      : info?.installed
        ? button({
            label: m.settingsModelVerifyBtn(),
            size: "sm",
            variant: "secondary",
            iconName: "check",
            onClick: () => void validateModel(modelId, true),
          })
        : button({
            label: m.settingsModelDownloadBtn(),
            size: "sm",
            variant: "secondary",
            iconName: "download",
            onClick: () => {
              embeddingDraftStore.update((d) => ({
                ...d,
                consentModalModel: modelId,
                consentPendingAction: null,
              }));
              onRefresh();
            },
          })}
  </div>`;
}

function renderModelProgressLine(
  info: ModelInfoView | undefined,
  locale: string,
): TemplateResult | typeof nothing {
  const dl = info?.download;
  if (!dl || !isDownloadActiveState(dl.state)) return nothing;
  const pct = computeProgressPercent(info);
  const doneStr = dl.bytesDone ? formatBytesLocale(dl.bytesDone, locale) : "0 B";
  const totalBytes = dl.bytesTotal || info?.totalBytes || 0;
  const totalStr = totalBytes ? formatBytesLocale(totalBytes, locale) : "";
  return html`<div class="set-ai-progress-wrap">
    <progress class="set-ai-progress" max="100" value=${pct}></progress>
    <div class="set-ai-meta mono">
      ${dl.currentFile ? html`<span>${dl.currentFile}</span>` : nothing}
      ${totalStr ? html`<span>${doneStr} / ${totalStr}</span>` : nothing}
    </div>
  </div>`;
}

function shouldShowReindexBanner(idx: EmbeddingIndexStatusView | null): boolean {
  if (!idx || idx.totalChunks <= 0) return false;
  if (!idx.configuredModelInstalled) return false;
  if (idx.reindexing || idx.needsReindex) return true;
  const lastSwitch = embeddingDraftStore.get().lastProfileSwitchModel;
  if (lastSwitch && idx.activeModelId) {
    return displayModelId(idx.activeModelId) !== displayModelId(lastSwitch);
  }
  return false;
}

function renderReindexBanner(
  m: Messages,
  idx: EmbeddingIndexStatusView | null,
): TemplateResult | typeof nothing {
  if (!shouldShowReindexBanner(idx)) return nothing;
  const targetModel =
    displayModelId(idx?.targetModelId) ||
    displayModelId(idx?.configuredModelId) ||
    displayModelId(embeddingDraftStore.get().lastProfileSwitchModel) ||
    "";
  const reindexing = Boolean(idx?.reindexing);
  return card({
    tone: reindexing ? "accent" : "warn",
    padding: "md",
    children: html`<div class="set-ai-banner">
      <div class="set-ai-stack">
        <div class="set-title">${m.settingsReindexPromptTitle()}</div>
        <div class="set-desc">
          ${reindexing && idx
            ? m.settingsReindexProgressDesc(
                targetModel,
                idx.progressPercent,
                idx.indexedTargetChunks,
                idx.totalChunks,
              )
            : m.settingsReindexPromptDesc(targetModel)}
        </div>
        ${reindexing && idx
          ? html`<progress class="set-ai-progress" max="100" value=${idx.progressPercent}></progress>`
          : nothing}
      </div>
      <div class="set-ai-inline">
        ${!reindexing
          ? button({
              label: m.settingsReindexNowBtn(),
              size: "sm",
              variant: "primary",
              iconName: "refresh-cw",
              onClick: () => void reindexEmbeddings(),
            })
          : nothing}
        ${button({
          label: m.viewJobs(),
          size: "sm",
          variant: "secondary",
          onClick: () => navigate({ name: "jobs" }),
        })}
      </div>
    </div>`,
  });
}

export function renderEmbeddingSection(
  locale: string,
  onRefresh: () => void = () => {},
): TemplateResult {
  const st = settingsStore.get();
  const { m } = useMessages();
  const items = st.configItems ?? {};
  const embProvider = (strCfg(items, "services.embedding.provider") || "builtin").toLowerCase();
  const currentProfile = activeBuiltinProfile(items);
  const rerankProvider = (strCfg(items, "services.rerank.provider") || "none").toLowerCase();
  const rerankEnabled =
    rerankProvider === "builtin" ||
    ((rerankProvider === "none" || rerankProvider === "") && boolCfg(items, "services.embedding.rerank_enabled"));
  const rerankInfo = st.models.find((mod) => mod.id === RERANKER_MODEL_ID);
  const rerankInstalledAndVerified = Boolean(rerankInfo?.installed && rerankInfo?.verified);
  const currentActiveSpec =
    embProvider === "builtin" && currentProfile
      ? BUILTIN_PROFILES.find((s) => s.profile === currentProfile)
      : undefined;
  const currentActiveInfo = currentActiveSpec
    ? st.models.find((mod) => mod.id === currentActiveSpec.id || mod.profile === currentActiveSpec.profile)
    : undefined;
  const activeBuiltinMissing = Boolean(
    currentActiveSpec && currentActiveInfo && (!currentActiveInfo.installed || !currentActiveInfo.verified),
  );

  const profileRows = BUILTIN_PROFILES.map((spec) => {
    const info = st.models.find((mod) => mod.id === spec.id || mod.profile === spec.profile);
    const { title, desc } = profileTitleAndDesc(m, spec.profile);
    const totalBytes = info?.totalBytes ?? 0;
    const isConfigured = embProvider === "builtin" && currentProfile === spec.profile;
    const isReady = Boolean(info?.installed && info?.verified);
    const sizeText = totalBytes > 0 ? formatBytesLocale(totalBytes, locale) : "";
    const isPendingSwitch = st.pendingDownloadAction?.model === spec.id;

    const profileApplyChanges = {
      "services.embedding.provider": "builtin",
      "services.embedding.profile": spec.profile,
      "services.embedding.model": "",
      "services.embedding.dim": 0,
      "services.embedding.preset": "",
    };

    const handleUseProfile = () => {
      if (!isReady) {
        embeddingDraftStore.update((d) => ({
          ...d,
          consentModalModel: spec.id,
          consentPendingAction: {
            model: spec.id,
            applyChanges: profileApplyChanges,
            successToast: m.settingsSaved(),
          },
        }));
        onRefresh();
        return;
      }
      void applySettingsChanges(profileApplyChanges, {
        successToast: m.settingsSaved(),
      }).then((ok) => {
        if (ok) {
          embeddingDraftStore.update((d) => ({ ...d, lastProfileSwitchModel: spec.id }));
          onRefresh();
        }
      });
    };

    return fieldRow({
      label: title,
      interactive: true,
      value: html`<div class="set-ai-stack">
        <div class="set-ai-inline">
          <span class="mono">${spec.id}</span>
          ${badge({ label: `${spec.dimension}d` })}
          ${sizeText ? badge({ label: sizeText }) : nothing}
          ${renderModelStatusBadge(m, info)}
          ${isConfigured
            ? isReady || !info
              ? badge({ label: m.settingsEmbedProfileActive(), tone: "accent" })
              : badge({ label: m.settingsModelDownloadRequiredBadge(), tone: "warn" })
            : isPendingSwitch
              ? badge({ label: m.settingsModelDownloadRequiredBadge(), tone: "accent" })
              : nothing}
        </div>
        ${renderModelProgressLine(info, locale)}
      </div>`,
      description: info?.verifyError ? `${desc} · ${info.verifyError}` : desc,
      actions: renderModelControls(
        m,
        spec.id,
        info,
        onRefresh,
        isConfigured || isPendingSwitch
          ? nothing
          : button({
              label: m.settingsEmbedProfileUse(),
              size: "sm",
              variant: "primary",
              disabled: st.saving || st.unavailable,
              onClick: handleUseProfile,
            }),
      ),
    });
  });

  const rerankRow = fieldRow({
    label: m.settingsRerankToggleTitle(),
    interactive: true,
    value: html`<div class="set-ai-stack">
      <div class="set-ai-inline">
        ${toggle({
          checked: rerankEnabled && (!rerankInfo || rerankInstalledAndVerified),
          disabled: st.saving || st.unavailable,
          ariaLabel: m.settingsRerankToggleTitle(),
          onToggle: (next) => {
            const rerankChanges = {
              "services.rerank.provider": "none",
              "services.embedding.rerank_enabled": next,
              "services.embedding.rerank_model": RERANKER_MODEL_ID,
            };
            if (next && !rerankInstalledAndVerified) {
              embeddingDraftStore.update((d) => ({
                ...d,
                consentModalModel: RERANKER_MODEL_ID,
                consentPendingAction: {
                  model: RERANKER_MODEL_ID,
                  applyChanges: rerankChanges,
                  successToast: m.settingsSaved(),
                },
              }));
              onRefresh();
              return;
            }
            void applySettingsChanges(rerankChanges, {
              successToast: m.settingsSaved(),
            });
          },
        })}
        <span class="mono">${RERANKER_MODEL_ID}</span>
        ${rerankInfo?.totalBytes ? badge({ label: formatBytesLocale(rerankInfo.totalBytes, locale) }) : nothing}
        ${renderModelStatusBadge(m, rerankInfo)}
      </div>
      ${renderModelProgressLine(rerankInfo, locale)}
    </div>`,
    description: m.settingsRerankToggleDesc(RERANKER_MODEL_ID),
    actions: renderModelControls(m, RERANKER_MODEL_ID, rerankInfo, onRefresh),
  });

  const librarySemanticRow = fieldRow({
    label: m.settingsLibrarySemanticTitle(),
    interactive: true,
    value: html`<div class="set-ai-inline">
      ${toggle({
        checked: st.librarySemanticEnabled,
        disabled: st.saving || st.unavailable,
        ariaLabel: m.settingsLibrarySemanticTitle(),
        onToggle: (next) => void setLibrarySemanticEnabled(next),
      })}
    </div>`,
    description: m.settingsLibrarySemanticDesc(),
  });

  return section({
    title: m.settingsEmbedProfilesTitle(),
    subtitle: m.settingsEmbedProfilesSub(),
    children: html`<div class="set-ai-stack">
      ${embProvider !== "builtin" && embProvider !== ""
        ? card({
            tone: "subtle",
            padding: "sm",
            children: html`<div class="set-desc">${m.settingsEmbedRemoteNotice(embProvider)}</div>`,
          })
        : nothing}
      ${activeBuiltinMissing && currentActiveSpec
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`<div class="set-ai-banner">
              <span class="set-desc">${m.settingsModelMissingWarning(currentActiveSpec.id)}</span>
            </div>`,
          })
        : nothing}
      ${st.librarySemanticEnabled ? renderReindexBanner(m, st.embeddingIndex) : nothing}
      ${card({
        padding: "md",
        children: propertyList({
          divided: true,
          rows: [librarySemanticRow, ...profileRows, rerankRow],
        }),
      })}
    </div>`,
  });
}

export function renderDownloadConsentModal(
  locale: string,
  onRefresh: () => void = () => {},
): TemplateResult | typeof nothing {
  const draft = embeddingDraftStore.get();
  if (!draft.consentModalModel) return nothing;
  const st = settingsStore.get();
  const { m } = useMessages();
  const targetModel = draft.consentModalModel;
  const pendingAction = draft.consentPendingAction ?? undefined;
  const info = st.models.find((mod) => mod.id === targetModel || mod.profile === targetModel);
  const sizeText = info?.totalBytes ? formatBytesLocale(info.totalBytes, locale) : "";
  const mode = resolveEffectiveNetworkMode(st.privacy);
  const blockedByMode = isOutboundBlockedMode(mode);
  const blockedByFeature = Boolean(st.privacy && !st.privacy.features.embedding);
  const blocked = blockedByMode || blockedByFeature;

  const close = () => {
    embeddingDraftStore.update((d) => ({
      ...d,
      consentModalModel: null,
      consentPendingAction: null,
    }));
    onRefresh();
  };

  return dialog({
    open: true,
    id: "model-download-consent-dialog",
    title: m.settingsModelConsentTitle(),
    closeLabel: m.settingsCancel(),
    size: "sm",
    onClose: close,
    content: html`<div class="set-ai-stack">
      <div class="set-desc">${m.settingsModelConsentDesc(info?.id || targetModel, sizeText)}</div>
      ${blockedByMode
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`<div class="set-desc">${m.settingsModelConsentPrivacyBlocked(formatPrivacyModeLabel(mode, m))}</div>`,
          })
        : blockedByFeature
          ? card({
              tone: "warn",
              padding: "sm",
              children: html`<div class="set-desc">${m.settingsModelConsentFeatureBlocked()}</div>`,
            })
          : nothing}
    </div>`,
    footer: html`<div class="set-ai-inline">
      ${button({
        label: m.settingsCancel(),
        size: "sm",
        variant: "secondary",
        onClick: close,
      })}
      ${blocked
        ? button({
            label: m.settingsLlmOpenPrivacyBtn(),
            size: "sm",
            variant: "primary",
            onClick: () => {
              close();
              navigate({ name: "settings", section: "privacy" });
            },
          })
        : button({
            label: m.settingsModelConsentApproveBtn(),
            size: "sm",
            variant: "primary",
            iconName: "download",
            onClick: () => {
              close();
              void downloadModel(targetModel, true, false, pendingAction);
            },
          })}
    </div>`,
  });
}

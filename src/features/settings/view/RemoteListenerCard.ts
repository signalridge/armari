import { html, nothing, type TemplateResult } from "lit-html";
import { appStore } from "../../../shell/app";
import {
  applySettingsChanges,
  clearRemoteListenerDraftFeedback,
  clearRestartRequiredBanner,
  settingsStore,
} from "../state/settings";
import { badge } from "../../../ui/badge";
import {
  button,
  iconButton,
  textarea,
  textInput,
  toggle,
} from "../../../ui/controls";
import { icon } from "../../../ui/icons";
import { card, section } from "../../../ui/section";
import {
  formatLibraryDisplayName,
  formatPrivacyModeLabel,
  useMessages,
} from "../../../i18n/i18n";
import { remoteDraftStore } from "./remoteDraftStore";

export function syncRemoteListenerDrafts(force = false): void {
  const st = settingsStore.get();
  const draft = remoteDraftStore.get();
  if (!force && (draft.remoteDraftDirty || (st.configRevision && st.configRevision === draft.remoteDraftRevision))) {
    return;
  }
  const items = st.configItems ?? {};
  const proxies = items["remote.trusted_proxies"];
  remoteDraftStore.update((d) => ({
    ...d,
    remoteEnabledDraft: items["remote.enabled"] === true,
    remoteWebUiEnabledDraft: items["remote.web_ui_enabled"] === true,
    remoteAllowDcrDraft: items["remote.allow_dynamic_registration"] === true,
    remoteListenDraft: typeof items["remote.listen"] === "string" ? (items["remote.listen"] as string) : "",
    remotePublicUrlDraft: typeof items["remote.public_url"] === "string" ? (items["remote.public_url"] as string) : "",
    remoteTlsCertDraft: typeof items["remote.tls_cert"] === "string" ? (items["remote.tls_cert"] as string) : "",
    remoteTlsKeyDraft: typeof items["remote.tls_key"] === "string" ? (items["remote.tls_key"] as string) : "",
    remoteTrustedProxiesDraft: Array.isArray(proxies)
      ? proxies.filter((v): v is string => typeof v === "string").join("\n")
      : "",
    remoteDraftRevision: st.configRevision || null,
    remoteDraftDirty: false,
  }));
}

function buildRemoteListenerChanges(canExposePaths: boolean): Record<string, unknown> {
  const draft = remoteDraftStore.get();
  const trustedProxies = draft.remoteTrustedProxiesDraft
    .split(/[\n,]+/)
    .map((s) => s.trim())
    .filter(Boolean);
  const changes: Record<string, unknown> = {
    "remote.enabled": draft.remoteEnabledDraft,
    "remote.web_ui_enabled": draft.remoteWebUiEnabledDraft,
    "remote.allow_dynamic_registration": draft.remoteAllowDcrDraft,
    "remote.listen": draft.remoteListenDraft.trim(),
    "remote.public_url": draft.remotePublicUrlDraft.trim(),
    "remote.trusted_proxies": trustedProxies,
  };
  if (canExposePaths) {
    changes["remote.tls_cert"] = draft.remoteTlsCertDraft.trim();
    changes["remote.tls_key"] = draft.remoteTlsKeyDraft.trim();
  }
  return changes;
}

export function renderRemoteListenerCard(onRefresh: () => void): TemplateResult {
  const app = appStore.get();
  const st = settingsStore.get();
  const { m } = useMessages();
  const libLabel = formatLibraryDisplayName(app.libraryId, m);

  syncRemoteListenerDrafts(false);
  const draft = remoteDraftStore.get();
  const remoteEnabledRaw = st.configItems["remote.enabled"];
  const remoteEnabledKnown = typeof remoteEnabledRaw === "boolean";
  const persistedEnabled = remoteEnabledRaw === true;
  const persistedWebUi = st.configItems["remote.web_ui_enabled"] === true;
  const effectiveMode = st.privacy?.effectiveMode || st.privacy?.libraryNetworkMode || "";
  const remoteSectionError = st.sectionErrors?.remote;
  const listenerActuallyActive =
    remoteEnabledKnown &&
    persistedEnabled &&
    !remoteSectionError &&
    app.headless &&
    effectiveMode !== "" &&
    effectiveMode !== "offline";

  const updateListenerDraft = (
    patch: Partial<typeof draft>,
    refreshView = false,
  ): void => {
    remoteDraftStore.update((d) => ({ ...d, ...patch, remoteDraftDirty: true }));
    clearRemoteListenerDraftFeedback();
    if (refreshView) onRefresh();
  };

  return section({
    title: m.remoteHeadlessSectionTitle(),
    subtitle: m.remoteHeadlessSectionSub(),
    actions: html`<div class="set-cluster set-cluster-wrap">
      ${badge({
        label: app.headless ? m.remoteRuntimeHeadless() : m.remoteRuntimeDesktop(),
        tone: app.headless ? "accent" : "default",
      })}
      ${!remoteEnabledKnown
        ? nothing
        : !persistedEnabled
          ? badge({ label: m.settingsPublishHttpOff() })
          : remoteSectionError
            ? badge({ label: m.settingsPublishHttpOff(), tone: "danger" })
            : listenerActuallyActive
              ? badge({ label: m.settingsPublishHttpOn(), tone: "ok" })
              : badge({ label: m.remoteConfiguredNotListening(), tone: "warn" })}
      ${listenerActuallyActive && persistedWebUi ? badge({ label: "/ui/", tone: "accent" }) : nothing}
    </div>`,
    children: html`
      ${st.restartRequired
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`<div class="set-cluster">
              <span class="grow set-desc">${m.remoteRestartRequiredBanner()}</span>
              ${iconButton({
                iconName: "x",
                ariaLabel: m.dismissBtn(),
                onClick: () => clearRestartRequiredBanner(),
              })}
            </div>`,
          })
        : nothing}

      ${remoteSectionError
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`
              <strong class="set-title">${m.remoteSectionErrorTitle()}</strong>
              <div class="set-desc">${remoteSectionError}</div>
            `,
          })
        : nothing}

      ${effectiveMode === "offline"
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`<div class="set-cluster set-desc">
              ${icon("server-off", 14)}
              <span>${m.remoteOfflineListenerHint()}</span>
            </div>`,
          })
        : nothing}

      ${card({
        padding: "none",
        divided: true,
        children: html`
          <div class="set-entry">
            <div class="set-copy">
              <div class="set-title">${m.remoteRuntimeModeLabel()}</div>
              <div class="set-desc">
                ${m.settingsMcpBoundLib(libLabel)}${effectiveMode ? ` · ${formatPrivacyModeLabel(effectiveMode, m)}` : ""}
              </div>
            </div>
            <div class="set-cluster">
              ${badge({ label: app.headless ? m.remoteRuntimeHeadless() : m.remoteRuntimeDesktop() })}
              ${effectiveMode
                ? badge({
                    label: formatPrivacyModeLabel(effectiveMode, m),
                    tone: effectiveMode === "offline" ? "warn" : "ok",
                  })
                : nothing}
            </div>
          </div>

          <div class="set-entry">
            <div class="set-copy">
              <div class="set-title">${m.remoteListenerEnabledLabel()}</div>
              <div class="set-desc">${m.remoteListenerEnabledDesc()}</div>
            </div>
            ${toggle({
              checked: draft.remoteEnabledDraft,
              disabled: !st.configRevision || st.saving,
              ariaLabel: m.remoteListenerEnabledLabel(),
              onToggle: (next) => updateListenerDraft({ remoteEnabledDraft: next }, true),
            })}
          </div>

          <div class="set-entry">
            <div class="set-copy">
              <div class="set-title">${m.remoteWebUiEnabledLabel()}</div>
              <div class="set-desc">${m.remoteWebUiEnabledDesc()}</div>
            </div>
            ${toggle({
              checked: draft.remoteWebUiEnabledDraft,
              disabled: !st.configRevision || st.saving,
              ariaLabel: m.remoteWebUiEnabledLabel(),
              onToggle: (next) => updateListenerDraft({ remoteWebUiEnabledDraft: next }, true),
            })}
          </div>

          <div class="set-entry" data-testid="remote-allow-dcr">
            <div class="set-copy">
              <div class="set-title">${m.remoteAllowDcrLabel()}</div>
              <div class="set-desc">${m.remoteAllowDcrDesc()}</div>
            </div>
            ${toggle({
              checked: draft.remoteAllowDcrDraft,
              disabled: !st.configRevision || st.saving,
              ariaLabel: m.remoteAllowDcrLabel(),
              onToggle: (next) => updateListenerDraft({ remoteAllowDcrDraft: next }, true),
            })}
          </div>

          <div class="set-entry set-entry-stack">
            <div class="set-form-line">
              <div class="set-col grow">
                <label class="set-desc" title="remote.listen">${m.remoteListenLabel()}</label>
                ${textInput({
                  size: "sm",
                  value: draft.remoteListenDraft,
                  placeholder: m.remoteListenPlaceholder(),
                  ariaLabel: m.remoteListenLabel(),
                  disabled: !st.configRevision || st.saving,
                  onInput: (v) => updateListenerDraft({ remoteListenDraft: v }),
                })}
              </div>
              <div class="set-col grow">
                <label class="set-desc" title="remote.public_url">${m.remotePublicUrlLabel()}</label>
                ${textInput({
                  size: "sm",
                  value: draft.remotePublicUrlDraft,
                  placeholder: m.remotePublicUrlPlaceholder(),
                  ariaLabel: m.remotePublicUrlLabel(),
                  disabled: !st.configRevision || st.saving,
                  onInput: (v) => updateListenerDraft({ remotePublicUrlDraft: v }),
                })}
              </div>
            </div>

            ${app.canExposePaths
              ? html`<div class="set-form-line">
                  <div class="set-col grow">
                    <label class="set-desc" title="remote.tls_cert">${m.remoteTlsCertLabel()}</label>
                    ${textInput({
                      size: "sm",
                      value: draft.remoteTlsCertDraft,
                      placeholder: "/etc/armari/cert.pem",
                      ariaLabel: m.remoteTlsCertLabel(),
                      disabled: !st.configRevision || st.saving,
                      onInput: (v) => updateListenerDraft({ remoteTlsCertDraft: v }),
                    })}
                  </div>
                  <div class="set-col grow">
                    <label class="set-desc" title="remote.tls_key">${m.remoteTlsKeyLabel()}</label>
                    ${textInput({
                      size: "sm",
                      value: draft.remoteTlsKeyDraft,
                      placeholder: "/etc/armari/key.pem",
                      ariaLabel: m.remoteTlsKeyLabel(),
                      disabled: !st.configRevision || st.saving,
                      onInput: (v) => updateListenerDraft({ remoteTlsKeyDraft: v }),
                    })}
                  </div>
                </div>`
              : html`<div class="set-desc">${m.remoteTlsWebRedacted()}</div>`}

            <div class="set-col">
              <label class="set-desc" title="remote.trusted_proxies">${m.remoteTrustedProxiesLabel()}</label>
              ${textarea({
                rows: 2,
                value: draft.remoteTrustedProxiesDraft,
                disabled: !st.configRevision || st.saving,
                placeholder: m.remoteTrustedProxiesPlaceholder(),
                ariaLabel: m.remoteTrustedProxiesLabel(),
                onInput: (val) => updateListenerDraft({ remoteTrustedProxiesDraft: val }),
              })}
            </div>

            ${st.remoteListenerError
              ? card({
                  tone: "danger",
                  padding: "sm",
                  children: html`<div class="set-desc">${st.remoteListenerError}</div>`,
                })
              : nothing}

            ${st.remoteListenerDryRun
              ? card({
                  tone: "warn",
                  padding: "sm",
                  children: html`
                    <strong class="set-title">${m.remoteListenerDryRunTitle()}</strong>
                    ${st.remoteListenerDryRun.changes.map(
                      (c) =>
                        html`<div class="mono set-desc">
                          ${c.target}${c.detail ? ` — ${c.detail}` : ""}
                        </div>`,
                    )}
                  `,
                })
              : nothing}

            <div class="set-cluster set-cluster-end">
              ${draft.remoteDraftDirty
                ? button({
                    label: m.remoteListenerResetBtn(),
                    size: "sm",
                    variant: "ghost",
                    disabled: st.saving,
                    onClick: () => {
                      syncRemoteListenerDrafts(true);
                      clearRemoteListenerDraftFeedback();
                      onRefresh();
                    },
                  })
                : nothing}
              ${button({
                label: m.remoteListenerPreviewBtn(),
                size: "sm",
                variant: "secondary",
                disabled: !st.configRevision || st.saving,
                onClick: async () => {
                  await applySettingsChanges(buildRemoteListenerChanges(app.canExposePaths), {
                    dryRun: true,
                    trackRemoteListener: true,
                  });
                  onRefresh();
                },
              })}
              ${button({
                label: m.remoteListenerSaveBtn(),
                size: "sm",
                variant: "primary",
                disabled: !st.configRevision || st.saving,
                onClick: async () => {
                  const ok = await applySettingsChanges(
                    buildRemoteListenerChanges(app.canExposePaths),
                    {
                      dryRun: false,
                      trackRemoteListener: true,
                      successToast: m.remoteListenerSavedToast(),
                    },
                  );
                  if (ok) {
                    syncRemoteListenerDrafts(true);
                    onRefresh();
                  }
                },
              })}
            </div>
          </div>
        `,
      })}
    `,
  });
}

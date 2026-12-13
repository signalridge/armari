import { html, nothing, type TemplateResult } from "lit-html";
import { settingsStore, toggleCollectionDefaultPrivate, updatePrivacy } from "../state/settings";
import { badge } from "../../../ui/badge";
import { button, textInput, toggle } from "../../../ui/controls";
import { icon } from "../../../ui/icons";
import { card, section } from "../../../ui/section";
import { formatPrivacyModeLabel, useMessages } from "../../../i18n/i18n";
import { derivePrivacyDataFlowRows, isOutboundBlockedMode } from "../settingsPrivacyRules";
import { renderApprovalsSection } from "./SettingsApprovalsSection";
import { registerLibraryScopedReset, registerRouteLeaveReset } from "../../../shell/libraryScope";

let crossrefDraft: string | null = null;

export function resetPrivacySectionDrafts(): void {
  crossrefDraft = null;
}

registerRouteLeaveReset("settings", resetPrivacySectionDrafts);
registerLibraryScopedReset(resetPrivacySectionDrafts);

export function renderPrivacySection(onRefresh?: () => void): TemplateResult {
  const st = settingsStore.get();
  const { m } = useMessages();

  const effectiveMode = st.privacy?.effectiveMode;
  const currentModeLabel = effectiveMode ? formatPrivacyModeLabel(effectiveMode, m) : "";
  const modes: Array<{ key: string; title: string; desc: string }> = [
    { key: "offline", title: m.outboundOffline(), desc: m.onboardingModeOfflineDesc() },
    { key: "no_upstream", title: m.outboundNoUpstream(), desc: m.settingsOutboundNoUpstreamDesc() },
    { key: "identifiers_only", title: m.outboundIdentifiers(), desc: m.onboardingModeIdentifierDesc() },
    { key: "identifiers_and_title", title: m.outboundIdentifiersAndTitle(), desc: m.onboardingModeBothDesc() },
  ];

  const features = st.privacy?.features;
  // Offline and no_upstream both map to the backend's offline policy (wire/privacy.go toPrivacyNetworkMode):
  // no third-party request goes out whatever the internet-facing switches say (spec 13.3). Those four are
  // shown suspended so "ON" next to "Offline" is not read as a contradiction; stored choices are kept.
  // Parse, embedding and LLM stay live: loopback services still work offline (privacy.Policy.Check).
  const flowsSuspended = effectiveMode !== undefined && isOutboundBlockedMode(effectiveMode);
  const internetOnlyFlows = new Set(["scrapeIdentifier", "scrapeTitle", "downloadPdf"]);
  // The update-check switch is hidden until an update checker exists (nothing reads privacy.update_check).
  const flowSwitches: Array<{
    key: "scrapeIdentifier" | "scrapeTitle" | "downloadPdf" | "layoutParse" | "embedding" | "extract";
    label: string;
    checked: boolean;
  }> = [
    { key: "scrapeIdentifier", label: m.settingsFlowScrapeIdTitle(), checked: Boolean(features?.scrapeIdentifier) },
    { key: "scrapeTitle", label: m.settingsFlowScrapeTitleTitle(), checked: Boolean(features?.scrapeTitle) },
    { key: "downloadPdf", label: m.settingsFlowFetchPdfTitle(), checked: Boolean(features?.downloadPdf) },
    { key: "layoutParse", label: m.settingsFlowParseLayoutTitle(), checked: Boolean(features?.layoutParse) },
    { key: "embedding", label: m.settingsFlowEmbeddingTitle(), checked: Boolean(features?.embedding) },
    { key: "extract", label: m.settingsFlowExtractionTitle(), checked: Boolean(features?.extract) },
  ];

  const mailtoCurrent = String(st.configItems["privacy.crossref_mailto"] ?? "");
  const mailtoValue = crossrefDraft ?? mailtoCurrent;
  const mcpHttpOn = st.configItems["mcp.http_enabled"] === true;

  const dataflowRows = derivePrivacyDataFlowRows({
    privacy: st.privacy,
    services: st.services,
    approvals: st.approvals,
    configItems: st.configItems,
    m,
  });

  return html`
    ${section({
      title: m.settingsOutboundTitle(),
      subtitle: m.settingsOutboundSub(),
      actions: effectiveMode
        ? badge({
            label: m.settingsCurrentMode(currentModeLabel),
            tone: "accent",
          })
        : nothing,
      children: card({
        padding: "none",
        divided: true,
        children: html`
          <div class="set-entry set-entry-stack">
            <div class="set-mode-grid">
              ${modes.map(
                (item) => html`<button
                  type="button"
                  class="mode-card ${effectiveMode === item.key ? "active" : ""}"
                  ?disabled=${!st.privacy}
                  @click=${() => void updatePrivacy({ libraryNetworkMode: item.key })}
                >
                  <strong>
                    <span>${item.title}</span>
                    ${effectiveMode === item.key ? icon("check", 12) : nothing}
                  </strong>
                  <span>${item.desc}</span>
                </button>`,
              )}
            </div>
          </div>

          <div class="set-entry set-entry-stack">
            <div class="set-title">${m.settingsOutboundFlowsTitle()}</div>
            ${flowsSuspended
              ? html`<div class="set-desc set-flows-note" id="privacy-flows-suspended" data-testid="privacy-flows-suspended">
                  ${icon("shield", 14)}
                  <span>${m.settingsOutboundFlowsSuspended()}</span>
                </div>`
              : nothing}
            <div class="set-switch-grid">
              ${flowSwitches.map(
                (sw) => {
                  const suspended = flowsSuspended && internetOnlyFlows.has(sw.key);
                  return html`<div class="mcp-cell ${sw.checked ? "on" : ""} ${suspended ? "is-suspended" : ""}">
                  <span class="grow set-cell-label">${sw.label}</span>
                  ${toggle({
                    checked: sw.checked,
                    disabled: !st.privacy || suspended,
                    ariaLabel: sw.label,
                    ariaDescribedBy: suspended ? "privacy-flows-suspended" : undefined,
                    onToggle: (next) => void updatePrivacy({ [sw.key]: next }),
                  })}
                </div>`;
                },
              )}
            </div>
          </div>

          <div class="set-entry">
            <div class="set-copy">
              <div class="set-title">${m.settingsCrossrefTitle()}</div>
              <div class="set-desc">${m.settingsCrossrefMailtoDesc()}</div>
            </div>
            <div class="set-cluster set-mailto-box">
              ${textInput({
                type: "text",
                size: "sm",
                value: mailtoValue,
                placeholder: "name@institution.edu",
                ariaLabel: m.settingsCrossrefTitle(),
                onInput: (val) => {
                  crossrefDraft = val;
                },
              })}
              ${button({
                label: m.settingsSaveBtn(),
                size: "sm",
                variant: "secondary",
                disabled: !st.privacy,
                onClick: async () => {
                  if (await updatePrivacy({ crossrefMailto: mailtoValue.trim() })) {
                    crossrefDraft = null;
                  }
                },
              })}
            </div>
          </div>
        `,
      }),
    })}

    ${section({
      title: m.settingsDefaultPrivateFoldersTitle(),
      subtitle: m.settingsDefaultPrivateFoldersDesc(),
      children: card({
        padding: "none",
        divided: true,
        children:
          st.collections.length === 0
            ? html`<div class="set-entry"><span class="muted set-desc">${m.settingsFoldersEmpty()}</span></div>`
            : st.collections.map(
                (col) => html`<div class="set-entry">
                  <div class="set-copy">
                    <div class="set-title">${col.name}</div>
                    <div class="set-desc">${m.settingsDefaultPrivateToggle()}</div>
                  </div>
                  ${toggle({
                    checked: Boolean(col.defaultPrivate),
                    disabled: st.saving,
                    ariaLabel: `${col.name}: ${m.settingsDefaultPrivateToggle()}`,
                    onToggle: (next) => void toggleCollectionDefaultPrivate(col.id, col.revision, next),
                  })}
                </div>`,
              ),
      }),
    })}

    ${section({
      title: m.settingsDataflowTableTitle(),
      children: card({
        padding: "none",
        children: html`<div class="set-table-wrap">
          <table class="set-table">
            <thead>
              <tr>
                <th>${m.settingsDataflowColFeature()}</th>
                <th>${m.settingsDataflowColTarget()}</th>
                <th>${m.settingsDataflowColPayload()}</th>
                <th>${m.settingsDataflowColStatus()}</th>
              </tr>
            </thead>
            <tbody>
              ${dataflowRows.map(
                (entry) => html`<tr>
                  <td class="set-table-feature">${entry.feature}</td>
                  <td>${entry.target}</td>
                  <td>${entry.payload}</td>
                  <td>${badge({ label: entry.status })}</td>
                </tr>`,
              )}
            </tbody>
          </table>
        </div>`,
      }),
    })}

    ${renderApprovalsSection(onRefresh)}
  `;
}

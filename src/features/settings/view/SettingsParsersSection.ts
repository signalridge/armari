import { html, nothing, type TemplateResult } from "lit-html";
import { appStore } from "../../../shell/app";
import { probeServices, settingsStore } from "../state/settings";
import { badge } from "../../../ui/badge";
import { button } from "../../../ui/controls";
import { fieldRow, propertyList } from "../../../ui/propertyList";
import { card, section } from "../../../ui/section";
import { formatServiceKindLabel, useMessages } from "../../../i18n/i18n";
import { deriveServiceBadges } from "../settingsPrivacyRules";
import { formatServiceProviderMeta } from "./settingsServiceLabels";
import { renderParseDockerSection } from "./SettingsParseDockerSection";
import { renderMineruSection, resetMineruDrafts } from "./SettingsMineruSection";
import { renderPaddleocrSection, resetPaddleocrDrafts } from "./SettingsPaddleocrSection";
import { registerLibraryScopedReset, registerRouteLeaveReset } from "../../../shell/libraryScope";
import { formatCapabilities } from "./parserCapabilities";
import { renderParseConcurrencySection } from "./SettingsParseConcurrency";
import {
  renderDownloadConsentModal,
  renderEmbeddingSection,
  resetEmbeddingSectionDrafts,
} from "./SettingsEmbeddingSection";
import { renderLlmSection, resetLlmSectionDrafts } from "./SettingsLlmSection";

/**
 * Resets module-level draft and credential state (used on navigation away from Settings and in unit tests).
 */
export function resetParsersSectionDrafts(): void {
  resetEmbeddingSectionDrafts();
  resetLlmSectionDrafts();
  resetMineruDrafts();
  resetPaddleocrDrafts();
}

registerRouteLeaveReset("settings", resetParsersSectionDrafts);
registerLibraryScopedReset(resetParsersSectionDrafts);

function renderConfiguredServicesSection(): TemplateResult {
  const st = settingsStore.get();
  const { m } = useMessages();

  return section({
    title: m.settingsConfiguredServicesTitle(),
    actions: button({
      label: m.settingsProbeBtn(),
      size: "sm",
      variant: "secondary",
      iconName: "refresh-cw",
      disabled: st.unavailable,
      onClick: () => void probeServices(),
    }),
    children: card({
      padding: "md",
      children:
        st.services.length === 0
          ? html`<div class="set-desc">${m.settingsServicesEmpty()}</div>`
          : propertyList({
              divided: true,
              rows: st.services.map((svc) => {
                const probe = st.serviceStatuses.find((p) => p.service === svc.name);
                const kindLabel = formatServiceKindLabel(svc.kind, m);
                const sameAsKind =
                  svc.name.trim().toLowerCase() === (svc.kind ?? "").trim().toLowerCase() ||
                  svc.name.trim().toLowerCase() === kindLabel.trim().toLowerCase();
                const badges = deriveServiceBadges(svc, {
                  probe,
                  privacy: st.privacy,
                  approvals: st.approvals,
                  models: st.models,
                  m,
                });
                const caps = svc.kind === "parser" && svc.enabled ? probe?.capabilities : undefined;
                return fieldRow({
                  label: sameAsKind ? kindLabel : `${svc.name} (${kindLabel})`,
                  value: formatServiceProviderMeta(m, svc),
                  description: caps && (caps.provides ?? []).length
                    ? `${m.settingsParserProvidesLabel()}: ${formatCapabilities(m, caps)}`
                    : undefined,
                  mono: true,
                  actions: html`<div class="set-ai-inline">
                    ${badges.localityBadge ? badge(badges.localityBadge) : nothing}
                    ${badge(badges.statusBadge)}
                  </div>`,
                });
              }),
            }),
    }),
  });
}

export function renderParsersSection(onRefresh: () => void = () => {}): TemplateResult {
  const locale = appStore.get().locale;
  return html`<div class="set-ai-stack">
    ${renderEmbeddingSection(locale, onRefresh)}
    ${renderLlmSection(onRefresh)}
    ${renderMineruSection(onRefresh)}
    ${renderPaddleocrSection(onRefresh)}
    ${renderParseConcurrencySection()}
    ${renderParseDockerSection(onRefresh)}
    ${renderConfiguredServicesSection()}
    ${renderDownloadConsentModal(locale, onRefresh)}
  </div>`;
}

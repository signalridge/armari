import { html, nothing, type TemplateResult } from "lit-html";
import {
  DEFAULT_LICENSE,
  DEFAULT_SOURCE_URL,
  appStore,
  closeNoticesDialog,
  openNoticesDialog,
} from "../../../shell/app";
import { settingsStore } from "../state/settings";
import { badge } from "../../../ui/badge";
import { button } from "../../../ui/controls";
import { dialog } from "../../../ui/dialog";
import { card, section } from "../../../ui/section";
import { useMessages } from "../../../i18n/i18n";

export function resolveEffectiveSourceUrl(): string {
  const app = appStore.get();
  const st = settingsStore.get();
  const rawCfg = st.configItems["runtime.source_url"];
  if (typeof rawCfg === "string" && rawCfg.trim() !== "") {
    return rawCfg.trim();
  }
  return app.sourceUrl || DEFAULT_SOURCE_URL;
}

export function renderLicensesSection(): TemplateResult {
  const app = appStore.get();
  const { m } = useMessages();
  const sourceUrl = resolveEffectiveSourceUrl();
  const versionLabel = app.version ? `armari v${app.version}` : "armari";

  return section({
    title: m.settingsLicensesTitle(),
    children: card({
      padding: "none",
      divided: true,
      children: html`
        <div class="set-entry">
          <div class="set-copy">
            <div class="set-title">${versionLabel}</div>
            <div class="set-desc">${m.aboutFreeSoftwareDesc()}</div>
            <div class="set-cluster set-links-bar">
              <a
                class="set-inline-link"
                href=${sourceUrl}
                target="_blank"
                rel="noopener noreferrer"
              >${m.aboutSourceCode()}</a>
              ${button({
                label: m.aboutThirdPartyNotices(),
                variant: "ghost",
                size: "sm",
                onClick: () => void openNoticesDialog(),
              })}
            </div>
          </div>
          ${badge({ label: app.license || DEFAULT_LICENSE })}
        </div>
        <div class="set-entry">
          <div class="set-copy">
            <div class="set-title">${m.aboutCslTitle()}</div>
            <div class="set-desc">${m.cslLicenseAttribution()}</div>
          </div>
          ${badge({ label: "CC BY-SA 3.0" })}
        </div>
      `,
    }),
  });
}

export function renderNoticesDialog(): TemplateResult | typeof nothing {
  const app = appStore.get();
  if (!app.noticesOpen) return nothing;
  const { m } = useMessages();
  const sourceUrl = resolveEffectiveSourceUrl();

  return dialog({
    open: true,
    size: "lg",
    title: m.aboutThirdPartyNotices(),
    description: m.aboutFreeSoftwareDesc(),
    closeLabel: m.dismissBtn(),
    onClose: () => closeNoticesDialog(),
    content: html`
      <div class="set-cluster set-notices-meta">
        <a
          class="set-inline-link"
          href=${sourceUrl}
          target="_blank"
          rel="noopener noreferrer"
        >${m.aboutSourceCode()}</a>
      </div>
      <pre class="set-notices-pre">${app.noticesLoading ? m.backendLoading() : app.noticesText}</pre>
    `,
    footer: button({
      label: m.dismissBtn(),
      variant: "secondary",
      dialogFocus: true,
      onClick: () => closeNoticesDialog(),
    }),
  });
}

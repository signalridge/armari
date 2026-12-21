import { html, nothing, type TemplateResult } from "lit-html";

export interface SettingRowProps {
  /** Omit when the surrounding section heading already names the row. */
  title?: string | TemplateResult;
  description?: string;
  /** Extra classes on the description line (monospace, truncation). */
  descriptionClass?: string;
  control: TemplateResult;
}

/** One settings row: title and description on the left, its control on the right. */
export function settingRow(p: SettingRowProps): TemplateResult {
  return html`<div class="set-entry">
    <div class="set-copy">
      ${p.title ? html`<div class="set-title">${p.title}</div>` : nothing}
      ${p.description
        ? html`<div class="set-desc ${p.descriptionClass ?? ""}" title=${p.descriptionClass ? p.description : nothing}>
            ${p.description}
          </div>`
        : nothing}
    </div>
    ${p.control}
  </div>`;
}

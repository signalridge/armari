import { html, nothing, type TemplateResult } from "lit-html";
import "./exportDialog.css";
import { isDesktopHost, pickLocalFilesHost } from "../../../api/host";
import { appStore, showToast } from "../../../shell/app";
import {
  addExportStyle,
  closeExportDialog,
  copyExportHtml,
  copyExportText,
  downloadExportOutput,
  exportStore,
  refreshExportPreview,
  removeExportStyle,
  setExportBibFormat,
  setExportCSLLocale,
  setExportCSLMode,
  setExportCSLStyle,
  setExportScopeKind,
  setExportTab,
  type ExportBibFormat,
  type ExportCSLMode,
  type ExportScopeKind,
} from "../state/export";
import { badge } from "../../../ui/badge";
import { button, segmentedControl } from "../../../ui/controls";
import { dialog } from "../../../ui/dialog";
import { icon } from "../../../ui/icons";
import { select } from "../../../ui/select";
import { useMessages } from "../../../i18n/i18n";

type InlineSegment = {
  text: string;
  italic?: boolean;
  bold?: boolean;
  sup?: boolean;
  sub?: boolean;
  smallCaps?: boolean;
  underline?: boolean;
};

function decodeBasicHtmlEntities(raw: string): string {
  return raw
    .replaceAll("&lt;", "<")
    .replaceAll("&gt;", ">")
    .replaceAll("&quot;", '"')
    .replaceAll("&#39;", "'")
    .replaceAll("&#34;", '"')
    .replaceAll("&amp;", "&");
}

/**
 * Safely parses the restricted inline HTML emitted by the Go CSL engine
 * (`<i>`, `<b>`, `<sup>`, `<sub>`, `<span style="font-variant:small-caps;">`,
 * `<span style="text-decoration:underline;">`) into lit-html text and element
 * nodes without ever using unsafeHTML/innerHTML.
 */
export function parseSafeCslInline(rawHtml: string): InlineSegment[] {
  const out: InlineSegment[] = [];
  const tagRe = /<(\/?)(i|b|sup|sub|span|div)(?:\s+[^>]*)?>/gi;
  let italic = 0;
  let bold = 0;
  let sup = 0;
  let sub = 0;
  let smallCaps = 0;
  let underline = 0;
  const spanStack: Array<"small-caps" | "underline" | "other"> = [];
  const divStack: Array<"left-margin" | "other"> = [];
  let cursor = 0;

  let match: RegExpExecArray | null;
  while ((match = tagRe.exec(rawHtml)) !== null) {
    if (match.index > cursor) {
      const chunk = decodeBasicHtmlEntities(rawHtml.slice(cursor, match.index));
      if (chunk) {
        out.push({
          text: chunk,
          italic: italic > 0,
          bold: bold > 0,
          sup: sup > 0,
          sub: sub > 0,
          smallCaps: smallCaps > 0,
          underline: underline > 0,
        });
      }
    }
    const closing = match[1] === "/";
    const tag = (match[2] ?? "").toLowerCase();
    const delta = closing ? -1 : 1;
    if (tag === "i") italic = Math.max(0, italic + delta);
    else if (tag === "b") bold = Math.max(0, bold + delta);
    else if (tag === "sup") sup = Math.max(0, sup + delta);
    else if (tag === "sub") sub = Math.max(0, sub + delta);
    else if (tag === "span") {
      if (closing) {
        const popped = spanStack.pop();
        if (popped === "small-caps") smallCaps = Math.max(0, smallCaps - 1);
        else if (popped === "underline") underline = Math.max(0, underline - 1);
      } else if (match[0].includes("small-caps")) {
        smallCaps += 1;
        spanStack.push("small-caps");
      } else if (match[0].includes("underline")) {
        underline += 1;
        spanStack.push("underline");
      } else {
        spanStack.push("other");
      }
    } else if (tag === "div") {
      if (closing) {
        const popped = divStack.pop();
        if (popped === "left-margin" && out.length > 0 && !/\s$/.test(out[out.length - 1]!.text)) {
          out.push({ text: " " });
        }
      } else if (match[0].includes("csl-left-margin")) {
        divStack.push("left-margin");
      } else {
        divStack.push("other");
      }
    }
    cursor = tagRe.lastIndex;
  }

  if (cursor < rawHtml.length) {
    const tail = decodeBasicHtmlEntities(rawHtml.slice(cursor));
    if (tail) {
      out.push({
        text: tail,
        italic: italic > 0,
        bold: bold > 0,
        sup: sup > 0,
        sub: sub > 0,
        smallCaps: smallCaps > 0,
        underline: underline > 0,
      });
    }
  }
  return out;
}

function renderInlineSegment(seg: InlineSegment): TemplateResult | string {
  let node: TemplateResult | string = seg.text;
  if (seg.underline) {
    node = html`<span style="text-decoration:underline">${node}</span>`;
  }
  if (seg.smallCaps) {
    node = html`<span style="font-variant:small-caps">${node}</span>`;
  }
  if (seg.bold) {
    node = html`<strong>${node}</strong>`;
  }
  if (seg.italic) {
    node = html`<em>${node}</em>`;
  }
  if (seg.sup) {
    node = html`<sup>${node}</sup>`;
  }
  if (seg.sub) {
    node = html`<sub>${node}</sub>`;
  }
  return node;
}

function extractCslEntries(rawHtml: string): string[] {
  const entries: string[] = [];
  const divTagRe = /<(\/?)div\b[^>]*>/gi;
  let depth = 0;
  let entryStart = -1;
  let match: RegExpExecArray | null;
  while ((match = divTagRe.exec(rawHtml)) !== null) {
    const closing = match[1] === "/";
    if (!closing) {
      if (depth === 0 && /\bclass=["'][^"']*\bcsl-entry\b/i.test(match[0])) {
        depth = 1;
        entryStart = divTagRe.lastIndex;
      } else if (depth > 0) {
        depth += 1;
      }
    } else if (depth > 0) {
      depth -= 1;
      if (depth === 0 && entryStart >= 0) {
        entries.push(rawHtml.slice(entryStart, match.index));
        entryStart = -1;
      }
    }
  }
  return entries;
}

function renderFormattedEntries(rawHtml: string, fallbackText: string): TemplateResult {
  const entries = extractCslEntries(rawHtml);
  if (entries.length > 0) {
    return html`<div class="csl-preview-box">
      ${entries.map(
        (entry) => html`<p class="csl-preview-entry">
          ${parseSafeCslInline(entry).map((seg) => renderInlineSegment(seg))}
        </p>`,
      )}
    </div>`;
  }
  if (rawHtml.trim()) {
    return html`<p class="csl-preview-entry">
      ${parseSafeCslInline(rawHtml).map((seg) => renderInlineSegment(seg))}
    </p>`;
  }
  return html`<p class="csl-preview-entry">${fallbackText}</p>`;
}

export function renderExportDialog(): TemplateResult | typeof nothing {
  const st = exportStore.get();
  if (!st.open) return nothing;
  const { m } = useMessages();

  const hasSelected = st.selectedIds.length > 0 || Boolean(st.paperId);
  const scopeOptions: Array<{ value: ExportScopeKind; label: string }> = [
    ...(hasSelected ? [{ value: "selected" as const, label: m.exportScopeSelected() }] : []),
    { value: "currentView", label: m.exportScopeCurrentView() },
    { value: "all", label: m.exportScopeAll() },
  ];

  const bibFormatOptions: Array<{ value: ExportBibFormat; label: string }> = [
    { value: "bibtex", label: "BibTeX" },
    { value: "biblatex", label: "BibLaTeX" },
    { value: "ris", label: "RIS" },
    { value: "csl-json", label: "CSL-JSON" },
  ];

  const modeOptions: Array<{ value: ExportCSLMode; label: string }> = [
    { value: "bibliography", label: m.exportModeBibliography() },
    { value: "citation", label: m.exportModeCitation() },
  ];

  const hasContent = st.text.trim().length > 0;

  const title = html`<span class="dlg-inline">
    <span>${m.exportDialogTitle()}</span>
    ${!st.loading && !st.error && st.count > 0
      ? badge({ label: m.exportCountSummary(st.count), tone: "accent" })
      : nothing}
  </span>`;

  const content = html`<div class="dlg-stack">
    ${segmentedControl({
      ariaLabel: m.exportDialogTitle(),
      size: "sm",
      value: st.tab,
      options: [
        { value: "formatted", label: m.exportTabFormatted() },
        { value: "bibliography", label: m.exportTabBibliography() },
      ],
      onChange: (next) => setExportTab(next),
    })}

    <div class="export-control-grid">
      <div class="dlg-slot">
        <span class="dlg-label">${m.exportScopeLabel()}</span>
        ${select({
          size: "sm",
          ariaLabel: m.exportScopeLabel(),
          dialogFocus: true,
          value: st.scopeKind,
          options: scopeOptions,
          onChange: (next) => setExportScopeKind(next),
        })}
      </div>

      ${st.tab === "bibliography"
        ? html`<div class="dlg-slot">
            <span class="dlg-label">${m.exportFormatLabel()}</span>
            ${select({
              size: "sm",
              ariaLabel: m.exportFormatLabel(),
              value: st.bibFormat,
              options: bibFormatOptions,
              onChange: (next) => setExportBibFormat(next),
            })}
          </div>`
        : html`<div class="dlg-slot">
              <span class="dlg-label">${m.exportStyleLabel()}</span>
              ${select({
                size: "sm",
                ariaLabel: m.exportStyleLabel(),
                value: st.cslStyle,
                options: st.styles.map((s) => ({ value: s.id, label: s.title })),
                onChange: (next) => setExportCSLStyle(next),
              })}
              ${appStore.get().canExposePaths && isDesktopHost()
                ? html`<div class="dlg-inline">
                    ${button({
                      label: m.exportStyleAddBtn(),
                      size: "xs",
                      variant: "ghost",
                      onClick: async () => {
                        const path = (await pickLocalFilesHost())[0];
                        if (!path) return;
                        if (/\.csl$/i.test(path)) await addExportStyle(path);
                        else showToast(m.exportStyleNotCslToast(), "warn");
                      },
                    })}
                    ${st.styles.some((s) => s.id === st.cslStyle && s.userAdded)
                      ? button({
                          label: m.exportStyleRemoveBtn(),
                          size: "xs",
                          variant: "ghost",
                          onClick: () => void removeExportStyle(st.cslStyle),
                        })
                      : nothing}
                  </div>`
                : nothing}
            </div>
            <div class="dlg-slot">
              <span class="dlg-label">${m.exportLocaleLabel()}</span>
              ${select({
                size: "sm",
                ariaLabel: m.exportLocaleLabel(),
                value: st.cslLocale,
                options: [
                  { value: "", label: m.exportLocaleDefault() },
                  ...st.locales.map((loc) => ({ value: loc, label: loc })),
                ],
                onChange: (next) => setExportCSLLocale(next),
              })}
            </div>
            <div class="dlg-slot">
              <span class="dlg-label">${m.exportModeLabel()}</span>
              ${select({
                size: "sm",
                ariaLabel: m.exportModeLabel(),
                value: st.cslMode,
                options: modeOptions,
                onChange: (next) => setExportCSLMode(next),
              })}
            </div>`}
    </div>

    <div class="export-preview-box">
      ${st.loading
        ? html`<div class="dlg-note">${m.backendLoading()}</div>`
        : st.error
          ? html`<div class="dlg-inline">
              ${icon("circle-x", 14)}
              <span class="grow dlg-error">${st.error}</span>
              ${button({
                label: m.retryBtn(),
                size: "sm",
                variant: "secondary",
                onClick: () => void refreshExportPreview(),
              })}
            </div>`
          : !hasContent
            ? html`<div class="dlg-note">${m.exportPreviewEmpty()}</div>`
            : st.tab === "formatted"
              ? renderFormattedEntries(st.html, st.text)
              : html`<pre class="export-code-pre mono">${st.text}</pre>`}
    </div>

    ${st.tab === "formatted"
      ? html`<div class="export-license-note">${m.cslLicenseAttribution()}</div>`
      : nothing}
  </div>`;

  const footer = html`
    ${button({
      label: m.exportDownloadFile(),
      size: "sm",
      variant: "secondary",
      iconName: "download",
      disabled: st.loading || !hasContent,
      onClick: () => downloadExportOutput(),
    })}
    <span class="grow"></span>
    ${st.tab === "formatted"
      ? button({
          label: m.exportCopyHtml(),
          size: "sm",
          variant: "secondary",
          iconName: "copy",
          disabled: st.loading || !st.html.trim(),
          onClick: () => void copyExportHtml(),
        })
      : nothing}
    ${button({
      label: m.exportCopyText(),
      size: "sm",
      variant: "primary",
      iconName: "copy",
      disabled: st.loading || !hasContent,
      onClick: () => void copyExportText(),
    })}
  `;

  return dialog({
    open: true,
    title,
    ariaLabel: m.exportDialogTitle(),
    closeLabel: m.dismissBtn(),
    size: "lg",
    onClose: () => closeExportDialog(),
    content,
    footer,
  });
}

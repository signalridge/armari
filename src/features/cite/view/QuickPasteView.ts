import { html, nothing, type TemplateResult } from "lit-html";
import { hideQuickPasteHost } from "../../../api/host";
import { appStore, closeQuickPasteModal } from "../../../shell/app";
import {
  copyQuickPasteItem,
  importIdentifierFromQuickPaste,
  loadQuickPasteStyles,
  moveQuickPasteSelection,
  quickPasteStore,
  searchQuickPaste,
  setQuickPasteFormatStyle,
  setQuickPasteKeyFormat,
  setQuickPasteQuery,
  type QuickPasteCopyMode,
} from "../state/quickPaste";
import { CITATION_KEY_FORMATS, formatCitationKey } from "../state/keyFormat";
import { badge, keycap } from "../../../ui/badge";
import { button } from "../../../ui/controls";
import { dialog } from "../../../ui/dialog";
import { icon } from "../../../ui/icons";
import { listItem } from "../../../ui/list";
import { sanitizePaperText } from "../../../ui/sanitizer";
import { select } from "../../../ui/select";
import { formatCreatorName } from "../../../ui/creators";
import { useMessages } from "../../../i18n/i18n";
import { formatVenueBadge } from "../../../ui/venue";

let qpSearchTimer: ReturnType<typeof setTimeout> | null = null;

export function focusQuickPasteInput(): void {
  void loadQuickPasteStyles();
  if (typeof document === "undefined") return;
  queueMicrotask(() => {
    const el = document.querySelector<HTMLInputElement>(".qp-input");
    if (el) {
      el.focus();
      el.select();
    }
  });
}

function scheduleQuickPasteSearch(query: string): void {
  if (qpSearchTimer) clearTimeout(qpSearchTimer);
  qpSearchTimer = setTimeout(() => {
    void searchQuickPaste(query);
  }, 90);
}

function resolveEnterCopyMode(e: KeyboardEvent): QuickPasteCopyMode {
  if (e.metaKey || e.ctrlKey) return "bibtex";
  if (e.shiftKey || e.altKey) return "formatted";
  return "key";
}

function dismissQuickPaste(standalone: boolean): void {
  if (standalone) {
    void hideQuickPasteHost();
  } else {
    closeQuickPasteModal();
  }
}

function renderQuickPasteSearchBar(standalone: boolean): TemplateResult {
  const qp = quickPasteStore.get();
  const { m } = useMessages();
  const totalCount = qp.items.length + (qp.detectedIdentifier ? 1 : 0);
  const clampedActive =
    totalCount > 0 ? Math.max(0, Math.min(qp.activeIndex, totalCount - 1)) : 0;
  const activeDomId =
    totalCount === 0
      ? undefined
      : clampedActive < qp.items.length
        ? `qp-row-${clampedActive}`
        : "ui-list-item-qp-detected-id";

  return html`<div class="ui-search pal-search-wrap">
    <span class="ui-search-ic" aria-hidden="true">${icon("quote", 16)}</span>
    <input
      type="text"
      class="ui-search-input pal-input qp-input"
      data-dialog-focus
      role="combobox"
      aria-autocomplete="list"
      aria-expanded=${totalCount > 0 ? "true" : "false"}
      aria-controls="qp-results"
      aria-activedescendant=${activeDomId ?? nothing}
      aria-label=${m.quickPasteSearchPlaceholder()}
      .value=${qp.query}
      placeholder=${m.quickPasteSearchPlaceholder()}
      @input=${(e: InputEvent) => {
        const val = (e.target as HTMLInputElement).value;
        setQuickPasteQuery(val);
        scheduleQuickPasteSearch(val);
      }}
      @keydown=${(e: KeyboardEvent) => {
        if (e.isComposing || e.keyCode === 229) {
          return;
        }
        if (e.key === "ArrowDown") {
          e.preventDefault();
          e.stopPropagation();
          moveQuickPasteSelection(1);
        } else if (e.key === "ArrowUp") {
          e.preventDefault();
          e.stopPropagation();
          moveQuickPasteSelection(-1);
        } else if (e.key === "Enter") {
          e.preventDefault();
          e.stopPropagation();
          if (clampedActive < qp.items.length) {
            const chosen = qp.items[clampedActive];
            if (chosen) {
              const mode = resolveEnterCopyMode(e);
              void copyQuickPasteItem(chosen, mode, { hideAfterCopy: true });
            }
          } else if (qp.detectedIdentifier) {
            void importIdentifierFromQuickPaste(qp.detectedIdentifier, { hideAfterImport: standalone });
          }
        } else if (e.key === "Escape") {
          e.preventDefault();
          e.stopPropagation();
          dismissQuickPaste(standalone);
        }
      }}
    />
    ${qp.loading ? html`<span class="dlg-note">…</span>` : nothing}
    ${keycap({ keys: m.keyEscape() })}
  </div>`;
}

function renderQuickPasteResults(standalone: boolean): TemplateResult {
  const qp = quickPasteStore.get();
  const { m } = useMessages();
  const totalCount = qp.items.length + (qp.detectedIdentifier ? 1 : 0);
  const clampedActive =
    totalCount > 0 ? Math.max(0, Math.min(qp.activeIndex, totalCount - 1)) : 0;

  return html`<div class="ui-list ui-list-compact pal-results" id="qp-results" role="listbox" aria-label=${m.quickPasteTitle()}>
    ${qp.error ? html`<div class="dlg-error">${qp.error}</div>` : nothing}

    ${qp.items.map((item, idx) => {
      const active = idx === clampedActive;
      const cleanTitle = sanitizePaperText(item.title);
      const authors = item.authors
        .slice(0, 2)
        .map((raw) => formatCreatorName({ literal: raw }))
        .filter(Boolean)
        .join(", ");
      const venueYear = formatVenueBadge(item.venue, undefined, item.year).text;
      const meta = [authors, venueYear].filter(Boolean).join(" · ");
      return html`<div
        id=${`qp-row-${idx}`}
        class="ui-list-item is-interactive qp-row ${active ? "is-selected" : ""}"
        role="option"
        aria-selected=${active ? "true" : "false"}
        @click=${() => void copyQuickPasteItem(item, "key", { hideAfterCopy: true })}
      >
        <span class="ui-list-leading">${icon("file-text", 16)}</span>
        <div class="ui-list-content">
          <div class="ui-list-title ui-truncate ui-truncate-clamp ui-truncate-2" title=${cleanTitle}>${cleanTitle}</div>
          ${meta
            ? html`<div class="ui-list-subtitle ui-truncate ui-truncate-1" title=${meta}>${meta}</div>`
            : nothing}
        </div>
        <div class="ui-list-trailing" @click=${(e: Event) => e.stopPropagation()}>
          ${item.citationKey
            ? html`<span data-allow-hash="true">
                ${badge({ label: item.citationKey, tone: "accent", className: "mono" })}
              </span>`
            : nothing}
          ${button({
            label: m.quickPasteCopyKey(),
            size: "xs",
            variant: "ghost",
            onClick: () => void copyQuickPasteItem(item, "key", { hideAfterCopy: true }),
          })}
          ${button({
            label: m.quickPasteCopyBibtex(),
            size: "xs",
            variant: "ghost",
            onClick: () => void copyQuickPasteItem(item, "bibtex", { hideAfterCopy: true }),
          })}
          ${button({
            label: m.quickPasteCopyFormatted(),
            size: "xs",
            variant: "ghost",
            onClick: () => void copyQuickPasteItem(item, "formatted", { hideAfterCopy: true }),
          })}
        </div>
      </div>`;
    })}

    ${qp.detectedIdentifier
      ? listItem({
          id: "qp-detected-id",
          role: "option",
          selected: clampedActive === qp.items.length,
          className: "qp-row",
          leading: icon("plus", 16),
          title: m.quickPasteImportAction(qp.detectedIdentifier.id),
          onClick: () =>
            void importIdentifierFromQuickPaste(qp.detectedIdentifier!, {
              hideAfterImport: standalone,
            }),
        })
      : nothing}

    ${!qp.loading && !qp.error && qp.items.length === 0 && !qp.detectedIdentifier
      ? html`<div class="dlg-empty">${m.quickPasteEmpty()}</div>`
      : nothing}
  </div>`;
}

function renderQuickPasteFooter(): TemplateResult {
  const qp = quickPasteStore.get();
  const { m } = useMessages();
  return html`<div class="pal-foot">
    <span>${qp.feedback || m.quickPasteShortcutTip()}</span>
    <span class="grow"></span>
    ${select({
      size: "xs",
      className: "qp-style-select",
      ariaLabel: m.quickPasteKeyFormatAria(),
      value: qp.keyFormat,
      options: CITATION_KEY_FORMATS.map((f) => ({
        value: f,
        label: f === "plain" ? m.quickPasteKeyPlain() : formatCitationKey("key", f),
      })),
      onChange: (next) => setQuickPasteKeyFormat(next),
    })}
    ${select({
      size: "xs",
      className: "qp-style-select",
      ariaLabel: m.quickPasteStyleAria(),
      value: qp.formatStyle,
      options: qp.availableStyles.map((st) => ({ value: st.id, label: st.title })),
      onChange: (next) => setQuickPasteFormatStyle(next),
    })}
    <span>${m.cmdkFooterClose()}</span>
  </div>`;
}

export function renderQuickPasteStandalone(): TemplateResult {
  const { m } = useMessages();
  return html`<div class="qp-standalone" role="region" aria-label=${m.quickPasteTitle()}>
    <header class="qp-top-bar">
      ${renderQuickPasteSearchBar(true)}
    </header>
    ${renderQuickPasteResults(true)}
    <footer class="qp-standalone-foot">
      ${renderQuickPasteFooter()}
    </footer>
  </div>`;
}

export function renderQuickPasteModal(): TemplateResult | typeof nothing {
  const app = appStore.get();
  if (!app.quickPasteOpen) return nothing;
  const { m } = useMessages();

  return dialog({
    open: true,
    title: m.quickPasteTitle(),
    closeLabel: m.dismissBtn(),
    size: "md",
    alignTop: true,
    className: "palette-dlg",
    onClose: () => closeQuickPasteModal(),
    content: html`
      ${renderQuickPasteSearchBar(false)}
      ${renderQuickPasteResults(false)}
    `,
    footer: renderQuickPasteFooter(),
  });
}

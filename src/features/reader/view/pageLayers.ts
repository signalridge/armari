import { html, nothing, type TemplateResult } from "lit-html";
import { useMessages } from "../../../i18n/i18n";
import { pdfRectToViewport } from "../engine";
import type { NormalizedRect, PageLink } from "../engine/types";
import { copyQuote } from "./copyQuote";
import { readerIcon } from "./icons";
import { navigateWithHistory, requestOpenExternalLink } from "./readerState";

/** Text selected on a page, waiting for an action in the selection bar. */
export interface SelectionDraft {
  pageNumber: number;
  text: string;
  rects: NormalizedRect[];
  anchorX: number;
  anchorY: number;
}

/** Click targets over the links of a page. */
export function renderPageLinks(links: PageLink[], scale: number): TemplateResult | typeof nothing {
  if (links.length === 0) return nothing;
  const { m } = useMessages();
  return html`
    <div class="reader-link-layer">
      ${links.map((link) => {
        const [x1, y1, x2, y2] = pdfRectToViewport(link.rect, scale);
        const label = link.kind === "external" ? link.url : m.readerLinkGoToPage(link.destPageIndex + 1);
        return html`
          <a
            class="reader-link-hit"
            draggable="false"
            href=${link.kind === "external" ? link.url : `#page-${link.destPageIndex + 1}`}
            aria-label=${label}
            title=${label}
            style=${`left:${x1}px;top:${y1}px;width:${Math.max(4, x2 - x1)}px;height:${Math.max(4, y2 - y1)}px;`}
            @click=${(ev: Event) => {
              ev.preventDefault();
              ev.stopPropagation();
              const sel = typeof window !== "undefined" ? window.getSelection?.() : null;
              if (sel && !sel.isCollapsed && sel.toString().trim().length > 0) return;
              if (link.kind === "external") {
                requestOpenExternalLink(link.url);
              } else {
                navigateWithHistory(link.destPageIndex + 1, link.destYPoints ?? null);
              }
            }}
          ></a>
        `;
      })}
    </div>
  `;
}

/** The floating bar that turns the selected text into an annotation. */
export function renderSelectionBar(
  draft: SelectionDraft,
  onAnnotate: (type: "highlight" | "underline" | "note") => void,
): TemplateResult {
  const { m } = useMessages();
  const action = (onClick: () => void, icon: Parameters<typeof readerIcon>[0], label: string) => html`
    <button type="button" class="reader-tool-btn" aria-label=${label} title=${label} @click=${onClick}>
      ${readerIcon(icon, 14)}
    </button>
  `;
  return html`
    <div
      class="reader-selection-bar"
      style=${`left:${draft.anchorX}px;top:${draft.anchorY}px;`}
      @pointerdown=${(ev: Event) => ev.stopPropagation()}
      @pointerup=${(ev: Event) => ev.stopPropagation()}
    >
      ${action(() => onAnnotate("highlight"), "highlighter", m.readerToolHighlight())}
      ${action(() => onAnnotate("underline"), "underline", m.readerToolUnderline())}
      ${action(() => onAnnotate("note"), "message-square-plus", m.readerToolNote())}
      ${action(() => void copyQuote(draft.text, draft.pageNumber - 1), "copy", m.readerCopyQuote())}
    </div>
  `;
}

import { html, nothing, type TemplateResult } from "lit-html";
import type { Annotation, AnnotationType } from "../engine/types";
import { badge } from "../../../ui/badge";
import { button } from "../../../ui/controls";
import { useMessages } from "../../../i18n/i18n";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import {
  annotationColorVar,
  annotationsStore,
  ensureAnnotationImagePreview,
  getAnnotationsByAttachment,
  resolveSemanticHighlight,
  semanticColorLabel,
} from "./annotationsState";
import { readerIcon } from "./icons";
import { getActiveTab, goToPage, readerStore } from "./readerState";

let filterType: AnnotationType | "all" = "all";

export function resetAnnotationListFilter(): void {
  filterType = "all";
}

registerLibraryScopedReset(resetAnnotationListFilter);

export interface AnnotationListProps {
  onSelectAnnotation: (ann: Annotation) => void;
  onChanged: () => void;
}

export function renderAnnotationList(props: AnnotationListProps): TemplateResult {
  const { m } = useMessages();
  const rState = readerStore.get();
  const activeTab = getActiveTab();
  const aState = annotationsStore.get();

  const attId = activeTab?.attachmentId ?? null;
  const all = attId ? getAnnotationsByAttachment(attId) : [];

  const sorted = [...all]
    .filter((a) => filterType === "all" || a.type === filterType)
    .sort((a, b) => {
      if (a.pageIndex !== b.pageIndex) return a.pageIndex - b.pageIndex;
      const ay = a.rects[0]?.[1] ?? 0;
      const by = b.rects[0]?.[1] ?? 0;
      return by - ay;
    });

  const filters: Array<{ id: AnnotationType | "all"; label: string }> = [
    { id: "all", label: m.readerAnnotationAllTypes() },
    { id: "highlight", label: m.readerAnnotationTypeHighlight() },
    { id: "underline", label: m.readerAnnotationTypeUnderline() },
    { id: "note", label: m.readerAnnotationTypeNote() },
    { id: "image", label: m.readerAnnotationTypeImage() },
  ];

  const typeLabel = (t: AnnotationType): string => {
    switch (t) {
      case "highlight":
        return m.readerAnnotationTypeHighlight();
      case "underline":
        return m.readerAnnotationTypeUnderline();
      case "note":
        return m.readerAnnotationTypeNote();
      case "image":
        return m.readerAnnotationTypeImage();
    }
  };

  return html`
    <div class="reader-ann-panel">
      <div class="reader-ann-filters" role="group" aria-label=${m.readerTabAnnotations()}>
        ${filters.map((f) =>
          button({
            label: f.label,
            size: "sm",
            variant: "ghost",
            selected: filterType === f.id,
            onClick: () => {
              filterType = f.id;
              props.onChanged();
            },
          }),
        )}
      </div>

      ${sorted.length > 0
        ? html`<div class="reader-ann-count">${m.readerAnnotationsCount(sorted.length)}</div>`
        : nothing}

      ${sorted.length === 0
        ? html`<div class="reader-empty-sidebar">${m.readerAnnotationsEmpty()}</div>`
        : sorted.map((ann) => {
            const sem = resolveSemanticHighlight(ann.color);
            const isSelected = rState.selectedAnnotationId === ann.id;
            return html`
              <div
                class="reader-ann-card ${isSelected ? "is-selected" : ""}"
                role="button"
                tabindex="0"
                @click=${() => {
                  goToPage(ann.pageIndex + 1, true);
                  props.onSelectAnnotation(ann);
                }}
                @keydown=${(ev: KeyboardEvent) => {
                  if (ev.key === "Enter" || ev.key === " ") {
                    ev.preventDefault();
                    goToPage(ann.pageIndex + 1, true);
                    props.onSelectAnnotation(ann);
                  }
                }}
              >
                <div class="reader-ann-card-head">
                  <span
                    class="reader-ann-color-dot"
                    style=${`background-color: ${annotationColorVar(ann.color)}`}
                    title=${semanticColorLabel(ann.color, m)}
                  ></span>
                  <span class="reader-ann-type">${typeLabel(ann.type)}</span>
                  <span class="reader-ann-semantic-tag">${semanticColorLabel(ann.color, m)}</span>
                  <span class="reader-ann-line-glyph" data-line=${sem.lineStyle} aria-hidden="true"></span>
                  <span class="reader-ann-page">
                    ${badge({ label: m.listPageLabel(String(ann.pageIndex + 1)) })}
                  </span>
                </div>

                ${ann.type === "image"
                  ? (() => {
                      const previewUrl = aState.imagePreviews[ann.id];
                      if (!previewUrl && rState.viewer) {
                        void ensureAnnotationImagePreview(ann, rState.viewer, props.onChanged);
                      }
                      return previewUrl
                        ? html`<img class="reader-ann-thumb" src=${previewUrl} alt=${m.readerAnnotationImageArea()} />`
                        : html`<div class="reader-ann-no-quote">${m.readerAnnotationImageArea()}</div>`;
                    })()
                  : ann.text
                    ? html`<blockquote class="reader-ann-quote ui-truncate ui-truncate-clamp ui-truncate-3" title=${ann.text} data-paper-content>${ann.text}</blockquote>`
                    : ann.type === "note"
                      ? nothing
                      : html`<div class="reader-ann-no-quote">${m.readerAnnotationNoQuote()}</div>`}

                ${ann.comment
                  ? html`<p class="reader-ann-comment">
                      ${readerIcon("message-square", 12)}
                      <span>${ann.comment}</span>
                    </p>`
                  : nothing}
              </div>
            `;
          })}
    </div>
  `;
}

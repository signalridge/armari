import { html, nothing, type TemplateResult } from "lit-html";
import type { Annotation, ReaderSidebarTab } from "../engine/types";
import { tabs } from "../../../ui/tabs";
import { useMessages } from "../../../i18n/i18n";
import { renderAnnotationList } from "./AnnotationList";
import { getAnnotationsByAttachment } from "./annotationsState";
import { renderOutlineTree } from "./OutlineTree";
import { closeReaderOverlaySidebar, getActiveTab, readerStore } from "./readerState";
import { renderThumbnailStrip } from "./ThumbnailStrip";

export interface ReaderSidebarProps {
  onSelectAnnotation: (ann: Annotation) => void;
  onChanged: () => void;
}

export function renderReaderSidebar(props: ReaderSidebarProps): TemplateResult | typeof nothing {
  const state = readerStore.get();
  if (!state.sidebarOpen) return nothing;

  const { m } = useMessages();
  const activeTab = getActiveTab();
  const annCount = activeTab?.attachmentId
    ? getAnnotationsByAttachment(activeTab.attachmentId).length
    : 0;

  return html`
    <aside
      class="reader-sidebar"
      aria-label=${m.readerSidebarTabsAria()}
      @click=${(ev: Event) => {
        // Picking an outline entry, thumbnail or annotation navigates; the overlay would only cover the result.
        const hit = (ev.target as Element | null)?.closest?.(".reader-outline-btn, .reader-thumb-btn, .reader-ann-card");
        if (hit) closeReaderOverlaySidebar(false);
      }}
    >
      ${tabs<ReaderSidebarTab>({
        items: [
          { id: "outline", label: m.readerTabOutline() },
          { id: "thumbnails", label: m.readerTabThumbnails() },
          { id: "annotations", label: m.readerTabAnnotations(), count: annCount },
        ],
        activeId: state.sidebarTab,
        ariaLabel: m.readerSidebarTabsAria(),
        className: "reader-sidebar-tabs",
        onChange: (next) => readerStore.update((s) => ({ ...s, sidebarTab: next })),
      })}

      <div class="reader-sidebar-body">
        ${state.sidebarTab === "outline"
          ? renderOutlineTree({
              nodes: state.outline,
              activePage: state.currentPage,
              onChanged: props.onChanged,
            })
          : state.sidebarTab === "thumbnails"
            ? renderThumbnailStrip()
            : renderAnnotationList({
                onSelectAnnotation: props.onSelectAnnotation,
                onChanged: props.onChanged,
              })}
      </div>
    </aside>
  `;
}

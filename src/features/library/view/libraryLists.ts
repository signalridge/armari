import { html, nothing, type TemplateResult } from "lit-html";
import {
  batchRefreshMetadata,
  clearMultiSelect,
  COMFORTABLE_ROW_HEIGHT,
  commitRestorePapers,
  getLibraryScrollTop,
  libraryStore,
  loadLibrary,
  runSearch,
  selectAllVisiblePapers,
} from "../state/library";
import { tag } from "../../../ui/badge";
import { button } from "../../../ui/controls";
import { toolbar, type ToolbarActionItem } from "../../../ui/toolbar";
import { computeVirtualWindow, shouldLoadMore } from "../../../ui/virtualList";
import { useMessages } from "../../../i18n/i18n";
import {
  openBatchFoldersDialog,
  openBatchStatusDialog,
  openBatchTagsDialog,
  requestPurgePapersConfirm,
  requestSoftDeletePapersConfirm,
} from "./LibraryOrgDialogs";
import { handleQuickLookKeydown } from "../state/quickLook";
import { SEARCH_ROW_HEIGHT, activeSearchHitKey, renderComfortableRow, renderPaperHitRow, renderPassageHitRow } from "./libraryRows";

export function renderComfortableVirtualList(onRefresh?: () => void): TemplateResult {
  const lib = libraryStore.get();
  const { m } = useMessages();
  const items = lib.items;
  const viewportH = typeof window !== "undefined" ? Math.max(400, window.innerHeight - 160) : 640;
  const win = computeVirtualWindow({
    totalCount: items.length,
    itemHeight: COMFORTABLE_ROW_HEIGHT,
    scrollTop: getLibraryScrollTop(),
    viewportHeight: viewportH,
    overscan: 10,
  });
  const slice = items.slice(win.startIndex, win.endIndex);

  return html`<div
    class="vlist vlist-scroll"
    data-library-scroll
    role="listbox"
    aria-label=${m.listAria()}
    tabindex="0"
    @keydown=${handleQuickLookKeydown}
    @scroll=${(e: Event) => {
      const el = e.currentTarget as HTMLElement;
      const nextWin = computeVirtualWindow({
        totalCount: items.length,
        itemHeight: COMFORTABLE_ROW_HEIGHT,
        scrollTop: el.scrollTop,
        viewportHeight: el.clientHeight || viewportH,
      });
      if (shouldLoadMore(nextWin.endIndex, items.length, lib.hasMore)) {
        void loadLibrary(false);
      }
      onRefresh?.();
    }}
  >
    <div class="vlist-spacer" style="height:${win.totalHeight}px">
      <div class="vlist-window" style="transform:translateY(${win.offsetTop}px)">
        ${slice.map((p) => {
          const checked = lib.selectedPaperIds.includes(p.id);
          return renderComfortableRow(p, lib.selectedPaperId === p.id || checked, checked);
        })}
      </div>
    </div>
  </div>`;
}

export function renderSearchResultsList(onRefresh?: () => void): TemplateResult {
  const lib = libraryStore.get();
  const { m } = useMessages();
  const rows = lib.searchGrouping === "passage" ? lib.passageHits : lib.searchHits;
  const viewportH = typeof window !== "undefined" ? Math.max(400, window.innerHeight - 160) : 640;
  const win = computeVirtualWindow({
    totalCount: rows.length,
    itemHeight: SEARCH_ROW_HEIGHT,
    scrollTop: getLibraryScrollTop(),
    viewportHeight: viewportH,
    overscan: 8,
  });

  return html`<div
    class="vlist vlist-scroll"
    data-library-scroll
    role="listbox"
    aria-label=${m.listAria()}
    tabindex="0"
    @scroll=${(e: Event) => {
      const el = e.currentTarget as HTMLElement;
      const nextWin = computeVirtualWindow({
        totalCount: rows.length,
        itemHeight: SEARCH_ROW_HEIGHT,
        scrollTop: el.scrollTop,
        viewportHeight: el.clientHeight || viewportH,
      });
      if (shouldLoadMore(nextWin.endIndex, rows.length, lib.searchHasMore)) {
        void runSearch(false);
      }
      onRefresh?.();
    }}
  >
    <div class="vlist-spacer" style="height:${win.totalHeight}px">
      <div class="vlist-window" style="transform:translateY(${win.offsetTop}px)">
        ${lib.searchGrouping === "passage"
          ? lib.passageHits
              .slice(win.startIndex, win.endIndex)
              .map((h, i) => {
                const absIdx = win.startIndex + i;
                const hitKey = `passage:${absIdx}:${h.paperId}:${h.locator?.page ?? 0}`;
                const checked = lib.selectedPaperIds.includes(h.paperId);
                const selected = activeSearchHitKey
                  ? activeSearchHitKey === hitKey || checked
                  : (lib.selectedPaperId === h.paperId && absIdx === 0) || checked;
                return renderPassageHitRow(h, hitKey, selected, checked);
              })
          : lib.searchHits
              .slice(win.startIndex, win.endIndex)
              .map((h, i) => {
                const hitKey = `paper:${win.startIndex + i}:${h.paperId}`;
                const checked = lib.selectedPaperIds.includes(h.paperId);
                return renderPaperHitRow(h, hitKey, lib.selectedPaperId === h.paperId || checked, checked);
              })}
      </div>
    </div>
  </div>`;
}

export function renderBatchBar(): TemplateResult | typeof nothing {
  const lib = libraryStore.get();
  const showBatch =
    lib.selectedPaperIds.length > 0 && (lib.multiSelectMode || lib.selectedPaperIds.length > 1);
  if (!showBatch) return nothing;
  const { m } = useMessages();
  const inTrash = lib.selection.kind === "bucket" && lib.selection.bucket === "trash";
  const ids = lib.selectedPaperIds;

  const actions: ToolbarActionItem[] = inTrash
    ? [
        {
          id: "restore",
          label: m.batchRestoreBtn(),
          iconName: "rotate-ccw",
          variant: "secondary",
          priority: 10,
          onSelect: () => void commitRestorePapers(ids),
        },
        {
          id: "purge",
          label: m.batchPurgeBtn(),
          iconName: "trash-2",
          variant: "danger",
          danger: true,
          priority: 9,
          onSelect: () => void requestPurgePapersConfirm(ids),
        },
      ]
    : [
        {
          id: "refresh-metadata",
          label: m.batchRefreshMetadataBtn(),
          iconName: "refresh-cw",
          variant: "secondary",
          priority: 5,
          onSelect: () => void batchRefreshMetadata(ids),
        },
        {
          id: "tags",
          label: m.batchTagsBtn(),
          iconName: "tag",
          variant: "secondary",
          priority: 8,
          onSelect: () => openBatchTagsDialog(ids),
        },
        {
          id: "folders",
          label: m.batchFoldersBtn(),
          iconName: "folder",
          variant: "secondary",
          priority: 7,
          onSelect: () => openBatchFoldersDialog(ids),
        },
        {
          id: "status",
          label: m.batchStatusBtn(),
          iconName: "sliders-horizontal",
          variant: "secondary",
          priority: 6,
          onSelect: () => openBatchStatusDialog(ids),
        },
        {
          id: "trash",
          label: m.tableBatchTrash(),
          iconName: "trash-2",
          variant: "danger",
          danger: true,
          priority: 9,
          onSelect: () => void requestSoftDeletePapersConfirm(ids),
        },
      ];

  return toolbar({
    ariaLabel: m.tableSelectedCount(ids.length),
    overflowLabel: m.toolbarMoreActions(),
    className: "batch-bar",
    leading: html`<div class="batch-bar-lead">
      <strong class="batch-count">${m.tableSelectedCount(ids.length)}</strong>
      ${button({
        label: m.tableSelectAll(),
        size: "xs",
        variant: "ghost",
        onClick: () => selectAllVisiblePapers(),
      })}
      ${button({
        label: m.tableClearSelection(),
        size: "xs",
        variant: "ghost",
        onClick: () => clearMultiSelect(),
      })}
    </div>`,
    items: actions,
  });
}

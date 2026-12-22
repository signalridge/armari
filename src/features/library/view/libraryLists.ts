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
  SEARCH_ROW_HEIGHT,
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
import { renderComfortableRow, renderPaperHitRow } from "./libraryRows";

let lastBrowseWindow = { start: -1, end: -1 };
let lastSearchWindow = { start: -1, end: -1 };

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
  lastBrowseWindow = { start: win.startIndex, end: win.endIndex };
  const slice = items.slice(win.startIndex, win.endIndex);
  const selectedSet = new Set(lib.selectedPaperIds);

  return html`<div
    class="vlist vlist-scroll"
    data-multi=${isPickingPapers() ? "true" : "false"}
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
        overscan: 10,
      });
      if (shouldLoadMore(nextWin.endIndex, items.length, lib.hasMore)) {
        void loadLibrary(false);
      }
      if (nextWin.startIndex !== lastBrowseWindow.start || nextWin.endIndex !== lastBrowseWindow.end) {
        onRefresh?.();
      }
    }}
  >
    <div class="vlist-spacer" style="height:${win.totalHeight}px">
      <div class="vlist-window" style="transform:translateY(${win.offsetTop}px)">
        ${slice.map((p) => {
          const checked = selectedSet.has(p.id);
          return renderComfortableRow(p, lib.selectedPaperId === p.id || checked, checked);
        })}
      </div>
    </div>
  </div>`;
}

export function renderSearchResultsList(onRefresh?: () => void): TemplateResult {
  const lib = libraryStore.get();
  const { m } = useMessages();
  const rows = lib.searchHits;
  const viewportH = typeof window !== "undefined" ? Math.max(400, window.innerHeight - 160) : 640;
  const win = computeVirtualWindow({
    totalCount: rows.length,
    itemHeight: SEARCH_ROW_HEIGHT,
    scrollTop: getLibraryScrollTop(),
    viewportHeight: viewportH,
    overscan: 8,
  });
  lastSearchWindow = { start: win.startIndex, end: win.endIndex };
  const selectedSet = new Set(lib.selectedPaperIds);

  return html`<div
    class="vlist vlist-scroll"
    data-multi=${isPickingPapers() ? "true" : "false"}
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
        overscan: 8,
      });
      if (shouldLoadMore(nextWin.endIndex, rows.length, lib.searchHasMore)) {
        void runSearch(false);
      }
      if (nextWin.startIndex !== lastSearchWindow.start || nextWin.endIndex !== lastSearchWindow.end) {
        onRefresh?.();
      }
    }}
  >
    <div class="vlist-spacer" style="height:${win.totalHeight}px">
      <div class="vlist-window" style="transform:translateY(${win.offsetTop}px)">
        ${lib.searchHits
          .slice(win.startIndex, win.endIndex)
          .map((h, i) => {
            const hitKey = `paper:${win.startIndex + i}:${h.paperId}`;
            const checked = selectedSet.has(h.paperId);
            return renderPaperHitRow(h, hitKey, lib.selectedPaperId === h.paperId || checked, checked);
          })}
      </div>
    </div>
  </div>`;
}

/** True while several papers are being picked: the batch bar and every row checkbox are then shown. */
export function isPickingPapers(): boolean {
  const lib = libraryStore.get();
  return lib.selectedPaperIds.length > 0 && (lib.multiSelectMode || lib.selectedPaperIds.length > 1);
}

export function renderBatchBar(): TemplateResult | typeof nothing {
  if (!isPickingPapers()) return nothing;
  const lib = libraryStore.get();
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

  const loadedCount = lib.query.trim() ? lib.searchHits.length : lib.items.length;
  const totalCount = (lib.query.trim() ? lib.searchTotal : lib.total) ?? 0;
  const partialLoaded = totalCount > loadedCount && loadedCount > 0;
  const selectAllLabel = partialLoaded
    ? m.tableSelectLoaded(loadedCount, totalCount)
    : m.tableSelectAll();
  const countLabel =
    partialLoaded && ids.length >= loadedCount
      ? m.tableSelectedLoadedOfTotal(ids.length, totalCount)
      : m.tableSelectedCount(ids.length);

  return toolbar({
    ariaLabel: countLabel,
    overflowLabel: m.toolbarMoreActions(),
    className: "batch-bar",
    leading: html`<div class="batch-bar-lead">
      <strong class="batch-count">${countLabel}</strong>
      ${button({
        label: selectAllLabel,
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

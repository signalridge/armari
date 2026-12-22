import { shouldLoadMore } from "../../../ui/virtualList";
import { loadLibrary, loadPaperDetail, runSearch, scrollRowIntoView } from "./loading";
import { libraryStore, maybeLoadVisibleCardSummaries, persistSort, persistViewMode, type LibraryState } from "./store";
import type { CompactColumnDef, CompactColumnKey, DetailTab, LibrarySortKey, LibraryViewMode, SidebarSelection } from "./types";

export function selectPaper(paperId: string): void {
  const cur = libraryStore.get();
  if (
    cur.selectedPaperId === paperId &&
    !cur.multiSelectMode &&
    cur.selectedPaperIds.length <= 1
  ) {
    return;
  }
  libraryStore.update((s) => ({
    ...s,
    selectedPaperId: paperId,
    selectedPaperIds: paperId ? [paperId] : [],
    selectionAnchorId: paperId,
    multiSelectMode: false,
  }));
  void loadPaperDetail(paperId);
}

export function togglePaperMultiSelect(paperId: string): void {
  if (!paperId) return;
  const cur = libraryStore.get();
  const exists = cur.selectedPaperIds.includes(paperId);
  let nextIds: string[];
  if (exists) {
    nextIds = cur.selectedPaperIds.filter((id) => id !== paperId);
  } else {
    const base =
      cur.selectedPaperIds.length > 0
        ? cur.selectedPaperIds
        : cur.selectedPaperId && cur.selectedPaperId !== paperId
          ? [cur.selectedPaperId]
          : [];
    nextIds = Array.from(new Set([...base, paperId]));
  }
  const nextPrimary = exists
    ? cur.selectedPaperId === paperId
      ? (nextIds[nextIds.length - 1] ?? null)
      : cur.selectedPaperId
    : paperId;
  libraryStore.update((s) => ({
    ...s,
    selectedPaperIds: nextIds,
    selectedPaperId: nextPrimary,
    selectionAnchorId: paperId,
    multiSelectMode: nextIds.length > 0,
  }));
  if (nextPrimary !== cur.selectedPaperId) {
    void loadPaperDetail(nextPrimary ?? "");
  }
}

export function selectPaperRange(targetId: string): void {
  if (!targetId) return;
  const cur = libraryStore.get();
  const ids = getVisiblePaperIds(cur);
  const anchorId = cur.selectionAnchorId ?? cur.selectedPaperId ?? targetId;
  const aIdx = ids.indexOf(anchorId);
  const bIdx = ids.indexOf(targetId);
  if (aIdx === -1 || bIdx === -1) {
    selectPaper(targetId);
    return;
  }
  const start = Math.min(aIdx, bIdx);
  const end = Math.max(aIdx, bIdx);
  const rangeIds = Array.from(new Set(ids.slice(start, end + 1)));
  libraryStore.update((s) => ({
    ...s,
    selectedPaperIds: rangeIds,
    selectedPaperId: targetId,
    selectionAnchorId: anchorId,
    multiSelectMode: rangeIds.length > 1,
  }));
  if (targetId !== cur.selectedPaperId) {
    void loadPaperDetail(targetId);
  }
}

export function selectAllVisiblePapers(): void {
  const cur = libraryStore.get();
  const ids = Array.from(new Set(getVisiblePaperIds(cur)));
  if (ids.length === 0) return;
  const nextPrimary =
    cur.selectedPaperId && ids.includes(cur.selectedPaperId) ? cur.selectedPaperId : ids[0]!;
  libraryStore.update((s) => ({
    ...s,
    selectedPaperIds: ids,
    selectedPaperId: nextPrimary,
    selectionAnchorId: nextPrimary,
    multiSelectMode: true,
  }));
  if (nextPrimary !== cur.selectedPaperId) {
    void loadPaperDetail(nextPrimary);
  }
}

export function clearMultiSelect(): void {
  const cur = libraryStore.get();
  libraryStore.update((s) => ({
    ...s,
    selectedPaperIds: cur.selectedPaperId ? [cur.selectedPaperId] : [],
    multiSelectMode: false,
    selectionAnchorId: cur.selectedPaperId,
  }));
}

export function toggleCollectionExpanded(collectionId: string): void {
  libraryStore.update((s) => {
    const exists = s.expandedCollectionIds.includes(collectionId);
    return {
      ...s,
      expandedCollectionIds: exists
        ? s.expandedCollectionIds.filter((id) => id !== collectionId)
        : [...s.expandedCollectionIds, collectionId],
    };
  });
}

export function toggleSmartFilterExpanded(filterId: string): void {
  libraryStore.update((s) => {
    const exists = s.expandedSmartFilterIds.includes(filterId);
    return {
      ...s,
      expandedSmartFilterIds: exists
        ? s.expandedSmartFilterIds.filter((id) => id !== filterId)
        : [...s.expandedSmartFilterIds, filterId],
    };
  });
}

function focusLibraryRowIfAppropriate(paperId: string): void {
  if (typeof document === "undefined" || typeof queueMicrotask !== "function") return;
  const active = document.activeElement;
  const inList =
    active === document.body ||
    Boolean((active as Element | null)?.closest?.("[data-library-scroll]"));
  if (!inList) return;
  queueMicrotask(() => {
    const row = document.querySelector<HTMLElement>(
      `[data-library-scroll] [data-paper-id="${paperId}"]`,
    );
    row?.focus?.({ preventScroll: true });
  });
}

function advanceLibraryRow(delta: number, extendRange: boolean): void {
  const s = libraryStore.get();
  const ids = getVisiblePaperIds(s);
  if (ids.length === 0) return;
  const idx = s.selectedPaperId ? ids.indexOf(s.selectedPaperId) : -1;
  const nextIdx =
    idx === -1 ? 0 : Math.max(0, Math.min(ids.length - 1, idx + delta));
  const nextId = ids[nextIdx];
  if (nextId) {
    if (extendRange) {
      selectPaperRange(nextId);
    } else {
      selectPaper(nextId);
    }
    scrollRowIntoView(nextIdx);
    focusLibraryRowIfAppropriate(nextId);
  }
  const hasMore = s.query.trim() ? s.searchHasMore : s.hasMore;
  if (shouldLoadMore(nextIdx + 1, ids.length, hasMore, 10)) {
    void (s.query.trim() ? runSearch(false) : loadLibrary(false));
  }
}

export function moveSelection(delta: number): void {
  advanceLibraryRow(delta, false);
}

export function extendSelection(delta: number): void {
  advanceLibraryRow(delta, true);
}

export function getVisiblePaperIds(s: LibraryState): string[] {
  if (s.query.trim()) {
    return s.searchHits.map((h) => h.paperId);
  }
  return s.items.map((p) => p.id);
}

export function setSelection(selection: SidebarSelection): void {
  libraryStore.update((s) => ({
    ...s,
    selection,
    selectedPaperIds: [],
    selectionAnchorId: null,
    multiSelectMode: false,
    scrollResetToken: s.scrollResetToken + 1,
    nextCursor: undefined,
    searchNextCursor: undefined,
  }));
  void loadLibrary(true);
}

export function setSearchQuery(query: string): void {
  libraryStore.update((s) => ({
    ...s,
    query,
    scrollResetToken: s.scrollResetToken + 1,
    searchNextCursor: undefined,
    searchMatchAny: false,
    searchMatchAnyTerms: [],
  }));
  void loadLibrary(true);
}

/** Reruns the current plain multi-word query so that any of its words may match. */
export async function matchAnySearch(): Promise<void> {
  libraryStore.update((s) => ({
    ...s,
    searchMatchAny: true,
    searchMatchAnyTerms: [],
    searchNextCursor: undefined,
    scrollResetToken: s.scrollResetToken + 1,
  }));
  await runSearch(true);
}

export function setViewMode(viewMode: LibraryViewMode): void {
  persistViewMode(viewMode);
  libraryStore.update((s) => ({
    ...s,
    viewMode,
    columnsMenuOpen: false,
    scrollResetToken: s.scrollResetToken + 1,
  }));
  maybeLoadVisibleCardSummaries();
}

export function setDetailTab(detailTab: DetailTab): void {
  libraryStore.update((s) => ({ ...s, detailTab }));
}

export function toggleColumnVisibility(key: CompactColumnKey): void {
  if (key === "title") return;
  libraryStore.update((s) => ({
    ...s,
    columns: s.columns.map((c) => (c.key === key ? { ...c, visible: !c.visible } : c)),
  }));
  maybeLoadVisibleCardSummaries();
}

export function toggleColumnsMenu(open?: boolean): void {
  libraryStore.update((s) => ({
    ...s,
    columnsMenuOpen: open !== undefined ? open : !s.columnsMenuOpen,
  }));
}

export function toggleSortByColumn(col: CompactColumnDef): void {
  if (!col.sortable || !col.sortAsc || !col.sortDesc) return;
  const cur = libraryStore.get().sort;
  const next: LibrarySortKey = cur === col.sortDesc ? col.sortAsc : col.sortDesc;
  persistSort(next);
  libraryStore.update((s) => ({
    ...s,
    sort: next,
    scrollResetToken: s.scrollResetToken + 1,
  }));
  void loadLibrary(true);
}

export function setSort(sort: LibrarySortKey): void {
  persistSort(sort);
  libraryStore.update((s) => ({
    ...s,
    sort,
    selectedPaperIds: [],
    selectionAnchorId: null,
    multiSelectMode: false,
    scrollResetToken: s.scrollResetToken + 1,
  }));
  void loadLibrary(true);
}

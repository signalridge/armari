import { formatOpError, getOpClient, isSchemaMismatchError } from "../../../api/client";
import type {
  CollectionView,
  PaperSearchHitView,
  PaperSummaryView,
  PassageHitView,
  Scope,
  Warning,
} from "../../../api/ops.gen";
import { parseOpError } from "../../../api/ops.gen";
import { focusOpenDialog } from "../../../ui/controls";
import { formatCreatorName } from "../../../ui/creators";
import { appStore } from "../../../shell/app";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import {
  bumpDetailExtractionSeq,
  invalidateCardSummaries,
  loadDetailExtraction,
} from "../../card/state";
import { COMFORTABLE_ROW_HEIGHT, LIST_PAGE_LIMIT, MAX_PAGE_LIMIT, TABLE_HEADER_HEIGHT, TABLE_ROW_HEIGHT, libraryStore, maybeLoadVisibleCardSummaries, resolveTagColor, type LibraryState } from "./store";
import type { SidebarCollectionSummary, SidebarSelection, SmartFilterDef } from "./types";

let scrollContainer: HTMLElement | null = null;
let lastAppliedResetToken = 0;

export function registerLibraryScrollContainer(
  el: HTMLElement | null,
  onContainerReset?: () => void,
): void {
  const prevEl = scrollContainer;
  const prevScrollTop = prevEl ? prevEl.scrollTop : 0;
  scrollContainer = el;
  const token = libraryStore.get().scrollResetToken;
  if (el && token !== lastAppliedResetToken) {
    lastAppliedResetToken = token;
    el.scrollTop = 0;
    return;
  }
  if (el && prevEl && el !== prevEl && prevScrollTop !== el.scrollTop) {
    onContainerReset?.();
  }
}

export function getLibraryScrollTop(): number {
  if (libraryStore.get().scrollResetToken !== lastAppliedResetToken) {
    return 0;
  }
  return scrollContainer ? scrollContainer.scrollTop : 0;
}

function activeRowHeight(s: LibraryState): number {
  return !s.query.trim() && s.viewMode === "table" ? TABLE_ROW_HEIGHT : COMFORTABLE_ROW_HEIGHT;
}

export function scrollRowIntoView(index: number): void {
  if (!scrollContainer || index < 0) return;
  const s = libraryStore.get();
  const rowH = activeRowHeight(s);
  const headerOffset = !s.query.trim() && s.viewMode === "table" ? TABLE_HEADER_HEIGHT : 0;
  const top = headerOffset + index * rowH;
  const bottom = top + rowH;
  const viewTop = scrollContainer.scrollTop;
  const viewH = scrollContainer.clientHeight || 400;
  if (top < viewTop + headerOffset) {
    scrollContainer.scrollTop = Math.max(0, top - headerOffset);
  } else if (bottom > viewTop + viewH) {
    scrollContainer.scrollTop = bottom - viewH;
  }
}

function buildScopeForSelection(sel: SidebarSelection): {
  scope?: Scope;
  smartFilterId?: string;
  onlyDeleted: boolean;
} {
  switch (sel.kind) {
    case "bucket":
      if (sel.bucket === "trash") {
        return { scope: { all: true }, onlyDeleted: true };
      }
      if (sel.bucket === "unread") {
        return { scope: { filter: "is:unread" }, onlyDeleted: false };
      }
      if (sel.bucket === "needs_review") {
        return { scope: { filter: "is:needs_review" }, onlyDeleted: false };
      }
      if (sel.bucket === "mcp_added") {
        return { scope: { filter: "origin:mcp" }, onlyDeleted: false };
      }
      return { scope: { all: true }, onlyDeleted: false };
    case "collection":
      return {
        scope: { collection: { id: sel.collectionId }, recursive: true },
        onlyDeleted: false,
      };
    case "tag": {
      const escaped = sel.tagName.replace(/\\/g, "\\\\").replace(/"/g, '\\"');
      return { scope: { filter: `tag:"${escaped}"` }, onlyDeleted: false };
    }
    case "smartFilter":
      return { scope: { all: true }, smartFilterId: sel.filterId, onlyDeleted: false };
  }
}

let listEpoch = 0;
let detailEpoch = 0;
let refreshInFlight = false;
let refreshQueued = false;
let queuedAllIds = false;
const queuedChangedIds = new Set<string>();

export interface LoadLibraryOptions {
  preserveSelection?: boolean;
  limit?: number;
  skipSidebarMetadata?: boolean;
}

async function fetchBrowseWindow(
  cur: LibraryState,
  targetCount: number,
  epoch: number,
): Promise<{
  items: PaperSummaryView[];
  nextCursor?: string;
  hasMore: boolean;
  total: number;
} | null> {
  const { scope, smartFilterId, onlyDeleted } = buildScopeForSelection(cur.selection);
  const collected: PaperSummaryView[] = [];
  let cursor: string | undefined = undefined;
  let nextCursor: string | undefined = undefined;
  let total: number | undefined = undefined;

  do {
    const remaining = Math.max(LIST_PAGE_LIMIT, targetCount - collected.length);
    const limit = Math.min(remaining, MAX_PAGE_LIMIT);
    const res = await getOpClient().paper.list({
      scope,
      smartFilterId,
      sort: cur.sort,
      onlyDeleted,
      page: { limit, cursor },
    });
    if (epoch !== listEpoch) return null;
    const chunk = res.data ?? [];
    collected.push(...chunk);
    if (typeof res.total === "number") total = res.total;
    nextCursor = res.nextCursor;
    cursor = nextCursor;
    if (chunk.length === 0 || !cursor) break;
  } while (collected.length < targetCount);

  return {
    items: collected,
    nextCursor,
    hasMore: Boolean(nextCursor),
    total: total ?? collected.length,
  };
}

/**
 * Clears everything that belongs to the previous library (list, selection, detail, folders, tags,
 * counts, search) when the desktop switches libraries, keeping per-user view preferences
 * (view mode, sort, columns). Bumps the list epoch so in-flight loads of the old library are discarded.
 */
export function resetLibraryForSwitch(): void {
  listEpoch++;
  refreshQueued = false;
  queuedAllIds = false;
  queuedChangedIds.clear();
  const { viewMode, searchGrouping, sort, columns } = libraryStore.get();
  libraryStore.reset();
  libraryStore.update((s) => ({ ...s, viewMode, searchGrouping, sort, columns }));
  invalidateCardSummaries();
}

registerLibraryScopedReset(resetLibraryForSwitch);

export async function loadLibrary(reset = true, opts: LoadLibraryOptions = {}): Promise<void> {
  const cur = libraryStore.get();
  if (cur.query.trim()) {
    await runSearch(reset, { preserveSelection: opts.preserveSelection, limit: opts.limit });
    return;
  }
  if (!reset && (!cur.hasMore || !cur.nextCursor || cur.loadingMore)) {
    return;
  }

  const epoch = reset ? ++listEpoch : listEpoch;
  const startCursor = reset ? undefined : cur.nextCursor;
  const targetLimit = Math.max(1, opts.limit ?? LIST_PAGE_LIMIT);
  libraryStore.update((s) => ({
    ...s,
    loading: reset && !opts.preserveSelection,
    loadingMore: !reset,
    error: null,
  }));

  const { scope, smartFilterId, onlyDeleted } = buildScopeForSelection(cur.selection);

  try {
    let merged: PaperSummaryView[];
    let nextCursor: string | undefined;
    let hasMore: boolean;
    let nextTotal: number;

    if (reset) {
      const win = await fetchBrowseWindow(cur, targetLimit, epoch);
      if (!win) return;
      merged = win.items;
      nextCursor = win.nextCursor;
      hasMore = win.hasMore;
      nextTotal = win.total;
    } else {
      const requestLimit = Math.min(targetLimit, MAX_PAGE_LIMIT);
      const res = await getOpClient().paper.list({
        scope,
        smartFilterId,
        sort: cur.sort,
        onlyDeleted,
        page: {
          limit: requestLimit,
          cursor: startCursor,
        },
      });
      const latestBeforeMerge = libraryStore.get();
      if (epoch !== listEpoch || latestBeforeMerge.nextCursor !== startCursor) return;

      const incoming = res.data ?? [];
      merged = [...latestBeforeMerge.items, ...incoming];
      nextCursor = res.nextCursor;
      hasMore = Boolean(nextCursor);
      nextTotal = res.total ?? merged.length;
    }

    const latestState = libraryStore.get();
    const prevSelected = latestState.selectedPaperId;
    const stillVisible = Boolean(prevSelected && merged.some((p) => p.id === prevSelected));
    const visibleSet = new Set(merged.map((p) => p.id));
    const prunedMulti = latestState.selectedPaperIds.filter((id) => visibleSet.has(id));

    const patch: Partial<LibraryState> = {
      items: merged,
      nextCursor,
      hasMore,
      total: nextTotal,
      loading: false,
      loadingMore: false,
      error: null,
      ...(latestState.selectedPaperIds.length !== prunedMulti.length
        ? {
            selectedPaperIds: prunedMulti,
            multiSelectMode: prunedMulti.length > 0 && latestState.multiSelectMode,
          }
        : {}),
    };

    if (!opts.preserveSelection || !prevSelected) {
      if (!stillVisible && merged.length > 0 && reset) {
        patch.selectedPaperId = merged[0]!.id;
      } else if (merged.length === 0 && reset) {
        patch.selectedPaperId = null;
        patch.detailPaper = null;
      }
    }

    libraryStore.update((s) => ({ ...s, ...patch }));

    const nextSelected = libraryStore.get().selectedPaperId;
    if ((!opts.preserveSelection || !prevSelected) && nextSelected && (nextSelected !== prevSelected || reset)) {
      void loadPaperDetail(nextSelected);
    }

    if (reset && !opts.skipSidebarMetadata) {
      void loadSidebarMetadata(epoch);
    }

    // If a single page does not fill the viewport (e.g., compact table on a tall monitor), fetch the next page immediately.
    const latest = libraryStore.get();
    maybeLoadVisibleCardSummaries();
    const viewH =
      scrollContainer?.clientHeight ||
      (typeof window !== "undefined" ? Math.max(400, window.innerHeight - 160) : 640);
    const rowH = activeRowHeight(latest);
    if (latest.hasMore && merged.length * rowH < viewH + rowH * 4) {
      void loadLibrary(false, { skipSidebarMetadata: true });
    }
  } catch (err) {
    if (epoch !== listEpoch) return;
    if (isSchemaMismatchError(err)) {
      appStore.update((s) => ({
        ...s,
        blockingError: {
          code: "schemaMismatch",
          message: formatOpError(err),
          dataDir: s.dataDir,
        },
      }));
      focusOpenDialog();
      libraryStore.update((s) => ({ ...s, loading: false, loadingMore: false }));
      return;
    }
    libraryStore.update((s) => ({
      ...s,
      loading: false,
      loadingMore: false,
      error: formatOpError(err),
    }));
  }
}

/**
 * Coalesces incoming `paper` events into at most one active reload plus one trailing reload,
 * accumulating changed IDs across coalesced events and preserving loaded rows, scroll position, and selection.
 */
export async function refreshLibraryOnEvent(changedIds?: string[]): Promise<void> {
  if (!changedIds || changedIds.length === 0) {
    queuedAllIds = true;
  } else {
    for (const id of changedIds) {
      if (id) queuedChangedIds.add(id);
    }
  }

  if (refreshInFlight) {
    refreshQueued = true;
    return;
  }
  refreshInFlight = true;
  try {
    do {
      refreshQueued = false;
      const reloadAll = queuedAllIds;
      const batchIds = reloadAll ? null : new Set(queuedChangedIds);
      queuedAllIds = false;
      queuedChangedIds.clear();

      const cur = libraryStore.get();
      const loadedCount = cur.query.trim()
        ? cur.searchGrouping === "passage"
          ? cur.passageHits.length
          : cur.searchHits.length
        : cur.items.length;
      const targetCount = Math.max(LIST_PAGE_LIMIT, loadedCount);
      invalidateCardSummaries(reloadAll ? undefined : Array.from(batchIds ?? []));
      await loadLibrary(true, { preserveSelection: true, limit: targetCount });

      const sel = libraryStore.get().selectedPaperId;
      if (sel && (reloadAll || batchIds?.has(sel))) {
        await loadPaperDetail(sel, { keepSelectionIfError: true });
      }
    } while (refreshQueued);
  } finally {
    refreshInFlight = false;
  }
}

function summaryToSearchHit(p: PaperSummaryView): PaperSearchHitView {
  const authors = (p.creators ?? []).map(formatCreatorName).filter(Boolean);
  return {
    paperId: p.id,
    citationKey: p.citationKey,
    title: p.title,
    authors,
    year: p.year,
    venue: p.venueShort || p.venue || undefined,
    file: p.mainFile
      ? {
          attachmentId: p.mainFile.id,
          linkMode: p.mainFile.linkMode,
          path: p.mainFile.path,
          sha256: p.mainFile.sha256,
          state: p.mainFile.state,
        }
      : undefined,
    score: 1,
  };
}

async function fetchSearchWindow(
  cur: LibraryState,
  targetCount: number,
  epoch: number,
): Promise<
  | {
      kind: "passage";
      passageHits: PassageHitView[];
      nextCursor?: string;
      hasMore: boolean;
      total: number;
      latencyMs: number;
      warnings: Warning[];
      matchAnyTerms?: string[];
    }
  | {
      kind: "paper";
      searchHits: PaperSearchHitView[];
      nextCursor?: string;
      hasMore: boolean;
      total: number;
      latencyMs: number;
      warnings: Warning[];
      matchAnyTerms?: string[];
    }
  | null
> {
  const q = cur.query.trim();
  const inTrash = cur.selection.kind === "bucket" && cur.selection.bucket === "trash";
  const { scope, smartFilterId } = buildScopeForSelection(cur.selection);
  const startMs = performance.now();

  // Trash queries must restrict to deleted_at IS NOT NULL via paper.list rather than active-only paper/passage search.
  if (inTrash) {
    const collected: PaperSearchHitView[] = [];
    let cursor: string | undefined = undefined;
    let nextCursor: string | undefined = undefined;
    let total = 0;

    do {
      const remaining = Math.max(LIST_PAGE_LIMIT, targetCount - collected.length);
      const limit = Math.min(remaining, MAX_PAGE_LIMIT);
      const res = await getOpClient().paper.list({
        scope: { filter: q },
        sort: cur.sort,
        onlyDeleted: true,
        page: { limit, cursor },
      });
      if (epoch !== listEpoch) return null;
      const chunk = res.data ?? [];
      collected.push(...chunk.map(summaryToSearchHit));
      nextCursor = res.nextCursor;
      total = typeof res.total === "number" ? res.total : collected.length;
      cursor = nextCursor;
      if (chunk.length === 0 || !cursor) break;
    } while (collected.length < targetCount);

    return {
      kind: "paper",
      searchHits: collected,
      nextCursor,
      hasMore: Boolean(nextCursor),
      total,
      latencyMs: Math.max(1, Math.round(performance.now() - startMs)),
      warnings: [],
    };
  }

  if (cur.searchGrouping === "passage") {
    const collected: PassageHitView[] = [];
    let cursor: string | undefined = undefined;
    let nextCursor: string | undefined = undefined;
    let hasMore = false;
    let total = 0;
    let warnings: Warning[] = [];
    let matchAnyTerms: string[] | undefined = undefined;

    do {
      const remaining = Math.max(LIST_PAGE_LIMIT, targetCount - collected.length);
      const limit = Math.min(remaining, MAX_PAGE_LIMIT);
      const res = await getOpClient().passage.search({
        query: q,
        scope,
        smartFilterId,
        matchAny: cur.searchMatchAny || undefined,
        page: { limit, cursor },
      });
      if (epoch !== listEpoch) return null;
      const chunk = res.data ?? [];
      collected.push(...chunk);
      nextCursor = res.nextCursor;
      hasMore = Boolean(nextCursor);
      total = res.totalCandidates ?? collected.length;
      warnings = res.warnings ?? [];
      matchAnyTerms = res.matchAnyTerms;
      cursor = nextCursor;
      if (chunk.length === 0 || !cursor || !hasMore) break;
    } while (collected.length < targetCount);

    return {
      kind: "passage",
      passageHits: collected,
      nextCursor,
      hasMore,
      total,
      latencyMs: Math.max(1, Math.round(performance.now() - startMs)),
      warnings,
      matchAnyTerms,
    };
  }

  const collected: PaperSearchHitView[] = [];
  let cursor: string | undefined = undefined;
  let nextCursor: string | undefined = undefined;
  let hasMore = false;
  let total = 0;
  let warnings: Warning[] = [];
  let matchAnyTerms: string[] | undefined = undefined;

  do {
    const remaining = Math.max(LIST_PAGE_LIMIT, targetCount - collected.length);
    const limit = Math.min(remaining, MAX_PAGE_LIMIT);
    const res = await getOpClient().paper.search({
      query: q,
      scope,
      smartFilterId,
      matchAny: cur.searchMatchAny || undefined,
      page: { limit, cursor },
    });
    if (epoch !== listEpoch) return null;
    const chunk = res.data ?? [];
    collected.push(...chunk);
    nextCursor = res.nextCursor;
    hasMore = Boolean(nextCursor);
    total = res.total ?? collected.length;
    warnings = res.warnings ?? [];
    matchAnyTerms = res.matchAnyTerms;
    cursor = nextCursor;
    if (chunk.length === 0 || !cursor || !hasMore) break;
  } while (collected.length < targetCount);

  return {
    kind: "paper",
    searchHits: collected,
    nextCursor,
    hasMore,
    total,
    latencyMs: Math.max(1, Math.round(performance.now() - startMs)),
    warnings,
    matchAnyTerms,
  };
}

export async function runSearch(
  reset = true,
  opts: { preserveSelection?: boolean; limit?: number } = {},
): Promise<void> {
  const cur = libraryStore.get();
  const q = cur.query.trim();
  if (!q) {
    await loadLibrary(true, opts);
    return;
  }
  if (!reset && (!cur.searchHasMore || !cur.searchNextCursor || cur.loadingMore)) {
    return;
  }

  const epoch = reset ? ++listEpoch : listEpoch;
  const startCursor = reset ? undefined : cur.searchNextCursor;
  const targetLimit = Math.max(1, opts.limit ?? LIST_PAGE_LIMIT);
  const startMs = performance.now();
  libraryStore.update((s) => ({
    ...s,
    loading: reset && !opts.preserveSelection,
    loadingMore: !reset,
    error: null,
  }));

  const inTrash = cur.selection.kind === "bucket" && cur.selection.bucket === "trash";
  const { scope, smartFilterId } = buildScopeForSelection(cur.selection);

  try {
    if (reset) {
      const win = await fetchSearchWindow(cur, targetLimit, epoch);
      if (!win) return;
      const latest = libraryStore.get();
      const prevSel = latest.selectedPaperId;
      const keepPrev = Boolean(opts.preserveSelection && prevSel);

      if (win.kind === "passage") {
        const nextSel = keepPrev ? prevSel : win.passageHits[0]?.paperId ?? null;
        const visibleSet = new Set(win.passageHits.map((h) => h.paperId));
        const prunedMulti = latest.selectedPaperIds.filter((id) => visibleSet.has(id));
        libraryStore.update((s) => ({
          ...s,
          passageHits: win.passageHits,
          searchHits: [],
          searchNextCursor: win.nextCursor,
          searchHasMore: win.hasMore,
          searchTotal: win.total,
          searchLatencyMs: win.latencyMs,
          searchWarnings: win.warnings,
          searchMatchAnyTerms: win.matchAnyTerms ?? [],
          loading: false,
          loadingMore: false,
          selectedPaperId: nextSel,
          selectedPaperIds: prunedMulti,
          multiSelectMode: prunedMulti.length > 0 && s.multiSelectMode,
        }));
        if (!opts.preserveSelection && nextSel) {
          void loadPaperDetail(nextSel);
        }
        return;
      }

      const nextSel = keepPrev ? prevSel : win.searchHits[0]?.paperId ?? null;
      const visibleSet = new Set(win.searchHits.map((h) => h.paperId));
      const prunedMulti = latest.selectedPaperIds.filter((id) => visibleSet.has(id));
      libraryStore.update((s) => ({
        ...s,
        searchHits: win.searchHits,
        passageHits: [],
        searchNextCursor: win.nextCursor,
        searchHasMore: win.hasMore,
        searchTotal: win.total,
        searchLatencyMs: win.latencyMs,
        searchWarnings: win.warnings,
        searchMatchAnyTerms: win.matchAnyTerms ?? [],
        loading: false,
        loadingMore: false,
        selectedPaperId: nextSel,
        selectedPaperIds: prunedMulti,
        multiSelectMode: prunedMulti.length > 0 && s.multiSelectMode,
      }));
      if (!opts.preserveSelection && nextSel) {
        void loadPaperDetail(nextSel);
      }
      return;
    }

    const requestLimit = Math.min(targetLimit, MAX_PAGE_LIMIT);
    if (inTrash) {
      const res = await getOpClient().paper.list({
        scope: { filter: q },
        sort: cur.sort,
        onlyDeleted: true,
        page: {
          limit: requestLimit,
          cursor: startCursor,
        },
      });
      const latest = libraryStore.get();
      if (epoch !== listEpoch || latest.searchNextCursor !== startCursor) return;
      const elapsed = Math.max(1, Math.round(performance.now() - startMs));
      const incoming = (res.data ?? []).map(summaryToSearchHit);
      const merged = [...latest.searchHits, ...incoming];

      libraryStore.update((s) => ({
        ...s,
        searchHits: merged,
        passageHits: [],
        searchNextCursor: res.nextCursor,
        searchHasMore: Boolean(res.nextCursor),
        searchTotal: res.total ?? merged.length,
        searchLatencyMs: elapsed,
        searchWarnings: [],
        loading: false,
        loadingMore: false,
      }));
      return;
    }

    if (cur.searchGrouping === "passage") {
      const res = await getOpClient().passage.search({
        query: q,
        scope,
        smartFilterId,
        matchAny: cur.searchMatchAny || undefined,
        page: {
          limit: requestLimit,
          cursor: startCursor,
        },
      });
      const latest = libraryStore.get();
      if (epoch !== listEpoch || latest.searchNextCursor !== startCursor) return;
      const elapsed = Math.max(1, Math.round(performance.now() - startMs));
      const incoming = res.data ?? [];
      const merged = [...latest.passageHits, ...incoming];

      libraryStore.update((s) => ({
        ...s,
        passageHits: merged,
        searchHits: [],
        searchNextCursor: res.nextCursor,
        searchHasMore: Boolean(res.nextCursor),
        searchTotal: res.totalCandidates ?? merged.length,
        searchLatencyMs: elapsed,
        searchWarnings: res.warnings ?? [],
        loading: false,
        loadingMore: false,
      }));
      return;
    }

    const res = await getOpClient().paper.search({
      query: q,
      scope,
      smartFilterId,
      matchAny: cur.searchMatchAny || undefined,
      page: {
        limit: requestLimit,
        cursor: startCursor,
      },
    });
    const latest = libraryStore.get();
    if (epoch !== listEpoch || latest.searchNextCursor !== startCursor) return;
    const elapsed = Math.max(1, Math.round(performance.now() - startMs));
    const incoming = res.data ?? [];
    const merged = [...latest.searchHits, ...incoming];

    libraryStore.update((s) => ({
      ...s,
      searchHits: merged,
      passageHits: [],
      searchNextCursor: res.nextCursor,
      searchHasMore: Boolean(res.nextCursor),
      searchTotal: res.total ?? merged.length,
      searchLatencyMs: elapsed,
      searchWarnings: res.warnings ?? [],
      loading: false,
      loadingMore: false,
    }));
  } catch (err) {
    if (epoch !== listEpoch) return;
    libraryStore.update((s) => ({
      ...s,
      loading: false,
      loadingMore: false,
      error: formatOpError(err),
    }));
  }
}

export async function loadPaperDetail(
  paperId: string,
  opts: { keepSelectionIfError?: boolean; skipExtraction?: boolean } = {},
): Promise<void> {
  if (!paperId) {
    bumpDetailExtractionSeq();
    libraryStore.update((s) => ({
      ...s,
      detailPaper: null,
      detailLoading: false,
      detailError: null,
      detailExtraction: null,
      detailRelated: [],
      detailDuplicates: [],
      detailBibtex: null,
    }));
    return;
  }

  const epoch = ++detailEpoch;
  if (!opts.skipExtraction) {
    bumpDetailExtractionSeq();
  }
  const sel = libraryStore.get().selection;
  const includeTrash = sel.kind === "bucket" && sel.bucket === "trash";
  const changingPaper = libraryStore.get().detailPaper?.id !== paperId;

  libraryStore.update((s) => ({
    ...s,
    detailLoading: true,
    detailError: null,
    ...(changingPaper
      ? {
          detailPaper: null,
          detailExtraction: null,
          detailRelated: [],
          detailDuplicates: [],
          detailBibtex: null,
        }
      : {}),
  }));

  try {
    const paper = await getOpClient().paper.get({
      selector: { id: paperId },
      includeTrash,
    });
    if (epoch !== detailEpoch) return;
    libraryStore.update((s) => ({
      ...s,
      detailPaper: paper,
      detailLoading: false,
      detailError: null,
    }));

    void loadSecondaryPaperData(paperId, epoch, Boolean(opts.skipExtraction));
  } catch (err) {
    if (epoch !== detailEpoch) return;
    const code = parseOpError(err).code;
    if (code === "notFound") {
      libraryStore.update((s) => ({
        ...s,
        selectedPaperId: s.selectedPaperId === paperId ? null : s.selectedPaperId,
        detailPaper: null,
        detailLoading: false,
        detailError: opts.keepSelectionIfError ? null : formatOpError(err),
      }));
      return;
    }
    libraryStore.update((s) => ({
      ...s,
      detailPaper: null,
      detailLoading: false,
      detailError: formatOpError(err),
    }));
  }
}

async function loadSidebarMetadata(epoch: number): Promise<void> {
  const client = getOpClient();
  const [countsRes, colsRes, tagsRes, filtersRes] = await Promise.allSettled([
    client.paper.counts({}),
    client.collection.list({}),
    client.tag.list({}),
    client.smartFilter.list({}),
  ]);
  if (epoch !== listEpoch) return;

  libraryStore.update((s) => {
    const nextCollections: SidebarCollectionSummary[] =
      colsRes.status === "fulfilled"
        ? (colsRes.value.collections ?? []).map((c: CollectionView) => ({
            id: c.id,
            parentId: c.parentId || undefined,
            name: c.name,
            position: c.position,
            count: c.count,
            isPrivate: Boolean(c.defaultPrivate),
            revision: c.revision,
          }))
        : [];
    const nextSmartFilters: SmartFilterDef[] =
      filtersRes.status === "fulfilled"
        ? (filtersRes.value.items ?? []).map((f) => ({
            id: f.id,
            parentId: f.parentId || undefined,
            name: f.name,
            query: f.query,
            revision: f.revision,
          }))
        : [];

    // Auto-expand parent folders/filters on first load while respecting subsequent user collapses.
    const nextExpandedCols =
      s.collections.length === 0 && s.expandedCollectionIds.length === 0
        ? nextCollections.filter((c) => nextCollections.some((ch) => ch.parentId === c.id)).map((c) => c.id)
        : s.expandedCollectionIds;
    const nextExpandedFilters =
      s.smartFilters.length === 0 && s.expandedSmartFilterIds.length === 0
        ? nextSmartFilters.filter((f) => nextSmartFilters.some((ch) => ch.parentId === f.id)).map((f) => f.id)
        : s.expandedSmartFilterIds;

    return {
      ...s,
      allTotal: countsRes.status === "fulfilled" ? countsRes.value.all : null,
      unreadCount: countsRes.status === "fulfilled" ? countsRes.value.unread : null,
      needsReviewCount: countsRes.status === "fulfilled" ? countsRes.value.needsReview : null,
      mcpAddedCount: countsRes.status === "fulfilled" ? countsRes.value.mcpAdded : null,
      trashCount: countsRes.status === "fulfilled" ? countsRes.value.trash : null,
      collections: nextCollections,
      tags:
        tagsRes.status === "fulfilled"
          ? (tagsRes.value.tags ?? []).map((t, idx) => ({
              id: t.id,
              name: t.name,
              color: resolveTagColor(t.color, idx),
              count: t.count,
              revision: t.revision,
            }))
          : [],
      smartFilters: nextSmartFilters,
      expandedCollectionIds: nextExpandedCols,
      expandedSmartFilterIds: nextExpandedFilters,
    };
  });
}

async function loadSecondaryPaperData(
  paperId: string,
  epoch: number,
  skipExtraction = false,
): Promise<void> {
  const client = getOpClient();
  if (!skipExtraction) {
    void loadDetailExtraction(paperId);
  }
  const [relRes, citeRes, dupRes] = await Promise.allSettled([
    client.paper.related({ paper: { id: paperId }, limit: 8 }),
    client.citation.export({ scope: { ids: [paperId] }, format: "bibtex" }),
    client.paper.duplicates({ selector: { id: paperId } }),
  ]);
  if (epoch !== detailEpoch) return;
  libraryStore.update((s) => ({
    ...s,
    detailRelated: relRes.status === "fulfilled" ? relRes.value.data ?? [] : [],
    detailDuplicates: dupRes.status === "fulfilled" ? dupRes.value.items ?? [] : [],
    detailBibtex: citeRes.status === "fulfilled" ? citeRes.value.text : null,
  }));
}

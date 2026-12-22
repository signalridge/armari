import { isMyGo } from "mygo-runtime";
import { getOpClient, getOpClientAuthHeaders } from "../../../api/client";
import { openPDF, pdfAttachmentURL, resolveLocator, type PDFViewer } from "../engine";
import type {
  AnnotationColor,
  FontStatus,
  LocatorResolution,
  NormalizedRect,
  OutlineNode,
  PageLink,
  PaperSurfaceMode,
  ReaderSidebarTab,
  ReaderTab,
  ReaderTool,
  ReadingPosition,
  SearchMatch,
  ZoomPreset,
} from "../engine/types";
import { createStore } from "../../../ui/store";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import type { Locator } from "../../../api/locator";
import { useMessages } from "../../../i18n/i18n";
import { resolveHostPlatform, sanitizeExternalLinkUrl } from "../engine/url";
import { listAnnotations, listNotes } from "./annotationsState";

const POSITION_STORAGE_KEY = "armari.reader.positions.v1";
const PAPER_SURFACE_STORAGE_KEY = "armari.reader.paperSurface.v1";
const MAX_SAVED_POSITIONS = 200;
const POSITION_PERSIST_DEBOUNCE_MS = 250;

let positionPersistTimer: ReturnType<typeof setTimeout> | null = null;
let pendingPositionsToPersist: Record<string, ReadingPosition> | null = null;

function pruneSavedPositions(map: Record<string, ReadingPosition>): Record<string, ReadingPosition> {
  const entries = Object.entries(map);
  if (entries.length <= MAX_SAVED_POSITIONS) return map;
  entries.sort((a, b) => (b[1]?.updatedAt ?? 0) - (a[1]?.updatedAt ?? 0));
  return Object.fromEntries(entries.slice(0, MAX_SAVED_POSITIONS));
}

function loadSavedPositions(): Record<string, ReadingPosition> {
  if (typeof localStorage === "undefined") return {};
  try {
    const raw = localStorage.getItem(POSITION_STORAGE_KEY);
    if (!raw) return {};
    const parsed = JSON.parse(raw) as Record<string, ReadingPosition>;
    return parsed && typeof parsed === "object" ? pruneSavedPositions(parsed) : {};
  } catch {
    return {};
  }
}

function persistPositions(map: Record<string, ReadingPosition>): void {
  if (positionPersistTimer !== null) {
    clearTimeout(positionPersistTimer);
    positionPersistTimer = null;
  }
  pendingPositionsToPersist = null;
  if (typeof localStorage === "undefined") return;
  try {
    localStorage.setItem(POSITION_STORAGE_KEY, JSON.stringify(pruneSavedPositions(map)));
  } catch {
    // Ignore storage quota errors in restricted WebViews.
  }
}

function schedulePersistPositions(map: Record<string, ReadingPosition>): void {
  pendingPositionsToPersist = map;
  if (positionPersistTimer !== null) {
    clearTimeout(positionPersistTimer);
  }
  positionPersistTimer = setTimeout(() => {
    const toWrite = pendingPositionsToPersist;
    positionPersistTimer = null;
    pendingPositionsToPersist = null;
    if (toWrite) persistPositions(toWrite);
  }, POSITION_PERSIST_DEBOUNCE_MS);
}

function flushPendingPositionsPersist(): void {
  if (positionPersistTimer !== null) {
    clearTimeout(positionPersistTimer);
    positionPersistTimer = null;
  }
  if (pendingPositionsToPersist) {
    const toWrite = pendingPositionsToPersist;
    pendingPositionsToPersist = null;
    persistPositions(toWrite);
  }
}

function loadPaperSurface(): PaperSurfaceMode {
  if (typeof localStorage === "undefined") return "white";
  try {
    const raw = localStorage.getItem(PAPER_SURFACE_STORAGE_KEY);
    return raw === "dim" ? "dim" : "white";
  } catch {
    return "white";
  }
}

function persistPaperSurface(mode: PaperSurfaceMode): void {
  if (typeof localStorage === "undefined") return;
  try {
    localStorage.setItem(PAPER_SURFACE_STORAGE_KEY, mode);
  } catch {
    // Ignore storage quota errors.
  }
}

export interface OpenDocumentParams {
  paperId: string;
  attachmentId: string;
  title: string;
  citationKey?: string | null;
  url: string;
  sha256?: string;
  initialLocator?: Locator;
}

export interface RangeStats {
  fetchedBytes: number;
  totalBytes: number;
  requestCount: number;
}

export const rangeStatsStore = createStore<RangeStats>({
  fetchedBytes: 0,
  totalBytes: 0,
  requestCount: 0,
});

export type ReaderActionErrorKind = "annotation" | "render" | "crash";

export interface ReaderNavEntry {
  page: number;
  yPoints?: number | null;
}

export interface ReaderState {
  tabs: ReaderTab[];
  activeTabId: string | null;
  loading: boolean;
  loadError: string | null;
  actionError: string | null;
  actionErrorKind: ReaderActionErrorKind | null;
  viewer: PDFViewer | null;

  numPages: number;
  currentPage: number;
  scrollToPageSeq: number;
  pendingScrollTarget: { seq: number; page: number; yPoints: number | null } | null;
  pageLabels: (string | null)[];
  scale: number;
  zoomPreset: ZoomPreset;
  outline: OutlineNode[];
  pageLinks: Record<number, PageLink[]>;
  navBackStack: ReaderNavEntry[];
  navForwardStack: ReaderNavEntry[];
  pendingExternalUrl: string | null;
  defaultPageSize: { width: number; height: number };
  pageDimensions: Record<number, { width: number; height: number }>;

  fontStatus: FontStatus;
  fontBannerDismissed: boolean;
  paperSurface: PaperSurfaceMode;

  sidebarOpen: boolean;
  sidebarTab: ReaderSidebarTab;
  notesPanelOpen: boolean;
  searchOpen: boolean;

  activeTool: ReaderTool;
  /** Tab the active tool's hint is shown on; null once dismissed or while no annotation tool is armed. */
  toolHintTabId: string | null;
  activeColor: AnnotationColor;
  selectedAnnotationId: string | null;
  editingAnnotationId: string | null;

  searchQuery: string;
  searchCaseSensitive: boolean;
  searching: boolean;
  searchError: string | null;
  searchMatches: SearchMatch[];
  activeSearchMatchIndex: number;
  scrollToSearchMatchSeq: number;

  activeHighlight: {
    pageIndex: number;
    rects: NormalizedRect[];
    pulseKey: number;
  } | null;

  locatorBanner: {
    status: LocatorResolution["status"];
    messageKey: string;
    page: number;
  } | null;

  positionsByAttachment: Record<string, ReadingPosition>;
}

const DEFAULT_FONT_STATUS: FontStatus = {
  available: true,
  missingCharsets: [],
  loadedFamilies: [],
};

const DEFAULT_PAGE_SIZE = { width: 612, height: 792 };

/** Width at or below which the reader sidebar overlays the page instead of sharing the row (mirrors reader-layer.css). */
export const READER_SIDEBAR_OVERLAY_MAX = 760;

/** True when the viewport is narrow enough for the overlay sidebar. */
export function isNarrowReader(): boolean {
  return typeof window !== "undefined" && window.innerWidth > 0 && window.innerWidth <= READER_SIDEBAR_OVERLAY_MAX;
}

/** Selector of the toolbar button that toggles the sidebar (focus returns here when the overlay closes). */
export const READER_SIDEBAR_TOGGLE_SELECTOR = '[data-action="toggle-reader-sidebar"]';

/**
 * Closes the sidebar when it is the narrow overlay; returns whether it did. With `returnFocus` the
 * toolbar toggle takes focus, so Escape leaves the keyboard where the user opened the overlay.
 */
export function closeReaderOverlaySidebar(returnFocus: boolean): boolean {
  if (!isNarrowReader() || !readerStore.get().sidebarOpen) return false;
  readerStore.update((s) => ({ ...s, sidebarOpen: false }));
  if (returnFocus && typeof document !== "undefined") {
    document.querySelector<HTMLElement>(READER_SIDEBAR_TOGGLE_SELECTOR)?.focus();
  }
  return true;
}

const initialReaderState = (): ReaderState => ({
  tabs: [],
  activeTabId: null,
  loading: false,
  loadError: null,
  actionError: null,
  actionErrorKind: null,
  viewer: null,
  numPages: 0,
  currentPage: 1,
  scrollToPageSeq: 0,
  pendingScrollTarget: null,
  pageLabels: [],
  scale: 1.25,
  zoomPreset: "custom",
  outline: [],
  pageLinks: {},
  navBackStack: [],
  navForwardStack: [],
  pendingExternalUrl: null,
  defaultPageSize: { ...DEFAULT_PAGE_SIZE },
  pageDimensions: {},
  fontStatus: DEFAULT_FONT_STATUS,
  fontBannerDismissed: false,
  paperSurface: loadPaperSurface(),
  // Below the overlay breakpoint the sidebar floats over the page, so it starts closed.
  sidebarOpen: !isNarrowReader(),
  sidebarTab: "outline",
  notesPanelOpen: false,
  searchOpen: false,
  activeTool: "select",
  toolHintTabId: null,
  activeColor: "key",
  selectedAnnotationId: null,
  editingAnnotationId: null,
  searchQuery: "",
  searchCaseSensitive: false,
  searching: false,
  searchError: null,
  searchMatches: [],
  activeSearchMatchIndex: -1,
  scrollToSearchMatchSeq: 0,
  activeHighlight: null,
  locatorBanner: null,
  positionsByAttachment: loadSavedPositions(),
});

export const readerStore = createStore<ReaderState>(initialReaderState());

let openController: AbortController | null = null;
let searchController: AbortController | null = null;
let openSeq = 0;
let searchSeq = 0;
let searchDebounceTimer: ReturnType<typeof setTimeout> | null = null;
let highlightTimer: ReturnType<typeof setTimeout> | undefined;
let targetResolveSeq = 0;

export type OpenPDFFn = typeof openPDF;
let openPdfImpl: OpenPDFFn = openPDF;

export function setOpenPDFForTests(fn: OpenPDFFn | null): void {
  openPdfImpl = fn ?? openPDF;
}

export async function resetReaderForSwitch(): Promise<void> {
  if (highlightTimer !== undefined) {
    clearTimeout(highlightTimer);
    highlightTimer = undefined;
  }
  flushPendingPositionsPersist();
  clearSearch(true);
  await closeActiveViewer();
  readerStore.set(initialReaderState());
}

export async function resetReaderStateForTests(): Promise<void> {
  await resetReaderForSwitch();
}

registerLibraryScopedReset(resetReaderForSwitch);

export function getActiveTab(): ReaderTab | null {
  const s = readerStore.get();
  return s.tabs.find((t) => t.id === s.activeTabId) ?? null;
}

/**
 * Re-reads the open reader tab's notes and annotations when a `paper` event names its paper (or names
 * none), so a note or highlight added from the CLI or another window shows up without reopening.
 */
export async function refreshReaderOnPaperEvent(changedIds?: string[]): Promise<void> {
  const tab = getActiveTab();
  if (!tab) return;
  if (changedIds && changedIds.length > 0 && !changedIds.includes(tab.paperId)) return;
  await Promise.all([
    listAnnotations(tab.attachmentId).catch(() => {}),
    listNotes(tab.paperId).catch(() => {}),
  ]);
}

function clampScaleValue(nextScale: number): number {
  return Math.max(0.4, Math.min(4.0, Math.round(nextScale * 100) / 100));
}

function measureEffectiveViewportWidth(explicitWidthPx?: number): number {
  if (explicitWidthPx && explicitWidthPx > 0) return explicitWidthPx;
  if (typeof document !== "undefined" && typeof document.querySelector === "function") {
    const vp = document.querySelector<HTMLElement>(".reader-viewport");
    if (vp && vp.clientWidth > 0) return vp.clientWidth;
  }
  const cur = readerStore.get();
  if (typeof window !== "undefined" && window.innerWidth > 0) {
    return Math.max(240, window.innerWidth - (cur.sidebarOpen && !isNarrowReader() ? 260 : 0) - (cur.notesPanelOpen ? 340 : 0));
  }
  return 960;
}

export function computeInitialTabZoom(
  attachmentId: string,
  pageWidthPts: number,
  viewportWidthPx?: number,
): { scale: number; zoomPreset: ZoomPreset } {
  const saved = readerStore.get().positionsByAttachment[attachmentId];
  const vpW = measureEffectiveViewportWidth(viewportWidthPx);
  const availW = Math.max(200, vpW - 48);

  if (saved && saved.scale > 0) {
    if (saved.zoomPreset === "fit-width") {
      return { scale: clampScaleValue(availW / Math.max(1, pageWidthPts)), zoomPreset: "fit-width" };
    }
    return { scale: saved.scale, zoomPreset: saved.zoomPreset };
  }

  const defaultScale = 1.25;
  if (pageWidthPts * defaultScale > availW) {
    return { scale: clampScaleValue(availW / Math.max(1, pageWidthPts)), zoomPreset: "fit-width" };
  }
  return { scale: defaultScale, zoomPreset: "custom" };
}

export function autoFitViewportIfNeeded(viewportWidthPx: number): void {
  if (viewportWidthPx <= 0) return;
  const s = readerStore.get();
  const tab = getActiveTab();
  if (!tab || s.numPages <= 0) return;
  const saved = s.positionsByAttachment[tab.attachmentId];
  if (saved && saved.zoomPreset !== "fit-width") return;

  const dims = s.pageDimensions[s.currentPage] ?? s.defaultPageSize;
  const availW = Math.max(200, viewportWidthPx - 48);
  const needsFit = saved?.zoomPreset === "fit-width" || dims.width * s.scale > availW;
  if (!needsFit) return;

  const targetScale = clampScaleValue(availW / Math.max(1, dims.width));
  if (Math.abs(targetScale - s.scale) < 0.01 && s.zoomPreset === "fit-width") return;
  readerStore.update((cur) => ({
    ...cur,
    scale: targetScale,
    zoomPreset: "fit-width",
  }));
}

export function getPageLabel(pageIndex: number): string | null {
  return readerStore.get().pageLabels[pageIndex] ?? null;
}

export async function buildAttachmentUrl(attachmentId: string, overrideUrl?: string): Promise<string> {
  if (overrideUrl) return overrideUrl;
  const platform = await resolveHostPlatform();
  return pdfAttachmentURL(attachmentId, platform, isMyGo() ? "desktop" : "http");
}

function buildUpdatedPositions(
  prev: Record<string, ReadingPosition>,
  attachmentId: string,
  page: number,
  scale: number,
  zoomPreset: ZoomPreset,
): Record<string, ReadingPosition> {
  return pruneSavedPositions({
    ...prev,
    [attachmentId]: {
      page,
      scale,
      zoomPreset,
      updatedAt: Date.now(),
    },
  });
}

function saveReadingPosition(options?: { deferPersist?: boolean }): void {
  const s = readerStore.get();
  const tab = getActiveTab();
  if (!tab || s.numPages <= 0) return;
  const nextMap = buildUpdatedPositions(
    s.positionsByAttachment,
    tab.attachmentId,
    s.currentPage,
    s.scale,
    s.zoomPreset,
  );
  readerStore.update((cur) => ({ ...cur, positionsByAttachment: nextMap }));
  if (options?.deferPersist) {
    schedulePersistPositions(nextMap);
  } else {
    persistPositions(nextMap);
  }
}

export async function openReaderTarget(params: {
  paperId: string;
  attachmentId?: string;
  page?: number;
  locator?: Locator | null;
  noAttachmentMessage?: string;
}): Promise<void> {
  const seq = ++targetResolveSeq;
  try {
    const paper = await getOpClient().paper.get({ selector: { id: params.paperId } });
    if (seq !== targetResolveSeq) return;

    const attachments = paper.attachments ?? [];
    const wantedAttId = params.attachmentId || params.locator?.attachment_id || "";
    const targetAtt =
      (wantedAttId
        ? attachments.find((a) => a.id === wantedAttId)
        : undefined) ??
      attachments.find((a) => a.role === "main" && a.contentType === "application/pdf") ??
      attachments.find((a) => a.contentType === "application/pdf") ??
      attachments.find((a) => a.role === "main") ??
      attachments[0];

    if (!targetAtt) {
      await closeActiveViewer();
      readerStore.update((s) => ({
        ...s,
        loadError: params.noAttachmentMessage ?? useMessages().m.readerNoPdfAttachment(),
      }));
      return;
    }

    const url = await buildAttachmentUrl(targetAtt.id);
    if (seq !== targetResolveSeq) return;

    const initialLocator: Locator | undefined = params.locator
      ? {
          ...params.locator,
          attachment_id: params.locator.attachment_id || targetAtt.id,
          sha256: params.locator.sha256 ?? "",
        }
      : params.page && params.page >= 1
        ? {
            attachment_id: targetAtt.id,
            sha256: targetAtt.sha256,
            page_index: Math.trunc(params.page) - 1,
          }
        : undefined;

    await openDocument({
      paperId: paper.id,
      attachmentId: targetAtt.id,
      title: paper.title,
      citationKey: paper.citationKey ?? null,
      url,
      sha256: targetAtt.sha256,
      initialLocator,
    });
  } catch (err) {
    if (seq !== targetResolveSeq) return;
    readerStore.update((s) => ({
      ...s,
      loadError: err instanceof Error ? err.message : String(err),
    }));
  }
}

export async function openDocument(params: OpenDocumentParams): Promise<void> {
  const s = readerStore.get();
  const existing = s.tabs.find((t) => t.attachmentId === params.attachmentId);
  const nextSha = params.sha256 ?? "";
  const shaChanged = Boolean(existing && existing.sha256 !== nextSha);
  const isAlreadyActive =
    Boolean(existing) &&
    s.activeTabId === existing?.id &&
    s.viewer !== null &&
    !shaChanged;

  let tab: ReaderTab;
  let nextTabs = [...s.tabs];
  if (existing) {
    tab = {
      ...existing,
      paperId: params.paperId,
      url: params.url,
      sha256: nextSha,
      title: params.title || existing.title,
      citationKey:
        params.citationKey !== undefined ? params.citationKey : existing.citationKey,
    };
    nextTabs = nextTabs.map((t) => (t.id === tab.id ? tab : t));
  } else {
    tab = {
      id: `tab-${params.attachmentId}`,
      paperId: params.paperId,
      attachmentId: params.attachmentId,
      title: params.title,
      citationKey: params.citationKey ?? null,
      url: params.url,
      sha256: nextSha,
    };
    nextTabs.push(tab);
  }

  readerStore.update((cur) => ({
    ...cur,
    tabs: nextTabs,
    activeTabId: tab.id,
  }));

  if (isAlreadyActive) {
    if (params.initialLocator) {
      await navigateToLocator(params.initialLocator);
    }
    return;
  }

  await loadTab(tab, params.initialLocator);
}

export async function switchTab(tabId: string): Promise<void> {
  const s = readerStore.get();
  if (s.activeTabId === tabId && s.viewer) return;
  const target = s.tabs.find((t) => t.id === tabId);
  if (!target) return;
  saveReadingPosition();
  readerStore.update((cur) => ({ ...cur, activeTabId: target.id }));
  await loadTab(target);
}

/**
 * Retry action of the render-failed banner. Lightweight first: reset the viewer's crash
 * budget and, if the live worker no longer holds the document, re-open it there, then clear
 * the banner so the viewport re-renders the visible pages (search, highlights and edits
 * survive). Falls back to reloading the whole tab if the viewer cannot recover.
 */
export async function retryActiveDocument(): Promise<void> {
  const tab = getActiveTab();
  if (!tab) return;
  const viewer = readerStore.get().viewer;
  if (viewer?.retryAfterCrash) {
    try {
      await viewer.retryAfterCrash();
      dismissActionError();
      return;
    } catch {
      // Fall through to a full reload.
    }
  }
  saveReadingPosition();
  await loadTab(tab);
}

export async function closeTab(tabId: string): Promise<void> {
  const s = readerStore.get();
  const idx = s.tabs.findIndex((t) => t.id === tabId);
  if (idx === -1) return;
  const wasActive = s.activeTabId === tabId;
  if (wasActive) {
    saveReadingPosition();
  }
  const nextTabs = s.tabs.filter((t) => t.id !== tabId);
  if (!wasActive) {
    readerStore.update((cur) => ({ ...cur, tabs: nextTabs }));
    return;
  }
  if (nextTabs.length === 0) {
    readerStore.update((cur) => ({ ...cur, tabs: nextTabs, activeTabId: null }));
    await closeActiveViewer();
    return;
  }
  const next = nextTabs[Math.min(idx, nextTabs.length - 1)]!;
  readerStore.update((cur) => ({ ...cur, tabs: nextTabs, activeTabId: next.id }));
  await loadTab(next);
}

export async function closeActiveViewer(): Promise<void> {
  cancelSearchDebounce();
  targetResolveSeq += 1;
  openSeq += 1;
  searchSeq += 1;
  if (openController) {
    openController.abort();
    openController = null;
  }
  if (searchController) {
    searchController.abort();
    searchController = null;
  }
  flushPendingPositionsPersist();
  const old = readerStore.get().viewer;
  rangeStatsStore.set({ fetchedBytes: 0, totalBytes: 0, requestCount: 0 });
  readerStore.update((s) => ({
    ...s,
    loading: false,
    loadError: null,
    actionError: null,
    actionErrorKind: null,
    viewer: null,
    numPages: 0,
    currentPage: 1,
    pendingScrollTarget: null,
    pageLabels: [],
    outline: [],
    pageLinks: {},
    navBackStack: [],
    navForwardStack: [],
    pendingExternalUrl: null,
    defaultPageSize: { ...DEFAULT_PAGE_SIZE },
    pageDimensions: {},
    searchMatches: [],
    activeSearchMatchIndex: -1,
    searching: false,
    searchError: null,
    activeHighlight: null,
    locatorBanner: null,
    selectedAnnotationId: null,
    editingAnnotationId: null,
  }));
  if (old) {
    await old.close().catch(() => {});
  }
}

async function loadTab(tab: ReaderTab, initialLocator?: Locator): Promise<void> {
  cancelSearchDebounce();
  const seq = ++openSeq;
  searchSeq += 1;
  if (searchController) {
    searchController.abort();
    searchController = null;
  }
  const ac = new AbortController();
  if (openController) {
    openController.abort();
  }
  openController = ac;

  const old = readerStore.get().viewer;
  const saved = readerStore.get().positionsByAttachment[tab.attachmentId];
  const startPage = initialLocator ? initialLocator.page_index + 1 : saved?.page ?? 1;

  const initialZoom = computeInitialTabZoom(tab.attachmentId, DEFAULT_PAGE_SIZE.width);
  rangeStatsStore.set({ fetchedBytes: 0, totalBytes: 0, requestCount: 0 });
  readerStore.update((s) => ({
    ...s,
    loading: true,
    loadError: null,
    actionError: null,
    actionErrorKind: null,
    viewer: null,
    numPages: 0,
    currentPage: 1,
    pendingScrollTarget: null,
    pageLabels: [],
    outline: [],
    pageLinks: {},
    navBackStack: [],
    navForwardStack: [],
    pendingExternalUrl: null,
    defaultPageSize: { ...DEFAULT_PAGE_SIZE },
    pageDimensions: {},
    searchMatches: [],
    activeSearchMatchIndex: -1,
    searching: false,
    searchError: null,
    activeHighlight: null,
    locatorBanner: null,
    selectedAnnotationId: null,
    editingAnnotationId: null,
    fontBannerDismissed: false,
    scale: initialZoom.scale,
    zoomPreset: initialZoom.zoomPreset,
  }));

  const isStale = (): boolean => {
    const cur = readerStore.get();
    return seq !== openSeq || ac.signal.aborted || cur.activeTabId !== tab.id;
  };

  try {
    if (old) {
      await old.close().catch(() => {});
    }
    if (isStale()) return;

    void listAnnotations(tab.attachmentId).catch(() => {});
    void listNotes(tab.paperId).catch(() => {});

    const authHeaders = getOpClientAuthHeaders();
    const v = await openPdfImpl(null, tab.url, {
      initialPage: startPage,
      scale: readerStore.get().scale,
      renderMode: "managed",
      signal: ac.signal,
      headers: authHeaders,
      onFontStatus: (fontStatus) => {
        if (isStale()) return;
        readerStore.update((s) => ({ ...s, fontStatus }));
      },
      onDocumentLoaded: (info) => {
        if (isStale()) return;
        rangeStatsStore.set({
          fetchedBytes: 0,
          totalBytes: info.totalBytes,
          requestCount: 0,
        });
        readerStore.update((s) => ({
          ...s,
          numPages: info.numPages,
        }));
      },
      onChunk: (chunk) => {
        if (isStale()) return;
        rangeStatsStore.update((cur) => ({
          fetchedBytes: cur.fetchedBytes + chunk.bytes,
          totalBytes: chunk.total,
          requestCount: cur.requestCount + 1,
        }));
      },
    });

    if (isStale()) {
      await v.close().catch(() => {});
      return;
    }

    const firstPageDims = await v.getPageDimensions(1).catch(() => null);
    if (isStale()) {
      await v.close().catch(() => {});
      return;
    }
    const defaultPageSize =
      firstPageDims && firstPageDims.width > 0 && firstPageDims.height > 0
        ? { width: firstPageDims.width, height: firstPageDims.height }
        : { ...DEFAULT_PAGE_SIZE };

    const resolvedZoom = computeInitialTabZoom(tab.attachmentId, defaultPageSize.width);
    const clampedStart = Math.max(1, Math.min(v.numPages || 1, startPage));
    rangeStatsStore.set({
      fetchedBytes: v.fetchedBytes,
      totalBytes: v.totalBytes,
      requestCount: v.rangeRequestCount,
    });
    readerStore.update((s) => ({
      ...s,
      viewer: v,
      numPages: v.numPages,
      currentPage: clampedStart,
      scrollToPageSeq: s.scrollToPageSeq + 1,
      fontStatus: v.fontStatus,
      defaultPageSize,
      pageDimensions: firstPageDims ? { 1: defaultPageSize } : s.pageDimensions,
      scale: resolvedZoom.scale,
      zoomPreset: resolvedZoom.zoomPreset,
    }));

    const [loadedOutline, loadedLabels] = await Promise.all([
      v.getOutline().catch(() => [] as OutlineNode[]),
      v.getPageLabels().catch(() => [] as (string | null)[]),
    ]);
    if (isStale()) return;

    readerStore.update((s) => ({
      ...s,
      outline: loadedOutline,
      pageLabels: loadedLabels,
    }));

    if (initialLocator && !isStale()) {
      await navigateToLocator(initialLocator);
    }
  } catch (err) {
    if (isStale()) return;
    if (err instanceof DOMException && err.name === "AbortError") {
      return;
    }
    readerStore.update((s) => ({
      ...s,
      loadError: err instanceof Error ? err.message : String(err),
    }));
  } finally {
    if (openController === ac) {
      openController = null;
    }
    if (seq === openSeq) {
      readerStore.update((s) => ({ ...s, loading: false }));
    }
  }
}

export function goToPage(page: number, syncScroll = true): void {
  const s = readerStore.get();
  if (s.numPages <= 0) return;
  const clamped = Math.max(1, Math.min(s.numPages, Math.trunc(page) || 1));
  const tab = getActiveTab();
  const nextMap = tab
    ? buildUpdatedPositions(s.positionsByAttachment, tab.attachmentId, clamped, s.scale, s.zoomPreset)
    : s.positionsByAttachment;
  readerStore.update((cur) => ({
    ...cur,
    currentPage: clamped,
    scrollToPageSeq: syncScroll ? cur.scrollToPageSeq + 1 : cur.scrollToPageSeq,
    pendingScrollTarget: syncScroll ? null : cur.pendingScrollTarget,
    positionsByAttachment: nextMap,
  }));
  if (tab) {
    schedulePersistPositions(nextMap);
  }
}

const MAX_NAV_HISTORY = 50;
const pageLinksInFlight = new Set<string>();

function estimateCurrentPageYPoints(state: ReaderState): number | null {
  if (typeof document === "undefined" || typeof document.querySelector !== "function") return null;
  const vp = document.querySelector<HTMLElement>(".reader-viewport");
  const frame = document.querySelector<HTMLElement>(`.reader-page-frame[data-page="${state.currentPage}"]`);
  if (!vp || !frame || typeof vp.getBoundingClientRect !== "function" || typeof frame.getBoundingClientRect !== "function") {
    return null;
  }
  const offsetPx = vp.getBoundingClientRect().top - frame.getBoundingClientRect().top;
  return Math.max(0, Math.round(offsetPx / Math.max(0.1, state.scale)));
}

function jumpToEntryWithTarget(
  entry: ReaderNavEntry,
  nextBack: ReaderNavEntry[],
  nextForward: ReaderNavEntry[],
): void {
  const s = readerStore.get();
  if (s.numPages <= 0) return;
  const clamped = Math.max(1, Math.min(s.numPages, Math.trunc(entry.page) || 1));
  const tab = getActiveTab();
  const nextMap = tab
    ? buildUpdatedPositions(s.positionsByAttachment, tab.attachmentId, clamped, s.scale, s.zoomPreset)
    : s.positionsByAttachment;
  const nextSeq = s.scrollToPageSeq + 1;
  readerStore.update((cur) => ({
    ...cur,
    currentPage: clamped,
    scrollToPageSeq: nextSeq,
    pendingScrollTarget:
      entry.yPoints !== undefined && entry.yPoints !== null
        ? { seq: nextSeq, page: clamped, yPoints: entry.yPoints }
        : null,
    navBackStack: nextBack,
    navForwardStack: nextForward,
    positionsByAttachment: nextMap,
  }));
  if (tab) {
    schedulePersistPositions(nextMap);
  }
}

export function canNavigateBack(state: ReaderState = readerStore.get()): boolean {
  return state.navBackStack.length > 0;
}

export function canNavigateForward(state: ReaderState = readerStore.get()): boolean {
  return state.navForwardStack.length > 0;
}

export function navigateWithHistory(
  targetPage: number,
  yPoints?: number | null,
  currentYPoints?: number | null,
): void {
  const s = readerStore.get();
  if (s.numPages <= 0) return;
  const clamped = Math.max(1, Math.min(s.numPages, Math.trunc(targetPage) || 1));
  const curY = currentYPoints !== undefined ? currentYPoints : estimateCurrentPageYPoints(s);
  const currentEntry: ReaderNavEntry = { page: s.currentPage, yPoints: curY };
  const lastBack = s.navBackStack[s.navBackStack.length - 1];
  const isSameAsPrev =
    lastBack && lastBack.page === currentEntry.page && (lastBack.yPoints ?? null) === (currentEntry.yPoints ?? null);
  const nextBack = isSameAsPrev
    ? s.navBackStack
    : [...s.navBackStack.slice(-(MAX_NAV_HISTORY - 1)), currentEntry];
  jumpToEntryWithTarget({ page: clamped, yPoints }, nextBack, []);
}

export function navigateBack(): boolean {
  const s = readerStore.get();
  if (s.navBackStack.length === 0) return false;
  const target = s.navBackStack[s.navBackStack.length - 1]!;
  const currentEntry: ReaderNavEntry = {
    page: s.currentPage,
    yPoints: estimateCurrentPageYPoints(s),
  };
  const nextBack = s.navBackStack.slice(0, -1);
  const nextForward = [...s.navForwardStack.slice(-(MAX_NAV_HISTORY - 1)), currentEntry];
  jumpToEntryWithTarget(target, nextBack, nextForward);
  return true;
}

export function navigateForward(): boolean {
  const s = readerStore.get();
  if (s.navForwardStack.length === 0) return false;
  const target = s.navForwardStack[s.navForwardStack.length - 1]!;
  const currentEntry: ReaderNavEntry = {
    page: s.currentPage,
    yPoints: estimateCurrentPageYPoints(s),
  };
  const nextForward = s.navForwardStack.slice(0, -1);
  const nextBack = [...s.navBackStack.slice(-(MAX_NAV_HISTORY - 1)), currentEntry];
  jumpToEntryWithTarget(target, nextBack, nextForward);
  return true;
}

export async function loadPageLinks(pageIndex: number): Promise<PageLink[]> {
  const s = readerStore.get();
  const viewer = s.viewer;
  const tabId = s.activeTabId;
  if (!viewer?.getPageLinks || !tabId || pageIndex < 0 || pageIndex >= s.numPages) {
    return [];
  }
  const cached = s.pageLinks[pageIndex];
  if (cached) return cached;
  const flightKey = `${tabId}:${pageIndex}`;
  if (pageLinksInFlight.has(flightKey)) return [];
  pageLinksInFlight.add(flightKey);
  try {
    const links = await viewer.getPageLinks(pageIndex);
    const after = readerStore.get();
    if (after.viewer !== viewer || after.activeTabId !== tabId) return [];
    readerStore.update((cur) => ({
      ...cur,
      pageLinks: { ...cur.pageLinks, [pageIndex]: links },
    }));
    return links;
  } catch {
    return [];
  } finally {
    pageLinksInFlight.delete(flightKey);
  }
}

export function requestOpenExternalLink(rawUrl: string): boolean {
  const safe = sanitizeExternalLinkUrl(rawUrl);
  if (!safe) return false;
  readerStore.update((s) => ({ ...s, pendingExternalUrl: safe }));
  return true;
}

export function cancelOpenExternalLink(): void {
  if (!readerStore.get().pendingExternalUrl) return;
  readerStore.update((s) => ({ ...s, pendingExternalUrl: null }));
}

export function confirmOpenExternalLink(
  openFn: (url: string) => void = (u) => {
    if (typeof window !== "undefined" && typeof window.open === "function") {
      window.open(u, "_blank", "noopener,noreferrer");
    }
  },
): string | null {
  const url = readerStore.get().pendingExternalUrl;
  if (!url) return null;
  const safe = sanitizeExternalLinkUrl(url);
  readerStore.update((s) => ({ ...s, pendingExternalUrl: null }));
  if (safe) {
    openFn(safe);
  }
  return safe;
}

export function setCurrentVisiblePage(page: number): void {
  const s = readerStore.get();
  if (s.numPages <= 0) return;
  const clamped = Math.max(1, Math.min(s.numPages, Math.trunc(page) || 1));
  if (clamped === s.currentPage) return;
  const tab = getActiveTab();
  const nextMap = tab
    ? buildUpdatedPositions(s.positionsByAttachment, tab.attachmentId, clamped, s.scale, s.zoomPreset)
    : s.positionsByAttachment;
  readerStore.update((cur) => ({
    ...cur,
    currentPage: clamped,
    positionsByAttachment: nextMap,
  }));
  if (tab) {
    schedulePersistPositions(nextMap);
  }
}

export function nextPage(): void {
  const s = readerStore.get();
  if (s.currentPage < s.numPages) {
    goToPage(s.currentPage + 1);
  }
}

export function prevPage(): void {
  const s = readerStore.get();
  if (s.currentPage > 1) {
    goToPage(s.currentPage - 1);
  }
}

export function persistReadingPosition(): void {
  saveReadingPosition();
}

export function setScale(
  nextScale: number,
  preset: ZoomPreset = "custom",
  options?: { deferPersist?: boolean },
): void {
  const clamped = Math.max(0.4, Math.min(4.0, Math.round(nextScale * 100) / 100));
  const tab = getActiveTab();
  let persistedMap: Record<string, ReadingPosition> | null = null;
  readerStore.update((s) => {
    if (s.scale === clamped && s.zoomPreset === preset) {
      return s;
    }
    if (!tab || s.numPages <= 0) {
      return { ...s, scale: clamped, zoomPreset: preset };
    }
    const nextMap = buildUpdatedPositions(
      s.positionsByAttachment,
      tab.attachmentId,
      s.currentPage,
      clamped,
      preset,
    );
    persistedMap = nextMap;
    return {
      ...s,
      scale: clamped,
      zoomPreset: preset,
      positionsByAttachment: nextMap,
    };
  });
  if (persistedMap && !options?.deferPersist) {
    persistPositions(persistedMap);
  }
}

export function zoomIn(): void {
  setScale(readerStore.get().scale + 0.15, "custom");
}

export function zoomOut(): void {
  setScale(readerStore.get().scale - 0.15, "custom");
}

export function fitWidth(viewportWidthPx: number): void {
  const s = readerStore.get();
  const dims = s.pageDimensions[s.currentPage] ?? s.defaultPageSize;
  const avail = Math.max(200, viewportWidthPx - 48);
  setScale(avail / Math.max(1, dims.width), "fit-width");
}

export function fitPage(viewportWidthPx: number, viewportHeightPx: number): void {
  const s = readerStore.get();
  const dims = s.pageDimensions[s.currentPage] ?? s.defaultPageSize;
  const availW = Math.max(200, viewportWidthPx - 48);
  const availH = Math.max(200, viewportHeightPx - 48);
  const ratio = Math.min(availW / Math.max(1, dims.width), availH / Math.max(1, dims.height));
  setScale(ratio, "fit-page");
}

export function setActiveTool(tool: ReaderTool): void {
  // The hint belongs to the tab where the tool was picked; it does not follow the tool into other tabs.
  readerStore.update((s) => ({ ...s, activeTool: tool, toolHintTabId: tool === "select" ? null : s.activeTabId }));
}

export function dismissToolHint(): void {
  readerStore.update((s) => ({ ...s, toolHintTabId: null }));
}

export function setActiveColor(color: AnnotationColor): void {
  readerStore.update((s) => ({ ...s, activeColor: color }));
}

export function setPaperSurface(mode: PaperSurfaceMode): void {
  persistPaperSurface(mode);
  readerStore.update((s) => ({ ...s, paperSurface: mode }));
}

export function dismissFontWarning(): void {
  readerStore.update((s) => ({ ...s, fontBannerDismissed: true }));
}

export function reportActionError(err: unknown): void {
  const msg = err instanceof Error ? err.message : String(err);
  readerStore.update((s) => ({ ...s, actionError: msg, actionErrorKind: "annotation" }));
}

export function reportRenderError(err: unknown): void {
  const msg = err instanceof Error ? err.message : String(err);
  // A spent crash budget gets its own localized banner text instead of the raw English message.
  const kind: ReaderActionErrorKind =
    typeof err === "object" && err !== null && (err as { code?: unknown }).code === "worker-crashed"
      ? "crash"
      : "render";
  readerStore.update((s) => ({ ...s, actionError: msg, actionErrorKind: kind }));
}

export function dismissActionError(): void {
  readerStore.update((s) => ({ ...s, actionError: null, actionErrorKind: null }));
}

export function recordPageDimensions(page: number, width: number, height: number): void {
  const cur = readerStore.get().pageDimensions[page];
  if (cur && Math.abs(cur.width - width) < 0.01 && Math.abs(cur.height - height) < 0.01) {
    return;
  }
  readerStore.update((s) => ({
    ...s,
    pageDimensions: { ...s.pageDimensions, [page]: { width, height } },
  }));
}

export function pulseHighlight(pageIndex: number, rects: NormalizedRect[]): void {
  if (highlightTimer !== undefined) {
    clearTimeout(highlightTimer);
  }
  readerStore.update((s) => ({
    ...s,
    activeHighlight: {
      pageIndex,
      rects,
      pulseKey: Date.now(),
    },
  }));
  highlightTimer = setTimeout(() => {
    readerStore.update((s) => ({ ...s, activeHighlight: null }));
    highlightTimer = undefined;
  }, 3600);
}

export function dismissLocatorBanner(): void {
  readerStore.update((s) => ({ ...s, locatorBanner: null }));
}

export async function navigateToLocator(
  locator: Locator,
  attachmentLookup?: (attachmentId: string) => OpenDocumentParams | null,
): Promise<LocatorResolution | null> {
  const currentTab = getActiveTab();
  if (currentTab?.attachmentId !== locator.attachment_id && attachmentLookup) {
    const params = attachmentLookup(locator.attachment_id);
    if (params) {
      await openDocument({ ...params, initialLocator: locator });
      return null;
    }
  }

  const s = readerStore.get();
  const v = s.viewer;
  if (!v) return null;

  const targetTabId = s.activeTabId;
  const targetAttId = currentTab?.attachmentId ?? null;
  const currentSha = currentTab?.sha256 ?? "";

  const resolution = await resolveLocator(
    locator,
    currentSha,
    v.numPages,
    async (pageIndex) => {
      const data = await v.getPageTextData(pageIndex);
      return data.items;
    },
  );

  const after = readerStore.get();
  if (
    after.viewer !== v ||
    after.activeTabId !== targetTabId ||
    getActiveTab()?.attachmentId !== targetAttId
  ) {
    return null;
  }

  goToPage(resolution.pageIndex + 1);
  if (resolution.rects.length > 0) {
    pulseHighlight(resolution.pageIndex, resolution.rects);
  } else {
    readerStore.update((cur) => ({ ...cur, activeHighlight: null }));
  }

  readerStore.update((cur) => ({
    ...cur,
    locatorBanner: resolution.warningKey
      ? {
          status: resolution.status,
          messageKey: resolution.warningKey,
          page: resolution.pageIndex + 1,
        }
      : null,
  }));

  return resolution;
}

export function cancelSearchDebounce(): void {
  if (searchDebounceTimer !== null) {
    clearTimeout(searchDebounceTimer);
    searchDebounceTimer = null;
  }
}

export function scheduleSearch(query: string, delayMs = 180): void {
  readerStore.update((s) => ({ ...s, searchQuery: query }));
  cancelSearchDebounce();
  searchDebounceTimer = setTimeout(() => {
    searchDebounceTimer = null;
    void runSearch(query);
  }, delayMs);
}

export async function runSearch(query?: string): Promise<void> {
  cancelSearchDebounce();
  if (query !== undefined) {
    readerStore.update((s) => ({ ...s, searchQuery: query }));
  }
  const seq = ++searchSeq;
  if (searchController) {
    searchController.abort();
    searchController = null;
  }
  const s = readerStore.get();
  const v = s.viewer;
  const trimmed = s.searchQuery.trim();
  const caseSensitive = s.searchCaseSensitive;
  if (!v || !trimmed) {
    readerStore.update((cur) => ({
      ...cur,
      searchMatches: [],
      activeSearchMatchIndex: -1,
      searching: false,
      searchError: null,
    }));
    return;
  }

  const ac = new AbortController();
  searchController = ac;
  const isCurrent = (): boolean => {
    const cur = readerStore.get();
    return (
      !ac.signal.aborted &&
      seq === searchSeq &&
      cur.viewer === v &&
      cur.searchOpen &&
      cur.searchQuery.trim() === trimmed &&
      cur.searchCaseSensitive === caseSensitive
    );
  };

  readerStore.update((cur) => ({
    ...cur,
    searching: true,
    searchError: null,
    searchMatches: [],
    activeSearchMatchIndex: -1,
  }));
  let jumpedToFirstHit = false;
  let lastProgressAt = 0;
  let lastProgressScanned = 0;
  try {
    const results = await v.searchDocument(trimmed, caseSensitive, {
      signal: ac.signal,
      onProgress: (partial, scannedPages, totalPages) => {
        if (!isCurrent()) return;
        const now = Date.now();
        const isFirstHit = !jumpedToFirstHit && partial.length > 0;
        const isDone = scannedPages >= totalPages;
        if (
          !isFirstHit &&
          !isDone &&
          scannedPages - lastProgressScanned < 10 &&
          now - lastProgressAt < 100
        ) {
          return;
        }
        lastProgressAt = now;
        lastProgressScanned = scannedPages;
        readerStore.update((state) => ({
          ...state,
          searchMatches: partial,
          activeSearchMatchIndex:
            partial.length > 0
              ? state.activeSearchMatchIndex >= 0
                ? state.activeSearchMatchIndex
                : 0
              : -1,
          scrollToSearchMatchSeq: isFirstHit
            ? state.scrollToSearchMatchSeq + 1
            : state.scrollToSearchMatchSeq,
        }));
        if (isFirstHit) {
          jumpedToFirstHit = true;
          const targetPage = partial[0]!.pageIndex + 1;
          goToPage(targetPage, targetPage !== readerStore.get().currentPage);
        }
      },
    });
    if (!isCurrent()) {
      return;
    }
    const needJump = !jumpedToFirstHit && results.length > 0;
    readerStore.update((state) => ({
      ...state,
      searchMatches: results,
      activeSearchMatchIndex:
        results.length > 0
          ? state.activeSearchMatchIndex >= 0 && state.activeSearchMatchIndex < results.length
            ? state.activeSearchMatchIndex
            : 0
          : -1,
      scrollToSearchMatchSeq: needJump
        ? state.scrollToSearchMatchSeq + 1
        : state.scrollToSearchMatchSeq,
    }));
    if (needJump) {
      const targetPage = results[0]!.pageIndex + 1;
      goToPage(targetPage, targetPage !== readerStore.get().currentPage);
    }
  } catch (err) {
    if (err instanceof DOMException && err.name === "AbortError") {
      return;
    }
    if (!ac.signal.aborted && seq === searchSeq) {
      const msg = err instanceof Error ? err.message : String(err);
      readerStore.update((cur) => ({
        ...cur,
        searchError: msg,
        searchMatches: [],
        activeSearchMatchIndex: -1,
      }));
    }
  } finally {
    if (searchController === ac) {
      searchController = null;
    }
    if (seq === searchSeq) {
      readerStore.update((cur) => ({ ...cur, searching: false }));
    }
  }
}

export function stepSearchMatch(delta: number): void {
  const s = readerStore.get();
  const total = s.searchMatches.length;
  if (total === 0) return;
  const current = s.activeSearchMatchIndex < 0 ? 0 : s.activeSearchMatchIndex;
  const next = (current + delta + total) % total;
  const match = s.searchMatches[next]!;
  const targetPage = match.pageIndex + 1;
  readerStore.update((cur) => ({
    ...cur,
    activeSearchMatchIndex: next,
    scrollToSearchMatchSeq: cur.scrollToSearchMatchSeq + 1,
  }));
  goToPage(targetPage, targetPage !== s.currentPage);
}

export function clearSearch(closeBar = false): void {
  cancelSearchDebounce();
  searchSeq += 1;
  if (searchController) {
    searchController.abort();
    searchController = null;
  }
  readerStore.update((s) => ({
    ...s,
    searching: false,
    searchError: null,
    searchOpen: closeBar ? false : s.searchOpen,
    searchQuery: "",
    searchMatches: [],
    activeSearchMatchIndex: -1,
  }));
  if (closeBar && typeof document !== "undefined") {
    const active = document.activeElement;
    const wasInSearch =
      !active ||
      active === document.body ||
      Boolean((active as Element | null)?.closest?.(".reader-search-bar"));
    if (wasInSearch && typeof document.querySelector === "function") {
      queueMicrotask(() => {
        document.querySelector?.<HTMLElement>(".reader-viewport")?.focus?.();
      });
    }
  }
}

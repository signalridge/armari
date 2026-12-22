import { html, nothing, type TemplateResult } from "lit-html";
import { ref } from "lit-html/directives/ref.js";
import {
  mergeLineRects,
  normalizeRect,
  pdfRectToViewport,
  viewportRectToPdf,
} from "../engine";
import type { PDFViewer } from "../engine/embedpdf";
import type { Annotation, AnnotationType, NormalizedRect, PageLink, SearchMatch } from "../engine/types";
import { useMessages } from "../../../i18n/i18n";
import {
  annotationColorVar,
  annotationsStore,
  createAnnotation,
  getAnnotationsByAttachment,
  resolveSemanticHighlight,
  setAnnotationImagePreview,
} from "./annotationsState";
import { captureRegionFromPageFrame } from "./regionCapture";
import { readerIcon } from "./icons";
import {
  autoFitViewportIfNeeded,
  getActiveTab,
  getPageLabel,
  loadPageLinks,
  navigateWithHistory,
  persistReadingPosition,
  readerStore,
  recordPageDimensions,
  reportActionError,
  reportRenderError,
  requestOpenExternalLink,
  setCurrentVisiblePage,
  setScale,
} from "./readerState";

interface SelectionDraft {
  pageNumber: number;
  text: string;
  rects: NormalizedRect[];
  anchorX: number;
  anchorY: number;
}

/** Safari / WKWebView native trackpad pinch gesture event. */
interface SafariGestureEvent extends UIEvent {
  scale: number;
  clientX?: number;
  clientY?: number;
}

const PINCH_ZOOM_MIN = 0.4;
const PINCH_ZOOM_MAX = 4.0;
const PINCH_WHEEL_SENSITIVITY = 0.01;
const PINCH_SETTLE_MS = 90;

interface ActivePageRender {
  pageNumber: number;
  renderKey: string;
  token: number;
}

interface ViewportController {
  rootEl: HTMLElement;
  observer: IntersectionObserver | null;
  visiblePages: Set<number>;
  renderedBitmapKey: Map<number, string>;
  inFlightBitmapKey: Map<number, string>;
  renderedTextKey: Map<number, string>;
  textTimers: Map<number, ReturnType<typeof setTimeout>>;
  renderTokens: Map<number, number>;
  /** Prioritized page numbers waiting for the single-slot PDFium render pump (visible pages first, then neighbors). */
  renderQueue: number[];
  /** Currently executing PDFium render IPC (at most one in flight so stale zooms never pile up in the worker). */
  activeRender: ActivePageRender | null;
  lastScrollSeq: number;
  lastPulseKey: number;
  lastSearchMatchSeq: number;
  frameByPage: Map<number, HTMLElement>;
  rafScroll: number | null;
  /** Page a programmatic jump is heading to; scroll-derived page updates are held until reached or the user takes over. */
  pendingTargetPage: number | null;
  pendingTargetYPoints: number | null;
  pendingTargetTimer: ReturnType<typeof setTimeout> | null;
  resizeObserver: ResizeObserver | null;
  docKey: string;
  lastAttachmentId: string;
  observedDocKey: string;
  /** True while zoom is actively changing; defers heavy WASM bitmap re-renders while CSS stretches the existing canvas at 60fps. */
  deferBitmapRender: boolean;
  zoomSettleTimer: ReturnType<typeof setTimeout> | null;
  zoomNeedsPersist: boolean;
  rafZoom: number | null;
  pendingInteractiveZoom: { scale: number; clientX?: number; clientY?: number } | null;
  pendingZoomScroll: { scrollLeft: number; scrollTop: number } | null;
  gestureActive: boolean;
  gestureStartScale: number;
  gestureAnchorX: number;
  gestureAnchorY: number;
  cleanupListeners: () => void;
}

const controllers = new WeakMap<HTMLElement, ViewportController>();
let activeViewportEl: HTMLElement | null = null;
let latestViewportOnChanged: (() => void) | null = null;
let viewportSyncQueued = false;
/** Last `attachment:pages:width` the viewport was auto-fitted for; fit never runs on page changes. */
const fittedViewportKeys = new WeakMap<HTMLElement, string>();

function refitIfViewportChanged(el: HTMLElement): void {
  const width = el.clientWidth;
  if (width <= 0) return;
  const key = `${getActiveTab()?.attachmentId ?? ""}:${readerStore.get().numPages}:${width}`;
  if (fittedViewportKeys.get(el) === key) return;
  fittedViewportKeys.set(el, key);
  autoFitViewportIfNeeded(width);
}

/** Recomputes the intersecting-page set from geometry (after a programmatic jump). */
function recomputeVisiblePages(ctrl: ViewportController): void {
  if (typeof ctrl.rootEl.getBoundingClientRect !== "function") return;
  const root = ctrl.rootEl.getBoundingClientRect();
  const margin = 180;
  ctrl.visiblePages.clear();
  ctrl.rootEl.querySelectorAll<HTMLElement>(".reader-page-frame[data-page]").forEach((frame) => {
    const r = frame.getBoundingClientRect();
    if (r.bottom >= root.top - margin && r.top <= root.bottom + margin) {
      ctrl.visiblePages.add(Number(frame.getAttribute("data-page")));
    }
  });
}

let selectionDraft: SelectionDraft | null = null;
let dragPageNumber: number | null = null;
let dragStart: { x: number; y: number } | null = null;
let dragCurrent: { x: number; y: number } | null = null;
let pointerDownInfo: { pageNumber: number; x: number; y: number } | null = null;
let liveDragRectEl: HTMLElement | null = null;
const pageTemplateCache = new Map<number, { key: string; tpl: TemplateResult }>();
let cachedAttachmentKey = "";

function clearLiveDragRectDom(): void {
  if (liveDragRectEl) {
    liveDragRectEl.remove();
    liveDragRectEl = null;
  }
}

function updateLiveDragRectDom(frame: HTMLElement, rect: NormalizedRect): void {
  const overlay = frame.querySelector<HTMLElement>(".reader-overlay-layer");
  if (!overlay) return;
  if (!liveDragRectEl || liveDragRectEl.parentElement !== overlay) {
    clearLiveDragRectDom();
    if (typeof document !== "undefined") {
      const el = document.createElement("div");
      el.className = "reader-drag-rect";
      el.dataset.liveDrag = "1";
      overlay.appendChild(el);
      liveDragRectEl = el;
    }
  }
  if (liveDragRectEl) {
    liveDragRectEl.style.left = `${rect[0]}px`;
    liveDragRectEl.style.top = `${rect[1]}px`;
    liveDragRectEl.style.width = `${Math.max(2, rect[2] - rect[0])}px`;
    liveDragRectEl.style.height = `${Math.max(2, rect[3] - rect[1])}px`;
  }
}

export function resetViewportInteractionState(): void {
  selectionDraft = null;
  dragPageNumber = null;
  dragStart = null;
  dragCurrent = null;
  pointerDownInfo = null;
  clearLiveDragRectDom();
  pageTemplateCache.clear();
  cachedAttachmentKey = "";
}

function makeRenderKey(attachmentId: string | null, scale: number, numPages: number): string {
  return `${attachmentId ?? ""}:${numPages}:${scale.toFixed(4)}`;
}

function clearPageBitmapAndText(ctrl: ViewportController, pageNumber: number): void {
  const timer = ctrl.textTimers.get(pageNumber);
  if (timer) {
    clearTimeout(timer);
    ctrl.textTimers.delete(pageNumber);
  }
  ctrl.renderTokens.set(pageNumber, (ctrl.renderTokens.get(pageNumber) ?? 0) + 1);

  const frame = ctrl.rootEl.querySelector<HTMLElement>(
    `.reader-page-frame[data-page="${pageNumber}"]`,
  );
  if (!frame) return;
  const canvas = frame.querySelector<HTMLCanvasElement>("canvas.reader-page-canvas");
  const textLayer = frame.querySelector<HTMLElement>(".reader-text-layer");
  const viewer = readerStore.get().viewer;
  if (viewer?.cancelPageRender && canvas) {
    viewer.cancelPageRender(canvas, textLayer);
  }
  if (canvas && (canvas.width > 0 || canvas.height > 0)) {
    canvas.width = 0;
    canvas.height = 0;
  }
  if (textLayer && textLayer.childElementCount > 0) {
    textLayer.replaceChildren();
  }
  ctrl.renderedBitmapKey.delete(pageNumber);
  ctrl.inFlightBitmapKey.delete(pageNumber);
  ctrl.renderedTextKey.delete(pageNumber);
}

function scheduleTextLayer(
  ctrl: ViewportController,
  viewer: PDFViewer,
  pageNumber: number,
  scale: number,
  renderKey: string,
  token: number,
): void {
  const existingTimer = ctrl.textTimers.get(pageNumber);
  if (existingTimer) clearTimeout(existingTimer);

  const tool = readerStore.get().activeTool;
  const delay = tool === "highlight" || tool === "underline" ? 0 : 80;

  const mountText = async () => {
    ctrl.textTimers.delete(pageNumber);
    if (ctrl.renderTokens.get(pageNumber) !== token) return;
    const frame = ctrl.rootEl.querySelector<HTMLElement>(
      `.reader-page-frame[data-page="${pageNumber}"]`,
    );
    if (viewer.getPageLinks) {
      void loadPageLinks(pageNumber - 1).then((links) => {
        if (links.length > 0) latestViewportOnChanged?.();
      });
    }
    const textLayer = frame?.querySelector<HTMLElement>(".reader-text-layer");
    if (!textLayer) return;
    if (ctrl.renderedTextKey.get(pageNumber) === renderKey) return;
    try {
      if (viewer.renderTextLayerInto) {
        await viewer.renderTextLayerInto(pageNumber, textLayer, scale);
      }
      if (ctrl.renderTokens.get(pageNumber) === token) {
        ctrl.renderedTextKey.set(pageNumber, renderKey);
      }
    } catch {
      // Ignore canceled/off-screen text layer extraction errors.
    }
  };

  if (delay === 0) {
    void mountText();
  } else {
    ctrl.textTimers.set(
      pageNumber,
      setTimeout(() => {
        void mountText();
      }, delay),
    );
  }
}

function scheduleZoomSettle(ctrl: ViewportController, delayMs = PINCH_SETTLE_MS): void {
  ctrl.deferBitmapRender = true;
  if (ctrl.zoomSettleTimer !== null) {
    clearTimeout(ctrl.zoomSettleTimer);
  }
  ctrl.zoomSettleTimer = setTimeout(() => {
    flushInteractiveZoomRender(ctrl);
  }, delayMs);
}

function pumpRenderQueue(ctrl: ViewportController): void {
  if (ctrl.deferBitmapRender) return;
  if (ctrl.activeRender !== null) return;

  const state = readerStore.get();
  const viewer = state.viewer;
  const tab = getActiveTab();
  if (!viewer || !tab || state.numPages <= 0) {
    ctrl.renderQueue = [];
    return;
  }

  const renderKey = makeRenderKey(tab.attachmentId, state.scale, state.numPages);

  while (ctrl.renderQueue.length > 0) {
    const pageNumber = ctrl.renderQueue.shift()!;
    const frame = ctrl.rootEl.querySelector<HTMLElement>(
      `.reader-page-frame[data-page="${pageNumber}"]`,
    );
    const canvas = frame?.querySelector<HTMLCanvasElement>("canvas.reader-page-canvas");
    if (!frame || !canvas) continue;

    if (ctrl.renderedBitmapKey.get(pageNumber) === renderKey && canvas.width > 0) {
      if (ctrl.renderedTextKey.get(pageNumber) !== renderKey) {
        const token = ctrl.renderTokens.get(pageNumber) ?? 0;
        scheduleTextLayer(ctrl, viewer, pageNumber, state.scale, renderKey, token);
      }
      continue;
    }
    if (ctrl.inFlightBitmapKey.get(pageNumber) === renderKey) {
      continue;
    }

    const token = (ctrl.renderTokens.get(pageNumber) ?? 0) + 1;
    ctrl.renderTokens.set(pageNumber, token);
    ctrl.inFlightBitmapKey.set(pageNumber, renderKey);
    ctrl.activeRender = { pageNumber, renderKey, token };
    const existingTimer = ctrl.textTimers.get(pageNumber);
    if (existingTimer) {
      clearTimeout(existingTimer);
      ctrl.textTimers.delete(pageNumber);
    }

    void viewer
      .renderPageInto(pageNumber, canvas, null, state.scale, { fillContainer: true })
      .then((res) => {
        if (ctrl.inFlightBitmapKey.get(pageNumber) === renderKey) {
          ctrl.inFlightBitmapKey.delete(pageNumber);
        }
        if (ctrl.renderTokens.get(pageNumber) !== token) return;
        ctrl.renderedBitmapKey.set(pageNumber, renderKey);
        recordPageDimensions(pageNumber, res.widthPoints, res.heightPoints);
        if (ctrl.visiblePages.has(pageNumber) || ctrl.observer === null) {
          scheduleTextLayer(ctrl, viewer, pageNumber, state.scale, renderKey, token);
        }
      })
      .catch((err) => {
        if (ctrl.inFlightBitmapKey.get(pageNumber) === renderKey) {
          ctrl.inFlightBitmapKey.delete(pageNumber);
        }
        if (ctrl.renderTokens.get(pageNumber) === token && readerStore.get().viewer === viewer) {
          reportRenderError(err);
        }
      })
      .finally(() => {
        if (ctrl.activeRender?.token === token && ctrl.activeRender.pageNumber === pageNumber) {
          ctrl.activeRender = null;
        }
        if (controllers.get(ctrl.rootEl) === ctrl) {
          pumpRenderQueue(ctrl);
        }
      });
    return;
  }
}

function syncVisibleWindow(ctrl: ViewportController): void {
  if (ctrl.deferBitmapRender) return;
  const state = readerStore.get();
  const viewer = state.viewer;
  const tab = getActiveTab();
  if (!viewer || !tab || state.numPages <= 0) return;

  const numPages = state.numPages;

  let minVis = state.currentPage;
  let maxVis = state.currentPage;
  if (ctrl.visiblePages.size > 0) {
    minVis = Math.min(...ctrl.visiblePages);
    maxVis = Math.max(...ctrl.visiblePages);
  }

  const renderMin = Math.max(1, minVis - 1);
  const renderMax = Math.min(numPages, maxVis + 1);
  const keepMin = Math.max(1, minVis - 2);
  const keepMax = Math.min(numPages, maxVis + 2);

  for (const [pageNo] of ctrl.renderedBitmapKey) {
    if (pageNo < keepMin || pageNo > keepMax) {
      clearPageBitmapAndText(ctrl, pageNo);
    }
  }

  // Prioritize currently visible pages (closest to currentPage first), then off-screen prefetch neighbors.
  const visibleList: number[] = [];
  const prefetchList: number[] = [];
  for (let p = renderMin; p <= renderMax; p += 1) {
    const isVisible = ctrl.visiblePages.size > 0 ? ctrl.visiblePages.has(p) : p === state.currentPage;
    if (isVisible) visibleList.push(p);
    else prefetchList.push(p);
  }
  const byDistance = (a: number, b: number) =>
    Math.abs(a - state.currentPage) - Math.abs(b - state.currentPage) || a - b;
  visibleList.sort(byDistance);
  prefetchList.sort(byDistance);

  ctrl.renderQueue = [...visibleList, ...prefetchList];
  pumpRenderQueue(ctrl);
}

function releasePendingTarget(ctrl: ViewportController): void {
  ctrl.pendingTargetPage = null;
  ctrl.pendingTargetYPoints = null;
  if (ctrl.pendingTargetTimer !== null) {
    clearTimeout(ctrl.pendingTargetTimer);
    ctrl.pendingTargetTimer = null;
  }
}

/** Re-aligns the jump target to the viewport top when layout shifted it. */
function realignPendingTarget(ctrl: ViewportController, frame: HTMLElement): void {
  if (typeof frame.getBoundingClientRect !== "function" || typeof frame.scrollIntoView !== "function") return;
  if (ctrl.pendingTargetYPoints !== null) {
    const vpRect = ctrl.rootEl.getBoundingClientRect();
    const fRect = frame.getBoundingClientRect();
    const desiredOffsetPx = Math.max(0, ctrl.pendingTargetYPoints * readerStore.get().scale - 24);
    const targetTopInVp = fRect.top - vpRect.top + desiredOffsetPx;
    if (Math.abs(targetTopInVp) > 2) {
      ctrl.rootEl.scrollTop = Math.max(0, (ctrl.rootEl.scrollTop || 0) + targetTopInVp);
    }
    return;
  }
  const drift = Math.abs(frame.getBoundingClientRect().top - ctrl.rootEl.getBoundingClientRect().top);
  if (drift > 2) frame.scrollIntoView({ block: "start", behavior: "auto" });
}

function scheduleNextFrame(fn: () => void): void {
  if (typeof requestAnimationFrame === "function") {
    requestAnimationFrame(fn);
  } else {
    setTimeout(fn, 0);
  }
}

function scrollLocatorIntoView(ctrl: ViewportController): void {
  const pulse = readerStore.get().activeHighlight;
  if (!pulse) return;
  const target = ctrl.rootEl.querySelector<HTMLElement>(
    `.reader-page-frame[data-page="${pulse.pageIndex + 1}"] .reader-locator-rect`,
  );
  if (target && typeof target.scrollIntoView === "function") {
    releasePendingTarget(ctrl);
    target.scrollIntoView({ block: "center", inline: "nearest", behavior: "smooth" });
  }
}

function scrollActiveSearchMatchIntoView(ctrl: ViewportController): void {
  const target = ctrl.rootEl.querySelector<HTMLElement>(".reader-search-rect.is-active");
  if (target && typeof target.scrollIntoView === "function") {
    releasePendingTarget(ctrl);
    target.scrollIntoView({ block: "center", inline: "nearest", behavior: "smooth" });
  }
}

function commitInteractiveZoom(
  ctrl: ViewportController,
  rawNextScale: number,
  clientX?: number,
  clientY?: number,
): void {
  const state = readerStore.get();
  if (!state.viewer || state.numPages <= 0) return;

  const prevScale = state.scale;
  const clamped = Math.max(PINCH_ZOOM_MIN, Math.min(PINCH_ZOOM_MAX, rawNextScale));
  const nextScale = Math.round(clamped * 100) / 100;
  if (Math.abs(nextScale - prevScale) < 0.005) return;

  const el = ctrl.rootEl;
  const rect = typeof el.getBoundingClientRect === "function" ? el.getBoundingClientRect() : null;
  const anchorX =
    typeof clientX === "number" && Number.isFinite(clientX) && rect && rect.width > 0
      ? Math.max(0, Math.min(el.clientWidth || rect.width, clientX - rect.left))
      : (el.clientWidth || 0) / 2;
  const anchorY =
    typeof clientY === "number" && Number.isFinite(clientY) && rect && rect.height > 0
      ? Math.max(0, Math.min(el.clientHeight || rect.height, clientY - rect.top))
      : (el.clientHeight || 0) / 2;
  const contentX = el.scrollLeft + anchorX;
  const contentY = el.scrollTop + anchorY;
  const ratio = nextScale / prevScale;

  releasePendingTarget(ctrl);
  scheduleZoomSettle(ctrl, PINCH_SETTLE_MS);
  ctrl.zoomNeedsPersist = true;

  ctrl.pendingZoomScroll = {
    scrollLeft: Math.max(0, contentX * ratio - anchorX),
    scrollTop: Math.max(0, contentY * ratio - anchorY),
  };

  setScale(nextScale, "custom", { deferPersist: true });
}

function flushInteractiveZoomRender(ctrl: ViewportController): void {
  if (ctrl.rafZoom !== null && typeof cancelAnimationFrame === "function") {
    cancelAnimationFrame(ctrl.rafZoom);
    ctrl.rafZoom = null;
  }
  if (ctrl.pendingInteractiveZoom) {
    const pending = ctrl.pendingInteractiveZoom;
    ctrl.pendingInteractiveZoom = null;
    commitInteractiveZoom(ctrl, pending.scale, pending.clientX, pending.clientY);
  }
  if (ctrl.zoomSettleTimer !== null) {
    clearTimeout(ctrl.zoomSettleTimer);
    ctrl.zoomSettleTimer = null;
  }
  if (ctrl.zoomNeedsPersist) {
    ctrl.zoomNeedsPersist = false;
    persistReadingPosition();
  }
  if (!ctrl.deferBitmapRender) return;
  ctrl.deferBitmapRender = false;
  const state = readerStore.get();
  const tab = getActiveTab();
  if (tab) {
    const nextKey = makeRenderKey(tab.attachmentId, state.scale, state.numPages);
    if (ctrl.docKey !== nextKey) {
      ctrl.docKey = nextKey;
      ctrl.lastAttachmentId = tab.attachmentId;
      ctrl.renderedBitmapKey.clear();
      ctrl.inFlightBitmapKey.clear();
      ctrl.renderedTextKey.clear();
      ctrl.renderQueue = [];
    }
  }
  syncVisibleWindow(ctrl);
}

/**
 * Applies a trackpad pinch / Ctrl+wheel zoom factor anchored to the pointer
 * coordinates so the text under the user's fingers stays pinned, coalescing
 * rapid same-frame events to display refresh rate and deferring high-DPI
 * PDFium re-rasterization until the pinch settles.
 */
function applyInteractiveZoom(
  ctrl: ViewportController,
  rawNextScale: number,
  clientX?: number,
  clientY?: number,
): void {
  if (ctrl.rafZoom === null) {
    commitInteractiveZoom(ctrl, rawNextScale, clientX, clientY);
    if (typeof requestAnimationFrame === "function") {
      ctrl.rafZoom = requestAnimationFrame(() => {
        ctrl.rafZoom = null;
        if (controllers.get(ctrl.rootEl) !== ctrl) return;
        const pending = ctrl.pendingInteractiveZoom;
        ctrl.pendingInteractiveZoom = null;
        if (pending) {
          commitInteractiveZoom(ctrl, pending.scale, pending.clientX, pending.clientY);
        }
      });
    }
    return;
  }
  ctrl.pendingInteractiveZoom = { scale: rawNextScale, clientX, clientY };
  scheduleZoomSettle(ctrl, PINCH_SETTLE_MS);
}

function disposeViewportController(el: HTMLElement): void {
  const ctrl = controllers.get(el);
  if (!ctrl) return;
  ctrl.cleanupListeners();
  ctrl.observer?.disconnect();
  ctrl.observer = null;
  ctrl.resizeObserver?.disconnect();
  ctrl.resizeObserver = null;
  fittedViewportKeys.delete(el);
  ctrl.frameByPage.clear();
  ctrl.renderQueue = [];
  ctrl.activeRender = null;
  for (const timer of ctrl.textTimers.values()) {
    clearTimeout(timer);
  }
  ctrl.textTimers.clear();
  if (ctrl.zoomSettleTimer !== null) {
    clearTimeout(ctrl.zoomSettleTimer);
    ctrl.zoomSettleTimer = null;
  }
  if (ctrl.rafZoom !== null && typeof cancelAnimationFrame === "function") {
    cancelAnimationFrame(ctrl.rafZoom);
    ctrl.rafZoom = null;
  }
  ctrl.pendingInteractiveZoom = null;
  if (ctrl.pendingTargetTimer !== null) {
    clearTimeout(ctrl.pendingTargetTimer);
    ctrl.pendingTargetTimer = null;
  }
  if (ctrl.rafScroll !== null && typeof cancelAnimationFrame === "function") {
    cancelAnimationFrame(ctrl.rafScroll);
    ctrl.rafScroll = null;
  }
  controllers.delete(el);
}

function scheduleViewportSync(el: HTMLElement): void {
  if (viewportSyncQueued) return;
  viewportSyncQueued = true;
  queueMicrotask(() => {
    viewportSyncQueued = false;
    if (activeViewportEl !== el) return;
    attachViewportController(el, latestViewportOnChanged ?? (() => {}));
  });
}

function bindViewportRef(el: Element | undefined): void {
  if (!(el instanceof HTMLElement)) {
    if (activeViewportEl) {
      disposeViewportController(activeViewportEl);
      activeViewportEl = null;
    }
    return;
  }
  if (activeViewportEl && activeViewportEl !== el) {
    disposeViewportController(activeViewportEl);
  }
  activeViewportEl = el;
  // lit-html invokes element ref() before child parts (${pages.map(...)}) are
  // committed; re-run in a microtask when frames are not yet in the DOM.
  if (el.querySelectorAll(".reader-page-frame[data-page]").length === 0 && readerStore.get().numPages > 0) {
    scheduleViewportSync(el);
  } else {
    attachViewportController(el, latestViewportOnChanged ?? (() => {}));
  }
}

function attachViewportController(el: HTMLElement, onChanged: () => void): void {
  refitIfViewportChanged(el);
  const state = readerStore.get();
  const tab = getActiveTab();
  const renderKey = makeRenderKey(tab?.attachmentId ?? null, state.scale, state.numPages);
  const observerDocKey = `${tab?.attachmentId ?? ""}:${state.numPages}`;

  let ctrl = controllers.get(el);
  if (!ctrl) {
    ctrl = {
      rootEl: el,
      observer: null,
      visiblePages: new Set<number>(),
      renderedBitmapKey: new Map(),
      inFlightBitmapKey: new Map(),
      renderedTextKey: new Map(),
      textTimers: new Map(),
      renderTokens: new Map(),
      renderQueue: [],
      activeRender: null,
      lastScrollSeq: -1,
      lastPulseKey: -1,
      lastSearchMatchSeq: state.scrollToSearchMatchSeq,
      frameByPage: new Map(),
      rafScroll: null,
      pendingTargetPage: null,
      pendingTargetYPoints: null,
      pendingTargetTimer: null,
      resizeObserver: null,
      docKey: renderKey,
      lastAttachmentId: tab?.attachmentId ?? "",
      observedDocKey: "",
      deferBitmapRender: false,
      zoomSettleTimer: null,
      zoomNeedsPersist: false,
      rafZoom: null,
      pendingInteractiveZoom: null,
      pendingZoomScroll: null,
      gestureActive: false,
      gestureStartScale: state.scale,
      gestureAnchorX: 0,
      gestureAnchorY: 0,
      cleanupListeners: () => {},
    };

    if (typeof IntersectionObserver !== "undefined") {
      ctrl.observer = new IntersectionObserver(
        (entries) => {
          for (const entry of entries) {
            const p = Number((entry.target as HTMLElement).dataset.page);
            if (!Number.isFinite(p) || p < 1) continue;
            if (entry.isIntersecting) {
              ctrl!.visiblePages.add(p);
            } else {
              ctrl!.visiblePages.delete(p);
            }
          }
          syncVisibleWindow(ctrl!);
        },
        { root: el, rootMargin: "180px 0px" },
      );
    }

    // Any user input, or the end of the jump's scroll, hands page tracking back to scrolling.
    const releaseProgrammaticTarget = () => releasePendingTarget(ctrl!);
    for (const type of ["wheel", "pointerdown", "touchstart", "keydown"]) {
      el.addEventListener(type, releaseProgrammaticTarget, { passive: true });
    }
    el.addEventListener("scrollend", releaseProgrammaticTarget, { passive: true });

    // Trackpad pinch-to-zoom & Ctrl+wheel zoom (macOS WKWebView, Windows WebView2, Linux WebKitGTK).
    const onWheelZoom = (ev: WheelEvent) => {
      if (!ev.ctrlKey) return;
      ev.preventDefault();
      // When Safari/WKWebView is simultaneously firing native gesturechange events,
      // prevent default browser zoom here without double-applying the scale delta.
      if (ctrl!.gestureActive) return;
      const dy =
        ev.deltaMode === 1
          ? ev.deltaY * 16
          : ev.deltaMode === 2
            ? ev.deltaY * 400
            : ev.deltaY;
      if (!Number.isFinite(dy) || dy === 0) return;
      const clampedDy = Math.max(-80, Math.min(80, dy));
      const factor = Math.exp(-clampedDy * PINCH_WHEEL_SENSITIVITY);
      const baseScale = ctrl!.pendingInteractiveZoom?.scale ?? readerStore.get().scale;
      applyInteractiveZoom(ctrl!, baseScale * factor, ev.clientX, ev.clientY);
    };

    const onGestureStart = (rawEv: Event) => {
      const ev = rawEv as SafariGestureEvent;
      ev.preventDefault();
      ctrl!.gestureStartScale = readerStore.get().scale;
      ctrl!.gestureAnchorX = typeof ev.clientX === "number" ? ev.clientX : NaN;
      ctrl!.gestureAnchorY = typeof ev.clientY === "number" ? ev.clientY : NaN;
    };

    const onGestureChange = (rawEv: Event) => {
      const ev = rawEv as SafariGestureEvent;
      ev.preventDefault();
      if (!Number.isFinite(ev.scale) || ev.scale <= 0) return;
      if (!ctrl!.gestureActive) {
        ctrl!.gestureActive = true;
        if (!Number.isFinite(ctrl!.gestureStartScale) || ctrl!.gestureStartScale <= 0) {
          ctrl!.gestureStartScale = readerStore.get().scale;
        }
      }
      const cx = typeof ev.clientX === "number" ? ev.clientX : ctrl!.gestureAnchorX;
      const cy = typeof ev.clientY === "number" ? ev.clientY : ctrl!.gestureAnchorY;
      applyInteractiveZoom(ctrl!, ctrl!.gestureStartScale * ev.scale, cx, cy);
    };

    const onGestureEnd = (rawEv: Event) => {
      rawEv.preventDefault();
      ctrl!.gestureActive = false;
      ctrl!.gestureStartScale = 0;
      flushInteractiveZoomRender(ctrl!);
    };

    el.addEventListener("wheel", onWheelZoom, { passive: false });
    el.addEventListener("gesturestart", onGestureStart, { passive: false });
    el.addEventListener("gesturechange", onGestureChange, { passive: false });
    el.addEventListener("gestureend", onGestureEnd, { passive: false });

    ctrl.cleanupListeners = () => {
      for (const type of ["wheel", "pointerdown", "touchstart", "keydown"]) {
        el.removeEventListener(type, releaseProgrammaticTarget);
      }
      el.removeEventListener("scrollend", releaseProgrammaticTarget);
      el.removeEventListener("wheel", onWheelZoom);
      el.removeEventListener("gesturestart", onGestureStart);
      el.removeEventListener("gesturechange", onGestureChange);
      el.removeEventListener("gestureend", onGestureEnd);
    };

    if (typeof ResizeObserver !== "undefined") {
      ctrl.resizeObserver = new ResizeObserver(() => refitIfViewportChanged(el));
      ctrl.resizeObserver.observe(el);
    }

    el.addEventListener(
      "scroll",
      () => {
        if (ctrl!.rafScroll !== null) return;
        ctrl!.rafScroll = requestAnimationFrame(() => {
          ctrl!.rafScroll = null;
          const vpRect = el.getBoundingClientRect();
          const vpTop = vpRect.top + 48;
          const vpMinBottom = vpRect.top + 16;
          let bestPage = 1;
          let bestDist = Infinity;
          const checkFrame = (f: HTMLElement) => {
            const rect = f.getBoundingClientRect();
            const dist = Math.abs(rect.top - vpTop);
            if (rect.bottom >= vpMinBottom && dist < bestDist) {
              bestDist = dist;
              bestPage = Number(f.dataset?.page ?? f.getAttribute("data-page")) || 1;
            }
          };
          if (ctrl!.observer && ctrl!.visiblePages.size > 0) {
            for (const p of ctrl!.visiblePages) {
              const f = ctrl!.frameByPage.get(p);
              if (f) checkFrame(f);
            }
          } else {
            el.querySelectorAll<HTMLElement>(".reader-page-frame[data-page]").forEach(checkFrame);
          }
          if (ctrl!.pendingTargetPage !== null) {
            // Mid-jump scroll events must not rewrite the page being navigated to.
            if (bestPage !== ctrl!.pendingTargetPage) return;
            ctrl!.pendingTargetPage = null;
          }
          setCurrentVisiblePage(bestPage);
        });
      },
      { passive: true },
    );

    controllers.set(el, ctrl);
  }

  const currentAttachmentId = tab?.attachmentId ?? "";
  if (ctrl.docKey !== renderKey) {
    const isSameDocScaleChange =
      currentAttachmentId !== "" && ctrl.lastAttachmentId === currentAttachmentId;
    ctrl.docKey = renderKey;
    ctrl.lastAttachmentId = currentAttachmentId;
    ctrl.renderQueue = [];
    if (ctrl.activeRender && ctrl.activeRender.renderKey !== renderKey) {
      const stalePage = ctrl.activeRender.pageNumber;
      ctrl.renderTokens.set(stalePage, (ctrl.renderTokens.get(stalePage) ?? 0) + 1);
      const staleCanvas = el.querySelector<HTMLCanvasElement>(
        `.reader-page-frame[data-page="${stalePage}"] canvas.reader-page-canvas`,
      );
      if (staleCanvas) {
        state.viewer?.cancelPageRender?.(staleCanvas);
      }
    }
    for (const timer of ctrl.textTimers.values()) {
      clearTimeout(timer);
    }
    ctrl.textTimers.clear();
    ctrl.renderedBitmapKey.clear();
    ctrl.inFlightBitmapKey.clear();
    ctrl.renderedTextKey.clear();
    selectionDraft = null;
    if (isSameDocScaleChange) {
      scheduleZoomSettle(ctrl, PINCH_SETTLE_MS);
    }
  } else {
    ctrl.lastAttachmentId = currentAttachmentId;
  }

  if (ctrl.pendingZoomScroll) {
    const targetScroll = ctrl.pendingZoomScroll;
    ctrl.pendingZoomScroll = null;
    el.scrollLeft = targetScroll.scrollLeft;
    el.scrollTop = targetScroll.scrollTop;
  }

  if (ctrl.observer && ctrl.observedDocKey !== observerDocKey) {
    const frames = el.querySelectorAll<HTMLElement>(".reader-page-frame[data-page]");
    if (frames.length > 0 || state.numPages === 0) {
      ctrl.observedDocKey = observerDocKey;
      ctrl.visiblePages.clear();
      ctrl.frameByPage.clear();
      ctrl.observer.disconnect();
      frames.forEach((f) => {
        const p = Number(f.dataset.page);
        if (Number.isFinite(p) && p > 0) ctrl!.frameByPage.set(p, f);
        ctrl!.observer!.observe(f);
      });
    }
  }

  if (tab && ctrl.lastScrollSeq !== state.scrollToPageSeq) {
    const targetFrame = el.querySelector<HTMLElement>(
      `.reader-page-frame[data-page="${state.currentPage}"]`,
    );
    if (targetFrame) {
      ctrl.lastScrollSeq = state.scrollToPageSeq;
      ctrl.pendingTargetPage = state.currentPage;
      const scrollTarget =
        state.pendingScrollTarget &&
        state.pendingScrollTarget.seq === state.scrollToPageSeq &&
        state.pendingScrollTarget.page === state.currentPage
          ? state.pendingScrollTarget
          : null;
      ctrl.pendingTargetYPoints = scrollTarget?.yPoints ?? null;
      const topBefore = el.scrollTop;
      if (
        ctrl.pendingTargetYPoints !== null &&
        typeof el.getBoundingClientRect === "function" &&
        typeof targetFrame.getBoundingClientRect === "function"
      ) {
        const vpRect = el.getBoundingClientRect();
        const fRect = targetFrame.getBoundingClientRect();
        const desiredOffsetPx = Math.max(0, ctrl.pendingTargetYPoints * state.scale - 24);
        el.scrollTop = Math.max(0, (el.scrollTop || 0) + (fRect.top - vpRect.top) + desiredOffsetPx);
      } else if (typeof targetFrame.scrollIntoView === "function") {
        targetFrame.scrollIntoView({ block: "start", behavior: "auto" });
      }
      // No movement (already there, or the page cannot reach the top at max scroll) means no
      // scrollend will fire. Engines without scrollend (WebKit) rely on the timer as a backstop,
      // including when the user drags the scrollbar, which dispatches none of the input events above.
      if (el.scrollTop === topBefore) releasePendingTarget(ctrl);
      else armPendingTargetTimer(ctrl);
      recomputeVisiblePages(ctrl);
    }
  } else if (ctrl.pendingTargetPage !== null) {
    // Lazily recorded page sizes can shift layout mid-jump; keep the target at the top.
    const targetFrame = el.querySelector<HTMLElement>(
      `.reader-page-frame[data-page="${ctrl.pendingTargetPage}"]`,
    );
    if (targetFrame) realignPendingTarget(ctrl, targetFrame);
  }

  syncVisibleWindow(ctrl);

  if (state.activeHighlight && ctrl.lastPulseKey !== state.activeHighlight.pulseKey) {
    ctrl.lastPulseKey = state.activeHighlight.pulseKey;
    scheduleNextFrame(() => {
      scrollLocatorIntoView(ctrl!);
      onChanged();
    });
  }

  if (ctrl.lastSearchMatchSeq !== state.scrollToSearchMatchSeq && state.activeSearchMatchIndex >= 0) {
    ctrl.lastSearchMatchSeq = state.scrollToSearchMatchSeq;
    scheduleNextFrame(() => {
      if (controllers.get(ctrl!.rootEl) !== ctrl) return;
      scrollActiveSearchMatchIntoView(ctrl!);
    });
  }
}

const PENDING_TARGET_TIMEOUT_MS = 1000;

function armPendingTargetTimer(ctrl: ViewportController): void {
  if (ctrl.pendingTargetTimer !== null) clearTimeout(ctrl.pendingTargetTimer);
  ctrl.pendingTargetTimer = setTimeout(() => releasePendingTarget(ctrl), PENDING_TARGET_TIMEOUT_MS);
}

function extractSelectionOnPage(
  pageWrap: HTMLElement,
  pageNumber: number,
  scale: number,
): SelectionDraft | null {
  const sel = window.getSelection();
  const textEl = pageWrap.querySelector<HTMLElement>(".reader-text-layer");
  if (!sel || sel.isCollapsed || sel.rangeCount === 0 || !textEl) return null;

  const range = sel.getRangeAt(0);
  if (!textEl.contains(sel.anchorNode) && !textEl.contains(sel.focusNode)) return null;

  const clamped = range.cloneRange();
  if (!textEl.contains(clamped.startContainer)) clamped.setStart(textEl, 0);
  if (!textEl.contains(clamped.endContainer)) clamped.setEnd(textEl, textEl.childNodes.length);

  const text = clamped.toString().trim();
  if (!text) return null;

  const pageBox = pageWrap.getBoundingClientRect();
  const rawPdfRects: NormalizedRect[] = [];
  let minVx = Infinity;
  let minVy = Infinity;
  let maxVx = 0;

  for (const r of Array.from(clamped.getClientRects())) {
    if (r.width < 1 || r.height < 1) continue;
    const vx1 = Math.max(0, r.left - pageBox.left);
    const vy1 = Math.max(0, r.top - pageBox.top);
    const vx2 = Math.min(pageBox.width, r.right - pageBox.left);
    const vy2 = Math.min(pageBox.height, r.bottom - pageBox.top);
    if (vx2 <= vx1 || vy2 <= vy1) continue;
    minVx = Math.min(minVx, vx1);
    minVy = Math.min(minVy, vy1);
    maxVx = Math.max(maxVx, vx2);
    rawPdfRects.push(viewportRectToPdf([vx1, vy1, vx2, vy2], scale));
  }

  const merged = mergeLineRects(rawPdfRects);
  if (merged.length === 0) return null;

  return {
    pageNumber,
    text,
    rects: merged,
    anchorX: Math.min(pageBox.width - 140, Math.max(8, (minVx + maxVx) / 2 - 60)),
    anchorY: Math.max(8, minVy - 38),
  };
}

function findAnnotationAtPoint(
  anns: Annotation[],
  vx: number,
  vy: number,
  scale: number,
): Annotation | null {
  const [px, py] = viewportRectToPdf([vx, vy, vx, vy], scale);
  const tol = 2;
  for (let i = anns.length - 1; i >= 0; i -= 1) {
    const ann = anns[i]!;
    for (const r of ann.rects) {
      if (px >= r[0] - tol && px <= r[2] + tol && py >= r[1] - tol && py <= r[3] + tol) {
        return ann;
      }
    }
  }
  return null;
}

function annotationStyle(ann: Annotation, rect: NormalizedRect, scale: number): string {
  const [x1, y1, x2, y2] = pdfRectToViewport(rect, scale);
  const left = `${x1}px`;
  const top = `${y1}px`;
  const width = `${Math.max(2, x2 - x1)}px`;
  const height = `${Math.max(2, y2 - y1)}px`;
  const colorVar = annotationColorVar(ann.color);
  const sem = resolveSemanticHighlight(ann.color);
  const cssLine = sem.lineStyle === "wavy" ? "wavy" : sem.lineStyle;

  if (ann.type === "highlight") {
    return `left:${left};top:${top};width:${width};height:${height};background-color:color-mix(in srgb, ${colorVar} 34%, transparent);border-bottom:2px ${cssLine === "wavy" ? "dashed" : cssLine} ${colorVar};`;
  }
  if (ann.type === "underline") {
    const bw = "2px";
    return `left:${left};top:${top};width:${width};height:${height};text-decoration-line:underline;text-decoration-style:${cssLine};border-bottom:${bw} ${cssLine === "wavy" ? "dotted" : cssLine} ${colorVar};`;
  }
  if (ann.type === "image") {
    return `left:${left};top:${top};width:${width};height:${height};border:2px dashed ${colorVar};background-color:color-mix(in srgb, ${colorVar} 12%, transparent);`;
  }
  return `left:${left};top:${top};width:${width};height:${height};background-color:color-mix(in srgb, ${colorVar} 20%, transparent);border-bottom:1.5px dotted ${colorVar};`;
}

export interface ReaderViewportProps {
  onSelectAnnotation: (ann: Annotation) => void;
  onChanged: () => void;
}

let latestViewportProps: ReaderViewportProps | null = null;

export function renderReaderViewport(props: ReaderViewportProps): TemplateResult {
  const { m } = useMessages();
  const state = readerStore.get();
  annotationsStore.get();
  latestViewportProps = props;

  const tab = getActiveTab();

  if (!tab) {
    return html`
      <main class="reader-viewport" tabindex="0" aria-label=${m.readerTitle()}>
        <div class="reader-empty-state">
          <div class="reader-empty-title">
            ${m.readerEmptyTitle()}
          </div>
          <div class="reader-empty-hint">${m.readerEmptyHint()}</div>
        </div>
      </main>
    `;
  }

  if (state.loading) {
    return html`
      <main class="reader-viewport" tabindex="0" aria-label=${m.readerTitle()}>
        <div class="reader-empty-state">
          <div>${m.readerLoading()}</div>
        </div>
      </main>
    `;
  }

  if (state.loadError) {
    return html`
      <main class="reader-viewport" tabindex="0" aria-label=${m.readerTitle()}>
        <div class="reader-empty-state" role="alert">
          <div class="reader-error-banner">
            ${readerIcon("circle-x", 16)}
            <span>${m.readerLoadError(state.loadError)}</span>
          </div>
        </div>
      </main>
    `;
  }

  latestViewportOnChanged = props.onChanged;
  // lit-html does not re-invoke ref(bindViewportRef) on re-renders of the same
  // <main> element; schedule a post-commit sync so scrollToPageSeq, zoom, and
  // locator updates take effect immediately.
  if (activeViewportEl && activeViewportEl.isConnected) {
    scheduleViewportSync(activeViewportEl);
  }
  const attAnnotations = getAnnotationsByAttachment(tab.attachmentId);
  const annsByPage = new Map<number, Annotation[]>();
  for (const ann of attAnnotations) {
    const list = annsByPage.get(ann.pageIndex);
    if (list) list.push(ann);
    else annsByPage.set(ann.pageIndex, [ann]);
  }
  const matchesByPage = new Map<number, Array<{ match: SearchMatch; globalIdx: number }>>();
  for (let idx = 0; idx < state.searchMatches.length; idx += 1) {
    const match = state.searchMatches[idx]!;
    const list = matchesByPage.get(match.pageIndex);
    if (list) list.push({ match, globalIdx: idx });
    else matchesByPage.set(match.pageIndex, [{ match, globalIdx: idx }]);
  }
  const scale = state.scale;
  const cacheDocKey = `${tab.attachmentId}:${state.numPages}:${scale.toFixed(4)}:${state.activeTool}:${state.paperSurface}`;
  if (cachedAttachmentKey !== cacheDocKey) {
    cachedAttachmentKey = cacheDocKey;
    pageTemplateCache.clear();
  }
  const pages = Array.from({ length: state.numPages }, (_, i) => i + 1);

  const commitAnnotation = async (
    pageNumber: number,
    type: AnnotationType,
    text: string,
    rects: NormalizedRect[],
  ) => {
    try {
      const created = await createAnnotation({
        attachmentId: tab.attachmentId,
        type,
        text,
        color: readerStore.get().activeColor,
        pageIndex: pageNumber - 1,
        pageLabel: getPageLabel(pageNumber - 1) ?? undefined,
        rects,
      });
      window.getSelection()?.removeAllRanges();
      selectionDraft = null;
      readerStore.update((s) => ({ ...s, selectedAnnotationId: created.id }));
      if (type === "note") {
        latestViewportProps?.onSelectAnnotation(created);
      }
      latestViewportProps?.onChanged();
    } catch (err) {
      window.getSelection()?.removeAllRanges();
      selectionDraft = null;
      reportActionError(err);
    }
  };

  return html`
    <main
      class="reader-viewport"
      tabindex="0"
      aria-label=${m.readerTitle()}
      data-paper=${state.paperSurface}
      ${ref(bindViewportRef)}
    >
      <div class="reader-pages-column">
        ${pages.map((pageNumber) => {
          const pageIndex = pageNumber - 1;
          const dims = state.pageDimensions[pageNumber] ?? state.defaultPageSize;
          const pageW = Math.max(120, Math.round(dims.width * scale));
          const pageH = Math.max(160, Math.round(dims.height * scale));
          const pageAnns = annsByPage.get(pageIndex) ?? [];
          const pageLinks = state.activeTool === "select" ? (state.pageLinks[pageIndex] ?? []) : [];
          const pageMatches = matchesByPage.get(pageIndex) ?? [];
          const locatorRects =
            state.activeHighlight && state.activeHighlight.pageIndex === pageIndex
              ? state.activeHighlight.rects.map((r) => pdfRectToViewport(r, scale))
              : [];

          const dragRect =
            dragPageNumber === pageNumber && dragStart && dragCurrent
              ? normalizeRect([dragStart.x, dragStart.y, dragCurrent.x, dragCurrent.y])
              : null;

          const activeDraft =
            selectionDraft && selectionDraft.pageNumber === pageNumber ? selectionDraft : null;

          const isCrosshair = state.activeTool === "image" || state.activeTool === "note";

          const selectedAnnId = pageAnns.some((a) => a.id === state.selectedAnnotationId)
            ? state.selectedAnnotationId
            : "";
          const activeMatchOnPage = pageMatches.some((x) => x.globalIdx === state.activeSearchMatchIndex)
            ? state.activeSearchMatchIndex
            : -1;
          const annsSig = pageAnns.map((a) => `${a.id}:${a.color}:${a.type}:${a.rects.length}`).join(",");
          const linksSig = pageLinks.length > 0 ? String(pageLinks.length) : "";
          const matchesSig = pageMatches.length > 0 ? `${pageMatches.length}:${activeMatchOnPage}` : "";
          const locSig = locatorRects.length > 0 ? String(state.activeHighlight?.pulseKey ?? "") : "";
          const draftSig = activeDraft ? `${activeDraft.anchorX}:${activeDraft.anchorY}:${activeDraft.rects.length}` : "";
          const dragSig = dragRect ? dragRect.join(",") : "";
          const pageKey = `${pageW}x${pageH}|${annsSig}|${linksSig}|${selectedAnnId}|${matchesSig}|${locSig}|${draftSig}|${dragSig}`;

          const cached = pageTemplateCache.get(pageNumber);
          if (cached && cached.key === pageKey) {
            return cached.tpl;
          }

          const tpl = html`
            <div
              class="reader-page-frame"
              data-page=${pageNumber}
              style=${`width:${pageW}px;height:${pageH}px;cursor:${isCrosshair ? "crosshair" : "auto"};`}
              @pointerdown=${(ev: PointerEvent) => {
                if (ev.button !== 0) return;
                selectionDraft = null;
                const frame = ev.currentTarget as HTMLElement;
                const box = frame.getBoundingClientRect();
                const x = Math.max(0, Math.min(box.width, ev.clientX - box.left));
                const y = Math.max(0, Math.min(box.height, ev.clientY - box.top));
                pointerDownInfo = { pageNumber, x, y };

                if (readerStore.get().activeTool === "image") {
                  ev.preventDefault();
                  frame.setPointerCapture(ev.pointerId);
                  dragPageNumber = pageNumber;
                  dragStart = { x, y };
                  dragCurrent = { x, y };
                  updateLiveDragRectDom(frame, normalizeRect([x, y, x, y]));
                }
              }}
              @pointermove=${(ev: PointerEvent) => {
                if (dragPageNumber !== pageNumber || !dragStart) return;
                const frame = ev.currentTarget as HTMLElement;
                const box = frame.getBoundingClientRect();
                dragCurrent = {
                  x: Math.max(0, Math.min(box.width, ev.clientX - box.left)),
                  y: Math.max(0, Math.min(box.height, ev.clientY - box.top)),
                };
                updateLiveDragRectDom(
                  frame,
                  normalizeRect([dragStart.x, dragStart.y, dragCurrent.x, dragCurrent.y]),
                );
              }}
              @pointercancel=${(ev: PointerEvent) => {
                const frame = ev.currentTarget as HTMLElement;
                if (frame.hasPointerCapture(ev.pointerId)) {
                  frame.releasePointerCapture(ev.pointerId);
                }
                dragPageNumber = null;
                dragStart = null;
                dragCurrent = null;
                pointerDownInfo = null;
                clearLiveDragRectDom();
              }}
              @pointerup=${async (ev: PointerEvent) => {
                const frame = ev.currentTarget as HTMLElement;
                const down = pointerDownInfo;
                pointerDownInfo = null;
                const curTool = readerStore.get().activeTool;

                if (curTool === "image") {
                  if (frame.hasPointerCapture(ev.pointerId)) {
                    frame.releasePointerCapture(ev.pointerId);
                  }
                  clearLiveDragRectDom();
                  if (!dragStart || !dragCurrent) return;
                  const vpRect = normalizeRect([dragStart.x, dragStart.y, dragCurrent.x, dragCurrent.y]);
                  dragPageNumber = null;
                  dragStart = null;
                  dragCurrent = null;
                  if (vpRect[2] - vpRect[0] >= 8 && vpRect[3] - vpRect[1] >= 8) {
                    const capturedDataUrl = captureRegionFromPageFrame(frame, vpRect, pageW, pageH);
                    const pdfRect = normalizeRect(viewportRectToPdf(vpRect, scale));
                    try {
                      const created = await createAnnotation({
                        attachmentId: tab.attachmentId,
                        type: "image",
                        color: readerStore.get().activeColor,
                        pageIndex,
                        pageLabel: getPageLabel(pageIndex) ?? undefined,
                        rects: [pdfRect],
                      });
                      if (capturedDataUrl) {
                        setAnnotationImagePreview(created.id, capturedDataUrl);
                      }
                      readerStore.update((s) => ({ ...s, selectedAnnotationId: created.id }));
                      latestViewportProps?.onSelectAnnotation(created);
                    } catch (err) {
                      reportActionError(err);
                    }
                  }
                  latestViewportProps?.onChanged();
                  return;
                }

                const extracted = extractSelectionOnPage(frame, pageNumber, scale);
                if (extracted) {
                  if (curTool === "highlight" || curTool === "underline" || curTool === "note") {
                    await commitAnnotation(pageNumber, curTool, extracted.text, extracted.rects);
                  } else {
                    selectionDraft = extracted;
                    latestViewportProps?.onChanged();
                  }
                  return;
                }

                if (curTool === "select" && down && down.pageNumber === pageNumber) {
                  const box = frame.getBoundingClientRect();
                  const x = Math.max(0, Math.min(box.width, ev.clientX - box.left));
                  const y = Math.max(0, Math.min(box.height, ev.clientY - box.top));
                  if (Math.hypot(x - down.x, y - down.y) < 6) {
                    const hit = findAnnotationAtPoint(pageAnns, x, y, scale);
                    if (hit) {
                      readerStore.update((s) => ({ ...s, selectedAnnotationId: hit.id }));
                      latestViewportProps?.onSelectAnnotation(hit);
                      latestViewportProps?.onChanged();
                      return;
                    }
                  }
                }

                if (curTool === "note") {
                  const box = frame.getBoundingClientRect();
                  const cx = Math.max(8, Math.min(box.width - 8, ev.clientX - box.left));
                  const cy = Math.max(8, Math.min(box.height - 8, ev.clientY - box.top));
                  const pinPdf = normalizeRect(
                    viewportRectToPdf([cx - 8, cy - 8, cx + 8, cy + 8], scale),
                  );
                  try {
                    const created = await createAnnotation({
                      attachmentId: tab.attachmentId,
                      type: "note",
                      color: readerStore.get().activeColor,
                      pageIndex,
                      pageLabel: getPageLabel(pageIndex) ?? undefined,
                      rects: [pinPdf],
                    });
                    readerStore.update((s) => ({ ...s, selectedAnnotationId: created.id }));
                    latestViewportProps?.onSelectAnnotation(created);
                    latestViewportProps?.onChanged();
                  } catch (err) {
                    reportActionError(err);
                  }
                }
              }}
            >
              <canvas class="reader-page-canvas"></canvas>

              <div class="reader-overlay-layer">
                ${pageMatches.map(({ match, globalIdx }) =>
                  match.rects.map((rect) => {
                    const [x1, y1, x2, y2] = pdfRectToViewport(rect, scale);
                    const isActive = globalIdx === state.activeSearchMatchIndex;
                    return html`
                      <div
                        class=${isActive ? "reader-search-rect is-active" : "reader-search-rect"}
                        style=${`left:${x1}px;top:${y1}px;width:${Math.max(2, x2 - x1)}px;height:${Math.max(2, y2 - y1)}px;`}
                      ></div>
                    `;
                  }),
                )}

                ${pageAnns.map((ann) => {
                  const selected = state.selectedAnnotationId === ann.id;
                  const pinPoint = ann.type === "note" && ann.rects[0] ? pdfRectToViewport(ann.rects[0], scale) : null;
                  return html`
                    ${ann.rects.map(
                      (rect) => html`
                        <div
                          class=${selected ? "reader-ann-rect is-selected" : "reader-ann-rect"}
                          style=${annotationStyle(ann, rect, scale)}
                          @click=${(ev: Event) => {
                            ev.stopPropagation();
                            readerStore.update((s) => ({ ...s, selectedAnnotationId: ann.id }));
                            latestViewportProps?.onSelectAnnotation(ann);
                          }}
                        ></div>
                      `,
                    )}
                    ${pinPoint
                      ? html`
                          <button
                            type="button"
                            class="reader-note-pin"
                            style=${`left:${pinPoint[0]}px;top:${pinPoint[1]}px;background-color:${annotationColorVar(ann.color)};`}
                            aria-label=${m.readerAnnotationEdit()}
                            @click=${(ev: Event) => {
                              ev.stopPropagation();
                              readerStore.update((s) => ({ ...s, selectedAnnotationId: ann.id }));
                              latestViewportProps?.onSelectAnnotation(ann);
                            }}
                          >
                            ${readerIcon("message-square", 12)}
                          </button>
                        `
                      : nothing}
                  `;
                })}

                ${locatorRects.map(([x1, y1, x2, y2]) => {
                  return html`
                    <div
                      class="reader-locator-rect"
                      role="region"
                      aria-label=${m.readerLocatorHighlightAria()}
                      style=${`left:${x1}px;top:${y1}px;width:${Math.max(4, x2 - x1)}px;height:${Math.max(4, y2 - y1)}px;`}
                    ></div>
                  `;
                })}

                ${dragRect
                  ? html`
                      <div
                        class="reader-drag-rect"
                        style=${`left:${dragRect[0]}px;top:${dragRect[1]}px;width:${Math.max(2, dragRect[2] - dragRect[0])}px;height:${Math.max(2, dragRect[3] - dragRect[1])}px;`}
                      ></div>
                    `
                  : nothing}
              </div>

              <div class="reader-text-layer textLayer"></div>

              ${pageLinks.length > 0
                ? html`
                    <div class="reader-link-layer">
                      ${pageLinks.map((link: PageLink) => {
                        const [lx1, ly1, lx2, ly2] = pdfRectToViewport(link.rect, scale);
                        const label =
                          link.kind === "external"
                            ? link.url
                            : m.readerLinkGoToPage(link.destPageIndex + 1);
                        return html`
                          <a
                            class="reader-link-hit"
                            draggable="false"
                            href=${link.kind === "external" ? link.url : `#page-${link.destPageIndex + 1}`}
                            aria-label=${label}
                            title=${label}
                            style=${`left:${lx1}px;top:${ly1}px;width:${Math.max(4, lx2 - lx1)}px;height:${Math.max(4, ly2 - ly1)}px;`}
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
                  `
                : nothing}

              ${activeDraft
                ? html`
                    <div
                      class="reader-selection-bar"
                      style=${`left:${activeDraft.anchorX}px;top:${activeDraft.anchorY}px;`}
                      @pointerdown=${(ev: Event) => ev.stopPropagation()}
                      @pointerup=${(ev: Event) => ev.stopPropagation()}
                    >
                      <button
                        type="button"
                        class="reader-tool-btn"
                        aria-label=${m.readerToolHighlight()}
                        title=${m.readerToolHighlight()}
                        @click=${() =>
                          void commitAnnotation(
                            pageNumber,
                            "highlight",
                            activeDraft.text,
                            activeDraft.rects,
                          )}
                      >
                        ${readerIcon("highlighter", 14)}
                      </button>
                      <button
                        type="button"
                        class="reader-tool-btn"
                        aria-label=${m.readerToolUnderline()}
                        title=${m.readerToolUnderline()}
                        @click=${() =>
                          void commitAnnotation(
                            pageNumber,
                            "underline",
                            activeDraft.text,
                            activeDraft.rects,
                          )}
                      >
                        ${readerIcon("underline", 14)}
                      </button>
                      <button
                        type="button"
                        class="reader-tool-btn"
                        aria-label=${m.readerToolNote()}
                        title=${m.readerToolNote()}
                        @click=${() =>
                          void commitAnnotation(
                            pageNumber,
                            "note",
                            activeDraft.text,
                            activeDraft.rects,
                          )}
                      >
                        ${readerIcon("message-square-plus", 14)}
                      </button>
                    </div>
                  `
                : nothing}
            </div>
          `;
          pageTemplateCache.set(pageNumber, { key: pageKey, tpl });
          return tpl;
        })}
      </div>
    </main>
  `;
}

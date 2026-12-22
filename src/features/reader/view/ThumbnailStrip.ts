import { html, type TemplateResult } from "lit-html";
import { ref } from "lit-html/directives/ref.js";
import type { PDFViewer } from "../engine/embedpdf";
import { useMessages } from "../../../i18n/i18n";
import { getPageLabel, goToPage, readerStore } from "./readerState";

interface ThumbnailController {
  rootEl: HTMLElement;
  observer: IntersectionObserver | null;
  visiblePages: Set<number>;
  renderedKey: Map<number, string>;
  /** Cards currently registered with the observer, so renders only observe the difference. */
  observedCards: Set<HTMLElement>;
  viewerId: string;
  lastScrolledPage: number;
  lastScrolledDoc: string;
}

const controllers = new WeakMap<HTMLElement, ThumbnailController>();
let activeThumbEl: HTMLElement | null = null;
let thumbSyncQueued = false;
let thumbSyncSeq = 0;

function cleanupThumbnailObserver(el: HTMLElement | null): void {
  if (!el) return;
  const ctrl = controllers.get(el);
  if (!ctrl) return;
  ctrl.observer?.disconnect();
  ctrl.observer = null;
  ctrl.observedCards.clear();
  ctrl.visiblePages.clear();
  ctrl.renderedKey.clear();
  controllers.delete(el);
}

function scheduleThumbSync(el: HTMLElement): void {
  if (thumbSyncQueued) return;
  thumbSyncQueued = true;
  const seq = thumbSyncSeq;
  queueMicrotask(() => {
    thumbSyncQueued = false;
    if (seq !== thumbSyncSeq || activeThumbEl !== el || !el.isConnected) return;
    syncThumbnailObserver(el);
  });
}

function makeDocKey(attachmentId: string | null, numPages: number): string {
  return `${attachmentId ?? ""}:${numPages}`;
}

function scheduleThumbRender(
  ctrl: ThumbnailController,
  viewer: PDFViewer | null,
  docKey: string,
  pageNumber: number,
): void {
  if (!viewer) return;
  const card = ctrl.rootEl.querySelector<HTMLElement>(`.reader-thumb-btn[data-page="${pageNumber}"]`);
  const canvas = card?.querySelector<HTMLCanvasElement>("canvas.reader-thumb-canvas");
  if (!canvas) return;
  if (ctrl.renderedKey.get(pageNumber) === docKey && canvas.width > 0) return;

  ctrl.renderedKey.set(pageNumber, docKey);
  void viewer
    .renderThumbnail(pageNumber, canvas, 150)
    .catch(() => {
      if (ctrl.renderedKey.get(pageNumber) === docKey) {
        ctrl.renderedKey.delete(pageNumber);
      }
    });
}

function clearThumbCanvas(ctrl: ThumbnailController, pageNumber: number): void {
  const card = ctrl.rootEl.querySelector<HTMLElement>(`.reader-thumb-btn[data-page="${pageNumber}"]`);
  const canvas = card?.querySelector<HTMLCanvasElement>("canvas.reader-thumb-canvas");
  if (canvas) {
    readerStore.get().viewer?.cancelPageRender?.(canvas);
    if (canvas.width > 0 || canvas.height > 0) {
      canvas.width = 0;
      canvas.height = 0;
    }
  }
  ctrl.renderedKey.delete(pageNumber);
}

function ensureThumbnailObserver(el: Element | undefined): void {
  if (!(el instanceof HTMLElement)) {
    cleanupThumbnailObserver(activeThumbEl);
    activeThumbEl = null;
    thumbSyncSeq += 1;
    thumbSyncQueued = false;
    return;
  }
  if (activeThumbEl && activeThumbEl !== el) {
    cleanupThumbnailObserver(activeThumbEl);
  }
  activeThumbEl = el;
  if (el.querySelectorAll(".reader-thumb-btn[data-page]").length === 0 && readerStore.get().numPages > 0) {
    scheduleThumbSync(el);
    return;
  }
  syncThumbnailObserver(el);
}

function syncThumbnailObserver(el: HTMLElement): void {
  const state = readerStore.get();
  const numPages = state.numPages;
  const docKey = makeDocKey(state.activeTabId, numPages);

  let ctrl = controllers.get(el);
  if (!ctrl) {
    ctrl = {
      rootEl: el,
      observer: null,
      visiblePages: new Set<number>(),
      renderedKey: new Map<number, string>(),
      observedCards: new Set<HTMLElement>(),
      viewerId: docKey,
      lastScrolledPage: -1,
      lastScrolledDoc: "",
    };

    if (typeof IntersectionObserver !== "undefined") {
      ctrl.observer = new IntersectionObserver(
        (entries) => {
          const curState = readerStore.get();
          const curDocKey = makeDocKey(curState.activeTabId, curState.numPages);

          for (const entry of entries) {
            const p = Number((entry.target as HTMLElement).dataset.page);
            if (!Number.isFinite(p) || p < 1) continue;
            if (entry.isIntersecting) {
              ctrl!.visiblePages.add(p);
              scheduleThumbRender(ctrl!, curState.viewer, curDocKey, p);
            } else {
              ctrl!.visiblePages.delete(p);
              clearThumbCanvas(ctrl!, p);
            }
          }
        },
        { root: el, rootMargin: "160px 0px" },
      );
    }
    controllers.set(el, ctrl);
  }

  if (ctrl.viewerId !== docKey) {
    ctrl.viewerId = docKey;
    ctrl.renderedKey.clear();
    ctrl.lastScrolledPage = -1;
    ctrl.lastScrolledDoc = "";
    // New document: drop every registration so observer callbacks re-deliver fresh state.
    ctrl.observer?.disconnect();
    ctrl.observedCards.clear();
  }

  const cards = el.querySelectorAll<HTMLElement>(".reader-thumb-btn[data-page]");
  if (ctrl.observer) {
    const current = new Set(cards);
    for (const card of ctrl.observedCards) {
      if (!current.has(card)) {
        ctrl.observer.unobserve(card);
        ctrl.observedCards.delete(card);
      }
    }
    for (const card of current) {
      if (!ctrl.observedCards.has(card)) {
        ctrl.observer.observe(card);
        ctrl.observedCards.add(card);
      }
    }
  } else {
    const maxImmediate = Math.min(6, numPages);
    for (let p = 1; p <= maxImmediate; p += 1) {
      scheduleThumbRender(ctrl, state.viewer, docKey, p);
    }
  }

  for (const p of ctrl.visiblePages) {
    if (p <= numPages) {
      scheduleThumbRender(ctrl, state.viewer, docKey, p);
    }
  }

  if (
    state.currentPage > 0 &&
    (ctrl.lastScrolledPage !== state.currentPage || ctrl.lastScrolledDoc !== docKey)
  ) {
    const activeCard = el.querySelector?.<HTMLElement>(
      `.reader-thumb-btn[data-page="${state.currentPage}"]`,
    );
    if (activeCard) {
      ctrl.lastScrolledPage = state.currentPage;
      ctrl.lastScrolledDoc = docKey;
      activeCard.scrollIntoView?.({ block: "nearest" });
    }
  }
}

export function renderThumbnailStrip(): TemplateResult {
  const { m } = useMessages();
  const state = readerStore.get();
  const numPages = state.numPages;
  const activePage = state.currentPage;

  const pages = Array.from({ length: numPages }, (_, i) => i + 1);

  if (activeThumbEl && activeThumbEl.isConnected) {
    scheduleThumbSync(activeThumbEl);
  }

  return html`
    <div class="reader-thumb-strip" ${ref(ensureThumbnailObserver)}>
      ${pages.map((p) => {
        const label = getPageLabel(p - 1);
        const textLabel = label && label !== String(p)
          ? `${label} (${p})`
          : m.readerThumbnailPage(p);
        const isActive = p === activePage;
        return html`
          <button
            type="button"
            class=${isActive ? "reader-thumb-btn is-active" : "reader-thumb-btn"}
            data-page=${p}
            aria-current=${isActive ? "page" : "false"}
            @click=${() => goToPage(p, true)}
          >
            <canvas class="reader-thumb-canvas"></canvas>
            <span class="reader-thumb-label">${textLabel}</span>
          </button>
        `;
      })}
    </div>
  `;
}

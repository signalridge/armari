import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { resetAnnotationsStateForTests } from "./annotationsState";
import { renderReaderSearchBar } from "./ReaderSearchBar";
import { dismissNativeTooltip, renderReaderToolbar } from "./ReaderToolbar";
import { renderReaderViewShell } from "./ReaderView";
import { renderReaderViewport } from "./ReaderViewport";
import { renderThumbnailStrip } from "./ThumbnailStrip";
import { patchProperties } from "../../../testGlobals";
import {
  canNavigateBack,
  canNavigateForward,
  cancelOpenExternalLink,
  confirmOpenExternalLink,
  goToPage,
  navigateBack,
  navigateForward,
  navigateWithHistory,
  openDocument,
  readerStore,
  reportActionError,
  reportRenderError,
  requestOpenExternalLink,
  setActiveTool,
  dismissActionError,
  resetReaderStateForTests,
  setOpenPDFForTests,
} from "./readerState";
import { live } from "lit-html/directives/live.js";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import {
  FakeElement,
  FakeEvent,
  flattenTemplate,
  flushMicrotasks,
  installFakeDom,
} from "./dom.testkit";
import { createMockViewer, createNavHarness } from "./readerState.testkit";

describe("Reader state lifecycle, race guards, and UI v2 reader features", () => {
  let domCleanup: (() => void) | null = null;

  beforeEach(async () => {
    const installed = installFakeDom();
    domCleanup = installed.cleanup;
    await resetReaderStateForTests();
    resetAnnotationsStateForTests();
  });

  afterEach(async () => {
    setOpenPDFForTests(null);
    await resetReaderStateForTests();
    resetAnnotationsStateForTests();
    domCleanup?.();
    domCleanup = null;
  });
  test("Find-bar Escape stops propagation so the reader window handler does not also close the reader", () => {
    readerStore.update((st) => ({ ...st, searchOpen: true }));
    const flat = flattenTemplate(renderReaderSearchBar());
    const handlers = flat.values.filter((v): v is (ev: unknown) => void => typeof v === "function");
    let stopped = false;
    let prevented = false;
    const ev = {
      key: "Escape",
      target: { value: "" },
      preventDefault: () => {
        prevented = true;
      },
      stopPropagation: () => {
        stopped = true;
      },
    };
    for (const h of handlers) {
      try {
        h(ev);
      } catch {
        // unrelated handlers (input, buttons) may not accept this fake event
      }
    }
    readerStore.update((st) => ({ ...st, searchOpen: false }));
    expect(prevented).toBe(true);
    expect(stopped).toBe(true);
  });
  test("fit-width refits only on mount or viewport width change, never when the page changes (mixed page sizes)", async () => {
    setOpenPDFForTests(async () => createMockViewer());
    await openDocument({
      paperId: "p-fit",
      attachmentId: "att-fit",
      title: "Fit Paper",
      url: "https://mock/att-fit",
    });
    // Page 2 is a wide landscape page (appendix table); the saved preset is fit-width.
    readerStore.update((cur) => ({
      ...cur,
      zoomPreset: "fit-width",
      pageDimensions: { 1: { width: 612, height: 792 }, 2: { width: 1224, height: 792 }, 3: { width: 612, height: 792 } },
      positionsByAttachment: {
        ...cur.positionsByAttachment,
        "att-fit": { page: 1, scale: 1, zoomPreset: "fit-width", updatedAt: 1 },
      },
    }));

    const localDom = installFakeDom();
    const resizeCallbacks: Array<() => void> = [];
    const restoreRO = patchProperties(globalThis, {
      ResizeObserver: class {
        constructor(cb: () => void) {
          resizeCallbacks.push(cb);
        }
        observe() {}
        disconnect() {}
      },
    });
    const { fakeViewport } = createNavHarness(localDom.document, []);
    let refFn: ((el?: Element) => void) | null = null;
    try {
      const flat = flattenTemplate(renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} }));
      const refDir = flat.values.find(
        (v) => v && typeof v === "object" && "values" in v && typeof (v as { values: unknown[] }).values[0] === "function",
      ) as { values: Array<(el?: Element) => void> };
      refFn = refDir.values[0]!;
      refFn(fakeViewport as unknown as Element);
      await flushMicrotasks(4);
      const mountScale = readerStore.get().scale;
      expect(mountScale).toBeCloseTo((900 - 48) / 612, 2);

      // Scrolling onto / jumping to the wide page must NOT rescale the whole document.
      for (const page of [2, 3, 1, 2]) {
        goToPage(page, true);
        renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
        await flushMicrotasks(4);
        expect(readerStore.get().scale).toBe(mountScale);
      }

      // A real width change (ResizeObserver) refits to the current page.
      (fakeViewport as unknown as { clientWidth: number }).clientWidth = 600;
      // Rendering records the mock viewer's page sizes; restore the mixed sizes before the resize.
      readerStore.update((cur) => ({
        ...cur,
        pageDimensions: { 1: { width: 612, height: 792 }, 2: { width: 1224, height: 792 }, 3: { width: 612, height: 792 } },
      }));
      expect(resizeCallbacks.length).toBeGreaterThan(0);
      for (const cb of resizeCallbacks) cb();
      expect(readerStore.get().scale).toBeCloseTo((600 - 48) / 1224, 2);
    } finally {
      refFn?.(undefined);
      restoreRO();
      localDom.cleanup();
    }
  });

  test("a programmatic jump holds scroll-derived page updates until the target is reached or the user takes over", async () => {
    setOpenPDFForTests(async () => createMockViewer());
    await openDocument({
      paperId: "p-jump",
      attachmentId: "att-jump",
      title: "Jump Paper",
      url: "https://mock/att-jump",
    });
    const localDom = installFakeDom();
    const rafQueue: Array<() => void> = [];
    const restoreRaf = patchProperties(globalThis, {
      requestAnimationFrame: (cb: () => void) => {
        rafQueue.push(cb);
        return rafQueue.length;
      },
    });
    const { fakeViewport } = createNavHarness(localDom.document, []);
    // Frame tops: viewport top is 0, so vpTop = 48. The nearest frame to y=48 wins.
    const frames = (fakeViewport as unknown as { querySelectorAll(s: string): FakeElement[] }).querySelectorAll(
      ".reader-page-frame[data-page]",
    );
    let tops = [0, 800, 1600];
    let jumpMoves = true;
    const viewportBox = fakeViewport as unknown as { scrollTop: number };
    viewportBox.scrollTop = 0;
    frames.forEach((f, i) => {
      (f as unknown as { scrollIntoView(): void }).scrollIntoView = () => {
        if (jumpMoves) viewportBox.scrollTop += 100;
      };
      (f as unknown as { getBoundingClientRect(): object }).getBoundingClientRect = () => ({
        top: tops[i]!,
        bottom: tops[i]! + 792,
      });
    });
    (fakeViewport as unknown as { getBoundingClientRect(): object }).getBoundingClientRect = () => ({
      top: 0,
      bottom: 700,
    });
    let refFn: ((el?: Element) => void) | null = null;
    try {
      const flat = flattenTemplate(renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} }));
      const refDir = flat.values.find(
        (v) => v && typeof v === "object" && "values" in v && typeof (v as { values: unknown[] }).values[0] === "function",
      ) as { values: Array<(el?: Element) => void> };
      refFn = refDir.values[0]!;
      refFn(fakeViewport as unknown as Element);
      await flushMicrotasks(4);

      goToPage(3, true);
      renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
      await flushMicrotasks(4);
      expect(readerStore.get().currentPage).toBe(3);

      const fireScroll = () => {
        fakeViewport.dispatchEvent(new FakeEvent("scroll"));
        while (rafQueue.length > 0) rafQueue.shift()!();
      };
      // Mid-jump the nearest frame is still page 1: the update must be ignored, not rewrite currentPage.
      fireScroll();
      expect(readerStore.get().currentPage).toBe(3);

      // Reaching the target releases the hold; later scrolls track normally (keyboard/scrollbar included).
      tops = [-1600, -800, 0];
      fireScroll();
      expect(readerStore.get().currentPage).toBe(3);
      tops = [-800, 0, 800];
      fireScroll();
      expect(readerStore.get().currentPage).toBe(2);

      // User input (wheel/key/pointer) releases the hold immediately even before the target is reached.
      goToPage(3, true);
      renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
      await flushMicrotasks(4);
      tops = [0, 800, 1600];
      fakeViewport.dispatchEvent(new FakeEvent("keydown"));
      fireScroll();
      expect(readerStore.get().currentPage).toBe(1);

      // A jump that does not move the viewport (already there / max scroll) never sets the hold,
      // since no scrollend would ever release it.
      jumpMoves = false;
      goToPage(3, true);
      renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
      await flushMicrotasks(4);
      tops = [-800, 0, 800];
      fireScroll();
      expect(readerStore.get().currentPage).toBe(2);
    } finally {
      refFn?.(undefined);
      restoreRaf();
      localDom.cleanup();
    }
  });

  test("the thumbnail strip observes only added cards on re-render instead of re-observing every thumbnail", async () => {
    setOpenPDFForTests(async () => createMockViewer());
    await openDocument({
      paperId: "p-thumb",
      attachmentId: "att-thumb",
      title: "Thumb Paper",
      url: "https://mock/att-thumb",
    });
    const localDom = installFakeDom();
    const observed: string[] = [];
    let disconnects = 0;
    const restoreIO = patchProperties(globalThis, {
      IntersectionObserver: class {
        observe(el: { getAttribute(n: string): string | null }) {
          observed.push(el.getAttribute("data-page") ?? "?");
        }
        unobserve() {}
        disconnect() {
          disconnects += 1;
        }
      },
    });
    const { fakeViewport } = createNavHarness(localDom.document, []);
    const cards = (fakeViewport as unknown as { querySelectorAll(s: string): FakeElement[] }).querySelectorAll(
      ".reader-page-frame[data-page]",
    );
    // The thumbnail controller queries ".reader-thumb-btn[data-page]"; reuse the frame fakes as cards.
    (fakeViewport as unknown as { querySelectorAll: (s: string) => FakeElement[] }).querySelectorAll = () => cards;
    let refFn: ((el?: Element) => void) | null = null;
    try {
      const flat = flattenTemplate(renderThumbnailStrip());
      const refDir = flat.values.find(
        (v) => v && typeof v === "object" && "values" in v && typeof (v as { values: unknown[] }).values[0] === "function",
      ) as { values: Array<(el?: Element) => void> };
      refFn = refDir.values[0]!;
      refFn(fakeViewport as unknown as Element);
      await flushMicrotasks(4);
      expect(observed.length).toBe(3);
      const disconnectsAfterMount = disconnects;

      // Re-renders (scroll-driven page changes) must not touch the observer registrations.
      for (let i = 0; i < 5; i += 1) {
        renderThumbnailStrip();
        await flushMicrotasks(4);
      }
      expect(observed.length).toBe(3);
      expect(disconnects).toBe(disconnectsAfterMount);
    } finally {
      refFn?.(undefined);
      restoreIO();
      localDom.cleanup();
    }
  });

  test("page input binds .value through live() so the DOM value resyncs", () => {
    setActiveCatalogLocale("en");
    const flat = flattenTemplate(renderReaderToolbar({ onBack: () => {}, onOpenExportModal: () => {} }));
    const liveClass = (live("") as unknown as { _$litDirective$: unknown })._$litDirective$;
    const liveValues = flat.values.filter(
      (v) => typeof v === "object" && v !== null && (v as { _$litDirective$?: unknown })._$litDirective$ === liveClass,
    );
    expect(liveValues.length).toBe(1);
  });

  test("render-failed banner offers Retry and the page navigation group has its own accessible label", () => {
    setActiveCatalogLocale("en");
    reportRenderError(new Error("boom"));
    const banner = flattenTemplate(renderReaderViewShell({ onChanged: () => {} })).markup;
    expect(banner).toContain("Retry");
    dismissActionError();
    reportActionError(new Error("save failed"));
    expect(flattenTemplate(renderReaderViewShell({ onChanged: () => {} })).markup).not.toContain("Retry");
    dismissActionError();

    const toolbar = flattenTemplate(renderReaderToolbar({ onBack: () => {}, onOpenExportModal: () => {} }));
    expect(toolbar.markup).toContain('role="group"');
    const values = toolbar.values.filter((v) => typeof v === "string") as string[];
    expect(values).toContain("Page navigation");
    expect(values.filter((v) => v === "Page number").length).toBe(1);
  });

  test("clicking a page-nav button drops its native tooltip until pointerleave or blur", () => {
    for (const evt of ["pointerleave", "blur"]) {
      const attrs = new Map<string, string>([["title", "Next Page"]]);
      const handlers = new Map<string, () => void>();
      const btn = {
        getAttribute: (k: string) => attrs.get(k) ?? null,
        removeAttribute: (k: string) => void attrs.delete(k),
        setAttribute: (k: string, v: string) => void attrs.set(k, v),
        addEventListener: (type: string, cb: () => void) => void handlers.set(type, cb),
        removeEventListener: (type: string) => void handlers.delete(type),
      };
      dismissNativeTooltip({ currentTarget: btn } as unknown as MouseEvent);
      expect(attrs.has("title")).toBe(false);
      handlers.get(evt)?.();
      expect(attrs.get("title")).toBe("Next Page");
      expect(handlers.size).toBe(0);
    }
  });

  test("ArrowLeft/Right on a tab stops propagation and does not turn pages on interactive controls", async () => {
    setOpenPDFForTests(async () => ({ ...createMockViewer(), numPages: 5 }));
    await openDocument({
      paperId: "p-kbd",
      attachmentId: "att-kbd",
      title: "Keyboard Doc",
      url: "/api/v1/attachments/att-kbd",
    });

    readerStore.update((s) => ({
      ...s,
      tabs: [
        ...s.tabs,
        {
          id: "tab-2",
          paperId: "p-kbd-2",
          attachmentId: "att-kbd-2",
          title: "Doc 2",
          citationKey: null,
          url: "/api/v1/attachments/att-kbd-2",
          sha256: "",
        },
      ],
      currentPage: 2,
    }));

    const tpl = renderReaderViewShell({ onChanged: () => {} });
    const flat = flattenTemplate(tpl);
    const tabKeyDown = flat.values.find(
      (v): v is (ev: KeyboardEvent) => void => typeof v === "function" && v.toString().includes("ArrowRight"),
    );
    expect(tabKeyDown).toBeTruthy();

    let stopped = false;
    tabKeyDown!({
      key: "ArrowRight",
      isComposing: false,
      keyCode: 39,
      preventDefault: () => {},
      stopPropagation: () => {
        stopped = true;
      },
    } as unknown as KeyboardEvent);
    expect(stopped).toBe(true);
    await flushMicrotasks(8);

    // Also test global reader window keydown ignores interactive targets for ArrowRight.
    readerStore.update((s) => ({ ...s, currentPage: 2 }));
    const rootRef = flat.values.find(
      (v) => v && typeof v === "object" && "values" in v && typeof (v as { values: unknown[] }).values[0] === "function",
    ) as { values: Array<(el?: Element) => void> } | undefined;
    expect(rootRef).toBeTruthy();

    const localDom = installFakeDom();
    const listeners: Array<(ev: KeyboardEvent) => void> = [];
    const origAdd = window.addEventListener.bind(window);
    const origRem = window.removeEventListener.bind(window);
    window.addEventListener = ((t: string, fn: (ev: KeyboardEvent) => void) => {
      if (t === "keydown") listeners.push(fn);
      origAdd(t, fn as EventListener);
    }) as typeof window.addEventListener;
    try {
      const rootEl = new FakeElement("section", localDom.document);
      rootRef!.values[0]!(rootEl as unknown as Element);
      const handler = listeners[listeners.length - 1]!;
      const btnTarget = {
        tagName: "BUTTON",
        isContentEditable: false,
        closest: (sel: string) => (sel.includes("button") ? {} : null),
      };
      handler({
        key: "ArrowRight",
        metaKey: false,
        ctrlKey: false,
        isComposing: false,
        keyCode: 39,
        target: btnTarget,
        preventDefault: () => {},
        stopPropagation: () => {},
      } as unknown as KeyboardEvent);
      expect(readerStore.get().currentPage).toBe(2);
      rootRef!.values[0]!(undefined);
    } finally {
      window.addEventListener = origAdd;
      window.removeEventListener = origRem;
      localDom.cleanup();
    }
  });

  test("in-PDF link navigation: internal destination Y jumps, back/forward history (Cmd+[/Cmd+]), and external URL confirmation dialog", async () => {
    setOpenPDFForTests(async () => createMockViewer());
    await openDocument({
      paperId: "p-link",
      attachmentId: "att-link",
      title: "Linked Paper",
      url: "https://mock/att-link",
    });

    // Populate extracted page links for page 1 (index 0).
    readerStore.update((s) => ({
      ...s,
      currentPage: 1,
      pageLinks: {
        0: [
          {
            id: "l-int",
            kind: "internal",
            rect: [72, 120, 120, 134],
            destPageIndex: 2,
            destYPoints: 340,
          },
          {
            id: "l-ext",
            kind: "external",
            rect: [72, 160, 260, 174],
            url: "https://arxiv.org/abs/1706.03762",
          },
        ],
      },
    }));

    expect(canNavigateBack()).toBe(false);
    expect(canNavigateForward()).toBe(false);

    // Viewport renders link anchors in select mode and omits them when drawing annotations.
    const selectTpl = renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
    const selectHtml = flattenTemplate(selectTpl).markup;
    expect(selectHtml).toContain("reader-link-layer");
    expect(selectHtml).toContain("reader-link-hit");

    setActiveTool("highlight");
    const hlTpl = renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
    expect(flattenTemplate(hlTpl).markup).not.toContain("reader-link-hit");
    setActiveTool("select");

    // Clicking the internal link anchor jumps with Y offset and pushes Back history.
    const linkHandlers = flattenTemplate(
      renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} }),
    ).values.filter((v): v is (ev: Event) => void => typeof v === "function" && v.toString().includes("requestOpenExternalLink"));
    expect(linkHandlers.length).toBeGreaterThanOrEqual(2);
    linkHandlers[0]!({
      preventDefault: () => {},
      stopPropagation: () => {},
    } as unknown as Event);

    expect(readerStore.get().currentPage).toBe(3);
    expect(readerStore.get().pendingScrollTarget?.yPoints).toBe(340);
    expect(canNavigateBack()).toBe(true);
    expect(canNavigateForward()).toBe(false);

    // Clicking external link requires confirmation dialog instead of opening immediately.
    const openedUrls: string[] = [];
    expect(requestOpenExternalLink("javascript:alert(1)")).toBe(false);
    linkHandlers[1]!({
      preventDefault: () => {},
      stopPropagation: () => {},
    } as unknown as Event);
    expect(readerStore.get().pendingExternalUrl).toBe("https://arxiv.org/abs/1706.03762");
    const shellText = flattenTemplate(renderReaderViewShell({ onChanged: () => {} })).markup;
    expect(shellText).toContain("reader-external-url");

    cancelOpenExternalLink();
    expect(readerStore.get().pendingExternalUrl).toBeNull();
    expect(requestOpenExternalLink("https://arxiv.org/abs/1706.03762")).toBe(true);
    confirmOpenExternalLink((u) => openedUrls.push(u));
    expect(openedUrls).toEqual(["https://arxiv.org/abs/1706.03762"]);
    expect(readerStore.get().pendingExternalUrl).toBeNull();

    // NavigateBack and NavigateForward round-trip cleanly (including via Cmd+[ / Cmd+]).
    expect(navigateBack()).toBe(true);
    expect(readerStore.get().currentPage).toBe(1);
    expect(canNavigateForward()).toBe(true);

    expect(navigateForward()).toBe(true);
    expect(readerStore.get().currentPage).toBe(3);

    const localDom = installFakeDom();
    const listeners: Array<(ev: KeyboardEvent) => void> = [];
    const origAdd = window.addEventListener.bind(window);
    const origRem = window.removeEventListener.bind(window);
    window.addEventListener = ((t: string, fn: (ev: KeyboardEvent) => void) => {
      if (t === "keydown") listeners.push(fn);
      origAdd(t, fn as EventListener);
    }) as typeof window.addEventListener;
    let rootRefFn: ((el?: Element) => void) | undefined;
    try {
      const shellTpl = renderReaderViewShell({ onChanged: () => {} });
      const rootRef = flattenTemplate(shellTpl).values.find(
        (v) => v && typeof v === "object" && "values" in v && typeof (v as { values: unknown[] }).values[0] === "function",
      ) as { values: Array<(el?: Element) => void> } | undefined;
      rootRefFn = rootRef?.values[0];
      const rootEl = new FakeElement("section", localDom.document);
      rootRefFn!(rootEl as unknown as Element);
      const handler = listeners[listeners.length - 1]!;
      handler({
        key: "[",
        metaKey: true,
        ctrlKey: false,
        altKey: false,
        isComposing: false,
        keyCode: 219,
        preventDefault: () => {},
        stopPropagation: () => {},
      } as unknown as KeyboardEvent);
      expect(readerStore.get().currentPage).toBe(1);
      handler({
        key: "]",
        metaKey: true,
        ctrlKey: false,
        altKey: false,
        isComposing: false,
        keyCode: 221,
        preventDefault: () => {},
        stopPropagation: () => {},
      } as unknown as KeyboardEvent);
      expect(readerStore.get().currentPage).toBe(3);

      // Direct navigateWithHistory clears forward stack.
      navigateBack();
      navigateWithHistory(2, 120);
      expect(canNavigateForward()).toBe(false);
    } finally {
      rootRefFn?.(undefined);
      window.addEventListener = origAdd;
      window.removeEventListener = origRem;
      localDom.cleanup();
    }
  });
});

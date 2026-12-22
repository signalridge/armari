import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { resetAnnotationsStateForTests } from "./annotationsState";
import { renderReaderToolbar } from "./ReaderToolbar";
import { renderReaderViewShell } from "./ReaderView";
import { renderReaderViewport } from "./ReaderViewport";
import {
  autoFitViewportIfNeeded,
  clearSearch,
  computeInitialTabZoom,
  goToPage,
  nextPage,
  openDocument,
  persistReadingPosition,
  prevPage,
  readerStore,
  reportActionError,
  reportRenderError,
  dismissActionError,
  resetReaderStateForTests,
  retryActiveDocument,
  runSearch,
  setActiveTool,
  setCurrentVisiblePage,
  setOpenPDFForTests,
  setScale,
  stepSearchMatch,
  switchTab,
} from "./readerState";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import type { PDFViewer } from "../engine/embedpdf";
import {
  FakeElement,
  FakeEvent,
  FakeKeyboardEvent,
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

  test("ReaderViewport ref defers attachment until lit-html child frames commit and deduplicates in-flight renders", async () => {
    const localDom = installFakeDom();
    let renderCalls = 0;
    let resolvePageRender!: () => void;
    const mockViewer = createMockViewer();
    mockViewer.renderPageInto = async (pageNum, canvas, _textLayer, scale) => {
      renderCalls += 1;
      await new Promise<void>((r) => {
        resolvePageRender = r;
      });
      canvas.width = Math.round(612 * scale);
      canvas.height = Math.round(792 * scale);
      return { page: pageNum, widthPoints: 612, heightPoints: 792, durationMs: 1 };
    };
    setOpenPDFForTests(async () => mockViewer);

    class MockDomEl extends FakeElement {
      width = 0;
      height = 0;
      override querySelectorAll(selector: string): MockDomEl[] {
        const out: MockDomEl[] = [];
        const walk = (n: FakeElement) => {
          for (const ch of n.childNodes) {
            if (ch instanceof MockDomEl) {
              if (
                selector.includes("reader-page-frame") &&
                ch.getAttribute("class")?.includes("reader-page-frame") &&
                ch.getAttribute("data-page") !== null
              ) {
                out.push(ch);
              } else if (
                selector.includes("reader-page-canvas") &&
                ch.tagName === "CANVAS" &&
                ch.getAttribute("class")?.includes("reader-page-canvas")
              ) {
                out.push(ch);
              }
              walk(ch);
            }
          }
        };
        walk(this);
        return out;
      }
      querySelector(selector: string): MockDomEl | null {
        const pageMatch = /\[data-page="(\d+)"\]/.exec(selector);
        if (pageMatch) {
          return (
            this.querySelectorAll(".reader-page-frame[data-page]").find(
              (f) => f.getAttribute("data-page") === pageMatch[1],
            ) ?? null
          );
        }
        return this.querySelectorAll(selector)[0] ?? null;
      }
    }

    try {
      await openDocument({
        paperId: "p-ref-timing",
        attachmentId: "att-ref-timing",
        title: "Ref Timing Test",
        url: "armari-pdf://paper/att-ref-timing",
      });

      const vpTpl = renderReaderViewport({
        onSelectAnnotation: () => {},
        onChanged: () => {},
      });
      const flat = flattenTemplate(vpTpl);
      const refDir = flat.values.find(
        (v): v is { values: [(el?: Element) => void] } =>
          Boolean(
            v &&
              typeof v === "object" &&
              "values" in v &&
              typeof (v as { values: unknown[] }).values?.[0] === "function",
          ),
      );
      expect(refDir).toBeTruthy();

      const fakeViewport = new MockDomEl("main", localDom.document);
      const fakeFrame = new MockDomEl("div", localDom.document);
      fakeFrame.setAttribute("class", "reader-page-frame");
      fakeFrame.setAttribute("data-page", "1");
      const fakeCanvas = new MockDomEl("canvas", localDom.document);
      fakeCanvas.setAttribute("class", "reader-page-canvas");
      fakeFrame.appendChild(fakeCanvas);

      // Simulate lit-html calling ref(viewportEl) BEFORE child pages.map(...) commits.
      refDir!.values[0](fakeViewport as unknown as Element);
      expect(renderCalls).toBe(0);

      // Simulate lit-html committing children synchronously right after element ref.
      fakeViewport.appendChild(fakeFrame);
      await flushMicrotasks(4);

      expect(renderCalls).toBe(1);

      // Re-invoking ref while render is still in flight must NOT start/cancel a duplicate render.
      refDir!.values[0](fakeViewport as unknown as Element);
      await flushMicrotasks(2);
      expect(renderCalls).toBe(1);

      resolvePageRender();
      await flushMicrotasks(4);
      expect(fakeCanvas.width).toBeGreaterThan(0);

      refDir!.values[0](undefined);
    } finally {
      localDom.cleanup();
    }
  });

  test("every icon-only ReaderToolbar button has localized title + aria-label, narrow viewport defaults to fit-width while remembering user zoom per paper, and statusbar hides developer telemetry", async () => {
    setOpenPDFForTests(async () => createMockViewer({ pageDims: { width: 612, height: 792 } }));

    // 1. Narrow viewport (640px reader viewport at 900x700) defaults to fit-width (< 1.0), not 1.25.
    const narrowZoom = computeInitialTabZoom("att-narrow", 612, 640);
    expect(narrowZoom.zoomPreset).toBe("fit-width");
    expect(narrowZoom.scale).toBeCloseTo((640 - 48) / 612, 2);

    // Wide viewport (1020px reader viewport at 1280x800) fits 125% comfortably and keeps 1.25.
    const wideZoom = computeInitialTabZoom("att-wide", 612, 1020);
    expect(wideZoom.scale).toBe(1.25);

    await openDocument({
      paperId: "p-zoom-1",
      attachmentId: "att-zoom-1",
      title: "Paper One",
      url: "https://mock/att-zoom-1",
    });
    autoFitViewportIfNeeded(640);
    expect(readerStore.get().zoomPreset).toBe("fit-width");
    expect(readerStore.get().scale).toBeLessThan(1.0);

    // Explicit user zoom on Paper One is remembered per paper across tab switches.
    setScale(1.5);
    expect(readerStore.get().positionsByAttachment["att-zoom-1"]?.scale).toBe(1.5);
    expect(readerStore.get().positionsByAttachment["att-zoom-1"]?.zoomPreset).toBe("custom");

    await openDocument({
      paperId: "p-zoom-2",
      attachmentId: "att-zoom-2",
      title: "Paper Two",
      url: "https://mock/att-zoom-2",
    });
    autoFitViewportIfNeeded(640);
    expect(readerStore.get().zoomPreset).toBe("fit-width");

    await switchTab("tab-att-zoom-1");
    expect(readerStore.get().scale).toBe(1.5);
    expect(readerStore.get().zoomPreset).toBe("custom");

    // 2. Status bar does NOT render visible byte-range request telemetry text.
    setActiveCatalogLocale("de");
    try {
      const shellMarkup = flattenTemplate(
        renderReaderViewShell({ onClose: () => {}, onChanged: () => {} }),
      ).markup;
      expect(shellMarkup).not.toContain("Bereich geladen");
      expect(shellMarkup).not.toContain("reader-statusbar-stats");

      // 3. Every button in ReaderToolbar has a non-empty localized aria-label AND title across locales.
      const extractButtons = (localeTag: string) => {
        setActiveCatalogLocale(localeTag);
        const tbMarkup = flattenTemplate(
          renderReaderToolbar({ onBack: () => {}, onOpenExportModal: () => {} }),
        ).markup;
        const btnTags = tbMarkup.match(/<button\b[\s\S]*?>/g) ?? [];
        expect(btnTags.length).toBeGreaterThanOrEqual(21);
        return btnTags.map((tag) => {
          const ariaMatch = /\baria-label=(?:"([^"]*)"|([^\n>]*))/.exec(tag);
          const titleMatch = /\btitle=(?:"([^"]*)"|([^\n>]*))/.exec(tag);
          const aria = (ariaMatch?.[1] ?? ariaMatch?.[2] ?? "").trim();
          const title = (titleMatch?.[1] ?? titleMatch?.[2] ?? "").trim();
          expect(aria.length).toBeGreaterThan(0);
          expect(title.length).toBeGreaterThan(0);
          return { aria, title };
        });
      };

      const enBtns = extractButtons("en");
      const deBtns = extractButtons("de");
      const jaBtns = extractButtons("ja");
      const zhBtns = extractButtons("zh-Hans");
      expect(deBtns.map((b) => b.title)).not.toEqual(enBtns.map((b) => b.title));
      expect(jaBtns.map((b) => b.aria)).not.toEqual(enBtns.map((b) => b.aria));
      expect(zhBtns.map((b) => b.title)).not.toEqual(enBtns.map((b) => b.title));

      // 4. Compact viewport (< 960px) collapses secondary actions into a localized ⋯ overflow trigger.
      setActiveCatalogLocale("de");
      const compactMarkup = flattenTemplate(
        renderReaderToolbar({ onBack: () => {}, onOpenExportModal: () => {}, viewportWidth: 880 }),
      ).markup;
      expect(compactMarkup).toContain("reader-more-anchor");
      expect(compactMarkup).toContain("Weitere Aktionen");
    } finally {
      setActiveCatalogLocale("en");
    }
  });

  test("goToPage, nextPage, and prevPage scroll the already-mounted viewport without lit-html re-invoking ref()", async () => {
    setOpenPDFForTests(async () => createMockViewer());
    await openDocument({
      paperId: "p-scroll-nav",
      attachmentId: "att-scroll-nav",
      title: "Scroll Nav Paper",
      url: "https://mock/att-scroll-nav",
    });

    const localDom = installFakeDom();
    const scrolledPages: number[] = [];
    const { fakeViewport } = createNavHarness(localDom.document, scrolledPages);

    let refFn: ((el?: Element) => void) | null = null;
    try {
      const tpl = renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
      const flat = flattenTemplate(tpl);
      const refDir = flat.values.find(
        (v) => v && typeof v === "object" && "values" in v && typeof (v as { values: unknown[] }).values[0] === "function",
      ) as { values: Array<(el?: Element) => void> } | undefined;
      expect(refDir).toBeDefined();
      refFn = refDir!.values[0]!;

      // Mount ONCE (lit-html never re-invokes ref(bindViewportRef) on subsequent re-renders of the same element).
      refFn(fakeViewport as unknown as Element);
      await flushMicrotasks(4);
      scrolledPages.length = 0;

      // Navigate via goToPage(3), prevPage() -> 2, nextPage() -> 3 while re-rendering WITHOUT re-invoking ref().
      goToPage(3, true);
      renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
      await flushMicrotasks(4);
      expect(scrolledPages).toEqual([3]);

      prevPage();
      renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
      await flushMicrotasks(4);
      expect(scrolledPages).toEqual([3, 2]);

      nextPage();
      renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
      await flushMicrotasks(4);
      expect(scrolledPages).toEqual([3, 2, 3]);
    } finally {
      refFn?.(undefined);
      localDom.cleanup();
    }
  });

  test("the highlight tool does not re-render forever on a page with links", async () => {
    const viewer = createMockViewer();
    viewer.getPageLinks = async (pageIndex) => [
      { id: `l${pageIndex}`, kind: "external", rect: [10, 10, 60, 20], url: "https://example.org/" },
    ];
    // The text layer never settles, as when the worker's reply is still on its way.
    viewer.renderTextLayerInto = () => new Promise<void>(() => {});
    setOpenPDFForTests(async () => viewer);
    await openDocument({
      paperId: "p-links-tool",
      attachmentId: "att-links-tool",
      title: "Linked Paper",
      url: "https://mock/att-links-tool",
    });

    const localDom = installFakeDom();
    const { fakeViewport } = createNavHarness(localDom.document, []);
    let renders = 0;
    // The cap keeps a regression a failed assertion instead of a hung test run.
    const renderViewport = () => {
      renders += 1;
      return renderReaderViewport({
        onSelectAnnotation: () => {},
        onChanged: () => {
          if (renders < 200) renderViewport();
        },
      });
    };
    let refFn: ((el?: Element) => void) | null = null;
    try {
      const flat = flattenTemplate(renderViewport());
      const refDir = flat.values.find(
        (v) => v && typeof v === "object" && "values" in v && typeof (v as { values: unknown[] }).values[0] === "function",
      ) as { values: Array<(el?: Element) => void> } | undefined;
      refFn = refDir!.values[0]!;
      refFn(fakeViewport as unknown as Element);
      await new Promise((r) => setTimeout(r, 120));
      expect(readerStore.get().pageLinks[0]).toHaveLength(1);

      setActiveTool("highlight");
      renders = 0;
      renderViewport();
      await new Promise((r) => setTimeout(r, 20));
      expect(renders).toBeLessThan(5);
    } finally {
      refFn?.(undefined);
      localDom.cleanup();
    }
  });

  test("page templates follow a new search and moved annotations with unchanged counts", async () => {
    setOpenPDFForTests(async () => createMockViewer());
    await openDocument({
      paperId: "p-cache",
      attachmentId: "att-cache",
      title: "Cache Paper",
      url: "https://mock/att-cache",
    });
    const render = () =>
      JSON.stringify(flattenTemplate(renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} })));
    const match = (x: number) => ({ pageIndex: 0, text: "x", rects: [[x, 10, x + 20, 20]] }) as never;

    readerStore.update((s) => ({ ...s, searchMatches: [match(10)], activeSearchMatchIndex: 0 }));
    const first = render();
    expect(render()).toBe(first);
    readerStore.update((s) => ({ ...s, searchMatches: [match(90)] }));
    expect(render()).not.toBe(first);
  });

  test("ReaderToolbar distinguishes labelled Back button from grouped vertical chevron-up/down page navigation", () => {
    setActiveCatalogLocale("en");
    const tb = flattenTemplate(renderReaderToolbar({ onBack: () => {}, onOpenExportModal: () => {} }));
    // Back button is a labelled text button ("Library") with tooltip/aria "Back to Library".
    expect(tb.markup).toContain("reader-back-btn");
    expect(tb.markup).toContain("<span>Library</span>");
    expect(tb.markup).toContain("Back to Library");
    // Page navigation uses vertical chevron-up / chevron-down inside a grouped .reader-page-nav control.
    const pageNavIdx = tb.markup.indexOf("reader-page-nav");
    expect(pageNavIdx).toBeGreaterThan(-1);
    const pageNavSlice = tb.markup.slice(pageNavIdx, pageNavIdx + 1800);
    expect(pageNavSlice).toContain("Previous Page");
    expect(pageNavSlice).toContain("Next Page");
    // Must use chevron-up and chevron-down paths rather than horizontal chevron-left/right.
    expect(pageNavSlice).toContain("M213.66,165.66");
    expect(pageNavSlice).toContain("M213.66,101.66");
    expect(pageNavSlice).not.toContain("M165.66,202.34");
  });

  test("render errors use readerPageRenderFailed instead of misleading readerAnnotationSaveFailed", () => {
    setActiveCatalogLocale("en");
    reportRenderError(new Error("WASM trap"));
    const renderBanner = flattenTemplate(renderReaderViewShell({ onChanged: () => {} })).markup;
    expect(renderBanner).toContain("Failed to render PDF page: WASM trap");
    expect(renderBanner).not.toContain("Failed to save annotation");

    reportActionError(new Error("permission denied"));
    const annotBanner = flattenTemplate(renderReaderViewShell({ onChanged: () => {} })).markup;
    expect(annotBanner).toContain("Failed to save annotation: permission denied");
    expect(annotBanner).not.toContain("Failed to render PDF page");
    dismissActionError();
  });
  test("reportRenderError classifies a spent crash budget as crash and everything else as render", () => {
    reportRenderError(Object.assign(new Error("PDF renderer crashed repeatedly"), { code: "worker-crashed" }));
    expect(readerStore.get().actionErrorKind).toBe("crash");
    reportRenderError(new Error("boom"));
    expect(readerStore.get().actionErrorKind).toBe("render");
    reportRenderError(Object.assign(new Error("other"), { code: "something-else" }));
    expect(readerStore.get().actionErrorKind).toBe("render");
    reportRenderError("plain string");
    expect(readerStore.get().actionErrorKind).toBe("render");
    expect(readerStore.get().actionError).toBe("plain string");
    dismissActionError();
    expect(readerStore.get().actionErrorKind).toBeNull();
  });

  describe("retryActiveDocument", () => {
    async function openWithRetry(retry: (() => Promise<void>) | undefined) {
      let opens = 0;
      const viewers: Array<PDFViewer & { isClosed: boolean }> = [];
      setOpenPDFForTests(async () => {
        opens += 1;
        const v = createMockViewer();
        if (retry) (v as PDFViewer).retryAfterCrash = retry;
        viewers.push(v);
        return v;
      });
      await openDocument({ paperId: "p1", attachmentId: "att-retry", title: "Retry", url: "https://mock/att-retry" });
      return { opens: () => opens, viewers };
    }

    test("recovers in place: crash budget reset, banner dismissed, no tab reload", async () => {
      let retries = 0;
      const env = await openWithRetry(async () => {
        retries += 1;
      });
      reportRenderError(Object.assign(new Error("PDF renderer crashed repeatedly"), { code: "worker-crashed" }));
      await retryActiveDocument();
      expect(retries).toBe(1);
      expect(env.opens()).toBe(1);
      expect(readerStore.get().actionError).toBeNull();
      expect(readerStore.get().actionErrorKind).toBeNull();
    });

    test("falls back to a full tab reload when the viewer cannot recover", async () => {
      const env = await openWithRetry(async () => {
        throw new Error("still broken");
      });
      reportRenderError(new Error("boom"));
      await retryActiveDocument();
      expect(env.opens()).toBe(2);
      expect(env.viewers[0]!.isClosed).toBe(true);
      expect(readerStore.get().viewer).toBe(env.viewers[1]!);
    });

    test("reloads the tab when the viewer has no retryAfterCrash", async () => {
      const env = await openWithRetry(undefined);
      reportRenderError(new Error("boom"));
      await retryActiveDocument();
      expect(env.opens()).toBe(2);
    });

    test("does nothing without an active tab", async () => {
      let opens = 0;
      setOpenPDFForTests(async () => {
        opens += 1;
        return createMockViewer();
      });
      await retryActiveDocument();
      expect(opens).toBe(0);
    });
  });

  test("ReaderViewport supports trackpad pinch-to-zoom via Ctrl+wheel and Safari/WKWebView gesture events without double-scaling", async () => {
    const renderedScales: number[] = [];
    const mockViewer = createMockViewer();
    mockViewer.renderPageInto = async (pageNum, canvas, _textLayer, scale) => {
      renderedScales.push(scale);
      canvas.width = Math.round(612 * scale);
      canvas.height = Math.round(792 * scale);
      return { page: pageNum, widthPoints: 612, heightPoints: 792, durationMs: 1 };
    };
    setOpenPDFForTests(async () => mockViewer);
    await openDocument({
      paperId: "p-pinch",
      attachmentId: "att-pinch",
      title: "Pinch Paper",
      url: "https://mock/att-pinch",
    });
    setScale(1.0, "custom");

    const localDom = installFakeDom();
    const { fakeViewport } = createNavHarness(localDom.document, []);
    Object.assign(fakeViewport, {
      clientWidth: 800,
      clientHeight: 600,
      scrollLeft: 100,
      scrollTop: 200,
      getBoundingClientRect: () => ({ left: 0, top: 0, width: 800, height: 600, right: 800, bottom: 600 }),
    });
    for (const frame of fakeViewport.querySelectorAll(".reader-page-frame[data-page]")) {
      Object.assign(frame, {
        getBoundingClientRect: () => ({ left: 100, top: 0, width: 612, height: 792, right: 712, bottom: 792 }),
      });
    }

    let refFn: ((el?: Element) => void) | null = null;
    try {
      const tpl = renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
      const flat = flattenTemplate(tpl);
      const refDir = flat.values.find(
        (v) => v && typeof v === "object" && "values" in v && typeof (v as { values: unknown[] }).values[0] === "function",
      ) as { values: Array<(el?: Element) => void> } | undefined;
      expect(refDir).toBeDefined();
      refFn = refDir!.values[0]!;

      refFn(fakeViewport as unknown as Element);
      await flushMicrotasks(4);
      const initialRenders = renderedScales.length;
      expect(initialRenders).toBeGreaterThan(0);

      // 1. Plain wheel without ctrlKey must NOT zoom or preventDefault.
      const plainWheel = Object.assign(new FakeEvent("wheel"), {
        ctrlKey: false,
        deltaY: -40,
        deltaMode: 0,
        clientX: 400,
        clientY: 300,
      });
      fakeViewport.dispatchEvent(plainWheel);
      expect(plainWheel.defaultPrevented).toBe(false);
      expect(readerStore.get().scale).toBe(1.0);

      // 2. Trackpad pinch (wheel + ctrlKey) zooms in, prevents default, anchors scroll after re-render, and defers WASM bitmap render.
      const pinchIn = Object.assign(new FakeEvent("wheel"), {
        ctrlKey: true,
        deltaY: -30,
        deltaMode: 0,
        clientX: 400,
        clientY: 300,
      });
      fakeViewport.dispatchEvent(pinchIn);
      expect(pinchIn.defaultPrevented).toBe(true);
      const zoomedInScale = readerStore.get().scale;
      expect(zoomedInScale).toBeGreaterThan(1.2);
      expect(readerStore.get().zoomPreset).toBe("custom");
      // Bitmap re-render is deferred during active pinch; lit-html re-render commits anchored scroll.
      renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
      await flushMicrotasks(4);
      expect(renderedScales.length).toBe(initialRenders);
      expect((fakeViewport as unknown as { scrollTop: number }).scrollTop).toBeGreaterThan(200);

      // After settle timeout (~110ms), high-DPI bitmap re-render flushes at the new scale.
      await new Promise((r) => setTimeout(r, 150));
      expect(renderedScales.at(-1)).toBe(zoomedInScale);

      // 3. Safari / WKWebView native gesture events scale proportionally and suppress duplicate ctrl+wheel events.
      const rendersBeforeGesture = renderedScales.length;
      const gStart = Object.assign(new FakeEvent("gesturestart"), { scale: 1, clientX: 400, clientY: 300 });
      const gChange = Object.assign(new FakeEvent("gesturechange"), { scale: 1.25, clientX: 400, clientY: 300 });
      fakeViewport.dispatchEvent(gStart);
      fakeViewport.dispatchEvent(gChange);
      expect(gStart.defaultPrevented).toBe(true);
      expect(gChange.defaultPrevented).toBe(true);
      const gestureScale = readerStore.get().scale;
      expect(gestureScale).toBeCloseTo(zoomedInScale * 1.25, 1);

      // Simultaneous ctrl+wheel while gestureActive is suppressed (still prevented, no double zoom).
      const dupWheel = Object.assign(new FakeEvent("wheel"), {
        ctrlKey: true,
        deltaY: -30,
        deltaMode: 0,
        clientX: 400,
        clientY: 300,
      });
      fakeViewport.dispatchEvent(dupWheel);
      expect(dupWheel.defaultPrevented).toBe(true);
      expect(readerStore.get().scale).toBe(gestureScale);

      // gestureend flushes bitmap render immediately without waiting for debounce timer.
      const gEnd = Object.assign(new FakeEvent("gestureend"), { scale: 1.25 });
      fakeViewport.dispatchEvent(gEnd);
      expect(gEnd.defaultPrevented).toBe(true);
      await flushMicrotasks(4);
      expect(renderedScales.length).toBeGreaterThan(rendersBeforeGesture);
      expect(renderedScales.at(-1)).toBe(gestureScale);
    } finally {
      refFn?.(undefined);
      localDom.cleanup();
    }
  });

  test("ReaderViewport prioritizes visible page over off-screen neighbors, passes fillContainer, and coalesces rapid continuous zoom", async () => {
    const renderLog: Array<{ page: number; scale: number; fillContainer?: boolean }> = [];
    let maxConcurrent = 0;
    let inFlight = 0;
    const mockViewer = Object.assign(createMockViewer(), { numPages: 5 });
    mockViewer.renderPageInto = async (pageNum, canvas, _textLayer, scale, options) => {
      inFlight += 1;
      maxConcurrent = Math.max(maxConcurrent, inFlight);
      renderLog.push({ page: pageNum, scale, fillContainer: options?.fillContainer });
      await new Promise((r) => setTimeout(r, 8));
      canvas.width = Math.round(612 * scale);
      canvas.height = Math.round(792 * scale);
      inFlight -= 1;
      return { page: pageNum, widthPoints: 612, heightPoints: 792, durationMs: 8 };
    };
    setOpenPDFForTests(async () => mockViewer);
    await openDocument({
      paperId: "p-prio",
      attachmentId: "att-prio",
      title: "Priority Test",
      url: "https://mock/att-prio",
    });
    goToPage(3, false);
    setScale(1.0, "custom");

    const localDom = installFakeDom();
    const { fakeViewport } = createNavHarness(localDom.document, [], 5);
    Object.assign(fakeViewport, {
      clientWidth: 800,
      clientHeight: 600,
      scrollLeft: 0,
      scrollTop: 0,
      getBoundingClientRect: () => ({ left: 0, top: 0, width: 800, height: 600, right: 800, bottom: 600 }),
    });
    for (const frame of fakeViewport.querySelectorAll(".reader-page-frame[data-page]")) {
      const p = Number(frame.getAttribute("data-page"));
      // Only page 3 is inside the viewport rect [0..600]; pages 2 & 4 are off-screen neighbors.
      const top = p === 3 ? 40 : p < 3 ? -2000 : 2000;
      Object.assign(frame, {
        getBoundingClientRect: () => ({ left: 100, top, width: 612, height: 792, right: 712, bottom: top + 792 }),
      });
    }

    let refFn: ((el?: Element) => void) | null = null;
    try {
      const tpl = renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
      const flat = flattenTemplate(tpl);
      const refDir = flat.values.find(
        (v) => v && typeof v === "object" && "values" in v && typeof (v as { values: unknown[] }).values[0] === "function",
      ) as { values: Array<(el?: Element) => void> } | undefined;
      expect(refDir).toBeDefined();
      refFn = refDir!.values[0]!;

      // Initial mount renders immediately with visible page 3 FIRST, before off-screen pages 2 and 4.
      refFn(fakeViewport as unknown as Element);
      await new Promise((r) => setTimeout(r, 80));
      expect(renderLog.length).toBeGreaterThanOrEqual(1);
      expect(renderLog[0]).toEqual({ page: 3, scale: 1.0, fillContainer: true });
      expect(maxConcurrent).toBe(1);

      // Continuous rapid zoom steps (e.g. clicking + repeatedly or pinching continuously)
      // must coalesce and NEVER send intermediate scales (1.3, 1.6, 1.9) to PDFium.
      renderLog.length = 0;
      for (const s of [1.3, 1.6, 1.9, 2.2]) {
        setScale(s, "custom");
        renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
        await flushMicrotasks(2);
      }
      expect(renderLog.length).toBe(0);

      // After settle (~90ms), only the final 2.2 scale renders, starting with visible page 3 FIRST.
      await new Promise((r) => setTimeout(r, 150));
      expect(renderLog.length).toBeGreaterThanOrEqual(1);
      expect(renderLog[0]).toEqual({ page: 3, scale: 2.2, fillContainer: true });
      expect(renderLog.every((entry) => entry.scale === 2.2)).toBe(true);
      expect(maxConcurrent).toBe(1);
    } finally {
      refFn?.(undefined);
      localDom.cleanup();
    }
  });

  test("stepSearchMatch scrolls the active search match rect into view", async () => {
    setOpenPDFForTests(async () => ({
      ...createMockViewer(),
      numPages: 4,
      async searchDocument() {
        return [
          { id: "m1", pageIndex: 0, excerpt: "alpha", rects: [[10, 700, 50, 712]] },
          { id: "m2", pageIndex: 2, excerpt: "alpha", rects: [[10, 100, 50, 112]] },
        ];
      },
    }));

    await openDocument({
      paperId: "p-match-scroll",
      attachmentId: "att-match-scroll",
      title: "Match Scroll",
      url: "/api/v1/attachments/att-match-scroll/pdf",
    });
    readerStore.update((s) => ({ ...s, searchOpen: true }));
    await runSearch("alpha");

    const localDom = installFakeDom();
    const { fakeViewport } = createNavHarness(localDom.document, [], 4);
    const activeMatchEl = new FakeElement("div", localDom.document);
    activeMatchEl.setAttribute("class", "reader-search-rect is-active");
    let matchScrolled: ScrollIntoViewOptions | null = null;
    Object.assign(activeMatchEl, {
      scrollIntoView: (opts?: ScrollIntoViewOptions) => {
        matchScrolled = opts ?? {};
      },
    });
    const origQS = fakeViewport.querySelector.bind(fakeViewport);
    (fakeViewport as unknown as { querySelector: (sel: string) => unknown }).querySelector = (sel: string) => {
      if (sel === ".reader-search-rect.is-active") return activeMatchEl;
      return origQS(sel);
    };

    let refFn: ((el?: Element) => void) | null = null;
    try {
      const tpl = renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
      const flat = flattenTemplate(tpl);
      const refDir = flat.values.find(
        (v) => v && typeof v === "object" && "values" in v && typeof (v as { values: unknown[] }).values[0] === "function",
      ) as { values: Array<(el?: Element) => void> } | undefined;
      refFn = refDir!.values[0]!;
      refFn(fakeViewport as unknown as Element);

      stepSearchMatch(1);
      renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} });
      await flushMicrotasks(6);
      await new Promise((r) => setTimeout(r, 30));

      expect(readerStore.get().currentPage).toBe(3);
      expect(matchScrolled).not.toBeNull();
    } finally {
      refFn?.(undefined);
      clearSearch(true);
      localDom.cleanup();
    }
  });

  test("reading positions are LRU-capped and debounced when scrolling", async () => {
    const seedPositions: Record<string, { page: number; scale: number; zoomPreset: "custom"; updatedAt: number }> = {};
    for (let i = 0; i < 210; i += 1) {
      seedPositions[`att-old-${i}`] = {
        page: 1,
        scale: 1,
        zoomPreset: "custom",
        updatedAt: 1000 + i,
      };
    }
    readerStore.update((s) => ({ ...s, positionsByAttachment: seedPositions }));

    setOpenPDFForTests(async () => ({ ...createMockViewer(), numPages: 10 }));
    await openDocument({
      paperId: "p-lru",
      attachmentId: "att-lru-new",
      title: "LRU Doc",
      url: "/api/v1/attachments/att-lru-new/pdf",
    });

    const origSetItem = localStorage.setItem.bind(localStorage);
    let setItemCalls = 0;
    localStorage.setItem = ((k: string, v: string) => {
      if (k === "armari.reader.positions.v1") setItemCalls += 1;
      origSetItem(k, v);
    }) as typeof localStorage.setItem;

    try {
      setCurrentVisiblePage(2);
      setCurrentVisiblePage(3);
      setCurrentVisiblePage(4);
      // Debounced: must not synchronously spam localStorage on every scroll page change.
      expect(setItemCalls).toBe(0);

      persistReadingPosition();
      expect(setItemCalls).toBe(1);
      const map = readerStore.get().positionsByAttachment;
      expect(Object.keys(map).length).toBeLessThanOrEqual(200);
      expect(map["att-old-0"]).toBeUndefined();
      expect(map["att-lru-new"]?.page).toBe(4);
    } finally {
      localStorage.setItem = origSetItem;
    }
  });
});

import "../../../styles/tokens.css";
import { call, isMyGo } from "mygo-runtime";
import { applyPlatformAttributes, detectPlatform } from "../../../ui/platform";
import { openPDF, type PDFViewer, type RangeChunkEvent } from "../engine/index";
import { quantile, readerPerfCounters, resetPerfCounters } from "../engine/perf";
import { resolveDevInitialURL } from "../engine/url";

interface ReaderDevReport {
  step: string;
  duration_ms: number;
  page?: number;
  num_pages?: number;
  requests?: number;
  bytes?: number;
  detail?: string;
}

const params = new URLSearchParams(window.location.search);
const autoMode = params.get("auto") || "";
const pauseMs = Math.max(0, Number(params.get("pauseMs") ?? "0") || 0);
const abortMs = Math.max(1, Number(params.get("abortMs") ?? "25") || 25);
const queryParam = params.get("q") || "";

const urlInput = document.getElementById("pdf-url") as HTMLInputElement;
const pageInput = document.getElementById("page-num") as HTMLInputElement;
const statusEl = document.getElementById("status") as HTMLElement;
const logEl = document.getElementById("log") as HTMLElement;
const viewerContainer = document.getElementById("viewer") as HTMLElement;

const btnOpen = document.getElementById("btn-open") as HTMLButtonElement;
const btnGo = document.getElementById("btn-go") as HTMLButtonElement;
const btnLast = document.getElementById("btn-last") as HTMLButtonElement;
const btnClose = document.getElementById("btn-close") as HTMLButtonElement;

let activeViewer: PDFViewer | null = null;
let activeAbort: AbortController | null = null;
let reqCount = 0;
let fetchedBytes = 0;

function appendLog(line: string): void {
  const row = document.createElement("div");
  row.textContent = line;
  logEl.appendChild(row);
  logEl.scrollTop = logEl.scrollHeight;
}

async function report(ev: ReaderDevReport): Promise<void> {
  const summary = `[reader-dev] step=${ev.step} duration=${ev.duration_ms.toFixed(1)}ms page=${ev.page ?? "-"}/${ev.num_pages ?? "-"} reqs=${ev.requests ?? reqCount} bytes=${ev.bytes ?? fetchedBytes}${ev.detail ? ` detail=${ev.detail}` : ""}`;
  console.log(summary);
  appendLog(summary);

  if (isMyGo()) {
    try {
      await call("ReaderDev.Report", ev);
    } catch (err) {
      console.warn("[reader-dev] ReaderDev.Report failed:", err);
    }
  }
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function updateStatus(text: string): void {
  statusEl.textContent = text;
}

async function openDocument(url: string, signal?: AbortSignal): Promise<PDFViewer> {
  if (activeViewer) {
    await activeViewer.close();
    activeViewer = null;
  }
  reqCount = 0;
  fetchedBytes = 0;
  updateStatus(`Opening ${url}...`);

  const started = performance.now();
  const viewer = await openPDF(viewerContainer, url, {
    signal,
    onChunk(chunk: RangeChunkEvent) {
      reqCount += 1;
      fetchedBytes += chunk.bytes;
      appendLog(
        `  range [${chunk.begin}, ${chunk.end}) ${chunk.bytes}B / ${chunk.total}B (${chunk.durationMs.toFixed(1)}ms)`,
      );
    },
    onDocumentLoaded(info) {
      void report({
        step: "doc_loaded",
        duration_ms: info.durationMs,
        num_pages: info.numPages,
        requests: reqCount,
        bytes: fetchedBytes,
        detail: `total=${info.totalBytes}`,
      });
    },
  });

  const firstPageMs = performance.now() - started;
  activeViewer = viewer;
  pageInput.value = String(viewer.currentPage);
  pageInput.max = String(viewer.numPages);
  updateStatus(
    `Page ${viewer.currentPage}/${viewer.numPages} | reqs=${viewer.rangeRequestCount} | fetched=${viewer.fetchedBytes} / ${viewer.totalBytes} bytes`,
  );
  await report({
    step: "first_page_rendered",
    duration_ms: firstPageMs,
    page: viewer.currentPage,
    num_pages: viewer.numPages,
    requests: viewer.rangeRequestCount,
    bytes: viewer.fetchedBytes,
    detail: `total=${viewer.totalBytes}`,
  });
  return viewer;
}

async function jumpToPage(page: number): Promise<void> {
  if (!activeViewer) {
    return;
  }
  const started = performance.now();
  await activeViewer.goToPage(page);
  const durationMs = performance.now() - started;
  pageInput.value = String(activeViewer.currentPage);
  updateStatus(
    `Page ${activeViewer.currentPage}/${activeViewer.numPages} | reqs=${activeViewer.rangeRequestCount} | fetched=${activeViewer.fetchedBytes} / ${activeViewer.totalBytes} bytes`,
  );
  await report({
    step: page === activeViewer.numPages ? "last_page_rendered" : "page_rendered",
    duration_ms: durationMs,
    page: activeViewer.currentPage,
    num_pages: activeViewer.numPages,
    requests: activeViewer.rangeRequestCount,
    bytes: activeViewer.fetchedBytes,
  });
}

async function closeDocument(): Promise<void> {
  if (activeAbort) {
    activeAbort.abort();
    activeAbort = null;
  }
  if (!activeViewer) {
    return;
  }
  const reqs = activeViewer.rangeRequestCount;
  const bytes = activeViewer.fetchedBytes;
  const numPages = activeViewer.numPages;
  const started = performance.now();
  await activeViewer.close();
  viewerContainer.replaceChildren();
  const durationMs = performance.now() - started;
  activeViewer = null;
  updateStatus("Closed");
  await report({
    step: "closed",
    duration_ms: durationMs,
    num_pages: numPages,
    requests: reqs,
    bytes,
  });
}

btnOpen.addEventListener("click", () => {
  const ac = new AbortController();
  activeAbort = ac;
  void openDocument(urlInput.value.trim(), ac.signal).catch((err) => {
    updateStatus(`Error: ${String(err)}`);
    void report({ step: "error", duration_ms: 0, detail: String(err) });
  });
});

btnGo.addEventListener("click", () => {
  void jumpToPage(Number(pageInput.value) || 1);
});

btnLast.addEventListener("click", () => {
  if (activeViewer) {
    void jumpToPage(activeViewer.numPages);
  }
});

btnClose.addEventListener("click", () => {
  void closeDocument();
});

async function runAutomated(): Promise<void> {
  if (autoMode === "abort") {
    const ac = new AbortController();
    activeAbort = ac;
    const started = performance.now();
    const timer = setTimeout(() => {
      ac.abort(new DOMException("V1 mid-flight abort", "AbortError"));
    }, abortMs);
    try {
      await openDocument(urlInput.value.trim(), ac.signal);
      if (activeViewer) {
        const jumpTimer = setTimeout(() => {
          void closeDocument();
        }, abortMs);
        await jumpToPage(activeViewer.numPages);
        clearTimeout(jumpTimer);
      }
      await closeDocument();
    } catch (err) {
      const elapsed = performance.now() - started;
      await report({
        step: "aborted_mid_flight",
        duration_ms: elapsed,
        requests: reqCount,
        bytes: fetchedBytes,
        detail: String(err),
      });
    } finally {
      clearTimeout(timer);
      await report({
        step: "done",
        duration_ms: performance.now() - started,
        requests: reqCount,
        bytes: fetchedBytes,
        detail: "mode=abort",
      });
    }
    return;
  }

  const totalStarted = performance.now();
  try {
    const viewer = await openDocument(urlInput.value.trim());
    if (autoMode === "open-only") {
      await report({
        step: "done",
        duration_ms: performance.now() - totalStarted,
        page: viewer.currentPage,
        num_pages: viewer.numPages,
        requests: viewer.rangeRequestCount,
        bytes: viewer.fetchedBytes,
        detail: "mode=open-only",
      });
      return;
    }
    if (pauseMs > 0) {
      await sleep(pauseMs);
    }
    await jumpToPage(viewer.numPages);
    if (pauseMs > 0) {
      await sleep(pauseMs);
    }
    await closeDocument();
    await report({
      step: "done",
      duration_ms: performance.now() - totalStarted,
      num_pages: viewer.numPages,
      requests: reqCount,
      bytes: fetchedBytes,
      detail: `mode=${autoMode}`,
    });
  } catch (err) {
    await report({
      step: "error",
      duration_ms: performance.now() - totalStarted,
      requests: reqCount,
      bytes: fetchedBytes,
      detail: String(err),
    });
  }
}

async function runPerfHarness(): Promise<void> {
  const url = urlInput.value.trim();
  const scale = 1.25;
  resetPerfCounters();

  let longTaskCount = 0;
  let longTaskMaxMs = 0;
  let longTaskTotalMs = 0;
  let ltObserver: PerformanceObserver | null = null;
  if (typeof PerformanceObserver !== "undefined") {
    try {
      const supported = PerformanceObserver.supportedEntryTypes ?? [];
      if (supported.includes("longtask")) {
        ltObserver = new PerformanceObserver((list) => {
          for (const entry of list.getEntries()) {
            longTaskCount += 1;
            longTaskTotalMs += entry.duration;
            if (entry.duration > longTaskMaxMs) longTaskMaxMs = entry.duration;
          }
        });
        ltObserver.observe({ entryTypes: ["longtask"] });
      }
    } catch {
      ltObserver = null;
    }
  }

  let docLoadMs = 0;
  const openStart = performance.now();
  const viewer = await openPDF(null, url, {
    renderMode: "managed",
    scale,
    onChunk(chunk: RangeChunkEvent) {
      reqCount += 1;
      fetchedBytes += chunk.bytes;
    },
    onDocumentLoaded(info) {
      docLoadMs = Math.round(info.durationMs * 10) / 10;
    },
  });
  activeViewer = viewer;

  const page1Dims = await viewer.getPageDimensions(1).catch(() => ({ width: 612, height: 792 }));
  const slotW = Math.round(page1Dims.width * scale);
  const slotH = Math.round(page1Dims.height * scale);

  viewerContainer.replaceChildren();
  const stack = document.createElement("div");
  stack.style.display = "flex";
  stack.style.flexDirection = "column";
  stack.style.alignItems = "center";
  stack.style.gap = "16px";
  viewerContainer.appendChild(stack);

  interface PageSlot {
    page: number;
    wrap: HTMLDivElement;
    canvas: HTMLCanvasElement;
    textEl: HTMLDivElement;
    rendered: boolean;
    renderingPromise: Promise<void> | null;
    textRendered: boolean;
    textTimer: number | undefined;
    visible: boolean;
    inRenderWindow: boolean;
  }

  const slots: PageSlot[] = [];
  for (let p = 1; p <= viewer.numPages; p += 1) {
    const wrap = document.createElement("div");
    wrap.dataset.page = String(p);
    wrap.style.position = "relative";
    wrap.style.width = `${slotW}px`;
    wrap.style.height = `${slotH}px`;
    wrap.style.background = "var(--paper-bg)";
    wrap.style.boxShadow = "var(--paper-shadow)";

    const canvas = document.createElement("canvas");
    canvas.style.display = "block";
    const textEl = document.createElement("div");
    textEl.className = "armari-pdf-text-layer";
    wrap.appendChild(canvas);
    wrap.appendChild(textEl);
    stack.appendChild(wrap);

    slots.push({
      page: p,
      wrap,
      canvas,
      textEl,
      rendered: false,
      renderingPromise: null,
      textRendered: false,
      textTimer: undefined,
      visible: false,
      inRenderWindow: false,
    });
  }

  const ensureSlotRendered = (slot: PageSlot): Promise<void> => {
    if (slot.rendered) return Promise.resolve();
    if (slot.renderingPromise) return slot.renderingPromise;
    const p = viewer
      .renderPageInto(slot.page, slot.canvas, null, scale, { skipTextLayer: true })
      .then((res) => {
        slot.wrap.style.width = `${Math.round(res.widthPoints * scale)}px`;
        slot.wrap.style.height = `${Math.round(res.heightPoints * scale)}px`;
        slot.rendered = true;
      })
      .catch(() => {})
      .finally(() => {
        slot.renderingPromise = null;
      });
    slot.renderingPromise = p;
    return p;
  };

  const releaseSlot = (slot: PageSlot): void => {
    if (slot.textTimer !== undefined) {
      window.clearTimeout(slot.textTimer);
      slot.textTimer = undefined;
    }
    viewer.cancelPageRender?.(slot.canvas, slot.textEl);
    slot.renderingPromise = null;
    slot.rendered = false;
    slot.textRendered = false;
    slot.canvas.width = 0;
    slot.canvas.height = 0;
    slot.textEl.replaceChildren();
  };

  const scheduleLazyTextLayer = (slot: PageSlot): void => {
    if (!slot.visible || slot.textRendered || !viewer.renderTextLayerInto) return;
    if (slot.textTimer !== undefined) return;
    slot.textTimer = window.setTimeout(() => {
      slot.textTimer = undefined;
      if (!slot.visible || !slot.rendered || slot.textRendered) return;
      slot.textRendered = true;
      void viewer.renderTextLayerInto?.(slot.page, slot.textEl, scale).catch(() => {
        slot.textRendered = false;
      });
    }, 80);
  };

  const renderObserver = new IntersectionObserver(
    (entries) => {
      for (const entry of entries) {
        const p = Number((entry.target as HTMLElement).dataset.page);
        const slot = slots[p - 1];
        if (!slot) continue;
        slot.inRenderWindow = entry.isIntersecting;
        if (entry.isIntersecting) {
          void ensureSlotRendered(slot);
        } else {
          releaseSlot(slot);
        }
      }
    },
    { root: viewerContainer, rootMargin: "1000px 0px" },
  );

  const visibleObserver = new IntersectionObserver(
    (entries) => {
      for (const entry of entries) {
        const p = Number((entry.target as HTMLElement).dataset.page);
        const slot = slots[p - 1];
        if (!slot) continue;
        slot.visible = entry.isIntersecting;
        if (entry.isIntersecting && slot.rendered) {
          scheduleLazyTextLayer(slot);
        } else if (!entry.isIntersecting) {
          if (slot.textTimer !== undefined) {
            window.clearTimeout(slot.textTimer);
            slot.textTimer = undefined;
          }
          slot.textRendered = false;
          slot.textEl.replaceChildren();
        }
      }
    },
    { root: viewerContainer, rootMargin: "0px" },
  );

  for (const s of slots) {
    renderObserver.observe(s.wrap);
    visibleObserver.observe(s.wrap);
  }

  await ensureSlotRendered(slots[0]!);
  const ttfpMs = Math.round((performance.now() - openStart) * 10) / 10;
  if (slots[1]) void ensureSlotRendered(slots[1]);

  await report({
    step: "first_page_rendered",
    duration_ms: ttfpMs,
    page: 1,
    num_pages: viewer.numPages,
    requests: viewer.rangeRequestCount,
    bytes: viewer.fetchedBytes,
    detail: `engine=embedpdf fontAvailable=${viewer.fontStatus.available}`,
  });

  await sleep(300);

  const nextFrame = () => new Promise<number>((r) => requestAnimationFrame(r));

  const maxPage = viewer.numPages;
  const targets = [
    2, 3, 4, 5, 6, 7, 8, 9, 10, 11,
    Math.min(maxPage, 25),
    Math.min(maxPage, 50),
    Math.min(maxPage, 75),
    Math.min(maxPage, 100),
    maxPage,
    10, 9,
    Math.min(maxPage, 50),
    Math.min(maxPage, 25),
    11,
  ];
  const turnDurations: number[] = [];
  for (const target of targets) {
    const clamped = Math.max(1, Math.min(maxPage, target));
    const slot = slots[clamped - 1]!;
    const t0 = performance.now();
    viewerContainer.scrollTop = Math.max(0, slot.wrap.offsetTop - 16);
    await ensureSlotRendered(slot);
    if (slots[clamped - 2]) void ensureSlotRendered(slots[clamped - 2]!);
    if (slots[clamped]) void ensureSlotRendered(slots[clamped]!);
    await nextFrame();
    turnDurations.push(Math.round((performance.now() - t0) * 10) / 10);
  }

  viewerContainer.scrollTop = 0;
  await ensureSlotRendered(slots[0]!);
  await sleep(150);

  const ltBeforeCount = longTaskCount;
  const ltBeforeTotal = longTaskTotalMs;
  const maxScroll = Math.max(0, viewerContainer.scrollHeight - viewerContainer.clientHeight);
  const totalFrames = 140;
  const stepPx = Math.max(120, Math.min(420, Math.floor(maxScroll / (totalFrames * 1.4))));
  const deltas: number[] = [];
  const scrollStart = performance.now();
  let prevTs = await nextFrame();
  for (let f = 0; f < totalFrames; f += 1) {
    viewerContainer.scrollTop = Math.min(maxScroll, viewerContainer.scrollTop + stepPx);
    const ts = await nextFrame();
    deltas.push(ts - prevTs);
    prevTs = ts;
  }
  const scrollDurationMs = Math.round((performance.now() - scrollStart) * 10) / 10;

  renderObserver.disconnect();
  visibleObserver.disconnect();
  ltObserver?.disconnect();

  const sortedTurns = [...turnDurations].sort((a, b) => a - b);
  const coldTurns = [...turnDurations.slice(0, 15)].sort((a, b) => a - b);
  const warmTurns = [...turnDurations.slice(15)].sort((a, b) => a - b);
  const sortedFrames = [...deltas].sort((a, b) => a - b);

  const summary = {
    numPages: viewer.numPages,
    totalBytes: viewer.totalBytes,
    docLoadMs,
    ttfpMs,
    pageTurnCount: turnDurations.length,
    pageTurnP50Ms: quantile(sortedTurns, 0.5),
    pageTurnP95Ms: quantile(sortedTurns, 0.95),
    pageTurnMaxMs: sortedTurns[sortedTurns.length - 1] ?? null,
    coldTurnP50Ms: quantile(coldTurns, 0.5),
    coldTurnP95Ms: quantile(coldTurns, 0.95),
    warmTurnP50Ms: quantile(warmTurns, 0.5),
    warmTurnP95Ms: quantile(warmTurns, 0.95),
    scrollBenchmark: {
      frames: deltas.length,
      durationMs: scrollDurationMs,
      frameP50Ms: quantile(sortedFrames, 0.5),
      frameP95Ms: quantile(sortedFrames, 0.95),
      frameMaxMs: Math.round((sortedFrames[sortedFrames.length - 1] ?? 0) * 10) / 10,
      framesOver16ms: deltas.filter((d) => d > 16.7).length,
      framesOver50ms: deltas.filter((d) => d > 50).length,
      longTaskCount: longTaskCount - ltBeforeCount,
      longTaskMaxMs: Math.round(longTaskMaxMs * 10) / 10,
      longTaskTotalMs: Math.round((longTaskTotalMs - ltBeforeTotal) * 10) / 10,
      pagesScrolled: Math.max(1, Math.round(viewerContainer.scrollTop / Math.max(1, slotH + 16))),
    },
    rangeRequests: viewer.rangeRequestCount,
    fetchedBytes: viewer.fetchedBytes,
    cacheHits: readerPerfCounters.cacheHits,
    cacheMisses: readerPerfCounters.cacheMisses,
    cancelledRenders: readerPerfCounters.cancelledRenders,
  };

  const json = JSON.stringify(summary);
  updateStatus(`PERF_DONE:${json}`);
  await report({
    step: "perf_done",
    duration_ms: ttfpMs,
    num_pages: viewer.numPages,
    requests: viewer.rangeRequestCount,
    bytes: viewer.fetchedBytes,
    detail: json,
  });

  if (pauseMs > 0) {
    await sleep(pauseMs);
    await closeDocument();
    await report({
      step: "closed_after_perf",
      duration_ms: 0,
      num_pages: viewer.numPages,
      requests: reqCount,
      bytes: fetchedBytes,
    });
  }
}

async function runTrickyRender(): Promise<void> {
  const url = urlInput.value.trim();
  const viewer = await openPDF(null, url, {
    renderMode: "managed",
    scale: 1.0,
  });
  activeViewer = viewer;
  viewerContainer.replaceChildren();
  const stack = document.createElement("div");
  stack.style.display = "flex";
  stack.style.flexDirection = "column";
  stack.style.alignItems = "center";
  stack.style.gap = "12px";
  viewerContainer.appendChild(stack);

  const count = Math.min(2, viewer.numPages);
  for (let p = 1; p <= count; p += 1) {
    const c = document.createElement("canvas");
    c.style.display = "block";
    c.style.background = "var(--paper-bg)";
    stack.appendChild(c);
    await viewer.renderPageInto(p, c, null, 1.0, { skipTextLayer: true });
  }
  updateStatus(`TRICKY_DONE:embedpdf:pages=${count}`);
  await report({
    step: "tricky_done",
    duration_ms: 0,
    num_pages: viewer.numPages,
    detail: "tricky=done",
  });
}

async function runCjkVerify(): Promise<void> {
  const url = urlInput.value.trim();
  const viewer = await openPDF(null, url, {
    renderMode: "managed",
    scale: 1.5,
  });
  activeViewer = viewer;
  viewerContainer.replaceChildren();
  const wrap = document.createElement("div");
  wrap.style.position = "relative";
  wrap.style.margin = "0 auto";
  wrap.style.background = "var(--paper-bg)";
  const c = document.createElement("canvas");
  c.style.display = "block";
  const textEl = document.createElement("div");
  textEl.className = "armari-pdf-text-layer";
  wrap.appendChild(c);
  wrap.appendChild(textEl);
  viewerContainer.appendChild(wrap);

  await viewer.renderPageInto(1, c, textEl, 1.5);
  const ctx = c.getContext("2d");
  let nonWhite = 0;
  if (ctx && c.width > 0 && c.height > 0) {
    const img = ctx.getImageData(0, 0, c.width, c.height).data;
    for (let i = 0; i < img.length; i += 4) {
      if ((img[i] ?? 255) < 250 || (img[i + 1] ?? 255) < 250 || (img[i + 2] ?? 255) < 250) {
        nonWhite += 1;
      }
    }
  }
  const textData = await viewer.getPageTextData(0);
  const outline = await viewer.getOutline();
  const matches = queryParam ? await viewer.searchDocument(queryParam) : [];

  const summary = {
    nonWhitePixels: nonWhite,
    textLength: textData.fullText.length,
    textSample: textData.fullText.slice(0, 80),
    outlineCount: outline.length,
    searchMatches: matches.length,
    fontStatus: viewer.fontStatus,
  };
  const json = JSON.stringify(summary);
  updateStatus(`CJK_DONE:${json}`);
  await report({
    step: "cjk_done",
    duration_ms: 0,
    num_pages: viewer.numPages,
    requests: viewer.rangeRequestCount,
    bytes: viewer.fetchedBytes,
    detail: json,
  });
}

async function initDevPage(): Promise<void> {
  const { platform, inMyGo } = await detectPlatform();
  applyPlatformAttributes(platform, inMyGo);
  urlInput.value = resolveDevInitialURL(window.location.search, platform);
  if (autoMode === "perf") {
    await runPerfHarness();
    return;
  }
  if (autoMode === "tricky") {
    await runTrickyRender();
    return;
  }
  if (autoMode === "cjk") {
    await runCjkVerify();
    return;
  }
  if (autoMode === "1" || autoMode === "full" || autoMode === "abort" || autoMode === "open-only") {
    await runAutomated();
  }
}

void initDevPage();

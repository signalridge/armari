import type { UIPlatform } from "../../../ui/platform";
import {
  MAX_CONSECUTIVE_WORKER_CRASHES,
  recoveryBackoffMs,
  WorkerCrashedError,
} from "./embedpdf-recovery";
import { recordCacheEvent, recordCancelledRender } from "./perf";
import {
  DEFAULT_RANGE_CHUNK_SIZE,
  openRangeTransport,
  READER_RANGE_CHUNK_SIZE,
  type ArmariRangeTransport,
  type RangeChunkEvent,
} from "./transport";
import type {
  FontManifest,
  FontStatus,
  OutlineNode,
  PageLink,
  PageTextContentData,
  SearchMatch,
} from "./types";
import { resolveRuntimeFontManifestURL } from "./url";
import { createEmbedPDFWorker, getEmbedPDFWasmUrl } from "./worker";

export const MAX_PAGE_CANVAS_PIXELS = 16_000_000;
export const MAX_RASTER_DPR = 2;
const MAX_RENDERED_CANVAS_PAGES = 18;
const MAX_RENDERED_CANVAS_PIXELS = 56_000_000;
const MAX_CACHED_TEXT_PAGES = 24;

/**
 * Computes an effective raster DPR clamped so `width * height * dpr^2` stays
 * within `maxPixels` while preserving the caller's CSS display dimensions.
 */
export function computeBoundedRasterDpr(
  viewportWidth: number,
  viewportHeight: number,
  deviceDpr: number,
  maxPixels = MAX_PAGE_CANVAS_PIXELS,
): number {
  const w = Math.max(1, Number.isFinite(viewportWidth) ? viewportWidth : 1);
  const h = Math.max(1, Number.isFinite(viewportHeight) ? viewportHeight : 1);
  const baseDpr = Math.max(1, Number.isFinite(deviceDpr) ? deviceDpr : 1);
  const budget = Math.max(1, Math.floor(maxPixels));
  let dpr = baseDpr;
  if (w * h * dpr * dpr > budget) {
    dpr = Math.sqrt(budget / (w * h));
  }
  let pxW = Math.max(1, Math.floor(w * dpr));
  let pxH = Math.max(1, Math.floor(h * dpr));
  while (pxW * pxH > budget && dpr > 1e-6) {
    if (pxW === 1) {
      dpr = Math.min(dpr * 0.99, budget / h);
    } else if (pxH === 1) {
      dpr = Math.min(dpr * 0.99, budget / w);
    } else {
      dpr *= Math.sqrt(budget / (pxW * pxH)) * 0.999999;
    }
    pxW = Math.max(1, Math.floor(w * dpr));
    pxH = Math.max(1, Math.floor(h * dpr));
  }
  return dpr;
}

export interface OpenPDFOptions {
  /** Initial 1-based page number to render (defaults to 1). */
  initialPage?: number;
  /** Initial zoom scale factor (defaults to 1.25). */
  scale?: number;
  /** Render mode (`"single"` for reader-dev, `"managed"` for virtualized viewport). */
  renderMode?: "single" | "managed";
  /** Range request chunk size in bytes. */
  rangeChunkSize?: number;
  /** Additional HTTP headers (e.g. Authorization Bearer) for PDF & font fetches. */
  headers?: Record<string, string>;
  /** Override platform detection (`mac` | `win` | `linux`). */
  platform?: UIPlatform;
  /** Override font manifest URL (primarily for tests). */
  fontManifestUrl?: string;
  /** Abort signal cancelling the open operation mid-flight. */
  signal?: AbortSignal;
  /** Invoked once document metadata is ready. */
  onDocumentLoaded?: (info: { numPages: number; totalBytes: number; durationMs: number }) => void;
  /** Invoked when a single page finishes rendering. */
  onPageRendered?: (info: { page: number; numPages: number; durationMs: number }) => void;
  /** Invoked for every fetched byte chunk. */
  onChunk?: (event: RangeChunkEvent) => void;
  /** Invoked when system CJK fallback font status is updated. */
  onFontStatus?: (status: FontStatus) => void;
}

export interface PageRenderOptions {
  skipTextLayer?: boolean;
  /** Bypass the page bitmap LRU cache (used for 150px thumbnails so page caches stay warm). */
  bypassBitmapCache?: boolean;
  /** Let CSS `width: 100%; height: 100%` size the canvas to its frame instead of stamping fixed inline pixel dimensions. */
  fillContainer?: boolean;
}

export interface PageRenderResult {
  page: number;
  widthPoints: number;
  heightPoints: number;
  durationMs: number;
}

export interface SearchDocumentOptions {
  signal?: AbortSignal;
  onProgress?: (matchesSoFar: SearchMatch[], scannedPages: number, totalPages: number) => void;
}

export interface PDFViewer {
  readonly numPages: number;
  readonly currentPage: number;
  readonly scale: number;
  readonly totalBytes: number;
  readonly fetchedBytes: number;
  readonly rangeRequestCount: number;
  readonly fontStatus: FontStatus;
  goToPage(page: number): Promise<void>;
  setScale(scale: number): Promise<void>;
  getPageDimensions(page: number): Promise<{ width: number; height: number }>;
  renderPageInto(
    page: number,
    canvas: HTMLCanvasElement,
    textLayerContainer: HTMLElement | null,
    scale: number,
    options?: PageRenderOptions,
  ): Promise<PageRenderResult>;
  renderTextLayerInto?(page: number, textLayerContainer: HTMLElement, scale: number): Promise<void>;
  cancelPageRender?(canvas: HTMLCanvasElement, textLayerContainer?: HTMLElement | null): void;
  renderThumbnail(page: number, canvas: HTMLCanvasElement, targetWidth: number): Promise<void>;
  getOutline(): Promise<OutlineNode[]>;
  getPageLabels(): Promise<(string | null)[]>;
  getPageTextData(pageIndex: number): Promise<PageTextContentData>;
  getPageLinks?(pageIndex: number): Promise<PageLink[]>;
  searchDocument(
    query: string,
    caseSensitive?: boolean,
    options?: SearchDocumentOptions,
  ): Promise<SearchMatch[]>;
  close(): Promise<void>;
  /**
   * Resets the worker-crash budget and, when the live worker no longer holds this document
   * (it crashed and was respawned), re-opens the document there. No-op re-open otherwise.
   */
  retryAfterCrash?(): Promise<void>;
}

interface WorkerPending {
  resolve: (data: Record<string, unknown>) => void;
  reject: (err: Error) => void;
}

let sharedWorker: Worker | null = null;
let cachedWasmModulePromise: Promise<WebAssembly.Module> | null = null;
let cachedWasmModuleUrl = "";
let nextRequestId = 1;
let nextDocId = 1;
const pendingRequests = new Map<number, WorkerPending>();
const activeTransports = new Map<number, ArmariRangeTransport>();
const activeDocIds = new Set<number>();

/** Everything needed to re-open a document in a freshly spawned worker after a crash. */
interface DocOpenParams {
  wasmUrl: string;
  wasmModule?: WebAssembly.Module;
  totalBytes: number;
  chunkSize: number;
  headers?: Record<string, string>;
  manifest: FontManifest | null;
  fontBaseUrl: string;
}
const docOpenParams = new Map<number, DocOpenParams>();
/** Incremented every time the shared worker is torn down after a trap or crash. */
let workerEpoch = 0;

let cachedFontManifestPromise: Promise<FontManifest | null> | null = null;
let cachedFontBaseUrl = "";

async function getCompiledWasmModule(wasmUrl: string): Promise<WebAssembly.Module | undefined> {
  if (typeof WebAssembly === "undefined" || typeof WebAssembly.compile !== "function") {
    return undefined;
  }
  if (!cachedWasmModulePromise || cachedWasmModuleUrl !== wasmUrl) {
    cachedWasmModuleUrl = wasmUrl;
    cachedWasmModulePromise = (async () => {
      const res = await fetch(wasmUrl);
      if (!res.ok) {
        throw new Error(`failed to fetch pdfium.wasm from ${wasmUrl}: HTTP ${res.status}`);
      }
      return WebAssembly.compile(await res.arrayBuffer());
    })().catch((err) => {
      cachedWasmModulePromise = null;
      throw err;
    });
  }
  return cachedWasmModulePromise;
}

async function loadFontManifest(
  explicitUrl?: string,
  headers?: Record<string, string>,
): Promise<{ manifest: FontManifest | null; baseUrl: string }> {
  const manifestUrl = explicitUrl || (await resolveRuntimeFontManifestURL());
  const baseUrl = manifestUrl.replace(/\/manifest(?:\.json)?(?:\?.*)?$/, "");
  if (explicitUrl) {
    try {
      const res = await fetch(manifestUrl, { headers });
      if (!res.ok) return { manifest: null, baseUrl };
      return { manifest: (await res.json()) as FontManifest, baseUrl };
    } catch {
      return { manifest: null, baseUrl };
    }
  }

  if (!cachedFontManifestPromise || cachedFontBaseUrl !== baseUrl) {
    cachedFontBaseUrl = baseUrl;
    cachedFontManifestPromise = (async () => {
      try {
        const res = await fetch(manifestUrl, { headers });
        if (!res.ok) return null;
        return (await res.json()) as FontManifest;
      } catch {
        return null;
      }
    })();
  }
  return { manifest: await cachedFontManifestPromise, baseUrl };
}

function getWorker(): Worker {
  if (!sharedWorker) {
    const worker = createEmbedPDFWorker();
    sharedWorker = worker;
    worker.onmessage = (ev: MessageEvent<Record<string, unknown>>) => {
      if (sharedWorker !== worker) return;
      const data = ev.data;
      if (data.type === "needRange") {
        const docId = Number(data.docId);
        const rangeReqId = Number(data.rangeReqId);
        const begin = Number(data.begin);
        const end = Number(data.end);
        const transport = activeTransports.get(docId);
        // Reply only to the worker that asked: each worker numbers range requests from 1, so a
        // slow reply from a terminated worker must never reach its replacement.
        const reply = (msg: Record<string, unknown>, transfer?: Transferable[]) => {
          if (sharedWorker !== worker) return;
          if (transfer) worker.postMessage(msg, transfer);
          else worker.postMessage(msg);
        };
        if (!transport) {
          reply({ type: "rangeResponse", rangeReqId, ok: false, error: "document transport is closed" });
          return;
        }
        void transport
          .fetchRange(begin, end)
          .then((buf) => {
            const copy = buf.slice();
            reply({ type: "rangeResponse", rangeReqId, ok: true, buffer: copy.buffer }, [copy.buffer]);
          })
          .catch((err) => {
            reply({
              type: "rangeResponse",
              rangeReqId,
              ok: false,
              error: err instanceof Error ? err.message : String(err),
            });
          });
        return;
      }

      if (data.fatal === true) {
        // WebAssembly trap: the worker's memory is poisoned; replace it wholesale.
        crashSharedWorker(new WorkerCrashedError());
        return;
      }
      const id = Number(data.id);
      const pending = pendingRequests.get(id);
      if (!pending) return;
      pendingRequests.delete(id);
      if (data.ok) {
        pending.resolve(data);
      } else {
        pending.reject(new Error(String(data.error ?? "EmbedPDF worker error")));
      }
    };
    worker.onerror = (ev) => {
      if (sharedWorker !== worker) return;
      crashSharedWorker(new WorkerCrashedError(ev.message || undefined));
    };
  }
  return sharedWorker;
}

/**
 * Terminates the shared worker after a trap or crash and rejects every in-flight request
 * with `err`. Viewers re-open their documents lazily in the next worker (see
 * `EmbedPDFViewer.callDoc`); late messages from the old worker are dropped because its
 * handlers are detached here.
 */
function crashSharedWorker(err: WorkerCrashedError): void {
  const worker = sharedWorker;
  if (!worker) return;
  sharedWorker = null;
  workerEpoch += 1;
  worker.onmessage = null;
  worker.onerror = null;
  worker.terminate();
  const rejected = Array.from(pendingRequests.values());
  pendingRequests.clear();
  for (const pending of rejected) {
    pending.reject(err);
  }
}

function terminateWorkerIfIdle(): void {
  if (activeDocIds.size > 0 || !sharedWorker) {
    return;
  }
  const worker = sharedWorker;
  sharedWorker = null;
  worker.onmessage = null;
  worker.onerror = null;
  for (const pending of pendingRequests.values()) {
    pending.reject(new Error("EmbedPDF worker terminated"));
  }
  pendingRequests.clear();
  worker.terminate();
}

function callWorker(
  payload: Record<string, unknown>,
  transfer?: Transferable[],
): Promise<Record<string, unknown>> {
  const id = nextRequestId++;
  const worker = getWorker();
  return new Promise((resolve, reject) => {
    pendingRequests.set(id, { resolve, reject });
    if (transfer && transfer.length > 0) {
      worker.postMessage({ ...payload, id }, transfer);
    } else {
      worker.postMessage({ ...payload, id });
    }
  });
}

interface CachedBitmap {
  canvas: HTMLCanvasElement;
  widthPoints: number;
  heightPoints: number;
  cssWidth: number;
  cssHeight: number;
  pixels: number;
}

let measureCtx: CanvasRenderingContext2D | null = null;
function measureTextWidth(text: string, fontSizePx: number): number {
  if (typeof document === "undefined") return text.length * fontSizePx * 0.55;
  if (!measureCtx) {
    const c = document.createElement("canvas");
    measureCtx = typeof c.getContext === "function" ? c.getContext("2d") : null;
  }
  if (!measureCtx) return text.length * fontSizePx * 0.55;
  measureCtx.font = `${fontSizePx}px sans-serif`;
  return measureCtx.measureText(text).width;
}

/**
 * Opens a PDF via `ArmariRangeTransport` and `@embedpdf/pdfium` in a single-threaded
 * module Web Worker using explicit own-origin `wasmUrl`/worker paths, `FPDFAvail_*`
 * incremental range loading, Go-served system `fallbackFonts`, and full worker
 * termination when the last document closes.
 */
export async function openEmbedPDF(
  container: HTMLElement | null,
  url: string,
  options?: OpenPDFOptions,
): Promise<PDFViewer> {
  const openStarted = performance.now();
  const renderMode = options?.renderMode ?? "single";
  const rangeChunkSize =
    options?.rangeChunkSize ??
    (renderMode === "managed" ? READER_RANGE_CHUNK_SIZE : DEFAULT_RANGE_CHUNK_SIZE);

  if (options?.signal?.aborted) {
    throw options.signal.reason instanceof Error
      ? options.signal.reason
      : new DOMException("Aborted", "AbortError");
  }

  let closed = false;
  let transport: ArmariRangeTransport | null = null;
  const docId = nextDocId++;

  const onParentAbort = () => {
    closed = true;
    transport?.abort();
    activeTransports.delete(docId);
    activeDocIds.delete(docId);
    docOpenParams.delete(docId);
    terminateWorkerIfIdle();
  };
  options?.signal?.addEventListener("abort", onParentAbort, { once: true });

  try {
    const wasmUrl = getEmbedPDFWasmUrl();
    const [loadedTransport, fontMeta, wasmModule] = await Promise.all([
      openRangeTransport(url, {
        rangeChunkSize,
        headers: options?.headers,
        platform: options?.platform,
        signal: options?.signal,
        onChunk: options?.onChunk,
      }),
      loadFontManifest(options?.fontManifestUrl, options?.headers),
      getCompiledWasmModule(wasmUrl),
    ]);
    transport = loadedTransport;

    if (closed || options?.signal?.aborted) {
      transport.abort();
      throw new DOMException("Aborted", "AbortError");
    }

    const initialCopy = transport.takeInitialChunk().slice().buffer;
    activeTransports.set(docId, transport);
    activeDocIds.add(docId);

    const openParams: DocOpenParams = {
      wasmUrl,
      wasmModule,
      totalBytes: transport.length,
      chunkSize: rangeChunkSize,
      headers: options?.headers,
      manifest: fontMeta.manifest,
      fontBaseUrl: fontMeta.baseUrl,
    };
    docOpenParams.set(docId, openParams);
    const openEpoch = workerEpoch;
    const openRes = await callWorker({ type: "open", docId, ...openParams, initialChunk: initialCopy }, [
      initialCopy,
    ]);

    if (closed || options?.signal?.aborted) {
      activeTransports.delete(docId);
      activeDocIds.delete(docId);
      docOpenParams.delete(docId);
      transport.abort();
      await callWorker({ type: "closeDoc", docId }).catch(() => {});
      terminateWorkerIfIdle();
      throw new DOMException("Aborted", "AbortError");
    }

    const numPages = Number(openRes.numPages ?? 0);
    const initialFontStatus: FontStatus = (openRes.fontStatus as FontStatus | undefined) ?? {
      available: true,
      missingCharsets: [],
      loadedFamilies: [],
    };
    options?.onFontStatus?.(initialFontStatus);

    options?.onDocumentLoaded?.({
      numPages,
      totalBytes: transport.length,
      durationMs: performance.now() - openStarted,
    });

    const viewer = new EmbedPDFViewer(
      container,
      docId,
      numPages,
      transport,
      initialFontStatus,
      options,
      openEpoch,
    );

    const startPage = Math.max(1, Math.min(numPages || 1, Math.trunc(options?.initialPage ?? 1)));
    if (renderMode === "managed") {
      viewer.setInitialPageState(startPage);
    } else {
      await viewer.goToPage(startPage);
    }
    return viewer;
  } catch (err) {
    transport?.abort();
    activeTransports.delete(docId);
    activeDocIds.delete(docId);
    docOpenParams.delete(docId);
    terminateWorkerIfIdle();
    throw err;
  } finally {
    options?.signal?.removeEventListener("abort", onParentAbort);
  }
}

class EmbedPDFViewer implements PDFViewer {
  private readonly container: HTMLElement | null;
  private readonly canvas: HTMLCanvasElement | null;
  private readonly docId: number;
  private readonly _numPages: number;
  private readonly transport: ArmariRangeTransport;
  private readonly onPageRendered?: (info: { page: number; numPages: number; durationMs: number }) => void;
  private readonly onFontStatus?: (status: FontStatus) => void;
  private readonly renderMode: "single" | "managed";

  private readonly dimCache = new Map<number, { width: number; height: number }>();
  private readonly textCache = new Map<number, PageTextContentData>();
  private readonly pageLinksCache = new Map<number, PageLink[]>();
  private readonly pageLinksInFlight = new Map<number, Promise<PageLink[]>>();
  private readonly renderedCanvasCache = new Map<string, CachedBitmap>();
  private readonly canvasSeq = new WeakMap<HTMLCanvasElement, number>();
  private readonly textLayerSeq = new WeakMap<HTMLElement, number>();
  private _fontStatus: FontStatus;
  private cachedCanvasPixels = 0;
  private _currentPage = 1;
  private _scale: number;
  private renderSeq = 0;
  private closed = false;
  /** Worker epoch in which this document is currently open. */
  private docEpoch: number;
  private crashCount = 0;
  private recovery: Promise<void> | null = null;

  constructor(
    container: HTMLElement | null,
    docId: number,
    numPages: number,
    transport: ArmariRangeTransport,
    fontStatus: FontStatus,
    options: OpenPDFOptions | undefined,
    docEpoch: number,
  ) {
    this.docEpoch = docEpoch;
    this.container = container;
    this.docId = docId;
    this._numPages = numPages;
    this.transport = transport;
    this._fontStatus = fontStatus;
    this._scale = options?.scale ?? 1.25;
    this.onPageRendered = options?.onPageRendered;
    this.onFontStatus = options?.onFontStatus;
    this.renderMode = options?.renderMode ?? "single";

    if (this.renderMode === "single" && this.container) {
      this.container.replaceChildren();
      this.canvas = document.createElement("canvas");
      this.canvas.style.display = "block";
      this.canvas.style.margin = "0 auto";
      this.canvas.style.background = "var(--paper-bg)";
      this.container.appendChild(this.canvas);
    } else {
      this.canvas = null;
    }
  }

  get numPages(): number {
    return this._numPages;
  }

  get currentPage(): number {
    return this._currentPage;
  }

  get scale(): number {
    return this._scale;
  }

  get totalBytes(): number {
    return this.transport.length;
  }

  get fetchedBytes(): number {
    return this.transport.fetchedBytes;
  }

  get rangeRequestCount(): number {
    return this.transport.requestCount;
  }

  get fontStatus(): FontStatus {
    return this._fontStatus;
  }

  setInitialPageState(page: number): void {
    this._currentPage = Math.max(1, Math.min(this._numPages || 1, Math.trunc(page) || 1));
  }

  private clearCache(): void {
    for (const entry of this.renderedCanvasCache.values()) {
      entry.canvas.width = 0;
      entry.canvas.height = 0;
    }
    this.renderedCanvasCache.clear();
    this.cachedCanvasPixels = 0;
  }

  private putCachedBitmap(
    key: string,
    sourceCanvas: HTMLCanvasElement,
    widthPoints: number,
    heightPoints: number,
    cssWidth: number,
    cssHeight: number,
  ): void {
    if (typeof document === "undefined" || sourceCanvas.width <= 0 || sourceCanvas.height <= 0) {
      return;
    }
    const pixels = sourceCanvas.width * sourceCanvas.height;
    if (pixels > MAX_RENDERED_CANVAS_PIXELS) return;
    const offCanvas = document.createElement("canvas");
    const offCtx = typeof offCanvas.getContext === "function" ? offCanvas.getContext("2d") : null;
    if (!offCtx) return;

    while (
      (this.renderedCanvasCache.size >= MAX_RENDERED_CANVAS_PAGES ||
        this.cachedCanvasPixels + pixels > MAX_RENDERED_CANVAS_PIXELS) &&
      this.renderedCanvasCache.size > 0
    ) {
      const oldestKey = this.renderedCanvasCache.keys().next().value;
      if (oldestKey === undefined) break;
      const evicted = this.renderedCanvasCache.get(oldestKey);
      this.renderedCanvasCache.delete(oldestKey);
      if (evicted) {
        this.cachedCanvasPixels -= evicted.pixels;
        evicted.canvas.width = 0;
        evicted.canvas.height = 0;
      }
    }

    offCanvas.width = sourceCanvas.width;
    offCanvas.height = sourceCanvas.height;
    offCtx.drawImage(sourceCanvas, 0, 0);
    this.renderedCanvasCache.set(key, {
      canvas: offCanvas,
      widthPoints,
      heightPoints,
      cssWidth,
      cssHeight,
      pixels,
    });
    this.cachedCanvasPixels += pixels;
  }

  /**
   * Calls the worker for this document. If the worker trapped or crashed, re-opens the
   * document in a fresh worker (bounded by `MAX_CONSECUTIVE_WORKER_CRASHES`, with
   * exponential backoff) and retries; once the budget is spent the classified
   * `WorkerCrashedError` propagates so the reader can show a Retry action.
   */
  private async callDoc(payload: Record<string, unknown>): Promise<Record<string, unknown>> {
    for (;;) {
      if (this.closed) throw new Error("PDF viewer is closed");
      await this.ensureDocOpen();
      try {
        const res = await callWorker({ ...payload, docId: this.docId });
        // The crash budget is restored only by a successful render on this document, so an
        // unrelated cheap call cannot mask a page that keeps trapping the worker.
        if (payload.type === "renderPage") this.crashCount = 0;
        return res;
      } catch (err) {
        if (!(err instanceof WorkerCrashedError)) throw err;
      }
    }
  }

  /**
   * Restores the crash budget (Retry action). The document is re-opened only when the live
   * worker does not already hold it; if it is open there, nothing is re-sent.
   */
  async retryAfterCrash(): Promise<void> {
    if (this.closed) throw new Error("PDF viewer is closed");
    this.crashCount = 0;
    if (this.docEpoch === workerEpoch) return;
    await this.ensureDocOpen();
  }

  private ensureDocOpen(): Promise<void> {
    if (this.docEpoch === workerEpoch) return Promise.resolve();
    this.recovery ??= this.reopenAfterCrash().finally(() => {
      this.recovery = null;
    });
    return this.recovery;
  }

  private async reopenAfterCrash(): Promise<void> {
    while (this.docEpoch !== workerEpoch) {
      if (this.closed) throw new Error("PDF viewer is closed");
      this.crashCount += 1;
      if (this.crashCount > MAX_CONSECUTIVE_WORKER_CRASHES) {
        throw new WorkerCrashedError("PDF renderer crashed repeatedly");
      }
      await new Promise<void>((resolve) => setTimeout(resolve, recoveryBackoffMs(this.crashCount)));
      const params = docOpenParams.get(this.docId);
      if (!params || this.closed) throw new Error("PDF viewer is closed");
      const epoch = workerEpoch;
      try {
        const initial = (await this.transport.fetchRange(0, params.chunkSize)).slice();
        await callWorker({ type: "open", docId: this.docId, ...params, initialChunk: initial.buffer }, [
          initial.buffer,
        ]);
        this.docEpoch = epoch;
      } catch (err) {
        if (!(err instanceof WorkerCrashedError)) throw err;
      }
    }
  }

  async getPageDimensions(page: number): Promise<{ width: number; height: number }> {
    if (this.closed) throw new Error("PDF viewer is closed");
    const clamped = Math.max(1, Math.min(this._numPages, Math.trunc(page) || 1));
    const existing = this.dimCache.get(clamped);
    if (existing) return existing;
    const res = await this.callDoc({ type: "getPageDimensions", pageIndex: clamped - 1 });
    const dims = { width: Number(res.width), height: Number(res.height) };
    this.dimCache.set(clamped, dims);
    return dims;
  }

  async goToPage(page: number): Promise<void> {
    if (this.closed) throw new Error("PDF viewer is closed");
    const target = Math.max(1, Math.min(this._numPages, Math.trunc(page) || 1));
    if (this.renderMode === "managed" || !this.canvas) {
      this._currentPage = target;
      return;
    }
    const seq = ++this.renderSeq;
    const res = await this.renderPageInto(target, this.canvas, null, this._scale);
    if (this.closed || seq !== this.renderSeq) return;
    this._currentPage = target;
    this.onPageRendered?.({
      page: target,
      numPages: this._numPages,
      durationMs: res.durationMs,
    });
  }

  async setScale(scale: number): Promise<void> {
    if (scale <= 0 || !Number.isFinite(scale)) {
      throw new Error(`invalid scale: ${scale}`);
    }
    this._scale = scale;
    if (this.renderMode === "single") {
      await this.goToPage(this._currentPage);
    }
  }

  cancelPageRender(canvas: HTMLCanvasElement, textLayerContainer?: HTMLElement | null): void {
    this.canvasSeq.set(canvas, (this.canvasSeq.get(canvas) ?? 0) + 1);
    if (textLayerContainer) {
      this.textLayerSeq.set(textLayerContainer, (this.textLayerSeq.get(textLayerContainer) ?? 0) + 1);
    }
    recordCancelledRender();
  }

  async renderPageInto(
    page: number,
    canvas: HTMLCanvasElement,
    textLayerContainer: HTMLElement | null,
    scale: number,
    options?: PageRenderOptions,
  ): Promise<PageRenderResult> {
    if (this.closed) throw new Error("PDF viewer is closed");
    const target = Math.max(1, Math.min(this._numPages, Math.trunc(page) || 1));
    const seq = (this.canvasSeq.get(canvas) ?? 0) + 1;
    this.canvasSeq.set(canvas, seq);

    const started = performance.now();
    const dprSource = typeof window !== "undefined" ? window.devicePixelRatio : 1;
    const rawDpr = Math.min(MAX_RASTER_DPR, Math.max(1, dprSource || 1));
    const cacheKey = `${target}@${scale.toFixed(4)}@${rawDpr.toFixed(3)}`;
    if (!options?.bypassBitmapCache) {
      const cached = this.renderedCanvasCache.get(cacheKey);
      if (cached) {
        this.renderedCanvasCache.delete(cacheKey);
        this.renderedCanvasCache.set(cacheKey, cached);
        const ctx = canvas.getContext("2d");
        if (ctx) {
          canvas.width = cached.canvas.width;
          canvas.height = cached.canvas.height;
          if (options?.fillContainer) {
            if (canvas.style) {
              canvas.style.width = "";
              canvas.style.height = "";
            }
          } else if (canvas.style) {
            canvas.style.width = `${cached.cssWidth}px`;
            canvas.style.height = `${cached.cssHeight}px`;
          }
          ctx.drawImage(cached.canvas, 0, 0);
          recordCacheEvent(true);
          if (textLayerContainer && !options?.skipTextLayer) {
            await this.renderTextLayerInto(target, textLayerContainer, scale);
          } else if (textLayerContainer) {
            textLayerContainer.replaceChildren();
          }
          const durationMs = performance.now() - started;
          return {
            page: target,
            widthPoints: cached.widthPoints,
            heightPoints: cached.heightPoints,
            durationMs,
          };
        }
      }
      recordCacheEvent(false);
    }

    const dims = await this.getPageDimensions(target);
    if (this.closed || this.canvasSeq.get(canvas) !== seq) {
      return { page: target, widthPoints: dims.width, heightPoints: dims.height, durationMs: 0 };
    }

    const cssW = dims.width * scale;
    const cssH = dims.height * scale;
    const dpr = computeBoundedRasterDpr(cssW, cssH, rawDpr);
    const pxW = Math.max(1, Math.floor(cssW * dpr));
    const pxH = Math.max(1, Math.floor(cssH * dpr));

    const rendered = await this.callDoc({
      type: "renderPage",
      pageIndex: target - 1,
      widthPx: pxW,
      heightPx: pxH,
    });
    if (this.closed || this.canvasSeq.get(canvas) !== seq) {
      return { page: target, widthPoints: dims.width, heightPoints: dims.height, durationMs: 0 };
    }

    if (rendered.fontStatus) {
      this._fontStatus = rendered.fontStatus as FontStatus;
      this.onFontStatus?.(this._fontStatus);
    }

    canvas.width = pxW;
    canvas.height = pxH;
    if (options?.fillContainer) {
      if (canvas.style) {
        canvas.style.width = "";
        canvas.style.height = "";
      }
    } else if (canvas.style) {
      canvas.style.width = `${cssW}px`;
      canvas.style.height = `${cssH}px`;
    }
    const ctx = canvas.getContext("2d");
    const buf = rendered.buffer as ArrayBuffer | undefined;
    if (ctx && buf) {
      const imageData = new ImageData(new Uint8ClampedArray(buf), pxW, pxH);
      ctx.putImageData(imageData, 0, 0);
      if (!options?.bypassBitmapCache) {
        this.putCachedBitmap(cacheKey, canvas, dims.width, dims.height, cssW, cssH);
      }
    }

    if (textLayerContainer && !options?.skipTextLayer) {
      await this.renderTextLayerInto(target, textLayerContainer, scale);
    } else if (textLayerContainer) {
      textLayerContainer.replaceChildren();
    }

    const durationMs = performance.now() - started;
    this.onPageRendered?.({ page: target, numPages: this._numPages, durationMs });
    return {
      page: target,
      widthPoints: dims.width,
      heightPoints: dims.height,
      durationMs,
    };
  }

  async renderTextLayerInto(
    page: number,
    textLayerContainer: HTMLElement,
    scale: number,
  ): Promise<void> {
    if (this.closed) return;
    const target = Math.max(1, Math.min(this._numPages, Math.trunc(page) || 1));
    const seq = (this.textLayerSeq.get(textLayerContainer) ?? 0) + 1;
    this.textLayerSeq.set(textLayerContainer, seq);

    const textData = await this.getPageTextData(target - 1);
    if (this.closed || this.textLayerSeq.get(textLayerContainer) !== seq) return;

    const frag = document.createDocumentFragment();
    textLayerContainer.style.setProperty("--total-scale-factor", String(scale));

    for (let i = 0; i < textData.items.length; i += 1) {
      const item = textData.items[i]!;
      const [x1, y1, x2, y2] = item.rect;
      const boxW = Math.max(1, (x2 - x1) * scale);
      const boxH = Math.max(1, (y2 - y1) * scale);

      const span = document.createElement("span");
      span.textContent = item.str;
      span.style.left = `${x1 * scale}px`;
      span.style.top = `${y1 * scale}px`;

      if (boxH > boxW * 1.8 && item.str.length > 1) {
        const fontSize = Math.max(4, boxW * 0.85);
        span.style.fontSize = `${fontSize}px`;
        span.style.writingMode = "vertical-rl";
        span.style.height = `${boxH}px`;
      } else {
        const fontSize = Math.max(4, boxH * 0.86);
        span.style.fontSize = `${fontSize}px`;
        const measuredW = measureTextWidth(item.str, fontSize);
        if (measuredW > 0.5) {
          const sx = boxW / measuredW;
          if (Math.abs(sx - 1) > 0.01) {
            span.style.setProperty("--scale-x", sx.toFixed(4));
          }
        }
      }
      frag.appendChild(span);
      if (i + 1 < textData.items.length) {
        frag.appendChild(document.createTextNode(" "));
      }
    }

    const endEl = document.createElement("div");
    endEl.className = "endOfContent";
    frag.appendChild(endEl);
    textLayerContainer.replaceChildren(frag);
  }

  async renderThumbnail(page: number, canvas: HTMLCanvasElement, targetWidth: number): Promise<void> {
    if (this.closed) return;
    const dims = await this.getPageDimensions(page);
    const thumbScale = Math.max(0.08, targetWidth / Math.max(1, dims.width));
    await this.renderPageInto(page, canvas, null, thumbScale, {
      skipTextLayer: true,
      bypassBitmapCache: true,
    });
  }

  async getOutline(): Promise<OutlineNode[]> {
    if (this.closed) return [];
    const res = await this.callDoc({ type: "getOutline" });
    return (res.outline as OutlineNode[]) ?? [];
  }

  async getPageLabels(): Promise<(string | null)[]> {
    if (this.closed) return [];
    const res = await this.callDoc({ type: "getPageLabels" });
    return (res.labels as (string | null)[]) ?? [];
  }

  async getPageLinks(pageIndex: number): Promise<PageLink[]> {
    if (this.closed) return [];
    const clamped = Math.max(0, Math.min(this._numPages - 1, Math.trunc(pageIndex)));
    const cached = this.pageLinksCache.get(clamped);
    if (cached) return cached;
    const inflight = this.pageLinksInFlight.get(clamped);
    if (inflight) return inflight;
    const p = this.callDoc({
      type: "getPageLinks",
      pageIndex: clamped,
    })
      .then((res) => {
        const links = (res.links as PageLink[]) ?? [];
        if (!this.closed) {
          this.pageLinksCache.set(clamped, links);
        }
        return links;
      })
      .finally(() => {
        this.pageLinksInFlight.delete(clamped);
      });
    this.pageLinksInFlight.set(clamped, p);
    return p;
  }

  async getPageTextData(pageIndex: number): Promise<PageTextContentData> {
    if (this.closed) return { pageIndex, fullText: "", items: [] };
    const clamped = Math.max(0, Math.min(this._numPages - 1, Math.trunc(pageIndex)));
    const cached = this.textCache.get(clamped);
    if (cached) {
      this.textCache.delete(clamped);
      this.textCache.set(clamped, cached);
      return cached;
    }
    const res = await this.callDoc({
      type: "getPageText",
      pageIndex: clamped,
    });
    const data = (res.data as PageTextContentData) ?? { pageIndex: clamped, fullText: "", items: [] };
    if (this.textCache.size >= MAX_CACHED_TEXT_PAGES) {
      const oldest = this.textCache.keys().next().value;
      if (oldest !== undefined) this.textCache.delete(oldest);
    }
    this.textCache.set(clamped, data);
    return data;
  }

  async searchDocument(
    query: string,
    caseSensitive = false,
    options?: SearchDocumentOptions,
  ): Promise<SearchMatch[]> {
    if (this.closed || !query.trim() || options?.signal?.aborted) return [];
    const matches: SearchMatch[] = [];
    for (let p = 0; p < this._numPages; p += 1) {
      if (this.closed || options?.signal?.aborted) {
        return matches;
      }
      const res = await this.callDoc({
        type: "searchPage",
        pageIndex: p,
        query,
        caseSensitive,
      });
      if (this.closed || options?.signal?.aborted) {
        return matches;
      }
      const pageMatches = (res.matches as SearchMatch[]) ?? [];
      if (pageMatches.length > 0) {
        matches.push(...pageMatches);
      }
      options?.onProgress?.([...matches], p + 1, this._numPages);
    }
    return matches;
  }

  async close(): Promise<void> {
    if (this.closed) return;
    this.closed = true;
    this.renderSeq += 1;
    activeTransports.delete(this.docId);
    activeDocIds.delete(this.docId);
    docOpenParams.delete(this.docId);
    this.transport.abort();
    this.clearCache();
    this.dimCache.clear();
    this.textCache.clear();
    this.pageLinksCache.clear();
    this.pageLinksInFlight.clear();
    if (sharedWorker) {
      await callWorker({
        type: "closeDoc",
        docId: this.docId,
        destroySession: activeDocIds.size === 0,
      }).catch(() => {});
      terminateWorkerIfIdle();
    }
    if (this.canvas) {
      this.canvas.width = 0;
      this.canvas.height = 0;
    }
    if (this.renderMode === "single" && this.container) {
      this.container.replaceChildren();
    }
  }
}

import { init, type WrappedPdfiumModule } from "@embedpdf/pdfium";
import { normalizeRect } from "./coords";
import {
  type CachedChunk,
  freeDocEntry,
  type OpenDocEntry,
  requireWholeFileResident,
} from "./embedpdf-docentry";
import type {
  FontManifest,
  NormalizedRect,
  OutlineNode,
  PageLink,
  PageTextContentData,
  PageTextItemBox,
  SearchMatch,
} from "./types";
import { FallbackFontBridge, getHeapU8, readUtf16FromWasm, type FontFetcher } from "./embedpdf-fonts";
import { sanitizeExternalLinkUrl } from "./url";

const FPDF_ANNOT = 0x01;
const FPDF_REVERSE_BYTE_ORDER = 0x10;
/** `FPDF_ANNOT_LINK`: PDFium subtype of hyperlink annotations. */
const FPDF_ANNOT_LINK = 2;
const PDFACTION_GOTO = 1;
const PDFACTION_URI = 3;
const RENDER_FLAGS = FPDF_ANNOT | FPDF_REVERSE_BYTE_ORDER;
const FPDF_BITMAP_BGRA = 4;
const FPDF_MATCHCASE = 0x00000001;
const UTF8_DECODER = new TextDecoder("utf-8", { fatal: false });

const PDF_DATA_AVAIL = 1;
const PDF_DATA_NOTAVAIL = 0;

export const DEFAULT_WORKER_CHUNK_SIZE = 262_144; // 256 KiB
export const MAX_WORKER_CACHED_BYTES = 4 * 1024 * 1024; // 4 MiB resting worker LRU range window
export const MAX_SINGLE_OP_CACHED_BYTES = 64 * 1024 * 1024; // 64 MiB temporary hard cap during a single large-page op

export interface RangeFetcher {
  fetchRange(begin: number, end: number): Promise<Uint8Array>;
}

export interface EmbedPDFSessionOptions {
  wasmBinary?: ArrayBuffer | Uint8Array;
  wasmModule?: WebAssembly.Module;
  wasmUrl?: string;
}

/**
 * Single-threaded PDFium WASM session managing incremental range/FPDFAvail
 * document loading, fallback system fonts, page rendering, text geometry,
 * search, outline, and page labels. Runs inside the Web Worker in production
 * and directly in `bun test` for unit/CJK verification.
 */
export class EmbedPDFSession {
  private readonly mod: WrappedPdfiumModule;
  private readonly fontBridge: FallbackFontBridge;
  private readonly docs = new Map<number, OpenDocEntry>();
  private readonly pageLinksCache = new Map<string, PageLink[]>();

  private constructor(mod: WrappedPdfiumModule) {
    this.mod = mod;
    this.fontBridge = new FallbackFontBridge(mod);
    this.fontBridge.install();
  }

  static async create(options: EmbedPDFSessionOptions): Promise<EmbedPDFSession> {
    let mod: WrappedPdfiumModule;
    if (options.wasmBinary) {
      const bin =
        options.wasmBinary instanceof Uint8Array
          ? options.wasmBinary.buffer.slice(
              options.wasmBinary.byteOffset,
              options.wasmBinary.byteOffset + options.wasmBinary.byteLength,
            )
          : options.wasmBinary;
      mod = await init({ wasmBinary: bin } as Partial<Parameters<typeof init>[0]>);
    } else if (options.wasmModule) {
      const wasmModule = options.wasmModule;
      mod = await init({
        locateFile: () => options.wasmUrl ?? "pdfium.wasm",
        instantiateWasm: (
          imports: WebAssembly.Imports,
          receiveInstance: (instance: WebAssembly.Instance) => void,
        ) => {
          void WebAssembly.instantiate(wasmModule, imports).then((instance) => {
            receiveInstance(instance);
          });
          return {};
        },
      } as Partial<Parameters<typeof init>[0]>);
    } else if (options.wasmUrl) {
      const res = await fetch(options.wasmUrl);
      if (!res.ok) {
        throw new Error(`failed to fetch pdfium.wasm from ${options.wasmUrl}: HTTP ${res.status}`);
      }
      const bytes = await res.arrayBuffer();
      const wasmModule = await WebAssembly.compile(bytes);
      mod = await init({
        locateFile: () => options.wasmUrl!,
        instantiateWasm: (
          imports: WebAssembly.Imports,
          receiveInstance: (instance: WebAssembly.Instance) => void,
        ) => {
          void WebAssembly.instantiate(wasmModule, imports).then((instance) => {
            receiveInstance(instance);
          });
          return {};
        },
      } as Partial<Parameters<typeof init>[0]>);
    } else {
      throw new Error("EmbedPDFSession.create requires wasmBinary, wasmModule, or wasmUrl");
    }
    mod.PDFiumExt_Init();
    return new EmbedPDFSession(mod);
  }

  configureFonts(manifest: FontManifest | null, fetcher: FontFetcher | null): void {
    this.fontBridge.setConfig(manifest, fetcher);
  }

  getFontStatus() {
    return this.fontBridge.getStatus();
  }

  private pruneChunks(entry: OpenDocEntry): void {
    if (entry.bypassCacheCap) return;
    const pinnedGen = entry.activeOpGen;
    // First pass: stay within MAX_WORKER_CACHED_BYTES by evicting unpinned chunks.
    // Chunks touched by the active single-page operation stay pinned so a page whose
    // resources exceed 4 MiB does not evict its own head chunks mid-render, up to the
    // hard MAX_SINGLE_OP_CACHED_BYTES safety cap.
    while (entry.cachedBytes > MAX_WORKER_CACHED_BYTES && entry.chunks.length > 0) {
      let oldestIdx = -1;
      for (let i = 0; i < entry.chunks.length; i += 1) {
        const candidate = entry.chunks[i]!;
        if (pinnedGen !== 0 && candidate.opGen === pinnedGen) continue;
        const isHeaderOrTrailer = candidate.begin === 0 || candidate.end >= entry.totalBytes;
        if (isHeaderOrTrailer && entry.chunks.length > 2) continue;
        if (oldestIdx === -1 || candidate.lastUsed < entry.chunks[oldestIdx]!.lastUsed) {
          oldestIdx = i;
        }
      }
      if (oldestIdx === -1) {
        if (pinnedGen === 0) {
          oldestIdx = 0;
        } else {
          break;
        }
      }
      const [evicted] = entry.chunks.splice(oldestIdx, 1);
      if (evicted) {
        entry.cachedBytes -= evicted.data.byteLength;
      }
    }
    // Second pass: enforce hard per-operation cap even across pinned chunks.
    while (entry.cachedBytes > MAX_SINGLE_OP_CACHED_BYTES && entry.chunks.length > 0) {
      let oldestIdx = -1;
      for (let i = 0; i < entry.chunks.length; i += 1) {
        const candidate = entry.chunks[i]!;
        if (oldestIdx === -1 || candidate.lastUsed < entry.chunks[oldestIdx]!.lastUsed) {
          oldestIdx = i;
        }
      }
      if (oldestIdx === -1) oldestIdx = 0;
      const [evicted] = entry.chunks.splice(oldestIdx, 1);
      if (evicted) {
        entry.cachedBytes -= evicted.data.byteLength;
      }
    }
  }

  private async withPinnedOp<T>(entry: OpenDocEntry, fn: () => Promise<T>): Promise<T> {
    const prevGen = entry.activeOpGen;
    const myGen = ++entry.opGeneration;
    entry.activeOpGen = myGen;
    try {
      return await fn();
    } finally {
      entry.activeOpGen = prevGen;
      if (prevGen === 0 && !entry.closed) {
        this.pruneChunks(entry);
      }
    }
  }

  private rangeSignature(entry: OpenDocEntry, rawRanges: Array<[number, number]>): string {
    const merged = this.alignAndCoalesceRanges(entry, rawRanges);
    return merged.map(([b, e]) => `${b}-${e}`).join(",");
  }

  private storeChunk(entry: OpenDocEntry, begin: number, data: Uint8Array): void {
    if (data.byteLength === 0) return;
    const end = begin + data.byteLength;

    for (let i = entry.chunks.length - 1; i >= 0; i -= 1) {
      const existing = entry.chunks[i]!;
      if (existing.begin >= begin && existing.end <= end) {
        entry.cachedBytes -= existing.data.byteLength;
        entry.chunks.splice(i, 1);
      }
    }

    const chunk: CachedChunk = {
      begin,
      end,
      data,
      lastUsed: ++entry.accessTick,
      opGen: entry.activeOpGen,
    };
    let idx = entry.chunks.findIndex((c) => c.begin >= begin);
    if (idx === -1) idx = entry.chunks.length;
    entry.chunks.splice(idx, 0, chunk);
    entry.cachedBytes += data.byteLength;
    this.pruneChunks(entry);
  }

  private isRangeCached(entry: OpenDocEntry, offset: number, size: number): boolean {
    if (size <= 0) return true;
    const targetEnd = Math.min(entry.totalBytes, offset + size);
    if (offset >= targetEnd) return true;
    let cursor = offset;
    for (const c of entry.chunks) {
      if (c.end <= cursor) continue;
      if (c.begin > cursor) {
        return false;
      }
      cursor = Math.max(cursor, c.end);
      if (cursor >= targetEnd) {
        return true;
      }
    }
    return false;
  }

  private readCachedBytes(entry: OpenDocEntry, offset: number, size: number): Uint8Array | null {
    if (size <= 0) return new Uint8Array(0);
    const targetEnd = Math.min(entry.totalBytes, offset + size);
    if (targetEnd <= offset) return new Uint8Array(0);
    const out = new Uint8Array(targetEnd - offset);
    let cursor = offset;
    for (const c of entry.chunks) {
      if (c.end <= cursor) continue;
      if (c.begin > cursor) {
        return null;
      }
      c.lastUsed = ++entry.accessTick;
      if (entry.activeOpGen !== 0) {
        c.opGen = entry.activeOpGen;
      }
      const copyEnd = Math.min(targetEnd, c.end);
      out.set(c.data.subarray(cursor - c.begin, copyEnd - c.begin), cursor - offset);
      cursor = copyEnd;
      if (cursor >= targetEnd) {
        return out;
      }
    }
    return null;
  }

  private alignAndCoalesceRanges(
    entry: OpenDocEntry,
    rawRanges: Array<[number, number]>,
  ): Array<[number, number]> {
    if (rawRanges.length === 0) return [];
    const aligned: Array<[number, number]> = rawRanges
      .map(([off, sz]) => {
        const b = Math.max(0, Math.floor(off / entry.chunkSize) * entry.chunkSize);
        const e = Math.min(
          entry.totalBytes,
          Math.ceil((off + Math.max(1, sz)) / entry.chunkSize) * entry.chunkSize,
        );
        return [b, e] as [number, number];
      })
      .filter(([b, e]) => e > b);

    aligned.sort((a, b) => a[0] - b[0]);
    const merged: Array<[number, number]> = [];
    for (const [b, e] of aligned) {
      const prev = merged[merged.length - 1];
      if (!prev || b > prev[1]) {
        merged.push([b, e]);
      } else {
        prev[1] = Math.max(prev[1], e);
      }
    }
    return merged;
  }

  private async fetchMissingRanges(
    entry: OpenDocEntry,
    rawRanges: Array<[number, number]>,
  ): Promise<boolean> {
    const merged = this.alignAndCoalesceRanges(entry, rawRanges);
    let fetchedAny = false;
    for (const [b, e] of merged) {
      if (this.isRangeCached(entry, b, e - b)) {
        continue;
      }
      // Step at entry.chunkSize so aligned byte-range slots never overlap initial chunk [0..chunkSize).
      let cursor = b;
      const step = Math.max(65_536, entry.chunkSize);
      while (cursor < e) {
        if (entry.closed) throw new Error("document is closed");
        const nextEnd = Math.min(e, cursor + step);
        if (!this.isRangeCached(entry, cursor, nextEnd - cursor)) {
          const buf = await entry.fetcher.fetchRange(cursor, nextEnd);
          if (entry.closed) throw new Error("document is closed");
          if (!buf || buf.byteLength === 0) {
            throw new Error(`Empty range response for bytes ${cursor}-${nextEnd}`);
          }
          const expected = nextEnd - cursor;
          const clamped = buf.byteLength > expected ? buf.subarray(0, expected) : buf;
          this.storeChunk(entry, cursor, clamped);
          fetchedAny = true;
          cursor += clamped.byteLength;
          continue;
        }
        cursor = nextEnd;
      }
    }
    return fetchedAny;
  }

  private createAvailAndOpenHandle(entry: OpenDocEntry): void {
    const pdfium = this.mod.pdfium;
    entry.fileAccessPtr = pdfium.wasmExports.malloc(12);
    entry.fileAvailPtr = pdfium.wasmExports.malloc(8);
    entry.hintsPtr = pdfium.wasmExports.malloc(8);

    entry.getBlockFnPtr = pdfium.addFunction(
      (_param: number, pos: number, pBuf: number, size: number) => {
        if (pos < 0 || pos >= entry.totalBytes || size <= 0) {
          return 0;
        }
        const availBytes = Math.min(size, entry.totalBytes - pos);
        const data = this.readCachedBytes(entry, pos, availBytes);
        if (!data) {
          entry.pendingMissing.push([pos, availBytes]);
          return 0;
        }
        getHeapU8(this.mod).set(data, pBuf);
        return data.byteLength === availBytes ? 1 : 0;
      },
      "iiiii",
    );

    entry.isDataAvailFnPtr = pdfium.addFunction(
      (_pThis: number, offset: number, size: number) => {
        if (this.isRangeCached(entry, offset, size)) {
          requireWholeFileResident(entry, [[offset, size]], MAX_WORKER_CACHED_BYTES);
          return 1;
        }
        entry.pendingMissing.push([offset, size]);
        return 0;
      },
      "iiii",
    );

    entry.addSegmentFnPtr = pdfium.addFunction(
      (_pThis: number, offset: number, size: number) => {
        entry.pendingHints.push([offset, size]);
      },
      "viii",
    );

    pdfium.setValue(entry.fileAccessPtr + 0, entry.totalBytes, "i32");
    pdfium.setValue(entry.fileAccessPtr + 4, entry.getBlockFnPtr, "i32");
    pdfium.setValue(entry.fileAccessPtr + 8, 0, "i32");

    pdfium.setValue(entry.fileAvailPtr + 0, 1, "i32");
    pdfium.setValue(entry.fileAvailPtr + 4, entry.isDataAvailFnPtr, "i32");

    pdfium.setValue(entry.hintsPtr + 0, 1, "i32");
    pdfium.setValue(entry.hintsPtr + 4, entry.addSegmentFnPtr, "i32");

    entry.availPtr = this.mod.FPDFAvail_Create(entry.fileAvailPtr, entry.fileAccessPtr);
  }

  private async openPdfDocPtr(entry: OpenDocEntry): Promise<number> {
    if (entry.availPtr) {
      const availDocPtr = await this.withPinnedOp(entry, async () => {
        let docAvail = false;
        let prevSig = "";
        for (let iter = 0; iter < 64; iter += 1) {
          if (entry.closed) throw new Error("document is closed");
          entry.pendingHints.length = 0;
          entry.pendingMissing.length = 0;
          const status = this.mod.FPDFAvail_IsDocAvail(entry.availPtr, entry.hintsPtr);
          if (status === PDF_DATA_AVAIL) {
            docAvail = true;
            break;
          }
          const needed = [...entry.pendingHints, ...entry.pendingMissing];
          entry.pendingHints.length = 0;
          entry.pendingMissing.length = 0;
          if (needed.length === 0) {
            break;
          }
          requireWholeFileResident(entry, needed, MAX_WORKER_CACHED_BYTES);
          const sig = this.rangeSignature(entry, needed);
          if (sig === prevSig) {
            break;
          }
          prevSig = sig;
          const progressed = await this.fetchMissingRanges(entry, needed);
          if (entry.closed) throw new Error("document is closed");
          if (!progressed) {
            break;
          }
        }

        if (docAvail) {
          let prevGetSig = "";
          for (let retry = 0; retry < 32; retry += 1) {
            if (entry.closed) throw new Error("document is closed");
            entry.pendingMissing.length = 0;
            const docPtr = this.mod.FPDFAvail_GetDocument(entry.availPtr, "");
            if (docPtr) {
              return docPtr;
            }
            if (entry.pendingMissing.length === 0) {
              break;
            }
            const missing = entry.pendingMissing.splice(0, entry.pendingMissing.length);
            const sig = this.rangeSignature(entry, missing);
            if (sig === prevGetSig) {
              break;
            }
            prevGetSig = sig;
            const progressed = await this.fetchMissingRanges(entry, missing);
            if (entry.closed) throw new Error("document is closed");
            if (!progressed) {
              break;
            }
          }
        }
        return 0;
      });
      if (availDocPtr) {
        return availDocPtr;
      }
    }

    // Broken xref recovery: keep the whole file cached for the document's lifetime
    // because FPDF_LoadCustomDocument reads without an availability layer and m_GetBlock misses trap.
    entry.bypassCacheCap = true;
    await this.fetchMissingRanges(entry, [[0, entry.totalBytes]]);
    if (entry.closed) throw new Error("document is closed");
    const docPtr = this.mod.FPDF_LoadCustomDocument(entry.fileAccessPtr, "");
    if (docPtr) {
      return docPtr;
    }

    const errCode = this.mod.FPDF_GetLastError();
    throw new Error(`PDFium failed to open document (error ${errCode})`);
  }

  async openDocument(params: {
    docId: number;
    totalBytes: number;
    initialChunk: Uint8Array;
    chunkSize?: number;
    fetcher: RangeFetcher;
  }): Promise<{ numPages: number }> {
    if (this.docs.has(params.docId)) {
      this.closeDocument(params.docId);
    }
    this.fontBridge.resetDocumentWarnings();
    const entry: OpenDocEntry = {
      docId: params.docId,
      closed: false,
      totalBytes: params.totalBytes,
      chunkSize: params.chunkSize ?? DEFAULT_WORKER_CHUNK_SIZE,
      fetcher: params.fetcher,
      availPtr: 0,
      docPtr: 0,
      fileAccessPtr: 0,
      fileAvailPtr: 0,
      hintsPtr: 0,
      getBlockFnPtr: 0,
      isDataAvailFnPtr: 0,
      addSegmentFnPtr: 0,
      numPages: 0,
      chunks: [],
      cachedBytes: 0,
      accessTick: 0,
      opGeneration: 0,
      activeOpGen: 0,
      bypassCacheCap: false,
      opQueue: Promise.resolve(),
      pendingHints: [],
      pendingMissing: [],
    };
    this.storeChunk(entry, 0, params.initialChunk);
    this.createAvailAndOpenHandle(entry);

    this.docs.set(params.docId, entry);
    try {
      entry.docPtr = await this.openPdfDocPtr(entry);
      if (entry.closed) throw new Error("document is closed");
      entry.numPages = this.mod.FPDF_GetPageCount(entry.docPtr);
      return { numPages: entry.numPages };
    } catch (err) {
      if (this.docs.get(params.docId) === entry) this.docs.delete(params.docId);
      entry.closed = true;
      freeDocEntry(this.mod, entry);
      throw err;
    }
  }

  private requireDoc(docId: number): OpenDocEntry {
    const entry = this.docs.get(docId);
    // A registered entry whose docPtr is still 0 is mid-open: not usable yet.
    if (!entry || entry.closed || !entry.docPtr) {
      throw new Error("document is closed");
    }
    return entry;
  }

  /** Serializes async operations per document so reopenDocForFonts never closes docPtr mid-call. */
  private enqueueDocOp<T>(docId: number, task: (entry: OpenDocEntry) => Promise<T>): Promise<T> {
    const entry = this.requireDoc(docId);
    const run = entry.opQueue.then(
      async () => {
        const cur = this.requireDoc(docId);
        return task(cur);
      },
      async () => {
        const cur = this.requireDoc(docId);
        return task(cur);
      },
    );
    entry.opQueue = run.catch(() => {});
    return run;
  }

  private async reopenDocForFonts(entry: OpenDocEntry): Promise<void> {
    if (entry.closed) throw new Error("document is closed");
    if (entry.docPtr) {
      this.mod.FPDF_CloseDocument(entry.docPtr);
      entry.docPtr = 0;
    }
    if (entry.availPtr) {
      this.mod.FPDFAvail_Destroy(entry.availPtr);
      entry.availPtr = this.mod.FPDFAvail_Create(entry.fileAvailPtr, entry.fileAccessPtr);
    }
    entry.docPtr = await this.openPdfDocPtr(entry);
    if (entry.closed) throw new Error("document is closed");
    entry.numPages = this.mod.FPDF_GetPageCount(entry.docPtr);
  }

  private isOversizedAvailRange(entry: OpenDocEntry, off: number, sz: number): boolean {
    if (entry.totalBytes <= entry.chunkSize) {
      return false;
    }
    const clampedEnd = Math.min(entry.totalBytes, off + sz);
    const span = clampedEnd - off;
    // Never satisfy a whole-file availability hint (e.g. [0, totalBytes] emitted by
    // FPDFAvail_IsPageAvail on non-linearized PDFs) or a hint larger than the worker
    // LRU cache window. Let FPDF_LoadPage / FPDF_RenderPageBitmap demand-fetch only
    // the exact byte ranges PDFium actually reads via m_GetBlock.
    return (off <= 0 && clampedEnd >= entry.totalBytes) || span > MAX_WORKER_CACHED_BYTES;
  }

  async ensurePageAvailable(entry: OpenDocEntry, pageIndex: number): Promise<void> {
    if (!entry.availPtr || entry.bypassCacheCap) return;
    let prevSig = "";
    for (let iter = 0; iter < 64; iter += 1) {
      if (entry.closed) throw new Error("document is closed");
      entry.pendingHints.length = 0;
      entry.pendingMissing.length = 0;
      const status = this.mod.FPDFAvail_IsPageAvail(entry.availPtr, pageIndex, entry.hintsPtr);
      if (status === PDF_DATA_AVAIL) {
        return;
      }
      const rawNeeded = [...entry.pendingHints, ...entry.pendingMissing];
      entry.pendingHints.length = 0;
      entry.pendingMissing.length = 0;
      const needed = rawNeeded.filter(
        ([off, sz]) => !this.isOversizedAvailRange(entry, off, sz) && !this.isRangeCached(entry, off, sz),
      );
      if (needed.length === 0) {
        return;
      }
      const sig = this.rangeSignature(entry, needed);
      if (sig === prevSig) {
        return;
      }
      prevSig = sig;
      const progressed = await this.fetchMissingRanges(entry, needed);
      if (!progressed) {
        return;
      }
    }
  }

  private async withPage<T>(
    entry: OpenDocEntry,
    pageIndex: number,
    fn: (pagePtr: number, size: { width: number; height: number }) => T,
  ): Promise<T> {
    return this.withPinnedOp(entry, async () => {
      await this.ensurePageAvailable(entry, pageIndex);

      let prevMissingSig = "";
      for (let retry = 0; retry < 512; retry += 1) {
        if (entry.closed) throw new Error("document is closed");
        entry.pendingMissing.length = 0;
        this.fontBridge.drainNeededFontIds();

        const size = this.readPageSizePoints(entry, pageIndex);
        const pagePtr = this.mod.FPDF_LoadPage(entry.docPtr, pageIndex);
        if (!pagePtr) {
          if (entry.pendingMissing.length > 0) {
            const missing = entry.pendingMissing.splice(0, entry.pendingMissing.length);
            const sig = this.rangeSignature(entry, missing);
            if (sig === prevMissingSig) {
              throw new Error(`PDFium range fetch made no progress on page ${pageIndex} (${sig})`);
            }
            prevMissingSig = sig;
            const progressed = await this.fetchMissingRanges(entry, missing);
            if (progressed) {
              continue;
            }
          }
          throw new Error(`FPDF_LoadPage failed for page ${pageIndex}`);
        }

        let result: T;
        try {
          result = fn(pagePtr, size);
        } finally {
          this.mod.FPDF_ClosePage(pagePtr);
        }

        if (entry.pendingMissing.length > 0) {
          const missing = entry.pendingMissing.splice(0, entry.pendingMissing.length);
          const sig = this.rangeSignature(entry, missing);
          if (sig === prevMissingSig) {
            throw new Error(`PDFium range fetch made no progress on page ${pageIndex} (${sig})`);
          }
          prevMissingSig = sig;
          const progressed = await this.fetchMissingRanges(entry, missing);
          if (progressed) {
            continue;
          }
          throw new Error(`PDFium range fetch made no progress on page ${pageIndex}`);
        }

        prevMissingSig = "";
        const loadedFonts = await this.fontBridge.resolvePendingFonts();
        if (entry.closed) throw new Error("document is closed");
        if (loadedFonts) {
          await this.reopenDocForFonts(entry);
          continue;
        }
        return result;
      }

      throw new Error(`PDFium exhausted range/font retries on page ${pageIndex}`);
    });
  }

  private readPageSizePoints(entry: OpenDocEntry, pageIndex: number): { width: number; height: number } {
    const sizePtr = this.mod.pdfium.wasmExports.malloc(8);
    try {
      if (this.mod.FPDF_GetPageSizeByIndexF(entry.docPtr, pageIndex, sizePtr)) {
        return {
          width: this.mod.pdfium.getValue(sizePtr, "float"),
          height: this.mod.pdfium.getValue(sizePtr + 4, "float"),
        };
      }
      return { width: 612, height: 792 };
    } finally {
      this.mod.pdfium.wasmExports.free(sizePtr);
    }
  }

  async getPageDimensions(docId: number, pageIndex: number): Promise<{ width: number; height: number }> {
    return this.enqueueDocOp(docId, async (entry) =>
      this.withPinnedOp(entry, async () => {
        await this.ensurePageAvailable(entry, pageIndex);
        let prevMissingSig = "";
        for (let retry = 0; retry < 32; retry += 1) {
          if (entry.closed) throw new Error("document is closed");
          entry.pendingMissing.length = 0;
          const sizePtr = this.mod.pdfium.wasmExports.malloc(8);
          let ok = false;
          let width = 612;
          let height = 792;
          try {
            ok = this.mod.FPDF_GetPageSizeByIndexF(entry.docPtr, pageIndex, sizePtr);
            if (ok) {
              width = this.mod.pdfium.getValue(sizePtr, "float");
              height = this.mod.pdfium.getValue(sizePtr + 4, "float");
            }
          } finally {
            this.mod.pdfium.wasmExports.free(sizePtr);
          }
          if (ok && entry.pendingMissing.length === 0) {
            return { width, height };
          }
          if (entry.pendingMissing.length > 0) {
            const missing = entry.pendingMissing.splice(0, entry.pendingMissing.length);
            const sig = this.rangeSignature(entry, missing);
            if (sig === prevMissingSig) {
              break;
            }
            prevMissingSig = sig;
            const progressed = await this.fetchMissingRanges(entry, missing);
            if (!progressed) {
              break;
            }
            continue;
          }
          break;
        }
        throw new Error(`FPDF_GetPageSizeByIndexF failed for page ${pageIndex}`);
      }),
    );
  }

  private readUriFromAction(docPtr: number, actionPtr: number): string {
    const byteLen = this.mod.FPDFAction_GetURIPath(docPtr, actionPtr, 0, 0);
    if (byteLen <= 1) return "";
    const bufPtr = this.mod.pdfium.wasmExports.malloc(byteLen);
    if (!bufPtr) return "";
    try {
      const written = this.mod.FPDFAction_GetURIPath(docPtr, actionPtr, bufPtr, byteLen);
      if (written <= 1) return "";
      const slice = getHeapU8(this.mod).subarray(bufPtr, bufPtr + Math.max(0, written - 1));
      return UTF8_DECODER.decode(slice).replace(/\0+$/g, "");
    } finally {
      this.mod.pdfium.wasmExports.free(bufPtr);
    }
  }

  private readWebLinkUrl(webLinksPtr: number, linkIdx: number): string {
    const charCount = this.mod.FPDFLink_GetURL(webLinksPtr, linkIdx, 0, 0);
    if (charCount <= 1) return "";
    const ptr = this.mod.pdfium.wasmExports.malloc(charCount * 2);
    if (!ptr) return "";
    try {
      const written = this.mod.FPDFLink_GetURL(webLinksPtr, linkIdx, ptr, charCount);
      if (written <= 1) return "";
      return this.mod.pdfium.UTF16ToString(ptr);
    } finally {
      this.mod.pdfium.wasmExports.free(ptr);
    }
  }

  private readDestYPoints(
    entry: OpenDocEntry,
    currentPagePtr: number,
    currentPageIndex: number,
    currentSize: { width: number; height: number },
    destPtr: number,
    destPageIndex: number,
  ): number | null {
    const ptr = this.mod.pdfium.wasmExports.malloc(24);
    if (!ptr) return null;
    try {
      const ok = this.mod.FPDFDest_GetLocationInPage(
        destPtr,
        ptr,
        ptr + 4,
        ptr + 8,
        ptr + 12,
        ptr + 16,
        ptr + 20,
      );
      const hasY = ok && this.mod.pdfium.getValue(ptr + 4, "i32") !== 0;
      if (!hasY) return null;
      const pdfY = this.mod.pdfium.getValue(ptr + 16, "float");
      if (!Number.isFinite(pdfY)) return null;

      if (destPageIndex === currentPageIndex) {
        const [, yNorm] = this.pdfBoxToNormalizedRect(
          currentPagePtr,
          currentSize.width,
          currentSize.height,
          0,
          pdfY,
          0,
          pdfY,
        );
        return Math.max(0, Math.min(currentSize.height, yNorm));
      }

      const targetSize = this.readPageSizePoints(entry, destPageIndex);
      const targetPtr = this.mod.FPDF_LoadPage(entry.docPtr, destPageIndex);
      if (!targetPtr) {
        return Math.max(0, Math.min(targetSize.height, targetSize.height - pdfY));
      }
      try {
        const [, yNorm] = this.pdfBoxToNormalizedRect(
          targetPtr,
          targetSize.width,
          targetSize.height,
          0,
          pdfY,
          0,
          pdfY,
        );
        return Math.max(0, Math.min(targetSize.height, yNorm));
      } finally {
        this.mod.FPDF_ClosePage(targetPtr);
      }
    } finally {
      this.mod.pdfium.wasmExports.free(ptr);
    }
  }

  private extractPageLinksSync(
    entry: OpenDocEntry,
    pagePtr: number,
    pageIndex: number,
    size: { width: number; height: number },
  ): PageLink[] {
    const key = `${entry.docId}:${pageIndex}`;
    const existing = this.pageLinksCache.get(key);
    if (existing) return existing;

    const links: PageLink[] = [];
    let seq = 0;

    // 1. Explicit /Link annotations (internal GoTo destinations & named dests, plus external URI actions).
    const startPosPtr = this.mod.pdfium.wasmExports.malloc(4);
    const linkAnnotPtr = this.mod.pdfium.wasmExports.malloc(4);
    const rectPtr = this.mod.pdfium.wasmExports.malloc(16);
    try {
      this.mod.pdfium.setValue(startPosPtr, 0, "i32");
      while (this.mod.FPDFLink_Enumerate(pagePtr, startPosPtr, linkAnnotPtr)) {
        const annotPtr = this.mod.pdfium.getValue(linkAnnotPtr, "i32");
        if (!annotPtr) continue;
        if (!this.mod.FPDFLink_GetAnnotRect(annotPtr, rectPtr)) continue;

        const left = this.mod.pdfium.getValue(rectPtr, "float");
        const top = this.mod.pdfium.getValue(rectPtr + 4, "float");
        const right = this.mod.pdfium.getValue(rectPtr + 8, "float");
        const bottom = this.mod.pdfium.getValue(rectPtr + 12, "float");
        const rect = this.pdfBoxToNormalizedRect(pagePtr, size.width, size.height, left, top, right, bottom);
        if (rect[2] - rect[0] < 1 || rect[3] - rect[1] < 1) continue;

        let destPtr = this.mod.FPDFLink_GetDest(entry.docPtr, annotPtr);
        let actionType = 0;
        const actionPtr = destPtr ? 0 : this.mod.FPDFLink_GetAction(annotPtr);
        if (!destPtr && actionPtr) {
          actionType = this.mod.FPDFAction_GetType(actionPtr);
          if (actionType === PDFACTION_GOTO) {
            destPtr = this.mod.FPDFAction_GetDest(entry.docPtr, actionPtr);
          }
        }

        if (destPtr) {
          const destPageIndex = this.mod.FPDFDest_GetDestPageIndex(entry.docPtr, destPtr);
          if (destPageIndex >= 0 && destPageIndex < entry.numPages) {
            const destYPoints = this.readDestYPoints(entry, pagePtr, pageIndex, size, destPtr, destPageIndex);
            links.push({
              id: `link-${pageIndex}-${seq++}`,
              kind: "internal",
              rect,
              destPageIndex,
              destYPoints,
            });
          }
        } else if (actionPtr && actionType === PDFACTION_URI) {
          const safeUrl = sanitizeExternalLinkUrl(this.readUriFromAction(entry.docPtr, actionPtr));
          if (safeUrl) {
            links.push({
              id: `link-${pageIndex}-${seq++}`,
              kind: "external",
              rect,
              url: safeUrl,
            });
          }
        }
      }
    } finally {
      this.mod.pdfium.wasmExports.free(rectPtr);
      this.mod.pdfium.wasmExports.free(linkAnnotPtr);
      this.mod.pdfium.wasmExports.free(startPosPtr);
    }

    // 2. Implicit plain-text web links detected by PDFium when no explicit annotation covers them.
    const textPagePtr = this.mod.FPDFText_LoadPage(pagePtr);
    if (textPagePtr) {
      const dblPtr = this.mod.pdfium.wasmExports.malloc(32);
      const webLinksPtr = this.mod.FPDFLink_LoadWebLinks(textPagePtr);
      try {
        if (webLinksPtr) {
          const count = this.mod.FPDFLink_CountWebLinks(webLinksPtr);
          for (let i = 0; i < count; i += 1) {
            const safeUrl = sanitizeExternalLinkUrl(this.readWebLinkUrl(webLinksPtr, i));
            if (!safeUrl) continue;
            const rectCount = this.mod.FPDFLink_CountRects(webLinksPtr, i);
            for (let rIdx = 0; rIdx < rectCount; rIdx += 1) {
              if (!this.mod.FPDFLink_GetRect(webLinksPtr, i, rIdx, dblPtr, dblPtr + 8, dblPtr + 16, dblPtr + 24)) {
                continue;
              }
              const left = this.mod.pdfium.getValue(dblPtr, "double");
              const top = this.mod.pdfium.getValue(dblPtr + 8, "double");
              const right = this.mod.pdfium.getValue(dblPtr + 16, "double");
              const bottom = this.mod.pdfium.getValue(dblPtr + 24, "double");
              const rect = this.pdfBoxToNormalizedRect(pagePtr, size.width, size.height, left, top, right, bottom);
              if (rect[2] - rect[0] < 1 || rect[3] - rect[1] < 1) continue;
              const overlapsExisting = links.some(
                (existingLink) =>
                  existingLink.kind === "external" &&
                  existingLink.url === safeUrl &&
                  Math.abs(existingLink.rect[0] - rect[0]) < 4 &&
                  Math.abs(existingLink.rect[1] - rect[1]) < 4,
              );
              if (!overlapsExisting) {
                links.push({
                  id: `weblink-${pageIndex}-${seq++}`,
                  kind: "external",
                  rect,
                  url: safeUrl,
                });
              }
            }
          }
        }
      } finally {
        if (webLinksPtr) this.mod.FPDFLink_CloseWebLinks(webLinksPtr);
        this.mod.pdfium.wasmExports.free(dblPtr);
        this.mod.FPDFText_ClosePage(textPagePtr);
      }
    }

    if (entry.pendingMissing.length === 0) {
      this.pageLinksCache.set(key, links);
    }
    return links;
  }

  async getPageLinks(docId: number, pageIndex: number): Promise<PageLink[]> {
    const cached = this.pageLinksCache.get(`${docId}:${pageIndex}`);
    if (cached) return cached;
    return this.enqueueDocOp(docId, async (entry) =>
      this.withPage(entry, pageIndex, (pagePtr, size) =>
        this.extractPageLinksSync(entry, pagePtr, pageIndex, size),
      ),
    );
  }

  /**
   * Removes hyperlink annotations from the in-memory page before it is drawn so LaTeX hyperref's
   * colored borders do not paint over text; link geometry is extracted into `pageLinksCache` first.
   */
  private dropLinkAnnotations(pagePtr: number): void {
    const count = this.mod.FPDFPage_GetAnnotCount(pagePtr);
    for (let i = count - 1; i >= 0; i -= 1) {
      const annot = this.mod.FPDFPage_GetAnnot(pagePtr, i);
      if (!annot) continue;
      const isLink = this.mod.FPDFAnnot_GetSubtype(annot) === FPDF_ANNOT_LINK;
      this.mod.FPDFPage_CloseAnnot(annot);
      if (isLink) this.mod.FPDFPage_RemoveAnnot(pagePtr, i);
    }
  }

  async renderPage(
    docId: number,
    pageIndex: number,
    widthPx: number,
    heightPx: number,
  ): Promise<{
    widthPoints: number;
    heightPoints: number;
    widthPx: number;
    heightPx: number;
    buffer: Uint8ClampedArray;
  }> {
    return this.enqueueDocOp(docId, async (entry) => {
      const w = Math.max(1, Math.floor(widthPx));
      const h = Math.max(1, Math.floor(heightPx));

      return this.withPage(entry, pageIndex, (pagePtr, size) => {
        const bitmapPtr = this.mod.FPDFBitmap_Create(w, h, 0);
        if (!bitmapPtr) {
          throw new Error(`FPDFBitmap_Create failed (${w}x${h})`);
        }
        try {
          this.mod.FPDFBitmap_FillRect(bitmapPtr, 0, 0, w, h, 0xffffffff);
          this.extractPageLinksSync(entry, pagePtr, pageIndex, size);
          this.dropLinkAnnotations(pagePtr);
          this.mod.FPDF_RenderPageBitmap(bitmapPtr, pagePtr, 0, 0, w, h, 0, RENDER_FLAGS);
          const bufPtr = this.mod.FPDFBitmap_GetBuffer(bitmapPtr);
          const format = this.mod.FPDFBitmap_GetFormat(bitmapPtr);
          const stride = this.mod.FPDFBitmap_GetStride(bitmapPtr);
          const byteLen = w * h * 4;
          const out = new Uint8ClampedArray(byteLen);
          const heap = getHeapU8(this.mod);
          if (stride === w * 4 && format === FPDF_BITMAP_BGRA) {
            out.set(heap.subarray(bufPtr, bufPtr + byteLen));
          } else {
            for (let row = 0; row < h; row += 1) {
              const srcOff = bufPtr + row * stride;
              out.set(heap.subarray(srcOff, srcOff + w * 4), row * w * 4);
            }
          }
          return {
            widthPoints: size.width,
            heightPoints: size.height,
            widthPx: w,
            heightPx: h,
            buffer: out,
          };
        } finally {
          this.mod.FPDFBitmap_Destroy(bitmapPtr);
        }
      });
    });
  }

  private pdfBoxToNormalizedRect(
    pagePtr: number,
    widthPoints: number,
    heightPoints: number,
    left: number,
    top: number,
    right: number,
    bottom: number,
  ): NormalizedRect {
    const scaleFactor = 100;
    const sizeX = Math.max(1, Math.round(widthPoints * scaleFactor));
    const sizeY = Math.max(1, Math.round(heightPoints * scaleFactor));
    const devPtr = this.mod.pdfium.wasmExports.malloc(8);
    try {
      this.mod.FPDF_PageToDevice(pagePtr, 0, 0, sizeX, sizeY, 0, left, top, devPtr, devPtr + 4);
      const x1 = this.mod.pdfium.getValue(devPtr, "i32") / scaleFactor;
      const y1 = this.mod.pdfium.getValue(devPtr + 4, "i32") / scaleFactor;
      this.mod.FPDF_PageToDevice(pagePtr, 0, 0, sizeX, sizeY, 0, right, bottom, devPtr, devPtr + 4);
      const x2 = this.mod.pdfium.getValue(devPtr, "i32") / scaleFactor;
      const y2 = this.mod.pdfium.getValue(devPtr + 4, "i32") / scaleFactor;
      return normalizeRect([x1, y1, x2, y2]);
    } finally {
      this.mod.pdfium.wasmExports.free(devPtr);
    }
  }

  private extractTextPageFullText(textPagePtr: number): string {
    const count = this.mod.FPDFText_CountChars(textPagePtr);
    if (count <= 0) return "";
    const bufPtr = this.mod.pdfium.wasmExports.malloc((count + 1) * 2);
    if (!bufPtr) return "";
    try {
      this.mod.FPDFText_GetText(textPagePtr, 0, count, bufPtr);
      return this.mod.pdfium.UTF16ToString(bufPtr);
    } finally {
      this.mod.pdfium.wasmExports.free(bufPtr);
    }
  }

  async getPageTextData(docId: number, pageIndex: number): Promise<PageTextContentData> {
    return this.enqueueDocOp(docId, async (entry) =>
      this.withPage(entry, pageIndex, (pagePtr, size) => {
        const textPagePtr = this.mod.FPDFText_LoadPage(pagePtr);
        if (!textPagePtr) {
          return { pageIndex, fullText: "", items: [] };
        }
        try {
          const count = this.mod.FPDFText_CountChars(textPagePtr);
          if (count <= 0) {
            return { pageIndex, fullText: "", items: [] };
          }
          const fullText = this.extractTextPageFullText(textPagePtr);
          const rectCount = this.mod.FPDFText_CountRects(textPagePtr, 0, count);
          const items: PageTextItemBox[] = [];
          const boxPtr = this.mod.pdfium.wasmExports.malloc(32);
          try {
            for (let i = 0; i < rectCount; i += 1) {
              const ok = this.mod.FPDFText_GetRect(
                textPagePtr,
                i,
                boxPtr,
                boxPtr + 8,
                boxPtr + 16,
                boxPtr + 24,
              );
              if (!ok) continue;
              const left = this.mod.pdfium.getValue(boxPtr, "double");
              const top = this.mod.pdfium.getValue(boxPtr + 8, "double");
              const right = this.mod.pdfium.getValue(boxPtr + 16, "double");
              const bottom = this.mod.pdfium.getValue(boxPtr + 24, "double");

              const lenWithNull = this.mod.FPDFText_GetBoundedText(
                textPagePtr,
                left,
                top,
                right,
                bottom,
                0,
                0,
              );
              if (lenWithNull <= 1) continue;
              const txtPtr = this.mod.pdfium.wasmExports.malloc(lenWithNull * 2);
              let str = "";
              if (txtPtr) {
                try {
                  this.mod.FPDFText_GetBoundedText(
                    textPagePtr,
                    left,
                    top,
                    right,
                    bottom,
                    txtPtr,
                    lenWithNull,
                  );
                  str = this.mod.pdfium.UTF16ToString(txtPtr);
                } finally {
                  this.mod.pdfium.wasmExports.free(txtPtr);
                }
              }
              if (!str.trim()) continue;
              const rect = this.pdfBoxToNormalizedRect(
                pagePtr,
                size.width,
                size.height,
                left,
                top,
                right,
                bottom,
              );
              items.push({ str, rect });
            }
          } finally {
            this.mod.pdfium.wasmExports.free(boxPtr);
          }
          return {
            pageIndex,
            fullText,
            items,
          };
        } finally {
          this.mod.FPDFText_ClosePage(textPagePtr);
        }
      }),
    );
  }

  async searchPage(
    docId: number,
    pageIndex: number,
    query: string,
    caseSensitive = false,
  ): Promise<SearchMatch[]> {
    const trimmed = query.trim();
    if (!trimmed) return [];
    return this.enqueueDocOp(docId, async (entry) => {
      if (pageIndex < 0 || pageIndex >= entry.numPages) return [];
      const kwByteLen = (trimmed.length + 1) * 2;
      const kwPtr = this.mod.pdfium.wasmExports.malloc(kwByteLen);
      if (!kwPtr) return [];
      this.mod.pdfium.stringToUTF16(trimmed, kwPtr, kwByteLen);
      const flags = caseSensitive ? FPDF_MATCHCASE : 0;
      let matchSeq = 0;
      try {
        return await this.withPage(entry, pageIndex, (pagePtr, size) => {
          const textPagePtr = this.mod.FPDFText_LoadPage(pagePtr);
          if (!textPagePtr) return [];
          try {
            const fullText = this.extractTextPageFullText(textPagePtr);
            const searchHandle = this.mod.FPDFText_FindStart(textPagePtr, kwPtr, flags, 0);
            if (!searchHandle) return [];
            const out: SearchMatch[] = [];
            const boxPtr = this.mod.pdfium.wasmExports.malloc(32);
            try {
              while (this.mod.FPDFText_FindNext(searchHandle)) {
                const startIdx = this.mod.FPDFText_GetSchResultIndex(searchHandle);
                const charCount = this.mod.FPDFText_GetSchCount(searchHandle);
                const rectCount = this.mod.FPDFText_CountRects(textPagePtr, startIdx, charCount);
                const rects: NormalizedRect[] = [];
                for (let rIdx = 0; rIdx < rectCount; rIdx += 1) {
                  if (
                    this.mod.FPDFText_GetRect(
                      textPagePtr,
                      rIdx,
                      boxPtr,
                      boxPtr + 8,
                      boxPtr + 16,
                      boxPtr + 24,
                    )
                  ) {
                    const left = this.mod.pdfium.getValue(boxPtr, "double");
                    const top = this.mod.pdfium.getValue(boxPtr + 8, "double");
                    const right = this.mod.pdfium.getValue(boxPtr + 16, "double");
                    const bottom = this.mod.pdfium.getValue(boxPtr + 24, "double");
                    rects.push(
                      this.pdfBoxToNormalizedRect(
                        pagePtr,
                        size.width,
                        size.height,
                        left,
                        top,
                        right,
                        bottom,
                      ),
                    );
                  }
                }
                const exStart = Math.max(0, startIdx - 36);
                const exEnd = Math.min(fullText.length, startIdx + charCount + 36);
                const prefix = exStart > 0 ? "…" : "";
                const suffix = exEnd < fullText.length ? "…" : "";
                const excerpt = `${prefix}${fullText.slice(exStart, exEnd).replace(/\s+/g, " ").trim()}${suffix}`;
                out.push({
                  id: `match-${pageIndex}-${matchSeq++}`,
                  pageIndex,
                  rects,
                  excerpt,
                });
              }
            } finally {
              this.mod.pdfium.wasmExports.free(boxPtr);
              this.mod.FPDFText_FindClose(searchHandle);
            }
            return out;
          } finally {
            this.mod.FPDFText_ClosePage(textPagePtr);
          }
        });
      } finally {
        this.mod.pdfium.wasmExports.free(kwPtr);
      }
    });
  }

  async getOutline(docId: number): Promise<OutlineNode[]> {
    return this.enqueueDocOp(docId, async (entry) =>
      this.withPinnedOp(entry, async () => {
        let prevMissingSig = "";
        for (let retry = 0; retry < 16; retry += 1) {
          if (entry.closed) throw new Error("document is closed");
          entry.pendingMissing.length = 0;
          let seq = 0;
          const walk = (parentPtr: number, depth: number): OutlineNode[] => {
            if (depth > 32) return [];
            const list: OutlineNode[] = [];
            let bmPtr = this.mod.FPDFBookmark_GetFirstChild(entry.docPtr, parentPtr);
            while (bmPtr) {
              const title = readUtf16FromWasm(this.mod, (buf, len) =>
                this.mod.FPDFBookmark_GetTitle(bmPtr, buf, len),
              ).trim();
              let destPtr = this.mod.FPDFBookmark_GetDest(entry.docPtr, bmPtr);
              if (!destPtr) {
                const actionPtr = this.mod.FPDFBookmark_GetAction(bmPtr);
                if (actionPtr) {
                  destPtr = this.mod.FPDFAction_GetDest(entry.docPtr, actionPtr);
                }
              }
              let pageIndex: number | null = null;
              if (destPtr) {
                const idx = this.mod.FPDFDest_GetDestPageIndex(entry.docPtr, destPtr);
                if (idx >= 0) {
                  pageIndex = idx;
                }
              }
              const items = walk(bmPtr, depth + 1);
              list.push({
                id: `outline-${seq++}`,
                title,
                pageIndex,
                items,
              });
              bmPtr = this.mod.FPDFBookmark_GetNextSibling(entry.docPtr, bmPtr);
            }
            return list;
          };
          const nodes = walk(0, 0);
          if (entry.pendingMissing.length > 0) {
            const missing = entry.pendingMissing.splice(0, entry.pendingMissing.length);
            const sig = this.rangeSignature(entry, missing);
            if (sig === prevMissingSig) {
              break;
            }
            prevMissingSig = sig;
            const progressed = await this.fetchMissingRanges(entry, missing);
            if (!progressed) {
              break;
            }
            continue;
          }
          return nodes;
        }
        return [];
      }),
    );
  }

  async getPageLabels(docId: number): Promise<(string | null)[]> {
    return this.enqueueDocOp(docId, async (entry) =>
      this.withPinnedOp(entry, async () => {
        let prevMissingSig = "";
        for (let retry = 0; retry < 16; retry += 1) {
          if (entry.closed) throw new Error("document is closed");
          entry.pendingMissing.length = 0;
          const labels: (string | null)[] = [];
          for (let i = 0; i < entry.numPages; i += 1) {
            const raw = readUtf16FromWasm(this.mod, (buf, len) =>
              this.mod.FPDF_GetPageLabel(entry.docPtr, i, buf, len),
            );
            labels.push(raw.trim() ? raw : null);
          }
          if (entry.pendingMissing.length > 0) {
            const missing = entry.pendingMissing.splice(0, entry.pendingMissing.length);
            const sig = this.rangeSignature(entry, missing);
            if (sig === prevMissingSig) {
              break;
            }
            prevMissingSig = sig;
            const progressed = await this.fetchMissingRanges(entry, missing);
            if (!progressed) {
              break;
            }
            continue;
          }
          return labels;
        }
        return [];
      }),
    );
  }

  getCachedBytes(docId: number): number {
    return this.docs.get(docId)?.cachedBytes ?? 0;
  }

  closeDocument(docId: number): void {
    const entry = this.docs.get(docId);
    if (!entry) return;
    entry.closed = true;
    this.docs.delete(docId);
    const prefix = `${docId}:`;
    for (const k of this.pageLinksCache.keys()) {
      if (k.startsWith(prefix)) this.pageLinksCache.delete(k);
    }
    freeDocEntry(this.mod, entry);
  }

  destroy(): void {
    for (const docId of Array.from(this.docs.keys())) {
      this.closeDocument(docId);
    }
    this.fontBridge.destroy();
  }
}

export type { FontFetcher } from "./embedpdf-fonts";

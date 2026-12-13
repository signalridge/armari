import type { WrappedPdfiumModule } from "@embedpdf/pdfium";
import type { RangeFetcher } from "./embedpdf-core";

export interface CachedChunk {
  begin: number;
  end: number; // exclusive
  data: Uint8Array;
  lastUsed: number;
  opGen: number;
}

export interface OpenDocEntry {
  docId: number;
  closed: boolean;
  totalBytes: number;
  chunkSize: number;
  fetcher: RangeFetcher;
  availPtr: number;
  docPtr: number;
  fileAccessPtr: number;
  fileAvailPtr: number;
  hintsPtr: number;
  getBlockFnPtr: number;
  isDataAvailFnPtr: number;
  addSegmentFnPtr: number;
  numPages: number;
  chunks: CachedChunk[];
  cachedBytes: number;
  accessTick: number;
  opGeneration: number;
  activeOpGen: number;
  bypassCacheCap: boolean;
  opQueue: Promise<unknown>;
  pendingHints: Array<[number, number]>;
  pendingMissing: Array<[number, number]>;
}

/**
 * Pins every chunk of a large document in the worker cache once PDFium asks for the
 * whole file.
 *
 * PDFium's CPDF_ReadValidator latches "whole file available" the first time
 * FX_FILEAVAIL / FPDFAvail_IsDocAvail is satisfied for [0, totalBytes). From then on it
 * no longer re-checks availability, so if the LRU later evicts a chunk, the next
 * m_GetBlock miss aborts with a WebAssembly "unreachable" trap. Disabling eviction is
 * therefore mandatory for such documents. Memory bound: the whole file stays in the
 * worker for the document's lifetime (plus PDFium's own copies); for the isDataAvail
 * path the cache was already complete, for the IsDocAvail path files of any size are
 * fetched fully.
 */
export function requireWholeFileResident(
  entry: OpenDocEntry,
  ranges: ReadonlyArray<readonly [number, number]>,
  restingCapBytes: number,
): void {
  if (entry.totalBytes <= restingCapBytes) {
    return;
  }
  if (ranges.some(([offset, size]) => offset <= 0 && offset + size >= entry.totalBytes)) {
    entry.bypassCacheCap = true;
  }
}

/**
 * Releases every native resource owned by a document entry. Idempotent: each pointer is
 * zeroed after release, so a close racing with an in-flight open cannot double-free
 * heap blocks or remove a function-table slot that has since been reused.
 */
export function freeDocEntry(mod: WrappedPdfiumModule, entry: OpenDocEntry): void {
  if (entry.docPtr) {
    mod.FPDF_CloseDocument(entry.docPtr);
    entry.docPtr = 0;
  }
  if (entry.availPtr) {
    mod.FPDFAvail_Destroy(entry.availPtr);
    entry.availPtr = 0;
  }
  const pdfium = mod.pdfium;
  const release = (ptr: number): void => {
    if (ptr) {
      pdfium.wasmExports.free(ptr);
    }
  };
  release(entry.fileAccessPtr);
  entry.fileAccessPtr = 0;
  release(entry.fileAvailPtr);
  entry.fileAvailPtr = 0;
  release(entry.hintsPtr);
  entry.hintsPtr = 0;
  const removeSlot = (ptr: number): void => {
    if (ptr && typeof pdfium.removeFunction === "function") {
      try {
        pdfium.removeFunction(ptr);
      } catch {
        // Ignore teardown error.
      }
    }
  };
  removeSlot(entry.getBlockFnPtr);
  entry.getBlockFnPtr = 0;
  removeSlot(entry.isDataAvailFnPtr);
  entry.isDataAvailFnPtr = 0;
  removeSlot(entry.addSegmentFnPtr);
  entry.addSegmentFnPtr = 0;
  entry.chunks.length = 0;
  entry.cachedBytes = 0;
}

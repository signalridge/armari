import type { UIPlatform } from "../../../ui/platform";
import { resolveRuntimePDFURL } from "./url";

export const DEFAULT_RANGE_CHUNK_SIZE = 65536; // 64 KiB
export const READER_RANGE_CHUNK_SIZE = 262144; // 256 KiB

export interface RangeChunkEvent {
  begin: number;
  end: number;
  bytes: number;
  total: number;
  durationMs: number;
}

export interface RangeTransportOptions {
  /** Override requested HTTP Range chunk size (defaults to DEFAULT_RANGE_CHUNK_SIZE). */
  rangeChunkSize?: number;
  /** Optional request headers (e.g. Authorization Bearer in HTTP mode). */
  headers?: Record<string, string>;
  /** Override detected platform (`mac` | `win` | `linux`) for tests. */
  platform?: UIPlatform;
  /** Optional abort signal cancelling in-flight range requests. */
  signal?: AbortSignal;
  /** Optional telemetry callback invoked after every chunk fetch. */
  onChunk?: (event: RangeChunkEvent) => void;
}

export interface ContentRangeInfo {
  start: number;
  end: number;
  total: number;
}

/**
 * Parses an HTTP Content-Range header of the form `bytes <start>-<end>/<total>`.
 */
export function parseContentRange(header: string | null): ContentRangeInfo | null {
  if (!header) {
    return null;
  }
  const match = /^bytes\s+(\d+)-(\d+)\/(\d+)$/i.exec(header.trim());
  if (!match) {
    return null;
  }
  const start = Number(match[1]);
  const end = Number(match[2]);
  const total = Number(match[3]);
  if (!Number.isSafeInteger(start) || !Number.isSafeInteger(end) || !Number.isSafeInteger(total)) {
    return null;
  }
  if (start < 0 || end < start || total <= end) {
    return null;
  }
  return { start, end, total };
}

/**
 * Minimal HTTP Range fetcher for PDFium WASM (`armari-pdf://` or `/api/v1/attachments/{id}/pdf`).
 * Holds zero duplicate byte cache on the main thread; range caching lives inside the worker.
 */
export class ArmariRangeTransport {
  readonly url: string;
  readonly length: number;

  private readonly controllers = new Set<AbortController>();
  private readonly headers: Record<string, string>;
  private readonly onChunk?: (event: RangeChunkEvent) => void;
  private readonly inFlight = new Map<string, Promise<Uint8Array>>();
  private _initialChunk: Uint8Array | null;
  private _aborted = false;
  private _requestCount: number;
  private _fetchedBytes: number;

  constructor(
    resolvedUrl: string,
    totalLength: number,
    initialChunk: Uint8Array,
    initialRequests: number,
    options?: RangeTransportOptions,
  ) {
    this.url = resolvedUrl;
    this.length = totalLength;
    this.headers = { ...(options?.headers ?? {}) };
    this.onChunk = options?.onChunk;
    this._initialChunk = initialChunk;
    this._requestCount = initialRequests;
    this._fetchedBytes = initialChunk.byteLength;
  }

  get requestCount(): number {
    return this._requestCount;
  }

  get fetchedBytes(): number {
    return this._fetchedBytes;
  }

  /** Transfers out the prefix chunk fetched during initial probe so main thread releases it immediately. */
  takeInitialChunk(): Uint8Array {
    const chunk = this._initialChunk ?? new Uint8Array(0);
    this._initialChunk = null;
    return chunk;
  }

  /** Fetches a validated byte range `[begin, end)` from the PDF source. */
  async fetchRange(begin: number, end: number): Promise<Uint8Array> {
    if (this._aborted) {
      throw new DOMException("Aborted", "AbortError");
    }
    if (begin < 0 || !Number.isInteger(begin) || !Number.isInteger(end)) {
      throw new Error(`invalid range bounds: [${begin}, ${end})`);
    }
    const clampedEnd = Math.min(end, this.length);
    if (clampedEnd <= begin) {
      return new Uint8Array(0);
    }

    const key = `${begin}:${clampedEnd}`;
    const existing = this.inFlight.get(key);
    if (existing) {
      return existing;
    }

    const promise = this.performRangeFetch(begin, clampedEnd).finally(() => {
      this.inFlight.delete(key);
    });
    this.inFlight.set(key, promise);
    return promise;
  }

  private async performRangeFetch(begin: number, clampedEnd: number): Promise<Uint8Array> {
    const controller = new AbortController();
    this.controllers.add(controller);
    const started = performance.now();
    const requestedEnd = clampedEnd - 1;

    try {
      const res = await fetch(this.url, {
        method: "GET",
        headers: {
          ...this.headers,
          Range: `bytes=${begin}-${requestedEnd}`,
        },
        signal: controller.signal,
      });
      if (this._aborted || controller.signal.aborted) {
        await res.body?.cancel().catch(() => {});
        throw new DOMException("Aborted", "AbortError");
      }
      const { expectedLength } = await validatePartialResponse(
        res,
        begin,
        requestedEnd,
        this.length,
        controller,
      );
      const buf = new Uint8Array(await res.arrayBuffer());
      if (buf.byteLength !== expectedLength) {
        throw new Error(
          `unexpected response body length: got ${buf.byteLength} bytes, expected ${expectedLength}`,
        );
      }
      if (this._aborted || controller.signal.aborted) {
        throw new DOMException("Aborted", "AbortError");
      }
      this._requestCount += 1;
      this._fetchedBytes += buf.byteLength;
      this.onChunk?.({
        begin,
        end: begin + buf.byteLength,
        bytes: buf.byteLength,
        total: this.length,
        durationMs: performance.now() - started,
      });
      return buf;
    } finally {
      this.controllers.delete(controller);
    }
  }

  abort(): void {
    if (this._aborted) {
      return;
    }
    this._aborted = true;
    this._initialChunk = null;
    for (const controller of this.controllers) {
      controller.abort();
    }
    this.controllers.clear();
    this.inFlight.clear();
  }
}

/**
 * Probes the PDF's total byte length and fetches the initial prefix chunk
 * (`0..chunkSize-1`) so EmbedPDF can open via FPDFAvail range requests without
 * downloading the entire file.
 */
export async function openRangeTransport(
  url: string,
  options?: RangeTransportOptions,
): Promise<ArmariRangeTransport> {
  const chunkSize = options?.rangeChunkSize ?? DEFAULT_RANGE_CHUNK_SIZE;
  if (chunkSize <= 0 || !Number.isInteger(chunkSize)) {
    throw new Error(`invalid rangeChunkSize: ${chunkSize}`);
  }

  const controller = new AbortController();
  const onParentAbort = () => controller.abort();
  if (options?.signal) {
    if (options.signal.aborted) {
      throw options.signal.reason instanceof Error
        ? options.signal.reason
        : new DOMException("Aborted", "AbortError");
    }
    options.signal.addEventListener("abort", onParentAbort, { once: true });
  }

  const resolvedUrl = await resolveRuntimePDFURL(url, options?.platform);

  const started = performance.now();
  const requestedEnd = chunkSize - 1;
  try {
    const res = await fetch(resolvedUrl, {
      method: "GET",
      headers: {
        ...(options?.headers ?? {}),
        Range: `bytes=0-${requestedEnd}`,
      },
      signal: controller.signal,
    });

    const { rangeInfo, expectedLength } = await validatePartialResponse(
      res,
      0,
      requestedEnd,
      null,
      controller,
    );
    const initialData = new Uint8Array(await res.arrayBuffer());
    if (initialData.byteLength !== expectedLength) {
      throw new Error(
        `unexpected response body length: got ${initialData.byteLength} bytes, expected ${expectedLength}`,
      );
    }
    options?.onChunk?.({
      begin: 0,
      end: initialData.byteLength,
      bytes: initialData.byteLength,
      total: rangeInfo.total,
      durationMs: performance.now() - started,
    });
    return new ArmariRangeTransport(resolvedUrl, rangeInfo.total, initialData, 1, options);
  } finally {
    options?.signal?.removeEventListener("abort", onParentAbort);
  }
}

async function cancelAndAbort(res: Response, controller: AbortController): Promise<void> {
  controller.abort();
  await res.body?.cancel().catch(() => {});
}

async function validatePartialResponse(
  res: Response,
  requestedBegin: number,
  requestedMaxEnd: number,
  expectedTotal: number | null,
  controller: AbortController,
): Promise<{ rangeInfo: ContentRangeInfo; expectedLength: number }> {
  if (res.status !== 206) {
    await cancelAndAbort(res, controller);
    if (res.status === 200) {
      throw new Error(
        `range request ignored (HTTP 200 instead of 206) for bytes=${requestedBegin}-${requestedMaxEnd}`,
      );
    }
    throw new Error(
      `range fetch failed: expected HTTP 206, got ${res.status} for bytes=${requestedBegin}-${requestedMaxEnd}`,
    );
  }

  const rawContentRange = res.headers.get("Content-Range");
  const rangeInfo = parseContentRange(rawContentRange);
  if (!rangeInfo) {
    await cancelAndAbort(res, controller);
    throw new Error(`invalid Content-Range header: ${rawContentRange}`);
  }
  if (rangeInfo.start !== requestedBegin) {
    await cancelAndAbort(res, controller);
    throw new Error(
      `unexpected Content-Range start: got ${rangeInfo.start}, expected ${requestedBegin}`,
    );
  }
  if (expectedTotal !== null && rangeInfo.total !== expectedTotal) {
    await cancelAndAbort(res, controller);
    throw new Error(
      `unexpected Content-Range total: got ${rangeInfo.total}, expected ${expectedTotal}`,
    );
  }
  const expectedEnd = Math.min(requestedMaxEnd, rangeInfo.total - 1);
  if (rangeInfo.end !== expectedEnd) {
    await cancelAndAbort(res, controller);
    throw new Error(
      `unexpected Content-Range end: got ${rangeInfo.end}, expected ${expectedEnd}`,
    );
  }

  const expectedLength = rangeInfo.end - rangeInfo.start + 1;
  return { rangeInfo, expectedLength };
}

export interface ReaderPerfCounters {
  cacheHits: number;
  cacheMisses: number;
  cancelledRenders: number;
  prefetchChunks: number;
  prefetchBytes: number;
}

export const readerPerfCounters: ReaderPerfCounters = {
  cacheHits: 0,
  cacheMisses: 0,
  cancelledRenders: 0,
  prefetchChunks: 0,
  prefetchBytes: 0,
};

export function resetPerfCounters(): void {
  readerPerfCounters.cacheHits = 0;
  readerPerfCounters.cacheMisses = 0;
  readerPerfCounters.cancelledRenders = 0;
  readerPerfCounters.prefetchChunks = 0;
  readerPerfCounters.prefetchBytes = 0;
}

export function recordCacheEvent(hit: boolean): void {
  if (hit) {
    readerPerfCounters.cacheHits += 1;
  } else {
    readerPerfCounters.cacheMisses += 1;
  }
}

export function recordCancelledRender(): void {
  readerPerfCounters.cancelledRenders += 1;
}

export function quantile(sorted: readonly number[], q: number, decimals = 1): number | null {
  if (sorted.length === 0) return null;
  const idx = Math.min(sorted.length - 1, Math.max(0, Math.ceil(q * sorted.length) - 1));
  const v = sorted[idx];
  if (v === undefined) return null;
  const factor = 10 ** decimals;
  return Math.round(v * factor) / factor;
}

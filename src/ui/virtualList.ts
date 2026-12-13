export interface VirtualWindow {
  startIndex: number;
  endIndex: number;
  totalHeight: number;
  offsetTop: number;
}

export interface VirtualRangeParams {
  totalCount: number;
  itemHeight: number;
  scrollTop: number;
  viewportHeight: number;
  overscan?: number;
}

/**
 * Computes the visible slice [startIndex, endIndex) and top spacer offset
 * for virtualized scrolling over large libraries (10k+ rows, spec.md §13.1).
 */
export function computeVirtualWindow(params: VirtualRangeParams): VirtualWindow {
  const { totalCount, itemHeight, scrollTop, viewportHeight } = params;
  const overscan = params.overscan ?? 8;
  if (totalCount <= 0 || itemHeight <= 0) {
    return { startIndex: 0, endIndex: 0, totalHeight: 0, offsetTop: 0 };
  }
  const totalHeight = totalCount * itemHeight;
  const safeScroll = Math.max(0, scrollTop);
  const safeViewport = Math.max(itemHeight, viewportHeight);

  const firstVisible = Math.floor(safeScroll / itemHeight);
  const visibleCount = Math.ceil(safeViewport / itemHeight);

  const startIndex = Math.max(0, firstVisible - overscan);
  const endIndex = Math.min(totalCount, firstVisible + visibleCount + overscan);
  const offsetTop = startIndex * itemHeight;

  return { startIndex, endIndex, totalHeight, offsetTop };
}

/**
 * Returns true when the visible end approaches the loaded buffer tail
 * and cursor pagination should prefetch the next page.
 */
export function shouldLoadMore(
  endIndex: number,
  loadedCount: number,
  hasMore: boolean,
  threshold = 15,
): boolean {
  if (!hasMore || loadedCount <= 0) return false;
  return endIndex >= loadedCount - threshold;
}

/** The slice of library state the load-all loop depends on. */
export interface LoadAllState {
  hasMore: boolean;
  nextCursor?: string | null;
  loading: boolean;
  loadingMore: boolean;
  /** Rows currently loaded. */
  loaded: number;
  /** Total rows the backend reports for the current selection. */
  total: number;
}

export interface LoadAllDeps {
  state(): LoadAllState;
  /** Requests the next page; it returns at once when a page is already in flight. */
  loadMore(): Promise<void>;
  /** Resolves when no load is in flight. */
  idle(): Promise<void>;
  now(): number;
}

export interface LoadAllResult {
  ms: number;
  /** Pages that actually added rows. */
  pages: number;
  rows: number;
  /** The backend total at the end of the loop. */
  expected: number;
  /** True only when no more pages remain and every expected row is loaded. */
  complete: boolean;
}

const MAX_PAGES = 1000;
const MAX_STALLS = 3;

/**
 * Pages through the whole list. A page request made while another is in flight is a no-op in the
 * store, so the loop waits for in-flight loads and only counts a page when rows were added. It stops
 * after repeated no-progress rounds and reports `complete: false` unless `hasMore` is false and the
 * loaded row count equals the reported total, so a short list is never taken as a full measurement.
 */
export async function loadAllPages(deps: LoadAllDeps): Promise<LoadAllResult> {
  const t0 = deps.now();
  let pages = 0;
  let stalls = 0;
  for (let rounds = 0; rounds < MAX_PAGES * 2 && pages < MAX_PAGES; rounds++) {
    await deps.idle();
    const s = deps.state();
    if (!s.hasMore || !s.nextCursor) break;
    const before = s.loaded;
    await deps.loadMore();
    await deps.idle();
    if (deps.state().loaded > before) {
      pages++;
      stalls = 0;
    } else if (++stalls >= MAX_STALLS) {
      break;
    }
  }
  await deps.idle();
  const end = deps.state();
  return {
    ms: Math.round(deps.now() - t0),
    pages,
    rows: end.loaded,
    expected: end.total,
    complete: !end.hasMore && !end.loading && !end.loadingMore && end.loaded >= end.total,
  };
}

/** Flags a sampling window that saw fewer rows than the full list; rows can vanish after loading. */
export function sampleIncomplete(rows: number, expected: number): true | undefined {
  return rows < expected ? true : undefined;
}

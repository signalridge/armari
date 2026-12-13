import { describe, expect, test } from "bun:test";
import { loadAllPages, sampleIncomplete, type LoadAllDeps, type LoadAllState } from "./perfLoadAll";

/** A fake paged store; `loadMore` is a no-op while a page is in flight, like the real store. */
function fakeStore(total: number, pageSize: number, opts: { inflightAtStart?: boolean; stopAt?: number } = {}) {
  const s: LoadAllState = {
    hasMore: total > pageSize,
    nextCursor: "c0",
    loading: false,
    loadingMore: false,
    loaded: Math.min(pageSize, total),
    total,
  };
  let pending: Promise<void> | null = null;
  const finish = (): void => {
    s.loaded = Math.min(s.loaded + pageSize, opts.stopAt ?? total);
    s.hasMore = s.loaded < total && (opts.stopAt === undefined || s.loaded < opts.stopAt);
    s.loadingMore = false;
    pending = null;
  };
  if (opts.inflightAtStart) {
    s.loadingMore = true;
    pending = new Promise<void>((r) => setTimeout(r, 5)).then(finish);
  }
  let clock = 0;
  let loadMoreCalls = 0;
  const deps: LoadAllDeps = {
    state: () => ({ ...s }),
    loadMore: async () => {
      loadMoreCalls++;
      if (s.loadingMore || !s.hasMore) return;
      s.loadingMore = true;
      pending = Promise.resolve().then(finish);
      await pending;
    },
    idle: async () => {
      if (pending) await pending;
    },
    now: () => (clock += 10),
  };
  return { deps, s, calls: () => loadMoreCalls };
}

describe("loadAllPages", () => {
  test("loads every page and reports a complete result", async () => {
    const { deps } = fakeStore(1000, 100);
    const r = await loadAllPages(deps);
    expect(r).toMatchObject({ rows: 1000, expected: 1000, pages: 9, complete: true });
  });

  test("waits for a page already in flight instead of spinning through no-op calls", async () => {
    const { deps, calls } = fakeStore(1000, 100, { inflightAtStart: true });
    const r = await loadAllPages(deps);
    expect(r.rows).toBe(1000);
    expect(r.complete).toBe(true);
    // The in-flight page is awaited (not counted), so exactly the remaining 8 pages are requested.
    expect(calls()).toBe(8);
    expect(r.pages).toBe(8);
  });

  test("marks the result incomplete when loading stops short of the total", async () => {
    const { deps } = fakeStore(1000, 100, { stopAt: 300 });
    const r = await loadAllPages(deps);
    expect(r.rows).toBe(300);
    expect(r.expected).toBe(1000);
    expect(r.complete).toBe(false);
  });

  test("gives up after repeated rounds without progress", async () => {
    const s: LoadAllState = { hasMore: true, nextCursor: "c", loading: false, loadingMore: false, loaded: 100, total: 1000 };
    let calls = 0;
    const r = await loadAllPages({
      state: () => ({ ...s }),
      loadMore: async () => {
        calls++;
      },
      idle: async () => {},
      now: () => 0,
    });
    expect(calls).toBe(3);
    expect(r.complete).toBe(false);
    expect(r.pages).toBe(0);
  });
});

describe("sampleIncomplete", () => {
  test("a window that sees fewer rows than expected is flagged even after a complete load", () => {
    expect(sampleIncomplete(10000, 10000)).toBeUndefined();
    expect(sampleIncomplete(9550, 10000)).toBe(true);
  });
});

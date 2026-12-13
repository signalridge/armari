/**
 * Test-only performance probe (spec §13.1). It is never imported statically: main.ts loads it
 * with a dynamic import only when the page URL carries `?armari_perf=<scenario>`, which the
 * desktop shell sets only when ARMARI_PERF_TRACE is defined. Every measurement is appended to
 * that trace file through the `PerfProbe.Report` binding.
 *
 * Scenarios (comma separated): `start` (interactive marker only), `scroll`, `ops`, `all`.
 */
import { call } from "mygo-runtime";
import {
  libraryStore,
  loadLibrary,
  setSearchQuery,
  setSelection,
  setSort,
  setViewMode,
} from "../features/library/state";
import { quantile } from "../features/reader/engine/perf";
import { loadAllPages, sampleIncomplete, type LoadAllResult } from "./perfLoadAll";
type LibrarySortKey = Parameters<typeof setSort>[0];

type LibraryViewMode = "list" | "table";

async function report(
  step: string,
  value: number,
  detail?: unknown,
): Promise<void> {
  try {
    await call("PerfProbe.Report", {
      step,
      value,
      detail:
        detail === undefined
          ? ""
          : typeof detail === "string"
            ? detail
            : JSON.stringify(detail),
    });
  } catch (err) {
    console.warn("[perf] report failed", err);
  }
}

const frame = (): Promise<number> =>
  new Promise((resolve) => requestAnimationFrame(resolve));
const sleep = (ms: number): Promise<void> =>
  new Promise((resolve) => setTimeout(resolve, ms));

function summarize(intervals: number[]): Record<string, number> {
  const sorted = [...intervals].sort((a, b) => a - b);
  return {
    frames: sorted.length,
    p50: quantile(sorted, 0.5, 2) ?? 0,
    p95: quantile(sorted, 0.95, 2) ?? 0,
    p99: quantile(sorted, 0.99, 2) ?? 0,
    max: Math.round((sorted.at(-1) ?? 0) * 100) / 100,
    over16_7: sorted.filter((ms) => ms > 16.8).length,
    over33: sorted.filter((ms) => ms > 33.4).length,
  };
}

function scroller(): HTMLElement {
  const el = document.querySelector<HTMLElement>("[data-library-scroll]");
  if (!el) throw new Error("perf: no library scroll container");
  return el;
}

/** Resolves once the library store has finished loading and two frames have painted the result. */
async function settled(): Promise<void> {
  if (libraryStore.get().loading || libraryStore.get().loadingMore) {
    await new Promise<void>((resolve) => {
      const off = libraryStore.subscribe((s) => {
        if (!s.loading && !s.loadingMore) {
          off();
          resolve();
        }
      });
    });
  }
  await frame();
  await frame();
}

async function timed(
  step: string,
  detail: string,
  fn: () => void,
): Promise<number> {
  const t0 = performance.now();
  fn();
  await settled();
  const ms = Math.round((performance.now() - t0) * 10) / 10;
  const s = libraryStore.get();
  await report(step, ms, {
    detail,
    backendMs: s.query.trim() ? s.searchLatencyMs : undefined,
    rows: s.query.trim() ? s.searchTotal : s.total,
  });
  return ms;
}

/** Scrolls `px` per frame for `frames` frames and returns the frame-interval list. */
async function scrollFrames(px: number, frames: number): Promise<number[]> {
  const el = scroller();
  const intervals: number[] = [];
  let prev = await frame();
  for (let i = 0; i < frames; i++) {
    el.scrollTop += px;
    const t = await frame();
    intervals.push(t - prev);
    prev = t;
  }
  return intervals;
}

async function loadAll(): Promise<LoadAllResult> {
  return loadAllPages({
    state: () => {
      const s = libraryStore.get();
      return {
        hasMore: s.hasMore,
        nextCursor: s.nextCursor,
        loading: s.loading,
        loadingMore: s.loadingMore,
        loaded: s.items.length,
        total: s.total ?? s.items.length,
      };
    },
    loadMore: () => loadLibrary(false),
    idle: settled,
    now: () => performance.now(),
  });
}

async function scrollScenario(mode: LibraryViewMode): Promise<void> {
  setViewMode(mode);
  setSelection({ kind: "bucket", bucket: "all" });
  setSearchQuery("");
  await settled();
  await sleep(500);
  const px = 160;
  // Continuous scroll from the top while cursor pages are fetched on demand.
  scroller().scrollTop = 0;
  await frame();
  const paged = await scrollFrames(px, 700);
  await report(`scroll_${mode}_paged`, summarize(paged).p95!, {
    ...summarize(paged),
    loaded: libraryStore.get().items.length,
  });
  const all = await loadAll();
  // A short load must not pass for a full-list measurement: every record below is tagged.
  const incomplete = all.complete ? undefined : true;
  await report(`loadall_${mode}`, all.ms, {
    pages: all.pages,
    rows: all.rows,
    expected: all.expected,
    incomplete,
  });
  // Scroll over the fully loaded list at three depths.
  for (const frac of [0, 0.45, 0.9]) {
    const el = scroller();
    el.scrollTop = Math.floor(frac * (el.scrollHeight - el.clientHeight));
    for (let i = 0; i < 15; i++) await frame();
    const iv = await scrollFrames(px, 300);
    // Rows are re-counted per window: a list that shrank after loading is not a full sample.
    const rows = libraryStore.get().items.length;
    await report(
      `scroll_${mode}_full_${Math.round(frac * 100)}`,
      summarize(iv).p95!,
      {
        ...summarize(iv),
        rows,
        expected: all.expected,
        incomplete: incomplete ?? sampleIncomplete(rows, all.expected),
      },
    );
  }
}

async function opsScenario(): Promise<void> {
  setViewMode("list");
  setSearchQuery("");
  setSelection({ kind: "bucket", bucket: "all" });
  await settled();
  await sleep(500);
  const sorts: LibrarySortKey[] = [
    "titleAsc",
    "yearDesc",
    "ratingDesc",
    "addedAsc",
    "titleDesc",
    "addedDesc",
  ];
  for (let rep = 0; rep < 3; rep++) {
    for (const key of sorts) {
      await timed("op_sort", key, () => setSort(key));
    }
  }
  const lib = libraryStore.get();
  const tag = lib.tags[0]?.name;
  const col = lib.collections[0]?.id;
  for (let rep = 0; rep < 3; rep++) {
    if (tag) {
      await timed("op_filter_tag", tag, () =>
        setSelection({ kind: "tag", tagName: tag }),
      );
    }
    if (col) {
      await timed("op_filter_collection", col, () =>
        setSelection({ kind: "collection", collectionId: col }),
      );
    }
    await timed("op_filter_unread", "unread", () =>
      setSelection({ kind: "bucket", bucket: "unread" }),
    );
    await timed("op_filter_all", "all", () =>
      setSelection({ kind: "bucket", bucket: "all" }),
    );
  }
  for (let rep = 0; rep < 3; rep++) {
    for (const q of [
      "retrieval",
      "synthetic study 5000",
      "rating:>=4 has:pdf",
      "year:2020 retrieval",
      "Smith77",
    ]) {
      await timed("op_search", q, () => setSearchQuery(q));
    }
    await timed("op_search_clear", "", () => setSearchQuery(""));
  }
}

/** Entry point called by main.ts. */
export async function startPerfProbe(scenarioParam: string): Promise<void> {
  const scenarios = new Set(
    scenarioParam
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean),
  );
  const all = scenarios.has("all");
  // Interactive: the first library rows are in the DOM and one more frame has painted them.
  await new Promise<void>((resolve) => {
    const ready = () => {
      const s = libraryStore.get();
      return (
        !s.loading &&
        s.items.length > 0 &&
        document.querySelector("[data-library-scroll] [data-paper-id]") !== null
      );
    };
    const check = () => {
      if (ready()) {
        resolve();
        return true;
      }
      return false;
    };
    if (check()) return;
    const mo = new MutationObserver(() => {
      if (check()) mo.disconnect();
    });
    mo.observe(document.body, { childList: true, subtree: true });
  });
  await frame();
  await frame();
  const paints = Object.fromEntries(
    performance
      .getEntriesByType("paint")
      .map((e) => [e.name, Math.round(e.startTime)]),
  );
  await report("interactive", Math.round(performance.now()), {
    paints,
    epochMs: Date.now(),
  });
  if (scenarios.has("heap")) {
    await sleep(20000);
    await report("heap_profile", 0);
  }
  if (scenarios.has("scroll") || all) {
    await sleep(1500);
    // Reference: frame intervals of an idle page, i.e. the display/rAF quantisation floor.
    const idle: number[] = [];
    let prevIdle = await frame();
    for (let i = 0; i < 300; i++) {
      const t = await frame();
      idle.push(t - prevIdle);
      prevIdle = t;
    }
    await report("frames_idle_baseline", summarize(idle).p95!, summarize(idle));
    await scrollScenario("list");
    await scrollScenario("table");
    setViewMode("list");
  }
  if (scenarios.has("ops") || all) {
    await sleep(1000);
    await opsScenario();
  }
  if (scenarios.has("scroll") || scenarios.has("ops") || all) {
    await report("done", 0);
  }
}

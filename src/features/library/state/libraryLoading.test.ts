import { describe, expect, test } from "bun:test";
import { setOpClientForTests } from "../../../api/client";
import { OpClientError } from "../../../api/ops.gen";
import { appStore } from "../../../shell/app";
import { installLibraryTestReset, makePaperSummary, makeFakeOpClient } from "./library.testkit";
import {
  COMFORTABLE_ROW_HEIGHT,
  getLibraryScrollTop,
  libraryStore,
  loadLibrary,
  loadPaperDetail,
  MAX_PAGE_LIMIT,
  refreshLibraryOnEvent,
  registerLibraryScrollContainer,
  resolveTagColor,
  scrollRowIntoView,
  selectPaper,
  setViewMode,
  TABLE_HEADER_HEIGHT,
  TABLE_ROW_HEIGHT,
} from "./library";

installLibraryTestReset();

describe("library loading", () => {
  test("handles 10,000 rows: enforces 200 page cap, preserves changedIds across coalesced events, resets list/table swap scroll, and offsets table header", async () => {
    const allRows = Array.from({ length: 10000 }, (_, i) =>
      makePaperSummary(`p${String(i).padStart(5, "0")}`),
    );
    const listScrollEl = { scrollTop: 0, clientHeight: 680 } as unknown as HTMLElement;
    const tableScrollEl = { scrollTop: 0, clientHeight: 400 } as unknown as HTMLElement;
    registerLibraryScrollContainer(listScrollEl);

    let listCalls = 0;
    let detailCalls = 0;
    const requestedLimits: number[] = [];
    let releaseFirstReload: () => void = () => {};
    let blockNextListCall = false;

    setOpClientForTests(
      makeFakeOpClient({
        paperCounts: async () => ({ all: 10000, recent: 100, flagged: 0, unread: 5000, needsReview: 12, mcpAdded: 0, trash: 0 }),
        paperList: async (input) => {
          listCalls += 1;
          const limit = input.page?.limit ?? 50;
          if (limit > MAX_PAGE_LIMIT) {
            throw new Error(`page.limit ${limit} exceeds MaxPageLimit ${MAX_PAGE_LIMIT}`);
          }
          requestedLimits.push(limit);
          if (blockNextListCall) {
            blockNextListCall = false;
            await new Promise<void>((resolve) => {
              releaseFirstReload = resolve;
            });
          }
          const start = input.page?.cursor ? Number.parseInt(input.page.cursor, 10) : 0;
          const slice = allRows.slice(start, start + limit);
          const end = start + slice.length;
          return {
            data: slice,
            nextCursor: end < allRows.length ? String(end) : undefined,
            total: allRows.length,
          };
        },
        paperGet: async ({ selector }) => {
          detailCalls += 1;
          const id = "id" in selector ? selector.id : "p00000";
          return {
            ...makePaperSummary(id),
            abstract: "Abstract",
            attachments: [],
            notes: [],
            hasFulltext: false,
          };
        },
      }),
    );

    await loadLibrary(true);
    await Promise.resolve();
    expect(libraryStore.get().items).toHaveLength(50);
    expect(libraryStore.get().allTotal).toBe(10000);
    expect(libraryStore.get().unreadCount).toBe(5000);

    // Load past 200 rows (> Go MaxPageLimit) and step keyboard selection.
    for (let i = 0; i < 4; i++) {
      await loadLibrary(false);
    }
    expect(libraryStore.get().items.length).toBeGreaterThanOrEqual(250);

    selectPaper("p00210");
    await Promise.resolve();
    listScrollEl.scrollTop = 210 * COMFORTABLE_ROW_HEIGHT;
    const savedScroll = listScrollEl.scrollTop;
    const callsBeforeBurst = listCalls;
    const detailsBeforeBurst = detailCalls;

    // First event starts reload (blocked while concurrent loadMore + event 2 + event 3 arrive).
    blockNextListCall = true;
    const p1 = refreshLibraryOnEvent(["p09999"]);
    await Promise.resolve();
    // Concurrent loadLibrary(false) must NOT cancel the in-flight reload!
    const pMore = loadLibrary(false);
    // Coalesced events: event 2 touches selected p00210; event 3 touches unrelated p09997.
    const p2 = refreshLibraryOnEvent(["p00210"]);
    const p3 = refreshLibraryOnEvent(["p09997"]);
    releaseFirstReload();
    await Promise.all([p1, pMore, p2, p3]);

    // Loaded >=250 rows reloaded in chunks <= 200, selection & scroll preserved, AND detail reloaded because p00210 was in coalesced set!
    expect(libraryStore.get().items.length).toBeGreaterThanOrEqual(250);
    expect(requestedLimits.every((l) => l <= MAX_PAGE_LIMIT)).toBe(true);
    expect(libraryStore.get().selectedPaperId).toBe("p00210");
    expect(listScrollEl.scrollTop).toBe(savedScroll);
    expect(listCalls - callsBeforeBurst).toBeLessThanOrEqual(5);
    expect(detailCalls).toBeGreaterThan(detailsBeforeBurst);

    // Switching list -> table resets getLibraryScrollTop() synchronously BEFORE tableScrollEl registers (Fix B).
    setViewMode("table");
    expect(getLibraryScrollTop()).toBe(0);
    registerLibraryScrollContainer(tableScrollEl);
    expect(tableScrollEl.scrollTop).toBe(0);

    // Table scrollRowIntoView keeps TABLE_HEADER_HEIGHT (33px) clear when stepping upward (Fix C).
    tableScrollEl.scrollTop = 300;
    scrollRowIntoView(7); // row 7 top = 33 + 7*36 = 285 < 300 + 33 -> scrolls up to 252 (not 252 occluded)
    expect(tableScrollEl.scrollTop).toBe(7 * TABLE_ROW_HEIGHT);

    // Table scrollRowIntoView accounts for header height when stepping down past clientHeight (400px).
    tableScrollEl.scrollTop = 0;
    scrollRowIntoView(10); // bottom = 33 + 11*36 = 429 > 400 -> scrollTop = 29
    expect(tableScrollEl.scrollTop).toBe(TABLE_HEADER_HEIGHT + 11 * TABLE_ROW_HEIGHT - 400);
  });

  test("refreshLibraryOnEvent patches rows only where an edit cannot move or remove them", async () => {
    const rows = new Map(["a", "b", "c"].map((id) => [id, makePaperSummary(id)]));
    const scopes: unknown[] = [];
    setOpClientForTests(
      makeFakeOpClient({
        paperList: async (input) => {
          scopes.push(input.scope);
          const scope = input.scope as { ids?: string[]; filter?: string };
          let data = [...rows.values()];
          if (scope.ids) data = data.filter((p) => scope.ids!.includes(p.id));
          if (scope.filter === "is:unread") data = data.filter((p) => p.readStatus === "unread");
          return { data, total: data.length };
        },
      }),
    );
    const ids = () => libraryStore.get().items.map((p) => p.id);

    await loadLibrary(true);
    scopes.length = 0;
    rows.set("b", makePaperSummary("b", { title: "Edited" }));
    await refreshLibraryOnEvent(["b"]);
    expect(scopes[0]).toEqual({ ids: ["b"] });
    expect(scopes).toHaveLength(1);
    expect(libraryStore.get().items[1]?.title).toBe("Edited");

    // A deleted row leaves the list and the total.
    rows.delete("c");
    await refreshLibraryOnEvent(["c"]);
    expect(ids()).toEqual(["a", "b"]);
    expect(libraryStore.get().total).toBe(2);

    // A new paper appears with a correct total.
    rows.set("d", makePaperSummary("d"));
    await refreshLibraryOnEvent(["d"]);
    expect(ids()).toEqual(["a", "b", "d"]);
    expect(libraryStore.get().total).toBe(3);

    // A read paper leaves the Unread view.
    libraryStore.update((s) => ({ ...s, selection: { kind: "bucket", bucket: "unread" } }));
    await loadLibrary(true);
    rows.set("a", makePaperSummary("a", { readStatus: "read" }));
    await refreshLibraryOnEvent(["a"]);
    expect(ids()).toEqual(["b", "d"]);
  });

  test("keeps unavailable sidebar metadata empty/null (never page-derived) and validates tag colors", async () => {
    setOpClientForTests(
      makeFakeOpClient({
        paperList: async () => ({
          data: [makePaperSummary("p1"), makePaperSummary("p2")],
          total: 2,
        }),
        paperCounts: async () => {
          throw new OpClientError({ code: "unavailable", message: "offline", retryable: false });
        },
        collectionList: async () => {
          throw new OpClientError({ code: "unavailable", message: "offline", retryable: false });
        },
        tagList: async () => {
          throw new OpClientError({ code: "unavailable", message: "offline", retryable: false });
        },
      }),
    );

    await loadLibrary(true);
    await Promise.resolve();
    expect(libraryStore.get().unreadCount).toBeNull();
    expect(libraryStore.get().collections).toEqual([]);
    expect(libraryStore.get().tags).toEqual([]);
    expect(libraryStore.get().smartFilters).toEqual([]);
    expect(resolveTagColor("accent", 2)).toBe("var(--tag-3)");
    expect(resolveTagColor("#6E1F36", 0)).toBe("#6E1F36");
  });

  test("clears stale detailPaper on selection change / paper.get error", async () => {
    setOpClientForTests(
      makeFakeOpClient({
        paperGet: async ({ selector }) => {
          const id = "id" in selector ? selector.id : "";
          if (id === "p2") {
            throw new OpClientError({ code: "internal", message: "read failed", retryable: true });
          }
          return {
            ...makePaperSummary("p1"),
            abstract: "Paper 1",
            attachments: [],
            notes: [],
            hasFulltext: false,
          };
        },
      }),
    );

    await loadPaperDetail("p1");
    expect(libraryStore.get().detailPaper?.id).toBe("p1");

    await loadPaperDetail("p2");
    expect(libraryStore.get().detailPaper).toBeNull();
    expect(libraryStore.get().detailError).toContain("read failed");
  });

  test("triggers schemaMismatch blocking overlay on schema mismatch error", async () => {
    setOpClientForTests(
      makeFakeOpClient({
        paperList: async () => {
          throw new OpClientError({
            code: "schemaMismatch",
            message: "schema mismatch",
            retryable: false,
          });
        },
      }),
    );
    await loadLibrary(true);
    expect(appStore.get().blockingError?.code).toBe("schemaMismatch");
  });

  test("scrollRowIntoView uses SEARCH_ROW_HEIGHT (108px) when search query is active", () => {
    const scrollEl = { scrollTop: 0, clientHeight: 400 } as unknown as HTMLElement;
    registerLibraryScrollContainer(scrollEl);
    libraryStore.update((s) => ({ ...s, query: "transformer", viewMode: "table" }));
    scrollRowIntoView(5); // bottom = 6 * 108 = 648 > 400 -> scrollTop = 248
    expect(scrollEl.scrollTop).toBe(6 * 108 - 400);
  });
});

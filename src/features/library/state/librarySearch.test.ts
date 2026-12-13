import { describe, expect, test } from "bun:test";
import { setOpClientForTests } from "../../../api/client";
import { installLibraryTestReset, makePaperSummary, makeFakeOpClient } from "./library.testkit";
import {
  libraryStore,
  loadLibrary,
  MAX_PAGE_LIMIT,
  refreshLibraryOnEvent,
  setSearchGrouping,
  setSearchQuery,
  setSelection,
  toggleSortByColumn,
} from "./library";

installLibraryTestReset();

describe("library search", () => {
  test("runs paper.search and passage.search by grouping and toggles sort", async () => {
    let paperCalls = 0;
    let passageCalls = 0;
    const scopes: unknown[] = [];
    setOpClientForTests(
      makeFakeOpClient({
        paperList: async (input) => {
          scopes.push(input.scope);
          return { data: [], total: 0 };
        },
        paperSearch: async (input) => {
          paperCalls += 1;
          return {
            data: [{ paperId: "p-hit", title: `Matched ${input.query}`, authors: ["Dara Bahri"], score: 0.9 }],
            total: 1,
          };
        },
        passageSearch: async (input) => {
          passageCalls += 1;
          return {
            data: [{ hitId: "h-1", chunkId: 10, paperId: "p-hit", title: `Passage ${input.query}`, text: "text", score: 0.95 }],
            totalCandidates: 1,
            totalTokens: 10,
          };
        },
      }),
    );

    setSearchGrouping("paper");
    setSearchQuery("tabular");
    await new Promise((r) => setTimeout(r, 10));
    expect(paperCalls).toBe(1);
    expect(libraryStore.get().searchHits).toHaveLength(1);

    setSearchGrouping("passage");
    await new Promise((r) => setTimeout(r, 10));
    expect(passageCalls).toBe(1);
    expect(libraryStore.get().passageHits).toHaveLength(1);

    setSearchQuery("");
    setSelection({ kind: "collection", collectionId: "col-9" });
    await Promise.resolve();
    expect(scopes.at(-1)).toEqual({ collection: { id: "col-9" }, recursive: true });

    const yearCol = libraryStore.get().columns.find((c) => c.key === "year")!;
    toggleSortByColumn(yearCol);
    expect(libraryStore.get().sort).toBe("yearDesc");
  });

  test("refreshLibraryOnEvent preserves >200 search hits with 200-cap paging in paper & passage modes", async () => {
    const allPaperHits = Array.from({ length: 240 }, (_, i) => ({
      paperId: `sp-${i}`,
      title: `Search ${i}`,
      authors: ["Dara Bahri"],
      score: 0.9,
    }));
    const searchLimits: number[] = [];
    const passageLimits: number[] = [];
    const allPassageHits = Array.from({ length: 230 }, (_, i) => ({
      hitId: `ph-${i}`,
      chunkId: i,
      paperId: `pp-${i}`,
      title: `Passage ${i}`,
      text: "text",
      score: 0.9,
    }));
    setOpClientForTests(
      makeFakeOpClient({
        paperSearch: async (input) => {
          const limit = input.page?.limit ?? 50;
          if (limit > MAX_PAGE_LIMIT) {
            throw new Error(`search page.limit ${limit} exceeds 200`);
          }
          searchLimits.push(limit);
          const start = input.page?.cursor ? Number.parseInt(input.page.cursor, 10) : 0;
          const slice = allPaperHits.slice(start, start + limit);
          const end = start + slice.length;
          return {
            data: slice,
            nextCursor: end < allPaperHits.length ? String(end) : undefined,
            total: allPaperHits.length,
          };
        },
        passageSearch: async (input) => {
          const limit = input.page?.limit ?? 50;
          if (limit > MAX_PAGE_LIMIT) {
            throw new Error(`passage page.limit ${limit} exceeds 200`);
          }
          passageLimits.push(limit);
          const start = input.page?.cursor ? Number.parseInt(input.page.cursor, 10) : 0;
          const slice = allPassageHits.slice(start, start + limit);
          const end = start + slice.length;
          return {
            data: slice,
            nextCursor: end < allPassageHits.length ? String(end) : undefined,
            totalCandidates: allPassageHits.length,
            totalTokens: allPassageHits.length * 10,
          };
        },
        paperGet: async ({ selector }) => ({
          ...makePaperSummary("id" in selector ? selector.id : "sp-0"),
          abstract: "Updated abstract",
          attachments: [],
          notes: [],
          hasFulltext: false,
        }),
      }),
    );

    setSearchGrouping("paper");
    setSearchQuery("tabular");
    await new Promise((r) => setTimeout(r, 10));
    for (let i = 0; i < 4; i++) {
      await loadLibrary(false);
    }
    expect(libraryStore.get().searchHits.length).toBe(240);

    await refreshLibraryOnEvent(["sp-0"]);
    expect(libraryStore.get().searchHits.length).toBe(240);
    expect(searchLimits.every((l) => l <= MAX_PAGE_LIMIT)).toBe(true);
    expect(libraryStore.get().detailPaper?.abstract).toBe("Updated abstract");

    setSearchGrouping("passage");
    await new Promise((r) => setTimeout(r, 10));
    for (let i = 0; i < 4; i++) {
      await loadLibrary(false);
    }
    expect(libraryStore.get().passageHits.length).toBe(230);
    await refreshLibraryOnEvent(["pp-0"]);
    expect(libraryStore.get().passageHits.length).toBe(230);
    expect(passageLimits.every((l) => l <= MAX_PAGE_LIMIT)).toBe(true);
  });
});

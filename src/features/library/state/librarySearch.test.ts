import { describe, expect, test } from "bun:test";
import { setOpClientForTests } from "../../../api/client";
import { installLibraryTestReset, makePaperSummary, makeFakeOpClient } from "./library.testkit";
import {
  libraryStore,
  loadLibrary,
  MAX_PAGE_LIMIT,
  refreshLibraryOnEvent,
  setSearchQuery,
  setSelection,
  toggleSortByColumn,
} from "./library";

installLibraryTestReset();

describe("library search", () => {
  test("runs paper.search with snippets and toggles sort", async () => {
    let paperCalls = 0;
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
            data: [
              {
                paperId: "p-hit",
                title: `Matched ${input.query}`,
                authors: ["Dara Bahri"],
                score: 0.9,
                snippets: [{ hitId: "h-1", sectionId: "s0001", text: "text" }],
              },
            ],
            total: 1,
          };
        },
      }),
    );

    setSearchQuery("tabular");
    await new Promise((r) => setTimeout(r, 10));
    expect(paperCalls).toBe(1);
    expect(libraryStore.get().searchHits).toHaveLength(1);
    expect(libraryStore.get().searchHits[0]?.snippets).toHaveLength(1);

    setSearchQuery("");
    setSelection({ kind: "collection", collectionId: "col-9" });
    await Promise.resolve();
    expect(scopes.at(-1)).toEqual({ collection: { id: "col-9" }, recursive: true });

    const yearCol = libraryStore.get().columns.find((c) => c.key === "year")!;
    toggleSortByColumn(yearCol);
    expect(libraryStore.get().sort).toBe("yearDesc");
  });

  test("refreshLibraryOnEvent preserves >200 search hits with 200-cap paging", async () => {
    const allPaperHits = Array.from({ length: 240 }, (_, i) => ({
      paperId: `sp-${i}`,
      title: `Search ${i}`,
      authors: ["Dara Bahri"],
      score: 0.9,
    }));
    const searchLimits: number[] = [];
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
        paperGet: async ({ selector }) => ({
          ...makePaperSummary("id" in selector ? selector.id : "sp-0"),
          abstract: "Updated abstract",
          attachments: [],
          notes: [],
          hasFulltext: false,
        }),
      }),
    );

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
  });
});

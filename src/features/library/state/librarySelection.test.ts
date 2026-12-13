import { describe, expect, test } from "bun:test";
import { setOpClientForTests } from "../../../api/client";
import { installLibraryTestReset, makePaperSummary, makeFakeOpClient } from "./library.testkit";
import {
  clearMultiSelect,
  libraryStore,
  selectAllVisiblePapers,
  selectPaperRange,
  setSearchGrouping,
  setSearchQuery,
  setSelection,
  togglePaperMultiSelect,
} from "./library";

installLibraryTestReset();

describe("library selection", () => {
  test("smartFilter selection passes smartFilterId to paper.list and search ops so parent inheritance applies", async () => {
    const listReqs: Array<{ smartFilterId?: string; scope?: unknown }> = [];
    const paperSearchReqs: Array<{ smartFilterId?: string; scope?: unknown; query: string }> = [];
    const passageSearchReqs: Array<{ smartFilterId?: string; scope?: unknown; query: string }> = [];

    setOpClientForTests(
      makeFakeOpClient({
        paperList: async (req) => {
          listReqs.push({ smartFilterId: req.smartFilterId, scope: req.scope });
          return { data: [], total: 0 };
        },
        paperSearch: async (req) => {
          paperSearchReqs.push({ smartFilterId: req.smartFilterId, scope: req.scope, query: req.query });
          return { data: [], total: 0 };
        },
        passageSearch: async (req) => {
          passageSearchReqs.push({ smartFilterId: req.smartFilterId, scope: req.scope, query: req.query });
          return { data: [], totalCandidates: 0, totalTokens: 0 };
        },
      }),
    );

    setSearchGrouping("paper");
    setSelection({ kind: "smartFilter", filterId: "sf-child", name: "Recent AI", query: "year:>=2022" });
    await new Promise((r) => setTimeout(r, 10));
    expect(listReqs.length).toBe(1);
    expect(listReqs[0]?.smartFilterId).toBe("sf-child");
    expect(listReqs[0]?.scope).toEqual({ all: true });

    setSearchQuery("attention");
    await new Promise((r) => setTimeout(r, 10));
    expect(paperSearchReqs.length).toBe(1);
    expect(paperSearchReqs[0]?.smartFilterId).toBe("sf-child");
    expect(paperSearchReqs[0]?.scope).toEqual({ all: true });

    setSearchGrouping("passage");
    await new Promise((r) => setTimeout(r, 10));
    expect(passageSearchReqs.length).toBe(1);
    expect(passageSearchReqs[0]?.smartFilterId).toBe("sf-child");
    expect(passageSearchReqs[0]?.scope).toEqual({ all: true });
  });

  test("routes smartFilter to smartFilterId for list and search ops; reads mcpAdded count cleanly", async () => {
    const listCalls: Array<{ scope?: unknown; smartFilterId?: string }> = [];
    const searchCalls: Array<{ query: string; scope?: unknown; smartFilterId?: string }> = [];
    const passageCalls: Array<{ query: string; scope?: unknown; smartFilterId?: string }> = [];

    setOpClientForTests(
      makeFakeOpClient({
        smartFilterList: async () => ({
          items: [
            { id: "sf-1", name: "Parent", query: "tag:llm OR tag:agents", position: 0, revision: 1 },
            { id: "sf-2", parentId: "sf-1", name: "Child", query: "year>=2024", position: 0, revision: 1 },
          ],
        }),
        paperCounts: async () => ({ all: 10, recent: 2, flagged: 1, unread: 3, needsReview: 0, mcpAdded: 4, trash: 1 }),
        paperList: async (input) => {
          listCalls.push({ scope: input.scope, smartFilterId: input.smartFilterId });
          return { data: [makePaperSummary("p1")], total: 1 };
        },
        paperSearch: async (input) => {
          searchCalls.push({ query: input.query, scope: input.scope, smartFilterId: input.smartFilterId });
          return { data: [], total: 0 };
        },
        passageSearch: async (input) => {
          passageCalls.push({ query: input.query, scope: input.scope, smartFilterId: input.smartFilterId });
          return { data: [], totalCandidates: 0, totalTokens: 0 };
        },
      }),
    );

    libraryStore.update((s) => ({
      ...s,
      smartFilters: [
        { id: "sf-1", name: "Parent", query: "tag:llm OR tag:agents", position: 0, revision: 1 },
        { id: "sf-2", parentId: "sf-1", name: "Child", query: "year>=2024", position: 0, revision: 1 },
      ],
    }));

    setSelection({ kind: "smartFilter", filterId: "sf-2", name: "Child", query: "year>=2024" });
    await new Promise((r) => setTimeout(r, 10));
    expect(listCalls.at(-1)).toEqual({ scope: { all: true }, smartFilterId: "sf-2" });

    setSearchGrouping("paper");
    setSearchQuery("attention");
    await new Promise((r) => setTimeout(r, 10));
    expect(searchCalls.at(-1)).toEqual({
      query: "attention",
      scope: { all: true },
      smartFilterId: "sf-2",
    });

    setSearchGrouping("passage");
    await new Promise((r) => setTimeout(r, 10));
    expect(passageCalls.at(-1)).toEqual({
      query: "attention",
      scope: { all: true },
      smartFilterId: "sf-2",
    });

    // Reset query and test mcp_added uses origin:mcp and reads mcpAdded count without unsupported shim
    libraryStore.update((s) => ({ ...s, query: "" }));
    setSelection({ kind: "bucket", bucket: "mcp_added" });
    await new Promise((r) => setTimeout(r, 10));
    expect(listCalls.at(-1)?.scope).toEqual({ filter: "origin:mcp" });
    expect(libraryStore.get().mcpAddedCount).toBe(4);
  });

  test("manages multi-select toggle, shift-range, select-all, clear, and resets on selection change", async () => {
    const items = ["p1", "p2", "p3", "p4"].map((id) => makePaperSummary(id));
    setOpClientForTests(
      makeFakeOpClient({
        paperList: async () => ({ data: items, total: 4 }),
      }),
    );
    libraryStore.update((s) => ({ ...s, items }));

    togglePaperMultiSelect("p1");
    expect(libraryStore.get().selectedPaperIds).toEqual(["p1"]);
    expect(libraryStore.get().multiSelectMode).toBe(true);

    selectPaperRange("p3");
    expect(libraryStore.get().selectedPaperIds).toEqual(["p1", "p2", "p3"]);

    selectAllVisiblePapers();
    expect(libraryStore.get().selectedPaperIds).toEqual(["p1", "p2", "p3", "p4"]);

    clearMultiSelect();
    expect(libraryStore.get().selectedPaperIds).toEqual(["p3"]);
    expect(libraryStore.get().multiSelectMode).toBe(false);

    togglePaperMultiSelect("p2");
    expect(libraryStore.get().selectedPaperIds).toEqual(["p3", "p2"]);
    setSelection({ kind: "bucket", bucket: "unread" });
    expect(libraryStore.get().selectedPaperIds).toEqual([]);
    expect(libraryStore.get().multiSelectMode).toBe(false);
  });
});

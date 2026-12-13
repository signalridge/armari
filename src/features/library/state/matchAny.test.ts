import { afterEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import { libraryStore, matchAnySearch, runSearch, setSearchQuery } from "./library";

const initial = libraryStore.get();

afterEach(() => {
  resetOpClient();
  libraryStore.set(initial);
});

function fakeSearch() {
  const calls: Array<{ query: string; matchAny?: boolean }> = [];
  // Selecting the first hit loads its detail; any op other than the ones under test answers empty.
  const anyOp = (target: object, fallback: () => unknown): object =>
    new Proxy(target, { get: (t, k) => (t as Record<string | symbol, unknown>)[k] ?? fallback() });
  const answerEmpty = () => async () => ({ items: [] });
  setOpClientForTests(anyOp({
    paper: anyOp({
      search: async (req: { query: string; matchAny?: boolean }) => {
        calls.push({ query: req.query, matchAny: req.matchAny });
        return req.matchAny
          ? { data: [{ paperId: "p1", title: "BERT", authors: [], score: 1, matchedTerms: ["BERT"] }], total: 1 }
          : { data: [], total: 0, matchAnyTerms: ["BERT", "photosynthesis"] };
      },
      list: async () => ({ data: [], total: 0 }),
      counts: async () => ({ all: 0, recent: 0, flagged: 0, unread: 0, needsReview: 0, mcpAdded: 0, trash: 0 }),
      get: async () => ({}),
    }, answerEmpty),
  }, () => anyOp({}, answerEmpty)) as never);
  return calls;
}

describe("match any word", () => {
  test("an empty plain search offers it, choosing it reruns with matchAny, a new query resets it", async () => {
    const calls = fakeSearch();
    libraryStore.update((s) => ({ ...s, query: "BERT photosynthesis" }));
    await runSearch(true);
    expect(libraryStore.get().searchMatchAnyTerms).toEqual(["BERT", "photosynthesis"]);
    expect(calls).toEqual([{ query: "BERT photosynthesis", matchAny: undefined }]);

    await matchAnySearch();
    expect(calls[1]).toEqual({ query: "BERT photosynthesis", matchAny: true });
    const s = libraryStore.get();
    expect(s.searchMatchAnyTerms).toEqual([]);
    expect(s.searchHits.map((h) => h.matchedTerms)).toEqual([["BERT"]]);

    setSearchQuery("BERT GPT");
    await Promise.resolve();
    expect(libraryStore.get().searchMatchAny).toBe(false);
  });
});

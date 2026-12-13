import { describe, expect, test } from "bun:test";
import { setOpClientForTests } from "../../../api/client";
import { installLibraryTestReset, makePaperSummary, makeFakeOpClient } from "./library.testkit";
import {
  batchRefreshMetadata,
  batchUpdatePaperAttributes,
  commitEmptyTrash,
  commitPurgePapers,
  commitRestorePapers,
  commitSoftDeletePapers,
  libraryStore,
  previewEmptyTrash,
  previewPurgePapers,
  previewSoftDeletePapers,
  setSearchQuery,
  setSelection,
  togglePaperMultiSelect,
} from "./library";

installLibraryTestReset();

describe("library trash", () => {
  test("executes Trash delete/restore/purge/empty and batch refresh/attributes with planToken & expectedRevision", async () => {
    const opsLog: string[] = [];
    const items = [
      makePaperSummary("p1", { revision: 2 }),
      makePaperSummary("p2", { revision: 5 }),
    ];

    setOpClientForTests(
      makeFakeOpClient({
        paperList: async () => ({ data: [makePaperSummary("p1", { revision: 2 })], total: 1 }),
        paperGet: async ({ selector }) => {
          const id = "id" in selector ? selector.id : "p2";
          return {
            ...makePaperSummary(id, { revision: id === "p2" ? 5 : 2 }),
            abstract: "",
            attachments: [],
            notes: [],
            hasFulltext: false,
          };
        },
        paperDelete: async (req) => {
          opsLog.push(`del:dry=${Boolean(req.dryRun)}:tok=${req.planToken ?? ""}`);
          return { deletedIds: ["p1", "p2"], dryRun: Boolean(req.dryRun), planToken: "tok-del" };
        },
        paperRestore: async (req) => {
          opsLog.push(`res:dry=${Boolean(req.dryRun)}:tok=${req.planToken ?? ""}`);
          return {
            restored: req.dryRun ? [] : [{ paper: { ...items[0]!, abstract: "", attachments: [], notes: [], hasFulltext: false }, citationKeyReassigned: true }],
            dryRun: Boolean(req.dryRun),
            planToken: "tok-res",
          };
        },
        paperPurge: async (req) => {
          opsLog.push(`purge:empty=${Boolean(req.emptyTrash)}:id=${req.selector && "id" in req.selector ? req.selector.id : ""}:dry=${Boolean(req.dryRun)}:tok=${req.planToken ?? ""}`);
          return { purgedPaperIds: req.emptyTrash ? ["p1", "p2"] : ["p1"], attachmentPaths: [], dryRun: Boolean(req.dryRun), planToken: req.emptyTrash ? "tok-empty" : "tok-purge" };
        },
        paperRefresh: async (req) => {
          opsLog.push(`refresh:${"ids" in req.scope ? req.scope.ids.join(",") : ""}`);
          return { queuedCount: 2, jobs: [] };
        },
        paperUpdate: async (req) => {
          const id = "id" in req.selector ? req.selector.id : "";
          opsLog.push(`upd:${id}:rev=${req.expectedRevision}:rating=${req.rating}:flagged=${req.flagged}`);
          return { ...makePaperSummary(id), revision: req.expectedRevision + 1, abstract: "", attachments: [], notes: [], hasFulltext: false };
        },
      }),
    );

    libraryStore.update((s) => ({ ...s, items }));

    const delPrev = await previewSoftDeletePapers(["p1", "p2"]);
    expect(delPrev?.planToken).toBe("tok-del");
    expect(await commitSoftDeletePapers(["p1", "p2"], delPrev?.planToken)).toBe(true);

    expect(await commitRestorePapers(["p1"])).toBe(true);

    const purgePrev = await previewPurgePapers(["p1"]);
    expect(purgePrev).toEqual([{ id: "p1", planToken: "tok-purge" }]);
    expect((await commitPurgePapers(purgePrev!)).ok).toBe(true);

    const emptyPrev = await previewEmptyTrash();
    expect(emptyPrev).toEqual({ purgedPaperIds: ["p1", "p2"], planToken: "tok-empty" });
    expect(await commitEmptyTrash(emptyPrev?.planToken)).toBe(true);

    expect(await batchRefreshMetadata(["p1", "p2"])).toBe(2);
    expect(await batchUpdatePaperAttributes(["p1", "p2"], { rating: 4, flagged: true })).toBe(2);

    expect(opsLog).toEqual([
      "del:dry=true:tok=",
      "del:dry=false:tok=tok-del",
      "res:dry=false:tok=",
      "purge:empty=false:id=p1:dry=true:tok=",
      "purge:empty=false:id=p1:dry=false:tok=tok-purge",
      "purge:empty=true:id=:dry=true:tok=",
      "purge:empty=true:id=:dry=false:tok=tok-empty",
      "refresh:p1,p2",
      "upd:p1:rev=2:rating=4:flagged=true",
      "upd:p2:rev=5:rating=4:flagged=true",
    ]);
  });

  test("quotes tricky tag names, routes Trash search via onlyDeleted paper.list, preserves search multi-select, and recovers partial commitPurgePapers retries", async () => {
    const listCalls: Array<{ filter?: string; onlyDeleted?: boolean }> = [];
    let activeSearchCalled = false;
    const purged = new Set<string>();
    let failP2 = true;

    setOpClientForTests(
      makeFakeOpClient({
        paperList: async (input) => {
          listCalls.push({
            filter: input.scope && "filter" in input.scope ? input.scope.filter : undefined,
            onlyDeleted: input.onlyDeleted,
          });
          if (input.onlyDeleted) {
            return { data: [makePaperSummary("p-trash-1", { deletedAt: 1000 }), makePaperSummary("p-trash-2", { deletedAt: 1000 })], total: 2 };
          }
          return { data: [makePaperSummary("p1")], total: 1 };
        },
        paperSearch: async () => {
          activeSearchCalled = true;
          return { data: [{ paperId: "active-1", title: "Active", authors: [], score: 1 }], total: 1 };
        },
        paperPurge: async (req) => {
          const id = req.selector && "id" in req.selector ? req.selector.id : "";
          if (req.dryRun) {
            return { purgedPaperIds: [id], attachmentPaths: [], dryRun: true, planToken: `tok-${id}` };
          }
          if (purged.has(id)) {
            throw new Error(`notFound: ${id}`);
          }
          if (id === "p2" && failP2) {
            failP2 = false;
            throw new Error("busy");
          }
          purged.add(id);
          return { purgedPaperIds: [id], attachmentPaths: [], dryRun: false };
        },
      }),
    );

    // 1. Tag quoting escapes parens, quotes, operators, backslashes
    for (const [tagName, expectedFilter] of [
      ["NLP(2025)", 'tag:"NLP(2025)"'],
      [">=baseline", 'tag:">=baseline"'],
      ['quote"tag', 'tag:"quote\\"tag"'],
    ] as const) {
      setSelection({ kind: "tag", tagName });
      await new Promise((r) => setTimeout(r, 10));
      expect(listCalls.at(-1)?.filter).toBe(expectedFilter);
    }

    // 2. Trash search must route through paper.list({ onlyDeleted: true }), never active paper.search
    setSelection({ kind: "bucket", bucket: "trash" });
    await new Promise((r) => setTimeout(r, 10));
    togglePaperMultiSelect("p-trash-1");
    setSearchQuery("trashed query");
    await new Promise((r) => setTimeout(r, 20));
    expect(activeSearchCalled).toBe(false);
    expect(listCalls.at(-1)).toEqual({ filter: "trashed query", onlyDeleted: true });
    expect(libraryStore.get().searchHits.map((h) => h.paperId)).toEqual(["p-trash-1", "p-trash-2"]);
    // Multi-select preserved across search when IDs remain in results
    expect(libraryStore.get().selectedPaperIds).toEqual(["p-trash-1"]);

    // 3. Partial commitPurgePapers failure returns only failed plans for retry
    const plans = await previewPurgePapers(["p1", "p2"]);
    expect(plans).toHaveLength(2);
    const res1 = await commitPurgePapers(plans!);
    expect(res1.ok).toBe(false);
    expect(res1.purgedCount).toBe(1);
    expect(res1.remaining).toEqual([{ id: "p2", planToken: "tok-p2" }]);

    const res2 = await commitPurgePapers(res1.remaining);
    expect(res2.ok).toBe(true);
    expect(res2.purgedCount).toBe(1);
    expect(res2.remaining).toEqual([]);
  });
});

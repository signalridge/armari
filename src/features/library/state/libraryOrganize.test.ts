import { describe, expect, test } from "bun:test";
import { setOpClientForTests } from "../../../api/client";
import { type OpClient } from "../../../api/ops.gen";
import { installLibraryTestReset, makeFakeOpClient } from "./library.testkit";
import {
  applyTagsToPapers,
  createCollectionFolder,
  createSmartFilterDef,
  createTagDef,
  deleteCollectionFolder,
  deleteSmartFilterDef,
  deleteTagDef,
  libraryStore,
  moveCollectionFolder,
  moveSmartFilterDef,
  previewDeleteCollectionFolder,
  previewDeleteSmartFilterDef,
  previewDeleteTagDef,
  previewMoveSmartFilter,
  renameCollectionFolder,
  setCollectionMembershipForPapers,
  toggleCollectionExpanded,
  toggleSmartFilterExpanded,
  updateSmartFilterDef,
  findTagNamed,
  updateTagDef,
} from "./library";

installLibraryTestReset();

describe("library organize", () => {
  test("executes folder, tag, and smart filter CRUD with dryRun + planToken and move preview fallback", async () => {
    const opsLog: string[] = [];

    setOpClientForTests(
      makeFakeOpClient({
        collectionList: async () => ({
          collections: [
            { id: "c-root", name: "Root", position: 0, revision: 1, count: 5 },
            { id: "c-child", parentId: "c-root", name: "Child", position: 0, revision: 2, count: 2 },
          ],
        }),
        collectionCreate: async (req) => {
          opsLog.push(`col.create:${req.name}:${req.parentId ?? ""}`);
          return { id: "c-new", name: req.name, parentId: req.parentId, position: 1, revision: 1, count: 0 };
        },
        collectionUpdate: async (req) => {
          opsLog.push(`col.update:${req.id}:rev${req.expectedRevision}:${req.name}`);
          return { id: req.id, name: req.name ?? "", position: 0, revision: 3, count: 0 };
        },
        collectionMove: async (req) => {
          opsLog.push(`col.move:${req.id}:rev${req.expectedRevision}->${req.parentId ?? ""}`);
          return { id: req.id, name: "Child", parentId: req.parentId, position: 0, revision: 4, count: 0 };
        },
        collectionDelete: async (req) => {
          opsLog.push(`col.delete:${req.id}:dry=${Boolean(req.dryRun)}:tok=${req.planToken ?? ""}`);
          return { deleted: !req.dryRun, dryRun: Boolean(req.dryRun), planToken: "tok-col-del" };
        },
        collectionAdd: async (req) => {
          opsLog.push(`col.add:${req.collectionId}:dry=${Boolean(req.dryRun)}:tok=${req.planToken ?? ""}`);
          return { affectedPapers: 2, dryRun: Boolean(req.dryRun), planToken: "tok-col-add" };
        },
        collectionRemove: async (req) => {
          opsLog.push(`col.remove:${req.collectionId}:dry=${Boolean(req.dryRun)}:tok=${req.planToken ?? ""}`);
          return { affectedPapers: 2, dryRun: Boolean(req.dryRun), planToken: "tok-col-rem" };
        },
        tagCreate: async (req) => {
          opsLog.push(`tag.create:${req.name}:${req.color ?? ""}`);
          return { id: "t-new", name: req.name, color: req.color, revision: 1, count: 0 };
        },
        tagUpdate: async (req) => {
          opsLog.push(`tag.update:${req.id}:rev${req.expectedRevision}:${req.name}`);
          return { id: req.id, name: req.name ?? "", revision: 2, count: 0 };
        },
        tagDelete: async (req) => {
          opsLog.push(`tag.delete:${req.id}:dry=${Boolean(req.dryRun)}:tok=${req.planToken ?? ""}`);
          return { deleted: !req.dryRun, affectedPapers: 3, dryRun: Boolean(req.dryRun), planToken: "tok-tag-del" };
        },
        tagApply: async (req) => {
          opsLog.push(`tag.apply:dry=${Boolean(req.dryRun)}:tok=${req.planToken ?? ""}:+${(req.add ?? []).join(",")}`);
          return { affectedPapers: 2, dryRun: Boolean(req.dryRun), planToken: "tok-tag-apply" };
        },
        smartFilterList: async () => ({
          items: [
            { id: "sf-p", name: "Parent", query: "tag:ml", position: 0, revision: 1 },
            { id: "sf-c", name: "Child", query: "year>=2024", position: 1, revision: 1 },
          ],
        }),
        smartFilterCreate: async (req) => {
          opsLog.push(`sf.create:${req.name}:${req.query}`);
          return { id: "sf-new", name: req.name, query: req.query, parentId: req.parentId, position: 0, revision: 1 };
        },
        smartFilterUpdate: async (req) => {
          opsLog.push(`sf.update:${req.id}:rev${req.expectedRevision}:${req.name}`);
          return { id: req.id, name: req.name ?? "", query: req.query ?? "", position: 0, revision: 2 };
        },
        smartFilterMove: async (req) => {
          if (req.dryRun) {
            opsLog.push(`sf.move:dry:${req.id}->${req.parentId ?? ""}`);
            return {
              smartFilter: { id: req.id, name: "Child2", query: "year>=2025", parentId: req.parentId, revision: 2 },
              dryRun: true,
              planToken: "tok-sf-move",
              beforeCount: 9,
              afterCount: 3,
              beforeQueries: ["year>=2025"],
              afterQueries: ["tag:ml", "year>=2025"],
            } as unknown as Awaited<ReturnType<OpClient["smartFilter"]["move"]>>;
          }
          opsLog.push(`sf.move:${req.id}:rev${req.expectedRevision}->${req.parentId ?? ""}:tok=${req.planToken ?? ""}`);
          return {
            smartFilter: { id: req.id, name: "Child2", query: "year>=2025", parentId: req.parentId, revision: 3 },
            dryRun: false,
            beforeCount: 9,
            afterCount: 3,
          } as unknown as Awaited<ReturnType<OpClient["smartFilter"]["move"]>>;
        },
        smartFilterDelete: async (req) => {
          opsLog.push(`sf.delete:${req.id}:dry=${Boolean(req.dryRun)}:tok=${req.planToken ?? ""}`);
          return { deleted: !req.dryRun, dryRun: Boolean(req.dryRun), planToken: "tok-sf-del" };
        },
        paperList: async () => ({ data: [], total: 7 }),
      }),
    );

    libraryStore.update((s) => ({
      ...s,
      collections: [
        { id: "c-root", name: "Root", position: 0, revision: 1, count: 5 },
        { id: "c-child", parentId: "c-root", name: "Child", position: 0, revision: 2, count: 2 },
      ],
      smartFilters: [
        { id: "sf-p", name: "Parent", query: "tag:ml", position: 0, revision: 1 },
        { id: "sf-c", name: "Child", query: "year>=2024", position: 1, revision: 1 },
      ],
    }));

    expect(await createCollectionFolder({ name: "Sub", parentId: "c-root" })).toBe(true);
    expect(libraryStore.get().expandedCollectionIds).toContain("c-root");
    expect(await renameCollectionFolder({ id: "c-root", expectedRevision: 1, name: "Root2" })).toBe(true);
    expect(await moveCollectionFolder({ id: "c-child", expectedRevision: 2, parentId: "" })).toBe(true);
    const colPrev = await previewDeleteCollectionFolder("c-root");
    expect(colPrev?.planToken).toBe("tok-col-del");
    expect(await deleteCollectionFolder("c-root", colPrev?.planToken)).toBe(true);

    expect(await setCollectionMembershipForPapers(["p1", "p2"], "c-root", "add")).toBe(true);
    expect(await setCollectionMembershipForPapers(["p1", "p2"], "c-root", "remove")).toBe(true);

    expect(await createTagDef({ name: "vision", color: "#3b82f6" })).toBe(true);
    libraryStore.update((s) => ({ ...s, selection: { kind: "tag", tagName: "vision" } }));
    expect(await updateTagDef({ id: "t1", oldName: "vision", expectedRevision: 1, name: "cv" })).toBe(true);
    expect(libraryStore.get().selection).toEqual({ kind: "tag", tagName: "cv" });
    libraryStore.update((s) => ({
      ...s,
      tags: [
        { id: "t1", name: "cv", color: "", count: 1, revision: 2 },
        { id: "t2", name: "Vision", color: "", count: 4, revision: 1 },
      ],
    }));
    expect(findTagNamed(" vision ", "t1")?.id).toBe("t2");
    expect(findTagNamed("CV", "t1")).toBeUndefined();
    const tagPrev = await previewDeleteTagDef("t1");
    expect(tagPrev).toEqual({ planToken: "tok-tag-del", affectedPapers: 3 });
    expect(await deleteTagDef("t1", "cv", tagPrev?.planToken)).toBe(true);
    expect(await applyTagsToPapers(["p1", "p2"], ["cv"], [])).toBe(true);

    expect(await createSmartFilterDef({ name: "S", query: "tag:s", parentId: "sf-p" })).toBe(true);
    expect(libraryStore.get().expandedSmartFilterIds).toContain("sf-p");
    expect(await updateSmartFilterDef({ id: "sf-c", expectedRevision: 1, name: "Child2", query: "year>=2025" })).toBe(true);
    const sfMovePrev = await previewMoveSmartFilter({ id: "sf-c", parentId: "sf-p", expectedRevision: 1 });
    expect(sfMovePrev.effectiveQuery).toBe("(tag:ml) (year>=2025)");
    expect(sfMovePrev.beforeCount).toBe(9);
    expect(sfMovePrev.afterCount).toBe(3);
    expect(sfMovePrev.planToken).toBe("tok-sf-move");
    expect(sfMovePrev.error).toBeUndefined();
    libraryStore.update((s) => ({
      ...s,
      selection: { kind: "smartFilter", filterId: "sf-c", name: "Child2", query: "year>=2025" },
    }));
    expect(await moveSmartFilterDef({ id: "sf-c", parentId: "sf-p", expectedRevision: 1, planToken: sfMovePrev.planToken })).toBe(true);
    expect(libraryStore.get().selection).toEqual({ kind: "smartFilter", filterId: "sf-c", name: "Child2", query: "year>=2025" });
    const sfDelPrev = await previewDeleteSmartFilterDef("sf-c");
    expect(sfDelPrev?.planToken).toBe("tok-sf-del");
    expect(await deleteSmartFilterDef("sf-c", sfDelPrev?.planToken)).toBe(true);

    expect(opsLog).toContain("col.create:Sub:c-root");
    expect(opsLog).toContain("col.delete:c-root:dry=false:tok=tok-col-del");
    expect(opsLog).toContain("col.add:c-root:dry=false:tok=");
    expect(opsLog).toContain("col.remove:c-root:dry=false:tok=");
    expect(opsLog).toContain("tag.delete:t1:dry=false:tok=tok-tag-del");
    expect(opsLog).toContain("tag.apply:dry=false:tok=:+cv");
    expect(opsLog).toContain("sf.move:sf-c:rev1->sf-p:tok=tok-sf-move");
    expect(opsLog).toContain("sf.delete:sf-c:dry=false:tok=tok-sf-del");

    toggleCollectionExpanded("c-toggle");
    expect(libraryStore.get().expandedCollectionIds).toContain("c-toggle");
    toggleCollectionExpanded("c-toggle");
    expect(libraryStore.get().expandedCollectionIds).not.toContain("c-toggle");
    toggleSmartFilterExpanded("sf-toggle");
    expect(libraryStore.get().expandedSmartFilterIds).toContain("sf-toggle");
  });
});

import { describe, expect, test } from "bun:test";
import { installLibraryTestReset,  } from "./library.testkit";
import {
  buildHierarchyTree,
  flattenVisibleTree,
  getDescendantIds,
  resolveSmartFilterInheritedInfo,
} from "./library";

installLibraryTestReset();

describe("library tree", () => {
  test("builds cycle-safe nested trees, flattens expand/collapse, and resolves smart filter inherited queries", () => {
    const filters = [
      { id: "sf-root", name: "ML", query: "tag:ml", position: 1, revision: 1 },
      { id: "sf-child", parentId: "sf-root", name: "2024+", query: "year>=2024", position: 1, revision: 1 },
      { id: "sf-leaf", parentId: "sf-child", name: "Unread", query: "is:unread", position: 1, revision: 1 },
      // Cycle guard check: A <-> B should not infinite-loop
      { id: "sf-cyc-a", parentId: "sf-cyc-b", name: "CycA", query: "tag:a", position: 2, revision: 1 },
      { id: "sf-cyc-b", parentId: "sf-cyc-a", name: "CycB", query: "tag:b", position: 3, revision: 1 },
    ];

    const tree = buildHierarchyTree(filters);
    expect(tree.length).toBeGreaterThanOrEqual(1);

    const collapsed = flattenVisibleTree(filters, []);
    expect(collapsed.map((r) => `${r.item.id}@${r.depth}:${r.hasChildren}`)).toEqual(["sf-root@0:true"]);

    const oneExpanded = flattenVisibleTree(filters, ["sf-root"]);
    expect(oneExpanded.map((r) => `${r.item.id}@${r.depth}:${r.expanded}`)).toEqual([
      "sf-root@0:true",
      "sf-child@1:false",
    ]);

    const allExpanded = flattenVisibleTree(filters, ["sf-root", "sf-child"]);
    expect(allExpanded.map((r) => `${r.item.id}@${r.depth}`)).toEqual(["sf-root@0", "sf-child@1", "sf-leaf@2"]);

    expect(Array.from(getDescendantIds(filters, "sf-root")).sort()).toEqual(["sf-child", "sf-leaf", "sf-root"]);

    const info = resolveSmartFilterInheritedInfo(filters, "sf-leaf");
    expect(info.chain.map((a) => a.name)).toEqual(["ML", "2024+", "Unread"]);
    expect(info.inheritedQueries).toEqual(["tag:ml", "year>=2024"]);
    expect(info.effectiveQuery).toBe("(tag:ml) (year>=2024) (is:unread)");
  });
});

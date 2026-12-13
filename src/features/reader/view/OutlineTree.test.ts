import { describe, expect, test } from "bun:test";
import type { OutlineNode } from "../engine/types";
import { findActiveOutlineNode } from "./OutlineTree";

const node = (id: string, pageIndex: number | null, items: OutlineNode[] = []): OutlineNode => ({
  id,
  title: id,
  pageIndex,
  items,
});

describe("findActiveOutlineNode", () => {
  test("picks only the first entry when several start on the active page", () => {
    const intro = node("intro", 0);
    const method = node("method", 3, [node("method-detail", 3)]);
    const results = node("results", 3);
    const tree = [intro, method, results];
    expect(findActiveOutlineNode(tree, 4)).toBe(method);
  });

  test("falls back to the nearest entry above when none starts on the page", () => {
    const intro = node("intro", 0);
    const method = node("method", 3);
    expect(findActiveOutlineNode([intro, method], 3)).toBe(intro);
    expect(findActiveOutlineNode([intro, method], 7)).toBe(method);
  });

  test("returns null before the first entry and ignores entries without a page", () => {
    expect(findActiveOutlineNode([node("later", 5), node("nowhere", null)], 2)).toBeNull();
    expect(findActiveOutlineNode([], 1)).toBeNull();
  });
});

import { describe, expect, test } from "bun:test";
import type { OutlineNode } from "../engine/types";
import { FakeElement, flattenTemplate, flushMicrotasks, installFakeDom } from "./dom.testkit";
import { findActiveOutlineNode, renderOutlineTree } from "./OutlineTree";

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

  test("scrolls active outline line into view with block: 'nearest' when activePage changes", async () => {
    const localDom = installFakeDom();
    const scrolled: unknown[] = [];
    try {
      const rootUl = new FakeElement("ul", localDom.document);
      (rootUl as unknown as { isConnected: boolean }).isConnected = true;
      const activeLine = new FakeElement("div", localDom.document);
      (activeLine as unknown as { scrollIntoView: (opts?: unknown) => void }).scrollIntoView = (opts?: unknown) => {
        scrolled.push(opts);
      };
      (rootUl as unknown as { querySelector: (sel: string) => FakeElement | null }).querySelector = (sel: string) =>
        sel.includes("is-active") ? activeLine : null;

      const nodes = [node("intro", 0), node("methods", 3)];
      const runRef = (tpl: unknown) => {
        for (const v of flattenTemplate(tpl).values) {
          if (v && typeof v === "object" && "values" in v) {
            const fn = (v as { values: unknown[] }).values?.[0];
            if (typeof fn === "function") (fn as (el?: Element) => void)(rootUl as unknown as Element);
          }
        }
      };

      runRef(renderOutlineTree({ nodes, activePage: 1, onChanged: () => {} }));
      await flushMicrotasks(2);
      expect(scrolled).toEqual([{ block: "nearest" }]);

      // Same active page & node should not scroll again.
      runRef(renderOutlineTree({ nodes, activePage: 1, onChanged: () => {} }));
      await flushMicrotasks(2);
      expect(scrolled).toHaveLength(1);

      // Moving to page 4 scrolls again.
      runRef(renderOutlineTree({ nodes, activePage: 4, onChanged: () => {} }));
      await flushMicrotasks(2);
      expect(scrolled).toHaveLength(2);
    } finally {
      localDom.cleanup();
    }
  });
});

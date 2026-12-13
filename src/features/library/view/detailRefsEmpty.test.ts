import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { OpClient, PaperGetOut } from "../../../api/ops.gen";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import { flattenTemplate } from "../../reader/view/dom.testkit";
import { libraryStore } from "../state/library";
import { renderRefsTab } from "./detailRefs";
import { sideCache } from "./detailShared";

// Spec 8.7, "no GROBID": the paper has no parsed references and the library has nothing related to
// it. The References tab must say so plainly (no error, no empty list) and keep its actions.
const paper = { id: "p-nogrobid", revision: 3, citationKey: "doe2024" } as unknown as PaperGetOut;
const text = (t: unknown) => {
  const { markup, values } = flattenTemplate(t as never);
  return markup + " " + values.filter((v) => typeof v === "string").join(" ");
};

describe("references tab without a reference parser", () => {
  const before = libraryStore.get();
  let calls = 0;
  beforeEach(() => {
    calls = 0;
    setOpClientForTests({
      reference: {
        list: async () => {
          calls += 1;
          return { data: [], warnings: [] };
        },
      },
    } as unknown as OpClient);
    sideCache.paperId = null;
    sideCache.revision = -1;
  });
  afterEach(() => {
    libraryStore.update(() => before);
    resetOpClient();
  });

  test("an empty reference.list shows the empty message once it has loaded, never an error", async () => {
    libraryStore.update((s) => ({ ...s, detailRelated: [] }));
    // First render starts the load; the cache says nothing is loaded yet.
    renderRefsTab(paper);
    await new Promise((r) => setTimeout(r, 0));
    expect(calls).toBe(1);
    expect(sideCache.referencesLoaded).toBe(true);
    expect(sideCache.references).toEqual([]);

    const out = text(renderRefsTab(paper));
    expect(out).toContain("No parsed bibliography entries or related papers yet.");
    expect(out).not.toContain("Parsed references");
    // The citation key and its actions are still there.
    expect(out).toContain("doe2024");
    expect(calls).toBe(1);
  });

  test("a failing reference.list degrades to the same empty message", async () => {
    setOpClientForTests({
      reference: {
        list: async () => {
          throw new Error("backend unavailable");
        },
      },
    } as unknown as OpClient);
    libraryStore.update((s) => ({ ...s, detailRelated: [] }));
    renderRefsTab(paper);
    await new Promise((r) => setTimeout(r, 0));
    expect(sideCache.referencesLoaded).toBe(true);
    expect(text(renderRefsTab(paper))).toContain("No parsed bibliography entries or related papers yet.");
  });
});

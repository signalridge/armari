import { describe, expect, test } from "bun:test";
import { setOpClientForTests } from "../api/client";
import type { OpClient } from "../api/ops.gen";
import { graphStore, loadGraph, setGraphFiltersOpen } from "../features/graph/state/graph";
import { renderGraphTopbar } from "../features/graph/view/GraphTopbar";
import { renderGraphView } from "../features/graph/view/GraphView";
import { setActiveCatalogLocale } from "../i18n/localeState";
import { installComponentHooks, renderTemplateToString } from "./components.testkit";

installComponentHooks();

const UNKNOWN_SEED = "00000000-0000-7000-8000-000000000000";

describe("graph load failure", () => {
  test("a transient failure of a refresh for the same seed keeps the canvas and selection", async () => {
    let mode: "ok" | "unavailable" | "notfound" = "ok";
    setOpClientForTests({
      graph: {
        get: async () => {
          if (mode === "unavailable") throw new Error(JSON.stringify({ code: "unavailable", message: "service unavailable" }));
          if (mode === "notfound") throw new Error("paper not found");
          return {
            seedNodeIds: ["paper:p1"],
            nodes: [{ id: "paper:p1", paperId: "p1", inLibrary: true, title: "Seed Paper", authors: [], year: 2020, inDegree: 0, outDegree: 0 }],
            edges: [],
          };
        },
        neighbors: async () => ({ seed: null, items: [], total: 0, hasMore: false }),
        context: async () => ({ items: [] }),
      },
    } as unknown as OpClient);

    await loadGraph("p1");
    expect(graphStore.get().selectedNodeId).toBe("paper:p1");

    mode = "unavailable";
    await loadGraph(); // background refresh, same seed
    let st = graphStore.get();
    expect(st.error).toBeTruthy();
    expect(st.nodes.length).toBe(1);
    expect(st.selectedNodeId).toBe("paper:p1");

    mode = "notfound"; // non-transient failure clears even for the same seed
    await loadGraph();
    st = graphStore.get();
    expect(st.nodes).toEqual([]);
    expect(st.selectedNodeId).toBeNull();
  });

  test("drops the previous graph and shows a human seed label, never the raw id", async () => {
    let fail = false;
    setOpClientForTests({
      graph: {
        get: async () => {
          if (fail) throw new Error("paper not found");
          return {
            seedNodeIds: ["paper:p1"],
            nodes: [{ id: "paper:p1", paperId: "p1", inLibrary: true, title: "Seed Paper", authors: [], year: 2020, inDegree: 0, outDegree: 0 }],
            edges: [],
          };
        },
        neighbors: async () => ({ seed: null, items: [], total: 0, hasMore: false }),
        context: async () => ({ items: [] }),
      },
    } as unknown as OpClient);

    await loadGraph("p1");
    expect(graphStore.get().nodes.length).toBe(1);

    fail = true;
    await loadGraph(UNKNOWN_SEED);
    const st = graphStore.get();
    expect(st.error).toBeTruthy();
    expect(st.nodes).toEqual([]);
    expect(st.edges).toEqual([]);
    expect(st.selectedNodeId).toBeNull();

    setGraphFiltersOpen(true);
    const html = renderTemplateToString(renderGraphTopbar());
    setGraphFiltersOpen(false);
    // The option value keeps the id; only its visible label matters.
    expect(html).not.toContain(`>${UNKNOWN_SEED}<`);
    expect(html).toContain(">Unknown paper</option>");
  });

  test("an error banner is localized, keeps the server text as detail and replaces the empty state", async () => {
    setOpClientForTests({
      graph: {
        get: async () => {
          throw new Error(JSON.stringify({ code: "notFound", message: "paper not found", retryable: false }));
        },
        neighbors: async () => ({ seed: null, items: [], total: 0, hasMore: false }),
        context: async () => ({ items: [] }),
      },
    } as unknown as OpClient);

    for (const [loc, text, empty] of [
      ["en", "This item could not be found", "No local citation edges yet"],
      ["de", "Der Eintrag wurde nicht gefunden", "Noch keine lokalen Zitationskanten"],
    ] as const) {
      setActiveCatalogLocale(loc);
      await loadGraph(UNKNOWN_SEED);
      const st = graphStore.get();
      expect(st.error).toContain(text);
      expect(st.errorDetail).toBe("paper not found");
      const html = renderTemplateToString(renderGraphView());
      expect(html).toContain(text);
      expect(html).toContain("paper not found");
      expect(html).toContain('data-testid="graph-error-detail"');
      expect(html).not.toContain(empty);
    }
    setActiveCatalogLocale("en");
  });

  test("the empty state shows when the graph loaded without error", async () => {
    setOpClientForTests({
      graph: {
        get: async () => ({ seedNodeIds: [], nodes: [], edges: [] }),
        neighbors: async () => ({ seed: null, items: [], total: 0, hasMore: false }),
        context: async () => ({ items: [] }),
      },
    } as unknown as OpClient);
    await loadGraph(null);
    expect(graphStore.get().error).toBeNull();
    expect(graphStore.get().errorDetail).toBeNull();
    expect(renderTemplateToString(renderGraphView())).toContain("No local citation edges yet");
  });
});

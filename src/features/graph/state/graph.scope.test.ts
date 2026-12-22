import { afterEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient } from "../../../api/ops.gen";
import { bumpLibraryScope, runRouteLeaveResets } from "../../../shell/libraryScope";
import {
  graphStore,
  loadGraph,
  loadGraphContexts,
  loadGraphNeighbors,
  openGraphExpandPanel,
  previewGraphExpansion,
  selectGraphNode,
  setGraphExpandOptions,
} from "./graph";

const initial = graphStore.get();

afterEach(() => {
  resetOpClient();
  graphStore.set(initial);
});

describe("graph library switch", () => {
  test("a graph response that started before a library switch is discarded", async () => {
    let resolveGraph: (r: unknown) => void = () => {};
    const client = {
      graph: { get: () => new Promise((resolve) => (resolveGraph = resolve)) },
    } as unknown as OpClient;
    setOpClientForTests(client);
    const load = loadGraph(null);
    bumpLibraryScope();
    graphStore.set(initial);
    resolveGraph({ nodes: [{ id: "old-library-node" }], edges: [], seedNodeIds: ["old-library-node"] });
    await load;
    const s = graphStore.get();
    expect(s.nodes).toEqual(initial.nodes);
    expect(s.selectedNodeId).toBe(initial.selectedNodeId);
  });

  test("leaving the graph route closes the expand dialog so it does not leave a phantom modal", () => {
    openGraphExpandPanel();
    expect(graphStore.get().expand.open).toBe(true);
    runRouteLeaveResets("graph");
    expect(graphStore.get().expand.open).toBe(false);
  });

  test("discards stale neighbor, context, and expand preview replies when selection or options change", async () => {
    let releaseN1: () => void = () => {};
    let releaseCtx1: () => void = () => {};
    let releaseDry1: () => void = () => {};
    let nCalls = 0;
    let ctxCalls = 0;

    setOpClientForTests({
      approval: {
        list: async () => ({ items: [] }),
      },
      privacy: {
        get: async () => ({}),
      },
      graph: {
        neighbors: async ({ selector }: { selector?: { id?: string } }) => {
          nCalls += 1;
          if (nCalls === 1) {
            await new Promise<void>((r) => {
              releaseN1 = r;
            });
            return { data: [{ node: { id: "stale-nbr", label: "From A" }, relation: "cited" }] };
          }
          return { data: [{ node: { id: `fresh-${selector?.id}`, label: "From B" }, relation: "cited" }] };
        },
        context: async ({ selector }: { selector: { id?: string } }) => {
          ctxCalls += 1;
          if (ctxCalls === 1) {
            await new Promise<void>((r) => {
              releaseCtx1 = r;
            });
            return { items: [{ snippet: "stale ctx A" }] };
          }
          return { items: [{ snippet: `fresh ctx ${selector.id}` }] };
        },
        expand: async () => {
          await new Promise<void>((r) => {
            releaseDry1 = r;
          });
          return { cacheHit: true, estimatedRequests: 9, candidateNodes: 5, candidateEdges: 5 };
        },
      },
    } as unknown as OpClient);

    graphStore.update((s) => ({
      ...s,
      nodes: [
        { id: "n1", paperId: "p1", label: "A", inLibrary: true },
        { id: "n2", paperId: "p2", label: "B", inLibrary: true },
      ] as never,
      selectedNodeId: "n1",
    }));

    const pN1 = loadGraphNeighbors(true, "n1");
    const pC1 = loadGraphContexts("p1");
    await selectGraphNode("n2");
    releaseN1();
    releaseCtx1();
    await Promise.all([pN1, pC1]);

    expect(graphStore.get().neighbors.items.map((x) => x.node.id)).toEqual(["fresh-p2"]);
    expect(graphStore.get().contexts.items.map((x) => (x as { snippet?: string }).snippet)).toEqual([
      "fresh ctx p2",
    ]);

    openGraphExpandPanel("p1");
    const dryPromise = previewGraphExpansion();
    setGraphExpandOptions({ maxRequests: 1 });
    releaseDry1();
    await dryPromise;
    expect(graphStore.get().expand.dryRunResult).toBeNull();
  });
});

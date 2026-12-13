import { afterEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient } from "../../../api/ops.gen";
import { bumpLibraryScope } from "../../../shell/libraryScope";
import { graphStore, loadGraph } from "./graph";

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
});

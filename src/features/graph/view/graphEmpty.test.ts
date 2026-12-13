import { afterEach, describe, expect, test } from "bun:test";
import { flattenTemplate } from "../../reader/view/dom.testkit";
import { graphStore } from "../state/graph";
import { renderGraphView } from "./GraphView";

// Spec 8.7, "no GROBID": without parsed references the library has no citation edges. The graph page
// must explain that and point at the two ways out, not show an error or a blank canvas.
const text = (t: unknown) => {
  const { markup, values } = flattenTemplate(t as never);
  return markup + " " + values.filter((v) => typeof v === "string").join(" ");
};

describe("graph page without any citation edges", () => {
  const before = graphStore.get();
  afterEach(() => graphStore.update(() => before));

  test("no nodes and no error shows the empty state with the way forward", () => {
    graphStore.update((s) => ({ ...s, nodes: [], edges: [], error: null, unavailable: false }));
    const out = text(renderGraphView());
    expect(out).toContain("No local citation edges yet. Parse paper references or run an approved 1-hop expansion.");
    expect(out).not.toContain("graph-error-detail");
  });

  test("a load error replaces the empty state instead of stacking on it", () => {
    graphStore.update((s) => ({ ...s, nodes: [], edges: [], error: "boom", unavailable: false }));
    const out = text(renderGraphView());
    expect(out).toContain("boom");
    expect(out).not.toContain("No local citation edges yet.");
  });
});

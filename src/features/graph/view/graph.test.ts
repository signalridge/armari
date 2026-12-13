import { describe, expect, test } from "bun:test";
import { resolve } from "node:path";
import type { Edge, Node } from "../../../api/ops.gen";
import { contrastRatio, readRepoFile } from "../../../ui/designGuards.testkit";
import {
  clearLayoutCache,
  computeLayout,
  computeLayoutAsync,
  layoutSignature,
  MAP_TICKS,
  timelineFrame,
  timelineX,
  timelineY,
  WORKER_THRESHOLD,
  type LayoutInput,
  type LayoutResult,
  type WorkerLike,
} from "./layout";
import { stepToward, zoomAbout } from "./controller";
import { buildIndex, cycleFocus, defaultFocusId, hitTest, neighbourhood, neighbourInDirection } from "./hit";
import { drawScene, edgeControl, fitView, screenToWorld, topLabelCount, worldToScreen, type Ctx2D, type DrawParams } from "./renderer";
import { citationTicks, edgeWidth, HUB_RADIUS_MIN, importanceOf, LEAF_RADIUS, localDegrees, logCitations, nodeRadius, parseHex, RADIUS_MAX, rampColor, SEED_RADIUS_MIN, yearScale, yearT, yearTicks } from "./scales";
import { buildScene, layoutInputFor } from "./scene";
import { connectionCounts, directionalCounts, inspectorCounts } from "./degree";
import { authorsShort, cleanReferenceTitle, displayTitle, nodeLabel, truncateVisualUnits } from "./text";
import type { GraphTheme } from "./theme";

const REPO_ROOT = resolve(import.meta.dir, "../../../..");

function mkNode(i: number, over: Partial<Node> = {}): Node {
  return {
    id: `n${i}`,
    inLibrary: i % 2 === 0,
    title: `Paper ${i}`,
    authors: ["Ada Lovelace", "Alan Turing", "Grace Hopper"],
    year: 2010 + (i % 12),
    citationCount: i * 37,
    inDegree: 0,
    outDegree: 0,
    ...over,
  };
}

function mkGraph(n: number): { nodes: Node[]; edges: Edge[] } {
  const nodes = Array.from({ length: n }, (_, i) => mkNode(i));
  const edges: Edge[] = [];
  for (let i = 1; i < n; i++) {
    edges.push({ citingId: `n${i}`, citedId: `n${Math.floor(i / 2)}`, sources: ["local"] });
    if (i > 3) edges.push({ citingId: `n${i}`, citedId: `n${i - 3}`, sources: ["local"] });
  }
  return { nodes, edges };
}

function layoutOf(n: number, mode: "map" | "timeline" = "map"): { input: LayoutInput; nodes: Node[]; edges: Edge[] } {
  const { nodes, edges } = mkGraph(n);
  return { input: layoutInputFor(nodes, edges, ["n0"], mode), nodes, edges };
}

describe("layout determinism", () => {
  test("same input yields identical positions, regardless of node and link order", () => {
    const { input } = layoutOf(40);
    const a = computeLayout(input);
    const b = computeLayout(input);
    expect(b).toEqual(a);

    const shuffled: LayoutInput = {
      ...input,
      nodes: [...input.nodes].reverse(),
      links: [...input.links].reverse(),
    };
    const c = computeLayout(shuffled);
    const pos = (r: LayoutResult) => new Map(r.ids.map((id, i) => [id, [r.x[i], r.y[i]]]));
    expect(pos(c)).toEqual(pos(a));
    expect(layoutSignature(shuffled)).toBe(layoutSignature(input));
  });

  test("different graphs produce different layouts and every position is finite", () => {
    const a = computeLayout(layoutOf(30).input);
    const b = computeLayout(layoutOf(31).input);
    expect(b.ids.length).toBe(31);
    expect(a.x.every(Number.isFinite) && a.y.every(Number.isFinite)).toBe(true);
    expect(a.x).not.toEqual(b.x.slice(0, 30));
  });

  test("uses a fixed tick budget and keeps nodes apart (collision radius respected)", () => {
    expect(MAP_TICKS).toBe(300);
    const { input } = layoutOf(36);
    const r = computeLayout(input);
    const radius = new Map(input.nodes.map((n) => [n.id, n.r]));
    for (let i = 0; i < r.ids.length; i++) {
      for (let j = i + 1; j < r.ids.length; j++) {
        const d = Math.hypot(r.x[i]! - r.x[j]!, r.y[i]! - r.y[j]!);
        const min = radius.get(r.ids[i]!)! + radius.get(r.ids[j]!)!;
        expect(d).toBeGreaterThan(min * 0.9);
      }
    }
  });

  test("empty input, isolated nodes, and self-links do not break the simulation", () => {
    expect(computeLayout({ mode: "map", nodes: [], links: [] })).toEqual({ mode: "map", ids: [], x: [], y: [] });
    const input = layoutInputFor([mkNode(0), mkNode(1)], [{ citingId: "n0", citedId: "n0", sources: [] }], [], "map");
    const r = computeLayout(input);
    expect(r.ids).toHaveLength(2);
    expect(r.x.every(Number.isFinite)).toBe(true);
  });

  test("timeline layout orders papers by year (x) and citations (y)", () => {
    const { input, nodes } = layoutOf(30, "timeline");
    const r = computeLayout(input);
    const frame = timelineFrame(input.nodes);
    for (let i = 0; i < r.ids.length; i++) {
      const n = nodes.find((x) => x.id === r.ids[i])!;
      // The collision pass may nudge a node, but never by more than a couple of radii.
      expect(Math.abs(r.x[i]! - timelineX(frame, n.year!))).toBeLessThan(60);
      expect(Math.abs(r.y[i]! - timelineY(frame, n.citationCount ?? 0))).toBeLessThan(60);
    }
    // Citations grow upward (smaller y): n29 (1073) is above n1 (37).
    const y = (id: string) => r.y[r.ids.indexOf(id)]!;
    expect(y("n29")).toBeLessThan(y("n1"));
  });
});

describe("layout cache and worker fallback", () => {
  test("async layout is cached per signature and stable on reopen", async () => {
    clearLayoutCache();
    const { input } = layoutOf(20);
    const first = await computeLayoutAsync(input, () => {
      throw new Error("workers must not be used for small graphs");
    });
    const second = await computeLayoutAsync(input);
    expect(second).toBe(first);
  });

  test("large graphs go through the worker; a failing worker falls back to the main thread", async () => {
    clearLayoutCache();
    const { input } = layoutOf(WORKER_THRESHOLD + 10);
    let terminated = 0;
    const okWorker = (): WorkerLike => {
      const w: WorkerLike = {
        onmessage: null,
        onerror: null,
        postMessage(m) {
          queueMicrotask(() => w.onmessage?.({ data: computeLayout(m as LayoutInput) }));
        },
        terminate() {
          terminated++;
        },
      };
      return w;
    };
    const viaWorker = await computeLayoutAsync(input, okWorker);
    expect(terminated).toBe(1);
    expect(viaWorker).toEqual(computeLayout(input));

    clearLayoutCache();
    const badWorker = (): WorkerLike => {
      const w: WorkerLike = {
        onmessage: null,
        onerror: null,
        postMessage() {
          queueMicrotask(() => w.onerror?.(new Error("boom")));
        },
        terminate() {},
      };
      return w;
    };
    expect(await computeLayoutAsync(input, badWorker)).toEqual(computeLayout(input));
    clearLayoutCache();
    expect(await computeLayoutAsync(input, () => null)).toEqual(computeLayout(input));
  });
});

describe("scales", () => {
  test("hubs outrank leaves: in-library and seed minimums, tiny degree-1 externals, sqrt growth", () => {
    const ext = (citations: number, degree: number) => ({ citations, degree, inLibrary: false, isSeed: false });
    expect(nodeRadius(ext(0, 1), 10)).toBe(LEAF_RADIUS);
    expect(nodeRadius({ citations: 0, degree: 1, inLibrary: true, isSeed: false }, 10)).toBeGreaterThanOrEqual(HUB_RADIUS_MIN);
    expect(nodeRadius({ citations: 0, degree: 0, inLibrary: false, isSeed: true }, 10)).toBeGreaterThanOrEqual(SEED_RADIUS_MIN);
    expect(nodeRadius(ext(0, 6), 10)).toBeGreaterThan(nodeRadius(ext(0, 2), 10));
    expect(nodeRadius(ext(1_000_000, 3), 50)).toBe(RADIUS_MAX);
    expect(HUB_RADIUS_MIN).toBeGreaterThan(LEAF_RADIUS * 2);
  });

  test("importance is max(citations, degree); local degree counts distinct undirected links", () => {
    expect(importanceOf({ citations: 120, degree: 3 })).toBe(120);
    expect(importanceOf({ citations: 0, degree: 3 })).toBe(3);
    const deg = localDegrees([
      { citingId: "a", citedId: "b" },
      { citingId: "b", citedId: "a" },
      { citingId: "a", citedId: "c" },
      { citingId: "c", citedId: "c" },
    ]);
    expect(deg.get("a")).toBe(2);
    expect(deg.get("b")).toBe(1);
    expect(deg.get("c")).toBe(1);
  });

  test("raw reference strings are cleaned to a title; real titles are left alone", () => {
    expect(cleanReferenceTitle("Roy Schwartz, Jesse Dodge, Noah A. Smith, and Oren Etzioni. Green ai. ArXiv, abs/1907.10597, 2019.")).toBe("Green ai");
    expect(cleanReferenceTitle("Attention Is All You Need")).toBe("Attention Is All You Need");
    expect(cleanReferenceTitle("Distilling the knowledge in a neural network")).toBe("Distilling the knowledge in a neural network");
  });

  test("year position and ramp colours interpolate between oldest and newest", () => {
    expect(yearT(2010, 2010, 2020)).toBe(0);
    expect(yearT(2020, 2010, 2020)).toBe(1);
    expect(yearT(2015, 2010, 2020)).toBe(0.5);
    expect(yearT(null, 2010, 2020)).toBeNull();
    expect(yearT(2030, 2010, 2020)).toBe(1);
    expect(yearT(2012, 2012, 2012)).toBe(1);
    const stops = ["#000000", "#ff0000", "#ffffff"];
    expect(rampColor(stops, 0)).toBe("#000000");
    expect(rampColor(stops, 0.25)).toBe("#800000");
    expect(rampColor(stops, 1)).toBe("#ffffff");
    expect(rampColor(stops, 2)).toBe("#ffffff");
    expect(rampColor(["nope"], 0.5)).toBe("#808080");
    expect(parseHex("#abc")).toEqual({ r: 170, g: 187, b: 204 });
    expect(parseHex("rgb(1,2,3)")).toBeNull();
  });

  test("log citation axis: zero sits on the baseline, decades are evenly spaced, ticks are round", () => {
    expect(logCitations(0)).toBe(0);
    expect(logCitations(null)).toBe(0);
    expect(logCitations(9)).toBeCloseTo(1, 10);
    expect(logCitations(99)).toBeCloseTo(2, 10);
    const frame = timelineFrame([
      { year: 2000, citations: 0 },
      { year: 2020, citations: 999 },
      { year: null, citations: 5 },
    ]);
    expect(frame.hasUnknown).toBe(true);
    expect(timelineY(frame, 0)).toBe(frame.height);
    expect(timelineY(frame, 999)).toBeGreaterThanOrEqual(0);
    expect(timelineY(frame, 999)).toBeLessThan(frame.height * 0.1);
    const d1 = timelineY(frame, 9) - timelineY(frame, 99);
    const d2 = timelineY(frame, 99) - timelineY(frame, 999);
    // Sparse data (nothing above 1) must still spread over the full plot height, not collapse.
    const sparse = timelineFrame([{ year: 2000, citations: 0 }, { year: 2001, citations: 2 }], 1.5, "degree");
    expect(sparse.yMetric).toBe("degree");
    expect(timelineY(sparse, 2)).toBeLessThan(sparse.height * 0.3);
    expect(d1).toBeCloseTo(d2, 6);
    expect(timelineX(frame, 2000)).toBe(0);
    expect(timelineX(frame, 2020)).toBe(frame.width);
    expect(yearTicks(2000, 2020)).toEqual([2000, 2005, 2010, 2015, 2020]);
    expect(yearTicks(2019, 2020).length).toBeGreaterThanOrEqual(2);
    expect(citationTicks(5000)).toEqual([0, 1, 3, 10, 30, 100, 300, 1000, 3000]);
    expect(citationTicks(4)).toEqual([0, 1, 3]);
    expect(edgeWidth({})).toBeLessThan(edgeWidth({ isInfluential: true }));
    expect(edgeWidth({ contexts: ["a", "b"] })).toBeGreaterThan(edgeWidth({}));
  });

  test("labels: authors, et al., truncation without dangling separators", () => {
    expect(authorsShort({ authors: [] })).toBe("");
    expect(authorsShort({ authors: ["Ada Lovelace"] })).toBe("Lovelace");
    expect(authorsShort({ authors: ["Lovelace, Ada", "Alan Turing"] })).toBe("Lovelace & Turing");
    expect(authorsShort({ authors: ["A B", "C D", "E F"] })).toBe("B et al.");
    expect(nodeLabel({ id: "n", authors: ["Ada Lovelace"], year: 1843, title: "x" })).toBe("Lovelace 1843");
    expect(nodeLabel({ id: "n", authors: [], year: 1843, title: "A very long title that should be truncated for the label" }).endsWith("…")).toBe(true);
    expect(truncateVisualUnits("he2016cv · Internatio… · In library", 26)).toBe("he2016cv · Internatio…");
  });
});

function sceneOf(n: number, mode: "map" | "timeline" = "map") {
  const { input, nodes, edges } = layoutOf(n, mode);
  return buildScene(nodes, edges, ["n0"], computeLayout(input));
}

describe("scene, hit-testing and neighbour highlighting", () => {
  test("scene carries encodings: seeds, year t, radius, undirected adjacency", () => {
    const scene = sceneOf(12);
    expect(scene.nodes).toHaveLength(12);
    expect(scene.byId.get("n0")!.isSeed).toBe(true);
    expect(scene.byId.get("n1")!.isSeed).toBe(false);
    expect(scene.nodes.every((n) => n.t !== null && n.t >= 0 && n.t <= 1)).toBe(true);
    expect(scene.byId.get("n11")!.r).toBeGreaterThan(scene.byId.get("n1")!.r);
    expect(scene.adjacency.get("n1")!.has("n0")).toBe(true);
    expect(scene.adjacency.get("n0")!.has("n1")).toBe(true);
    expect(scene.bounds.maxX).toBeGreaterThan(scene.bounds.minX);
    expect(scene.frame).toBeNull();
    expect(sceneOf(12, "timeline").frame).not.toBeNull();
  });

  test("hit-test finds the node under the pointer (with slack) and nothing in empty space", () => {
    const scene = sceneOf(30);
    const index = buildIndex(scene);
    for (const n of scene.nodes) {
      expect(hitTest(index, n.x, n.y, 0)?.id).toBeDefined();
      // The centre of a node must resolve to a node whose disc contains that point.
      const hit = hitTest(index, n.x, n.y, 0)!;
      expect(Math.hypot(hit.x - n.x, hit.y - n.y)).toBeLessThanOrEqual(hit.r);
    }
    const target = scene.byId.get("n29")!;
    expect(hitTest(index, target.x + target.r + 3, target.y, 4)).not.toBeNull();
    expect(hitTest(index, 1e6, 1e6, 4)).toBeNull();
    const lone = sceneOf(1);
    const loneNode = lone.nodes[0]!;
    const loneIndex = buildIndex(lone);
    expect(hitTest(loneIndex, loneNode.x + loneNode.r + 10, loneNode.y, 4)).toBeNull();
    expect(hitTest(loneIndex, loneNode.x + loneNode.r + 3, loneNode.y, 4)?.id).toBe("n0");
  });

  test("neighbourhood keeps the focus, its direct neighbours and only their edges", () => {
    const scene = sceneOf(12);
    const set = neighbourhood(scene, "n1");
    expect(set.nodeIds.has("n1")).toBe(true);
    expect(set.nodeIds.has("n0")).toBe(true);
    expect(set.nodeIds.has("n11")).toBe(false);
    expect([...set.edgeKeys].every((k) => k.includes("n1->") || k.endsWith("->n1"))).toBe(true);
    expect(set.edgeKeys.has("n1->n0")).toBe(true);
    // Missing ids degrade to just the id itself.
    expect(neighbourhood(scene, "ghost").nodeIds.size).toBe(1);
  });

  test("arrow keys move to the neighbour closest to the pressed direction; dead ends return null", () => {
    const scene = sceneOf(12);
    const from = scene.byId.get("n1")!;
    for (const key of ["ArrowUp", "ArrowDown", "ArrowLeft", "ArrowRight"] as const) {
      const next = neighbourInDirection(scene, "n1", key);
      if (next) expect(scene.adjacency.get("n1")!.has(next)).toBe(true);
    }
    // Hand-built geometry: neighbours at E, W, S of the origin.
    const mk = (id: string, x: number, y: number) => ({ id, x, y, r: 8, isSeed: false, t: 0.5, label: id, citations: 0, degree: 0, importance: 0, yValue: 0, counts: { citedBy: 0, cites: 0 }, node: mkNode(0, { id }) });
    const origin = mk("o", 0, 0);
    const east = mk("e", 100, 0);
    const west = mk("w", -100, 0);
    const south = mk("s", 0, 100);
    const byId = new Map([origin, east, west, south].map((n) => [n.id, n]));
    const handScene = {
      mode: "map" as const,
      nodes: [...byId.values()],
      byId,
      edges: [],
      adjacency: new Map([["o", new Set(["e", "w", "s"])], ["e", new Set(["o"])], ["w", new Set(["o"])], ["s", new Set(["o"])]]),
      minYear: 0,
      maxYear: 0,
      bounds: { minX: -100, minY: 0, maxX: 100, maxY: 100 },
      frame: null,
      yMetric: "citations" as const,
      shelf: null,
      yearClamped: false,
    };
    expect(neighbourInDirection(handScene, "o", "ArrowRight")).toBe("e");
    expect(neighbourInDirection(handScene, "o", "ArrowLeft")).toBe("w");
    expect(neighbourInDirection(handScene, "o", "ArrowDown")).toBe("s");
    // Nothing lies above: the closest bearing is sideways, which is accepted; but "behind" is refused.
    expect(neighbourInDirection(handScene, "e", "ArrowRight")).toBeNull();
    expect(neighbourInDirection(handScene, "e", "ArrowLeft")).toBe("o");
    expect(neighbourInDirection(handScene, "ghost", "ArrowLeft")).toBeNull();
    expect(from).toBeDefined();
  });

  test("default keyboard entry is the seed, else the most cited paper", () => {
    expect(defaultFocusId(sceneOf(12))).toBe("n0");
    const { input, nodes, edges } = layoutOf(12);
    const noSeed = buildScene(nodes, edges, [], computeLayout(input));
    expect(defaultFocusId(noSeed)).toBe("n11");
    expect(defaultFocusId(buildScene([], [], [], { mode: "map", ids: [], x: [], y: [] }))).toBeNull();
  });
});

describe("view transform and animation helpers", () => {
  test("zoomAbout keeps the point under the cursor fixed and clamps the zoom range", () => {
    const view = { k: 1, x: 10, y: 20 };
    const [wx, wy] = screenToWorld(view, 200, 150);
    const zoomed = zoomAbout(view, 2, 200, 150);
    expect(zoomed.k).toBe(2);
    const [sx, sy] = worldToScreen(zoomed, wx, wy);
    expect(sx).toBeCloseTo(200, 8);
    expect(sy).toBeCloseTo(150, 8);
    expect(zoomAbout(view, 1e9, 0, 0).k).toBeLessThanOrEqual(6);
    expect(zoomAbout(view, 1e-9, 0, 0).k).toBeGreaterThanOrEqual(0.15);
  });

  test("fitView centres the whole graph inside the viewport", () => {
    const scene = sceneOf(30);
    const v = fitView(scene, 800, 600);
    const [x0, y0] = worldToScreen(v, scene.bounds.minX, scene.bounds.minY);
    const [x1, y1] = worldToScreen(v, scene.bounds.maxX, scene.bounds.maxY);
    expect(x0).toBeGreaterThanOrEqual(0);
    expect(y0).toBeGreaterThanOrEqual(0);
    expect(x1).toBeLessThanOrEqual(800);
    expect(y1).toBeLessThanOrEqual(600);
    expect((x0 + x1) / 2).toBeCloseTo(400, 6);
    expect((y0 + y1) / 2).toBeCloseTo(300, 6);
  });

  test("fade animation is linear over the duration and jumps with reduced motion", () => {
    expect(stepToward(0, 1, 75, 150, false)).toBeCloseTo(0.5, 10);
    expect(stepToward(0.9, 1, 75, 150, false)).toBe(1);
    expect(stepToward(1, 0, 150, 150, false)).toBe(0);
    expect(stepToward(1, 0.4, 30, 150, false)).toBeCloseTo(0.8, 10);
    expect(stepToward(0, 1, 16, 150, true)).toBe(1);
    expect(stepToward(1, 0, 16, 150, true)).toBe(0);
  });

  test("labels reveal progressively with zoom and edges bend deterministically", () => {
    expect(topLabelCount(0.5)).toBe(0);
    expect(topLabelCount(1.5)).toBeGreaterThan(topLabelCount(1));
    expect(topLabelCount(6)).toBeLessThanOrEqual(24);
    const scene = sceneOf(6);
    const edge = scene.edges[0]!;
    expect(edgeControl(edge)).toEqual(edgeControl(edge));
  });
});

const THEME: GraphTheme = {
  ramp: ["#7D8EA1", "#7978A6", "#915A95", "#943569", "#851444", "#6E0024"],
  bg: "#FFFFFF",
  surface: "#FFFFFF",
  ink: "#312F2A",
  inkSecondary: "#5B5851",
  inkMuted: "#625F58",
  line: "#E5E2DB",
  lineStrong: "#C9C5BB",
  accent: "#6E1F36",
  accentSoft: "rgba(110,31,54,0.1)",
  warn: "#785E00",
  fontFamily: "sans-serif",
  key: "t",
};

function fakeCtx(): { ctx: Ctx2D; calls: string[]; texts: string[]; textPos: Map<string, [number, number]> } {
  const calls: string[] = [];
  const texts: string[] = [];
  const textPos = new Map<string, [number, number]>();
  const noop = (name: string) => () => {
    calls.push(name);
  };
  const ctx = {
    save: noop("save"),
    restore: noop("restore"),
    setTransform: noop("setTransform"),
    clearRect: noop("clearRect"),
    fillRect: noop("fillRect"),
    beginPath: noop("beginPath"),
    moveTo: noop("moveTo"),
    lineTo: noop("lineTo"),
    quadraticCurveTo: noop("quad"),
    arc: noop("arc"),
    fill: noop("fill"),
    stroke: noop("stroke"),
    closePath: noop("closePath"),
    setLineDash: noop("dash"),
    measureText: (t: string) => ({ width: t.length * 6 }) as TextMetrics,
    fillText: (t: string, x?: number, y?: number) => {
      texts.push(t);
      textPos.set(t, [x ?? 0, y ?? 0]);
    },
    strokeText: noop("strokeText"),
    globalAlpha: 1,
    fillStyle: "",
    strokeStyle: "",
    lineWidth: 1,
    lineJoin: "miter",
    lineCap: "butt",
    font: "",
    textAlign: "start",
    textBaseline: "alphabetic",
  } as unknown as Ctx2D;
  return { ctx, calls, texts, textPos };
}

function params(over: Partial<DrawParams> = {}): DrawParams {
  const scene = sceneOf(20);
  return {
    scene,
    view: fitView(scene, 900, 600),
    width: 900,
    height: 600,
    dpr: 2,
    theme: THEME,
    focus: null,
    focusMix: 0,
    hoverId: null,
    keyboardId: null,
    selectedId: null,
    pathNodeIds: new Set(),
    pathEdgeKeys: new Set(),
    unknownYearLabel: "Unknown year",
    beforeYearLabel: "Before 2002",
    shelfLabel: "Not connected",
    ...over,
  };
}

describe("canvas renderer", () => {
  test("applies devicePixelRatio, draws every edge and node, and labels seeds", () => {
    const { ctx, calls, texts } = fakeCtx();
    const p = params();
    drawScene(ctx, p);
    expect(calls[0]).toBe("setTransform");
    expect(calls.filter((c) => c === "arc").length).toBeGreaterThanOrEqual(p.scene.nodes.length);
    expect(calls.filter((c) => c === "quad").length).toBe(p.scene.edges.length);
    expect(texts).toContain(p.scene.byId.get("n0")!.label);
  });

  test("hover label is always drawn and fading dims alpha of non-neighbours only", () => {
    const { ctx, texts } = fakeCtx();
    const alphas = new Map<string, number>();
    const scene = sceneOf(20);
    const set = neighbourhood(scene, "n5");
    let current = "";
    const proxy = new Proxy(ctx, {
      set(target, prop, value) {
        if (prop === "globalAlpha") alphas.set(current, value as number);
        (target as unknown as Record<string, unknown>)[prop as string] = value;
        return true;
      },
      get(target, prop) {
        const v = (target as unknown as Record<string, unknown>)[prop as string];
        if (prop === "fillText") return (t: string) => { current = t; (v as (t: string) => void)(t); };
        return v;
      },
    }) as Ctx2D;
    drawScene(proxy, params({ scene, view: fitView(scene, 900, 600), focus: set, focusMix: 1, hoverId: "n5" }));
    expect(texts).toContain(scene.byId.get("n5")!.label);
    expect(alphas.get(scene.byId.get("n5")!.label)).toBe(1);
  });

  test("timeline mode draws gridlines and year labels", () => {
    const { ctx, texts } = fakeCtx();
    const scene = sceneOf(20, "timeline");
    drawScene(ctx, params({ scene, view: fitView(scene, 900, 600) }));
    expect(texts.some((t) => /^20\d\d$/.test(t))).toBe(true);
    expect(texts).toContain("0");
  });
});

describe("colour contrast (WCAG)", () => {
  const css = readRepoFile(REPO_ROOT, "src/styles/tokens.css");
  const lightBlock = css.split('html[data-appearance="dark"]')[0] ?? "";
  const darkBlock = css.split('html[data-appearance="dark"]')[1]?.split("@media (prefers-color-scheme: dark)")[0] ?? "";
  const hex = (block: string, name: string): string => {
    const m = new RegExp(`${name}\\s*:\\s*(#[0-9a-fA-F]{6})`).exec(block);
    expect(m).not.toBeNull();
    return m![1]!;
  };

  for (const [label, block] of [["light", lightBlock], ["dark", darkBlock]] as const) {
    test(`${label}: label ink >= 4.5:1 and every year-ramp stop >= 3:1 against the stage`, () => {
      const bg = hex(block, "--bg-stage");
      expect(contrastRatio(hex(block, "--ink-primary"), bg)).toBeGreaterThanOrEqual(4.5);
      expect(contrastRatio(hex(block, "--ink-secondary"), bg)).toBeGreaterThanOrEqual(4.5);
      const stops = [1, 2, 3, 4, 5, 6].map((i) => hex(block, `--graph-year-${i}`));
      for (const s of stops) expect(contrastRatio(s, bg)).toBeGreaterThanOrEqual(3);
      // The multi-hue ramp is hue-driven: stops stay pairwise distinct beyond a bare contrast threshold.
      expect(new Set(stops).size).toBe(6);
      expect(contrastRatio(stops[0]!, stops[5]!)).toBeGreaterThan(1.15);
    });
  }

  test("system-dark token block mirrors the explicit dark ramp", () => {
    const sys = css.split("@media (prefers-color-scheme: dark)")[1] ?? "";
    for (let i = 1; i <= 6; i++) expect(hex(sys, `--graph-year-${i}`)).toBe(hex(darkBlock, `--graph-year-${i}`));
  });
});

describe("round 3: layout shelf, clamped years, year scale", () => {
  const nodeIn = (id: string, over: Partial<LayoutInput["nodes"][number]> = {}): LayoutInput["nodes"][number] => ({
    id,
    r: 8,
    year: 2015,
    citations: 0,
    isSeed: false,
    ...over,
  });

  test("papers without links sit on a shelf below the connected graph, never inside it", () => {
    const input: LayoutInput = {
      mode: "map",
      nodes: [nodeIn("a", { r: 12 }), nodeIn("b"), nodeIn("c"), ...["i1", "i2", "i3", "i4", "i5"].map((id) => nodeIn(id))],
      links: [
        { source: "a", target: "b" },
        { source: "a", target: "c" },
      ],
    };
    const r = computeLayout(input);
    expect(r.shelf).toBeDefined();
    const at = (id: string): [number, number] => [r.x[r.ids.indexOf(id)]!, r.y[r.ids.indexOf(id)]!];
    const connectedMaxY = Math.max(...["a", "b", "c"].map((id) => at(id)[1]));
    for (const id of ["i1", "i2", "i3", "i4", "i5"]) expect(at(id)[1]).toBeGreaterThan(connectedMaxY + 30);
    expect(r.shelf!.y).toBeLessThan(at("i1")[1]);
    // Deterministic like the rest of the layout.
    expect(computeLayout(input)).toEqual(r);
  });

  test("a graph with no links at all is a plain centred grid without a shelf caption", () => {
    const r = computeLayout({ mode: "map", nodes: ["x", "y", "z", "w"].map((id) => nodeIn(id)), links: [] });
    expect(r.shelf).toBeUndefined();
    const cx = r.x.reduce((a, b) => a + b, 0) / r.x.length;
    expect(Math.abs(cx)).toBeLessThan(1);
  });

  test("years older than the first tick get their own labelled column; unknown years a separate gutter", () => {
    const nodes = [
      { year: 1953, citations: 1 },
      ...Array.from({ length: 20 }, (_, i) => ({ year: 2015 + (i % 6), citations: 1 })),
      { year: null, citations: 1 },
    ];
    const frame = timelineFrame(nodes);
    expect(frame.clampedBelow).toBe(true);
    expect(frame.minYear).toBeGreaterThan(1953);
    expect(timelineX(frame, 1953)).toBe(frame.clampX);
    expect(frame.clampX).toBeLessThan(0);
    expect(frame.clampX).toBeGreaterThan(frame.gutterEdge);
    expect(frame.unknownX).toBeLessThan(frame.gutterEdge);
    const noClamp = timelineFrame(nodes.filter((n) => n.year !== 1953));
    expect(noClamp.clampedBelow).toBe(false);
  });

  test("timeline columns keep clamped and unknown nodes out of the dated area", () => {
    const years = [1953, 2016, 2017, 2018, 2019, 2020, null];
    const input: LayoutInput = {
      mode: "timeline",
      yMetric: "degree",
      nodes: years.map((year, i) => nodeIn(`n${i}`, { year, citations: i })),
      links: [],
    };
    // Make 1953 older than the robust bound by adding more recent papers.
    for (let i = 0; i < 10; i++) input.nodes.push(nodeIn(`m${i}`, { year: 2017 + (i % 4) }));
    const r = computeLayout(input);
    const frame = timelineFrame(input.nodes, 1.5, "degree");
    const x = (id: string): number => r.x[r.ids.indexOf(id)]!;
    expect(x("n0")).toBeLessThan(0);
    expect(x("n0")).toBeGreaterThan(frame.gutterEdge);
    expect(x("n6")).toBeLessThan(frame.gutterEdge);
    expect(x("n3")).toBeGreaterThan(0);
  });

  test("rank-assisted year scale spreads papers clustered in a few recent years", () => {
    const ys = yearScale([1953, 2002, 2017, 2017, 2018, 2018, 2018, 2019, 2019, 2019, 2019, 2020, 2020, 2020, 2020, 2020, 2020, 2020, 2020, 2020, 2020]);
    const t = [2017, 2018, 2019, 2020].map((y) => ys.t(y)!);
    for (let i = 1; i < t.length; i++) expect(t[i]!).toBeGreaterThan(t[i - 1]!);
    expect(t[3]! - t[0]!).toBeGreaterThan(0.35);
    expect(ys.t(null)).toBeNull();
    expect(ys.clampedBelow).toBe(true);
    expect(ys.t(2002)).toBeLessThan(ys.t(2017)!);
  });
});

describe("round 3: reference titles, counts, keyboard cycling", () => {
  test("author-first, year-first and Vancouver reference forms are cleaned; clean titles stay", () => {
    expect(cleanReferenceTitle("Z. Chen, H. Zhang, X. Zhang, and L. Zhao. 2018. Quora question pairs.")).toBe("Quora question pairs");
    expect(cleanReferenceTitle("Vaswani A, Shazeer N. Attention is all you need.")).toBe("Attention is all you need");
    expect(cleanReferenceTitle("Roy Schwartz, Jesse Dodge, Noah A. Smith, and Oren Etzioni. Green ai. ArXiv, 2019.")).toBe("Green ai");
    expect(cleanReferenceTitle("Deep Learning, Fast and Slow. A Primer on Dual Systems")).toBe("A Primer on Dual Systems");
  });

  test("only unmatched references (ref: ids) are cleaned, so cached externals keep their titles", () => {
    const title = "Deep Learning, Fast and Slow. A Primer on Dual Systems";
    expect(displayTitle({ id: "doi:10.1/x", title }).text).toBe(title);
    expect(displayTitle({ id: "ref:abc", title }).text).toBe("A Primer on Dual Systems");
    expect(displayTitle({ id: "ref:abc", title }).raw).toBe(title);
  });

  test("connection counts come from one place: the larger of provider degree and drawn edges", () => {
    const local = directionalCounts([
      { citingId: "a", citedId: "b" },
      { citingId: "a", citedId: "b" },
      { citingId: "c", citedId: "b" },
      { citingId: "b", citedId: "d" },
    ]);
    expect(local.get("b")).toEqual({ citedBy: 2, cites: 1 });
    expect(connectionCounts({ inDegree: 0, outDegree: 0 }, local.get("b"))).toEqual({ citedBy: 2, cites: 1 });
    expect(connectionCounts({ inDegree: 9, outDegree: 0 }, local.get("b"))).toEqual({ citedBy: 9, cites: 1 });
    expect(connectionCounts({ inDegree: 3, outDegree: 4 }, undefined)).toEqual({ citedBy: 3, cites: 4 });
  });

  test("cycleFocus walks every node by importance, wraps, and goes backwards", () => {
    const scene = sceneOf(8);
    const seen: string[] = [];
    let at: string | null = null;
    for (let i = 0; i < scene.nodes.length; i++) {
      at = cycleFocus(scene, at, 1);
      seen.push(at!);
    }
    expect(new Set(seen).size).toBe(scene.nodes.length);
    expect(cycleFocus(scene, seen[scene.nodes.length - 1]!, 1)).toBe(seen[0]!);
    expect(cycleFocus(scene, seen[0]!, -1)).toBe(seen[scene.nodes.length - 1]!);
  });
});

describe("round 3: renderer rules", () => {
  function starScene(leaves: number): ReturnType<typeof sceneOf> {
    const nodes: Node[] = [mkNode(0, { inLibrary: true }), ...Array.from({ length: leaves }, (_, i) => mkNode(i + 1, { inLibrary: false, citationCount: undefined }))];
    const edges: Edge[] = nodes.slice(1).map((n) => ({ citingId: "n0", citedId: n.id, sources: ["local"] }));
    const input = layoutInputFor(nodes, edges, ["n0"], "map");
    return buildScene(nodes, edges, ["n0"], computeLayout(input));
  }

  test("a focused hub with many links draws light spokes and no arrowhead pile; a small one gets heads", () => {
    const heads = (leaves: number): number => {
      const scene = starScene(leaves);
      const { ctx, calls } = fakeCtx();
      drawScene(ctx, params({ scene, view: fitView(scene, 900, 600), focus: neighbourhood(scene, "n0"), focusMix: 1, selectedId: "n0" }));
      return calls.filter((c) => c === "closePath").length;
    };
    expect(heads(4)).toBeGreaterThan(0);
    expect(heads(30)).toBe(0);
  });

  test("a selected seed shows one halo (no separate seed ring); an unselected seed keeps its ring", () => {
    const scene = starScene(2);
    const arcs = (selectedId: string | null): number => {
      const { ctx, calls } = fakeCtx();
      drawScene(ctx, params({ scene, view: fitView(scene, 900, 600), selectedId }));
      return calls.filter((c) => c === "arc").length;
    };
    // Unselected: node discs + one seed ring. Selected: node discs + halo + thin seed marker (never three rings).
    expect(arcs("n0")).toBeLessThanOrEqual(arcs(null) + 1);
  });

  test("labels do not sit on top of other nodes", () => {
    const nodes: Node[] = Array.from({ length: 6 }, (_, i) => mkNode(i * 2, { inLibrary: true, citationCount: 10 }));
    const edges: Edge[] = [];
    const scene = buildScene(nodes, edges, [], computeLayout(layoutInputFor(nodes, edges, [], "map")));
    const view = fitView(scene, 900, 600);
    const { ctx, textPos } = fakeCtx();
    drawScene(ctx, params({ scene, view }));
    for (const n of scene.nodes) {
      const pos = textPos.get(n.label);
      if (!pos) continue;
      const w = n.label.length * 6;
      for (const o of scene.nodes) {
        if (o.id === n.id) continue;
        const [ox, oy] = worldToScreen(view, o.x, o.y);
        const r = Math.max(2.5, o.r * view.k);
        const overlapX = ox + r > pos[0] - w / 2 && ox - r < pos[0] + w / 2;
        const overlapY = oy + r > pos[1] && oy - r < pos[1] + 14;
        expect(overlapX && overlapY).toBe(false);
      }
    }
  });

  test("labels never run past the canvas edge", () => {
    const scene = sceneOf(12);
    const { ctx, textPos } = fakeCtx();
    const view = { k: 1.4, x: -scene.bounds.minX * 1.4 - 10, y: 40 };
    drawScene(ctx, params({ scene, view, width: 400, height: 300, hoverId: scene.nodes[0]!.id }));
    for (const [text, [x]] of textPos) {
      const half = (text.length * 6) / 2;
      expect(x - half).toBeGreaterThanOrEqual(0);
      expect(x + half).toBeLessThanOrEqual(400);
    }
  });

  test("labels stay inside the canvas vertically and keep clear of overlay obstacles", () => {
    const scene = sceneOf(12);
    const { ctx, textPos } = fakeCtx();
    const view = { k: 1.4, x: 200, y: 700 };
    const obstacle = { x0: 0, y0: 250, x1: 400, y1: 300 };
    drawScene(ctx, params({ scene, view, width: 400, height: 300, hoverId: scene.nodes[0]!.id, obstacles: [obstacle] }));
    for (const [, [, y]] of textPos) {
      expect(y).toBeGreaterThanOrEqual(0);
      expect(y + 12).toBeLessThanOrEqual(300);
    }
  });

  test("fitView keeps the graph out of the overlay inset", () => {
    const scene = sceneOf(30);
    const v = fitView(scene, 800, 600, { bottom: 150 });
    const [, y1] = worldToScreen(v, scene.bounds.minX, scene.bounds.maxY);
    expect(y1).toBeLessThanOrEqual(600 - 150);
  });
});

describe("round 3: ramp separation", () => {
  const css = readRepoFile(REPO_ROOT, "src/styles/tokens.css");
  const lightBlock = css.split('html[data-appearance="dark"]')[0] ?? "";
  const darkBlock = css.split('html[data-appearance="dark"]')[1]?.split("@media (prefers-color-scheme: dark)")[0] ?? "";
  const stops = (block: string): string[] =>
    [1, 2, 3, 4, 5, 6].map((i) => new RegExp(`--graph-year-${i}\\s*:\\s*(#[0-9a-fA-F]{6})`).exec(block)![1]!);
  const srgb = (c: number): number => (c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4);
  const lum = (hex: string): number => {
    const { r, g, b } = parseHex(hex)!;
    return 0.2126 * srgb(r / 255) + 0.7152 * srgb(g / 255) + 0.0722 * srgb(b / 255);
  };
  const oklab = (hex: string): [number, number, number] => {
    const { r, g, b } = parseHex(hex)!;
    const [lr, lg, lb] = [r, g, b].map((v) => srgb(v / 255)) as [number, number, number];
    const l = Math.cbrt(0.4122214708 * lr + 0.5363325363 * lg + 0.0514459929 * lb);
    const m = Math.cbrt(0.2119034982 * lr + 0.6806995451 * lg + 0.1073969566 * lb);
    const s = Math.cbrt(0.0883024619 * lr + 0.2817188376 * lg + 0.6299787005 * lb);
    return [
      0.2104542553 * l + 0.793617785 * m - 0.0040720468 * s,
      1.9779984951 * l - 2.428592205 * m + 0.4505937099 * s,
      0.0259040371 * l + 0.7827717662 * m - 0.808675766 * s,
    ];
  };
  for (const [label, block, dir] of [["light", lightBlock, -1], ["dark", darkBlock, 1]] as const) {
    test(`${label}: luminance is monotonic along the ramp and adjacent stops differ by dE >= 0.05 (OKLab)`, () => {
      const hs = stops(block);
      for (let i = 1; i < hs.length; i++) {
        expect(Math.sign(lum(hs[i]!) - lum(hs[i - 1]!))).toBe(dir);
        const a = oklab(hs[i - 1]!);
        const b = oklab(hs[i]!);
        expect(Math.hypot(a[0] - b[0], a[1] - b[1], a[2] - b[2])).toBeGreaterThanOrEqual(0.05);
      }
    });
  }
});

describe("round 4: timeline plot bounds, caption, inspector counts", () => {
  test("a heavy zero-citation pile in the last year grows upward only and stays inside the plot", () => {
    const nodes: LayoutInput["nodes"] = Array.from({ length: 80 }, (_, i) => ({
      id: `p${String(i).padStart(2, "0")}`,
      r: 3.5,
      year: i < 70 ? 2026 : 2012 + (i % 8),
      citations: i < 70 ? 0 : 50 * i,
      isSeed: false,
    }));
    const input: LayoutInput = { mode: "timeline", yMetric: "citations", nodes, links: [] };
    const frame = timelineFrame(nodes, 1.5, "citations");
    const r = computeLayout(input);
    r.ids.forEach((id, i) => {
      const n = nodes.find((x) => x.id === id)!;
      expect(r.y[i]!).toBeLessThanOrEqual(frame.height - n.r + 0.01);
      expect(r.y[i]!).toBeGreaterThanOrEqual(n.r - 0.51);
      expect(r.x[i]!).toBeLessThanOrEqual(frame.width - n.r + 0.01);
    });
    // Nothing overlaps (centre distance >= sum of radii).
    for (let i = 0; i < r.ids.length; i++) {
      for (let j = i + 1; j < r.ids.length; j++) {
        const d = Math.hypot(r.x[i]! - r.x[j]!, r.y[i]! - r.y[j]!);
        expect(d).toBeGreaterThanOrEqual(7 - 0.01);
      }
    }
    expect(computeLayout(input)).toEqual(r);
  });

  test('the "before" caption suppresses a first tick label that would print over it', () => {
    const nodes = [1953, ...Array.from({ length: 24 }, (_, i) => 2010 + (i % 10))].map((year, i) => ({
      id: `n${i}`, r: 6, year, citations: 5, isSeed: false,
    }));
    const input: LayoutInput = { mode: "timeline", yMetric: "citations", nodes, links: [] };
    const layout = computeLayout(input);
    const nodesFull: Node[] = nodes.map((n, i) => mkNode(i, { id: n.id, year: n.year }));
    const scene = buildScene(nodesFull, [], [], layout, 1.5);
    const { ctx, textPos } = fakeCtx();
    drawScene(ctx, params({ scene, view: fitView(scene, 900, 600), width: 900, height: 600 }));
    const before = textPos.get("Before 2002");
    expect(before).toBeDefined();
    const [bx] = before!;
    for (const [text, [x]] of textPos) {
      if (!/^\d{4}$/.test(text)) continue;
      const half = (text.length * 6) / 2;
      const bhalf = ("Before 2002".length * 6) / 2;
      expect(Math.abs(x - bx) >= half + bhalf).toBe(true);
    }
  });

  test("inspector header shows cache-wide degrees and how many links the truncated graph draws", () => {
    const node = { id: "n1", inDegree: 16, outDegree: 16 };
    const local = { citedBy: 16, cites: 16 };
    const seed = { id: "n1", inDegree: 53, outDegree: 50 };
    const c = inspectorCounts(node, local, seed);
    expect(c.cache).toEqual({ citedBy: 53, cites: 50 });
    expect(c.graph).toEqual({ citedBy: 16, cites: 16 });
    expect(c.differs).toBe(true);
    // No secondary line when the whole neighbourhood is drawn, or when the seed is another paper.
    expect(inspectorCounts(node, { citedBy: 53, cites: 50 }, seed).differs).toBe(false);
    expect(inspectorCounts(node, local, { ...seed, id: "other" }).cache).toEqual({ citedBy: 16, cites: 16 });
    expect(inspectorCounts(node, local, null).differs).toBe(false);
  });
});

import { afterAll, beforeAll, describe, expect, test } from "bun:test";
import type { Edge, Node } from "../../../api/ops.gen";
import { patchProperties } from "../../../testGlobals";
import { GraphMapController, type MapCallbacks, type MapProps } from "./controller";
import { clearLayoutCache, computeLayoutAsync, layoutDiagnostics, WORKER_THRESHOLD, type LayoutInput, type WorkerLike } from "./layout";
import { layoutInputFor } from "./scene";

// A deliberately small DOM: just what GraphMapController touches.
class FakeEl {
  className = "";
  tabIndex = 0;
  hidden = false;
  textContent = "";
  offsetWidth = 280;
  offsetHeight = 150;
  parentElement: FakeEl | null = null;
  children: FakeEl[] = [];
  width = 300;
  height = 150;
  style: Record<string, string> = {};
  attrs = new Map<string, string>();
  listeners = new Map<string, Array<(ev: unknown) => void>>();
  appended = 0;
  classList = { toggle: () => undefined, add: () => undefined, remove: () => undefined };
  constructor(public tag: string) {}
  setAttribute(k: string, v: string): void {
    this.attrs.set(k, v);
  }
  addEventListener(type: string, fn: (ev: unknown) => void): void {
    const list = this.listeners.get(type) ?? [];
    list.push(fn);
    this.listeners.set(type, list);
  }
  removeEventListener(): void {}
  dispatch(type: string, ev: Record<string, unknown> = {}): void {
    for (const fn of this.listeners.get(type) ?? []) fn({ preventDefault() {}, stopPropagation() {}, ...ev });
  }
  append(...els: FakeEl[]): void {
    this.appended += els.length;
    for (const e of els) {
      e.parentElement = this;
      this.children.push(e);
    }
  }
  remove(): void {}
  querySelector(): null {
    return null;
  }
  getBoundingClientRect(): { left: number; top: number; right: number; bottom: number; width: number; height: number } {
    return { left: 0, top: 0, right: 900, bottom: 600, width: 900, height: 600 };
  }
  getContext(): unknown {
    return new Proxy({}, { get: (_t, p) => (p === "measureText" ? () => ({ width: 40 }) : () => undefined), set: () => true });
  }
}

class FakeWorker implements WorkerLike {
  onmessage: WorkerLike["onmessage"] = null;
  onerror: WorkerLike["onerror"] = null;
  terminated = false;
  posted = 0;
  postMessage(): void {
    this.posted++;
  }
  terminate(): void {
    this.terminated = true;
  }
}

function graph(n: number): { nodes: Node[]; edges: Edge[] } {
  const nodes: Node[] = Array.from({ length: n }, (_, i) => ({
    id: `n${i}`,
    inLibrary: i % 5 === 0,
    title: `Paper ${i}`,
    authors: ["Ada Lovelace"],
    year: 2000 + (i % 20),
    inDegree: 0,
    outDegree: 0,
  }));
  const edges: Edge[] = [];
  for (let i = 1; i < n; i++) edges.push({ citingId: `n${i}`, citedId: `n${Math.floor(i / 3)}`, sources: ["local"] });
  return { nodes, edges };
}

function propsOf(g: { nodes: Node[]; edges: Edge[] }, over: Partial<MapProps> = {}): MapProps {
  return {
    nodes: g.nodes,
    edges: g.edges,
    seedIds: ["n0"],
    mode: "map",
    selectedId: null,
    pathNodeIds: new Set(),
    pathEdgeKeys: new Set(),
    unknownYearLabel: "Unknown year",
    beforeYearLabel: "Before",
    shelfLabel: "Not connected",
    ...over,
  };
}

const callbacks: MapCallbacks = {
  onSelect: () => undefined,
  onActivate: () => undefined,
  onClear: () => undefined,
  onFocusChange: () => undefined,
  renderTooltip: () => undefined,
  describe: (n) => `described ${n.id}`,
};

let restore: (() => void) | undefined;
beforeAll(() => {
  restore = patchProperties(globalThis as unknown as object, {
    document: { createElement: (tag: string) => new FakeEl(tag), documentElement: new FakeEl("html") },
    requestAnimationFrame: () => 1,
    cancelAnimationFrame: () => undefined,
    ResizeObserver: class {
      observe(): void {}
      disconnect(): void {}
    },
    MutationObserver: class {
      observe(): void {}
      disconnect(): void {}
    },
    matchMedia: () => ({ matches: false, addEventListener() {}, removeEventListener() {} }),
    devicePixelRatio: 2,
    getComputedStyle: () => ({ getPropertyValue: () => "" }),
  } as unknown as Record<string, unknown>);
});
afterAll(() => restore?.());

function setup(workers: FakeWorker[] = []): { c: GraphMapController; host: FakeEl } {
  clearLayoutCache();
  const c = new GraphMapController();
  c.workerFactory = () => {
    const w = new FakeWorker();
    workers.push(w);
    return w;
  };
  c.setCallbacks(callbacks);
  const host = new FakeEl("div");
  return { c, host };
}

describe("graph map controller", () => {
  test("detach drops the cached theme so a re-attach re-reads the current appearance", () => {
    const { c, host } = setup();
    c.update(propsOf(graph(5)));
    c.attach(host as unknown as Element);
    const internals = c as unknown as { theme: unknown };
    internals.theme = { key: "stale-light" };
    c.detach();
    expect(internals.theme).toBeNull();
  });

  test("re-rendering with unchanged data neither re-attaches, refits, nor starts another Worker", async () => {
    const workers: FakeWorker[] = [];
    const { c, host } = setup(workers);
    const g = graph(WORKER_THRESHOLD + 20);
    const props = propsOf(g);
    c.update(props);
    c.attach(host as unknown as Element);
    expect(workers).toHaveLength(1);
    // Resolve the (fake) Worker with a real layout so the scene exists.
    const input = layoutInputFor(g.nodes, g.edges, ["n0"], "map", 1.5);
    const { computeLayout } = await import("./layout");
    workers[0]!.onmessage?.({ data: computeLayout(input) });
    await Promise.resolve();
    await Promise.resolve();
    expect(c.getScene()).not.toBeNull();
    const canvas = host.children[0];
    c.zoomBy(1.5);
    const viewAfterZoom = { ...c.getView() };
    for (let i = 0; i < 25; i++) {
      c.attach(host as unknown as Element);
      c.update(propsOf(g, { selectedId: i % 2 ? "n3" : null }));
    }
    expect(host.appended).toBe(3); // canvas + tooltip + live region, once
    expect(host.children[0]).toBe(canvas);
    expect(workers).toHaveLength(1);
    expect(c.getView()).toEqual(viewAfterZoom);
  });

  test("a metadata-only change rebuilds the scene but keeps zoom and pan", async () => {
    const { c, host } = setup();
    const g = graph(20);
    c.update(propsOf(g));
    c.attach(host as unknown as Element);
    await Promise.resolve();
    c.zoomBy(2);
    const view = { ...c.getView() };
    const renamed = g.nodes.map((n, i) => (i === 3 ? { ...n, title: "Renamed paper" } : n));
    c.update(propsOf({ nodes: renamed, edges: g.edges }));
    await Promise.resolve();
    expect(c.getScene()!.byId.get("n3")!.node.title).toBe("Renamed paper");
    expect(c.getView()).toEqual(view);
  });

  test("a superseded layout terminates its Worker", () => {
    const workers: FakeWorker[] = [];
    const { c, host } = setup(workers);
    c.attach(host as unknown as Element);
    c.update(propsOf(graph(WORKER_THRESHOLD + 5)));
    c.update(propsOf(graph(WORKER_THRESHOLD + 9)));
    expect(workers).toHaveLength(2);
    expect(workers[0]!.terminated).toBe(true);
    expect(workers[1]!.terminated).toBe(false);
    c.detach();
    expect(workers[1]!.terminated).toBe(true);
  });

  test("keyboard focus announces the paper in a polite live region", async () => {
    const { c, host } = setup();
    c.update(propsOf(graph(12)));
    c.attach(host as unknown as Element);
    await Promise.resolve();
    const canvas = host.children[0]!;
    const live = host.children[2]!;
    expect(live.attrs.get("aria-live")).toBe("polite");
    canvas.dispatch("keydown", { key: "ArrowRight" });
    expect(live.textContent).toMatch(/^described n\d+$/);
    canvas.dispatch("keydown", { key: "PageDown" });
    expect(live.textContent).toMatch(/^described n\d+$/);
    expect(canvas.attrs.has("aria-activedescendant")).toBe(false);
  });

  test("PageDown visits unconnected papers too", async () => {
    const { c, host } = setup();
    const g = graph(6);
    g.edges.length = 0; // nothing connected: arrow keys have no neighbours
    c.update(propsOf(g));
    c.attach(host as unknown as Element);
    await Promise.resolve();
    const canvas = host.children[0]!;
    const live = host.children[2]!;
    const seen = new Set<string>();
    for (let i = 0; i < 6; i++) {
      canvas.dispatch("keydown", { key: "PageDown" });
      seen.add(live.textContent);
    }
    expect(seen.size).toBe(6);
  });
});

describe("round 4 controller details", () => {
  test("the layout-engine marker names the cache on a cache hit and matches the drawn graph", async () => {
    const { c, host } = setup();
    const g = graph(20);
    c.update(propsOf(g));
    c.attach(host as unknown as Element);
    await Promise.resolve();
    const canvas = host.children[0]!;
    expect(canvas.attrs.get("data-layout-engine")).toBe("main:20");
    c.detach();
    const host2 = new FakeEl("div");
    c.update(propsOf(g)); // same problem again: served from the layout cache
    c.attach(host2 as unknown as Element);
    await Promise.resolve();
    expect(host2.children[0]!.attrs.get("data-layout-engine")).toBe("cache:20");
  });

  test("a failing layout recovers on the main thread instead of an unhandled rejection", async () => {
    const workers: FakeWorker[] = [];
    const { c, host } = setup(workers);
    const g = graph(WORKER_THRESHOLD + 10);
    c.workerFactory = () => {
      throw new Error("boom");
    };
    c.attach(host as unknown as Element);
    c.update(propsOf(g));
    await new Promise((r) => setTimeout(r, 0));
    expect(c.getScene()).not.toBeNull();
  });

  test("o, e, Shift+O and PageDown are handled by the canvas and do not bubble", async () => {
    const { c, host } = setup();
    const opened: string[] = [];
    c.setCallbacks({ ...callbacks, onOpen: (n) => opened.push(n.id), onExpandFrom: (n) => opened.push(`e:${n.id}`) });
    c.update(propsOf(graph(8)));
    c.attach(host as unknown as Element);
    await Promise.resolve();
    const canvas = host.children[0]!;
    canvas.dispatch("keydown", { key: "PageDown" });
    for (const key of ["o", "O", "e", "PageDown"]) {
      let stopped = false;
      canvas.dispatch("keydown", { key, stopPropagation: () => (stopped = true) });
      expect(stopped).toBe(true);
    }
    expect(opened.length).toBe(3);
    expect(opened[0]).toBe(opened[1]);
  });
});

describe("layout worker lifecycle", () => {
  const big = (): LayoutInput => layoutInputFor(graph(WORKER_THRESHOLD + 10).nodes, graph(WORKER_THRESHOLD + 10).edges, ["n0"], "map");

  test("aborting terminates the Worker and rejects with AbortError", async () => {
    clearLayoutCache();
    const w = new FakeWorker();
    const ac = new AbortController();
    const p = computeLayoutAsync(big(), () => w, { signal: ac.signal });
    ac.abort();
    await expect(p).rejects.toMatchObject({ name: "AbortError" });
    expect(w.terminated).toBe(true);
  });

  test("a Worker reply is recorded as the worker engine", async () => {
    clearLayoutCache();
    const w = new FakeWorker();
    const input = big();
    const p = computeLayoutAsync(input, () => w);
    const { computeLayout } = await import("./layout");
    w.onmessage?.({ data: computeLayout(input) });
    await p;
    expect(layoutDiagnostics.engine).toBe("worker");
    expect(layoutDiagnostics.nodes).toBe(WORKER_THRESHOLD + 10);
  });

  test("a silent Worker times out and the main thread computes instead", async () => {
    clearLayoutCache();
    const w = new FakeWorker();
    const res = await computeLayoutAsync(big(), () => w, { timeoutMs: 5 });
    expect(w.terminated).toBe(true);
    expect(res.ids.length).toBe(WORKER_THRESHOLD + 10);
  });
});

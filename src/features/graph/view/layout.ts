import {
  forceCollide,
  forceLink,
  forceManyBody,
  forceSimulation,
  forceX,
  forceY,
  type SimulationLinkDatum,
  type SimulationNodeDatum,
} from "d3-force";
import { logCitations, yearRange } from "./scales";

export type LayoutMode = "map" | "timeline";

/** Fixed number of simulation ticks: results never depend on wall-clock convergence. */
export const MAP_TICKS = 300;
export const TIMELINE_TICKS = 220;
/** Above this many nodes the layout runs off the main thread when a Worker is available. */
export const WORKER_THRESHOLD = 150;

export interface LayoutNodeInput {
  id: string;
  /** Visual radius in world units (collision radius is derived from it). */
  r: number;
  year: number | null;
  /** Timeline y value (provider citations or local degree, see `LayoutInput.yMetric`). */
  citations: number;
  isSeed: boolean;
}

export interface LayoutLinkInput {
  source: string;
  target: string;
}

export type YMetric = "citations" | "degree";

export interface LayoutInput {
  mode: LayoutMode;
  /** What `LayoutNodeInput.citations` measures on the timeline y axis. */
  yMetric?: YMetric;
  /** Viewport aspect ratio (width / height, bucketed) the timeline frame should fill. */
  aspect?: number;
  nodes: LayoutNodeInput[];
  links: LayoutLinkInput[];
}

export interface LayoutResult {
  mode: LayoutMode;
  ids: string[];
  x: number[];
  y: number[];
  /** Map only: top-left of the shelf holding papers without any link, when connected papers exist too. */
  shelf?: { x: number; y: number };
}

export interface TimelineFrame {
  minYear: number;
  maxYear: number;
  width: number;
  height: number;
  maxLog: number;
  /** x of the "unknown year" gutter centre (left of the oldest year). */
  unknownX: number;
  /** x of the divider between the unknown-year gutter and the year axis. */
  gutterEdge: number;
  /** Left bound of the unknown-year gutter. */
  gutterMinX: number;
  /** True when some years lie below `minYear`; they share a separate column left of the first year. */
  clampedBelow: boolean;
  /** x of the clamped-years column centre. */
  clampX: number;
  hasUnknown: boolean;
  yMetric: YMetric;
}

const GUTTER_CENTER = -190;
const GUTTER_EDGE = -100;
const GUTTER_MIN_X = -290;
const CLAMP_X = -50;
const TIMELINE_WIDTH = 1000;

/** Buckets a viewport aspect ratio so tiny resizes never invalidate cached layouts. */
export function aspectBucket(width: number, height: number): number {
  if (!(width > 0) || !(height > 0)) return 1.5;
  return Math.min(3, Math.max(0.5, Math.round((width / height) * 4) / 4));
}

/** Axis frame shared by the timeline layout and the renderer (gridlines, labels). */
export function timelineFrame(
  nodes: ReadonlyArray<Pick<LayoutNodeInput, "year" | "citations">>,
  aspect = 1.5,
  yMetric: YMetric = "citations",
): TimelineFrame {
  const years = nodes.map((n) => n.year).filter((y): y is number => typeof y === "number");
  const nowYear = new Date().getFullYear();
  const range = yearRange(years);
  const minYear = years.length ? range.minYear : nowYear - 1;
  const maxYear = years.length ? range.maxYear : nowYear;
  const clampedBelow = years.some((y) => y < minYear);
  const hasUnknown = nodes.some((n) => typeof n.year !== "number");
  // The plot is as tall as the stage allows (aspect-aware), so the fitted view uses the full height.
  const totalWidth = TIMELINE_WIDTH + (hasUnknown ? -GUTTER_MIN_X : clampedBelow ? 100 : 0);
  const height = Math.min(1300, Math.max(380, (totalWidth / aspect) * 0.93));
  // Headroom above the largest value; the domain is fitted to the data, not to a fixed ceiling.
  const maxLog = Math.max(0.6, ...nodes.map((n) => logCitations(n.citations))) * 1.08;
  return {
    minYear,
    maxYear,
    width: TIMELINE_WIDTH,
    height,
    maxLog,
    unknownX: GUTTER_CENTER,
    gutterEdge: GUTTER_EDGE,
    gutterMinX: GUTTER_MIN_X,
    clampedBelow,
    clampX: CLAMP_X,
    hasUnknown,
    yMetric,
  };
}

/** World x for a year in the timeline frame. */
export function timelineX(frame: TimelineFrame, year: number): number {
  if (frame.clampedBelow && year < frame.minYear) return frame.clampX;
  const span = Math.max(1, frame.maxYear - frame.minYear);
  return ((Math.max(year, frame.minYear) - frame.minYear) / span) * frame.width;
}

/** World y for a citation count in the timeline frame (log scale, larger = higher = smaller y). */
export function timelineY(frame: TimelineFrame, citations: number): number {
  return frame.height - (logCitations(citations) / frame.maxLog) * frame.height;
}

/** Small deterministic PRNG (mulberry32); used so d3's jiggle never depends on Math.random. */
export function seededRandom(seed: number): () => number {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function hashString(s: string): number {
  let h = 2166136261;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 16777619);
  }
  return h >>> 0;
}

/** Order-independent signature of a layout problem; identical graphs share cache entries. */
export function layoutSignature(input: LayoutInput): string {
  const nodes = [...input.nodes]
    .sort((a, b) => (a.id < b.id ? -1 : a.id > b.id ? 1 : 0))
    .map((n) => `${n.id}:${n.r.toFixed(2)}:${n.year ?? ""}:${n.isSeed ? 1 : 0}:${Math.round(n.citations)}`);
  const links = input.links
    .map((l) => (l.source < l.target ? `${l.source}>${l.target}` : `${l.target}>${l.source}`))
    .sort();
  const shape = input.mode === "timeline" ? `${input.yMetric ?? "citations"}@${input.aspect ?? 1.5}` : "";
  return `${input.mode}${shape}|${nodes.join(",")}|${links.join(",")}`;
}

interface SimNode extends SimulationNodeDatum {
  id: string;
  r: number;
}

function sortedNodes(input: LayoutInput): LayoutNodeInput[] {
  // Seeds first (they occupy the centre of the initial spiral), then by id; independent of arrival order.
  return [...input.nodes].sort((a, b) => {
    if (a.isSeed !== b.isSeed) return a.isSeed ? -1 : 1;
    return a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
  });
}

/**
 * Deterministic layout. Same input (in any order) always yields the same positions:
 * explicit phyllotaxis start, seeded PRNG for coincident nodes, fixed tick count.
 */
export function computeLayout(input: LayoutInput): LayoutResult {
  const nodes = sortedNodes(input);
  if (nodes.length === 0) return { mode: input.mode, ids: [], x: [], y: [] };

  const frame = input.mode === "timeline" ? timelineFrame(nodes, input.aspect ?? 1.5, input.yMetric ?? "citations") : null;
  const golden = Math.PI * (3 - Math.sqrt(5));
  const sim: SimNode[] = nodes.map((n, i) => {
    const rad = 14 * Math.sqrt(i + 0.5);
    return { id: n.id, r: n.r, x: rad * Math.cos(i * golden), y: rad * Math.sin(i * golden) };
  });
  const byId = new Map(sim.map((n) => [n.id, n]));
  const random = seededRandom(hashString(layoutSignature(input)));

  const alpha = 1 - Math.pow(0.001, 1 / (input.mode === "map" ? MAP_TICKS : TIMELINE_TICKS));
  let shelf: LayoutResult["shelf"];

  if (input.mode === "map") {
    const degree = new Map<string, number>();
    const links: Array<SimulationLinkDatum<SimNode>> = [];
    const seen = new Set<string>();
    const ordered = [...input.links].sort((a, b) => compareStrings(`${a.source}\u0000${a.target}`, `${b.source}\u0000${b.target}`));
    for (const l of ordered) {
      const s = byId.get(l.source);
      const t = byId.get(l.target);
      if (!s || !t || s === t) continue;
      const key = s.id < t.id ? `${s.id}\u0000${t.id}` : `${t.id}\u0000${s.id}`;
      if (seen.has(key)) continue;
      seen.add(key);
      links.push({ source: s, target: t });
      degree.set(s.id, (degree.get(s.id) ?? 0) + 1);
      degree.set(t.id, (degree.get(t.id) ?? 0) + 1);
    }
    const unit = (id: string): number => (hashString(id) % 1000) / 1000;
    const isLeafId = (id: string): boolean => degree.get(id) === 1;
    const active = sim.filter((n) => degree.has(n.id));
    const isolates = sim.filter((n) => !degree.has(n.id));
    if (active.length > 0) {
      forceSimulation<SimNode>(active)
        .randomSource(random)
        .alphaDecay(alpha)
        .stop()
        .force(
          "link",
          forceLink<SimNode, SimulationLinkDatum<SimNode>>(links)
            .distance((l) => {
              const a = l.source as SimNode;
              const b = l.target as SimNode;
              // Leaves form a compact halo around their hub at seeded, varied distances (no perfect rings).
              const leaf = isLeafId(a.id) ? a : isLeafId(b.id) ? b : null;
              if (leaf) {
                const hub = leaf === a ? b : a;
                return hub.r + leaf.r + 6 + 30 * unit(leaf.id) ** 1.3;
              }
              return 46 + (a.r + b.r) * 0.9;
            })
            .strength(0.7),
        )
        .force("charge", forceManyBody<SimNode>().strength((n) => (isLeafId(n.id) ? -12 : -60 - n.r * 9)))
        .force("collide", forceCollide<SimNode>((n) => n.r + (isLeafId(n.id) ? 2 : 5)).iterations(2))
        // Weak gravity keeps disconnected components together instead of drifting apart.
        .force("gx", forceX<SimNode>(0).strength(0.04))
        .force("gy", forceY<SimNode>(0).strength(0.04))
        .tick(MAP_TICKS);
    }
    if (isolates.length > 0) {
      // Papers without links sit on their own shelf: pulling them to the middle would fake a cluster.
      let x0 = 0;
      let top = 0;
      let width = 0;
      if (active.length > 0) {
        const minX = Math.min(...active.map((n) => (n.x ?? 0) - n.r));
        const maxX = Math.max(...active.map((n) => (n.x ?? 0) + n.r));
        const maxY = Math.max(...active.map((n) => (n.y ?? 0) + n.r));
        x0 = minX;
        width = Math.max(maxX - minX, 320);
        top = maxY + 64;
        shelf = { x: x0, y: top - 30 };
      }
      const pitch = 2 * Math.max(...isolates.map((n) => n.r)) + 20;
      const cols = active.length > 0
        ? Math.max(1, Math.floor(width / pitch))
        : Math.max(1, Math.ceil(Math.sqrt(isolates.length)));
      const rows = Math.ceil(isolates.length / cols);
      isolates.forEach((n, i) => {
        const c = i % cols;
        const r = Math.floor(i / cols);
        if (active.length > 0) {
          n.x = x0 + pitch / 2 + c * pitch;
          n.y = top + pitch / 2 + r * pitch;
        } else {
          const used = Math.min(cols, isolates.length);
          n.x = (c - (used - 1) / 2) * pitch;
          n.y = (r - (rows - 1) / 2) * pitch;
        }
      });
    }
  } else {
    const simulation = forceSimulation<SimNode>(sim).randomSource(random).alphaDecay(alpha).stop();
    const info = new Map(nodes.map((n) => [n.id, n]));
    const f = frame!;
    const tx = (n: SimNode): number => {
      const year = info.get(n.id)!.year;
      return typeof year === "number" ? timelineX(f, year) : f.unknownX;
    };
    const ty = (n: SimNode): number => timelineY(f, info.get(n.id)!.citations);
    simulation
      .force("x", forceX<SimNode>(tx).strength(0.6))
      .force("y", forceY<SimNode>(ty).strength(0.12))
      .force("collide", forceCollide<SimNode>((n) => n.r + 1.5).iterations(3));
    simulation.tick(TIMELINE_TICKS);
    // Beeswarm output: each node stays inside its column (unknown-year gutter, clamped years, dated) and
    // inside the plot: piles grow upward from the zero line, never below it or past the right edge.
    const bounds = (n: SimNode): [number, number] => {
      const year = info.get(n.id)!.year;
      if (typeof year !== "number") return [f.gutterMinX + n.r, f.gutterEdge - n.r - 6];
      if (f.clampedBelow && year < f.minYear) return [f.gutterEdge + n.r + 4, -n.r - 4];
      return [f.clampedBelow ? n.r + 2 : f.gutterEdge + n.r + 6, f.width - n.r - 1];
    };
    packUpward(sim, f.height, bounds);
  }

  return {
    mode: input.mode,
    ids: sim.map((n) => n.id),
    x: sim.map((n) => n.x ?? 0),
    y: sim.map((n) => n.y ?? 0),
    ...(shelf ? { shelf } : {}),
  };
}

/**
 * Deterministic post-pass for the timeline swarm. Nodes are placed lowest-target first at their simulated
 * x (clamped to the column), and a node that would overlap an already placed one moves up (or sideways within
 * its column) to the nearest free spot, so piles only grow upward and stay inside `[r, height - r]`.
 */
function packUpward(
  sim: SimNode[],
  height: number,
  bounds: (n: SimNode) => [number, number],
): void {
  const GAP = 1.5;
  const placed: SimNode[] = [];
  const order = [...sim].sort((a, b) => (b.y ?? 0) - (a.y ?? 0) || compareStrings(a.id, b.id));
  for (const n of order) {
    const [lo, hi] = bounds(n);
    const x0 = Math.min(Math.max(n.x ?? 0, lo), Math.max(lo, hi));
    const y0 = Math.min(height - n.r, Math.max(n.r, n.y ?? 0));
    const stepX = Math.max(2, n.r);
    let best: { x: number; y: number } | null = null;
    for (let k = 0; k < 24; k++) {
      const off = k === 0 ? 0 : (k % 2 === 1 ? 1 : -1) * Math.ceil(k / 2) * stepX;
      const x = Math.min(Math.max(x0 + off, lo), Math.max(lo, hi));
      let y = y0;
      // Lift above every placed node whose forbidden interval at this x contains y (fixed point, upward only).
      for (let guard = 0; guard < placed.length + 2; guard++) {
        let moved = false;
        for (const o of placed) {
          const dx = Math.abs((o.x ?? 0) - x);
          const need = n.r + o.r + GAP;
          if (dx >= need) continue;
          const dy = Math.sqrt(need * need - dx * dx);
          const oy = o.y ?? 0;
          if (y > oy - dy && y < oy + dy) {
            y = oy - dy;
            moved = true;
          }
        }
        if (!moved) break;
      }
      if (y >= n.r - 0.5 && (best === null || y > best.y + 0.01)) best = { x, y };
      if (best && k === 0) break; // fits straight above its target: keep it in place
    }
    if (!best) best = { x: x0, y: Math.max(n.r, y0) };
    n.x = best.x;
    n.y = best.y;
    placed.push(n);
  }
}

function compareStrings(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0;
}

const cache = new Map<string, LayoutResult>();
const CACHE_MAX = 16;

/** Cached result for a problem signature (LRU), or undefined. */
export function cachedLayout(signature: string): LayoutResult | undefined {
  const hit = cache.get(signature);
  if (hit) {
    cache.delete(signature);
    cache.set(signature, hit);
  }
  return hit;
}

export function storeLayout(signature: string, result: LayoutResult): void {
  cache.delete(signature);
  cache.set(signature, result);
  while (cache.size > CACHE_MAX) {
    const oldest = cache.keys().next().value;
    if (oldest === undefined) break;
    cache.delete(oldest);
  }
}

export function clearLayoutCache(): void {
  cache.clear();
}

export interface WorkerLike {
  postMessage(message: unknown): void;
  terminate(): void;
  onmessage: ((ev: { data: unknown }) => void) | null;
  onerror: ((ev: unknown) => void) | null;
}

export type WorkerFactory = () => WorkerLike | null;

/** Default factory: a module Worker around `layoutWorker.ts`; null when Workers are unavailable. */
export function defaultWorkerFactory(): WorkerLike | null {
  if (typeof Worker === "undefined") return null;
  try {
    return new Worker(new URL("./layoutWorker.ts", import.meta.url), { type: "module" }) as unknown as WorkerLike;
  } catch {
    return null;
  }
}

export interface LayoutAsyncOptions {
  /** Aborting terminates a running Worker and rejects with an AbortError. */
  signal?: AbortSignal;
  /** A Worker that has not answered in this many ms is terminated and the main thread computes instead. */
  timeoutMs?: number;
}

/** Worker budget before the layout falls back to the main thread. */
export const WORKER_TIMEOUT_MS = 15_000;

function abortError(): Error {
  const err = new Error("layout aborted");
  err.name = "AbortError";
  return err;
}

/** How the most recent uncached layout was computed (diagnostics and tests; also logged at debug level). */
export const layoutDiagnostics: { engine: "main" | "worker" | "worker-fallback" | "cache" | "none"; nodes: number; ms: number } = {
  engine: "none",
  nodes: 0,
  ms: 0,
};

function recordLayout(engine: "main" | "worker" | "worker-fallback", nodes: number, started: number): void {
  layoutDiagnostics.engine = engine;
  layoutDiagnostics.nodes = nodes;
  layoutDiagnostics.ms = Math.round(performance.now() - started);
}

/**
 * Resolves a layout, using the cache first, then a Worker for large graphs (falling back to the
 * main thread when the Worker is unavailable, fails or times out), then the main thread for small
 * ones. A superseded caller aborts via `options.signal`, which terminates its Worker immediately.
 */
export function computeLayoutAsync(
  input: LayoutInput,
  makeWorker: WorkerFactory = defaultWorkerFactory,
  options: LayoutAsyncOptions = {},
): Promise<LayoutResult> {
  const sig = layoutSignature(input);
  const hit = cachedLayout(sig);
  if (hit) return Promise.resolve(hit);
  if (options.signal?.aborted) return Promise.reject(abortError());
  const finish = (r: LayoutResult): LayoutResult => {
    storeLayout(sig, r);
    return r;
  };
  const started = performance.now();
  if (input.nodes.length <= WORKER_THRESHOLD) {
    const r = finish(computeLayout(input));
    recordLayout("main", input.nodes.length, started);
    return Promise.resolve(r);
  }
  let worker: WorkerLike | null = null;
  try {
    worker = makeWorker();
  } catch {
    worker = null;
  }
  if (!worker) {
    const r = finish(computeLayout(input));
    recordLayout("worker-fallback", input.nodes.length, started);
    return Promise.resolve(r);
  }
  return new Promise<LayoutResult>((resolve, reject) => {
    let done = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const settle = (): boolean => {
      if (done) return false;
      done = true;
      clearTimeout(timer);
      options.signal?.removeEventListener("abort", onAbort);
      worker.terminate();
      return true;
    };
    const fallback = (): void => {
      if (settle()) {
        const r = finish(computeLayout(input));
        recordLayout("worker-fallback", input.nodes.length, started);
        resolve(r);
      }
    };
    const onAbort = (): void => {
      if (settle()) reject(abortError());
    };
    options.signal?.addEventListener("abort", onAbort);
    worker.onmessage = (ev) => {
      if (settle()) {
        const r = finish(ev.data as LayoutResult);
        recordLayout("worker", input.nodes.length, started);
        resolve(r);
      }
    };
    worker.onerror = fallback;
    timer = setTimeout(fallback, options.timeoutMs ?? WORKER_TIMEOUT_MS);
    try {
      worker.postMessage(input);
    } catch {
      fallback();
    }
  });
}

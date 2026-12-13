import type { Edge, Node } from "../../../api/ops.gen";
import type { LayoutInput, LayoutMode, LayoutResult, TimelineFrame, YMetric } from "./layout";
import { timelineFrame } from "./layout";
import { connectionCounts, directionalCounts, type ConnectionCounts } from "./degree";
import { edgeWidth, importanceOf, localDegrees, nodeRadius, yearScale } from "./scales";
import { nodeLabel } from "./text";

export interface SceneNode {
  node: Node;
  id: string;
  x: number;
  y: number;
  r: number;
  isSeed: boolean;
  /** 0 (oldest) .. 1 (newest) on the year ramp; null when the year is unknown. */
  t: number | null;
  label: string;
  /** Provider citation count (0 when unknown). */
  citations: number;
  /** Links to other nodes inside the current graph. */
  degree: number;
  /** max(citations, degree): drives size and ordering. */
  importance: number;
  /** Timeline y value under the active metric. */
  yValue: number;
  /** Shared connection counts (see `connectionCounts`). */
  counts: ConnectionCounts;
}

export interface SceneEdge {
  /** Citing paper (newer side of the relation). */
  from: SceneNode;
  /** Cited paper. */
  to: SceneNode;
  width: number;
  influential: boolean;
  key: string;
}

export interface Bounds {
  minX: number;
  minY: number;
  maxX: number;
  maxY: number;
}

export interface Scene {
  mode: LayoutMode;
  nodes: SceneNode[];
  byId: Map<string, SceneNode>;
  edges: SceneEdge[];
  /** Undirected neighbours per node id. */
  adjacency: Map<string, Set<string>>;
  minYear: number;
  maxYear: number;
  bounds: Bounds;
  frame: TimelineFrame | null;
  yMetric: YMetric;
  /** Map only: top-left of the shelf of unconnected papers (world coordinates), when one exists. */
  shelf: { x: number; y: number } | null;
  /** Some years lie below `minYear` and share the first ramp stop / timeline column. */
  yearClamped: boolean;
}

/**
 * True when the timeline's vertical axis carries no information: no node has a citation count or a
 * connection under the active metric, so every dot sits on the baseline and ticks would only be noise
 * (an empty "0 / 1 / 3 (log scale)" axis).
 */
export function timelineAxisEmpty(scene: Pick<Scene, "nodes">): boolean {
  return scene.nodes.every((n) => n.yValue <= 0);
}

/** Node ids in "draw order": big first so small nodes stay on top and clickable. */
export function drawOrder(nodes: readonly SceneNode[]): SceneNode[] {
  return [...nodes].sort((a, b) => b.r - a.r || (a.id < b.id ? -1 : 1));
}

export interface NodeMetrics {
  degree: number;
  citations: number;
  importance: number;
  yValue: number;
  r: number;
}

/** Sizing and axis values for every node, shared by layout input and scene building. */
export function nodeMetrics(
  nodes: readonly Node[],
  edges: readonly Edge[],
  seedIds: readonly string[],
): { byId: Map<string, NodeMetrics>; yMetric: YMetric } {
  const deg = localDegrees(edges);
  const seeds = new Set(seedIds);
  const rows = nodes.map((n) => {
    const citations = Math.max(0, n.citationCount ?? 0);
    const degree = deg.get(n.id) ?? 0;
    return { n, citations, degree, importance: importanceOf({ citations, degree }) };
  });
  // Provider counts are sparse offline: with few informative values the axis falls back to local degree.
  const informative = rows.filter((r) => r.citations > 1).length;
  const yMetric: YMetric = rows.length > 0 && informative / rows.length >= 0.3 ? "citations" : "degree";
  const refMax = Math.min(50_000, Math.max(8, ...rows.map((r) => r.importance)));
  const byId = new Map<string, NodeMetrics>();
  for (const r of rows) {
    byId.set(r.n.id, {
      degree: r.degree,
      citations: r.citations,
      importance: r.importance,
      yValue: yMetric === "citations" ? r.citations : r.degree,
      r: nodeRadius(
        { citations: r.citations, degree: r.degree, inLibrary: r.n.inLibrary, isSeed: seeds.has(r.n.id) },
        refMax,
      ),
    });
  }
  return { byId, yMetric };
}

/** Builds the pure layout problem from API data (no positions yet). */
export function layoutInputFor(
  nodes: readonly Node[],
  edges: readonly Edge[],
  seedIds: readonly string[],
  mode: LayoutMode,
  aspect = 1.5,
): LayoutInput {
  const seeds = new Set(seedIds);
  const { byId, yMetric } = nodeMetrics(nodes, edges, seedIds);
  return {
    mode,
    yMetric,
    aspect,
    nodes: nodes.map((n) => {
      const m = byId.get(n.id)!;
      return {
        id: n.id,
        r: m.r,
        year: typeof n.year === "number" ? n.year : null,
        citations: m.yValue,
        isSeed: seeds.has(n.id),
      };
    }),
    links: edges.map((e) => ({ source: e.citingId, target: e.citedId })),
  };
}

/** Joins API data with a finished layout into drawable/hit-testable scene geometry. */
export function buildScene(
  nodes: readonly Node[],
  edges: readonly Edge[],
  seedIds: readonly string[],
  layout: LayoutResult,
  aspect = 1.5,
): Scene {
  const pos = new Map<string, { x: number; y: number }>();
  layout.ids.forEach((id, i) => pos.set(id, { x: layout.x[i] ?? 0, y: layout.y[i] ?? 0 }));
  const seeds = new Set(seedIds);
  const { byId: metrics, yMetric } = nodeMetrics(nodes, edges, seedIds);
  const years = nodes.map((n) => n.year).filter((y): y is number => typeof y === "number");
  const ys = yearScale(years);
  const { minYear, maxYear } = ys;
  const dirCounts = directionalCounts(edges);

  const sceneNodes: SceneNode[] = [];
  const byId = new Map<string, SceneNode>();
  for (const n of nodes) {
    const p = pos.get(n.id);
    const mt = metrics.get(n.id);
    if (!p || !mt) continue;
    const sn: SceneNode = {
      node: n,
      id: n.id,
      x: p.x,
      y: p.y,
      r: mt.r,
      isSeed: seeds.has(n.id),
      t: ys.t(n.year),
      label: nodeLabel(n),
      citations: mt.citations,
      degree: mt.degree,
      importance: mt.importance,
      yValue: mt.yValue,
      counts: connectionCounts(n, dirCounts.get(n.id)),
    };
    sceneNodes.push(sn);
    byId.set(n.id, sn);
  }

  const adjacency = new Map<string, Set<string>>();
  for (const sn of sceneNodes) adjacency.set(sn.id, new Set());
  const sceneEdges: SceneEdge[] = [];
  for (const e of edges) {
    const from = byId.get(e.citingId);
    const to = byId.get(e.citedId);
    if (!from || !to || from === to) continue;
    sceneEdges.push({
      from,
      to,
      width: edgeWidth(e),
      influential: Boolean(e.isInfluential),
      key: `${e.citingId}->${e.citedId}`,
    });
    adjacency.get(from.id)!.add(to.id);
    adjacency.get(to.id)!.add(from.id);
  }

  const bounds: Bounds = { minX: Infinity, minY: Infinity, maxX: -Infinity, maxY: -Infinity };
  for (const sn of sceneNodes) {
    bounds.minX = Math.min(bounds.minX, sn.x - sn.r);
    bounds.maxX = Math.max(bounds.maxX, sn.x + sn.r);
    bounds.minY = Math.min(bounds.minY, sn.y - sn.r);
    bounds.maxY = Math.max(bounds.maxY, sn.y + sn.r);
  }
  if (sceneNodes.length === 0) Object.assign(bounds, { minX: -50, minY: -50, maxX: 50, maxY: 50 });

  const frame =
    layout.mode === "timeline"
      ? timelineFrame(sceneNodes.map((s) => ({ year: s.node.year ?? null, citations: s.yValue })), aspect, yMetric)
      : null;
  if (frame) {
    bounds.minX = Math.min(bounds.minX, frame.hasUnknown ? frame.gutterMinX - 12 : frame.clampedBelow ? frame.gutterEdge : 0);
    bounds.maxX = Math.max(bounds.maxX, frame.width);
    bounds.minY = Math.min(bounds.minY, 0);
    bounds.maxY = Math.max(bounds.maxY, frame.height);
  }

  return {
    mode: layout.mode,
    nodes: sceneNodes,
    byId,
    edges: sceneEdges,
    adjacency,
    minYear,
    maxYear,
    bounds,
    frame,
    yMetric,
    shelf: layout.shelf ?? null,
    yearClamped: ys.clampedBelow,
  };
}

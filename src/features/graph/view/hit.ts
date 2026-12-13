import { quadtree, type Quadtree } from "d3-quadtree";
import { RADIUS_MAX } from "./scales";
import type { Scene, SceneNode } from "./scene";

export type SceneIndex = Quadtree<SceneNode>;

/** Spatial index over node centres (world coordinates). */
export function buildIndex(scene: Scene): SceneIndex {
  return quadtree<SceneNode>()
    .x((n) => n.x)
    .y((n) => n.y)
    .addAll(scene.nodes);
}

/**
 * Nearest node whose disc (grown by `slack` world units) contains the point; overlapping discs
 * resolve to the smallest gap between the pointer and a rim, i.e. the node the pointer is "most inside".
 */
export function hitTest(index: SceneIndex, wx: number, wy: number, slack: number): SceneNode | null {
  let best: SceneNode | null = null;
  let bestScore = Infinity;
  const reach = RADIUS_MAX + slack;
  index.visit((quad, x0, y0, x1, y1) => {
    if (!quad.length) {
      let leaf: typeof quad | undefined = quad;
      while (leaf) {
        const n = (leaf as { data: SceneNode }).data;
        const d = Math.hypot(n.x - wx, n.y - wy);
        if (d <= n.r + slack) {
          const score = d - n.r;
          if (score < bestScore || (score === bestScore && best !== null && n.r < best.r)) {
            best = n;
            bestScore = score;
          }
        }
        leaf = (leaf as { next?: typeof quad }).next;
      }
    }
    return x0 > wx + reach || x1 < wx - reach || y0 > wy + reach || y1 < wy - reach;
  });
  return best;
}

export interface FocusSet {
  focusId: string;
  nodeIds: Set<string>;
  edgeKeys: Set<string>;
}

/** The focused node, its direct neighbours and the edges between the focus and them. */
export function neighbourhood(scene: Scene, focusId: string): FocusSet {
  const nodeIds = new Set<string>([focusId]);
  for (const id of scene.adjacency.get(focusId) ?? []) nodeIds.add(id);
  const edgeKeys = new Set<string>();
  for (const e of scene.edges) {
    if (e.from.id === focusId || e.to.id === focusId) edgeKeys.add(e.key);
  }
  return { focusId, nodeIds, edgeKeys };
}

export type ArrowKey = "ArrowUp" | "ArrowDown" | "ArrowLeft" | "ArrowRight";

const ARROW_VEC: Record<ArrowKey, [number, number]> = {
  ArrowUp: [0, -1],
  ArrowDown: [0, 1],
  ArrowLeft: [-1, 0],
  ArrowRight: [1, 0],
};

/**
 * Keyboard navigation between neighbours: the neighbour whose bearing is closest to the arrow
 * direction wins (angle first, distance as a tie-break). Returns null if the node has no neighbours.
 */
export function neighbourInDirection(scene: Scene, fromId: string, key: ArrowKey): string | null {
  const from = scene.byId.get(fromId);
  const neighbours = scene.adjacency.get(fromId);
  if (!from || !neighbours || neighbours.size === 0) return null;
  const [vx, vy] = ARROW_VEC[key];
  let best: string | null = null;
  let bestCost = Infinity;
  for (const id of [...neighbours].sort()) {
    const n = scene.byId.get(id);
    if (!n) continue;
    const dx = n.x - from.x;
    const dy = n.y - from.y;
    const dist = Math.hypot(dx, dy) || 1e-6;
    const cos = (dx * vx + dy * vy) / dist;
    const cost = (1 - cos) * 1000 + dist * 0.01;
    if (cost < bestCost) {
      bestCost = cost;
      best = id;
    }
  }
  // Refuse to jump "backwards": a neighbour must lie at least roughly toward the arrow.
  if (best) {
    const n = scene.byId.get(best)!;
    const dx = n.x - from.x;
    const dy = n.y - from.y;
    const dist = Math.hypot(dx, dy) || 1e-6;
    if ((dx * vx + dy * vy) / dist < -0.2) return null;
  }
  return best;
}

/** Default keyboard entry point: seed, else the most-cited node. */
export function defaultFocusId(scene: Scene): string | null {
  const seed = scene.nodes.find((n) => n.isSeed);
  if (seed) return seed.id;
  let top: SceneNode | null = null;
  for (const n of scene.nodes) if (!top || n.citations > top.citations || (n.citations === top.citations && n.id < top.id)) top = n;
  return top?.id ?? null;
}

/**
 * Next/previous node in importance order (most connected/cited first, id as tie-break), wrapping around.
 * Gives keyboard users a way to reach unconnected papers that arrow-key neighbour navigation never visits.
 */
export function cycleFocus(scene: Scene, fromId: string | null, dir: 1 | -1): string | null {
  const order = [...scene.nodes].sort((a, b) => b.importance - a.importance || (a.id < b.id ? -1 : a.id > b.id ? 1 : 0));
  if (order.length === 0) return null;
  const at = fromId ? order.findIndex((n) => n.id === fromId) : -1;
  if (at < 0) return order[dir === 1 ? 0 : order.length - 1]!.id;
  return order[(at + dir + order.length) % order.length]!.id;
}

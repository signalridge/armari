import type { Edge, Node } from "../../../api/ops.gen";

export interface ConnectionCounts {
  /** Papers in the graph that cite this one (incoming edges). */
  citedBy: number;
  /** Papers this one cites inside the graph (outgoing edges). */
  cites: number;
}

/** Distinct directed edges per node: the one source of truth for "links in the drawn graph". */
export function directionalCounts(edges: readonly Pick<Edge, "citingId" | "citedId">[]): Map<string, ConnectionCounts> {
  const seen = new Set<string>();
  const out = new Map<string, ConnectionCounts>();
  const at = (id: string): ConnectionCounts => {
    let c = out.get(id);
    if (!c) {
      c = { citedBy: 0, cites: 0 };
      out.set(id, c);
    }
    return c;
  };
  for (const e of edges) {
    if (e.citingId === e.citedId) continue;
    const key = `${e.citingId}\u0000${e.citedId}`;
    if (seen.has(key)) continue;
    seen.add(key);
    at(e.citingId).cites++;
    at(e.citedId).citedBy++;
  }
  return out;
}

/**
 * Connection counts shown for a paper everywhere (header, tooltip, list): the larger of the cached
 * provider degree and the links drawn in the current graph, so a paper never reads "0" next to visible edges.
 */
export function connectionCounts(
  node: Pick<Node, "inDegree" | "outDegree">,
  local: ConnectionCounts | undefined,
): ConnectionCounts {
  return {
    citedBy: Math.max(node.inDegree ?? 0, local?.citedBy ?? 0),
    cites: Math.max(node.outDegree ?? 0, local?.cites ?? 0),
  };
}

export interface InspectorCounts {
  /** Cache-wide degrees (what the Neighbors tab lists); falls back to the graph counts until loaded. */
  cache: ConnectionCounts;
  /** Links to papers drawn in the current graph. */
  graph: ConnectionCounts;
  /** True when the visible graph holds fewer links than the cache (truncated or narrowed graph). */
  differs: boolean;
}

/**
 * Header counts for the inspector. `seed` is the neighbors response's node for the selected paper: its
 * degrees cover the whole cached neighbourhood, like the Neighbors tab, while the drawn graph may be
 * truncated. The header shows the cache-wide numbers and, when they differ, how many of those links are drawn.
 */
export function inspectorCounts(
  node: Pick<Node, "id" | "inDegree" | "outDegree">,
  local: ConnectionCounts | undefined,
  seed: Pick<Node, "id" | "inDegree" | "outDegree"> | null | undefined,
): InspectorCounts {
  const graph = connectionCounts(node, local);
  // Only trust the neighbors seed when it describes this very node.
  const seedCounts = seed && seed.id === node.id ? connectionCounts(seed, undefined) : null;
  const cache = seedCounts
    ? { citedBy: Math.max(seedCounts.citedBy, graph.citedBy), cites: Math.max(seedCounts.cites, graph.cites) }
    : graph;
  const drawn = { citedBy: local?.citedBy ?? 0, cites: local?.cites ?? 0 };
  return { cache, graph: drawn, differs: drawn.citedBy !== cache.citedBy || drawn.cites !== cache.cites };
}

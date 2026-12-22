import { formatOpError, getOpClient, isUnavailableOpError, opErrorDetail, opErrorHeadline } from "../../../api/client";
import type {
  CitationContext,
  Edge,
  GraphExpandOut,
  Neighbor,
  Node,
  OutboundApproval,
  Path,
  Warning,
} from "../../../api/ops.gen";
import { getActiveMessages } from "../../../i18n/localeState";
import { focusOpenDialog } from "../../../ui/controls";
import { showToast, showOpError } from "../../../shell/app";
import { currentLibraryScope, registerLibraryScopedReset, registerRouteLeaveReset } from "../../../shell/libraryScope";
import { registerModalOverlay } from "../../../ui/overlay";
import { createStore } from "../../../ui/store";

export type GraphDirection = "both" | "outgoing" | "incoming";
export type GraphNeighborSort = "influential" | "yearDesc" | "citationsDesc" | "titleAsc";
/** "map" = force-directed similarity map, "timeline" = year x citations, "list" = plain node list. */
export type GraphViewMode = "map" | "timeline" | "list";
export type GraphInspectorTab = "neighbors" | "contexts" | "paths";
export type GraphExpandDirection = "both" | "references" | "citations";

export const GRAPH_PROVIDER_ORIGINS: Record<string, string> = {
  openalex: "https://api.openalex.org",
  semanticscholar: "https://api.semanticscholar.org",
};

export interface GraphState {
  seedPaperId: string | null;
  depth: 1 | 2 | 3;
  direction: GraphDirection;
  includeExternal: boolean;
  includeUnmatchedRefs: boolean;
  viewMode: GraphViewMode;
  inspectorTab: GraphInspectorTab;
  /** Whether the paper list panel beside the map/timeline is open (null follows viewport width). */
  sideListOpen: boolean | null;
  /** Whether the topbar filter/display popover is open. */
  filtersOpen: boolean;
  /** Legend disclosure: explicit user choice (persisted), or null to follow the viewport size. */
  legendOpen: boolean | null;
  seedNodeIds: string[];
  nodes: Node[];
  edges: Edge[];
  truncated: boolean;
  warnings: Warning[];
  selectedNodeId: string | null;
  neighbors: {
    seed: Node | null;
    items: Neighbor[];
    nextCursor?: string;
    hasMore: boolean;
    total: number | null;
    sort: GraphNeighborSort;
    loading: boolean;
  };
  contexts: {
    items: CitationContext[];
    loading: boolean;
    error: string | null;
  };
  paths: {
    fromPaperId: string;
    toPaperId: string;
    maxHops: number;
    found: boolean;
    nodes: Node[];
    items: Path[];
    loading: boolean;
    error: string | null;
  };
  expand: {
    open: boolean;
    providers: string[];
    direction: GraphExpandDirection;
    maxRequests: number;
    maxNodes: number;
    maxEdges: number;
    force: boolean;
    /** Library paper the expansion was started from (tooltip "Expand from here"); null = seed/selection. */
    fromPaperId: string | null;
    dryRunResult: GraphExpandOut | null;
    dryRunError: string | null;
    running: boolean;
    approvals: OutboundApproval[];
    privacyMode: string;
    loadingApprovals: boolean;
  };
  addingNodeIds: string[];
  loading: boolean;
  unavailable: boolean;
  error: string | null;
  /** Raw server message behind a localized `error`, for secondary display. */
  errorDetail: string | null;
  /** Private flag of seed papers looked up on the server (the loaded library list may not hold them). */
  privateById: Record<string, boolean>;
}

const LEGEND_STORAGE_KEY = "armari.graph.legendOpen";

export const graphStore = createStore<GraphState>({
  seedPaperId: null,
  depth: 1,
  direction: "both",
  includeExternal: true,
  includeUnmatchedRefs: false,
  viewMode: "map",
  inspectorTab: "neighbors",
  sideListOpen: null,
  filtersOpen: false,
  legendOpen: readLegendPreference(),
  seedNodeIds: [],
  nodes: [],
  edges: [],
  truncated: false,
  warnings: [],
  selectedNodeId: null,
  neighbors: {
    seed: null,
    items: [],
    nextCursor: undefined,
    hasMore: false,
    total: null,
    sort: "influential",
    loading: false,
  },
  contexts: {
    items: [],
    loading: false,
    error: null,
  },
  paths: {
    fromPaperId: "",
    toPaperId: "",
    maxHops: 4,
    found: false,
    nodes: [],
    items: [],
    loading: false,
    error: null,
  },
  expand: {
    open: false,
    providers: ["openalex", "semanticscholar"],
    direction: "both",
    maxRequests: 4,
    maxNodes: 100,
    maxEdges: 200,
    force: false,
    fromPaperId: null,
    dryRunResult: null,
    dryRunError: null,
    running: false,
    approvals: [],
    privacyMode: "",
    loadingApprovals: false,
  },
  addingNodeIds: [],
  loading: false,
  unavailable: false,
  error: null,
  errorDetail: null,
  privateById: {},
});

let neighborsSeq = 0;
let contextsSeq = 0;
let expandPreviewSeq = 0;

export function resetGraphForSwitch(): void {
  neighborsSeq += 1;
  contextsSeq += 1;
  expandPreviewSeq += 1;
  const prevLegendOpen = graphStore.get().legendOpen;
  graphStore.set({
    seedPaperId: null,
    depth: 1,
    direction: "both",
    includeExternal: true,
    includeUnmatchedRefs: false,
    viewMode: "map",
    inspectorTab: "neighbors",
    sideListOpen: null,
    filtersOpen: false,
    legendOpen: prevLegendOpen,
    seedNodeIds: [],
    nodes: [],
    edges: [],
    truncated: false,
    warnings: [],
    selectedNodeId: null,
    neighbors: {
      seed: null,
      items: [],
      nextCursor: undefined,
      hasMore: false,
      total: null,
      sort: "influential",
      loading: false,
    },
    contexts: {
      items: [],
      loading: false,
      error: null,
    },
    paths: {
      fromPaperId: "",
      toPaperId: "",
      maxHops: 4,
      found: false,
      nodes: [],
      items: [],
      loading: false,
      error: null,
    },
    expand: {
      open: false,
      providers: ["openalex", "semanticscholar"],
      direction: "both",
      maxRequests: 4,
      maxNodes: 100,
      maxEdges: 200,
      force: false,
      fromPaperId: null,
      dryRunResult: null,
      dryRunError: null,
      running: false,
      approvals: [],
      privacyMode: "",
      loadingApprovals: false,
    },
    addingNodeIds: [],
    loading: false,
    unavailable: false,
    error: null,
    errorDetail: null,
    privateById: {},
  });
}

registerLibraryScopedReset(resetGraphForSwitch);
registerRouteLeaveReset("graph", closeGraphExpandPanel);
registerModalOverlay("graph.expandDialog", () => graphStore.get().expand.open);

export async function loadGraph(seedPaperId?: string | null): Promise<void> {
  const prev = graphStore.get();
  const nextSeed = seedPaperId === undefined ? prev.seedPaperId : seedPaperId;
  graphStore.update((s) => ({
    ...s,
    seedPaperId: nextSeed,
    loading: true,
    error: null,
    errorDetail: null,
    paths: {
      ...s.paths,
      fromPaperId: s.paths.fromPaperId || nextSeed || "",
    },
  }));

  const cur = graphStore.get();
  const scope = currentLibraryScope();
  try {
    const res = await getOpClient().graph.get({
      seeds: cur.seedPaperId ? [{ id: cur.seedPaperId }] : undefined,
      depth: cur.depth,
      direction: cur.direction,
      includeExternal: cur.includeExternal,
      includeUnmatchedRefs: cur.includeUnmatchedRefs,
      maxNodes: 200,
    });
    if (scope !== currentLibraryScope()) return;
    const nodes = res.nodes ?? [];
    const seedIds = res.seedNodeIds ?? [];
    const prevSel = graphStore.get().selectedNodeId;
    const selectedNodeId =
      prevSel && nodes.some((n) => n.id === prevSel)
        ? prevSel
        : seedIds[0] ?? nodes[0]?.id ?? null;

    graphStore.update((s) => ({
      ...s,
      seedNodeIds: seedIds,
      nodes,
      edges: res.edges ?? [],
      truncated: Boolean(res.truncated),
      warnings: res.warnings ?? [],
      selectedNodeId,
      loading: false,
      unavailable: false,
    }));

    void refreshExpandSeedPrivacy();
    if (selectedNodeId) {
      await loadSelectedNodeDetails(selectedNodeId);
    } else {
      graphStore.update((s) => ({
        ...s,
        neighbors: { ...s.neighbors, seed: null, items: [], nextCursor: undefined, hasMore: false, total: null },
        contexts: { ...s.contexts, items: [] },
      }));
    }
  } catch (err) {
    if (scope !== currentLibraryScope()) return;
    // A failed load for a different seed, or a non-transient failure, drops the previous graph: its nodes
    // would otherwise stay on the canvas under the error banner. A transient failure (service briefly
    // unavailable) of a refresh for the same seed keeps the current canvas and selection.
    const keepGraph = nextSeed === prev.seedPaperId && isUnavailableOpError(err);
    graphStore.update((s) => ({
      ...s,
      loading: false,
      unavailable: isUnavailableOpError(err),
      error: opErrorHeadline(err),
      errorDetail: opErrorDetail(err) ?? null,
      ...(keepGraph
        ? {}
        : {
            nodes: [],
            edges: [],
            seedNodeIds: [],
            selectedNodeId: null,
            truncated: false,
            warnings: [],
            neighbors: { ...s.neighbors, seed: null, items: [], nextCursor: undefined, hasMore: false, total: null },
            contexts: { ...s.contexts, items: [] },
          }),
    }));
  }
}

export async function selectGraphNode(nodeId: string): Promise<void> {
  graphStore.update((s) => ({ ...s, selectedNodeId: nodeId }));
  await loadSelectedNodeDetails(nodeId);
}

async function loadSelectedNodeDetails(nodeId: string): Promise<void> {
  const node = graphStore.get().nodes.find((n) => n.id === nodeId);
  if (!node) return;
  await Promise.all([
    loadGraphNeighbors(true, nodeId),
    node.paperId ? loadGraphContexts(node.paperId) : Promise.resolve(clearGraphContexts()),
  ]);
}

function clearGraphContexts(): void {
  graphStore.update((s) => ({
    ...s,
    contexts: { items: [], loading: false, error: null },
  }));
}

export async function loadGraphNeighbors(reset = true, explicitNodeId?: string): Promise<void> {
  const cur = graphStore.get();
  const targetId = explicitNodeId ?? cur.selectedNodeId;
  if (!targetId) return;
  if (!reset && (!cur.neighbors.hasMore || !cur.neighbors.nextCursor)) return;

  const seq = reset ? ++neighborsSeq : neighborsSeq;
  const scope = currentLibraryScope();
  const stale = () =>
    seq !== neighborsSeq ||
    scope !== currentLibraryScope() ||
    graphStore.get().selectedNodeId !== targetId;

  const node = cur.nodes.find((n) => n.id === targetId);
  graphStore.update((s) => ({
    ...s,
    neighbors: { ...s.neighbors, loading: true },
  }));

  try {
    const res = await getOpClient().graph.neighbors({
      selector: node?.paperId ? { id: node.paperId } : undefined,
      nodeId: node?.paperId ? undefined : targetId,
      direction: cur.direction,
      includeExternal: cur.includeExternal,
      includeUnmatchedRefs: cur.includeUnmatchedRefs,
      sort: cur.neighbors.sort,
      page: {
        limit: 40,
        cursor: reset ? undefined : cur.neighbors.nextCursor,
      },
    });
    if (stale()) return;
    graphStore.update((s) => ({
      ...s,
      neighbors: {
        ...s.neighbors,
        seed: res.seed ?? null,
        items: reset ? res.data ?? [] : [...s.neighbors.items, ...(res.data ?? [])],
        nextCursor: res.nextCursor,
        hasMore: Boolean(res.nextCursor),
        total: res.total ?? null,
        loading: false,
      },
    }));
  } catch (err) {
    if (stale()) return;
    graphStore.update((s) => ({
      ...s,
      neighbors: { ...s.neighbors, loading: false },
    }));
    if (!isUnavailableOpError(err)) {
      showOpError(err, "warn");
    }
  }
}

export async function loadGraphContexts(paperId: string): Promise<void> {
  const seq = ++contextsSeq;
  const scope = currentLibraryScope();
  const stale = () => {
    if (seq !== contextsSeq || scope !== currentLibraryScope()) return true;
    const s = graphStore.get();
    const selNode = s.nodes.find((n) => n.id === s.selectedNodeId);
    return selNode?.paperId !== paperId;
  };
  const cur = graphStore.get();
  graphStore.update((s) => ({
    ...s,
    contexts: { ...s.contexts, loading: true, error: null },
  }));
  try {
    const res = await getOpClient().graph.context({
      selector: { id: paperId },
      direction: cur.direction,
      limit: 50,
    });
    if (stale()) return;
    graphStore.update((s) => ({
      ...s,
      contexts: { items: res.items ?? [], loading: false, error: null },
    }));
  } catch (err) {
    if (stale()) return;
    graphStore.update((s) => ({
      ...s,
      contexts: { items: [], loading: false, error: formatOpError(err) },
    }));
  }
}

export async function findGraphPaths(): Promise<void> {
  const cur = graphStore.get();
  const fromId = cur.paths.fromPaperId.trim();
  const toId = cur.paths.toPaperId.trim();
  if (!fromId || !toId) return;

  graphStore.update((s) => ({
    ...s,
    inspectorTab: "paths",
    paths: { ...s.paths, loading: true, error: null },
  }));

  try {
    const res = await getOpClient().graph.paths({
      from: { id: fromId },
      to: { id: toId },
      maxHops: cur.paths.maxHops,
      maxPaths: 5,
      directed: true,
      includeExternal: cur.includeExternal,
    });
    graphStore.update((s) => ({
      ...s,
      paths: {
        ...s.paths,
        found: res.found,
        nodes: res.nodes ?? [],
        items: res.paths ?? [],
        loading: false,
      },
    }));
  } catch (err) {
    graphStore.update((s) => ({
      ...s,
      paths: {
        ...s.paths,
        found: false,
        items: [],
        loading: false,
        error: formatOpError(err),
      },
    }));
  }
}

export function setGraphOptions(patch: {
  depth?: 1 | 2 | 3;
  direction?: GraphDirection;
  includeExternal?: boolean;
  includeUnmatchedRefs?: boolean;
}): void {
  graphStore.update((s) => ({
    ...s,
    depth: patch.depth ?? s.depth,
    direction: patch.direction ?? s.direction,
    includeExternal: patch.includeExternal ?? s.includeExternal,
    includeUnmatchedRefs: patch.includeUnmatchedRefs ?? s.includeUnmatchedRefs,
  }));
  void loadGraph();
}

export function setGraphNeighborSort(sort: GraphNeighborSort): void {
  graphStore.update((s) => ({
    ...s,
    neighbors: { ...s.neighbors, sort },
  }));
  void loadGraphNeighbors(true);
}

export function setGraphViewMode(viewMode: GraphViewMode): void {
  graphStore.update((s) => ({ ...s, viewMode }));
}

export function setGraphInspectorTab(inspectorTab: GraphInspectorTab): void {
  graphStore.update((s) => ({ ...s, inspectorTab }));
}

function readLegendPreference(): boolean | null {
  try {
    if (typeof localStorage === "undefined") return null;
    const raw = localStorage.getItem(LEGEND_STORAGE_KEY);
    return raw === "1" ? true : raw === "0" ? false : null;
  } catch {
    return null;
  }
}

/** Opens or collapses the map legend; the choice is remembered across sessions. */
export function setGraphLegendOpen(legendOpen: boolean): void {
  try {
    if (typeof localStorage !== "undefined") localStorage.setItem(LEGEND_STORAGE_KEY, legendOpen ? "1" : "0");
  } catch {
    // Persisting a view preference is best effort.
  }
  graphStore.update((s) => ({ ...s, legendOpen }));
}

export function setGraphSideListOpen(sideListOpen: boolean): void {
  graphStore.update((s) => ({ ...s, sideListOpen }));
}

export function setGraphFiltersOpen(filtersOpen: boolean): void {
  graphStore.update((s) => ({ ...s, filtersOpen }));
}

/** Clears the selected node (Escape on the canvas); the inspector falls back to its empty state. */
export function clearGraphSelection(): void {
  graphStore.update((s) => ({
    ...s,
    selectedNodeId: null,
    neighbors: { ...s.neighbors, seed: null, items: [], nextCursor: undefined, hasMore: false, total: null },
    contexts: { items: [], loading: false, error: null },
  }));
}

export function setGraphPathsInput(patch: {
  fromPaperId?: string;
  toPaperId?: string;
  maxHops?: number;
}): void {
  graphStore.update((s) => ({
    ...s,
    paths: {
      ...s.paths,
      fromPaperId: patch.fromPaperId ?? s.paths.fromPaperId,
      toPaperId: patch.toPaperId ?? s.paths.toPaperId,
      maxHops: patch.maxHops ?? s.paths.maxHops,
    },
  }));
}

export async function openGraphExpandPanel(fromPaperId: string | null = null): Promise<void> {
  graphStore.update((s) => ({
    ...s,
    expand: { ...s.expand, open: true, fromPaperId, dryRunResult: null, dryRunError: null },
  }));
  focusOpenDialog();
  await Promise.all([refreshGraphApprovals(), refreshExpandSeedPrivacy()]);
}

/** Looks up the private flag of the expansion seeds on the server, so papers outside the loaded list are covered. */
export async function refreshExpandSeedPrivacy(): Promise<void> {
  const known = graphStore.get().privateById;
  const ids = resolveExpandSeedIds().filter((id) => !(id in known));
  if (ids.length === 0) return;
  try {
    const res = await getOpClient().paper.list({ scope: { ids }, page: { limit: Math.min(200, Math.max(50, ids.length)) } });
    const found: Record<string, boolean> = {};
    for (const p of res.data ?? []) found[p.id] = Boolean(p.private);
    graphStore.update((s) => ({ ...s, privateById: { ...s.privateById, ...found } }));
  } catch {
    // The backend still refuses private seeds; the lookup only improves the hint.
  }
}

export function closeGraphExpandPanel(): void {
  expandPreviewSeq += 1;
  graphStore.update((s) => ({
    ...s,
    expand: { ...s.expand, open: false, running: false },
  }));
}

export async function refreshGraphApprovals(): Promise<void> {
  const client = getOpClient();
  graphStore.update((s) => ({
    ...s,
    expand: { ...s.expand, loadingApprovals: true },
  }));
  const [appRes, privRes] = await Promise.allSettled([
    client.approval.list({}),
    client.privacy.get({}),
  ]);
  graphStore.update((s) => ({
    ...s,
    expand: {
      ...s.expand,
      loadingApprovals: false,
      approvals: appRes.status === "fulfilled" ? appRes.value.items ?? [] : s.expand.approvals,
      privacyMode: privRes.status === "fulfilled" ? privRes.value.effectiveMode : s.expand.privacyMode,
    },
  }));
}

export function isGraphProviderApproved(provider: string, approvals: OutboundApproval[]): boolean {
  const origin = GRAPH_PROVIDER_ORIGINS[provider];
  if (!origin) return false;
  return approvals.some(
    (a) => a.purpose === "graph" && !a.revokedAt && sameOrigin(a.normalizedOrigin, origin),
  );
}

/** The daemon stores origins with the default port ("https://host:443"); compare as parsed origins. */
function sameOrigin(a: string | undefined, b: string): boolean {
  const norm = (raw: string): string => {
    try {
      return new URL(raw).origin.toLowerCase();
    } catch {
      return raw;
    }
  };
  return norm(a ?? "") === norm(b);
}

export async function approveGraphProvider(provider: string): Promise<void> {
  const origin = GRAPH_PROVIDER_ORIGINS[provider];
  if (!origin) return;
  try {
    await getOpClient().approval.grant({ purpose: "graph", targetUrl: origin });
    await refreshGraphApprovals();
    showToast(getActiveMessages().graphProviderApprovedToast(provider), "ok");
  } catch (err) {
    showOpError(err, "danger");
  }
}

export function setGraphExpandOptions(patch: {
  providers?: string[];
  direction?: GraphExpandDirection;
  maxRequests?: number;
  maxNodes?: number;
  maxEdges?: number;
  force?: boolean;
}): void {
  expandPreviewSeq += 1;
  graphStore.update((s) => ({
    ...s,
    expand: {
      ...s.expand,
      providers: patch.providers ?? s.expand.providers,
      direction: patch.direction ?? s.expand.direction,
      maxRequests: patch.maxRequests ?? s.expand.maxRequests,
      maxNodes: patch.maxNodes ?? s.expand.maxNodes,
      maxEdges: patch.maxEdges ?? s.expand.maxEdges,
      force: patch.force ?? s.expand.force,
      running: false,
      dryRunResult: null,
      dryRunError: null,
    },
  }));
}

/** Paper ids the next online expansion would send as seeds. */
export function resolveExpandSeedIds(): string[] {
  const cur = graphStore.get();
  if (cur.expand.fromPaperId) return [cur.expand.fromPaperId];
  if (cur.seedPaperId) return [cur.seedPaperId];
  const sel = cur.nodes.find((n) => n.id === cur.selectedNodeId);
  if (sel?.paperId) return [sel.paperId];
  return cur.nodes
    .filter((n) => n.inLibrary && n.paperId)
    .slice(0, 5)
    .map((n) => n.paperId!);
}

export async function previewGraphExpansion(): Promise<void> {
  const cur = graphStore.get();
  const seeds = resolveExpandSeedIds().map((id) => ({ id }));
  if (seeds.length === 0) {
    graphStore.update((s) => ({
      ...s,
      expand: { ...s.expand, dryRunError: getActiveMessages().graphExpandNeedSeed() },
    }));
    return;
  }
  const seq = ++expandPreviewSeq;
  const scope = currentLibraryScope();
  const stale = () =>
    seq !== expandPreviewSeq ||
    scope !== currentLibraryScope() ||
    !graphStore.get().expand.open;
  graphStore.update((s) => ({
    ...s,
    expand: { ...s.expand, running: true, dryRunResult: null, dryRunError: null },
  }));
  try {
    const res = await getOpClient().graph.expand({
      dryRun: true,
      seeds,
      providers: cur.expand.providers,
      direction: cur.expand.direction,
      maxRequests: cur.expand.maxRequests,
      maxNodes: cur.expand.maxNodes,
      maxEdges: cur.expand.maxEdges,
      force: cur.expand.force,
    });
    if (stale()) return;
    if ("cacheHit" in res) {
      graphStore.update((s) => ({
        ...s,
        expand: { ...s.expand, running: false, dryRunResult: res },
      }));
    } else {
      graphStore.update((s) => ({
        ...s,
        expand: { ...s.expand, running: false },
      }));
    }
  } catch (err) {
    if (stale()) return;
    graphStore.update((s) => ({
      ...s,
      expand: { ...s.expand, running: false, dryRunError: formatOpError(err) },
    }));
  }
}

export async function runGraphExpansion(): Promise<void> {
  const cur = graphStore.get();
  const seeds = resolveExpandSeedIds().map((id) => ({ id }));
  if (seeds.length === 0) {
    showToast(getActiveMessages().graphExpandNeedSeed(), "warn");
    return;
  }
  graphStore.update((s) => ({
    ...s,
    expand: { ...s.expand, running: true, dryRunError: null },
  }));
  try {
    const res = await getOpClient().graph.expand({
      dryRun: false,
      seeds,
      providers: cur.expand.providers,
      direction: cur.expand.direction,
      maxRequests: cur.expand.maxRequests,
      maxNodes: cur.expand.maxNodes,
      maxEdges: cur.expand.maxEdges,
      force: cur.expand.force,
    });
    graphStore.update((s) => ({
      ...s,
      expand: { ...s.expand, running: false, open: false },
    }));
    if ("jobId" in res && "status" in res) {
      showToast(getActiveMessages().graphExpandQueuedToast(), "ok");
    } else {
      showToast(
        "cacheHit" in res && res.cacheHit
          ? getActiveMessages().graphExpandCacheHitToast()
          : getActiveMessages().graphExpandDoneToast(),
        "ok",
      );
      await loadGraph();
    }
  } catch (err) {
    graphStore.update((s) => ({
      ...s,
      expand: { ...s.expand, running: false, dryRunError: formatOpError(err) },
    }));
    showOpError(err, "danger");
  }
}

export async function addGraphNodeToLibrary(node: Node): Promise<void> {
  if (node.inLibrary || !node.title.trim()) return;
  if (graphStore.get().addingNodeIds.includes(node.id)) return;
  graphStore.update((s) => ({
    ...s,
    addingNodeIds: [...s.addingNodeIds, node.id],
  }));

  const creators = (node.authors ?? []).map((full) => {
    const trimmed = full.trim();
    if (trimmed.includes(",")) {
      const [famRaw, givRaw] = trimmed.split(",", 2);
      const family = famRaw?.trim() ?? "";
      const given = givRaw?.trim() ?? "";
      if (family && given) {
        return { family, given, role: "author" };
      }
      return { family: family || trimmed, role: "author" };
    }
    const parts = trimmed.split(/\s+/);
    if (parts.length <= 1) {
      return { family: parts[0] || trimmed, role: "author" };
    }
    return {
      given: parts.slice(0, -1).join(" "),
      family: parts[parts.length - 1]!,
      role: "author",
    };
  });

  try {
    await getOpClient().paper.create({
      status: "ok",
      type: "article",
      title: node.title,
      year: node.year ?? undefined,
      venue: node.venue,
      doi: node.doi,
      arxivId: node.arxivId,
      url: node.url,
      creators,
    });
    showToast(getActiveMessages().discoverAddedToast(), "ok");
    await loadGraph();
  } catch (err) {
    showOpError(err, "danger");
  } finally {
    graphStore.update((s) => ({
      ...s,
      addingNodeIds: s.addingNodeIds.filter((id) => id !== node.id),
    }));
  }
}

import type { FlatTreeRow, SidebarCollectionSummary, SmartFilterDef, TreeNode } from "./types";

/** Builds a cycle-safe forest from flat items linked via optional `parentId`. */
export function buildHierarchyTree<T extends { id: string; parentId?: string }>(
  items: readonly T[],
  compare?: (a: T, b: T) => number,
): Array<TreeNode<T>> {
  const byId = new Map<string, T>();
  for (const item of items) {
    byId.set(item.id, item);
  }
  const childrenMap = new Map<string, T[]>();
  const roots: T[] = [];
  for (const item of items) {
    const pid = item.parentId?.trim();
    if (!pid || pid === item.id || !byId.has(pid)) {
      roots.push(item);
    } else {
      const bucket = childrenMap.get(pid);
      if (bucket) bucket.push(item);
      else childrenMap.set(pid, [item]);
    }
  }
  if (compare) {
    roots.sort(compare);
    for (const list of childrenMap.values()) {
      list.sort(compare);
    }
  }

  const visited = new Set<string>();
  const buildNode = (item: T, depth: number): TreeNode<T> => {
    visited.add(item.id);
    const rawChildren = childrenMap.get(item.id) ?? [];
    const childNodes: Array<TreeNode<T>> = [];
    for (const child of rawChildren) {
      if (!visited.has(child.id)) {
        childNodes.push(buildNode(child, depth + 1));
      }
    }
    return {
      item,
      depth,
      hasChildren: childNodes.length > 0,
      children: childNodes,
    };
  };

  return roots.filter((r) => !visited.has(r.id)).map((r) => buildNode(r, 0));
}

/** Flattens a hierarchy tree respecting `expandedIds` (defaulting all to expanded when `collapsedIds` isn't used, or explicit `expandedIds`). */
export function flattenVisibleTree<T extends { id: string; parentId?: string }>(
  items: readonly T[],
  expandedIds: readonly string[],
  compare?: (a: T, b: T) => number,
): Array<FlatTreeRow<T>> {
  const expandedSet = new Set(expandedIds);
  const forest = buildHierarchyTree(items, compare);
  const out: Array<FlatTreeRow<T>> = [];
  const walk = (nodes: Array<TreeNode<T>>) => {
    for (const node of nodes) {
      const expanded = node.hasChildren && expandedSet.has(node.item.id);
      out.push({
        item: node.item,
        depth: node.depth,
        hasChildren: node.hasChildren,
        expanded,
      });
      if (expanded) {
        walk(node.children);
      }
    }
  };
  walk(forest);
  return out;
}

/** Returns the set of `rootId` and all its descendants (cycle-safe) for reparenting guards. */
export function getDescendantIds<T extends { id: string; parentId?: string }>(
  items: readonly T[],
  rootId: string,
): Set<string> {
  const childrenMap = new Map<string, string[]>();
  for (const item of items) {
    const pid = item.parentId?.trim();
    if (pid) {
      const list = childrenMap.get(pid);
      if (list) list.push(item.id);
      else childrenMap.set(pid, [item.id]);
    }
  }
  const result = new Set<string>();
  const stack = [rootId];
  while (stack.length > 0) {
    const cur = stack.pop()!;
    if (result.has(cur)) continue;
    result.add(cur);
    for (const childId of childrenMap.get(cur) ?? []) {
      if (!result.has(childId)) stack.push(childId);
    }
  }
  return result;
}

/** Returns the root-to-target ancestor chain (cycle-safe). */
export function getAncestorChain<T extends { id: string; parentId?: string }>(
  items: readonly T[],
  targetId: string,
): T[] {
  const byId = new Map<string, T>();
  for (const item of items) byId.set(item.id, item);
  const chain: T[] = [];
  const visited = new Set<string>();
  let curId: string | undefined = targetId;
  while (curId && !visited.has(curId)) {
    visited.add(curId);
    const node = byId.get(curId);
    if (!node) break;
    chain.push(node);
    curId = node.parentId?.trim() || undefined;
  }
  chain.reverse();
  return chain;
}

export function combineQueryParts(parts: readonly string[]): string {
  const clean = parts.map((p) => p.trim()).filter(Boolean);
  if (clean.length <= 1) return clean[0] ?? "";
  return clean.map((q) => `(${q})`).join(" ");
}

export function resolveSmartFilterInheritedInfo(
  filters: readonly SmartFilterDef[],
  filterId: string,
): { chain: SmartFilterDef[]; inheritedQueries: string[]; effectiveQuery: string } {
  const chain = getAncestorChain(filters, filterId);
  const inheritedQueries = chain
    .slice(0, -1)
    .map((f) => f.query.trim())
    .filter(Boolean);
  const allParts = chain.map((f) => f.query.trim()).filter(Boolean);
  const effectiveQuery = combineQueryParts(allParts);
  return { chain, inheritedQueries, effectiveQuery };
}

export function compareCollections(a: SidebarCollectionSummary, b: SidebarCollectionSummary): number {
  if (a.position !== b.position) return a.position - b.position;
  return a.name.localeCompare(b.name);
}

export function compareSmartFilters(a: SmartFilterDef, b: SmartFilterDef): number {
  return a.name.localeCompare(b.name);
}

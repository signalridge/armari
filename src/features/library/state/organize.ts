import { formatOpError, getOpClient } from "../../../api/client";
import type { SmartFilterMoveOut } from "../../../api/ops.gen";
import { getActiveMessages } from "../../../i18n/localeState";
import { showToast, showOpError } from "../../../shell/app";
import { loadLibrary, loadPaperDetail } from "./loading";
import { setSelection } from "./selection";
import { libraryStore } from "./store";
import type { SidebarTagSummary } from "./types";
import { combineQueryParts, getDescendantIds, resolveSmartFilterInheritedInfo } from "./tree";

export async function applyTagsToPapers(
  paperIds: string[],
  add: string[],
  remove: string[],
): Promise<boolean> {
  const ids = Array.from(new Set(paperIds.filter(Boolean)));
  const cleanAdd = Array.from(new Set(add.map((s) => s.trim()).filter(Boolean)));
  const cleanRemove = Array.from(new Set(remove.map((s) => s.trim()).filter(Boolean)));
  if (ids.length === 0 || (cleanAdd.length === 0 && cleanRemove.length === 0)) return false;

  const m = getActiveMessages();
  try {
    await getOpClient().tag.apply({
      scope: { ids },
      add: cleanAdd.length > 0 ? cleanAdd : undefined,
      remove: cleanRemove.length > 0 ? cleanRemove : undefined,
    });
    const detailId = libraryStore.get().selectedPaperId;
    await Promise.all([
      loadLibrary(true, { preserveSelection: true }),
      detailId && ids.includes(detailId) ? loadPaperDetail(detailId) : Promise.resolve(),
    ]);
    if (ids.length > 1) {
      showToast(m.batchUpdatedToast(ids.length), "ok");
    }
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function setCollectionMembershipForPapers(
  paperIds: string[],
  collectionId: string,
  action: "add" | "remove",
): Promise<boolean> {
  const ids = Array.from(new Set(paperIds.filter(Boolean)));
  if (ids.length === 0 || !collectionId) return false;

  const m = getActiveMessages();
  try {
    const fn =
      action === "add"
        ? getOpClient().collection.add
        : getOpClient().collection.remove;
    await fn({
      collectionId,
      scope: { ids },
    });
    const detailId = libraryStore.get().selectedPaperId;
    await Promise.all([
      loadLibrary(true, { preserveSelection: true }),
      detailId && ids.includes(detailId) ? loadPaperDetail(detailId) : Promise.resolve(),
    ]);
    if (ids.length > 1) {
      showToast(m.batchUpdatedToast(ids.length), "ok");
    }
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function createCollectionFolder(params: {
  name: string;
  parentId?: string;
}): Promise<boolean> {
  const name = params.name.trim();
  if (!name) return false;
  try {
    const created = await getOpClient().collection.create({
      name,
      parentId: params.parentId?.trim() || undefined,
    });
    if (params.parentId) {
      libraryStore.update((s) => ({
        ...s,
        expandedCollectionIds: Array.from(new Set([...s.expandedCollectionIds, params.parentId!])),
      }));
    }
    await loadLibrary(true, { preserveSelection: true });
    return Boolean(created.id);
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function renameCollectionFolder(params: {
  id: string;
  expectedRevision: number;
  name: string;
}): Promise<boolean> {
  const name = params.name.trim();
  if (!params.id || !name) return false;
  try {
    await getOpClient().collection.update({
      id: params.id,
      expectedRevision: params.expectedRevision,
      name,
    });
    await loadLibrary(true, { preserveSelection: true });
    return true;
  } catch (err) {
    showOpError(err, "danger");
    await loadLibrary(true, { preserveSelection: true });
    return false;
  }
}

export async function moveCollectionFolder(params: {
  id: string;
  expectedRevision: number;
  parentId?: string;
}): Promise<boolean> {
  if (!params.id) return false;
  try {
    await getOpClient().collection.move({
      id: params.id,
      expectedRevision: params.expectedRevision,
      parentId: params.parentId?.trim() || "",
    });
    if (params.parentId) {
      libraryStore.update((s) => ({
        ...s,
        expandedCollectionIds: Array.from(new Set([...s.expandedCollectionIds, params.parentId!])),
      }));
    }
    await loadLibrary(true, { preserveSelection: true });
    return true;
  } catch (err) {
    showOpError(err, "danger");
    await loadLibrary(true, { preserveSelection: true });
    return false;
  }
}

export async function previewDeleteCollectionFolder(
  id: string,
): Promise<{ planToken?: string; count: number } | null> {
  try {
    const res = await getOpClient().collection.delete({ id, dryRun: true });
    const col = libraryStore.get().collections.find((c) => c.id === id);
    return { planToken: res.planToken, count: col?.count ?? 0 };
  } catch (err) {
    showOpError(err, "danger");
    return null;
  }
}

export async function deleteCollectionFolder(id: string, planToken?: string): Promise<boolean> {
  try {
    const descendants = getDescendantIds(libraryStore.get().collections, id);
    await getOpClient().collection.delete({ id, planToken });
    const curSel = libraryStore.get().selection;
    if (curSel.kind === "collection" && descendants.has(curSel.collectionId)) {
      setSelection({ kind: "bucket", bucket: "all" });
    } else {
      const detailId = libraryStore.get().selectedPaperId;
      await Promise.all([
        loadLibrary(true, { preserveSelection: true }),
        detailId ? loadPaperDetail(detailId) : Promise.resolve(),
      ]);
    }
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function createTagDef(params: { name: string; color?: string }): Promise<boolean> {
  const name = params.name.trim();
  if (!name) return false;
  try {
    await getOpClient().tag.create({
      name,
      color: params.color?.trim() || undefined,
    });
    await loadLibrary(true, { preserveSelection: true });
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

/** The other tag that already uses `name`; tag names ignore case. */
export function findTagNamed(name: string, exceptId: string): SidebarTagSummary | undefined {
  const wanted = name.trim().toLowerCase();
  return libraryStore.get().tags.find((t) => t.id !== exceptId && t.name.toLowerCase() === wanted);
}

export async function updateTagDef(params: {
  id: string;
  oldName: string;
  expectedRevision: number;
  name: string;
  color?: string;
  /** Move all papers to the tag that already has `name` and drop this one. */
  merge?: boolean;
}): Promise<boolean> {
  const name = params.name.trim();
  if (!params.id || !name) return false;
  try {
    await getOpClient().tag.update({
      id: params.id,
      expectedRevision: params.expectedRevision,
      name,
      // A merge keeps the color of the tag that stays.
      ...(params.merge ? { merge: true } : { color: params.color?.trim() ? params.color.trim() : null }),
    });
    const curSel = libraryStore.get().selection;
    if (curSel.kind === "tag" && curSel.tagName === params.oldName && name !== params.oldName) {
      setSelection({ kind: "tag", tagName: name });
    } else {
      const detailId = libraryStore.get().selectedPaperId;
      await Promise.all([
        loadLibrary(true, { preserveSelection: true }),
        detailId ? loadPaperDetail(detailId) : Promise.resolve(),
      ]);
    }
    return true;
  } catch (err) {
    showOpError(err, "danger");
    await loadLibrary(true, { preserveSelection: true });
    return false;
  }
}

export async function previewDeleteTagDef(
  id: string,
): Promise<{ planToken?: string; affectedPapers: number } | null> {
  try {
    const res = await getOpClient().tag.delete({ id, dryRun: true });
    return { planToken: res.planToken, affectedPapers: res.affectedPapers };
  } catch (err) {
    showOpError(err, "danger");
    return null;
  }
}

export async function deleteTagDef(
  id: string,
  tagName: string,
  planToken?: string,
): Promise<boolean> {
  try {
    await getOpClient().tag.delete({ id, planToken });
    const curSel = libraryStore.get().selection;
    if (curSel.kind === "tag" && curSel.tagName === tagName) {
      setSelection({ kind: "bucket", bucket: "all" });
    } else {
      const detailId = libraryStore.get().selectedPaperId;
      await Promise.all([
        loadLibrary(true, { preserveSelection: true }),
        detailId ? loadPaperDetail(detailId) : Promise.resolve(),
      ]);
    }
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function createSmartFilterDef(params: {
  name: string;
  query: string;
  parentId?: string;
}): Promise<boolean> {
  const name = params.name.trim();
  const query = params.query.trim();
  if (!name || !query) return false;
  try {
    await getOpClient().smartFilter.create({
      name,
      query,
      parentId: params.parentId?.trim() || undefined,
    });
    if (params.parentId) {
      libraryStore.update((s) => ({
        ...s,
        expandedSmartFilterIds: Array.from(new Set([...s.expandedSmartFilterIds, params.parentId!])),
      }));
    }
    await loadLibrary(true, { preserveSelection: true });
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function updateSmartFilterDef(params: {
  id: string;
  expectedRevision: number;
  name: string;
  query: string;
  parentId?: string | null;
}): Promise<boolean> {
  const name = params.name.trim();
  const query = params.query.trim();
  if (!params.id || !name || !query) return false;
  try {
    const updated = await getOpClient().smartFilter.update({
      id: params.id,
      expectedRevision: params.expectedRevision,
      name,
      query,
      parentId: params.parentId === undefined ? undefined : params.parentId || null,
    });
    const curSel = libraryStore.get().selection;
    if (curSel.kind === "smartFilter" && curSel.filterId === params.id) {
      setSelection({
        kind: "smartFilter",
        filterId: updated.id,
        name: updated.name,
        query: updated.query,
      });
    } else {
      await loadLibrary(true, { preserveSelection: true });
    }
    return true;
  } catch (err) {
    showOpError(err, "danger");
    await loadLibrary(true, { preserveSelection: true });
    return false;
  }
}

export async function previewMoveSmartFilter(params: {
  id: string;
  parentId?: string;
  expectedRevision: number;
}): Promise<{
  effectiveQuery: string;
  beforeCount: number | null;
  afterCount: number | null;
  planToken?: string;
  error?: string;
}> {
  const targetParentId = params.parentId?.trim() || undefined;
  const virtualFilters = libraryStore.get().smartFilters.map((f) =>
    f.id === params.id ? { ...f, parentId: targetParentId } : f,
  );
  const localInfo = resolveSmartFilterInheritedInfo(virtualFilters, params.id);

  try {
    const res: SmartFilterMoveOut = await getOpClient().smartFilter.move({
      id: params.id,
      parentId: targetParentId ?? "",
      expectedRevision: params.expectedRevision,
      dryRun: true,
    });

    const effectiveQuery =
      Array.isArray(res.afterQueries) && res.afterQueries.length > 0
        ? combineQueryParts(res.afterQueries)
        : localInfo.effectiveQuery;

    return {
      effectiveQuery,
      beforeCount: typeof res.beforeCount === "number" ? res.beforeCount : null,
      afterCount: typeof res.afterCount === "number" ? res.afterCount : null,
      planToken: res.planToken,
    };
  } catch (err) {
    return {
      effectiveQuery: localInfo.effectiveQuery,
      beforeCount: null,
      afterCount: null,
      error: formatOpError(err),
    };
  }
}

export async function moveSmartFilterDef(params: {
  id: string;
  parentId?: string;
  expectedRevision: number;
  planToken?: string;
}): Promise<boolean> {
  if (!params.id) return false;
  try {
    const res: SmartFilterMoveOut = await getOpClient().smartFilter.move({
      id: params.id,
      parentId: params.parentId?.trim() || "",
      expectedRevision: params.expectedRevision,
      planToken: params.planToken,
    });
    const moved = res.smartFilter;
    if (params.parentId) {
      libraryStore.update((s) => ({
        ...s,
        expandedSmartFilterIds: Array.from(new Set([...s.expandedSmartFilterIds, params.parentId!])),
      }));
    }
    const curSel = libraryStore.get().selection;
    if (curSel.kind === "smartFilter" && curSel.filterId === params.id) {
      setSelection({
        kind: "smartFilter",
        filterId: moved.id,
        name: moved.name,
        query: moved.query,
      });
    } else {
      await loadLibrary(true, { preserveSelection: true });
    }
    return true;
  } catch (err) {
    showOpError(err, "danger");
    await loadLibrary(true, { preserveSelection: true });
    return false;
  }
}

export async function previewDeleteSmartFilterDef(
  id: string,
): Promise<{ planToken?: string } | null> {
  try {
    const res = await getOpClient().smartFilter.delete({ id, dryRun: true });
    return { planToken: res.planToken };
  } catch (err) {
    showOpError(err, "danger");
    return null;
  }
}

export async function deleteSmartFilterDef(id: string, planToken?: string): Promise<boolean> {
  try {
    const descendants = getDescendantIds(libraryStore.get().smartFilters, id);
    await getOpClient().smartFilter.delete({ id, planToken });
    const curSel = libraryStore.get().selection;
    if (curSel.kind === "smartFilter" && descendants.has(curSel.filterId)) {
      setSelection({ kind: "bucket", bucket: "all" });
    } else {
      await loadLibrary(true, { preserveSelection: true });
    }
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

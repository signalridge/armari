import {
  formatOpError,
  getOpClient,
  isLocalOnlyOpError,
  isUnavailableOpError,
} from "../../../api/client";
import type {
  StorageStats,
  SyncActiveJobView,
  SyncConflictView,
  SyncRemoteCheckIn,
  SyncRemoteCheckOut,
  SyncRemoteCreateIn,
  SyncRemoteUpdateIn,
  SyncRemoteView,
  SyncToolsView,
} from "../../../api/ops.gen";
import { getActiveMessages } from "../../../i18n/localeState";
import { isRemoteSyncEnabled, showToast, showOpError } from "../../../shell/app";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import { loadJobs } from "../../jobs/state";
import { loadLibrary, loadPaperDetail, libraryStore } from "../../library/state";
import { createStore } from "../../../ui/store";

export const SYNC_CONFLICT_PAGE_SIZE = 50;

export interface SyncState {
  loading: boolean;
  loaded: boolean;
  unavailable: boolean;
  localOnly: boolean;
  error: string | null;
  actionError: string | null;
  tools: SyncToolsView | null;
  remotes: SyncRemoteView[];
  conflicts: SyncConflictView[];
  unresolvedConflicts: number;
  hasMoreConflicts: boolean;
  nextConflictCursor: string;
  loadingMoreConflicts: boolean;
  storage: StorageStats | null;
  lastSyncAt: number | null;
  activeJob: SyncActiveJobView | null;
  runningSync: boolean;
  mutatingRemoteId: string | null;
  resolvingConflictId: number | null;
  checkingVisibility: boolean;
  visibilityByRemoteId: Record<string, SyncRemoteCheckOut>;
  formVisibilityCheck: SyncRemoteCheckOut | null;
  formVisibilityError: string | null;
  downloadingAttachmentIds: Record<string, boolean>;
}

const INITIAL_SYNC_STATE: SyncState = {
  loading: false,
  loaded: false,
  unavailable: false,
  localOnly: false,
  error: null,
  actionError: null,
  tools: null,
  remotes: [],
  conflicts: [],
  unresolvedConflicts: 0,
  hasMoreConflicts: false,
  nextConflictCursor: "",
  loadingMoreConflicts: false,
  storage: null,
  lastSyncAt: null,
  activeJob: null,
  runningSync: false,
  mutatingRemoteId: null,
  resolvingConflictId: null,
  checkingVisibility: false,
  visibilityByRemoteId: {},
  formVisibilityCheck: null,
  formVisibilityError: null,
  downloadingAttachmentIds: {},
};

export const syncStore = createStore<SyncState>({ ...INITIAL_SYNC_STATE });

export function resetSyncState(): void {
  syncStore.set({
    ...INITIAL_SYNC_STATE,
    visibilityByRemoteId: {},
    downloadingAttachmentIds: {},
  });
}

registerLibraryScopedReset(resetSyncState);

export function clearSyncFormVisibility(): void {
  const cur = syncStore.get();
  if (!cur.formVisibilityCheck && !cur.formVisibilityError) return;
  syncStore.update((s) => ({
    ...s,
    formVisibilityCheck: null,
    formVisibilityError: null,
  }));
}

/**
 * Loads sync remotes, exact unresolved conflict count, storage footprint,
 * active sync job progress, and:
 * - local git / git-lfs availability ONLY when probeTools is true AND remote_sync is on (M-S-06);
 * - the first bounded page of conflict details ONLY when includeConflicts is true.
 */
export async function loadSyncStatus(
  opts: { probeTools?: boolean; includeConflicts?: boolean } = {},
): Promise<void> {
  if (!isRemoteSyncEnabled()) {
    return;
  }
  const probeTools = Boolean(opts.probeTools);
  const includeConflicts = Boolean(opts.includeConflicts);
  syncStore.update((s) => ({ ...s, loading: true, error: null }));
  const client = getOpClient();
  try {
    const req: { probeTools?: boolean; includeConflicts?: boolean; conflictLimit?: number } = {};
    if (probeTools) req.probeTools = true;
    if (includeConflicts) {
      req.includeConflicts = true;
      req.conflictLimit = SYNC_CONFLICT_PAGE_SIZE;
    }
    const res = await client.sync.get(req);
    const unresolved = res.unresolvedConflicts ?? (res.conflicts?.length ?? 0);
    syncStore.update((s) => ({
      ...s,
      loading: false,
      loaded: true,
      unavailable: false,
      localOnly: false,
      error: null,
      tools: probeTools ? (res.tools ?? null) : (res.tools ?? s.tools),
      remotes: res.remotes ?? [],
      conflicts: includeConflicts ? (res.conflicts ?? []) : s.conflicts,
      unresolvedConflicts: unresolved,
      hasMoreConflicts: includeConflicts
        ? Boolean(res.hasMoreConflicts)
        : s.conflicts.length < unresolved,
      nextConflictCursor: includeConflicts ? (res.nextConflictCursor ?? "") : s.nextConflictCursor,
      storage: res.storage ?? null,
      lastSyncAt: res.lastSyncAt ?? null,
      activeJob: res.activeJob ?? null,
    }));
  } catch (err) {
    if (isLocalOnlyOpError(err)) {
      syncStore.update((s) => ({
        ...s,
        loading: false,
        loaded: true,
        localOnly: true,
        unavailable: false,
        error: null,
      }));
      return;
    }
    syncStore.update((s) => ({
      ...s,
      loading: false,
      unavailable: isUnavailableOpError(err),
      error: formatOpError(err),
    }));
  }
}

/**
 * Refreshes sync state on DomainJob events without re-probing git / git-lfs
 * subprocesses; tools are probed only on Sync page open or explicit
 * refresh.
 */
export function handleSyncJobDomainEvent(onSyncPage: boolean): Promise<void> {
  return loadSyncStatus({ probeTools: false, includeConflicts: onSyncPage });
}

export async function loadMoreSyncConflicts(): Promise<void> {
  if (!isRemoteSyncEnabled()) return;
  const cur = syncStore.get();
  if (cur.loadingMoreConflicts) return;
  if (!cur.hasMoreConflicts && cur.conflicts.length >= cur.unresolvedConflicts) return;
  const cursor =
    cur.nextConflictCursor ||
    (cur.conflicts.length > 0 ? String(cur.conflicts[cur.conflicts.length - 1]!.id) : "");

  syncStore.update((s) => ({ ...s, loadingMoreConflicts: true, actionError: null }));
  try {
    const res = await getOpClient().syncConflict.list({
      cursor: cursor || undefined,
      limit: SYNC_CONFLICT_PAGE_SIZE,
    });
    const incoming = res.items ?? [];
    syncStore.update((s) => {
      const seen = new Set(s.conflicts.map((c) => c.id));
      const merged = [...s.conflicts];
      for (const item of incoming) {
        if (!seen.has(item.id)) {
          seen.add(item.id);
          merged.push(item);
        }
      }
      return {
        ...s,
        loadingMoreConflicts: false,
        conflicts: merged,
        unresolvedConflicts: res.total ?? Math.max(s.unresolvedConflicts, merged.length),
        hasMoreConflicts: Boolean(res.hasMore),
        nextConflictCursor: res.nextCursor ?? "",
      };
    });
  } catch (err) {
    const msg = formatOpError(err);
    syncStore.update((s) => ({ ...s, loadingMoreConflicts: false, actionError: msg }));
    showToast(msg, "danger");
  }
}

export async function createSyncRemote(input: SyncRemoteCreateIn): Promise<SyncRemoteView | null> {
  if (!isRemoteSyncEnabled()) return null;
  const m = getActiveMessages();
  syncStore.update((s) => ({ ...s, actionError: null }));
  try {
    const res = await getOpClient().syncRemote.create(input);
    showToast(m.syncRemoteAddedToast());
    await loadSyncStatus({ probeTools: true, includeConflicts: true });
    return res.remote ?? null;
  } catch (err) {
    const msg = formatOpError(err);
    syncStore.update((s) => ({ ...s, actionError: msg }));
    showToast(msg, "danger");
    return null;
  }
}

export async function updateSyncRemote(
  id: string,
  expectedRevision: number,
  patch: Omit<SyncRemoteUpdateIn, "id" | "expectedRevision">,
  toastMessage?: string,
): Promise<SyncRemoteView | null> {
  if (!isRemoteSyncEnabled()) return null;
  const m = getActiveMessages();
  syncStore.update((s) => ({ ...s, mutatingRemoteId: id, actionError: null }));
  try {
    const res = await getOpClient().syncRemote.update({
      ...patch,
      id,
      expectedRevision,
    });
    showToast(toastMessage ?? m.syncRemoteUpdatedToast());
    await loadSyncStatus({ probeTools: false, includeConflicts: true });
    return res.remote ?? null;
  } catch (err) {
    const msg = formatOpError(err);
    syncStore.update((s) => ({ ...s, actionError: msg }));
    showToast(msg, "danger");
    return null;
  } finally {
    syncStore.update((s) => ({
      ...s,
      mutatingRemoteId: s.mutatingRemoteId === id ? null : s.mutatingRemoteId,
    }));
  }
}

export async function deleteSyncRemote(id: string): Promise<boolean> {
  if (!isRemoteSyncEnabled()) return false;
  const m = getActiveMessages();
  syncStore.update((s) => ({ ...s, mutatingRemoteId: id, actionError: null }));
  try {
    const res = await getOpClient().syncRemote.delete({ id });
    if (res.deleted) {
      syncStore.update((s) => {
        const nextVis = { ...s.visibilityByRemoteId };
        delete nextVis[id];
        return { ...s, visibilityByRemoteId: nextVis };
      });
      showToast(m.syncRemoteRemovedToast());
      await loadSyncStatus({ probeTools: false, includeConflicts: true });
      return true;
    }
    return false;
  } catch (err) {
    const msg = formatOpError(err);
    syncStore.update((s) => ({ ...s, actionError: msg }));
    showToast(msg, "danger");
    return false;
  } finally {
    syncStore.update((s) => ({
      ...s,
      mutatingRemoteId: s.mutatingRemoteId === id ? null : s.mutatingRemoteId,
    }));
  }
}

export async function checkSyncRemoteVisibility(
  input: SyncRemoteCheckIn,
): Promise<SyncRemoteCheckOut | null> {
  if (!isRemoteSyncEnabled()) return null;
  const targetRemoteId = input.id?.trim() || "";
  syncStore.update((s) => ({
    ...s,
    checkingVisibility: true,
    actionError: null,
    formVisibilityError: targetRemoteId ? s.formVisibilityError : null,
  }));
  try {
    const res = await getOpClient().syncRemote.check(input);
    syncStore.update((s) => ({
      ...s,
      checkingVisibility: false,
      visibilityByRemoteId: targetRemoteId
        ? { ...s.visibilityByRemoteId, [targetRemoteId]: res }
        : s.visibilityByRemoteId,
      formVisibilityCheck: targetRemoteId ? s.formVisibilityCheck : res,
      formVisibilityError: targetRemoteId ? s.formVisibilityError : null,
    }));
    return res;
  } catch (err) {
    const msg = formatOpError(err);
    syncStore.update((s) => ({
      ...s,
      checkingVisibility: false,
      actionError: targetRemoteId ? msg : s.actionError,
      formVisibilityError: targetRemoteId ? s.formVisibilityError : msg,
    }));
    if (targetRemoteId) {
      showToast(msg, "danger");
    }
    return null;
  }
}

export async function runSyncNow(remoteId?: string): Promise<boolean> {
  if (!isRemoteSyncEnabled()) return false;
  const m = getActiveMessages();
  syncStore.update((s) => ({ ...s, runningSync: true, actionError: null }));
  try {
    const res = await getOpClient().sync.run(remoteId ? { remoteId } : {});
    if (res.status === "done") {
      showToast(m.syncCompletedToast());
    } else {
      showToast(m.syncStartedToast());
    }
    await Promise.all([loadSyncStatus({ probeTools: false, includeConflicts: true }), loadJobs(true)]);
    return true;
  } catch (err) {
    const msg = formatOpError(err);
    syncStore.update((s) => ({ ...s, actionError: msg }));
    showToast(msg, "danger");
    return false;
  } finally {
    syncStore.update((s) => ({ ...s, runningSync: false }));
  }
}

export async function resolveSyncConflict(
  id: number,
  choice: "kept" | "discarded",
): Promise<boolean> {
  if (!isRemoteSyncEnabled()) return false;
  const m = getActiveMessages();
  syncStore.update((s) => ({ ...s, resolvingConflictId: id, actionError: null }));
  try {
    const res = await getOpClient().syncConflict.resolve({ id, choice });
    if (res.resolved) {
      showToast(m.syncConflictResolvedToast());
      await loadSyncStatus({ probeTools: false, includeConflicts: true });
      if (choice === "discarded") {
        await loadLibrary(true);
      }
      return true;
    }
    return false;
  } catch (err) {
    const msg = formatOpError(err);
    syncStore.update((s) => ({ ...s, actionError: msg }));
    showToast(msg, "danger");
    return false;
  } finally {
    syncStore.update((s) => ({
      ...s,
      resolvingConflictId: s.resolvingConflictId === id ? null : s.resolvingConflictId,
    }));
  }
}

export async function downloadRemoteAttachment(
  attachmentId: string,
  paperId?: string,
): Promise<boolean> {
  if (!isRemoteSyncEnabled() || !attachmentId) return false;
  if (syncStore.get().downloadingAttachmentIds[attachmentId]) return false;
  const m = getActiveMessages();
  syncStore.update((s) => ({
    ...s,
    downloadingAttachmentIds: { ...s.downloadingAttachmentIds, [attachmentId]: true },
  }));
  try {
    await getOpClient().sync.download({ attachmentId });
    showToast(m.syncRemotePdfDownloadedToast());
    await loadLibrary(true);
    if (paperId && libraryStore.get().selectedPaperId === paperId) {
      await loadPaperDetail(paperId);
    }
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  } finally {
    syncStore.update((s) => {
      const next = { ...s.downloadingAttachmentIds };
      delete next[attachmentId];
      return { ...s, downloadingAttachmentIds: next };
    });
  }
}

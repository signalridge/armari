import { formatOpError, getOpClient, isRevisionConflictError, isUnavailableOpError } from "../../../api/client";
import type { FeedEntry, Subscription } from "../../../api/ops.gen";
import { getActiveMessages } from "../../../i18n/localeState";
import { showToast, showOpError } from "../../../shell/app";
import { currentLibraryScope, registerLibraryScopedReset } from "../../../shell/libraryScope";
import { refreshApprovals } from "../../settings/state";
import { createStore } from "../../../ui/store";

export interface SubscriptionsState {
  subscriptions: Subscription[];
  selectedId: string | null;
  selectedEntryId: string | null;
  unreadOnly: boolean;
  feedEntries: FeedEntry[];
  feedNextCursor?: string;
  feedHasMore: boolean;
  unreadTotal: number;
  loading: boolean;
  refreshing: boolean;
  unavailable: boolean;
  error: string | null;
}

export const subscriptionsStore = createStore<SubscriptionsState>({
  subscriptions: [],
  selectedId: null,
  selectedEntryId: null,
  unreadOnly: false,
  feedEntries: [],
  feedNextCursor: undefined,
  feedHasMore: false,
  unreadTotal: 0,
  loading: false,
  refreshing: false,
  unavailable: false,
  error: null,
});

export async function loadSubscriptions(opts: { preserveLoaded?: boolean } = {}): Promise<void> {
  subscriptionsStore.update((s) => ({ ...s, loading: true, error: null }));
  const scope = currentLibraryScope();
  try {
    const [res] = await Promise.all([
      getOpClient().subscription.list({}),
      refreshApprovals(),
    ]);
    if (scope !== currentLibraryScope()) return;
    const subs = res.items ?? [];
    const curSel = subscriptionsStore.get().selectedId;
    const selectedId = curSel !== null && subs.some((s) => s.id === curSel) ? curSel : null;
    const unreadTotal = subs.reduce((acc, s) => acc + (s.unreadCount ?? 0), 0);
    subscriptionsStore.update((s) => ({
      ...s,
      subscriptions: subs,
      selectedId,
      unreadTotal,
      loading: false,
      unavailable: false,
    }));
    await loadFeedEntries(true, { preserveLoaded: opts.preserveLoaded });
  } catch (err) {
    if (scope !== currentLibraryScope()) return;
    subscriptionsStore.update((s) => ({
      ...s,
      loading: false,
      unavailable: isUnavailableOpError(err),
      error: formatOpError(err),
    }));
  }
}

// Request sequence: a reset (new selection or filter) starts a new chain, so a late answer of an
// older chain, including its next pages, is dropped.
let feedSeq = 0;

const FEED_AUTO_READ_DELAY_MS = 2000;
let autoReadTimer: ReturnType<typeof setTimeout> | null = null;

function clearAutoReadTimer(): void {
  if (autoReadTimer !== null) {
    clearTimeout(autoReadTimer);
    autoReadTimer = null;
  }
}

export function resetSubscriptionsForSwitch(): void {
  feedSeq += 1;
  clearAutoReadTimer();
  subscriptionsStore.set({
    subscriptions: [],
    selectedId: null,
    selectedEntryId: null,
    unreadOnly: false,
    feedEntries: [],
    feedNextCursor: undefined,
    feedHasMore: false,
    unreadTotal: 0,
    loading: false,
    refreshing: false,
    unavailable: false,
    error: null,
  });
}

registerLibraryScopedReset(resetSubscriptionsForSwitch);

export async function loadFeedEntries(
  reset = true,
  opts: { preserveLoaded?: boolean } = {},
): Promise<void> {
  const cur = subscriptionsStore.get();
  if (!reset && (!cur.feedHasMore || !cur.feedNextCursor)) return;
  const seq = reset ? ++feedSeq : feedSeq;
  const scope = currentLibraryScope();
  const stale = () => seq !== feedSeq || scope !== currentLibraryScope();
  const pageLimit =
    reset && opts.preserveLoaded
      ? Math.min(200, Math.max(40, cur.feedEntries.length))
      : 40;
  try {
    const res = await getOpClient().feed.list({
      subscriptionId: cur.selectedId || undefined,
      unreadOnly: cur.unreadOnly || undefined,
      page: {
        limit: pageLimit,
        cursor: reset ? undefined : cur.feedNextCursor,
      },
    });
    if (stale()) return;
    subscriptionsStore.update((s) => ({
      ...s,
      feedEntries: reset ? res.data ?? [] : [...s.feedEntries, ...(res.data ?? [])],
      feedNextCursor: res.nextCursor,
      feedHasMore: Boolean(res.nextCursor),
    }));
  } catch (err) {
    if (stale()) return;
    const msg = formatOpError(err);
    subscriptionsStore.update((s) => ({
      ...s,
      unavailable: s.unavailable || isUnavailableOpError(err),
      error: s.error || msg,
    }));
    if (!isUnavailableOpError(err)) {
      showToast(msg, "danger");
    }
  }
}

export function selectSubscription(id: string | null): void {
  clearAutoReadTimer();
  subscriptionsStore.update((s) => ({ ...s, selectedId: id, selectedEntryId: null }));
  void loadFeedEntries(true);
}

export function selectFeedEntry(id: string | null, autoReadDelayMs = FEED_AUTO_READ_DELAY_MS): void {
  clearAutoReadTimer();
  const prev = subscriptionsStore.get();
  const nextId = prev.selectedEntryId === id ? null : id;
  subscriptionsStore.update((s) => ({
    ...s,
    selectedEntryId: nextId,
  }));
  if (!nextId || autoReadDelayMs < 0) return;
  const entry = prev.feedEntries.find((e) => e.id === nextId);
  if (!entry || entry.readAt) return;
  const scope = currentLibraryScope();
  autoReadTimer = setTimeout(() => {
    autoReadTimer = null;
    if (scope !== currentLibraryScope()) return;
    const cur = subscriptionsStore.get();
    if (cur.selectedEntryId !== nextId) return;
    const latest = cur.feedEntries.find((e) => e.id === nextId);
    if (!latest || latest.readAt) return;
    // The entry stays listed under "unread only": the user is still reading it.
    void toggleFeedEntryRead(nextId, true, { keepListed: true });
  }, autoReadDelayMs);
}

export function setSubscriptionsUnreadOnly(unreadOnly: boolean): void {
  subscriptionsStore.update((s) => ({ ...s, unreadOnly }));
  void loadFeedEntries(true);
}

export async function refreshSubscriptions(id?: string): Promise<void> {
  subscriptionsStore.update((s) => ({ ...s, refreshing: true }));
  try {
    const res = await getOpClient().subscription.refresh({ id });
    if ("jobId" in res && "status" in res) {
      showToast(getActiveMessages().subscriptionsRefreshQueued());
    } else if ("summaries" in res) {
      const inserted = (res.summaries ?? []).reduce((sum, s) => sum + (s.inserted ?? 0), 0);
      showToast(getActiveMessages().subscriptionsRefreshedToast(inserted), "ok");
    }
    await loadSubscriptions();
  } catch (err) {
    showOpError(err, "danger");
  } finally {
    subscriptionsStore.update((s) => ({ ...s, refreshing: false }));
  }
}

export async function toggleFeedEntryRead(
  entryId: string,
  read: boolean,
  opts: { keepListed?: boolean } = {},
): Promise<void> {
  try {
    await getOpClient().feed.update({ ids: [entryId], read });
    subscriptionsStore.update((s) => {
      const target = s.feedEntries.find((e) => e.id === entryId);
      const wasRead = target ? Boolean(target.readAt) : undefined;
      const delta = wasRead === undefined || wasRead === read ? 0 : read ? -1 : 1;
      const nextReadAt = read ? (target?.readAt ?? Date.now()) : null;
      const nextEntries =
        s.unreadOnly && read && !opts.keepListed
          ? s.feedEntries.filter((e) => e.id !== entryId)
          : s.feedEntries.map((e) => (e.id === entryId ? { ...e, readAt: nextReadAt } : e));
      const subId = target?.subscriptionId;
      const nextSubs =
        delta !== 0 && subId
          ? s.subscriptions.map((sub) =>
              sub.id === subId
                ? { ...sub, unreadCount: Math.max(0, (sub.unreadCount ?? 0) + delta) }
                : sub,
            )
          : s.subscriptions;
      return {
        ...s,
        feedEntries: nextEntries,
        subscriptions: nextSubs,
        unreadTotal: Math.max(0, s.unreadTotal + delta),
      };
    });
  } catch (err) {
    showOpError(err, "danger");
  }
}

export async function markAllFeedRead(): Promise<void> {
  const cur = subscriptionsStore.get();
  try {
    if (cur.selectedId) {
      await getOpClient().feed.update({ subscriptionId: cur.selectedId, read: true });
    } else {
      const unreadSubIds = cur.subscriptions
        .filter((sub) => (sub.unreadCount ?? 0) > 0)
        .map((sub) => sub.id);
      if (unreadSubIds.length > 0) {
        await Promise.all(
          unreadSubIds.map((subscriptionId) =>
            getOpClient().feed.update({ subscriptionId, read: true }),
          ),
        );
      } else {
        const unreadIds = cur.feedEntries.filter((e) => !e.readAt).map((e) => e.id);
        if (unreadIds.length === 0) return;
        await getOpClient().feed.update({ ids: unreadIds, read: true });
      }
    }
    await loadSubscriptions();
    showToast(getActiveMessages().feedMarkedAllReadToast(), "ok");
  } catch (err) {
    showOpError(err, "danger");
  }
}

export async function addFeedEntryToLibrary(entryId: string): Promise<string | null> {
  try {
    const res = await getOpClient().feed.add({ entryId });
    await loadFeedEntries(true);
    if (res.paperId) {
      showToast(
        res.alreadyInLibrary
          ? getActiveMessages().feedAlreadyInLibraryToast()
          : getActiveMessages().discoverAddedToast(),
        "ok",
      );
      return res.paperId;
    }
    return null;
  } catch (err) {
    showOpError(err, "danger");
    return null;
  }
}

export async function createSubscription(input: {
  name: string;
  kind: "query" | "rss";
  query?: string;
  sources?: string[];
  feedUrl?: string;
  intervalMinutes?: number;
}): Promise<boolean> {
  try {
    await getOpClient().subscription.create(input);
    await loadSubscriptions();
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function updateSubscription(input: {
  id: string;
  expectedRevision: number;
  name?: string;
  query?: string;
  sources?: string[];
  feedUrl?: string;
  enabled?: boolean;
  intervalMinutes?: number;
}): Promise<boolean> {
  try {
    await getOpClient().subscription.update(input);
    await loadSubscriptions();
    return true;
  } catch (err) {
    if (isRevisionConflictError(err)) {
      await loadSubscriptions();
    }
    showOpError(err, "danger");
    return false;
  }
}

export async function deleteSubscription(id: string, expectedRevision: number): Promise<boolean> {
  try {
    await getOpClient().subscription.delete({ id, expectedRevision });
    subscriptionsStore.update((s) => ({
      ...s,
      selectedId: s.selectedId === id ? null : s.selectedId,
    }));
    await loadSubscriptions();
    return true;
  } catch (err) {
    if (isRevisionConflictError(err)) {
      await loadSubscriptions();
    }
    showOpError(err, "danger");
    return false;
  }
}

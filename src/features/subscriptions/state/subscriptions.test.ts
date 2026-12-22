import { afterEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { FeedEntry, OpClient } from "../../../api/ops.gen";
import { bumpLibraryScope } from "../../../shell/libraryScope";
import {
  loadSubscriptions,
  resetSubscriptionsForSwitch,
  selectFeedEntry,
  setSubscriptionsUnreadOnly,
  selectSubscription,
  subscriptionsStore,
  toggleFeedEntryRead,
} from "./subscriptions";

const initial = subscriptionsStore.get();

afterEach(() => {
  resetSubscriptionsForSwitch();
  resetOpClient();
  subscriptionsStore.set(initial);
});

function entry(id: string, readAt: number | null = null): FeedEntry {
  return {
    id,
    subscriptionId: "sub-1",
    externalId: id,
    title: id,
    authors: [],
    readAt,
    fetchedAt: 0,
  };
}

// A feed.list fake whose responses the test resolves by hand, in any order.
function controlledFeed() {
  const pending: Array<{ req: { subscriptionId?: string; unreadOnly?: boolean; page?: { cursor?: string } }; resolve: (r: unknown) => void }> = [];
  const client = {
    feed: {
      list: (req: never) => new Promise((resolve) => pending.push({ req, resolve })),
    },
  } as unknown as OpClient;
  setOpClientForTests(client);
  return pending;
}

describe("feed entry loading", () => {
  test("a late answer of the previous subscription never replaces the selected one", async () => {
    const pending = controlledFeed();
    selectSubscription("transformers");
    selectSubscription("vision");
    expect(pending.map((p) => p.req.subscriptionId)).toEqual(["transformers", "vision"]);
    pending[1]!.resolve({ data: [entry("vision-1")] });
    await Promise.resolve();
    pending[0]!.resolve({ data: [entry("transformers-1")] });
    await new Promise((r) => setTimeout(r, 0));
    const s = subscriptionsStore.get();
    expect(s.selectedId).toBe("vision");
    expect(s.feedEntries.map((e) => e.id)).toEqual(["vision-1"]);
  });

  test("an in-flight next page is dropped when the unread filter changes", async () => {
    const pending = controlledFeed();
    subscriptionsStore.update((s) => ({ ...s, feedEntries: [entry("a")], feedNextCursor: "c1", feedHasMore: true }));
    const { loadFeedEntries } = await import("./subscriptions");
    void loadFeedEntries(false);
    setSubscriptionsUnreadOnly(true);
    pending[1]!.resolve({ data: [entry("unread-1")] });
    await Promise.resolve();
    pending[0]!.resolve({ data: [entry("old-page-2")], nextCursor: "c2" });
    await new Promise((r) => setTimeout(r, 0));
    expect(subscriptionsStore.get().feedEntries.map((e) => e.id)).toEqual(["unread-1"]);
  });
});

describe("library switch", () => {
  test("a subscription list that started before a library switch is discarded", async () => {
    let resolveList: (r: unknown) => void = () => {};
    const client = {
      subscription: { list: () => new Promise((resolve) => (resolveList = resolve)) },
      approval: { list: async () => ({ items: [] }) },
    } as unknown as OpClient;
    setOpClientForTests(client);
    const load = loadSubscriptions();
    bumpLibraryScope();
    subscriptionsStore.update((s) => ({ ...s, subscriptions: [], loading: false }));
    resolveList({ items: [{ id: "old-library-sub", unreadCount: 3 }] });
    await load;
    const s = subscriptionsStore.get();
    expect(s.subscriptions).toEqual([]);
    expect(s.unreadTotal).toBe(0);
  });

  test("toggleFeedEntryRead patches entry and counts locally without resetting paginated feed entries", async () => {
    let listCalls = 0;
    setOpClientForTests({
      feed: {
        update: async () => ({ updated: 1 }),
        list: async () => {
          listCalls += 1;
          return { data: [] };
        },
      },
    } as unknown as OpClient);

    subscriptionsStore.set({
      subscriptions: [{ id: "sub-1", name: "Feed", kind: "rss", unreadCount: 2 } as never],
      selectedId: "sub-1",
      selectedEntryId: "e-1",
      unreadOnly: false,
      feedEntries: [entry("e-1", null), entry("e-2", null)],
      feedNextCursor: "page-2",
      feedHasMore: true,
      unreadTotal: 2,
      loading: false,
      refreshing: false,
      unavailable: false,
      error: null,
    });

    await toggleFeedEntryRead("e-1", true);
    expect(listCalls).toBe(0);
    expect(subscriptionsStore.get().feedEntries).toHaveLength(2);
    expect(Boolean(subscriptionsStore.get().feedEntries[0]?.readAt)).toBe(true);
    expect(subscriptionsStore.get().unreadTotal).toBe(1);
    expect(subscriptionsStore.get().subscriptions[0]?.unreadCount).toBe(1);
  });

  test("selectFeedEntry debounces auto mark-read and cancels if closed or switched early", async () => {
    const marked: string[][] = [];
    setOpClientForTests({
      feed: {
        update: async (req: { ids: string[]; read: boolean }) => {
          if (req.read) marked.push(req.ids);
          return { updated: req.ids.length };
        },
      },
    } as unknown as OpClient);

    subscriptionsStore.set({
      subscriptions: [{ id: "sub-1", name: "Feed", kind: "rss", unreadCount: 2 } as never],
      selectedId: "sub-1",
      selectedEntryId: null,
      unreadOnly: false,
      feedEntries: [entry("e-1", null), entry("e-2", null)],
      feedNextCursor: undefined,
      feedHasMore: false,
      unreadTotal: 2,
      loading: false,
      refreshing: false,
      unavailable: false,
      error: null,
    });

    // Expanding e-1 then collapsing it before delay elapses must not mark it read.
    selectFeedEntry("e-1", 15);
    selectFeedEntry("e-1", 15);
    await new Promise((r) => setTimeout(r, 25));
    expect(marked).toEqual([]);

    // Switching from e-1 to e-2 before delay marks only e-2 read.
    selectFeedEntry("e-1", 15);
    selectFeedEntry("e-2", 15);
    await new Promise((r) => setTimeout(r, 30));
    expect(marked).toEqual([["e-2"]]);
    expect(Boolean(subscriptionsStore.get().feedEntries[1]?.readAt)).toBe(true);

    // Under "unread only" the entry being read stays listed.
    subscriptionsStore.update((s) => ({ ...s, unreadOnly: true, selectedEntryId: null }));
    selectFeedEntry("e-1", 5);
    await new Promise((r) => setTimeout(r, 20));
    expect(marked.at(-1)).toEqual(["e-1"]);
    expect(subscriptionsStore.get().feedEntries.map((e) => e.id)).toContain("e-1");
    expect(subscriptionsStore.get().unreadTotal).toBe(0);
  });
});

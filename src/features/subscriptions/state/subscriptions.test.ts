import { afterEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient } from "../../../api/ops.gen";
import { bumpLibraryScope } from "../../../shell/libraryScope";
import { loadSubscriptions, setSubscriptionsUnreadOnly, selectSubscription, subscriptionsStore } from "./subscriptions";

const initial = subscriptionsStore.get();

afterEach(() => {
  resetOpClient();
  subscriptionsStore.set(initial);
});

function entry(id: string) {
  return { id, title: id } as never;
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
});

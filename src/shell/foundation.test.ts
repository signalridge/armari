import { describe, expect, test } from "bun:test";
import { patchProperties } from "../testGlobals";
import { createHashRouter, formatRoute, parseRoute } from "./router";
import { createRenderScheduler, createStore } from "../ui/store";

describe("createStore", () => {
  test("notifies subscribers only when value changes by Object.is", () => {
    const store = createStore({ count: 0, label: "init" });
    const seen: number[] = [];
    const unsub = store.subscribe((next) => seen.push(next.count));

    const current = store.get();
    store.set(current);
    expect(seen).toEqual([]);

    store.update((s) => ({ ...s, count: s.count + 1 }));
    store.update((s) => ({ ...s, count: s.count + 2 }));
    expect(seen).toEqual([1, 3]);

    unsub();
    store.set({ count: 99, label: "after" });
    expect(seen).toEqual([1, 3]);
  });

  test("reset restores deep initial state without mutating snapshot", () => {
    const store = createStore({ nested: { items: ["a"] }, count: 1 });
    store.update((s) => ({ nested: { items: [...s.nested.items, "b"] }, count: 2 }));
    expect(store.get()).toEqual({ nested: { items: ["a", "b"] }, count: 2 });

    store.reset();
    expect(store.get()).toEqual({ nested: { items: ["a"] }, count: 1 });

    // Mutate again to verify snapshot was cloned cleanly.
    store.get().nested.items.push("c");
    store.reset();
    expect(store.get()).toEqual({ nested: { items: ["a"] }, count: 1 });
  });

  test("patchProperties keeps globals writable and deletes newly added properties on restore", () => {
    const target: Record<string, unknown> = {};
    // Simulate a prior non-writable configurable property left on target.
    Object.defineProperty(target, "docLike", { value: undefined, configurable: true });

    const restore = patchProperties(target, { docLike: { ok: true }, added: 42 });
    expect(target.docLike).toEqual({ ok: true });
    // Writable during test even if previously non-writable.
    target.docLike = { updated: true };
    expect(target.docLike).toEqual({ updated: true });
    expect(target.added).toBe(42);

    restore();
    expect(Object.getOwnPropertyDescriptor(target, "added")).toBeUndefined();
    expect(Object.getOwnPropertyDescriptor(target, "docLike")?.value).toBeUndefined();
  });

  test("coalesces synchronous schedule() calls into one microtask render", async () => {
    let renders = 0;
    const sched = createRenderScheduler(() => {
      renders += 1;
    });
    sched.schedule();
    sched.schedule();
    sched.schedule();
    expect(renders).toBe(0);
    await Promise.resolve();
    expect(renders).toBe(1);
    sched.dispose();
  });
});

describe("hash router", () => {
  test("parses and formats library, workspaces, reader, jobs, and settings routes", () => {
    expect(parseRoute("")).toEqual({ name: "library" });
    expect(parseRoute("#/subscriptions/sub-1")).toEqual({
      name: "subscriptions",
      subscriptionId: "sub-1",
    });
    expect(parseRoute("#/graph/p-123")).toEqual({ name: "graph", paperId: "p-123" });
    expect(parseRoute("#/discover")).toEqual({ name: "discover" });
    expect(parseRoute("#/reader/paper%201?attachment=att-1&page=4")).toEqual({
      name: "reader",
      paperId: "paper 1",
      attachmentId: "att-1",
      page: 4,
    });
    expect(parseRoute("#/settings/privacy")).toEqual({ name: "settings", section: "privacy" });
    expect(parseRoute("#/settings/mcp")).toEqual({ name: "settings", section: "mcp" });
    expect(parseRoute("#/settings/remote")).toEqual({ name: "settings", section: "remote" });
    expect(parseRoute("#/settings/secrets")).toEqual({ name: "settings", section: "secrets" });
    expect(parseRoute("#/settings/unknown")).toEqual({ name: "settings", section: "general" });

    expect(formatRoute({ name: "reader", paperId: "p1", attachmentId: "a1", page: 3 })).toBe(
      "#/reader/p1?attachment=a1&page=3",
    );
    expect(formatRoute({ name: "settings", section: "mcp" })).toBe("#/settings/mcp");
    expect(formatRoute({ name: "settings", section: "remote" })).toBe("#/settings/remote");
  });

  test("createHashRouter emits route transitions and deduplicates identical routes", () => {
    const router = createHashRouter("#/library");
    const transitions: string[] = [];
    const unsub = router.subscribe((next, prev) => {
      transitions.push(`${prev.name}->${next.name}`);
    });

    router.navigate({ name: "library" });
    expect(transitions).toEqual([]);

    router.navigate({ name: "discover" });
    router.navigate({ name: "settings", section: "privacy" });
    expect(transitions).toEqual(["library->discover", "discover->settings"]);
    expect(router.current()).toEqual({ name: "settings", section: "privacy" });
    unsub();
  });

  test("handles malformed percent-encoding and invalid locator rects without throwing", () => {
    expect(() => parseRoute("#/reader/%ZZ")).not.toThrow();
    expect(parseRoute("#/reader/%E0%A4%A")).toEqual({
      name: "reader",
      paperId: "%E0%A4%A",
      attachmentId: undefined,
      page: undefined,
    });
    expect(() => createHashRouter("#/library/%ZZ")).not.toThrow();

    const locPayload = encodeURIComponent(
      JSON.stringify({
        attachment_id: "att-1",
        sha256: "abc",
        page_index: 2,
        rects: [null, [1, 2], ["a", 2, 3, 4], [1, Number.NaN, 3, 4], [10, 20, 30, 40]],
      }),
    );
    const parsed = parseRoute(`#/reader/p1?loc=${locPayload}`);
    expect(parsed).toEqual({
      name: "reader",
      paperId: "p1",
      attachmentId: undefined,
      page: undefined,
      locator: {
        attachment_id: "att-1",
        sha256: "abc",
        page_index: 2,
        page_label: undefined,
        rects: [[10, 20, 30, 40]],
        quote: undefined,
      },
    });
  });
});

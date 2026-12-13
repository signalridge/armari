import { describe, expect, test } from "bun:test";
import { createStore } from "../ui/store";
import { bindDockBadge } from "./dockBadge";

describe("bindDockBadge", () => {
  test("sends only changes and clears on zero and ignores unknown", () => {
    const store = createStore<{ needsReviewCount: number | null; other: number }>({ needsReviewCount: null, other: 0 });
    const sent: number[] = [];
    const off = bindDockBadge(store, async (n) => {
      sent.push(n);
    });
    store.update((s) => ({ ...s, needsReviewCount: 3 }));
    store.update((s) => ({ ...s, other: 1 }));
    store.update((s) => ({ ...s, needsReviewCount: 3 }));
    store.update((s) => ({ ...s, needsReviewCount: 0 }));
    store.update((s) => ({ ...s, needsReviewCount: null }));
    off();
    store.update((s) => ({ ...s, needsReviewCount: 9 }));
    expect(sent).toEqual([3, 0]);
  });
});

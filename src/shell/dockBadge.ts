import { setDockBadgeHost } from "../api/host";
import type { Store } from "../ui/store";

/** The slice of the library state the Dock badge needs. */
interface BadgeSource {
  needsReviewCount: number | null;
}

/**
 * Mirrors the number of papers waiting for review (spec section 12.4, Dock badge)
 * onto the app icon. Only changes are sent to the host; 0 clears the badge. An unknown
 * count (not loaded yet, or a secondary window such as quick paste) leaves the badge alone.
 * Returns the unsubscribe function.
 */
export function bindDockBadge(
  store: Store<BadgeSource>,
  send: (count: number) => Promise<void> = setDockBadgeHost,
): () => void {
  let last = -1;
  const push = (n: number | null) => {
    if (n == null) return;
    const next = Math.max(n, 0);
    if (next === last) return;
    last = next;
    void send(next).catch(() => {
      // The badge is cosmetic; a failed call retries on the next change.
      last = -1;
    });
  };
  push(store.get().needsReviewCount);
  return store.subscribe((s) => push(s.needsReviewCount));
}

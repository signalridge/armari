/// <reference lib="webworker" />
import { computeLayout, type LayoutInput } from "./layout";

// Runs the (pure, deterministic) force layout off the main thread for large graphs.
self.onmessage = (ev: MessageEvent<LayoutInput>) => {
  (self as unknown as { postMessage(m: unknown): void }).postMessage(computeLayout(ev.data));
};

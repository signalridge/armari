import { afterEach, describe, expect, test } from "bun:test";
import { patchProperties } from "../../../testGlobals";
import { FakeElement, flattenTemplate, flushMicrotasks, installFakeDom } from "./dom.testkit";
import { readerStore, resetReaderStateForTests } from "./readerState";
import { renderThumbnailStrip } from "./ThumbnailStrip";

function invokeRefCallback(tpl: unknown, targetEl: Element | undefined): void {
  const vals = flattenTemplate(tpl).values;
  for (const val of vals) {
    if (val && typeof val === "object" && "values" in val) {
      const inner = (val as { values: unknown[] }).values;
      if (typeof inner?.[0] === "function") {
        (inner[0] as (el?: Element) => void)(targetEl);
      }
    }
  }
}

describe("ThumbnailStrip lifecycle", () => {
  afterEach(async () => {
    await resetReaderStateForTests();
  });

  test("unmounting disconnects IntersectionObserver and cancels pending microtask sync", async () => {
    const localDom = installFakeDom();
    let observeCalls = 0;
    let disconnectCalls = 0;

    class MockIntersectionObserver {
      observe() {
        observeCalls += 1;
      }
      unobserve() {}
      disconnect() {
        disconnectCalls += 1;
      }
    }

    const restoreIO = patchProperties(globalThis, {
      IntersectionObserver: MockIntersectionObserver,
    });

    try {
      readerStore.update((s) => ({
        ...s,
        activeTabId: "tab-thumb-1",
        numPages: 2,
        currentPage: 1,
      }));

      const stripEl = new FakeElement("div", localDom.document);
      const card1 = new FakeElement("button", localDom.document);
      card1.setAttribute("data-page", "1");
      stripEl.appendChild(card1);
      (stripEl as unknown as { isConnected: boolean }).isConnected = true;
      stripEl.querySelectorAll = () => [card1];

      const tpl = renderThumbnailStrip();
      invokeRefCallback(tpl, stripEl as unknown as Element);
      expect(observeCalls).toBe(1);
      expect(disconnectCalls).toBe(0);

      // Simulate unmount (`ref(undefined)`): must disconnect the observer immediately.
      invokeRefCallback(tpl, undefined);
      expect(disconnectCalls).toBe(1);

      // Also verify pending microtask sync (scheduled when cards aren't in DOM yet) does not
      // attach a new observer after unmount.
      const emptyStripEl = new FakeElement("div", localDom.document);
      (emptyStripEl as unknown as { isConnected: boolean }).isConnected = true;
      emptyStripEl.querySelectorAll = () => [];
      const tpl2 = renderThumbnailStrip();
      invokeRefCallback(tpl2, emptyStripEl as unknown as Element);
      invokeRefCallback(tpl2, undefined);
      emptyStripEl.querySelectorAll = () => [card1];
      await flushMicrotasks(4);
      expect(observeCalls).toBe(1);
    } finally {
      restoreIO();
      localDom.cleanup();
    }
  });
});

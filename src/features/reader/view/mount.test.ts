import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient } from "../../../api/ops.gen";
import {
  FakeElement,
  type FakeDocument,
  flattenTemplate,
  flushMicrotasks,
  installFakeDom,
} from "./dom.testkit";
import { renderReaderView, setMountRenderForTests } from "./mount";
import {
  readerStore,
  resetReaderStateForTests,
  setOpenPDFForTests,
} from "./readerState";
import { createMockViewer } from "./readerState.testkit";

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

describe("Reader mount target updates", () => {
  let domCleanup: (() => void) | null = null;
  let fakeDoc: FakeDocument | null = null;

  beforeEach(async () => {
    const installed = installFakeDom();
    fakeDoc = installed.document;
    domCleanup = installed.cleanup;
    setMountRenderForTests(() => {});
    await resetReaderStateForTests();
  });

  afterEach(async () => {
    setOpenPDFForTests(null);
    resetOpClient();
    await resetReaderStateForTests();
    await flushMicrotasks(12);
    setMountRenderForTests(null);
    domCleanup?.();
    domCleanup = null;
    fakeDoc = null;
  });

  test("navigating to another paper or page on the same mounted host opens the new target", async () => {
    const openedUrls: string[] = [];
    setOpenPDFForTests(async (_container, url) => {
      openedUrls.push(url);
      return { ...createMockViewer(), numPages: 8 };
    });

    setOpClientForTests({
      paper: {
        get: async ({ selector }: { selector: { id?: string } }) => {
          const id = selector.id ?? "p1";
          return {
            id,
            title: `Paper ${id}`,
            citationKey: id,
            attachments: [
              {
                id: `att-${id}`,
                role: "main",
                kind: "pdf",
                sha256: `sha-${id}`,
                state: "ok",
              },
            ],
          };
        },
      },
      annotation: { list: async () => ({ items: [] }) },
      note: { list: async () => ({ items: [] }) },
    } as unknown as OpClient);

    const hostEl = new FakeElement("div", fakeDoc!);
    (hostEl as unknown as { isConnected: boolean }).isConnected = true;

    const tpl1 = renderReaderView({
      paperId: "p1",
      attachmentId: "att-p1",
      page: 1,
      onClose: () => {},
    });
    try {
      invokeRefCallback(tpl1, hostEl as unknown as Element);
      await flushMicrotasks(12);
      expect(openedUrls.length).toBe(1);
      expect(openedUrls[0]).toContain("att-p1");

      // Simulate lit-html re-rendering the same element with a new reader route target:
      // ref() is NOT called again by lit-html, only renderReaderView(newProps) runs.
      renderReaderView({
        paperId: "p2",
        attachmentId: "att-p2",
        page: 4,
        onClose: () => {},
      });
      await flushMicrotasks(12);

      expect(openedUrls.length).toBe(2);
      expect(openedUrls[1]).toContain("att-p2");
      expect(readerStore.get().currentPage).toBe(4);
    } finally {
      invokeRefCallback(tpl1, undefined);
      await flushMicrotasks(6);
    }
  });
});

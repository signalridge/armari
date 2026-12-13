import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { Locator } from "../../../api/locator";
import { installFakeDom } from "./dom.testkit";
import { resetAnnotationsStateForTests } from "./annotationsState";
import {
  navigateToLocator,
  openDocument,
  readerStore,
  resetReaderStateForTests,
  setOpenPDFForTests,
} from "./readerState";
import { createMockViewer } from "./readerState.testkit";

// Spec 8.7, "only GROBID / only the built-in parser": a highlight, note or search hit that has no
// region coordinates still opens at its page. Region highlights are drawn only when rects exist.
describe("reader locator without region coordinates", () => {
  let domCleanup: (() => void) | null = null;

  beforeEach(async () => {
    domCleanup = installFakeDom().cleanup;
    await resetReaderStateForTests();
    resetAnnotationsStateForTests();
    setOpenPDFForTests(async () => createMockViewer());
    await openDocument({ paperId: "p1", attachmentId: "att1", title: "Paper", url: "https://mock/att1", sha256: "sha-a" });
  });

  afterEach(async () => {
    setOpenPDFForTests(null);
    await resetReaderStateForTests();
    resetAnnotationsStateForTests();
    domCleanup?.();
    domCleanup = null;
  });

  const loc = (over: Partial<Locator>): Locator =>
    ({ attachment_id: "att1", sha256: "sha-a", page_index: 2, ...over }) as Locator;

  test("a locator with no rects and no quote goes to the page and draws no region", async () => {
    const res = await navigateToLocator(loc({}));
    expect(res?.status).toBe("exact");
    const s = readerStore.get();
    expect(s.currentPage).toBe(3);
    expect(s.activeHighlight).toBeNull();
    expect(s.locatorBanner).toBeNull();
  });

  test("an empty rects list is the same page-level jump", async () => {
    const res = await navigateToLocator(loc({ page_index: 1, rects: [] }));
    expect(res?.rects).toEqual([]);
    const s = readerStore.get();
    expect(s.currentPage).toBe(2);
    expect(s.activeHighlight).toBeNull();
  });

  test("a changed file with a quote that is nowhere on the page falls back to the page with a notice", async () => {
    const res = await navigateToLocator(loc({ sha256: "sha-other", page_index: 1, quote: "text that is gone" }));
    expect(res?.status).toBe("fallback");
    const s = readerStore.get();
    expect(s.currentPage).toBe(2);
    expect(s.activeHighlight).toBeNull();
    expect(s.locatorBanner?.messageKey).toBe("reader.locatorMoved");
  });

  test("with coordinates the region is drawn on the page (the contrast case)", async () => {
    await navigateToLocator(loc({ page_index: 0, rects: [[72, 100, 200, 120]] }));
    const s = readerStore.get();
    expect(s.currentPage).toBe(1);
    expect(s.activeHighlight?.pageIndex).toBe(0);
    expect(s.activeHighlight?.rects.length).toBe(1);
  });
});

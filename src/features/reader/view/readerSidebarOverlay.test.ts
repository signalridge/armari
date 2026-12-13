import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { saveProperties } from "../../../testGlobals";
import {
  closeReaderOverlaySidebar,
  isNarrowReader,
  READER_SIDEBAR_OVERLAY_MAX,
  READER_SIDEBAR_TOGGLE_SELECTOR,
  readerStore,
  resetReaderStateForTests,
} from "./readerState";

describe("reader overlay sidebar (narrow widths)", () => {
  let restore: () => void = () => {};
  let focused = 0;

  const setWidth = (w: number): void => {
    (globalThis as Record<string, unknown>).window = { innerWidth: w };
  };

  beforeEach(async () => {
    restore = saveProperties(globalThis, ["window", "document"]);
    focused = 0;
    (globalThis as Record<string, unknown>).document = {
      querySelector: (sel: string) => (sel === READER_SIDEBAR_TOGGLE_SELECTOR ? { focus: () => (focused += 1) } : null),
    };
    setWidth(READER_SIDEBAR_OVERLAY_MAX);
    await resetReaderStateForTests();
  });

  afterEach(async () => {
    restore();
    await resetReaderStateForTests();
  });

  test("Escape path closes the open overlay and returns focus to the toolbar toggle", () => {
    readerStore.update((s) => ({ ...s, sidebarOpen: true }));
    expect(isNarrowReader()).toBe(true);
    expect(closeReaderOverlaySidebar(true)).toBe(true);
    expect(readerStore.get().sidebarOpen).toBe(false);
    expect(focused).toBe(1);
  });

  test("outside-click and navigate paths close without stealing focus", () => {
    readerStore.update((s) => ({ ...s, sidebarOpen: true }));
    expect(closeReaderOverlaySidebar(false)).toBe(true);
    expect(focused).toBe(0);
  });

  test("a closed overlay reports false, so Escape falls through to closing the reader", () => {
    readerStore.update((s) => ({ ...s, sidebarOpen: false }));
    expect(closeReaderOverlaySidebar(true)).toBe(false);
    expect(focused).toBe(0);
  });

  test("a wide window keeps the in-flow sidebar: nothing to dismiss", () => {
    setWidth(READER_SIDEBAR_OVERLAY_MAX + 1);
    readerStore.update((s) => ({ ...s, sidebarOpen: true }));
    expect(closeReaderOverlaySidebar(true)).toBe(false);
    expect(readerStore.get().sidebarOpen).toBe(true);
  });
});

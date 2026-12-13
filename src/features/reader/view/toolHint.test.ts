import { describe, expect, test } from "bun:test";
import { dismissToolHint, readerStore, setActiveTool } from "./readerState";

describe("reader tool hint scope", () => {
  test("the hint belongs to the tab where the tool was picked and can be dismissed", () => {
    readerStore.update((s) => ({ ...s, activeTabId: "tab-a", toolHintTabId: null, activeTool: "select" }));
    setActiveTool("highlight");
    expect(readerStore.get().toolHintTabId).toBe("tab-a");

    // Switching tabs keeps the tool but the hint stays with the tab it was shown on.
    readerStore.update((s) => ({ ...s, activeTabId: "tab-b" }));
    expect(readerStore.get().activeTool).toBe("highlight");
    expect(readerStore.get().toolHintTabId).not.toBe(readerStore.get().activeTabId);

    readerStore.update((s) => ({ ...s, activeTabId: "tab-a" }));
    dismissToolHint();
    expect(readerStore.get().toolHintTabId).toBeNull();
    expect(readerStore.get().activeTool).toBe("highlight");

    setActiveTool("underline");
    expect(readerStore.get().toolHintTabId).toBe("tab-a");
    setActiveTool("select");
    expect(readerStore.get().toolHintTabId).toBeNull();
  });
});

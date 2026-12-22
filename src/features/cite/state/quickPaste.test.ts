import { afterEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import { OpClientError, type OpClient } from "../../../api/ops.gen";
import { appStore } from "../../../shell/app";
import { formatCitationKey, formatQuote } from "./keyFormat";
import { copyQuickPasteItem, quickPasteStore, resetQuickPasteState, searchQuickPaste } from "./quickPaste";

describe("quickPaste selection preservation and error toasts", () => {
  afterEach(() => {
    resetOpClient();
    resetQuickPasteState();
    appStore.update((s) => ({ ...s, toasts: [] }));
  });

  test("background refresh with preserveSelection keeps the active paper selected", async () => {
    setOpClientForTests({
      paper: {
        list: async () => ({
          data: [
            { id: "p1", title: "Paper 1", citationKey: "k1", creators: [] },
            { id: "p2", title: "Paper 2", citationKey: "k2", creators: [] },
            { id: "p3", title: "Paper 3", citationKey: "k3", creators: [] },
          ],
        }),
      },
    } as unknown as OpClient);

    await searchQuickPaste("");
    quickPasteStore.update((s) => ({ ...s, activeIndex: 1 }));
    expect(quickPasteStore.get().items[1]?.paperId).toBe("p2");

    await searchQuickPaste("", { preserveSelection: true });
    expect(quickPasteStore.get().activeIndex).toBe(1);
    expect(quickPasteStore.get().items[quickPasteStore.get().activeIndex]?.paperId).toBe("p2");
  });

  test("the citation key is copied in the chosen format", async () => {
    const copied: string[] = [];
    const item = { paperId: "p1", citationKey: "arik2021", title: "T", authors: [], venue: "" };
    for (const keyFormat of ["plain", "latex", "pandoc"] as const) {
      quickPasteStore.update((s) => ({ ...s, keyFormat }));
      await copyQuickPasteItem(item, "key", {
        copyFn: async (text) => {
          copied.push(text);
          return true;
        },
      });
    }
    expect(copied).toEqual(["arik2021", "\\cite{arik2021}", "[@arik2021]"]);
    expect(formatCitationKey("k", "plain")).toBe("k");
    expect(formatQuote("a\n  b", "k", "5", "plain")).toBe("“a b” [@k, p. 5]");
    expect(formatQuote("a b", "k", "xii", "latex")).toBe("``a b'' \\cite[p.~xii]{k}");
  });

  test("copyQuickPasteItem shows localized OpError toast with server detail instead of raw formatOpError", async () => {
    setOpClientForTests({
      citation: {
        export: async () => {
          throw new OpClientError({ code: "notFound", message: "missing paper", retryable: false });
        },
      },
    } as unknown as OpClient);

    const ok = await copyQuickPasteItem(
      { paperId: "p-missing", citationKey: "", title: "Missing", authors: [], venue: "" },
      "bibtex",
      { copyFn: async () => true },
    );
    expect(ok).toBe(false);
    const toast = appStore.get().toasts.at(-1);
    expect(toast?.tone).toBe("danger");
    expect(toast?.detail).toBe("missing paper");
  });
});

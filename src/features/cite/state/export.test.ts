import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient } from "../../../api/ops.gen";
import { patchProperties } from "../../../testGlobals";
import { parseSafeCslInline } from "../view/ExportDialog";
import {
  addExportStyle,
  closeExportDialogState,
  copyExportHtml,
  copyExportText,
  copyRichHtmlToClipboard,
  exportDownloadFilename,
  exportStore,
  openExportDialogState,
  removeExportStyle,
  resolveExportScope,
  setExportBibFormat,
  setExportCSLLocale,
  setExportCSLMode,
  setExportCSLStyle,
  setExportScopeKind,
  setExportTab,
} from "./export";
import { libraryStore } from "../../library/state/library";
import {
  copyQuickPasteItem,
  quickPasteStore,
  resetQuickPasteState,
  setQuickPasteFormatStyle,
} from "./quickPaste";

beforeEach(() => {
  libraryStore.reset();
  exportStore.reset();
  resetQuickPasteState();
  quickPasteStore.reset();
});

afterEach(() => {
  closeExportDialogState();
  exportStore.reset();
  resetQuickPasteState();
  quickPasteStore.reset();
  libraryStore.reset();
  resetOpClient();
});

describe("CSL formatted citations & BibLaTeX/RIS/CSL-JSON export state", () => {
  test("Export dialog routes formatted citations through citation.format and bibliography exports through citation.export", async () => {
    const calls: Array<{ op: string; input: unknown }> = [];
    setOpClientForTests({
      citationStyle: {
        list: async () => ({
          styles: [
            { id: "apa", title: "APA Style 7th edition", category: "author-date", defaultLocale: "en-US", license: "CC-BY-SA-3.0" },
            { id: "gb-t-7714-2015", title: "GB/T 7714-2015", category: "numeric", defaultLocale: "zh-CN", license: "CC-BY-SA-3.0" },
            { id: "ieee", title: "IEEE", category: "numeric", defaultLocale: "en-US", license: "CC-BY-SA-3.0" },
            { id: "chicago-author-date", title: "Chicago 18th", category: "author-date", defaultLocale: "en-US", license: "CC-BY-SA-3.0" },
          ],
          locales: ["en-US", "zh-CN", "zh-TW", "de-DE", "ar"],
        }),
      },
      citation: {
        format: async (input: { scope: unknown; style?: string; locale?: string; mode?: string }) => {
          calls.push({ op: "citation.format", input });
          return {
            style: input.style || "apa",
            locale: input.locale || "zh-CN",
            mode: input.mode || "bibliography",
            count: 1,
            text: `[1] 张伟, 李娜. 知识图谱构建方法[J]. 计算机学报, 2024.`,
            html: `<div class="csl-bib-body"><div class="csl-entry">[1] 张伟, 李娜. <i>知识图谱构建方法</i>[J]. 计算机学报, 2024.</div></div>`,
            paperIds: ["p-zh"],
            items: [],
          };
        },
        export: async (input: { scope: unknown; format?: string }) => {
          calls.push({ op: "citation.export", input });
          const fmt = input.format || "bibtex";
          return {
            format: fmt,
            count: 1,
            text: fmt === "ris" ? "TY  - JOUR\nTI  - Test\nER  -\n" : fmt === "csl-json" ? '[{"id":"k1"}]' : "@article{k1}",
            paperIds: ["p-zh"],
          };
        },
      },
    } as unknown as OpClient);

    libraryStore.update((s) => ({
      ...s,
      selection: { kind: "collection", collectionId: "col-42" },
    }));

    openExportDialogState({ tab: "formatted", paperId: "p-zh", scopeKind: "selected" });
    await Promise.resolve();
    await Promise.resolve();

    setExportCSLStyle("gb-t-7714-2015");
    setExportCSLLocale("zh-CN");
    setExportCSLMode("citation");
    await Promise.resolve();
    await Promise.resolve();

    const lastFormat = calls.filter((c) => c.op === "citation.format").at(-1)?.input as Record<string, unknown>;
    expect(lastFormat).toEqual({
      scope: { ids: ["p-zh"] },
      style: "gb-t-7714-2015",
      locale: "zh-CN",
      mode: "citation",
    });

    const copied: string[] = [];
    const copyFn = async (txt: string) => {
      copied.push(txt);
      return true;
    };
    expect(await copyExportText(copyFn)).toBe(true);
    expect(await copyExportHtml(copyFn)).toBe(true);
    expect(copied[0]).toContain("张伟, 李娜");
    expect(copied[1]).toContain('class="csl-entry"');

    // Switch to bibliography tab and test BibLaTeX, RIS, and CSL-JSON with collection scope.
    setExportTab("bibliography");
    setExportScopeKind("currentView");
    for (const fmt of ["biblatex", "ris", "csl-json"] as const) {
      setExportBibFormat(fmt);
      await Promise.resolve();
      await Promise.resolve();
      const call = calls.filter((c) => c.op === "citation.export").at(-1)?.input as Record<string, unknown>;
      expect(call).toEqual({
        scope: { collection: { id: "col-42" }, recursive: true },
        format: fmt,
      });
    }

    expect(exportDownloadFilename({ ...exportStore.get(), tab: "bibliography", bibFormat: "biblatex" })).toBe(
      "armari-references-biblatex.bib",
    );
    expect(exportDownloadFilename({ ...exportStore.get(), tab: "bibliography", bibFormat: "ris" })).toBe(
      "armari-references.ris",
    );
    expect(exportDownloadFilename({ ...exportStore.get(), tab: "bibliography", bibFormat: "csl-json" })).toBe(
      "armari-references.csl.json",
    );
  });

  test("Quick Paste formatted mode uses the selected CSL style", async () => {
    let seenInput: unknown = null;
    setOpClientForTests({
      citation: {
        format: async (input: unknown) => {
          seenInput = input;
          return {
            style: "ieee",
            locale: "en-US",
            mode: "bibliography",
            count: 1,
            text: '[1] A. Vaswani and N. Shazeer, “Attention Is All You Need,” 2017.',
            html: "",
            paperIds: ["p2"],
            items: [],
          };
        },
      },
    } as unknown as OpClient);

    setQuickPasteFormatStyle("ieee");
    expect(quickPasteStore.get().formatStyle).toBe("ieee");

    let copied = "";
    const ok = await copyQuickPasteItem(
      {
        paperId: "p2",
        citationKey: "vaswani2017attention",
        title: "Attention Is All You Need",
        authors: ["Ashish Vaswani"],
        year: 2017,
        venue: "NeurIPS",
      },
      "formatted",
      {
        copyFn: async (t) => {
          copied = t;
          return true;
        },
      },
    );
    expect(ok).toBe(true);
    expect(seenInput).toEqual({
      scope: { ids: ["p2"] },
      style: "ieee",
      mode: "bibliography",
    });
    expect(copied).toContain("Attention Is All You Need");
  });

  test("parseSafeCslInline parses italics/bold/sup/sub/small-caps/underline and preserves escaped angle brackets safely", () => {
    const segs = parseSafeCslInline(
      'Author, A. (2024). A &lt; B &amp; C. <i>Journal</i><sup>1</sup> <span style="text-decoration:underline;">Under</span> <span style="font-variant:small-caps;">Caps</span> <script>alert(1)</script>',
    );
    expect(segs.some((s) => s.italic && s.text === "Journal")).toBe(true);
    expect(segs.some((s) => s.sup && s.text === "1")).toBe(true);
    expect(segs.some((s) => s.underline && s.text === "Under")).toBe(true);
    expect(segs.some((s) => s.smallCaps && s.text === "Caps")).toBe(true);
    expect(segs.map((s) => s.text).join("")).toContain("A < B & C.");
    // Unknown tags are kept as inert plain text (rendered via lit-html text nodes, never executed).
    expect(segs.map((s) => s.text).join("")).toContain("<script>alert(1)</script>");
  });

  test("currentView handles zero-hit search, trash, smartFilterId, and escaped tags", async () => {
    const calls: Array<{ op: string; input: unknown }> = [];
    setOpClientForTests({
      citationStyle: {
        list: async () => ({ styles: [], locales: [] }),
      },
      citation: {
        format: async (input: unknown) => {
          calls.push({ op: "citation.format", input });
          return { style: "apa", locale: "en-US", mode: "bibliography", count: 1, text: "OK", html: "OK", paperIds: ["p1"], items: [] };
        },
        export: async (input: unknown) => {
          calls.push({ op: "citation.export", input });
          return { format: "bibtex", count: 1, text: "@article{k1}", paperIds: ["p1"] };
        },
      },
    } as unknown as OpClient);

    // 1. Zero-hit search must short-circuit to empty and NEVER fall back to { all: true }.
    libraryStore.update((s) => ({
      ...s,
      query: "nonexistent-needle",
      searchHits: [],
      selection: { kind: "bucket", bucket: "all" },
    }));
    const zeroRes = resolveExportScope("currentView", null);
    expect(zeroRes.empty).toBe(true);
    openExportDialogState({ tab: "formatted", paperId: null, scopeKind: "currentView", bibFormat: "bibtex" });
    await Promise.resolve();
    await Promise.resolve();
    expect(calls.length).toBe(0);
    expect(exportStore.get().count).toBe(0);
    expect(exportStore.get().text).toBe("");

    // 2. Trash bucket sets onlyDeleted: true.
    libraryStore.update((s) => ({
      ...s,
      query: "",
      selection: { kind: "bucket", bucket: "trash" },
    }));
    expect(resolveExportScope("currentView", null)).toEqual({
      scope: { all: true },
      onlyDeleted: true,
    });
    setExportTab("bibliography");
    await Promise.resolve();
    await Promise.resolve();
    expect(calls.at(-1)).toEqual({
      op: "citation.export",
      input: { scope: { all: true }, format: "bibtex", onlyDeleted: true },
    });

    // 3. SmartFilter passes smartFilterId so backend intersects ancestor queries (M-I-12).
    libraryStore.update((s) => ({
      ...s,
      query: "",
      selection: { kind: "smartFilter", filterId: "sf-child", name: "Child", query: "year:2024" },
    }));
    expect(resolveExportScope("currentView", null)).toEqual({
      scope: { all: true },
      smartFilterId: "sf-child",
    });

    // 4. Tag filter quotes and escapes quotes/backslashes.
    libraryStore.update((s) => ({
      ...s,
      query: "",
      selection: { kind: "tag", tagName: 'ml "vision" \\ 2024' },
    }));
    expect(resolveExportScope("currentView", null)).toEqual({
      scope: { filter: 'tag:"ml \\"vision\\" \\\\ 2024"' },
    });

    // 5. Multi-select papers preserve caller order when scopeKind === "selected".
    expect(resolveExportScope("selected", "p1", ["p3", "p1", "p2"])).toEqual({
      scope: { ids: ["p3", "p1", "p2"] },
    });
  });

  test("copyRichHtmlToClipboard writes ClipboardItem when available and falls back cleanly", async () => {
    const written: unknown[] = [];
    class FakeClipboardItem {
      items: Record<string, Blob>;
      constructor(items: Record<string, Blob>) {
        this.items = items;
      }
    }
    const restoreGlobals = patchProperties(globalThis, {
      ClipboardItem: FakeClipboardItem,
      navigator: {
        clipboard: {
          write: async (items: unknown[]) => {
            written.push(...items);
          },
        },
      },
    });
    try {
      const ok = await copyRichHtmlToClipboard("<i>Title</i>", "Title", async () => false);
      expect(ok).toBe(true);
      expect(written.length).toBe(1);
      const entry = written[0] as { items: Record<string, Blob> };
      expect(Object.keys(entry.items).sort()).toEqual(["text/html", "text/plain"]);
    } finally {
      restoreGlobals();
    }

    // Fallback path when ClipboardItem is unavailable.
    let fallbackText = "";
    const okFallback = await copyRichHtmlToClipboard("<i>Title</i>", "Title", async (t) => {
      fallbackText = t;
      return true;
    });
    expect(okFallback).toBe(true);
    expect(fallbackText).toBe("<i>Title</i>");
  });

  test("adding a style selects it everywhere, removing it falls back to APA", async () => {
    const base = { category: "numeric", defaultLocale: "en-US", license: "" };
    let styles = [{ id: "apa", title: "APA", ...base }];
    setOpClientForTests({
      citationStyle: {
        list: async () => ({ styles, locales: ["en-US"] }),
        add: async ({ path }: { path: string }) => {
          const added = { id: "nature", title: path, userAdded: true, ...base };
          styles = [...styles, added];
          return added;
        },
        remove: async ({ id }: { id: string }) => {
          styles = styles.filter((s) => s.id !== id);
          return { id, removed: true };
        },
      },
    } as unknown as OpClient);

    await addExportStyle("/tmp/nature.csl");
    expect(exportStore.get().cslStyle).toBe("nature");
    expect(exportStore.get().styles.map((s) => s.id)).toEqual(["apa", "nature"]);
    expect(quickPasteStore.get().availableStyles.map((s) => s.id)).toEqual(["apa", "nature"]);

    await removeExportStyle("nature");
    expect(exportStore.get().cslStyle).toBe("apa");
    expect(quickPasteStore.get().availableStyles.map((s) => s.id)).toEqual(["apa"]);
  });
});

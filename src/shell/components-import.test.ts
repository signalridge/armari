import { describe, expect, test } from "bun:test";
import { setOpClientForTests } from "../api/client";
import type { OpClient } from "../api/ops.gen";
import {
  discoverStore,
  loadDiscoverSources,
  searchDiscover,
  setDiscoverInput,
} from "../features/discover/state/discover";
import {
  loadSubscriptions,
  subscriptionsStore,
} from "../features/subscriptions/state/subscriptions";
import { parseStagedInput, submitStagedImports } from "../features/import/view/ImportDialog";
import { installComponentHooks } from "./components.testkit";

installComponentHooks();

describe("import staging parser and real op submission", () => {
  test("detects DOI, arXiv URLs, BibTeX, RIS, and PDF file paths", () => {
    const doiItems = parseStagedInput("10.1038/s41586-024-08328-6\nhttps://arxiv.org/abs/2407.00956");
    expect(doiItems).toHaveLength(2);
    expect(doiItems[0]?.kind).toBe("doi");
    expect(doiItems[0]?.detectedId).toBe("10.1038/s41586-024-08328-6");
    expect(doiItems[1]?.kind).toBe("arxiv");
    expect(doiItems[1]?.detectedId).toBe("arXiv:2407.00956");

    const bibItems = parseStagedInput("@article{bahri2022scarf, title={SCARF}}");
    expect(bibItems[0]?.kind).toBe("bibtex");

    const risItems = parseStagedInput("TY  - JOUR\nTI  - Test\nER  -");
    expect(risItems[0]?.kind).toBe("ris");

    const pdfItems = parseStagedInput("/Users/alice/Downloads/scarf.pdf");
    expect(pdfItems[0]?.kind).toBe("pdf");
    expect(pdfItems[0]?.label).toBe("scarf.pdf");
    expect(pdfItems[0]?.rawPath).toBe("/Users/alice/Downloads/scarf.pdf");
  });

  test("submitStagedImports sends managed/linked linkMode and records per-item outcomes", async () => {
    const calls: Array<{ op: string; input: Record<string, unknown> }> = [];
    setOpClientForTests({
      import: {
        file: async (input: Record<string, unknown>) => {
          calls.push({ op: "import.file", input });
          const paths = (input.paths as string[]) ?? [];
          return {
            items: paths.map((source) => ({ source, outcome: "imported" })),
            imported: paths.length,
            duplicates: 0,
            failed: 0,
          };
        },
        identifier: async (input: Record<string, unknown>) => {
          calls.push({ op: "import.identifier", input });
          return { duplicate: true };
        },
        bibliography: async (input: Record<string, unknown>) => {
          calls.push({ op: "import.bibliography", input });
          return { items: [], imported: 1, duplicates: 0, failed: 0 };
        },
      },
    } as unknown as OpClient);

    const files = parseStagedInput("/tmp/a.pdf\n/tmp/b.pdf");
    files[1]!.isPrivate = true;
    const dois = parseStagedInput("10.1038/s41586-024-08328-6");
    const bib = parseStagedInput("@article{k, title={T}}");
    const summary = await submitStagedImports([...files, ...dois, ...bib], "move");

    expect(summary).toEqual({ imported: 3, duplicates: 1, failed: 0, errors: [] });
    expect(calls[0]).toEqual({
      op: "import.file",
      input: { paths: ["/tmp/a.pdf"], linkMode: "managed", moveSource: true, private: false },
    });
    expect(calls[1]).toEqual({
      op: "import.file",
      input: { paths: ["/tmp/b.pdf"], linkMode: "managed", moveSource: true, private: true },
    });
    expect(files[0]?.outcome).toBe("imported");
    expect(dois[0]?.outcome).toBe("duplicate");
    expect(bib[0]?.outcome).toBe("imported");

    calls.length = 0;
    const linked = parseStagedInput("/tmp/c.pdf");
    await submitStagedImports(linked, "linked");
    expect(calls[0]?.input).toEqual({
      paths: ["/tmp/c.pdf"],
      linkMode: "linked",
      moveSource: false,
      private: false,
    });
  });

  test("submitStagedImports matches res.items by source path when folders expand (Fix D)", async () => {
    setOpClientForTests({
      import: {
        file: async () => ({
          items: [
            { source: "/tmp/dirA/p1.pdf", outcome: "imported" },
            { source: "/tmp/dirA/p2.pdf", outcome: "imported" },
            { source: "/tmp/dup.pdf", outcome: "duplicate", duplicate: true },
            { source: "/tmp/new.pdf", outcome: "imported" },
          ],
          imported: 3,
          duplicates: 1,
          failed: 0,
        }),
      },
    } as unknown as OpClient);

    const staged = parseStagedInput("/tmp/dirA\n/tmp/dup.pdf\n/tmp/new.pdf");
    const summary = await submitStagedImports(staged, "managed");
    expect(summary).toEqual({ imported: 3, duplicates: 1, failed: 0, errors: [] });
    expect(staged[0]?.outcome).toBe("imported");
    expect(staged[1]?.outcome).toBe("duplicate");
    expect(staged[2]?.outcome).toBe("imported");
  });
});

describe("discover and subscriptions stores", () => {
  test("discovers sources/results and preserves null (all entries) selection on subscription reload", async () => {
    setOpClientForTests({
      discover: {
        list: async () => ({
          items: [{ name: "arxiv", label: "arXiv", enabled: true }],
        }),
        search: async (input: { keywords?: string }) => ({
          data: [
            {
              title: `Paper about ${input.keywords}`,
              creators: [],
              sources: ["arxiv"],
              inLibrary: false,
            },
          ],
          total: 1,
        }),
      },
      subscription: {
        list: async () => ({
          items: [{ id: "sub-1", name: "cs.LG", kind: "rss", unreadCount: 3 }],
        }),
      },
      feed: {
        list: async () => ({
          data: [{ id: "fe-1", subscriptionId: "sub-1", title: "New Paper" }],
        }),
      },
      approval: {
        list: async () => ({ items: [] }),
      },
    } as unknown as OpClient);

    await loadDiscoverSources();
    expect(discoverStore.get().selectedSources).toEqual(["arxiv"]);
    setDiscoverInput("transformers");
    await searchDiscover(true);
    expect(discoverStore.get().items).toHaveLength(1);

    subscriptionsStore.update((s) => ({ ...s, selectedId: null }));
    await loadSubscriptions();
    expect(subscriptionsStore.get().selectedId).toBeNull();
    expect(subscriptionsStore.get().feedEntries).toHaveLength(1);
  });
});


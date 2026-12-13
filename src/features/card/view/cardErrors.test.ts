import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { ExtractionViewOut, OpClient, PaperGetOut } from "../../../api/ops.gen";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import { appStore } from "../../../shell/app";
import { libraryStore } from "../../library/state/library";
import { settingsStore } from "../../settings/state";
import {
  extractionErrorKey,
  extractionStore,
  loadDetailExtraction,
  resetExtractionStateForTests,
  runPaperExtraction,
  selectExtractionSchema,
} from "../state/extraction";
import { renderCardTab, resetCardTabSessionForTests } from "./CardTab";

function renderToString(tpl: unknown): string {
  if (tpl == null || typeof tpl === "symbol") return "";
  if (typeof tpl === "string" || typeof tpl === "number" || typeof tpl === "boolean") return String(tpl);
  if (Array.isArray(tpl)) return tpl.map(renderToString).join("");
  const t = tpl as { strings?: readonly string[]; values?: unknown[] };
  if (!Array.isArray(t.strings)) return "";
  let out = "";
  for (let i = 0; i < t.strings.length; i++) {
    out += t.strings[i] ?? "";
    if (t.values && i < t.values.length) out += renderToString(t.values[i]);
  }
  return out;
}

function paperOf(id: string): PaperGetOut {
  return {
    id,
    seq: 1,
    revision: 1,
    status: "ok",
    type: "article",
    title: `Paper ${id}`,
    creators: [],
    tags: [],
    collections: [],
    attachments: [],
    notes: [],
    hasFulltext: true,
    private: false,
    flagged: false,
    readStatus: "unread",
    addedAt: 1,
    updatedAt: 1,
  } as unknown as PaperGetOut;
}

const FAIL = "upstream model unavailable";

function extracted(paperId: string, schemaId: string): ExtractionViewOut {
  return {
    extracted: true,
    paperId,
    schemaId,
    schemaVersion: 1,
    data: { tldr: "ok" },
  } as unknown as ExtractionViewOut;
}

function stubClient(run: () => Promise<ExtractionViewOut>, get: (schemaId?: string) => ExtractionViewOut): void {
  const paper = paperOf("p1");
  setOpClientForTests({
    paper: {
      get: async () => paper,
      list: async () => ({ data: [], total: 0 }),
      counts: async () => ({ all: 1, recent: 0, flagged: 0, unread: 1, needsReview: 0, trash: 0 }),
      related: async () => ({ items: [] }),
      duplicates: async () => ({ items: [] }),
    },
    citation: { export: async () => ({ format: "bibtex", count: 1, text: "", paperIds: [] }) },
    extractionSchema: { list: async () => ({ items: [] }) },
    extraction: {
      run,
      get: async (input: { schemaId?: string }) => get(input.schemaId),
    },
  } as unknown as OpClient);
}

function select(paper: PaperGetOut): void {
  libraryStore.update((s) => ({ ...s, selectedPaperId: paper.id, detailPaper: paper, detailExtraction: null }));
}

beforeEach(() => {
  libraryStore.reset();
  appStore.reset();
});

afterEach(() => {
  resetOpClient();
  resetExtractionStateForTests();
  resetCardTabSessionForTests();
  setActiveCatalogLocale("en");
  libraryStore.reset();
  appStore.reset();
});

describe("Card tab extraction failure banner", () => {
  test("a failed run stores the error per paper+schema and renders the banner", async () => {
    const paper = paperOf("p1");
    stubClient(async () => Promise.reject(new Error(FAIL)), () => ({ extracted: false, paperId: "p1" }) as ExtractionViewOut);
    select(paper);
    expect(await runPaperExtraction("p1", false, "paper_card")).toBe(false);
    expect(Object.keys(extractionStore.get().errorByPaperId)).toEqual([extractionErrorKey("p1", "paper_card")]);
    const out = renderToString(renderCardTab(paper));
    expect(out).toContain("Extraction failed");
    expect(out).toContain(FAIL);
  });

  test("a skipped run without an LLM names the setting to configure", async () => {
    const paper = paperOf("p1");
    stubClient(
      async () => Promise.reject(new Error("extraction job skipped: LLM provider not configured")),
      () => ({ extracted: false, paperId: "p1" }) as ExtractionViewOut,
    );
    select(paper);
    await runPaperExtraction("p1", false, "paper_card");
    const out = renderToString(renderCardTab(paper));
    expect(out).toContain("No LLM provider configured in Settings");
    expect(out).not.toContain("temporarily unavailable");
  });

  test("without an LLM provider the primary action opens the provider settings", () => {
    const paper = paperOf("p1");
    stubClient(async () => extracted("p1", "paper_card"), () => ({ extracted: false, paperId: "p1" }) as ExtractionViewOut);
    select(paper);
    const prev = settingsStore.get().services;
    try {
      settingsStore.update((s) => ({
        ...s,
        services: [{ name: "llm", kind: "llm", enabled: false, loopback: false }],
      }));
      const missing = renderToString(renderCardTab(paper));
      expect(missing).toContain("Configure LLM provider");
      expect(missing).not.toContain("Extract Paper Card");
      settingsStore.update((s) => ({
        ...s,
        services: [{ name: "llm", kind: "llm", enabled: true, provider: "openai", loopback: false }],
      }));
      const ready = renderToString(renderCardTab(paper));
      expect(ready).toContain("Extract Paper Card");
      expect(ready).not.toContain("Configure LLM provider");
    } finally {
      settingsStore.update((s) => ({ ...s, services: prev }));
    }
  });

  test("a retry clears the banner when it starts and when it succeeds", async () => {
    const paper = paperOf("p1");
    let fail = true;
    stubClient(
      async () => (fail ? Promise.reject(new Error(FAIL)) : extracted("p1", "paper_card")),
      () => ({ extracted: false, paperId: "p1" }) as ExtractionViewOut,
    );
    select(paper);
    await runPaperExtraction("p1", false, "paper_card");
    expect(renderToString(renderCardTab(paper))).toContain(FAIL);
    fail = false;
    expect(await runPaperExtraction("p1", false, "paper_card")).toBe(true);
    expect(extractionStore.get().errorByPaperId).toEqual({});
    expect(renderToString(renderCardTab(paper))).not.toContain("Extraction failed");
  });

  test("a reload that finds an existing card clears the error (batch or background success)", async () => {
    const paper = paperOf("p1");
    let found = false;
    stubClient(
      async () => Promise.reject(new Error(FAIL)),
      () => (found ? extracted("p1", "paper_card") : ({ extracted: false, paperId: "p1" } as ExtractionViewOut)),
    );
    select(paper);
    await runPaperExtraction("p1", false, "paper_card");
    expect(extractionStore.get().errorByPaperId[extractionErrorKey("p1", "paper_card")]).toBe(FAIL);
    await loadDetailExtraction("p1", "paper_card");
    expect(extractionStore.get().errorByPaperId[extractionErrorKey("p1", "paper_card")]).toBe(FAIL);
    found = true;
    await loadDetailExtraction("p1", "paper_card");
    expect(extractionStore.get().errorByPaperId).toEqual({});
  });

  test("another schema does not show the error", async () => {
    const paper = paperOf("p1");
    stubClient(async () => Promise.reject(new Error(FAIL)), () => ({ extracted: false, paperId: "p1" }) as ExtractionViewOut);
    select(paper);
    await runPaperExtraction("p1", false, "paper_card");
    await selectExtractionSchema("p1", "other_schema");
    expect(renderToString(renderCardTab(paper))).not.toContain(FAIL);
    await selectExtractionSchema("p1", "paper_card");
    expect(renderToString(renderCardTab(paper))).toContain(FAIL);
  });

  test("another paper does not show the error", async () => {
    const p1 = paperOf("p1");
    const p2 = paperOf("p2");
    stubClient(async () => Promise.reject(new Error(FAIL)), () => ({ extracted: false, paperId: "p2" }) as ExtractionViewOut);
    select(p1);
    await runPaperExtraction("p1", false, "paper_card");
    select(p2);
    expect(renderToString(renderCardTab(p2))).not.toContain(FAIL);
  });

  test("the extract button shows a busy spinner while running", async () => {
    const paper = paperOf("p1");
    stubClient(() => new Promise(() => {}), () => ({ extracted: false, paperId: "p1" }) as ExtractionViewOut);
    select(paper);
    void runPaperExtraction("p1", false, "paper_card");
    const out = renderToString(renderCardTab(paper));
    expect(out).toContain("aria-busy");
    expect(out).toContain("Extracting");
  });
});

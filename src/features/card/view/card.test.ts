import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import { patchProperties } from "../../../testGlobals";
import type {
  ExtractionApplyTagsIn,
  ExtractionBatchIn,
  ExtractionBatchOut,
  ExtractionConfirmIn,
  ExtractionEditAddIn,
  ExtractionEditDiscardIn,
  ExtractionEditKeepIn,
  ExtractionEditRemoveIn,
  ExtractionEditSetIn,
  ExtractionExportIn,
  ExtractionRunIn,
  ExtractionViewOut,
  OpClient,
  PaperGetOut,
  PaperSummaryView,
} from "../../../api/ops.gen";
import { appStore, router } from "../../../shell/app";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import {
  addCardEdit,
  closeBatchExtractDialog,
  confirmCardEvidence,
  convertKeywordsToAutoTags,
  discardCardEdit,
  ensureCardSummariesForPapers,
  exportCard,
  extractionStore,
  invalidateCardSummaries,
  keepCardEdit,
  loadExtractionSchemas,
  openBatchExtractDialog,
  openEvidenceInReader,
  removeCardEdit,
  resetExtractionStateForTests,
  runPaperExtraction,
  selectExtractionSchema,
  setBatchExtractForce,
  setBatchExtractScopeKind,
  setCardEdit,
  submitBatchExtract,
  toReaderLocator,
} from "../state/extraction";
import {
  libraryStore,
  loadPaperDetail,
  refreshLibraryOnEvent,
  toggleColumnVisibility,
} from "../../library/state/library";
import { resetCardTabSessionForTests, renderCardTab } from "./CardTab";
import { renderDetailPane } from "../../library/view/DetailPane";
import { renderBatchExtractDialog, renderLibraryView } from "../../library/view/LibraryView";

function renderToString(tpl: unknown): string {
  if (tpl == null || typeof tpl === "symbol") return "";
  if (typeof tpl === "string" || typeof tpl === "number" || typeof tpl === "boolean") {
    return String(tpl);
  }
  if (Array.isArray(tpl)) return tpl.map(renderToString).join("");
  if (typeof tpl === "object") {
    const maybe = tpl as Partial<TemplateResult> & {
      strings?: readonly string[];
      values?: unknown[];
    };
    if (Array.isArray(maybe.strings)) {
      let out = "";
      for (let i = 0; i < maybe.strings.length; i++) {
        out += maybe.strings[i] ?? "";
        if (maybe.values && i < maybe.values.length) {
          out += renderToString(maybe.values[i]);
        }
      }
      return out;
    }
  }
  return "";
}

function collectClickHandlers(tpl: unknown, out: Array<() => void> = []): Array<() => void> {
  if (!tpl || typeof tpl !== "object") return out;
  if (Array.isArray(tpl)) {
    for (const item of tpl) collectClickHandlers(item, out);
    return out;
  }
  const maybe = tpl as { values?: unknown[] };
  if (Array.isArray(maybe.values)) {
    for (const v of maybe.values) {
      if (typeof v === "function") {
        out.push(v as () => void);
      } else {
        collectClickHandlers(v, out);
      }
    }
  }
  return out;
}

function makeSamplePaper(id = "paper-1", overrides: Partial<PaperGetOut> = {}): PaperGetOut {
  return {
    id,
    seq: 1,
    revision: 3,
    status: "ok",
    type: "article",
    title: "SCARF: Self-Supervised Contrastive Learning using Random Feature Corruption",
    abstract: "Contrastive learning on tabular data.",
    year: 2022,
    venue: "ICLR",
    venueShort: "ICLR",
    citationKey: "bahri2022scarf",
    rating: 4,
    flagged: false,
    private: false,
    readStatus: "unread",
    addedAt: 1700000000000,
    updatedAt: 1700000000000,
    creators: [{ family: "Bahri", given: "Dara", role: "author" }],
    tags: [],
    collections: ["col-1"],
    attachments: [
      {
        id: "att-main-1",
        role: "main",
        linkMode: "managed",
        path: "papers/scarf.pdf",
        contentType: "application/pdf",
        sha256: "a".repeat(64),
        size: 1024,
        state: "ok",
        addedAt: 1700000000000,
      },
    ],
    notes: [],
    hasFulltext: true,
    ...overrides,
  };
}

function makeRichExtraction(paperId = "paper-1"): ExtractionViewOut {
  return {
    extracted: true,
    paperId,
    schemaId: "paper_card",
    schemaName: "论文卡片",
    schemaVersion: 2,
    model: "qwen3:8b",
    inputHash: "hash-1",
    createdAt: 1700000000000,
    data: {
      tldr: "Corrupts random feature subsets for tabular contrastive pretraining.",
      paperType: "method",
      researchProblem: "Self-supervised representation learning on tabular datasets.",
      contributions: [{ k: "c1", text: "Simple random feature corruption." }],
      methods: [{ k: "m1", name: "SCARF", description: "Contrastive loss over corrupted views" }],
      datasets: [{ k: "d1", name: "OpenML-CC18", role: "eval" }],
      results: [
        {
          k: "r_viq",
          task: "Classification",
          dataset: "OpenML-CC18",
          metric: "Accuracy",
          system: "SCARF",
          value: "89.5",
          unit: "%",
          isProposed: true,
        },
        {
          k: "r_conf",
          task: "Classification",
          dataset: "OpenML-CC18",
          metric: "Accuracy",
          system: "MLP",
          value: "84.1",
          unit: "%",
          isProposed: false,
        },
        {
          k: "r_nq",
          task: "Classification",
          dataset: "Adult",
          metric: "AUC",
          system: "XGBoost",
          value: "91.0",
          unit: "%",
          isProposed: false,
        },
      ],
      limitations: [{ k: "l1", text: "Requires tuning corruption rate." }],
      futureWork: [{ k: "f1", text: "Extend to mixed text-tabular data." }],
      codeUrl: "https://github.com/example/scarf",
      keywords: ["Contrastive Learning", "Tabular Data"],
    },
    evidence: [
      {
        path: "tldr",
        quote: "We propose SCARF for self-supervised contrastive learning on tabular data.",
        check: "quote_found",
        locator: {
          attachmentId: "att-main-1",
          sha256: "a".repeat(64),
          page: 2,
          rects: [[72, 120, 480, 145]],
          quote: "We propose SCARF for self-supervised contrastive learning on tabular data.",
        },
      },
      {
        path: "results[k=r_viq]",
        quote: "On OpenML-CC18, SCARF achieves 89.5% Accuracy.",
        check: "value_in_quote",
        locator: {
          attachmentId: "att-main-1",
          sha256: "a".repeat(64),
          page: 5,
          rects: [[80, 300, 500, 330]],
          quote: "On OpenML-CC18, SCARF achieves 89.5% Accuracy.",
        },
      },
      {
        path: "results[k=r_conf]",
        quote: "MLP reaches 84.1% Accuracy on OpenML-CC18.",
        check: "confirmed",
        confirmed: true,
        locator: {
          attachmentId: "att-main-1",
          sha256: "a".repeat(64),
          page: 5,
          rects: [[80, 340, 500, 360]],
          quote: "MLP reaches 84.1% Accuracy on OpenML-CC18.",
        },
      },
      {
        path: "results[k=r_nq]",
        quote: "",
        check: "no_quote",
      },
    ],
    itemAnnotations: [
      {
        path: "methods[k=m1]",
        edited: true,
        fromPreviousVersion: true,
        schemaVersionMismatch: true,
        editSchemaVersion: 1,
      },
      {
        path: "limitations[k=removed_old]",
        edited: true,
        schemaVersionMismatch: true,
        editSchemaVersion: 1,
      },
    ],
    edits: [
      {
        path: "methods[k=m1]",
        op: "set",
        value: { name: "SCARF", description: "Contrastive loss over corrupted views" },
        schemaVersion: 1,
        updatedAt: 1700000000000,
      },
      {
        path: "limitations[k=removed_old]",
        op: "remove",
        schemaVersion: 1,
        updatedAt: 1700000000000,
      },
    ],
  };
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
  router.navigate({ name: "library" }, { replace: true });
  libraryStore.reset();
  appStore.reset();
});

describe("Paper Card Tab & Extraction UI", () => {
  test("renders 4-tier evidence badges, collapses no_quote results by default, and shows schema-upgrade keep/discard", () => {
    const paper = makeSamplePaper();
    const ext = makeRichExtraction(paper.id);
    setOpClientForTests({
      extractionSchema: { list: async () => ({ items: [{ id: "paper_card", name: "论文卡片", version: 2, builtin: true }] }) },
    } as unknown as OpClient);

    libraryStore.update((s) => ({
      ...s,
      selectedPaperId: paper.id,
      detailTab: "card",
      detailPaper: paper,
      detailExtraction: ext,
    }));

    const htmlOut = renderToString(renderDetailPane());
    expect(htmlOut).toContain("Quote found");
    expect(htmlOut).toContain("Value in quote");
    expect(htmlOut).toContain("Confirmed");
    expect(htmlOut).toContain("Jump to p. 5");
    expect(htmlOut).toContain("Jump to p. 2");
    expect(htmlOut).toContain("From prior schema");
    expect(htmlOut).toContain("Edit from schema v1");
    expect(htmlOut).toContain("Keep Edit");
    expect(htmlOut).toContain("Discard Edit");
    expect(htmlOut).toContain("limitations[k=removed_old]");
    expect(htmlOut).toContain("Convert to Tags (auto)");
    expect(htmlOut).toContain("Export Markdown");
    expect(htmlOut).toContain("Export JSON");

    // Ungrounded no_quote result ("XGBoost" / "91.0") is collapsed by default with aria-expanded="false".
    expect(htmlOut).toContain("Show 1 ungrounded result (collapsed by default)");
    expect(htmlOut).toContain("aria-expanded=false");
    expect(htmlOut).not.toContain("XGBoost");

    // Directly locate the no-quote toggle button handler via targeted template walk:
    const tpl = renderCardTab(paper);
    const findHandlerNearText = (node: unknown, needle: string): (() => void) | null => {
      if (!node || typeof node !== "object") return null;
      if (Array.isArray(node)) {
        for (const item of node) {
          const hit = findHandlerNearText(item, needle);
          if (hit) return hit;
        }
        return null;
      }
      const rendered = renderToString(node);
      if (!rendered.includes(needle)) return null;
      const maybe = node as { values?: unknown[] };
      if (Array.isArray(maybe.values)) {
        for (const v of maybe.values) {
          const hit = findHandlerNearText(v, needle);
          if (hit) return hit;
        }
        for (const v of maybe.values) {
          if (typeof v === "function") return v as () => void;
        }
      }
      return null;
    };
    const expandClick = findHandlerNearText(tpl, "Show 1 ungrounded result");
    expect(expandClick).not.toBeNull();
    expandClick!();

    const expandedHtml = renderToString(renderCardTab(paper));
    expect(expandedHtml).toContain("Hide ungrounded results");
    expect(expandedHtml).toContain("aria-expanded=true");
    expect(expandedHtml).toContain("XGBoost");
    expect(expandedHtml).toContain("No quote");
  });

  test("renders localized unextracted empty state, schema names, and method placeholders without Simplified Chinese leaks", async () => {
    const paper = makeSamplePaper("paper-empty");
    setOpClientForTests({
      extractionSchema: {
        list: async () => ({
          items: [
            { id: "paper_card", name: "论文卡片", version: 2, builtin: true },
            { id: "custom_schema", name: "Custom Rubric", version: 1, builtin: false },
          ],
        }),
      },
    } as unknown as OpClient);

    libraryStore.update((s) => ({
      ...s,
      selectedPaperId: paper.id,
      detailTab: "card",
      detailPaper: paper,
      detailExtraction: {
        extracted: false,
        message: "尚未抽取",
        paperId: paper.id,
        schemaId: "paper_card",
        schemaName: "论文卡片",
        schemaVersion: 2,
      },
    }));

    const enOut = renderToString(renderDetailPane());
    expect(enOut).toContain("Extract Paper Card");
    expect(enOut).toContain("Structured paper card has not been extracted yet");
    expect(enOut).not.toContain("尚未抽取");

    setActiveCatalogLocale("de");
    await loadExtractionSchemas();
    const deOut = renderToString(renderDetailPane());
    expect(deOut).toContain("Papierkarte");
    expect(deOut).not.toContain("尚未抽取");
    expect(deOut).not.toContain("论文卡片");
  });

  test("executes run, set/add/remove/confirm, keep/discard, export, keywords->auto tags, and evidence locator jump", async () => {
    const calls: Array<{ op: string; input: unknown }> = [];
    const paper = makeSamplePaper();
    const ext = makeRichExtraction(paper.id);

    setOpClientForTests({
      paper: {
        get: async () => paper,
        list: async () => ({ data: [], total: 0 }),
        counts: async () => ({ all: 1, recent: 0, flagged: 0, unread: 1, needsReview: 0, trash: 0 }),
        related: async () => ({ items: [] }),
        duplicates: async () => ({ items: [] }),
      },
      collection: { list: async () => ({ collections: [] }) },
      tag: { list: async () => ({ tags: [] }) },
      smartFilter: { list: async () => ({ items: [] }) },
      citation: { export: async () => ({ format: "bibtex", count: 1, text: "", paperIds: [] }) },
      extraction: {
        get: async () => ext,
        run: async (input: ExtractionRunIn) => {
          calls.push({ op: "extraction.run", input });
          return ext;
        },
        export: async (input: ExtractionExportIn) => {
          calls.push({ op: "extraction.export", input });
          return {
            paperId: paper.id,
            schemaId: "paper_card",
            format: input.format ?? "json",
            extracted: true,
            text: input.format === "markdown" ? "# 论文卡片\n- TL;DR" : "{\"extracted\":true}",
          };
        },
        confirm: async (input: ExtractionConfirmIn) => {
          calls.push({ op: "extraction.confirm", input });
          return { ok: true, paperId: paper.id, schemaId: "paper_card", path: input.path, revision: 4 };
        },
        applyTags: async (input: ExtractionApplyTagsIn) => {
          calls.push({ op: "extraction.apply-tags", input });
          return {
            paperId: paper.id,
            addedTags: [{ id: "t1", name: "Contrastive Learning", source: "auto" }],
            revision: 5,
            dryRun: input.dryRun,
            planToken: "tok-tags",
          };
        },
      },
      extractionEdit: {
        set: async (input: ExtractionEditSetIn) => {
          calls.push({ op: "extraction-edit.set", input });
          return { ok: true, paperId: paper.id, schemaId: "paper_card", path: input.path, revision: 4 };
        },
        add: async (input: ExtractionEditAddIn) => {
          calls.push({ op: "extraction-edit.add", input });
          return { ok: true, paperId: paper.id, schemaId: "paper_card", path: input.path, revision: 4 };
        },
        remove: async (input: ExtractionEditRemoveIn) => {
          calls.push({ op: "extraction-edit.remove", input });
          return { ok: true, paperId: paper.id, schemaId: "paper_card", path: input.path, revision: 4 };
        },
        keep: async (input: ExtractionEditKeepIn) => {
          calls.push({ op: "extraction-edit.keep", input });
          return { ok: true, paperId: paper.id, schemaId: "paper_card", path: input.path, revision: 4 };
        },
        discard: async (input: ExtractionEditDiscardIn) => {
          calls.push({ op: "extraction-edit.discard", input });
          return { ok: true, paperId: paper.id, schemaId: "paper_card", path: input.path, revision: 4 };
        },
      },
    } as unknown as OpClient);

    libraryStore.update((s) => ({ ...s, selectedPaperId: paper.id, detailPaper: paper }));

    expect(await runPaperExtraction(paper.id, true)).toBe(true);
    expect(await setCardEdit(paper.id, 3, 2, "tldr", "Updated TLDR")).toBe(true);
    expect(await addCardEdit(paper.id, 3, 2, "contributions", { text: "New contrib" })).toBe(true);
    expect(await removeCardEdit(paper.id, 3, 2, "contributions[k=c1]")).toBe(true);
    expect(await confirmCardEvidence(paper.id, 3, 2, "results[k=r_viq]", ext.evidence![1]!.locator)).toBe(true);
    expect(await keepCardEdit(paper.id, 3, 2, "methods[k=m1]")).toBe(true);
    expect(await discardCardEdit(paper.id, 3, "limitations[k=removed_old]")).toBe(true);
    expect(await convertKeywordsToAutoTags(paper.id, 3)).toBe(true);

    const md = await exportCard(paper.id, "markdown", "paper_card", paper.citationKey);
    const js = await exportCard(paper.id, "json", "paper_card", paper.citationKey);
    expect(md).toContain("# 论文卡片");
    expect(js).toContain("\"extracted\":true");

    // Evidence jump builds full §5.6 Locator (0-based page_index, rects, quote, sha256) and navigates reader.
    const ev = ext.evidence![1]!;
    const readerLoc = toReaderLocator(ev);
    expect(readerLoc).toEqual({
      attachment_id: "att-main-1",
      sha256: "a".repeat(64),
      page_index: 4,
      page_label: undefined,
      rects: [[80, 300, 500, 330]],
      quote: "On OpenML-CC18, SCARF achieves 89.5% Accuracy.",
    });
    expect(openEvidenceInReader(paper.id, ev)).toBe(true);
    expect(router.current()).toEqual({
      name: "reader",
      paperId: paper.id,
      attachmentId: "att-main-1",
      page: 5,
      locator: readerLoc ?? undefined,
    });

    expect(calls.map((c) => c.op)).toEqual([
      "extraction.run",
      "extraction-edit.set",
      "extraction-edit.add",
      "extraction-edit.remove",
      "extraction.confirm",
      "extraction-edit.keep",
      "extraction-edit.discard",
      "extraction.apply-tags",
      "extraction.export",
      "extraction.export",
    ]);
  });

  test("batch extraction previews LLM call count for folder/selection and submits with planToken", async () => {
    const batchCalls: Array<{ dryRun?: boolean; scope: unknown; force?: boolean; planToken?: string }> = [];
    const previewResp: ExtractionBatchOut = {
      schemaId: "paper_card",
      schemaVersion: 1,
      totalPapers: 5,
      eligiblePapers: 3,
      queuedCount: 0,
      skippedCached: 1,
      skippedNoChunks: 1,
      skippedPrivate: 0,
      estimatedLlmCalls: 7,
      model: "qwen3:8b",
      llmConfigured: true,
      dryRun: true,
      planToken: "plan-batch-1",
    };

    setOpClientForTests({
      extraction: {
        batch: async (input: ExtractionBatchIn) => {
          batchCalls.push({
            dryRun: input.dryRun,
            scope: input.scope,
            force: input.force,
            planToken: input.planToken,
          });
          if (input.dryRun) {
            return {
              ...previewResp,
              estimatedLlmCalls: input.force ? 9 : 7,
              eligiblePapers: input.force ? 4 : 3,
              skippedCached: input.force ? 0 : 1,
            };
          }
          return { ...previewResp, dryRun: false, queuedCount: 3 };
        },
      },
    } as unknown as OpClient);

    libraryStore.update((s) => ({
      ...s,
      selection: { kind: "collection", collectionId: "col-tabular" },
      collections: [{ id: "col-tabular", name: "Tabular ML", count: 5, position: 0, revision: 1 }],
      selectedPaperId: "paper-1",
      items: [
        {
          id: "paper-1",
          seq: 1,
          revision: 1,
          status: "ok",
          type: "article",
          title: "SCARF",
          venue: "ICLR",
          venueShort: "ICLR",
          rating: 0,
          flagged: false,
          private: false,
          readStatus: "unread",
          addedAt: 1,
          updatedAt: 1,
          creators: [],
          tags: [],
          collections: ["col-tabular"],
          hasPdf: true,
        } satisfies PaperSummaryView,
      ],
    }));

    openBatchExtractDialog("currentView");
    await new Promise((r) => setTimeout(r, 15));

    const modalHtml = renderToString(renderBatchExtractDialog());
    expect(modalHtml).toContain("Tabular ML");
    expect(modalHtml).toContain("7 LLM calls est.");
    expect(modalHtml).toContain("qwen3:8b");
    expect(batchCalls[0]?.scope).toEqual({
      collection: { id: "col-tabular" },
      recursive: true,
    });
    expect(batchCalls[0]?.dryRun).toBe(true);

    // Toggling force updates the LLM call-count preview.
    setBatchExtractForce(true);
    await new Promise((r) => setTimeout(r, 15));
    expect(extractionStore.get().batchModal.preview?.estimatedLlmCalls).toBe(9);

    // Switching scope to selected paper previews just that paper ID.
    setBatchExtractScopeKind("selectedPaper");
    await new Promise((r) => setTimeout(r, 15));
    expect(batchCalls[batchCalls.length - 1]?.scope).toEqual({ ids: ["paper-1"] });

    // Submit passes planToken and closes modal.
    expect(await submitBatchExtract()).toBe(true);
    const last = batchCalls[batchCalls.length - 1]!;
    expect(last.dryRun).toBeFalsy();
    expect(last.planToken).toBe("plan-batch-1");
    expect(extractionStore.get().batchModal.open).toBe(false);
    closeBatchExtractDialog();
  });

  test("compact table card columns load overlaid summaries via extraction.list and refresh on events", async () => {
    let listCalls = 0;
    let currentTldr = "Initial card TL;DR";

    const paperRow: PaperSummaryView = {
      id: "paper-tbl-1",
      seq: 1,
      revision: 1,
      status: "ok",
      type: "article",
      title: "Table Card Paper",
      year: 2025,
      venue: "NeurIPS",
      venueShort: "NeurIPS",
      rating: 0,
      flagged: false,
      private: false,
      readStatus: "unread",
      addedAt: 1700000000000,
      updatedAt: 1700000000000,
      creators: [],
      tags: [],
      collections: [],
      hasPdf: true,
    };

    setOpClientForTests({
      paper: {
        list: async () => ({ data: [paperRow], total: 1 }),
        counts: async () => ({ all: 1, recent: 0, flagged: 0, unread: 1, needsReview: 0, trash: 0 }),
        get: async () => makeSamplePaper("paper-tbl-1"),
        related: async () => ({ items: [] }),
        duplicates: async () => ({ items: [] }),
      },
      collection: { list: async () => ({ collections: [] }) },
      tag: { list: async () => ({ tags: [] }) },
      smartFilter: { list: async () => ({ items: [] }) },
      citation: { export: async () => ({ format: "bibtex", count: 0, text: "", paperIds: [] }) },
      extraction: {
        get: async () => ({ extracted: false, paperId: "paper-tbl-1", schemaId: "paper_card" }),
        list: async () => {
          listCalls++;
          return {
            items: [
              {
                paperId: "paper-tbl-1",
                extracted: true,
                schemaId: "paper_card",
                schemaVersion: 1,
                tldr: currentTldr,
                paperType: "method",
                method: "TabNet",
                bestResult: "Acc: 92.4% · Adult",
              },
            ],
          };
        },
      },
    } as unknown as OpClient);

    libraryStore.update((s) => ({
      ...s,
      viewMode: "table",
      items: [paperRow],
      selectedPaperId: paperRow.id,
    }));

    // Before toggling card columns, extraction.list is not called.
    expect(listCalls).toBe(0);

    toggleColumnVisibility("cardTldr");
    toggleColumnVisibility("cardType");
    toggleColumnVisibility("cardMethod");
    toggleColumnVisibility("cardBestResult");
    await ensureCardSummariesForPapers([paperRow.id]);

    expect(listCalls).toBe(1);
    const tblHtml = renderToString(renderLibraryView());
    expect(tblHtml).toContain("Card TL;DR");
    expect(tblHtml).toContain("Initial card TL;DR");
    expect(tblHtml).toContain("TabNet");
    expect(tblHtml).toContain("Acc: 92.4% · Adult");
    expect(tblHtml).toContain("method");

    // Domain paper event invalidates cache and reloads updated summary.
    currentTldr = "Updated card TL;DR";
    await refreshLibraryOnEvent([paperRow.id]);
    await new Promise((r) => setTimeout(r, 15));
    const tblHtml2 = renderToString(renderLibraryView());
    expect(tblHtml2).toContain("Updated card TL;DR");
    expect(appStore.get().initialized).toBe(false);
  });

  test("CardTab add generates unique k paths, edit omits machine locator, a11y labels render, and snake_case data fallbacks are absent", async () => {
    const paper = makeSamplePaper();
    const ext = makeRichExtraction(paper.id);
    const opsLog: Array<{ op: string; input: Record<string, unknown> }> = [];

    const stubClient = {
      paper: {
        get: async () => paper,
        related: async () => ({ items: [] }),
        duplicates: async () => ({ items: [] }),
      },
      citation: { export: async () => ({ format: "bibtex", count: 0, text: "", paperIds: [] }) },
      extractionSchema: {
        list: async () => ({
          items: [
            { id: "paper_card", name: "论文卡片", version: 2, builtin: true },
            { id: "other_schema", name: "Other", version: 1, builtin: false },
          ],
        }),
      },
      extraction: {
        get: async () => ext,
      },
      extractionEdit: {
        add: async (input: ExtractionEditAddIn) => {
          opsLog.push({ op: "add", input: input as unknown as Record<string, unknown> });
          return { ok: true, paperId: paper.id, schemaId: "paper_card", path: input.path, revision: 4 };
        },
        set: async (input: ExtractionEditSetIn) => {
          opsLog.push({ op: "set", input: input as unknown as Record<string, unknown> });
          return { ok: true, paperId: paper.id, schemaId: "paper_card", path: input.path, revision: 4 };
        },
        remove: async (input: ExtractionEditRemoveIn) => {
          opsLog.push({ op: "remove", input: input as unknown as Record<string, unknown> });
          return { ok: true, paperId: paper.id, schemaId: "paper_card", path: input.path, revision: 4 };
        },
      },
    } as unknown as OpClient;
    setOpClientForTests(stubClient);
    await loadExtractionSchemas();

    libraryStore.update((s) => ({
      ...s,
      selectedPaperId: paper.id,
      detailTab: "card",
      detailPaper: paper,
      detailExtraction: ext,
    }));

    // Verify a11y: schema switcher has aria-label.
    const initialHtml = renderToString(renderCardTab(paper));
    expect(initialHtml).toContain("aria-label=Extraction schema");

    // Walk template to locate handlers by marker/order without DOM.
    const findNthHandlerContaining = (
      node: unknown,
      predicate: (rendered: string, values: unknown[]) => boolean,
    ): ((e?: unknown) => unknown)[] => {
      const out: Array<(e?: unknown) => unknown> = [];
      const walk = (n: unknown): void => {
        if (!n || typeof n !== "object") return;
        if (Array.isArray(n)) {
          n.forEach(walk);
          return;
        }
        const m = n as { strings?: readonly string[]; values?: unknown[] };
        if (Array.isArray(m.values)) {
          const rendered = renderToString(n);
          if (predicate(rendered, m.values)) {
            for (const v of m.values) {
              if (typeof v === "function") out.push(v as (e?: unknown) => unknown);
            }
          }
          m.values.forEach(walk);
        }
      };
      walk(node);
      return out;
    };

    // Helper: find deepest node containing `needle` and invoke its function value.
    const clickDeepest = (node: unknown, needle: string): void => {
      let best: (() => unknown) | null = null;
      const walk = (n: unknown): void => {
        if (!n || typeof n !== "object") return;
        if (Array.isArray(n)) {
          n.forEach(walk);
          return;
        }
        const m = n as { strings?: readonly string[]; values?: unknown[] };
        if (!Array.isArray(m.values)) return;
        if (!renderToString(n).includes(needle)) return;
        for (const v of m.values) {
          if (typeof v === "function") best = v as () => unknown;
        }
        m.values.forEach(walk);
      };
      walk(node);
      expect(best).not.toBeNull();
      best!();
    };

    // Open Add Method form twice -> verify localization, aria-labels, and two distinct methods[k=...] calls.
    clickDeepest(renderCardTab(paper), "Add Method");
    const addMethodHtml = renderToString(renderCardTab(paper));
    expect(addMethodHtml).toContain("placeholder=Method name");
    expect(addMethodHtml).toContain("aria-label=Method name");
    expect(addMethodHtml).toContain("aria-label=Description");
    expect(addMethodHtml).not.toContain('placeholder="Name"');

    // Fill method name input and Save first method.
    findNthHandlerContaining(
      renderCardTab(paper),
      (s) => s.includes("aria-label=Method name"),
    )[0]!({ target: { value: "MethodOne" } });
    clickDeepest(renderCardTab(paper), "Save");
    await new Promise((r) => setTimeout(r, 5));

    // Add second method.
    clickDeepest(renderCardTab(paper), "Add Method");
    findNthHandlerContaining(
      renderCardTab(paper),
      (s) => s.includes("aria-label=Method name"),
    )[0]!({ target: { value: "MethodTwo" } });
    clickDeepest(renderCardTab(paper), "Save");
    await new Promise((r) => setTimeout(r, 5));

    // Delete machine keyword ("Contrastive Learning") -> calls remove with value; then add keyword -> uses keywords[k=...].
    clickDeepest(renderCardTab(paper), "Delete Contrastive Learning");
    await new Promise((r) => setTimeout(r, 5));

    findNthHandlerContaining(
      renderCardTab(paper),
      (s) => s.includes("aria-label=Add Keyword"),
    ).forEach((fn) => fn({ target: { value: "UserAddedKw" } }));
    clickDeepest(renderCardTab(paper), "<span>Add Keyword</span>");
    await new Promise((r) => setTimeout(r, 5));

    // Edit tldr -> save -> assert locator is null/undefined (not ev.locator).
    let editClicked = false;
    const findFirstEdit = (n: unknown, insideTldr = false): void => {
      if (editClicked || !n || typeof n !== "object") return;
      if (Array.isArray(n)) {
        n.forEach((child) => findFirstEdit(child, insideTldr));
        return;
      }
      const m = n as { values?: unknown[] };
      if (!Array.isArray(m.values)) return;
      const r = renderToString(n);
      const nextInside = insideTldr || r.includes("data-card-path=tldr");
      if (insideTldr && r.startsWith("<button") && r.includes(">Edit<")) {
        for (const v of m.values) {
          if (typeof v === "function") {
            (v as () => void)();
            editClicked = true;
            return;
          }
        }
      }
      m.values.forEach((child) => findFirstEdit(child, nextInside));
    };
    findFirstEdit(renderCardTab(paper));
    expect(editClicked).toBe(true);
    const tldrEditHtml = renderToString(renderCardTab(paper));
    expect(tldrEditHtml).toContain("aria-label=TL;DR");
    findNthHandlerContaining(
      renderCardTab(paper),
      (s) => s.includes("aria-label=TL;DR") && s.includes("<textarea"),
    )[0]!({ target: { value: "Edited TLDR without confirm" } });
    clickDeepest(renderCardTab(paper), "Save");
    await new Promise((r) => setTimeout(r, 5));

    const addOps = opsLog.filter((o) => o.op === "add");
    expect(addOps.length).toBe(3);
    expect(String(addOps[0]!.input.path)).toMatch(/^methods\[k=u_/);
    expect(String(addOps[1]!.input.path)).toMatch(/^methods\[k=u_/);
    expect(addOps[1]!.input.path).not.toBe(addOps[0]!.input.path);
    expect(String(addOps[2]!.input.path)).toMatch(/^keywords\[k=u_/);

    const rmOp = opsLog.find((o) => o.op === "remove");
    expect(rmOp?.input.path).toBe("keywords");
    expect(rmOp?.input.value).toBe("Contrastive Learning");

    const setOp = opsLog.find((o) => o.op === "set" && o.input.path === "tldr");
    expect(setOp?.input.locator == null).toBe(true);

    // Check snake_case data fallbacks were deleted (legacy snake_case-only payload renders blank, not dual-read).
    const snakeOnlyExt: ExtractionViewOut = {
      extracted: true,
      paperId: paper.id,
      schemaId: "paper_card",
      schemaVersion: 2,
      data: {
        paper_type: "survey",
        research_problem: "legacy snake problem",
        code_url: "https://legacy.example/code",
        future_work: [{ k: "fw1", text: "legacy snake future" }],
      },
    };
    libraryStore.update((s) => ({ ...s, detailExtraction: snakeOnlyExt }));
    const snakeHtml = renderToString(renderCardTab(paper));
    expect(snakeHtml).not.toContain("legacy snake problem");
    expect(snakeHtml).not.toContain("https://legacy.example/code");
    expect(snakeHtml).not.toContain("legacy snake future");
  });

  test("async sequencing keeps active non-default schema, updates summary from fresh view, and drops stale summary loads", async () => {
    const paper = makeSamplePaper("paper-race-1");
    let customTldr = "CUSTOM:OLD_TLDR";
    let resolveSlowDefault!: (v: ExtractionViewOut) => void;
    const slowDefaultPromise = new Promise<ExtractionViewOut>((r) => {
      resolveSlowDefault = r;
    });
    let resolveSlowList!: (v: { items: Array<{ paperId: string; extracted: boolean; schemaId: string; tldr?: string }> }) => void;
    const slowListPromise = new Promise<{ items: Array<{ paperId: string; extracted: boolean; schemaId: string; tldr?: string }> }>((r) => {
      resolveSlowList = r;
    });

    setOpClientForTests({
      paper: {
        get: async () => {
          await new Promise((r) => setTimeout(r, 5));
          return { ...paper, revision: 4 };
        },
        related: async () => ({ items: [] }),
        duplicates: async () => ({ items: [] }),
      },
      citation: { export: async () => ({ format: "bibtex", count: 0, text: "", paperIds: [] }) },
      extraction: {
        get: async ({ schemaId }: { schemaId?: string }) => {
          if (!schemaId || schemaId === "paper_card") {
            return slowDefaultPromise;
          }
          return {
            extracted: true,
            paperId: paper.id,
            schemaId,
            schemaVersion: 1,
            data: { tldr: customTldr },
          };
        },
        list: async () => slowListPromise,
      },
      extractionEdit: {
        set: async () => {
          customTldr = "CUSTOM:NEW_TLDR";
          return { ok: true, paperId: paper.id, schemaId: "custom_schema", path: "tldr", revision: 4 };
        },
      },
    } as unknown as OpClient);

    libraryStore.update((s) => ({ ...s, selectedPaperId: paper.id, detailPaper: paper }));

    // Trigger background paper load (which launches a slow paper_card get) then immediately switch to custom_schema.
    void loadPaperDetail(paper.id);
    await selectExtractionSchema(paper.id, "custom_schema");
    expect(extractionStore.get().activeSchemaId).toBe("custom_schema");
    expect(libraryStore.get().detailExtraction?.schemaId).toBe("custom_schema");

    // Mutate under custom_schema -> summary updates to post-mutation CUSTOM:NEW_TLDR and schema stays custom_schema.
    expect(await setCardEdit(paper.id, 3, 1, "tldr", "CUSTOM:NEW_TLDR", null, "custom_schema")).toBe(true);
    expect(extractionStore.get().summariesByPaperId[paper.id]?.tldr).toBe("CUSTOM:NEW_TLDR");
    expect(libraryStore.get().detailExtraction?.schemaId).toBe("custom_schema");

    // Late slow paper_card response resolves afterwards and MUST be dropped.
    resolveSlowDefault({
      extracted: true,
      paperId: paper.id,
      schemaId: "paper_card",
      schemaVersion: 1,
      data: { tldr: "STALE_PAPER_CARD" },
    });
    await new Promise((r) => setTimeout(r, 15));
    expect(libraryStore.get().detailExtraction?.schemaId).toBe("custom_schema");
    expect(libraryStore.get().detailExtraction?.data?.tldr).toBe("CUSTOM:NEW_TLDR");

    // Stale ensureCardSummariesForPapers invalidated mid-flight is dropped.
    const loadP = ensureCardSummariesForPapers(["paper-stale-1"]);
    invalidateCardSummaries();
    resolveSlowList({
      items: [{ paperId: "paper-stale-1", extracted: true, schemaId: "paper_card", tldr: "STALE_LIST" }],
    });
    await loadP;
    expect(extractionStore.get().summariesByPaperId["paper-stale-1"]).toBeUndefined();
  });

  test("exportCard defers URL.revokeObjectURL and handles clipboard success/failure distinctly", async () => {
    const paper = makeSamplePaper("paper-exp-1");
    setOpClientForTests({
      extraction: {
        export: async () => ({
          paperId: paper.id,
          schemaId: "paper_card",
          format: "markdown",
          extracted: true,
          text: "# Card\n- TLDR",
        }),
      },
    } as unknown as OpClient);

    let revokeCalls = 0;
    const appended: Array<{ remove: () => void; click: () => void }> = [];
    const restoreGlobals = patchProperties(globalThis, {
      document: {
        createElement: () => ({
          href: "",
          download: "",
          click: () => {},
          remove: () => {},
        }),
        body: {
          appendChild: (el: { remove: () => void; click: () => void }) => {
            appended.push(el);
          },
        },
        execCommand: () => false,
      },
      URL: {
        createObjectURL: () => "blob:mock-card",
        revokeObjectURL: () => {
          revokeCalls++;
        },
      },
      window: { isSecureContext: true },
      navigator: {
        clipboard: {
          writeText: async () => {
            throw new Error("clipboard denied");
          },
        },
      },
    });

    try {
      const exported = await exportCard(paper.id, "markdown", "paper_card", "scarf");
      expect(exported).toBe("# Card\n- TLDR");
      expect(appended.length).toBe(1);
      // Synchronous revoke MUST NOT happen before download starts.
      expect(revokeCalls).toBe(0);
      // Toast should report downloaded file, not "Copied to clipboard".
      expect(appStore.get().toasts.some((t) => t.message.includes("Exported scarf-card.md"))).toBe(true);
      expect(appStore.get().toasts.some((t) => t.message.includes("Copied"))).toBe(false);
    } finally {
      restoreGlobals();
    }
  });

  test("summaryFromView prefers grounded proposed result over no_quote proposed result", async () => {
    const paper = makeSamplePaper("paper-sum-1");
    const ext: ExtractionViewOut = {
      extracted: true,
      paperId: paper.id,
      schemaId: "paper_card",
      schemaVersion: 1,
      data: {
        tldr: "Summary test",
        results: [
          { k: "nq", metric: "Acc", value: "99.9%", dataset: "CIFAR", isProposed: true },
          { k: "gr", metric: "Acc", value: "88.4%", dataset: "ImageNet", isProposed: true },
        ],
      },
      evidence: [
        { path: "results[k=nq]", check: "no_quote" },
        { path: "results[k=gr]", check: "value_in_quote", quote: "88.4% on ImageNet" },
      ],
    };
    setOpClientForTests({
      paper: {
        get: async () => paper,
        related: async () => ({ items: [] }),
        duplicates: async () => ({ items: [] }),
      },
      citation: { export: async () => ({ format: "bibtex", count: 0, text: "", paperIds: [] }) },
      extraction: {
        run: async () => ext,
      },
    } as unknown as OpClient);

    await runPaperExtraction(paper.id, false);
    expect(extractionStore.get().summariesByPaperId[paper.id]?.bestResult).toBe("Acc: 88.4% · ImageNet");
  });

  test("CardTab and CardTabSections localize paper_type and dataset role labels across locales", () => {
    const paper = makeSamplePaper("paper-i18n-1");
    const ext: ExtractionViewOut = {
      ...makeRichExtraction(paper.id),
      data: {
        paperType: "empirical",
        datasets: [{ k: "d1", name: "ImageNet", role: "both" }],
      },
    };
    libraryStore.update((s) => ({
      ...s,
      detailPaper: paper,
      selectedPaperId: paper.id,
      detailExtraction: ext,
      detailLoading: false,
    }));

    setActiveCatalogLocale("zh-Hans");
    const zhHtml = renderToString(renderCardTab(paper));
    expect(zhHtml).toContain("实证研究");
    expect(zhHtml).toContain("训练与评估");
    expect(zhHtml).not.toContain(">empirical<");
    expect(zhHtml).not.toContain(">both<");

    setActiveCatalogLocale("en");
    const enHtml = renderToString(renderCardTab(paper));
    expect(enHtml).toContain("Empirical");
    expect(enHtml).toContain("Train & Eval");
  });
});

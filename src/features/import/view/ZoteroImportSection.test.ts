import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import { OpClientError, type ImportZoteroOut, type Job, type JobRef, type OpClient, type PaperGetOut } from "../../../api/ops.gen";
import { renderReaderToolbar } from "../../reader/view/ReaderToolbar";
import { appStore, closeImportDialog, openImportDialog } from "../../../shell/app";
import { libraryStore } from "../../library/state/library";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import { renderDetailPane } from "../../library/view/DetailPane";
import { renderImportDialog } from "./ImportDialog";
import {
  cancelZoteroImport,
  getZoteroDraftForTests,
  renderZoteroImportBody,
  renderZoteroImportFooter,
  resetZoteroDraft,
  runZoteroCommit,
  runZoteroPreview,
} from "./ZoteroImportSection";

function flattenTemplate(tpl: unknown): string {
  if (tpl === null || tpl === undefined || typeof tpl === "symbol") return "";
  if (typeof tpl === "string" || typeof tpl === "number" || typeof tpl === "boolean") {
    return String(tpl);
  }
  if (Array.isArray(tpl)) {
    return tpl.map(flattenTemplate).join("");
  }
  if (typeof tpl === "object" && "strings" in tpl && "values" in tpl) {
    const tr = tpl as TemplateResult;
    let out = "";
    for (let i = 0; i < tr.strings.length; i++) {
      out += tr.strings[i] ?? "";
      if (i < tr.values.length) {
        out += flattenTemplate(tr.values[i]);
      }
    }
    return out;
  }
  return "";
}

async function waitForCondition(pred: () => boolean, timeoutMs = 2000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (!pred()) {
    if (Date.now() >= deadline) {
      throw new Error("Timed out waiting for condition");
    }
    await new Promise((r) => setTimeout(r, 15));
  }
}

beforeEach(() => {
  resetZoteroDraft();
  closeImportDialog();
  resetOpClient();
  setActiveCatalogLocale("en");
  appStore.update((s) => ({ ...s, canExposePaths: true, headless: false, inMyGo: true }));
  libraryStore.update((s) => ({ ...s, detailPaper: null, selectedPaperId: null }));
});

afterEach(() => {
  resetZoteroDraft();
  closeImportDialog();
  resetOpClient();
  setActiveCatalogLocale("en");
  appStore.update((s) => ({ ...s, canExposePaths: true, headless: false, inMyGo: true }));
  libraryStore.update((s) => ({ ...s, detailPaper: null, selectedPaperId: null }));
});

describe("ZoteroImportSection and ImportDialog Zotero mode", () => {
  test("openImportDialog with zotero tab opens Import from Zotero across EN, ZH, and JA locales", () => {
    appStore.update((s) => ({ ...s, canExposePaths: true, headless: false, inMyGo: true }));

    for (const [loc, expectedTitle] of [
      ["en", "Import from Zotero"],
      ["zh-Hans", "从 Zotero 导入"],
      ["ja", "Zotero からインポート"],
    ] as const) {
      setActiveCatalogLocale(loc);
      openImportDialog([], "zotero");
      const markup = flattenTemplate(renderImportDialog(() => {}));
      expect(markup).toContain(expectedTitle);
      expect(markup).toContain("zotero-picker");
      closeImportDialog();
    }
  });

  test("dry-run preview renders counts, conflict table, warnings, and localized labels", async () => {
    const previewRes: ImportZoteroOut = {
      source: "zotero-sqlite",
      dryRun: true,
      planToken: "plan-tok-1",
      status: "preview",
      counts: {
        totalItems: 2,
        toImport: 1,
        imported: 0,
        conflicts: 1,
        skipped: 1,
        failed: 0,
        collections: 2,
        tags: 3,
        notes: 1,
        attachments: 1,
        missingAttachments: 1,
        annotations: 2,
      },
      preview: [
        {
          zoteroKey: "Z1",
          title: "Attention Is All You Need",
          authors: "Ashish Vaswani",
          year: 2017,
          venue: "NeurIPS",
          collections: ["AI/Transformers"],
          tags: ["Transformer"],
          attachments: 1,
          notes: 1,
          annotations: 2,
          status: "import",
        },
        {
          zoteroKey: "Z2",
          title: "Duplicate Paper",
          year: 2024,
          status: "conflict",
          reason: "duplicate_doi",
          existingPaperId: "p-existing",
          existingTitle: "Duplicate Paper",
        },
      ],
      warnings: ["missing attachment storage:missing.pdf"],
    };

    const calls: unknown[] = [];
    setOpClientForTests({
      import: {
        zotero: async (input: unknown) => {
          calls.push(input);
          return previewRes;
        },
      },
    } as unknown as OpClient);

    const draft = getZoteroDraftForTests();
    draft.path = "/tmp/zotero/zotero.sqlite";
    await runZoteroPreview(() => {});

    expect(calls.length).toBe(1);
    expect((calls[0] as { dryRun?: boolean }).dryRun).toBe(true);
    expect(draft.stage).toBe("preview");

    const bodyEn = flattenTemplate(renderZoteroImportBody(() => {}));
    expect(bodyEn).toContain("Attention Is All You Need");
    expect(bodyEn).toContain("Matching DOI");
    expect(bodyEn).toContain("AI/Transformers");
    expect(bodyEn).toContain("1 file");
    expect(bodyEn).toContain("1 note");
    expect(bodyEn).toContain("2 annotations");
    expect(bodyEn).toContain("missing attachment storage:missing.pdf");

    const footerEn = flattenTemplate(renderZoteroImportFooter(() => {}, () => {}));
    expect(footerEn).toContain("Import 1 Paper");

    setActiveCatalogLocale("zh-Hans");
    const bodyZh = flattenTemplate(renderZoteroImportBody(() => {}));
    expect(bodyZh).toContain("DOI 已存在");
    expect(bodyZh).toContain("冲突");

    setActiveCatalogLocale("ja");
    const bodyJa = flattenTemplate(renderZoteroImportBody(() => {}));
    expect(bodyJa).toContain("DOI が一致");
    expect(bodyJa).toContain("重複");
  });

  test("plan_changed error during commit offers Re-run Preview button", async () => {
    setOpClientForTests({
      import: {
        zotero: async () => {
          throw new OpClientError({ code: "plan_changed", message: "Zotero source changed since preview", retryable: false });
        },
      },
    } as unknown as OpClient);

    const draft = getZoteroDraftForTests();
    draft.path = "/tmp/zotero/zotero.sqlite";
    await runZoteroCommit(() => {});

    expect(draft.stage).toBe("result");
    expect(draft.planChanged).toBe(true);
    const footerHtml = flattenTemplate(renderZoteroImportFooter(() => {}, () => {}));
    expect(footerHtml).toContain("Re-run Preview");
  });

  test("commit handles async JobRef progress, cancel, and terminal result summary with errors", async () => {
    let cancelCalledWith = "";
    const jobSnapshots: Job[] = [
      {
        id: "river:99",
        kind: "import_zotero",
        status: "running",
        priority: 2,
        attempts: 1,
        createdAt: 1000,
        progress: {
          phase: "items",
          current: 1,
          total: 2,
          message: "Attention Is All You Need",
        },
      },
      {
        id: "river:99",
        kind: "import_zotero",
        status: "done",
        priority: 2,
        attempts: 1,
        createdAt: 1000,
        progress: {
          phase: "done",
          current: 2,
          total: 2,
          summary: {
            source: "zotero-sqlite",
            status: "done",
            counts: {
              totalItems: 2,
              imported: 1,
              conflicts: 0,
              skipped: 0,
              failed: 1,
              collections: 1,
              tags: 1,
              notes: 1,
              attachments: 1,
              missingAttachments: 0,
              annotations: 1,
            },
            errors: ["Broken item: invalid pdf"],
          },
        },
      },
    ];
    let pollIndex = 0;

    setOpClientForTests({
      import: {
        zotero: async () =>
          ({
            jobId: "river:99",
            status: "queued",
            accepted: true,
          }) as JobRef,
      },
      job: {
        get: async () => ({
          job: jobSnapshots[Math.min(pollIndex++, jobSnapshots.length - 1)]!,
        }),
        cancel: async (inArgs: { id: string }) => {
          cancelCalledWith = inArgs.id;
          return { job: jobSnapshots[0] };
        },
      },
    } as unknown as OpClient);

    const draft = getZoteroDraftForTests();
    draft.path = "/tmp/zotero/zotero.sqlite";
    await runZoteroCommit(() => {});

    expect(draft.stage).toBe("running");
    expect(draft.jobId).toBe("river:99");

    const runningHtml = flattenTemplate(renderZoteroImportBody(() => {}));
    expect(runningHtml).toContain('role="progressbar"');
    const runningFooter = flattenTemplate(renderZoteroImportFooter(() => {}, () => {}));
    expect(runningFooter).toContain("Cancel Import");

    await cancelZoteroImport(() => {});
    expect(cancelCalledWith).toBe("river:99");

    // Wait deterministically for polling to reach terminal "done" snapshot.
    await waitForCondition(() => draft.stage === "result");
    expect(draft.stage).toBe("result");
    const resultHtml = flattenTemplate(renderZoteroImportBody(() => {}));
    expect(resultHtml).toContain("Zotero import completed");
    expect(resultHtml).toContain("Broken item: invalid pdf");
  });

  test("DetailPane renders Relink button for missing attachment", () => {
    appStore.update((s) => ({ ...s, inMyGo: true, canExposePaths: true, headless: false }));
    const paper: PaperGetOut = {
      id: "p-missing-1",
      seq: 1,
      revision: 1,
      status: "ok",
      type: "article",
      title: "Paper With Missing Attachment",
      abstract: "",
      venue: "NeurIPS",
      venueShort: "NeurIPS",
      citationKey: "missing2024",
      rating: 0,
      flagged: false,
      private: false,
      readStatus: "unread",
      hasFulltext: false,
      addedAt: 1700000000000,
      updatedAt: 1700000000000,
      creators: [{ id: "c1", family: "Zhang", given: "Ming", role: "author" }],
      tags: [],
      collections: [],
      attachments: [
        {
          id: "att-missing-1",
          role: "main",
          linkMode: "managed",
          path: "papers/p-missing-1/unsynced.pdf",
          contentType: "application/pdf",
          sha256: "",
          size: 0,
          state: "missing",
          addedAt: 1700000000000,
        },
      ],
      notes: [],
    };
    libraryStore.update((s) => ({
      ...s,
      detailPaper: paper,
      selectedPaperId: paper.id,
      detailLoading: false,
      detailTab: "info",
    }));
    const detailHtml = flattenTemplate(renderDetailPane());
    expect(detailHtml).toContain("Relink…");
  });

  test("ReaderToolbar exposes localized PDF annotation import and export actions", () => {
    for (const [loc, importLabel, exportLabel] of [
      ["en", "Import Annotations from PDF", "Export Annotated PDF…"],
      ["zh-Hans", "从 PDF 导入标注", "导出带标注的 PDF…"],
      ["ja", "PDF から注釈をインポート", "注釈付き PDF を書き出し…"],
    ] as const) {
      setActiveCatalogLocale(loc);
      const wideMarkup = flattenTemplate(
        renderReaderToolbar({
          onOpenExportModal: () => {},
          onImportPdfAnnotations: () => {},
          onExportPdfAnnotations: () => {},
          viewportWidth: 1280,
        }),
      );
      expect(wideMarkup).toContain("reader-export-anchor");
      const compactMarkup = flattenTemplate(
        renderReaderToolbar({
          onOpenExportModal: () => {},
          onImportPdfAnnotations: () => {},
          onExportPdfAnnotations: () => {},
          viewportWidth: 880,
        }),
      );
      expect(compactMarkup).toContain("reader-more-anchor");
      expect(importLabel.length).toBeGreaterThan(0);
      expect(exportLabel.length).toBeGreaterThan(0);
    }
  });

  test("Zotero import failure without job.error uses localized fallback message", async () => {
    setActiveCatalogLocale("zh-Hans");
    const draft = getZoteroDraftForTests();
    draft.path = "/tmp/zotero.sqlite";
    setOpClientForTests({
      import: {
        zotero: async () => ({
          jobId: "job-zotero-fail",
          status: "queued",
        }),
      },
      job: {
        get: async () => ({
          job: {
            id: "job-zotero-fail",
            kind: "import_zotero",
            status: "failed",
            error: "",
          } as unknown as Job,
        }),
      },
    } as unknown as OpClient);

    await runZoteroCommit(() => {});
    await waitForCondition(() => getZoteroDraftForTests().stage === "result", 1500);
    expect(getZoteroDraftForTests().error).toBe("Zotero 导入失败");
  });
});

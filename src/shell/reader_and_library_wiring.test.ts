import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { resetOpClient, setOpClientForTests } from "../api/client";
import { patchProperties } from "../testGlobals";
import type { OpClient } from "../api/ops.gen";
import {
  annotationsStore,
  ensureAnnotationImagePreview,
  exportAnnotationsMarkdown,
  resetAnnotationsStateForTests,
  setAnnotationImagePreview,
  setAnnotationOpsBackendForTests,
} from "../features/reader/view/annotationsState";
import { renderAnnotationList } from "../features/reader/view/AnnotationList";
import { renderAnnotationPopover } from "../features/reader/view/AnnotationPopover";
import { renderAnnotationRegionPng } from "../features/reader/view/regionCapture";
import {
  closeActiveViewer,
  openReaderTarget,
  readerStore,
  resetReaderStateForTests,
  setOpenPDFForTests,
} from "../features/reader/view/readerState";
import {
  appStore,
  openFromAttachmentEvent,
  openReader,
  router,
} from "./app";
import { closeCandidatesDialog, openCandidatesDialog } from "../features/import";
import { libraryStore } from "../features/library/state/library";
import { formatRoute, parseRoute } from "./router";
import {
  installSkills,
  loadSettings,
  resumeCollectionBib,
  setCollectionBibBinding,
  settingsStore,
  syncCollectionBib,
  toggleCollectionDefaultPrivate,
  uninstallSkills,
  updatePrivacy,
} from "../features/settings/state/settings";
import type { PDFViewer } from "../features/reader/engine";
import { normalizeReaderLocator } from "./readerTarget";
import { parseStagedInput, submitStagedImports } from "../features/import/view/ImportDialog";
import { renderLibraryView } from "../features/library/view/LibraryView";
import {
  confirmScholarFallbackSearch,
  loadMetadataCandidates,
  renderMetadataCandidatesDialog,
  requestScholarFallbackDisclosure,
  resetCandidatesDialogState,
} from "../features/import/view/MetadataCandidatesDialog";
import { renderSettingsView } from "../features/settings/view/SettingsView";

function renderTemplateToText(tpl: unknown): string {
  if (tpl == null || typeof tpl === "symbol") return "";
  if (typeof tpl === "string" || typeof tpl === "number" || typeof tpl === "boolean") {
    return String(tpl);
  }
  if (Array.isArray(tpl)) return tpl.map(renderTemplateToText).join("");
  if (typeof tpl === "object") {
    const maybe = tpl as Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };
    if (Array.isArray(maybe.strings)) {
      let out = "";
      for (let i = 0; i < maybe.strings.length; i++) {
        out += maybe.strings[i] ?? "";
        if (maybe.values && i < maybe.values.length) {
          out += renderTemplateToText(maybe.values[i]);
        }
      }
      return out;
    }
  }
  return "";
}

function makeFakeClient(overrides: Record<string, Record<string, unknown>> = {}): OpClient {
  const emptyNs = new Proxy(
    {},
    {
      get() {
        return async () => ({});
      },
    },
  );
  return new Proxy(
    overrides as unknown as OpClient,
    {
      get(target, prop) {
        const key = String(prop);
        const ns = (target as unknown as Record<string, Record<string, unknown>>)[key];
        if (ns) {
          return new Proxy(ns, {
            get(nsTarget, fnProp) {
              const fnKey = String(fnProp);
              if (fnKey in nsTarget) return nsTarget[fnKey];
              return async () => ({});
            },
          });
        }
        return emptyNs;
      },
    },
  );
}

beforeEach(() => {
  libraryStore.reset();
  settingsStore.reset();
  appStore.reset();
});

afterEach(() => {
  resetOpClient();
  setOpenPDFForTests(null);
  resetReaderStateForTests();
  setAnnotationOpsBackendForTests(null);
  resetAnnotationsStateForTests();
  resetCandidatesDialogState();
  closeCandidatesDialog();
  libraryStore.reset();
  settingsStore.reset();
  appStore.reset();
  router.navigate({ name: "library" });
});

describe("reader and library wiring", () => {
  test("#1 & #13: SettingsView uses identifiers_and_title, battery toggle, updateCheck, crossrefMailto, default-private folders, and dataflows", async () => {
    const updatedPrivacyPatches: unknown[] = [];
    const updatedCollections: unknown[] = [];

    setOpClientForTests(
      makeFakeClient({
        setting: {
          get: async () => ({
            revision: "cfg-r1",
            generation: 1,
            path: "~/.config/armari/config.toml",
            fileExists: true,
            items: {
              "ui.theme": "light",
              "runtime.pause_on_battery": true,
              "privacy.crossref_mailto": "lab@example.org",
              "mcp.http_enabled": false,
              "mcp.tools": { get_paper: true, add_note: false },
            },
          }),
        },
        privacy: {
          get: async () => ({
            defaultNetworkMode: "offline",
            effectiveMode: "identifiers_and_title",
            configRevision: "cfg-r1",
            policyRevision: 3,
            features: {
              scrapeIdentifier: true,
              scrapeTitle: true,
              downloadPdf: false,
              layoutParse: true,
              embedding: true,
              extract: false,
              updateCheck: true,
            },
          }),
          set: async (patch: unknown) => {
            updatedPrivacyPatches.push(patch);
            return {
              state: {
                defaultNetworkMode: "identifiers_and_title",
                effectiveMode: "identifiers_and_title",
                configRevision: "cfg-r2",
                policyRevision: 4,
                features: {
                  scrapeIdentifier: true,
                  scrapeTitle: true,
                  downloadPdf: false,
                  layoutParse: true,
                  embedding: true,
                  extract: false,
                  updateCheck: true,
                },
              },
            };
          },
        },
        collection: {
          list: async () => ({
            collections: [
              { id: "col-priv", name: "Secret Drafts", defaultPrivate: true, revision: 2, count: 1 },
            ],
          }),
          update: async (inVal: unknown) => {
            updatedCollections.push(inVal);
            return { id: "col-priv", name: "Secret Drafts", defaultPrivate: false, revision: 3 };
          },
        },
        collectionBib: {
          list: async () => ({
            items: [
              {
                id: "bib-1",
                libraryId: "default",
                collectionId: "col-priv",
                targetPath: "/tmp/secret.bib",
                includePrivate: false,
                paused: true,
                pauseReason: "target directory missing",
                createdAt: 1,
                updatedAt: 1,
              },
            ],
          }),
        },
        skill: {
          list: async () => ({
            targetDir: "/tmp/skills",
            items: [
              {
                id: "armari-search",
                title: "Armari Search",
                description: "Search citations",
                readOnly: true,
                allowedTools: ["search_papers"],
                installed: true,
              },
              {
                id: "armari-curate",
                title: "Armari Curate",
                description: "Curate notes",
                readOnly: false,
                allowedTools: ["add_note"],
                installed: false,
              },
            ],
          }),
        },
      }),
    );

    appStore.update((s) => ({ ...s, canExposePaths: true }));
    await loadSettings();

    const generalHtml = renderTemplateToText(renderSettingsView({ name: "settings", section: "general" }, []));
    expect(generalHtml).toContain("battery");

    const privHtml = renderTemplateToText(renderSettingsView({ name: "settings", section: "privacy" }, []));
    expect(privHtml).toContain("Secret Drafts");
    expect(privHtml).toContain("lab@example.org");
    expect(privHtml).toContain("Google Scholar");
    expect(privHtml).not.toContain("Update check");
    expect(privHtml).not.toContain('libraryNetworkMode: "standard"');

    await updatePrivacy({ libraryNetworkMode: "identifiers_and_title", updateCheck: false, crossrefMailto: "a@b.org" });
    expect(updatedPrivacyPatches[0]).toMatchObject({
      libraryNetworkMode: "identifiers_and_title",
      updateCheck: false,
      crossrefMailto: "a@b.org",
    });
    // crossrefMailto remains updated in configItems immediately after save.
    expect(settingsStore.get().configItems["privacy.crossref_mailto"]).toBe("a@b.org");
    expect(privHtml).toContain("Per-site metadata scraping");

    await toggleCollectionDefaultPrivate("col-priv", 2, false);
    expect(updatedCollections[0]).toEqual({
      id: "col-priv",
      expectedRevision: 2,
      defaultPrivate: false,
    });

    const storageHtml = renderTemplateToText(renderSettingsView({ name: "settings", section: "storage" }, []));
    expect(storageHtml).toContain("/tmp/secret.bib");
    expect(storageHtml).toContain("target directory missing");

    const mcpHtml = renderTemplateToText(renderSettingsView({ name: "settings", section: "mcp" }, []));
    expect(mcpHtml).toContain("search_papers");
    expect(mcpHtml).toContain("get_comparison");
    expect(mcpHtml).toContain("create_note");
    expect(mcpHtml).toContain("import_file");
    expect(mcpHtml).toContain("armari-search");
    expect(mcpHtml).toContain("armari-curate");
    expect(mcpHtml).toContain("Privacy notice:");
    expect(mcpHtml).toContain(".claude/skills");
    expect(mcpHtml).not.toContain(".agents/skills");
  });

  test("M-P-25 & M-P-26: collectionBib overwrite dryRun + skill install/uninstall actions", async () => {
    const bibCalls: unknown[] = [];
    const skillInstallCalls: unknown[] = [];
    const skillUninstallCalls: unknown[] = [];

    setOpClientForTests(
      makeFakeClient({
        collectionBib: {
          set: async (input: Record<string, unknown>) => {
            bibCalls.push(input);
            if (input.dryRun) {
              return { entryCount: 3, willOverwrite: true, warning: "exists", warningKey: "collectionBibOverwriteWarning" };
            }
            return { entryCount: 3, willOverwrite: false, binding: { id: "b1", collectionId: "c1", targetPath: "/tmp/out.bib" } };
          },
          list: async () => ({ items: [] }),
        },
        skill: {
          list: async () => ({ targetDir: "/tmp/skills", items: [] }),
          install: async (input: unknown) => {
            skillInstallCalls.push(input);
            return { targetDir: "/tmp/skills", installed: ["armari-curate"], writeToolsEnabled: false };
          },
          uninstall: async (input: unknown) => {
            skillUninstallCalls.push(input);
            return { targetDir: "/tmp/skills", removed: ["armari-curate"] };
          },
        },
      }),
    );

    const dryRes = await setCollectionBibBinding({
      collectionId: "c1",
      targetPath: "/tmp/out.bib",
      includePrivate: false,
      dryRun: true,
    });
    expect(dryRes?.willOverwrite).toBe(true);
    expect(bibCalls[0]).toMatchObject({ collectionId: "c1", targetPath: "/tmp/out.bib", dryRun: true });

    await installSkills(["armari-curate"]);
    expect(skillInstallCalls[0]).toMatchObject({ scope: "user", skills: ["armari-curate"] });
    // writeToolsEnabled: false must toast Installed, never "Write skill installed".
    expect(appStore.get().toasts.some((t) => t.message === "Installed")).toBe(true);
    expect(appStore.get().toasts.some((t) => t.message.includes("Write skill installed"))).toBe(false);

    await uninstallSkills(["armari-curate"]);
    expect(skillUninstallCalls[0]).toMatchObject({ scope: "user", skills: ["armari-curate"] });
  });

  test("syncCollectionBib paused shows warning without false success toast, and resumeCollectionBib sends confirmOverwrite", async () => {
    const calls: unknown[] = [];
    setOpClientForTests(
      makeFakeClient({
        collectionBib: {
          list: async () => ({ items: [] }),
          sync: async () => ({
            items: [
              {
                collectionId: "c-paused",
                targetPath: "/tmp/paused.bib",
                written: false,
                paused: true,
                pauseReason: "external edits detected",
                entryCount: 0,
              },
            ],
          }),
          set: async (input: unknown) => {
            calls.push(input);
            return { entryCount: 4, binding: { id: "b1", collectionId: "c-paused", targetPath: "/tmp/paused.bib" } };
          },
        },
      }),
    );
    appStore.update((s) => ({ ...s, toasts: [] }));
    await syncCollectionBib("c-paused");
    const toastsAfterPaused = appStore.get().toasts;
    expect(toastsAfterPaused.some((t) => t.message.includes("external edits detected"))).toBe(true);
    expect(toastsAfterPaused.some((t) => t.message.includes("Synced .bib"))).toBe(false);

    const resumed = await resumeCollectionBib({
      id: "b1",
      libraryId: "default",
      collectionId: "c-paused",
      targetPath: "/tmp/paused.bib",
      includePrivate: true,
      paused: true,
      pauseReason: "external edits detected",
      createdAt: 1,
      updatedAt: 1,
    });
    expect(resumed).toBe(true);
    expect(calls[0]).toMatchObject({
      collectionId: "c-paused",
      targetPath: "/tmp/paused.bib",
      includePrivate: true,
      confirmOverwrite: true,
    });
  });

  test("#13 LibraryView shows friendly code fallback and indexBuilding progress", () => {
    libraryStore.update((s) => ({
      ...s,
      query: "transformer",
      searchTotal: 1,
      searchLatencyMs: 5,
      searchWarnings: [{ code: "semanticUnavailable", details: { reason: "fallback_to_fts" } }],
    }));
    const codeHtml = renderTemplateToText(renderLibraryView());
    expect(codeHtml).toContain("Keyword-only search");
    expect(codeHtml).not.toContain("fallback_to_fts");

    libraryStore.update((s) => ({
      ...s,
      searchWarnings: [{ code: "indexBuilding", details: { percent: 42 } }],
    }));
    const pctHtml = renderTemplateToText(renderLibraryView());
    expect(pctHtml).toContain("42%");
    expect(pctHtml).toContain("Indexing embeddings (42%)");
  });

  test("#3 Full locator threads across normalizeReaderLocator, router, openReader, and openFromAttachmentEvent", () => {
    const loc = normalizeReaderLocator({
      attachmentId: "att-supp-1",
      sha256: "abc123",
      page: 4,
      pageLabel: "iv",
      rects: [[0.1, 0.2, 0.8, 0.3]],
      quote: "exact snippet phrase",
    });
    expect(loc).toEqual({
      attachment_id: "att-supp-1",
      sha256: "abc123",
      page_index: 3,
      page_label: "iv",
      rects: [[0.1, 0.2, 0.8, 0.3]],
      quote: "exact snippet phrase",
    });

    const encoded = formatRoute({
      name: "reader",
      paperId: "p-1",
      attachmentId: "att-supp-1",
      page: 4,
      locator: loc,
    });
    const parsed = parseRoute(encoded);
    expect(parsed).toEqual({
      name: "reader",
      paperId: "p-1",
      attachmentId: "att-supp-1",
      page: 4,
      locator: loc,
    });

    openReader("p-1", undefined, undefined, {
      attachmentId: "att-supp-2",
      page: 2,
      rects: [[10, 20, 100, 40]],
      quote: "second hit quote",
    });
    expect(router.current()).toMatchObject({
      name: "reader",
      paperId: "p-1",
      attachmentId: "att-supp-2",
      page: 2,
      locator: {
        attachment_id: "att-supp-2",
        page_index: 1,
        rects: [[10, 20, 100, 40]],
        quote: "second hit quote",
      },
    });

    openFromAttachmentEvent({
      attachmentId: "att-deep",
      paperId: "p-deep",
      pageIndex: 6,
      sha256: "deadbeef",
      rects: [[50, 60, 200, 90]],
      quote: "deep link quote",
    });
    expect(router.current()).toMatchObject({
      name: "reader",
      paperId: "p-deep",
      attachmentId: "att-deep",
      page: 7,
      locator: {
        attachment_id: "att-deep",
        sha256: "deadbeef",
        page_index: 6,
        rects: [[50, 60, 200, 90]],
        quote: "deep link quote",
      },
    });
  });

  test("#13 Reader image area annotations render preview, popover actions, and embed in Markdown export when enabled", async () => {
    setAnnotationOpsBackendForTests({
      listAnnotations: async () => [],
      createAnnotation: async () => {
        throw new Error("unused");
      },
      updateAnnotation: async () => {
        throw new Error("unused");
      },
      deleteAnnotation: async () => {},
      exportMarkdown: async () => "# Paper\n\n- Key takeaway",
      listNotes: async () => [],
      createNote: async () => {
        throw new Error("unused");
      },
      updateNote: async () => {
        throw new Error("unused");
      },
      deleteNote: async () => {},
      getExportTemplate: async () => "",
      setExportTemplate: async () => "",
    });

    const imgAnn = {
      id: "ann-img-1",
      attachmentId: "att-1",
      type: "image" as const,
      text: "",
      comment: "Architecture diagram",
      color: "method" as const,
      pageIndex: 2,
      pageLabel: "3",
      rects: [[20, 30, 220, 180] as [number, number, number, number]],
      sortIndex: "00002:000010",
      revision: 1,
      createdAt: 100,
      updatedAt: 100,
    };
    annotationsStore.update((s) => ({
      ...s,
      annotationsByAttachment: { "att-1": [imgAnn] },
    }));
    setAnnotationImagePreview("ann-img-1", "data:image/png;base64,iVBORw0KGgo=");

    const listHtml = renderTemplateToText(
      renderAnnotationList({ onSelectAnnotation: () => {}, onChanged: () => {} }),
    );
    const popHtml = renderTemplateToText(
      renderAnnotationPopover({ annotation: imgAnn, onClose: () => {}, onChanged: () => {} }),
    );
    expect(popHtml).toContain("data:image/png;base64,iVBORw0KGgo=");
    expect(popHtml).toContain("Save PNG");
    expect(popHtml).toContain("Copy Image");
    expect(listHtml).toBeDefined();

    const mdWithoutImg = await exportAnnotationsMarkdown("att-1", { includeImages: false });
    expect(mdWithoutImg).not.toContain("data:image/png");

    const mdWithImg = await exportAnnotationsMarkdown("att-1", { includeImages: true });
    expect(mdWithImg).toContain("![Architecture diagram](data:image/png;base64,iVBORw0KGgo=)");
  });

  test("M-P-03 & CSL-JSON: ImportDialog detects & routes CSL-JSON and publisher URLs with manual fallback", async () => {
    const cslRaw = JSON.stringify([
      { id: "doe2025", type: "article-journal", title: "Typed Citation", author: [{ family: "Doe", given: "Jane" }] },
    ]);
    const cslItems = parseStagedInput(cslRaw);
    expect(cslItems).toHaveLength(1);
    expect(cslItems[0]!.kind).toBe("csljson");

    const urlItems = parseStagedInput("https://proceedings.mlr.press/v202/paper23a.html");
    expect(urlItems).toHaveLength(1);
    expect(urlItems[0]!.kind).toBe("url");

    const calls: Array<{ op: string; input: unknown }> = [];
    setOpClientForTests(
      makeFakeClient({
        import: {
          bibliography: async (input: unknown) => {
            calls.push({ op: "import.bibliography", input });
            return { imported: 1, duplicates: 0, failed: 0, items: [] };
          },
        },
        scrape: {
          site: async (input: { url: string }) => {
            calls.push({ op: "scrape.site", input });
            if (input.url.includes("fail.example")) {
              throw new Error("site blocked");
            }
            return {
              url: input.url,
              candidate: { source: "pmlr", title: "Parsed Publisher Title", year: 2024, venueShort: "ICML" },
            };
          },
        },
        paper: {
          create: async (input: unknown) => {
            calls.push({ op: "paper.create", input });
            return { id: "p-created" };
          },
        },
      }),
    );

    const okSummary = await submitStagedImports([...cslItems, ...urlItems], "managed", "col-target");
    expect(okSummary.imported).toBe(2);
    expect(okSummary.failed).toBe(0);
    expect(calls.find((c) => c.op === "import.bibliography")?.input).toMatchObject({
      format: "csljson",
      collectionId: "col-target",
    });
    expect(calls.find((c) => c.op === "paper.create")?.input).toMatchObject({
      title: "Parsed Publisher Title",
      collections: ["col-target"],
    });

    const failItems = parseStagedInput("https://fail.example/paper");
    const failSummary = await submitStagedImports(failItems, "managed");
    expect(failSummary.failed).toBe(1);
    expect(failSummary.manualFallback?.sourceUrl).toBe("https://fail.example/paper");
  });

  test("M-P-05: MetadataCandidatesDialog renders Google Scholar fallback and sends confirmed scholar.search", async () => {
    const scholarCalls: unknown[] = [];
    setOpClientForTests(
      makeFakeClient({
        metadata: {
          candidates: async () => ({
            paperId: "p-sch",
            paperRevision: 1,
            sourcesAttempted: ["crossref"],
            candidates: [],
            scholarFallback: {
              available: true,
              title: "Attention Is All You Need",
              disclosure: "disclosure",
              disclosureKey: "scholarDisclosure",
            },
          }),
        },
        scholar: {
          search: async (input: unknown) => {
            scholarCalls.push(input);
            return {
              title: "Attention Is All You Need",
              url: "https://scholar.google.com/scholar?q=Attention",
              disclosure: "disclosure",
              requiresConfirmation: false,
              confirmed: true,
              opened: true,
            };
          },
        },
      }),
    );

    openCandidatesDialog("p-sch");
    await loadMetadataCandidates("p-sch");
    const firstTpl = renderMetadataCandidatesDialog(() => {});
    expect(renderTemplateToText(firstTpl)).toContain("Search Google Scholar");
    expect(scholarCalls).toHaveLength(0);

    requestScholarFallbackDisclosure();
    const discTpl = renderMetadataCandidatesDialog(() => {});
    expect(renderTemplateToText(discTpl)).toContain("scholar.google.com");
    expect(renderTemplateToText(discTpl)).toContain('role="alert"');
    expect(renderTemplateToText(discTpl)).not.toContain('role="alertdialog"');
    expect(scholarCalls).toHaveLength(0);

    const ok = await confirmScholarFallbackSearch();
    expect(ok).toBe(true);
    expect(scholarCalls).toHaveLength(1);
    expect(scholarCalls[0]).toMatchObject({
      paper: { id: "p-sch" },
      title: "Attention Is All You Need",
      confirm: true,
    });
  });

  test("defaultPrivate skips scrape.site and DOI publisher URLs route through identifier import", async () => {
    // Publisher URL containing DOI must route to local DOI extraction (M-P-02), not scrape.site.
    const doiUrlItems = parseStagedInput("https://dl.acm.org/doi/10.1145/3580305.3599300");
    expect(doiUrlItems).toHaveLength(1);
    expect(doiUrlItems[0]!.kind).toBe("doi");
    expect(doiUrlItems[0]!.detectedId).toBe("10.1145/3580305.3599300");

    let scrapeCalled = false;
    let createdPaperPayload: Record<string, unknown> | null = null;
    settingsStore.update((s) => ({
      ...s,
      collections: [
        { id: "col-secret", name: "Secret", position: 0, count: 0, defaultPrivate: true, revision: 1 },
      ],
    }));
    setOpClientForTests(
      makeFakeClient({
        scrape: {
          site: async () => {
            scrapeCalled = true;
            return { url: "", candidate: { source: "test", title: "Should not run" } };
          },
        },
        paper: {
          create: async (input: Record<string, unknown>) => {
            createdPaperPayload = input;
            return { id: "p-priv-url" };
          },
        },
      }),
    );

    const urlOnly = parseStagedInput("https://example.org/unpublished-preprint");
    expect(urlOnly[0]!.kind).toBe("url");
    const privRes = await submitStagedImports(urlOnly, "managed", "col-secret");
    expect(privRes.imported).toBe(1);
    expect(scrapeCalled).toBe(false);
    expect(createdPaperPayload).toMatchObject({
      private: true,
      status: "draft",
      collections: ["col-secret"],
    });
  });

  test("openReaderTarget preserves empty sha256 so unknown-hash locators relocate moved quotes across pages", async () => {
    setOpClientForTests(
      makeFakeClient({
        paper: {
          get: async () => ({
            id: "p-loc",
            title: "Locator Test",
            attachments: [{ id: "att-main", role: "main", contentType: "application/pdf", sha256: "real-hash" }],
          }),
        },
        annotation: { list: async () => ({ items: [] }) },
        note: { list: async () => ({ items: [] }) },
      }),
    );

    const fakeViewer = {
      numPages: 2,
      pageSizes: [
        { width: 612, height: 792 },
        { width: 612, height: 792 },
      ],
      getPageDimensions: async () => ({ width: 612, height: 792 }),
      getOutline: async () => [],
      getPageLabels: async () => [],
      getPageTextData: async (pageIndex: number) => ({
        pageIndex,
        fullText: pageIndex === 1 ? "Moved quote appears here" : "Different text on page one",
        items:
          pageIndex === 1
            ? [{ str: "Moved quote appears here", rect: [50, 100, 300, 120] as [number, number, number, number] }]
            : [{ str: "Different text on page one", rect: [50, 100, 300, 120] as [number, number, number, number] }],
      }),
      renderPageInto: async () => ({ page: 1, widthPoints: 612, heightPoints: 792, durationMs: 1 }),
      close: async () => {},
    } as unknown as PDFViewer;
    setOpenPDFForTests(async () => fakeViewer);

    await closeActiveViewer();
    await openReaderTarget({
      paperId: "p-loc",
      attachmentId: "att-main",
      locator: { attachment_id: "att-main", sha256: "", page_index: 0, quote: "Moved quote" },
    });

    const st = readerStore.get();
    expect(st.currentPage).toBe(2);
    expect(st.activeHighlight?.pageIndex).toBe(1);
    expect(st.activeHighlight?.rects.length).toBeGreaterThan(0);
    expect(st.locatorBanner).toBeTruthy();
  });

  test("HiDPI image crop scales by offscreen.width / (widthPoints * scale), cold export renders uncached images, and in-flight renders deduplicate", async () => {
    const drawImageCalls: number[][] = [];
    const fakeOffscreen = {
      width: 2448, // 612 * scale(2) * dpr(2)
      height: 3168,
      clientWidth: 0, // Unmounted offscreen canvas
      getContext: () => ({
        drawImage: (...args: number[]) => {
          drawImageCalls.push(args);
        },
      }),
      toDataURL: () => "data:image/png;base64,CROPPED_HIDPI",
    };
    const restoreDoc = patchProperties(globalThis, {
      document: {
        createElement: () => fakeOffscreen,
      },
    });

    try {
      let renderCount = 0;
      const fakeViewer = {
        renderPageInto: async () => {
          renderCount += 1;
          return { page: 1, widthPoints: 612, heightPoints: 792, durationMs: 1 };
        },
      } as unknown as PDFViewer;

      const ann = {
        id: "ann-hidpi-1",
        attachmentId: "att-1",
        type: "image" as const,
        text: "",
        comment: "HiDPI chart",
        color: "key" as const,
        pageIndex: 0,
        pageLabel: "1",
        rects: [[100, 200, 200, 300] as [number, number, number, number]],
        sortIndex: "00000:000100",
        revision: 1,
        createdAt: 1,
        updatedAt: 1,
      };

      // Deduplicated concurrent calls trigger only 1 renderPageInto.
      const [u1, u2] = await Promise.all([
        ensureAnnotationImagePreview(ann, fakeViewer),
        ensureAnnotationImagePreview(ann, fakeViewer),
      ]);
      expect(renderCount).toBe(1);
      expect(u1).toBe("data:image/png;base64,CROPPED_HIDPI");
      expect(u2).toBe("data:image/png;base64,CROPPED_HIDPI");

      // At widthPoints=612, scale=2, offscreen.width=2448 -> eff dpr=2, total multiplier=4.
      // x: 100*4=400, w: (200-100)*4=400; dst w=400, h=400.
      const cropArgs = drawImageCalls[0]!;
      expect(cropArgs[1]).toBe(400);
      expect(cropArgs[3]).toBe(400);
      expect(cropArgs[4]).toBe(400);

      // Cold Markdown export renders image even if imagePreviews was empty beforehand.
      resetAnnotationsStateForTests();
      annotationsStore.update((s) => ({
        ...s,
        annotationsByAttachment: { "att-1": [ann] },
      }));
      setAnnotationOpsBackendForTests({
        listAnnotations: async () => [],
        createAnnotation: async () => {
          throw new Error("unused");
        },
        updateAnnotation: async () => {
          throw new Error("unused");
        },
        deleteAnnotation: async () => {},
        exportMarkdown: async () => "# Exported",
        listNotes: async () => [],
        createNote: async () => {
          throw new Error("unused");
        },
        updateNote: async () => {
          throw new Error("unused");
        },
        deleteNote: async () => {},
        getExportTemplate: async () => "",
        setExportTemplate: async () => "",
      });

      const directCrop = await renderAnnotationRegionPng(fakeViewer, ann);
      expect(directCrop).toBe("data:image/png;base64,CROPPED_HIDPI");

      resetAnnotationsStateForTests();
      annotationsStore.update((s) => ({
        ...s,
        annotationsByAttachment: { "att-1": [ann] },
      }));
      const md = await exportAnnotationsMarkdown("att-1", { includeImages: true, viewer: fakeViewer });
      expect(md).toContain("![HiDPI chart](data:image/png;base64,CROPPED_HIDPI)");
    } finally {
      restoreDoc();
    }
  });
});

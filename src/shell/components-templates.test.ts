import { describe, expect, test } from "bun:test";
import { setAttachmentMenu } from "../features/library/view/detailAttachments";
import { readerIcon } from "../features/reader/view/icons";
import { setOpClientForTests } from "../api/client";
import type { OpClient } from "../api/ops.gen";
import { icon } from "../ui/icons";
import {
  appStore,
  closeDetailDrawer,
  isCompactDetailViewport,
  isNarrowSidebarViewport,
  openDetailDrawer,
  setViewportWidth,
  toggleSidebar,
} from "./app";
import { libraryStore } from "../features/library/state/library";
import { settingsStore } from "../features/settings/state/settings";
import { ACTION_TABLE } from "../api/actions.gen";
import { createActionRegistry } from "../ui/keyboard";
import {
  copyQuickPasteItem,
  quickPasteStore,
  resetQuickPasteState,
  searchQuickPaste,
} from "../features/cite/state/quickPaste";
import { renderQuickPasteStandalone } from "../features/cite/view/QuickPasteView";
import { renderDetailPane } from "../features/library/view/DetailPane";
import { renderGraphView } from "../features/graph/view/GraphView";
import { renderImportDialog } from "../features/import/view/ImportDialog";
import { renderLibraryTopbar, renderLibraryView } from "../features/library/view/LibraryView";
import { renderSettingsView } from "../features/settings/view/SettingsView";
import { renderWindowTitlebar } from "./Shell";
import { renderSidebar } from "./Sidebar";
import { renderStatusBar } from "./StatusBar";
import { flattenTemplateStrings, installComponentHooks, renderTemplateToString } from "./components.testkit";

installComponentHooks();

describe("lit-html view templates", () => {
  test("render library, detail, graph placeholder, settings, and statusbar templates cleanly", () => {
    libraryStore.update((s) => ({
      ...s,
      allTotal: 2,
      items: [
        {
          id: "p1",
          seq: 1,
          revision: 1,
          status: "ok",
          type: "article",
          title: "SCARF: Contrastive Tabular Learning",
          year: 2022,
          venue: "ICLR",
          venueShort: "ICLR",
          citationKey: "bahri2022scarf",
          rating: 0,
          flagged: false,
          private: false,
          readStatus: "unread",
          addedAt: 1700000000000,
          updatedAt: 1700000000000,
          creators: [{ family: "Bahri", given: "Dara", role: "author" }],
          tags: [],
          collections: [],
          hasPdf: true,
        },
      ],
      selectedPaperId: "p1",
      detailPaper: {
        id: "p1",
        seq: 1,
        revision: 1,
        status: "ok",
        type: "article",
        title: "SCARF: Contrastive Tabular Learning",
        abstract: "Contrastive learning on tabular data.",
        year: 2022,
        venue: "ICLR",
        venueShort: "ICLR",
        citationKey: "bahri2022scarf",
        rating: 0,
        flagged: false,
        private: false,
        readStatus: "unread",
        addedAt: 1700000000000,
        updatedAt: 1700000000000,
        creators: [{ family: "Bahri", given: "Dara", role: "author" }],
        tags: [],
        collections: [],
        attachments: [
          {
            id: "att-1",
            role: "main",
            linkMode: "managed",
            path: "/Users/alice/armari/scarf.pdf",
            contentType: "application/pdf",
            sha256: "9f2c41ab77d05c3e",
            size: 1024,
            state: "ok",
            addedAt: 1,
          },
        ],
        notes: [],
        hasFulltext: true,
      },
    }));

    appStore.update((s) => ({ ...s, headless: true, canExposePaths: false }));
    const webDetail = flattenTemplateStrings(renderDetailPane()).join(" ");
    expect(webDetail).not.toContain("/api/v1/attachments/");
    expect(webDetail).not.toContain("/Users/alice/armari/scarf.pdf");

    const libHtml = flattenTemplateStrings(renderLibraryView()).join(" ");
    expect(libHtml).toContain("main-col");
    expect(libHtml).toContain('role="listbox"');

    const graphHtml = flattenTemplateStrings(renderGraphView()).join(" ");
    expect(graphHtml).toContain("ui-empty");

    const setHtml = flattenTemplateStrings(
      renderSettingsView({ name: "settings", section: "mcp" }, []),
    ).join(" ");
    expect(setHtml).toContain("set-body");

    const stHtml = flattenTemplateStrings(renderStatusBar()).join(" ");
    expect(stHtml).toContain("statusbar");
    expect(stHtml).not.toContain("Remote read-only");
    expect(stHtml).not.toContain("Read-only");

    libraryStore.update((s) => ({ ...s, query: "test", searchWarnings: [{ code: "semanticUnavailable", details: { reason: "fallback_to_fts" } }] }));
    const degradedHtml = flattenTemplateStrings(renderLibraryView()).join(" ");
    expect(degradedHtml).not.toContain("fallback_to_fts");

    appStore.update((s) => ({ ...s, importOpen: true }));
    const importHtml = flattenTemplateStrings(renderImportDialog(() => {})).join(" ");
    expect(importHtml).toContain("data-dialog-focus");
    appStore.update((s) => ({ ...s, importOpen: false }));

    expect(setHtml).not.toContain("43115");
    expect(settingsStore.get()).toBeDefined();
  });

  test("responsive breakpoints collapse detail pane (<1100px) and sidebar (<800px) to drawers", () => {
    setViewportWidth(1280);
    expect(isCompactDetailViewport()).toBe(false);
    expect(isNarrowSidebarViewport()).toBe(false);
    expect(renderDetailPane()).not.toBeNull();

    // Below 1100px: detail pane hides inline until opened as drawer.
    setViewportWidth(1024);
    expect(isCompactDetailViewport()).toBe(true);
    expect(isNarrowSidebarViewport()).toBe(false);
    expect(String(renderDetailPane())).not.toContain("inspector");

    openDetailDrawer();
    const drawerHtml = flattenTemplateStrings(renderDetailPane()).join(" ");
    expect(drawerHtml).toContain("inspector");
    expect(drawerHtml).toContain("is-drawer");

    // Below 800px: sidebar toggle controls mobile drawer; widening resets drawers.
    setViewportWidth(480);
    expect(isNarrowSidebarViewport()).toBe(true);
    toggleSidebar();
    expect(appStore.get().mobileSidebarOpen).toBe(true);

    closeDetailDrawer();
    setViewportWidth(1280);
    expect(appStore.get().mobileSidebarOpen).toBe(false);
    expect(appStore.get().detailDrawerOpen).toBe(false);
  });

  test("detail pane does not display year inside Venue row when venue is empty", () => {
    setViewportWidth(1280);
    libraryStore.update((s) => ({
      ...s,
      selectedPaperId: "p-pdf-2024",
      detailPaper: {
        id: "p-pdf-2024",
        seq: 1,
        revision: 1,
        status: "draft",
        type: "article",
        title: "Imported Local PDF",
        abstract: "",
        year: 2024,
        venue: "",
        venueShort: "",
        citationKey: "",
        rating: 0,
        flagged: false,
        private: false,
        readStatus: "unread",
        addedAt: 1700000000000,
        updatedAt: 1700000000000,
        creators: [{ family: "Doe", given: "Jane", role: "author" }],
        tags: [],
        collections: [],
        attachments: [],
        notes: [],
        hasFulltext: false,
      },
    }));

    const rendered = renderTemplateToString(renderDetailPane());
    // An empty venue has no row at all; it must not borrow the year either.
    expect(rendered).not.toContain('<span class="ui-field-label-text">Venue</span>');

    const yearMatch = rendered.match(/<span class="ui-field-label-text">Year<\/span>[\s\S]*?<span class="tnum">([^<]*)<\/span>/);
    expect(yearMatch).not.toBeNull();
    expect(yearMatch?.[1]?.trim()).toBe("2024");
  });

  test("draft paper without citation key explains why the key is not set (spec 6.4)", () => {
    setViewportWidth(1280);
    libraryStore.update((s) => ({
      ...s,
      selectedPaperId: "p-draft-key",
      detailPaper: {
        id: "p-draft-key",
        seq: 2,
        revision: 1,
        status: "draft",
        type: "article",
        title: "Draft Without Key",
        abstract: "",
        year: 2024,
        venue: "",
        venueShort: "",
        citationKey: "",
        rating: 0,
        flagged: false,
        private: false,
        readStatus: "unread",
        addedAt: 1700000000000,
        updatedAt: 1700000000000,
        creators: [],
        tags: [],
        collections: [],
        attachments: [],
        notes: [],
        hasFulltext: false,
      },
    }));
    const rendered = renderTemplateToString(renderDetailPane());
    expect(rendered).toContain("Not generated yet.");
  });

  test("Phosphor icons use 256x256 fill=currentColor, Regular for normal and Duotone for selected states", () => {
    const regHtml = renderTemplateToString(icon("library", 16));
    expect(regHtml).toContain('viewBox="0 0 256 256"');
    expect(regHtml).toContain('fill="currentColor"');
    expect(regHtml).toMatch(/data-weight="?regular"?/);
    expect(regHtml).not.toContain('opacity="0.2"');

    const duoHtml = renderTemplateToString(icon("library", 16, { active: true }));
    expect(duoHtml).toMatch(/data-weight="?duotone"?/);
    expect(duoHtml).toContain('opacity="0.2"');

    // Reader facade delegates centrally to Phosphor SVG renderer and supports active Duotone state.
    const readerDuo = renderTemplateToString(readerIcon("panel-right", 16, { active: true }));
    expect(readerDuo).toContain('viewBox="0 0 256 256"');
    expect(readerDuo).toMatch(/data-weight="?duotone"?/);
    expect(readerDuo).toContain('opacity="0.2"');
    expect(readerDuo).toContain('scale(-1, 1)');

    // Workspace/nav icons use 16px; status bar icons use 14px with Duotone on active settings route.
    setViewportWidth(1280);
    const sidebarHtml = renderTemplateToString(renderSidebar({ name: "library" }));
    expect(sidebarHtml).toMatch(/width="?16"?[\s\S]*?height="?16"?[\s\S]*?data-icon="?library"?[\s\S]*?data-weight="?duotone"?/);
    expect(sidebarHtml).toMatch(/width="?16"?[\s\S]*?height="?16"?[\s\S]*?data-icon="?rss"?[\s\S]*?data-weight="?regular"?/);

    const settingsHtml = renderTemplateToString(renderSettingsView({ name: "settings", section: "general" }, []));
    expect(settingsHtml).toMatch(/width="?16"?[\s\S]*?height="?16"?[\s\S]*?data-icon="?sliders-horizontal"?[\s\S]*?data-weight="?duotone"?/);

    const statusBarSettings = renderTemplateToString(renderStatusBar({ name: "settings", section: "general" }));
    expect(statusBarSettings).toMatch(/width="?14"?[\s\S]*?data-icon="?database"?/);
    expect(statusBarSettings).toMatch(/width="?14"?[\s\S]*?data-icon="?shield"?/);
    expect(statusBarSettings).not.toMatch(/data-icon="?settings"?/);

    const statusBarLib = renderTemplateToString(renderStatusBar({ name: "library" }));
    expect(statusBarLib).not.toMatch(/data-weight="?duotone"?/);
    expect(statusBarLib).toMatch(/width="?14"?[\s\S]*?data-icon="?settings"?[\s\S]*?data-weight="?regular"?/);
  });

  test("detail pane renders export/download actions for verified attachments in desktop and web modes", () => {
    setViewportWidth(1280);
    const prevApp = appStore.get();
    try {
      libraryStore.update((s) => ({
        ...s,
        selectedPaperId: "p-att-1",
        detailPaper: {
          id: "p-att-1",
          seq: 1,
          revision: 1,
          status: "ok",
          type: "article",
          title: "Verified Attachment Paper",
          abstract: "",
          year: 2025,
          venue: "ICLR",
          venueShort: "ICLR",
          citationKey: "smith2025verified",
          rating: 0,
          flagged: false,
          private: false,
          readStatus: "unread",
          addedAt: 1700000000000,
          updatedAt: 1700000000000,
          creators: [{ family: "Smith", given: "Alice", role: "author" }],
          tags: [],
          collections: [],
          attachments: [
            {
              id: "att-main",
              role: "main",
              linkMode: "managed",
              path: "/Users/alice/Documents/armari/papers/aa/p-att-1/smith2025.pdf",
              contentType: "application/pdf",
              sha256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
              size: 1024,
              state: "ok",
              addedAt: 1700000000000,
            },
            {
              id: "att-supp-bad",
              role: "supplement",
              linkMode: "managed",
              path: "/Users/alice/Documents/armari/papers/aa/p-att-1/notes.md",
              contentType: "text/markdown",
              sha256: "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
              size: 256,
              state: "changed",
              addedAt: 1700000000000,
            },
            {
              id: "att-linked-ok",
              role: "other",
              linkMode: "linked",
              path: "/tmp/external-host-notes.txt",
              contentType: "text/plain",
              sha256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
              size: 128,
              state: "ok",
              addedAt: 1700000000000,
            },
          ],
          notes: [],
          hasFulltext: true,
        },
      }));

      // Desktop mode shows Export File for verified attachment and disables changed/linked attachments.
      appStore.update((s) => ({
        ...s,
        inMyGo: true,
        headless: false,
        canExposePaths: true,
        platform: "mac",
      }));
      // Export and Reveal live in each row's overflow menu (closed by default; one open at a time).
      expect(renderTemplateToString(renderDetailPane())).toContain("Attachments");
      setAttachmentMenu("att-main");
      const mainMenuHtml = renderTemplateToString(renderDetailPane());
      expect(mainMenuHtml).toContain("Export File");
      expect(mainMenuHtml).toContain("Reveal in Finder");
      expect(mainMenuHtml).not.toContain("Only locally verified files can be exported");
      // Changed and linked attachments cannot be exported.
      for (const id of ["att-supp-bad", "att-linked-ok"]) {
        setAttachmentMenu(id);
        const menuHtml = renderTemplateToString(renderDetailPane());
        expect(menuHtml).toContain("Only locally verified files can be exported");
        expect(menuHtml).toContain("aria-disabled=true");
      }
      setAttachmentMenu(null);

      // Web mode shows Download File and hides local path / Reveal in Finder.
      appStore.update((s) => ({
        ...s,
        inMyGo: false,
        headless: true,
        canExposePaths: false,
      }));
      const webHtml = renderTemplateToString(renderDetailPane());
      expect(webHtml).toContain("Download File");
      expect(webHtml).not.toContain("Reveal in Finder");
      expect(webHtml).not.toContain("/Users/alice/Documents");
      expect(webHtml).not.toContain("external-host-notes.txt");
    } finally {
      appStore.set(prevApp);
    }
  });

  test("Quick Paste searches citation-key/@key/DOI, handles clipboard failures, and copies key or BibTeX", async () => {
    const opCalls: Array<{ op: string; input: unknown }> = [];
    // Simulate a paper beyond the first loaded page in libraryStore (which stays empty).
    libraryStore.update((s) => ({ ...s, papers: [], detailPaper: null }));

    setOpClientForTests({
      paper: {
        list: async (input: unknown) => {
          opCalls.push({ op: "paper.list", input });
          return {
            data: [
              {
                id: "p-recent",
                seq: 1,
                revision: 1,
                status: "ok",
                type: "article",
                title: "Recent Loaded Paper",
                venue: "NeurIPS",
                venueShort: "NeurIPS",
                year: 2025,
                citationKey: "recent2025paper",
                rating: 0,
                flagged: false,
                private: false,
                readStatus: "unread",
                addedAt: 1,
                updatedAt: 1,
                creators: [{ family: "Lee", given: "Ada", role: "author" }],
                tags: [],
                collections: [],
                hasPdf: false,
              },
            ],
          };
        },
        search: async (input: { query: string }) => {
          opCalls.push({ op: "paper.search", input });
          return {
            data: [
              {
                paperId: "p-deep-500",
                citationKey: "he2016deep",
                title: "Deep Residual Learning for Image Recognition",
                authors: ["Kaiming He", "Xiangyu Zhang"],
                year: 2016,
                venue: "CVPR",
                score: 0.99,
              },
            ],
            total: 1,
          };
        },
        get: async (input: { selector: { id?: string; citationKey?: string; doi?: string; arxiv?: string } }) => {
          opCalls.push({ op: "paper.get", input });
          if (input.selector.citationKey && input.selector.citationKey !== "he2016deep") {
            throw new Error("not found");
          }
          if (input.selector.arxiv) {
            throw new Error("not found");
          }
          return {
            id: "p-deep-500",
            seq: 500,
            revision: 2,
            status: "ok",
            type: "conference",
            title: "Deep Residual Learning for Image Recognition",
            abstract: "",
            year: 2016,
            venue: "CVPR",
            venueShort: "CVPR",
            pages: "770-778",
            doi: "10.1109/CVPR.2016.90",
            citationKey: "he2016deep",
            rating: 0,
            flagged: false,
            private: false,
            readStatus: "unread",
            addedAt: 1,
            updatedAt: 1,
            creators: [
              { family: "He", given: "Kaiming", role: "author" },
              { family: "Zhang", given: "Xiangyu", role: "author" },
            ],
            tags: [],
            collections: [],
            attachments: [],
            notes: [],
            hasFulltext: false,
          };
        },
      },
      citation: {
        export: async (input: { scope: { ids?: string[] }; format: string }) => {
          opCalls.push({ op: "citation.export", input });
          if (input.format === "bibtex") {
            return {
              format: "bibtex",
              count: 1,
              text: "@inproceedings{he2016deep,\n  title={Deep Residual Learning for Image Recognition}\n}",
              paperIds: ["p-deep-500"],
            };
          }
          return { format: "csl-json", count: 1, text: "[]", paperIds: [] };
        },
        format: async (input: { scope: { ids?: string[] }; style?: string; locale?: string; mode?: string }) => {
          opCalls.push({ op: "citation.format", input });
          return {
            style: input.style || "apa",
            locale: input.locale || "en-US",
            mode: input.mode || "bibliography",
            count: 1,
            text: "He, K., & Zhang, X. (2016). Deep Residual Learning for Image Recognition. CVPR.",
            html: '<div class="csl-bib-body"><div class="csl-entry">He, K., &amp; Zhang, X. (2016). Deep Residual Learning for Image Recognition. <i>CVPR</i>.</div></div>',
            paperIds: ["p-deep-500"],
            items: [
              {
                paperId: "p-deep-500",
                citationKey: "he2016deep",
                text: "He, K., & Zhang, X. (2016). Deep Residual Learning for Image Recognition. CVPR.",
                html: "He, K., &amp; Zhang, X. (2016). Deep Residual Learning for Image Recognition. <i>CVPR</i>.",
              },
            ],
          };
        },
      },
      citationStyle: {
        list: async () => ({ styles: [], locales: [] }),
      },
    } as unknown as OpClient);

    resetQuickPasteState();
    await searchQuickPaste("");
    expect(quickPasteStore.get().items[0]?.paperId).toBe("p-recent");

    // Prefix & leading-@ citation-key search routes through paper.search and strips @.
    await searchQuickPaste("@he2016deep");
    expect(opCalls.some((c) => c.op === "paper.search" && (c.input as { query: string }).query === "he2016deep")).toBe(true);
    expect(quickPasteStore.get().items).toHaveLength(1);
    expect(quickPasteStore.get().items[0]?.citationKey).toBe("he2016deep");

    // Existing DOI suppresses duplicate import suggestion and surfaces the library paper.
    await searchQuickPaste("https://doi.org/10.1109/CVPR.2016.90");
    expect(quickPasteStore.get().items[0]?.paperId).toBe("p-deep-500");
    expect(quickPasteStore.get().detectedIdentifier).toBeNull();

    const rendered = renderTemplateToString(renderQuickPasteStandalone());
    expect(rendered).toContain("Deep Residual Learning for Image Recognition");
    expect(rendered).toContain("he2016deep");

    const copied: string[] = [];
    const copyFn = async (txt: string) => {
      copied.push(txt);
      return true;
    };

    const target = quickPasteStore.get().items[0]!;
    expect(await copyQuickPasteItem(target, "key", { copyFn })).toBe(true);
    expect(await copyQuickPasteItem(target, "bibtex", { copyFn })).toBe(true);
    expect(await copyQuickPasteItem(target, "formatted", { copyFn })).toBe(true);
    expect(copied[0]).toBe("he2016deep");
    expect(copied[1]).toContain("@inproceedings{he2016deep");
    expect(copied[2]).toContain("He, K., & Zhang, X. (2016). Deep Residual Learning for Image Recognition.");
    expect(opCalls.some((c) => c.op === "citation.format")).toBe(true);

    // Clipboard failure must report failure cleanly instead of reporting success.
    expect(await copyQuickPasteItem(target, "key", { copyFn: async () => false })).toBe(false);
    expect(quickPasteStore.get().feedback).not.toContain("he2016deep");
  });

  test("list header search badge follows palette.toggle binding from ActionRegistry", () => {
    libraryStore.update((s) => ({ ...s, query: "" }));
    const reg = createActionRegistry();
    for (const entry of ACTION_TABLE) {
      reg.register({
        id: entry.id,
        title: () => entry.id,
        category: entry.category,
        scope: entry.scope,
        inShortcuts: entry.inShortcuts,
        run: () => {},
      });
    }
    const libraryTopbar = () => renderLibraryTopbar(reg.list().find((a) => a.id === "palette.toggle"));
    appStore.update((s) => ({ ...s, platform: "mac", sidebarCollapsed: false, viewportWidth: 1280 }));
    reg.applyKeymap(ACTION_TABLE, { "palette.toggle": "Alt+Space" }, "mac");
    const customHtml = renderTemplateToString(libraryTopbar());
    expect(customHtml).toContain("⌥Space</kbd>");
    expect(customHtml).not.toContain("⌘K</kbd>");

    reg.applyKeymap(ACTION_TABLE, { "palette.toggle": "" }, "mac");
    const unboundHtml = renderTemplateToString(libraryTopbar());
    expect(unboundHtml).not.toContain("⌘K</kbd>");
    expect(unboundHtml).not.toContain("⌥Space</kbd>");

    appStore.update((s) => ({ ...s, platform: "win" }));
    reg.applyKeymap(ACTION_TABLE, {}, "win");
    const winHtml = renderTemplateToString(libraryTopbar());
    expect(winHtml).toContain("Ctrl+K</kbd>");

    // The search field belongs to the list header, not to the sidebar.
    expect(winHtml).toContain("topbar-search");
    expect(renderTemplateToString(renderSidebar({ name: "library" }, reg.list()))).not.toContain("cmd-trigger");
    expect(renderTemplateToString(renderWindowTitlebar({ name: "library" }, reg.list()))).not.toContain("is-compact");

    // Workspaces without that field, and narrow windows, get a compact trigger with the shortcut in its title.
    const compactHtml = renderTemplateToString(renderWindowTitlebar({ name: "graph" }, reg.list()));
    expect(compactHtml).toContain("cmd-trigger is-compact");
    expect(compactHtml).toContain("Ctrl+K");
    appStore.update((s) => ({ ...s, viewportWidth: 700 }));
    expect(renderTemplateToString(renderWindowTitlebar({ name: "library" }, reg.list()))).toContain("cmd-trigger is-compact");
    expect(renderTemplateToString(libraryTopbar())).not.toContain("topbar-search");
    appStore.update((s) => ({ ...s, viewportWidth: 1280 }));
  });

  test("Settings shortcuts view shows action table and keymap conflicts", () => {
    const reg = createActionRegistry();
    for (const entry of ACTION_TABLE) {
      reg.register({
        id: entry.id,
        title: () => entry.id,
        category: entry.category,
        scope: entry.scope,
        inShortcuts: entry.inShortcuts,
        run: () => {},
      });
    }
    reg.applyKeymap(ACTION_TABLE, { "import.open": "CmdOrCtrl+K" }, "mac");
    settingsStore.update((s) => ({
      ...s,
      configRevision: "rev-1",
      configItems: { "ui.keymap": { "import.open": "CmdOrCtrl+K" } },
    }));

    const htmlOut = renderTemplateToString(
      renderSettingsView({ name: "settings", section: "language" }, reg.list()),
    );
    expect(htmlOut).toContain("cite.quickPaste");
    expect(htmlOut).toContain("keymap-conflict-banner");
  });
});

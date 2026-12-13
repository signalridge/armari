import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { PaperGetOut } from "../api/ops.gen";
import { setActiveCatalogLocale } from "../i18n/localeState";
import { resetOpClient, setOpClientForTests } from "../api/client";
import { appStore } from "./app";
import {
  librariesStore,
  loadLibraries,
  registerBeforeLibrarySwitch,
  registerLibraryScopeReloader,
  switchLibrary,
} from "./libraries";
import {
  bumpLibraryScope,
  registerLibraryScopedReset,
  registerRouteLeaveReset,
  runLibraryScopedResets,
  runRouteLeaveResets,
} from "./libraryScope";
import { createActionRegistry } from "../ui/keyboard";
import { hasActiveModalOverlay } from "../ui/overlay";
import { extractionStore } from "../features/card/state";
import { exportStore } from "../features/cite/state";
import { discoverStore } from "../features/discover/state";
import { graphStore } from "../features/graph/state";
import { subscriptionsStore } from "../features/subscriptions/state";
import { libraryStore } from "../features/library/state";
import { closeCandidatesDialog, getCandidatesPaperId, openCandidatesDialog } from "../features/import";
import { closeMergeDialog, getMergeDialogTarget, openMergeDialog } from "../features/library";
import {
  closeLibraryOrgDialog,
  getLibraryOrgDialog,
  openFolderCreateDialog,
} from "../features/library/view/LibraryOrgDialogs";
import {
  getMetadataEditDraft,
  startPaperMetadataEdit,
} from "../features/library/view/DetailMetadataForm";
import { renderNotesTab } from "../features/library/view/detailNotes";
import { renderOverviewTab } from "../features/library/view/detailOverview";
import { annotationsStore } from "../features/reader/view/annotationsState";
import { readerStore } from "../features/reader/view/readerState";
import { backupStore } from "../features/settings/state/backup";
import { citationTemplateStore } from "../features/settings/state/citationTemplate";
import { mcpPolicyStore } from "../features/settings/state/mcpPolicy";
import { settingsStore } from "../features/settings/state/settings";
import { syncStore } from "../features/settings/state/sync";
import { renderApprovalsSection } from "../features/settings/view/SettingsApprovalsSection";
import { renderMcpPolicySection } from "../features/settings/view/SettingsMcpPolicySection";
import { renderRemoteSection } from "../features/settings/view/SettingsRemoteSection";
import {
  isSecretClearConfirmOpen,
  renderSecretsSection,
} from "../features/settings/view/SettingsSecretsSection";
import {
  isStorageRebuildConfirmOpen,
  renderStorageSection,
} from "../features/settings/view/SettingsStorageSection";
import {
  isSyncDeleteConfirmOpen,
  renderSyncSection,
} from "../features/settings/view/SettingsSyncSection";
import { renderTemplateToString } from "./components.testkit";

interface CollectedHandlers {
  inputs: Array<(e: InputEvent) => void>;
  clicks: Array<(e: MouseEvent) => void>;
}

/** Walks a lit-html TemplateResult tree and collects `@input` / `@click` event handlers in order. */
function collectHandlers(tpl: unknown, out: CollectedHandlers = { inputs: [], clicks: [] }): CollectedHandlers {
  if (!tpl || typeof tpl !== "object") return out;
  if (Array.isArray(tpl)) {
    for (const item of tpl) collectHandlers(item, out);
    return out;
  }
  const maybe = tpl as { strings?: readonly string[]; values?: unknown[] };
  if (Array.isArray(maybe.strings) && Array.isArray(maybe.values)) {
    for (let i = 0; i < maybe.values.length; i++) {
      const chunk = maybe.strings[i] ?? "";
      const val = maybe.values[i];
      if (typeof val === "function") {
        if (/@input\s*=\s*$/.test(chunk)) {
          out.inputs.push(val as (e: InputEvent) => void);
        } else if (/@click\s*=\s*$/.test(chunk)) {
          out.clicks.push(val as (e: MouseEvent) => void);
        }
      } else {
        collectHandlers(val, out);
      }
    }
  }
  return out;
}

/** Finds a rendered button's click handler by substring in the surrounding HTML snippet. */
function findButtonClickByLabel(tpl: unknown, labelSubstr: string): ((e: MouseEvent) => void) | null {
  const buttons: Array<{ label: string; onClick: (e: MouseEvent) => void }> = [];
  const walk = (node: unknown) => {
    if (!node || typeof node !== "object") return;
    if (Array.isArray(node)) {
      for (const item of node) walk(item);
      return;
    }
    const maybe = node as { strings?: readonly string[]; values?: unknown[] };
    if (Array.isArray(maybe.strings) && Array.isArray(maybe.values)) {
      const joined = maybe.strings.join("");
      if (joined.includes("<button")) {
        for (let i = 0; i < maybe.values.length; i++) {
          const chunk = maybe.strings[i] ?? "";
          const val = maybe.values[i];
          if (typeof val === "function" && /@click\s*=\s*$/.test(chunk)) {
            buttons.push({
              label: renderTemplateToString(node),
              onClick: val as (e: MouseEvent) => void,
            });
          }
        }
      }
      for (const val of maybe.values) walk(val);
    }
  };
  walk(tpl);
  return buttons.find((b) => b.label.includes(labelSubstr))?.onClick ?? null;
}

const samplePaper: PaperGetOut = {
  id: "paper-1",
  seq: 1,
  revision: 3,
  type: "article",
  status: "ok",
  title: "Sample Paper",
  abstract: "",
  venue: "",
  venueShort: "",
  creators: [{ role: "author", family: "Turing", given: "Alan" }],
  tags: [{ id: "tag-1", name: "ml" }],
  collections: [],
  attachments: [],
  notes: [],
  hasFulltext: false,
  addedAt: 1,
  updatedAt: 1,
  fieldSources: {},
  private: false,
  flagged: false,
  readStatus: "unread",
  rating: 0,
};

describe("lifecycle reset registries and unified overlay detection", () => {
  beforeEach(async () => {
    setActiveCatalogLocale("en");
    appStore.reset();
    await runLibraryScopedResets();
    runRouteLeaveResets("settings");
  });

  afterEach(async () => {
    resetOpClient();
    registerBeforeLibrarySwitch(async () => {});
    registerLibraryScopeReloader(async () => {});
    appStore.reset();
    await runLibraryScopedResets();
    runRouteLeaveResets("settings");
    closeCandidatesDialog();
    closeMergeDialog();
    closeLibraryOrgDialog();
  });

  test("runLibraryScopedResets clears all library-scoped stores, view drafts, and transient dialogs while preserving user preferences", async () => {
    // Seed Remote section drafts (27 module-level lets).
    const remoteTpl = renderRemoteSection(() => {});
    const patToggle = findButtonClickByLabel(remoteTpl, "New PAT");
    expect(patToggle).not.toBeNull();
    patToggle!({} as MouseEvent);
    const patFormHtml = renderRemoteSection(() => {});
    const patHandlers = collectHandlers(patFormHtml);
    patHandlers.inputs[0]?.({ target: { value: "stale-pat-draft" } } as unknown as InputEvent);
    expect(renderTemplateToString(renderRemoteSection(() => {}))).toContain("stale-pat-draft");

    // Seed Storage section drafts + rebuild confirm modal.
    appStore.update((s) => ({ ...s, canExposePaths: true }));
    settingsStore.update((s) => ({
      ...s,
      collections: [{ id: "col-1", name: "Reading" } as never],
    }));
    const storageTpl = renderStorageSection(() => {});
    const storageInputs = collectHandlers(storageTpl).inputs;
    expect(storageInputs.length).toBeGreaterThan(0);
    storageInputs[0]?.({ target: { value: "/tmp/old-lib.bib" } } as unknown as InputEvent);
    const rebuildBtn = findButtonClickByLabel(storageTpl, "Rebuild All Derived Data");
    rebuildBtn?.({} as MouseEvent);
    expect(isStorageRebuildConfirmOpen()).toBe(true);
    expect(renderTemplateToString(renderStorageSection(() => {}))).toContain("/tmp/old-lib.bib");

    // Seed Approvals section drafts.
    const approvalsTpl = renderApprovalsSection(() => {});
    collectHandlers(approvalsTpl).inputs[0]?.({
      target: { value: "https://stale.example.org" },
    } as unknown as InputEvent);
    expect(renderTemplateToString(renderApprovalsSection(() => {}))).toContain("https://stale.example.org");

    // Seed Secrets section drafts + clear confirm modal.
    settingsStore.update((s) => ({
      ...s,
      secrets: [{ slot: "llm_api_key", service: "llm", backend: "keychain", status: "configured" }],
    }));
    const secretsTpl = renderSecretsSection(() => {});
    collectHandlers(secretsTpl).inputs[0]?.({
      target: { value: "sk-stale-secret" },
    } as unknown as InputEvent);
    findButtonClickByLabel(secretsTpl, "Clear")?.({} as MouseEvent);
    expect(isSecretClearConfirmOpen()).toBe(true);
    expect(renderTemplateToString(renderSecretsSection(() => {}))).toContain("sk-stale-secret");

    // Seed Sync section delete confirm.
    appStore.update((s) => ({
      ...s,
      capabilities: { ...s.capabilities, remoteSync: true },
    }));
    syncStore.update((s) => ({
      ...s,
      loaded: true,
      remotes: [
        {
          id: "rem-1",
          name: "Origin",
          kind: "git",
          url: "https://git.example.com/repo.git",
          branch: "main",
          enabled: true,
          revision: 1,
          visibility: "public",
          includePrivate: false,
          onDemandPdf: false,
          autoSyncMinutes: 0,
          tokenStatus: "configured",
        } as never,
      ],
    }));
    const syncTpl = renderSyncSection();
    findButtonClickByLabel(syncTpl, "Remove")?.({} as MouseEvent);
    expect(isSyncDeleteConfirmOpen()).toBe(true);

    // Seed extractionStore, graphStore (with user legend preference), discoverStore, subscriptionsStore, exportStore, backupStore.
    extractionStore.update((s) => ({
      ...s,
      errorByPaperId: { "paper-1:paper_card": "old error" },
      batchModal: { ...s.batchModal, open: true },
    }));
    graphStore.update((s) => ({
      ...s,
      seedPaperId: "paper-old",
      legendOpen: false,
      expand: { ...s.expand, open: true },
    }));
    discoverStore.update((s) => ({
      ...s,
      keywords: "old-query",
      total: 42,
    }));
    subscriptionsStore.update((s) => ({
      ...s,
      selectedId: "sub-old",
      unreadOnly: true,
      unreadTotal: 7,
    }));
    exportStore.update((s) => ({
      ...s,
      open: true,
      paperId: "paper-old",
      cslStyle: "ieee",
      text: "@article{old}",
    }));
    backupStore.update((s) => ({
      ...s,
      confirmRestoreOpen: true,
      error: "old backup error",
    }));

    // Seed Library, OrgDialogs, DetailMetadataForm, detailNotes, detailOverview, Reader, McpPolicy, CitationTemplate.
    libraryStore.update((s) => ({
      ...s,
      viewMode: "table",
      sort: "titleAsc",
      selectedPaperId: "paper-old",
      query: "old search",
    }));
    openFolderCreateDialog("parent-old");
    expect(getLibraryOrgDialog()).not.toBeNull();
    startPaperMetadataEdit(samplePaper);
    expect(getMetadataEditDraft()).not.toBeNull();

    const notesTpl = renderNotesTab(samplePaper);
    const noteInputs = collectHandlers(notesTpl).inputs;
    noteInputs[0]?.({ target: { value: "unsaved note draft" } } as unknown as InputEvent);
    expect(renderTemplateToString(renderNotesTab(samplePaper))).toContain("unsaved note draft");

    const overviewTpl = renderOverviewTab(samplePaper);
    const overviewInputs = collectHandlers(overviewTpl).inputs;
    overviewInputs[0]?.({ target: { value: "stale-tag" } } as unknown as InputEvent);
    expect(renderTemplateToString(renderOverviewTab(samplePaper))).toContain("stale-tag");

    readerStore.update((s) => ({ ...s, activeTabId: "tab-old" }));
    annotationsStore.update((s) => ({ ...s, lastError: "old annotation error" }));
    mcpPolicyStore.update((s) => ({ ...s, error: "old policy error" }));
    citationTemplateStore.update((s) => ({ ...s, draft: "{author}{year}", loaded: true }));
    openCandidatesDialog("paper-old");
    openMergeDialog("paper-old", "paper-dup");
    appStore.update((s) => ({ ...s, importOpen: true, detailDrawerOpen: true }));

    // Execute full library-scoped reset.
    await runLibraryScopedResets();

    // Verify all drafts and library-scoped states are reset.
    expect(renderTemplateToString(renderRemoteSection(() => {}))).not.toContain("stale-pat-draft");
    expect(isStorageRebuildConfirmOpen()).toBe(false);
    expect(renderTemplateToString(renderStorageSection(() => {}))).not.toContain("/tmp/old-lib.bib");
    expect(renderTemplateToString(renderApprovalsSection(() => {}))).not.toContain("https://stale.example.org");
    expect(isSecretClearConfirmOpen()).toBe(false);
    expect(renderTemplateToString(renderSecretsSection(() => {}))).not.toContain("sk-stale-secret");
    expect(isSyncDeleteConfirmOpen()).toBe(false);
    expect(syncStore.get().remotes).toEqual([]);
    expect(extractionStore.get().batchModal.open).toBe(false);
    expect(extractionStore.get().errorByPaperId).toEqual({});
    expect(graphStore.get().seedPaperId).toBeNull();
    expect(graphStore.get().expand.open).toBe(false);
    expect(graphStore.get().legendOpen).toBe(false);
    expect(discoverStore.get().keywords).toBe("");
    expect(discoverStore.get().total).toBe(0);
    expect(subscriptionsStore.get().selectedId).toBeNull();
    expect(subscriptionsStore.get().unreadOnly).toBe(false);
    expect(exportStore.get().open).toBe(false);
    expect(exportStore.get().paperId).toBeNull();
    expect(exportStore.get().text).toBe("");
    expect(exportStore.get().cslStyle).toBe("ieee");
    expect(backupStore.get().confirmRestoreOpen).toBe(false);
    expect(backupStore.get().error).toBeNull();
    expect(libraryStore.get().selectedPaperId).toBeNull();
    expect(libraryStore.get().query).toBe("");
    expect(libraryStore.get().viewMode).toBe("table");
    expect(libraryStore.get().sort).toBe("titleAsc");
    expect(getLibraryOrgDialog()).toBeNull();
    expect(getMetadataEditDraft()).toBeNull();
    expect(renderTemplateToString(renderNotesTab(samplePaper))).not.toContain("unsaved note draft");
    expect(renderTemplateToString(renderOverviewTab(samplePaper))).not.toContain("stale-tag");
    expect(readerStore.get().activeTabId).toBeNull();
    expect(annotationsStore.get().lastError).toBeNull();
    expect(mcpPolicyStore.get().error).toBeNull();
    expect(citationTemplateStore.get().draft).toBe("");
    expect(getCandidatesPaperId()).toBeNull();
    expect(getMergeDialogTarget()).toBeNull();
    expect(appStore.get().importOpen).toBe(false);
    expect(appStore.get().detailDrawerOpen).toBe(false);
  });

  test("switchLibrary flushes pending saves before RPC and runs registered resets after RPC", async () => {
    const events: string[] = [];
    appStore.update((s) => ({ ...s, inMyGo: true, headless: false, libraryId: "lib-a" }));
    setOpClientForTests({
      library: {
        list: async () => ({
          libraries: [
            { id: "lib-a", name: "A", current: true, available: true },
            { id: "lib-b", name: "B", current: false, available: true },
          ],
        }),
        switch: async ({ library }: { library: string }) => {
          events.push(`rpc:${library}`);
          return { libraryId: library };
        },
      },
    } as never);
    await loadLibraries();

    const unregisterCustom = registerLibraryScopedReset(() => {
      events.push("reset-custom");
    });
    registerBeforeLibrarySwitch(async () => {
      events.push("flush-before-rpc");
    });
    registerLibraryScopeReloader(async () => {
      bumpLibraryScope();
      await runLibraryScopedResets();
      events.push("reload-done");
    });

    try {
      const target = librariesStore.get().items.find((i) => i.id === "lib-b")!;
      expect(await switchLibrary(target)).toBe(true);
      expect(events).toEqual(["flush-before-rpc", "rpc:lib-b", "reset-custom", "reload-done"]);
    } finally {
      unregisterCustom();
    }
  });

  test("runRouteLeaveResets clears Settings section drafts and sensitive credential banners", () => {
    // Populate Remote, Storage, Approvals, Secrets, McpPolicy drafts + rotated/created token banners.
    const remoteTpl = renderRemoteSection(() => {});
    findButtonClickByLabel(remoteTpl, "New PAT")?.({} as MouseEvent);
    const remoteInputs = collectHandlers(renderRemoteSection(() => {})).inputs;
    remoteInputs[0]?.({ target: { value: "my-pat-draft" } } as unknown as InputEvent);

    appStore.update((s) => ({ ...s, canExposePaths: true }));
    settingsStore.update((s) => ({
      ...s,
      collections: [{ id: "col-1", name: "Reading" } as never],
    }));
    const storageTpl = renderStorageSection(() => {});
    const storageInputs = collectHandlers(storageTpl).inputs;
    expect(storageInputs.length).toBeGreaterThan(0);
    storageInputs[0]?.({
      target: { value: "/tmp/export.bib" },
    } as unknown as InputEvent);
    expect(renderTemplateToString(renderStorageSection(() => {}))).toContain("/tmp/export.bib");

    const approvalsTpl = renderApprovalsSection(() => {});
    collectHandlers(approvalsTpl).inputs[0]?.({
      target: { value: "https://api.crossref.org" },
    } as unknown as InputEvent);

    settingsStore.update((s) => ({
      ...s,
      lastRotatedMcpToken: "secret-mcp-token",
      lastCreatedPatPlaintext: "secret-pat",
      secrets: [{ slot: "llm_api_key", service: "llm", backend: "keychain", status: "configured" }],
    }));
    const secretsTpl = renderSecretsSection(() => {});
    collectHandlers(secretsTpl).inputs[0]?.({
      target: { value: "draft-api-key" },
    } as unknown as InputEvent);

    mcpPolicyStore.update((s) => ({
      ...s,
      policy: {
        libraryId: "lib-1",
        libraryName: "Default",
        writeEnabled: false,
        privateVisible: false,
        importDirs: [],
        valid: true,
      },
    }));
    const mcpPolicyTpl = renderMcpPolicySection(() => {});
    collectHandlers(mcpPolicyTpl).inputs[0]?.({
      target: { value: "/tmp/import-dir" },
    } as unknown as InputEvent);

    let customLeft = false;
    const unregisterRoute = registerRouteLeaveReset("other-route", () => {
      customLeft = true;
    });

    try {
      runRouteLeaveResets("settings");

      expect(customLeft).toBe(false);
      expect(settingsStore.get().lastRotatedMcpToken).toBeNull();
      expect(settingsStore.get().lastCreatedPatPlaintext).toBeNull();
      expect(renderTemplateToString(renderRemoteSection(() => {}))).not.toContain("my-pat-draft");
      expect(renderTemplateToString(renderStorageSection(() => {}))).not.toContain("/tmp/export.bib");
      expect(renderTemplateToString(renderApprovalsSection(() => {}))).not.toContain("https://api.crossref.org");
      expect(renderTemplateToString(renderSecretsSection(() => {}))).not.toContain("draft-api-key");
      expect(renderTemplateToString(renderMcpPolicySection(() => {}))).not.toContain("/tmp/import-dir");
    } finally {
      unregisterRoute();
    }
  });

  test("hasActiveModalOverlay unifies overlay detection and blocks non-modifier shortcuts", () => {
    const reg = createActionRegistry();
    let jRuns = 0;
    reg.register({
      id: "list.next",
      title: () => "Next",
      category: "paper",
      shortcut: { key: "j" },
      run: () => {
        jRuns += 1;
      },
    });
    const jKey = {
      key: "j",
      metaKey: false,
      ctrlKey: false,
      shiftKey: false,
      altKey: false,
      target: null,
      preventDefault: () => {},
    } as unknown as KeyboardEvent;

    expect(hasActiveModalOverlay()).toBe(false);
    expect(reg.handleKeyDown(jKey, "mac", hasActiveModalOverlay())).toBe(true);
    expect(jRuns).toBe(1);

    // Every modal/drawer/confirm source flips hasActiveModalOverlay() to true and blocks `j`.
    const toggles: Array<[string, () => void, () => void]> = [
      [
        "app.cmdkOpen",
        () => appStore.update((s) => ({ ...s, cmdkOpen: true })),
        () => appStore.update((s) => ({ ...s, cmdkOpen: false })),
      ],
      [
        "app.detailDrawerOpen",
        () => appStore.update((s) => ({ ...s, detailDrawerOpen: true })),
        () => appStore.update((s) => ({ ...s, detailDrawerOpen: false })),
      ],
      [
        "library.orgDialog",
        () => openFolderCreateDialog(),
        () => closeLibraryOrgDialog(),
      ],
      [
        "import.candidatesDialog",
        () => openCandidatesDialog("paper-1"),
        () => closeCandidatesDialog(),
      ],
      [
        "library.mergeDialog",
        () => openMergeDialog("paper-1", "paper-2"),
        () => closeMergeDialog(),
      ],
      [
        "cite.exportDialog",
        () => exportStore.update((s) => ({ ...s, open: true })),
        () => exportStore.update((s) => ({ ...s, open: false })),
      ],
      [
        "graph.expandDialog",
        () => graphStore.update((s) => ({ ...s, expand: { ...s.expand, open: true } })),
        () => graphStore.update((s) => ({ ...s, expand: { ...s.expand, open: false } })),
      ],
      [
        "card.batchModal",
        () => extractionStore.update((s) => ({ ...s, batchModal: { ...s.batchModal, open: true } })),
        () => extractionStore.update((s) => ({ ...s, batchModal: { ...s.batchModal, open: false } })),
      ],
      [
        "settings.storageRebuildConfirm",
        () => {
          const tpl = renderStorageSection(() => {});
          findButtonClickByLabel(tpl, "Rebuild All Derived Data")?.({} as MouseEvent);
        },
        () => runRouteLeaveResets("settings"),
      ],
      [
        "settings.secretClearConfirm",
        () => {
          settingsStore.update((s) => ({
            ...s,
            secrets: [{ slot: "llm_api_key", service: "llm", backend: "keychain", status: "configured" }],
          }));
          const tpl = renderSecretsSection(() => {});
          findButtonClickByLabel(tpl, "Clear")?.({} as MouseEvent);
        },
        () => runRouteLeaveResets("settings"),
      ],
    ];

    for (const [label, open, close] of toggles) {
      open();
      expect(hasActiveModalOverlay(), label).toBe(true);
      expect(reg.handleKeyDown(jKey, "mac", hasActiveModalOverlay()), label).toBe(false);
      close();
      expect(hasActiveModalOverlay(), `${label} closed`).toBe(false);
    }

    expect(jRuns).toBe(1);
    expect(reg.handleKeyDown(jKey, "mac", hasActiveModalOverlay())).toBe(true);
    expect(jRuns).toBe(2);
  });
});

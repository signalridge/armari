import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { nothing, type TemplateResult } from "lit-html";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient, PaperSummaryView, SyncConflictView, SyncRemoteView } from "../../../api/ops.gen";
import { appStore } from "../../../shell/app";
import { libraryStore } from "../../library/state/library";
import { settingsStore } from "../state/settings";
import {
  downloadRemoteAttachment,
  handleSyncJobDomainEvent,
  loadMoreSyncConflicts,
  loadSyncStatus,
  resetSyncState,
  SYNC_CONFLICT_PAGE_SIZE,
  syncStore,
} from "../state/sync";
import { setActiveCatalogLocale } from "../../../i18n/localeState";
import { renderLibraryView } from "../../library/view/LibraryView";
import {
  isSyncDeleteConfirmOpen,
  renderSyncSection,
  resetSyncSectionDrafts,
} from "./SettingsSyncSection";
import { renderSettingsView } from "./SettingsView";
import { renderStatusBar } from "../../../shell/StatusBar";

interface CapturedButton {
  label: string;
  attrs: string;
  disabled: boolean;
  onClick: (ev: MouseEvent) => void;
}

interface CapturedInput {
  attrs: string;
  ariaLabel: string;
  onInput: (ev: Event) => void;
}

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

function collectButtons(tpl: unknown, out: CapturedButton[] = []): CapturedButton[] {
  if (tpl == null || typeof tpl !== "object") return out;
  if (Array.isArray(tpl)) {
    for (const item of tpl) collectButtons(item, out);
    return out;
  }
  const maybe = tpl as Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };
  if (!Array.isArray(maybe.strings) || !Array.isArray(maybe.values)) return out;

  const joined = maybe.strings.join(" ");
  if (joined.includes("<button") && joined.includes("@click=")) {
    const clickIdx = maybe.strings.findIndex((s) => s.includes("@click="));
    const disabledIdx = maybe.strings.findIndex((s) => s.includes("?disabled="));
    const handler = clickIdx >= 0 ? maybe.values[clickIdx] : undefined;
    const disabledVal = disabledIdx >= 0 ? Boolean(maybe.values[disabledIdx]) : false;
    if (typeof handler === "function") {
      out.push({
        label: renderTemplateToText(tpl).trim(),
        attrs: joined,
        disabled: disabledVal,
        onClick: handler as (ev: MouseEvent) => void,
      });
    }
  }
  for (const v of maybe.values) {
    collectButtons(v, out);
  }
  return out;
}

function collectInputs(tpl: unknown, out: CapturedInput[] = []): CapturedInput[] {
  if (tpl == null || typeof tpl !== "object") return out;
  if (Array.isArray(tpl)) {
    for (const item of tpl) collectInputs(item, out);
    return out;
  }
  const maybe = tpl as Partial<TemplateResult> & { strings?: readonly string[]; values?: unknown[] };
  if (!Array.isArray(maybe.strings) || !Array.isArray(maybe.values)) return out;

  const joined = maybe.strings.join(" ");
  if (joined.includes("<input") && joined.includes("@input=")) {
    const inputIdx = maybe.strings.findIndex((s) => s.includes("@input="));
    const ariaIdx = maybe.strings.findIndex((s) => s.includes("aria-label="));
    const handler = inputIdx >= 0 ? maybe.values[inputIdx] : undefined;
    const ariaLabel = ariaIdx >= 0 ? String(maybe.values[ariaIdx] ?? "") : "";
    if (typeof handler === "function") {
      out.push({
        attrs: joined,
        ariaLabel,
        onInput: handler as (ev: Event) => void,
      });
    }
  }
  for (const v of maybe.values) {
    collectInputs(v, out);
  }
  return out;
}

function sampleRemote(overrides: Partial<SyncRemoteView> = {}): SyncRemoteView {
  return {
    id: "rem-1",
    kind: "git",
    name: "huggingface.co/datasets/alice/lib",
    url: "https://huggingface.co/datasets/alice/lib",
    branch: "main",
    enabled: true,
    revision: 1,
    visibility: "private",
    isHuggingFace: true,
    onDemandPdf: false,
    includePrivate: false,
    convertLinkedToManaged: false,
    allowPublicMetadataOnly: false,
    confirmedNotPublic: false,
    autoSyncIntervalMinutes: 0,
    tokenStatus: "configured",
    createdAt: 1700000000000,
    ...overrides,
  };
}

function sampleConflict(overrides: Partial<SyncConflictView> = {}): SyncConflictView {
  return {
    id: 42,
    remoteId: "rem-1",
    entity: "paper",
    entityId: "p-1",
    entityTitle: "Attention Is All You Need",
    field: "title",
    kept: '"Attention Is All You Need (Local)"',
    discarded: '"Attention Is All You Need (Remote)"',
    discardedFrom: "laptop-b",
    createdAt: 1700000500000,
    ...overrides,
  };
}

function sampleRemotePaper(): PaperSummaryView {
  return {
    id: "paper-remote-1",
    seq: 1,
    revision: 1,
    status: "ok",
    type: "article",
    title: "Remote PDF Paper",
    venue: "NeurIPS",
    venueShort: "NeurIPS",
    rating: 0,
    flagged: false,
    private: false,
    readStatus: "unread",
    addedAt: 1700000000000,
    updatedAt: 1700000000000,
    creators: [{ family: "Vaswani", given: "Ashish", role: "author" }],
    tags: [],
    collections: [],
    hasPdf: true,
    mainFile: {
      id: "att-remote-1",
      role: "main",
      linkMode: "managed",
      contentType: "application/pdf",
      sha256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      size: 123456,
      state: "remote",
      addedAt: 1700000000000,
    },
  };
}

describe("SettingsSyncSection & remote_sync flag gating", () => {
  const initialApp = appStore.get();
  const initialSettings = settingsStore.get();
  const initialLibrary = libraryStore.get();

  beforeEach(() => {
    appStore.set({ ...initialApp, toasts: [] });
  });

  afterEach(() => {
    resetOpClient();
    resetSyncState();
    resetSyncSectionDrafts();
    appStore.set({ ...initialApp, toasts: [] });
    settingsStore.set(initialSettings);
    libraryStore.set(initialLibrary);
    setActiveCatalogLocale("en");
  });

  function setRemoteSyncFlag(enabled: boolean): void {
    appStore.update((s) => ({
      ...s,
      capabilities: {
        ...s.capabilities,
        remoteSync: enabled,
      },
    }));
  }

  test("flag OFF: hides Sync nav/section/status bar, never calls sync.get or probes git, hides cloud download", async () => {
    setActiveCatalogLocale("en");
    setRemoteSyncFlag(false);
    settingsStore.update((s) => ({ ...s, loading: false, configItems: { "ui.theme": "light" } }));

    let syncGetCalls = 0;
    let syncDownloadCalls = 0;
    setOpClientForTests({
      sync: {
        get: async () => {
          syncGetCalls++;
          return { remotes: [], conflicts: [], unresolvedConflicts: 0 };
        },
        download: async () => {
          syncDownloadCalls++;
          return { attachmentIds: [], downloaded: 0, skipped: 0, failed: 0 };
        },
      },
    } as unknown as OpClient);

    await loadSyncStatus({ probeTools: true });
    expect(syncGetCalls).toBe(0);
    expect(syncStore.get().tools).toBeNull();

    expect(renderSyncSection()).toBe(nothing);

    const settingsText = renderTemplateToText(
      renderSettingsView({ name: "settings", section: "sync" }, []),
    );
    expect(settingsText).not.toContain("settings-sync-section");
    expect(settingsText).not.toContain("title=Sync");

    const statusBarText = renderTemplateToText(renderStatusBar({ name: "library" }));
    expect(statusBarText).not.toContain("statusbar-sync");

    libraryStore.update((s) => ({
      ...s,
      items: [sampleRemotePaper()],
      allTotal: 1,
      viewMode: "list",
    }));
    const libText = renderTemplateToText(renderLibraryView());
    expect(libText).not.toContain("remote-attachment-download");
    expect(await downloadRemoteAttachment("att-remote-1", "paper-remote-1")).toBe(false);
    expect(syncDownloadCalls).toBe(0);
  });

  test("flag ON (empty): renders Sync nav item, empty remotes state, status bar, and probes tools only when requested", async () => {
    setActiveCatalogLocale("en");
    setRemoteSyncFlag(true);
    settingsStore.update((s) => ({ ...s, loading: false, configItems: { "ui.theme": "light" } }));

    const receivedInputs: Array<{ probeTools?: boolean }> = [];
    setOpClientForTests({
      sync: {
        get: async (input: { probeTools?: boolean }) => {
          receivedInputs.push(input);
          return {
            remotes: [],
            conflicts: [],
            unresolvedConflicts: 0,
            storage: {
              paperCount: 0,
              noteCount: 0,
              fileCount: 0,
              usedBytes: 0,
              nearFileLimit: false,
            },
            tools: input.probeTools
              ? {
                  gitAvailable: true,
                  gitVersion: "git version 2.47.0",
                  lfsAvailable: true,
                  lfsVersion: "git-lfs/3.6.0",
                }
              : undefined,
          };
        },
      },
    } as unknown as OpClient);

    await loadSyncStatus({ probeTools: false });
    expect(receivedInputs).toEqual([{}]);
    expect(syncStore.get().tools).toBeNull();

    await loadSyncStatus({ probeTools: true });
    expect(receivedInputs).toEqual([{}, { probeTools: true }]);
    expect(syncStore.get().tools?.gitAvailable).toBe(true);

    const viewText = renderTemplateToText(
      renderSettingsView({ name: "settings", section: "sync" }, []),
    );
    expect(viewText).toContain("settings-sync-section");
    expect(viewText).toContain("title=Sync");
    expect(viewText).toContain("data-icon=cloud");
    expect(viewText).toContain("No sync remotes configured");
    expect(viewText).toContain("Never synced");
    expect(viewText).toContain("No unresolved sync conflicts.");
    expect(viewText).toContain("git version 2.47.0");

    const statusBarText = renderTemplateToText(renderStatusBar({ name: "library" }));
    expect(statusBarText).toContain("statusbar-sync");
    expect(statusBarText).toContain("Sync");
  });

  test("flag ON (conflicts): renders conflict details and resolves via sync-conflict.resolve", async () => {
    setActiveCatalogLocale("en");
    setRemoteSyncFlag(true);

    const resolvedCalls: Array<{ id: number; choice: string }> = [];
    setOpClientForTests({
      syncConflict: {
        resolve: async (input: { id: number; choice: string }) => {
          resolvedCalls.push(input);
          return { id: input.id, choice: input.choice, resolved: true };
        },
      },
      sync: {
        get: async () => ({
          remotes: [sampleRemote()],
          conflicts: [],
          unresolvedConflicts: 0,
        }),
      },
      paper: {
        list: async () => ({ data: [], total: 0 }),
        counts: async () => ({ all: 0, recent: 0, flagged: 0, unread: 0, needsReview: 0, mcpAdded: 0, trash: 0 }),
      },
      collection: { list: async () => ({ collections: [] }) },
      tag: { list: async () => ({ tags: [] }) },
      smartFilter: { list: async () => ({ smartFilters: [] }) },
    } as unknown as OpClient);

    syncStore.update((s) => ({
      ...s,
      loaded: true,
      remotes: [sampleRemote()],
      conflicts: [sampleConflict()],
      unresolvedConflicts: 1,
    }));

    const tpl = renderSyncSection();
    const text = renderTemplateToText(tpl);
    expect(text).toContain("Attention Is All You Need");
    expect(text).toContain("Field: title");
    expect(text).toContain("From laptop-b");
    expect(text).toContain("Attention Is All You Need (Local)");
    expect(text).toContain("Attention Is All You Need (Remote)");

    const statusBarText = renderTemplateToText(renderStatusBar({ name: "library" }));
    expect(statusBarText).toContain("1 sync conflict");

    const buttons = collectButtons(tpl);
    const restoreBtn = buttons.find((b) => b.label.includes("Restore Discarded"));
    expect(restoreBtn).toBeDefined();
    restoreBtn!.onClick({ stopPropagation() {} } as unknown as MouseEvent);
    await new Promise((r) => setTimeout(r, 15));
    expect(resolvedCalls).toEqual([{ id: 42, choice: "discarded" }]);
  });

  test("flag ON (in-progress): renders active job progress bar and status bar indicator", () => {
    setActiveCatalogLocale("en");
    setRemoteSyncFlag(true);
    syncStore.update((s) => ({
      ...s,
      loaded: true,
      remotes: [sampleRemote()],
      activeJob: {
        jobId: "job-sync-1",
        status: "running",
        progress: { current: 2, total: 5, message: "Uploading PDFs" },
        createdAt: 1700000000000,
      },
    }));

    const text = renderTemplateToText(renderSyncSection());
    expect(text).toContain("Sync in progress");
    expect(text).toContain("2 / 5");
    expect(text).toContain("Uploading PDFs");
    expect(text).toContain('role="progressbar"');
    expect(text).toContain('aria-valuenow=40');

    const statusBarText = renderTemplateToText(renderStatusBar({ name: "library" }));
    expect(statusBarText).toContain("Syncing…");
  });

  test("flag ON (git missing & WebDAV no-history & public repo warning): renders warnings cleanly", () => {
    setActiveCatalogLocale("en");
    setRemoteSyncFlag(true);
    syncStore.update((s) => ({
      ...s,
      loaded: true,
      tools: { gitAvailable: false, lfsAvailable: false },
      remotes: [
        sampleRemote({
          id: "rem-dav",
          kind: "webdav",
          name: "dav.example.com/armari",
          url: "https://dav.example.com/armari",
          isHuggingFace: false,
          visibility: "private",
        }),
        sampleRemote({
          id: "rem-pub",
          kind: "git",
          name: "github.com/alice/public-lib",
          url: "https://github.com/alice/public-lib.git",
          isHuggingFace: false,
          visibility: "public",
        }),
      ],
    }));

    const text = renderTemplateToText(renderSyncSection());
    expect(text).toContain("Git and Git LFS are required");
    expect(text).toContain("WebDAV has no version history");
    expect(text).toContain("This repository is public. Pushing PDFs is blocked");

    const statusBarText = renderTemplateToText(renderStatusBar({ name: "library" }));
    expect(statusBarText).toContain("Sync: Git missing");
  });

  test("flag ON: cloud icon on remote attachment in item list clicks through to sync.download", async () => {
    setActiveCatalogLocale("en");
    setRemoteSyncFlag(true);

    const downloadCalls: Array<{ attachmentId?: string }> = [];
    setOpClientForTests({
      sync: {
        download: async (input: { attachmentId?: string }) => {
          downloadCalls.push(input);
          return { attachmentIds: [input.attachmentId ?? ""], downloaded: 1, skipped: 0, failed: 0 };
        },
      },
      paper: {
        list: async () => ({ data: [], total: 0 }),
        get: async () => ({
          ...sampleRemotePaper(),
          abstract: "",
          attachments: [],
          notes: [],
          hasFulltext: false,
        }),
        counts: async () => ({ all: 0, recent: 0, flagged: 0, unread: 0, needsReview: 0, mcpAdded: 0, trash: 0 }),
      },
      collection: { list: async () => ({ collections: [] }) },
      tag: { list: async () => ({ tags: [] }) },
      smartFilter: { list: async () => ({ smartFilters: [] }) },
    } as unknown as OpClient);

    libraryStore.update((s) => ({
      ...s,
      items: [sampleRemotePaper()],
      allTotal: 1,
      viewMode: "list",
    }));

    const tpl = renderLibraryView();
    const text = renderTemplateToText(tpl);
    expect(text).toContain("remote-attachment-download");
    expect(text).toContain('data-icon=cloud');

    const buttons = collectButtons(tpl);
    const cloudBtn = buttons.find((b) => b.attrs.includes("remote-attachment-download"));
    expect(cloudBtn).toBeDefined();
    let stopped = false;
    cloudBtn!.onClick({
      stopPropagation() {
        stopped = true;
      },
    } as unknown as MouseEvent);
    await new Promise((r) => setTimeout(r, 15));
    expect(stopped).toBe(true);
    expect(downloadCalls).toEqual([{ attachmentId: "att-remote-1" }]);
  });

  test("loadSyncStatus omits conflicts by default, loads bounded pages, and truncates long previews", async () => {
    setActiveCatalogLocale("en");
    setRemoteSyncFlag(true);

    const getInputs: Array<Record<string, unknown>> = [];
    const listInputs: Array<Record<string, unknown>> = [];
    setOpClientForTests({
      sync: {
        get: async (input: Record<string, unknown>) => {
          getInputs.push(input);
          if (input.includeConflicts) {
            return {
              remotes: [sampleRemote()],
              conflicts: [sampleConflict({ id: 1 })],
              unresolvedConflicts: 2,
              hasMoreConflicts: true,
              nextConflictCursor: "1",
            };
          }
          return {
            remotes: [sampleRemote()],
            conflicts: [],
            unresolvedConflicts: 2,
            hasMoreConflicts: true,
          };
        },
      },
      syncConflict: {
        list: async (input: Record<string, unknown>) => {
          listInputs.push(input);
          return {
            items: [
              sampleConflict({
                id: 2,
                kept: `"${"K".repeat(400)}"`,
                discarded: `"${"D".repeat(400)}"`,
              }),
            ],
            total: 2,
            hasMore: false,
            nextCursor: "",
          };
        },
      },
    } as unknown as OpClient);

    // Background/status-bar poll does not request conflict payloads.
    await loadSyncStatus({ probeTools: false });
    expect(getInputs).toEqual([{}]);
    expect(syncStore.get().unresolvedConflicts).toBe(2);
    expect(syncStore.get().conflicts).toHaveLength(0);

    // Sync settings page requests bounded conflict page.
    await loadSyncStatus({ probeTools: false, includeConflicts: true });
    expect(getInputs[1]).toEqual({
      includeConflicts: true,
      conflictLimit: SYNC_CONFLICT_PAGE_SIZE,
    });
    expect(syncStore.get().conflicts).toHaveLength(1);
    expect(syncStore.get().hasMoreConflicts).toBe(true);

    const page1Tpl = renderSyncSection();
    expect(renderTemplateToText(page1Tpl)).toContain("Load more (1 / 2)");

    // Load page 2 via sync-conflict.list cursor.
    await loadMoreSyncConflicts();
    expect(listInputs).toEqual([{ cursor: "1", limit: SYNC_CONFLICT_PAGE_SIZE }]);
    expect(syncStore.get().conflicts).toHaveLength(2);
    expect(syncStore.get().hasMoreConflicts).toBe(false);

    // Long conflict preview is truncated to 240 chars + ellipsis in rendered text.
    const page2Text = renderTemplateToText(renderSyncSection());
    expect(page2Text).toContain(`${"K".repeat(240)}…`);
    expect(page2Text).not.toContain(`>${"K".repeat(400)}<`);
  });

  test("disabling remote_sync clears open delete confirmation state", () => {
    setActiveCatalogLocale("en");
    setRemoteSyncFlag(true);
    syncStore.update((s) => ({
      ...s,
      loaded: true,
      remotes: [sampleRemote()],
    }));

    const tpl = renderSyncSection();
    const removeBtn = collectButtons(tpl).find((b) => b.label.includes("Remove"));
    expect(removeBtn).toBeDefined();
    removeBtn!.onClick({} as MouseEvent);
    expect(isSyncDeleteConfirmOpen()).toBe(true);

    // Flipping capability off hides the delete confirm gate immediately even before reset.
    setRemoteSyncFlag(false);
    expect(isSyncDeleteConfirmOpen()).toBe(false);
    expect(renderSyncSection()).toBe(nothing);

    resetSyncSectionDrafts();
    setRemoteSyncFlag(true);
    expect(isSyncDeleteConfirmOpen()).toBe(false);
  });

  test("unchecked Hugging Face remote shows Not checked badge and no false self-hosted warning", () => {
    setActiveCatalogLocale("en");
    setRemoteSyncFlag(true);
    syncStore.update((s) => ({
      ...s,
      loaded: true,
      remotes: [
        sampleRemote({
          id: "rem-hf",
          url: "https://huggingface.co/datasets/alice/lib",
          isHuggingFace: true,
          visibility: "unchecked",
          confirmedNotPublic: false,
        }),
      ],
    }));

    const textBefore = renderTemplateToText(renderSyncSection());
    expect(textBefore).toContain("Not checked");
    expect(textBefore).not.toContain("Confirm this repository is not public before syncing");

    // Only after sync-remote.check reports requiresConfirmation=true does the self-hosted warning appear.
    syncStore.update((s) => ({
      ...s,
      visibilityByRemoteId: {
        "rem-hf": {
          url: "https://git.internal.example/alice/lib.git",
          visibility: "unknown",
          isHuggingFace: false,
          requiresConfirmation: true,
          publicPdfBlocked: false,
        },
      },
    }));
    const textAfter = renderTemplateToText(renderSyncSection());
    expect(textAfter).toContain("Confirm this repository is not public before syncing");
  });

  test("per-remote Sync Now disabled while activeJob runs, and Add Remote shows inline host approval", () => {
    setActiveCatalogLocale("en");
    setRemoteSyncFlag(true);
    settingsStore.update((s) => ({
      ...s,
      loading: false,
      approvals: [],
      privacy: {
        defaultNetworkMode: "online",
        effectiveMode: "online",
        features: {
          scrapeIdentifier: false,
          scrapeTitle: false,
          downloadPdf: false,
          layoutParse: false,
          embedding: false,
          extract: false,
          updateCheck: false,
        },
      },
    }));
    syncStore.update((s) => ({
      ...s,
      loaded: true,
      remotes: [sampleRemote({ id: "rem-1", enabled: true })],
      activeJob: {
        jobId: "job-1",
        status: "running",
        createdAt: 1700000000000,
      },
    }));

    const tpl = renderSyncSection();
    // Top-level button shows "Syncing…" (disabled) while per-remote button shows "Sync Now" (also disabled).
    const syncActionBtns = collectButtons(tpl).filter(
      (b) => b.label.includes("Sync Now") || b.label.includes("Syncing…"),
    );
    expect(syncActionBtns.length).toBeGreaterThanOrEqual(2);
    for (const btn of syncActionBtns) {
      expect(btn.disabled).toBe(true);
    }

    // Enter an unapproved HTTPS Git URL into the Add Remote form.
    const urlInput = collectInputs(tpl).find((i) => i.ariaLabel === "Remote URL");
    expect(urlInput).toBeDefined();
    urlInput!.onInput({
      target: { value: "https://github.com/alice/private-lib.git" },
    } as unknown as Event);

    const updatedTpl = renderSyncSection();
    const updatedText = renderTemplateToText(updatedTpl);
    expect(updatedText).toContain("sync-form-approval-banner");
    const checkBtn = collectButtons(updatedTpl).find((b) => b.label.includes("Check Visibility"));
    expect(checkBtn).toBeDefined();
    expect(checkBtn!.disabled).toBe(true);
  });

  test("sync.download rejection shows danger toast and clears downloading state", async () => {
    setActiveCatalogLocale("en");
    setRemoteSyncFlag(true);
    setOpClientForTests({
      sync: {
        download: async () => {
          throw new Error("remote unreachable");
        },
      },
    } as unknown as OpClient);

    const ok = await downloadRemoteAttachment("att-fail-1", "paper-1");
    expect(ok).toBe(false);
    expect(syncStore.get().downloadingAttachmentIds["att-fail-1"]).toBeUndefined();
    const dangerToast = appStore.get().toasts.find((t) => t.tone === "danger");
    expect(dangerToast).toBeDefined();
    expect(dangerToast!.message).toContain("remote unreachable");
  });

  test("DomainJob events never re-probe git/git-lfs while Sync page is open; Refresh does", async () => {
    setActiveCatalogLocale("en");
    setRemoteSyncFlag(true);

    const receivedInputs: Array<{ probeTools?: boolean; includeConflicts?: boolean }> = [];
    setOpClientForTests({
      sync: {
        get: async (input: { probeTools?: boolean; includeConflicts?: boolean }) => {
          receivedInputs.push(input);
          return {
            remotes: [sampleRemote()],
            conflicts: [],
            unresolvedConflicts: 0,
            tools: input.probeTools
              ? {
                  gitAvailable: true,
                  gitVersion: "git version 2.47.0",
                  lfsAvailable: true,
                  lfsVersion: "git-lfs/3.6.0",
                }
              : undefined,
          };
        },
      },
    } as unknown as OpClient);

    // 1. Page open probes tools once.
    await loadSyncStatus({ probeTools: true, includeConflicts: true });
    expect(receivedInputs).toHaveLength(1);
    expect(receivedInputs[0]?.probeTools).toBe(true);
    expect(syncStore.get().tools?.gitAvailable).toBe(true);

    // 2. Unrelated DomainJob events while Sync page is open MUST NOT re-probe tools.
    await handleSyncJobDomainEvent(true);
    await handleSyncJobDomainEvent(true);
    await handleSyncJobDomainEvent(false);
    expect(receivedInputs).toHaveLength(4);
    expect(receivedInputs[1]?.probeTools).toBeUndefined();
    expect(receivedInputs[1]?.includeConflicts).toBe(true);
    expect(receivedInputs[2]?.probeTools).toBeUndefined();
    expect(receivedInputs[3]?.probeTools).toBeUndefined();
    expect(receivedInputs[3]?.includeConflicts).toBeUndefined();
    // Cached tools from page open remain preserved.
    expect(syncStore.get().tools?.gitVersion).toBe("git version 2.47.0");

    // 3. Explicit Refresh button re-probes tools.
    const tpl = renderSyncSection();
    const refreshBtn = collectButtons(tpl).find((b) => b.label.includes("Refresh"));
    expect(refreshBtn).toBeDefined();
    refreshBtn!.onClick({} as MouseEvent);
    await new Promise((r) => setTimeout(r, 15));
    expect(receivedInputs).toHaveLength(5);
    expect(receivedInputs[4]?.probeTools).toBe(true);
  });
});

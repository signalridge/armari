import { pickDirectoryHost, pickLocalFilesHost, showQuickPasteHost } from "../api/host";
import {
  appStore,
  closeCmdk,
  closeDetailDrawer,
  closeImportDialog,
  closeMobileSidebar,
  closeNoticesDialog,
  closeQuickPasteModal,
  navigate,
  openCmdk,
  openDetailDrawer,
  openImportDialog,
  openQuickPasteModal,
  openReader,
  router,
  setAppearance,
  showToast,
  toggleSidebar,
} from "../shell/app";
import { closeCandidatesDialog, getCandidatesPaperId } from "../features/import";
import { closeGraphExpandPanel, graphStore } from "../features/graph/state";
import { closeBatchExtractDialog, extractionStore } from "../features/card/state";
import {
  batchUpdatePaperAttributes,
  buildAgentContextMarkdown,
  copyBibtexForPaper,
  extendSelection,
  libraryStore,
  loadPaperDetail,
  moveSelection,
  selectAllVisiblePapers,
  setDetailTab,
  setSearchQuery,
} from "../features/library/state";
import {
  resetQuickPasteState,
  searchQuickPaste,
  closeExportDialog,
  exportStore,
} from "../features/cite/state";
import { applySettingsChanges, settingsStore } from "../features/settings/state";
import { closeTopmostModalOverlay, hasActiveModalOverlay } from "../ui/overlay";
import { isEditableTarget, isImeComposing, type ActionRegistry } from "../ui/keyboard";
import { useMessages } from "../i18n/i18n";
import { copyToClipboard } from "../ui/platform";
import { focusCmdkInput, resetCmdkState } from "../shell/CommandPalette";
import {
  closeLibraryOrgDialog,
  closeMergeDialog,
  getLibraryOrgDialog,
  getMergeDialogTarget,
  requestSoftDeletePapersConfirm,
  startPaperMetadataEdit,
} from "../features/library";
import { focusQuickPasteInput } from "../features/cite";
import {
  closeSecretClearConfirm,
  closeStorageRebuildConfirm,
  isSecretClearConfirmOpen,
  isStorageRebuildConfirmOpen,
  closeSyncDeleteConfirm,
  isSyncDeleteConfirmOpen,
} from "../features/settings";



export function handleAppWindowKeyDown(
  e: KeyboardEvent,
  actions: Pick<ActionRegistry, "handleKeyDown">,
  quickLookFallback: (e: KeyboardEvent) => void,
): void {
  if (router.current().name === "quick-paste") return;
  if (e.defaultPrevented) return;
  const app = appStore.get();
  const hasOverlay = hasActiveModalOverlay();
  if (e.key === "Escape" && !isImeComposing(e) && !hasOverlay && isEditableTarget(e.target)) {
    (e.target as HTMLElement).blur?.();
    return;
  }
  if (actions.handleKeyDown(e, app.platform, hasOverlay)) return;
  // Space previews the selected paper even when the click left focus outside the list (body).
  if (!hasOverlay && router.current().name === "library") quickLookFallback(e);
}
export interface ActionBindingHandler {
  title?: () => string;
  subtitle?: () => string;
  when?: () => boolean;
  run: () => void | Promise<void>;
}

function getLibraryActionIds(): string[] {
  const lib = libraryStore.get();
  if (lib.multiSelectMode && lib.selectedPaperIds.length > 0) {
    return lib.selectedPaperIds;
  }
  return lib.selectedPaperId ? [lib.selectedPaperId] : [];
}

export function createActionHandlers(scheduleRender: () => void): Record<string, ActionBindingHandler> {
  return {
    "palette.toggle": {
      run: () => {
        if (appStore.get().cmdkOpen) {
          closeCmdk();
        } else {
          resetCmdkState();
          openCmdk();
          focusCmdkInput();
        }
      },
    },
    "cite.quickPaste": {
      run: async () => {
        if (await showQuickPasteHost()) {
          return;
        }
        if (appStore.get().quickPasteOpen) {
          closeQuickPasteModal();
          return;
        }
        resetQuickPasteState();
        openQuickPasteModal();
        focusQuickPasteInput();
        void searchQuickPaste("");
      },
    },
    "agent.copyContext": {
      title: () => {
        const m = useMessages().m;
        if (router.current().name === "settings") {
          return m.cmdkActionCopyAgentDefault();
        }
        const p = libraryStore.get().detailPaper;
        return p ? m.cmdkActionCopyAgent(p.citationKey || p.title) : m.cmdkActionCopyAgentDefault();
      },
      when: () => Boolean(libraryStore.get().detailPaper),
      run: async () => {
        const app = appStore.get();
        const lib = libraryStore.get();
        const paper = lib.detailPaper;
        if (!paper) return;
        const text = buildAgentContextMarkdown({
          paper,
          extraction: lib.detailExtraction,
          canExposePaths: app.canExposePaths,
        });
        if (!text) {
          showToast(useMessages().m.privateAgentBlocked(), "warn");
          return;
        }
        const copied = await copyToClipboard(text);
        const m = useMessages().m;
        showToast(copied ? m.filerefCopied() : m.quickPasteCopyFailed(), copied ? "ok" : "danger");
      },
    },
    "agent.mcpInfo": {
      run: () => navigate({ name: "settings", section: "mcp" }),
    },
    "cite.copyBibtex": {
      when: () => Boolean(libraryStore.get().detailPaper),
      run: async () => {
        const paper = libraryStore.get().detailPaper;
        if (!paper) return;
        await copyBibtexForPaper(paper, copyToClipboard, useMessages().m.filerefCopied());
      },
    },
    "file.import.files": {
      when: () => appStore.get().inMyGo,
      run: async () => {
        const paths = await pickLocalFilesHost();
        if (paths.length > 0) {
          openImportDialog(paths);
        }
      },
    },
    "file.import.folder": {
      when: () => appStore.get().inMyGo,
      run: async () => {
        const dir = await pickDirectoryHost(useMessages().m.menuImportFolder());
        if (dir) {
          openImportDialog([dir]);
        }
      },
    },
    "file.import.zotero": {
      run: () => openImportDialog([], "zotero"),
    },
    "import.open": {
      run: () => openImportDialog(),
    },
    "settings.open": {
      run: () => navigate({ name: "settings", section: "general" }),
    },
    "sidebar.toggle": {
      title: () =>
        appStore.get().sidebarCollapsed
          ? useMessages().m.navExpandRail()
          : useMessages().m.navCollapseRail(),
      run: () => toggleSidebar(),
    },
    "theme.cycle": {
      run: () => {
        const order = ["system", "light", "dark"] as const;
        const cur = appStore.get().appearance;
        const next = order[(order.indexOf(cur) + 1) % order.length] ?? "system";
        setAppearance(next);
        if (settingsStore.get().configRevision) {
          void applySettingsChanges({ "ui.theme": next });
        }
      },
    },
    "library.next": {
      when: () => router.current().name === "library",
      run: () => moveSelection(1),
    },
    "library.prev": {
      when: () => router.current().name === "library",
      run: () => moveSelection(-1),
    },
    "library.openReader": {
      when: () => router.current().name === "library" && Boolean(libraryStore.get().selectedPaperId),
      run: () => {
        const lib = libraryStore.get();
        if (!lib.selectedPaperId) return;
        const mainAtt =
          lib.detailPaper?.attachments?.find((a) => a.role === "main")?.id ??
          lib.detailPaper?.attachments?.[0]?.id;
        const matchedPaperHit = lib.query.trim()
          ? lib.searchHits.find((h) => h.paperId === lib.selectedPaperId)
          : undefined;
        const matchedLocator = matchedPaperHit?.snippets?.[0]?.locator ?? null;
        const jumpAttId = matchedLocator?.attachmentId || mainAtt;
        openReader(lib.selectedPaperId, jumpAttId, matchedLocator?.page, matchedLocator);
      },
    },
    "library.extendNext": {
      when: () => router.current().name === "library",
      run: () => extendSelection(1),
    },
    "library.extendPrev": {
      when: () => router.current().name === "library",
      run: () => extendSelection(-1),
    },
    "library.selectAll": {
      when: () => router.current().name === "library",
      run: () => selectAllVisiblePapers(),
    },
    "library.toggleFlag": {
      when: () => router.current().name === "library" && getLibraryActionIds().length > 0,
      run: async () => {
        const lib = libraryStore.get();
        const ids = getLibraryActionIds();
        if (ids.length === 0) return;
        const byId = new Map(lib.items.map((p) => [p.id, p]));
        const nextFlag = ids.some((id) => {
          if (lib.detailPaper?.id === id) return !lib.detailPaper.flagged;
          return !(byId.get(id)?.flagged ?? false);
        });
        await batchUpdatePaperAttributes(ids, { flagged: nextFlag });
      },
    },
    "library.editMetadata": {
      when: () => router.current().name === "library" && Boolean(libraryStore.get().selectedPaperId),
      run: async () => {
        const id = libraryStore.get().selectedPaperId;
        if (!id) return;
        openDetailDrawer();
        setDetailTab("info");
        if (libraryStore.get().detailPaper?.id !== id) {
          await loadPaperDetail(id);
        }
        const detail = libraryStore.get().detailPaper;
        if (detail && detail.id === id) {
          startPaperMetadataEdit(detail);
        }
      },
    },
    "library.moveToTrash": {
      when: () => {
        const lib = libraryStore.get();
        return (
          router.current().name === "library" &&
          !(lib.selection.kind === "bucket" && lib.selection.bucket === "trash") &&
          getLibraryActionIds().length > 0
        );
      },
      run: () => {
        const ids = getLibraryActionIds();
        if (ids.length > 0) {
          void requestSoftDeletePapersConfirm(ids);
        }
      },
    },
    "overlay.escape": {
      run: () => {
        if (closeTopmostModalOverlay()) {
          return;
        }
        if (isStorageRebuildConfirmOpen()) {
          closeStorageRebuildConfirm();
          scheduleRender();
          return;
        }
        if (isSecretClearConfirmOpen()) {
          closeSecretClearConfirm();
          scheduleRender();
          return;
        }
        if (isSyncDeleteConfirmOpen()) {
          closeSyncDeleteConfirm();
          scheduleRender();
          return;
        }
        const app = appStore.get();
        if (getMergeDialogTarget()) {
          closeMergeDialog();
          return;
        }
        const orgDlg = getLibraryOrgDialog();
        if (orgDlg) {
          if (!orgDlg.busy) closeLibraryOrgDialog();
          return;
        }
        if (graphStore.get().expand.open) {
          closeGraphExpandPanel();
          return;
        }
        if (extractionStore.get().batchModal.open) {
          closeBatchExtractDialog();
          return;
        }
        if (getCandidatesPaperId()) {
          closeCandidatesDialog();
          return;
        }
        if (app.quickPasteOpen) {
          closeQuickPasteModal();
          return;
        }
        if (app.cmdkOpen) {
          closeCmdk();
          return;
        }
        if (app.noticesOpen) {
          closeNoticesDialog();
          return;
        }
        if (exportStore.get().open) {
          closeExportDialog();
          return;
        }
        if (app.importOpen) {
          closeImportDialog();
          return;
        }
        if (app.detailDrawerOpen) {
          closeDetailDrawer();
          return;
        }
        if (app.mobileSidebarOpen) {
          closeMobileSidebar();
          return;
        }
        const curRoute = router.current().name;
        if (curRoute === "settings" || curRoute === "jobs") {
          navigate({ name: "library" });
          return;
        }
        if (libraryStore.get().query.trim()) {
          setSearchQuery("");
        }
      },
    },
  };
}

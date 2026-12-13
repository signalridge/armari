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
  buildAgentContextMarkdown,
  copyBibtexForPaper,
  libraryStore,
  moveSelection,
  setSearchQuery,
} from "../features/library/state";
import {
  resetQuickPasteState,
  searchQuickPaste,
  closeExportDialog,
  exportStore,
} from "../features/cite/state";
import { applySettingsChanges, settingsStore } from "../features/settings/state";
import { closeTopmostModalOverlay } from "../ui/overlay";
import { useMessages } from "../i18n/i18n";
import { copyToClipboard } from "../ui/platform";
import { focusCmdkInput, resetCmdkState } from "../shell/CommandPalette";
import {
  closeLibraryOrgDialog,
  closeMergeDialog,
  getLibraryOrgDialog,
  getMergeDialogTarget,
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



export interface ActionBindingHandler {
  title?: () => string;
  subtitle?: () => string;
  when?: () => boolean;
  run: () => void | Promise<void>;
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
        await copyToClipboard(text);
        showToast(useMessages().m.filerefCopied());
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
        const matchedPassage = lib.query.trim()
          ? lib.passageHits.find((h) => h.paperId === lib.selectedPaperId)
          : undefined;
        const matchedPaperHit =
          !matchedPassage && lib.query.trim()
            ? lib.searchHits.find((h) => h.paperId === lib.selectedPaperId)
            : undefined;
        const matchedLocator = matchedPassage?.locator ?? matchedPaperHit?.snippets?.[0]?.locator ?? null;
        const jumpAttId = matchedLocator?.attachmentId || mainAtt;
        openReader(lib.selectedPaperId, jumpAttId, matchedLocator?.page, matchedLocator);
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
        if (curRoute === "settings" || curRoute === "jobs" || curRoute === "reader") {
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

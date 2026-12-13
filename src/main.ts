import "./styles/layers.css";
import "./styles/tokens.css";
import "./styles/base.css";
import "./styles/primitives.css";
import "./styles/primitives-layout.css";
import "./styles/app-shell.css";
import "./styles/chrome-responsive.css";
import "./styles/sidebar-batch.css";
import "./styles/shell-chrome.css";
import "./styles/dialogs.css";
import "./styles/workspaces.css";
import { nothing, render } from "lit-html";
import { ACTION_TABLE, type ActionTableEntry } from "./api/actions.gen";
import { appStore, initAppShell, loadAppInfo, navigate, refreshLocaleState, router } from "./shell/app";
import { discoverStore, loadDiscoverSources } from "./features/discover/state";
import { graphStore, loadGraph } from "./features/graph/state";
import { extractionStore } from "./features/card/state";
import { jobsStore, loadJobs } from "./features/jobs/state";
import {
  libraryStore,
  loadLibrary,
  loadPaperDetail,
  ocrParseStore,
  refreshLibraryOnEvent,
} from "./features/library/state";
import {
  librariesStore,
  loadLibraries,
  registerBeforeLibrarySwitch,
  registerLibraryScopeReloader,
} from "./shell/libraries";
import {
  bumpLibraryScope,
  runLibraryScopedResets,
  runRouteLeaveResets,
} from "./shell/libraryScope";
import { bindDockBadge } from "./shell/dockBadge";
import {
  quickPasteStore,
  resetQuickPasteState,
  searchQuickPaste,
  exportStore,
} from "./features/cite/state";
import {
  loadModels,
  loadRemoteAuth,
  loadSettings,
  backupStore,
  parseDockerStore,
  citationTemplateStore,
  mcpPolicyStore,
  readConfiguredKeymap,
  settingsStore,
  handleSyncJobDomainEvent,
  loadSyncStatus,
  resetSyncState,
  syncStore,
} from "./features/settings/state";
import { createRenderScheduler } from "./ui/store";
import { loadSubscriptions, subscriptionsStore } from "./features/subscriptions/state";
import { createActionRegistry, type ActionDef } from "./ui/keyboard";
import { hasActiveModalOverlay } from "./ui/overlay";
import { useMessages } from "./i18n/i18n";
import { handleQuickLookFallbackKeydown, mergeDialogStore } from "./features/library";
import { candidatesDialogStore } from "./features/import";
import { focusQuickPasteInput } from "./features/cite";
import {
  flushAllPendingNoteSaves,
  refreshReaderOnPaperEvent,
} from "./features/reader";
import {
  resetSyncSectionDrafts,
} from "./features/settings";
import { renderShell } from "./shell/Shell";
import { loadWizardSetup, registerWizardCompletion, renderWizard, syncWizardFocus, wizardStore } from "./features/onboarding";
import { createActionHandlers } from "./app/actions";

// Test-only: the desktop shell adds ?armari_perf=<scenario> to the window URL solely when
// ARMARI_PERF_TRACE is set; without it nothing below loads.
const perfScenario = new URLSearchParams(window.location.search).get("armari_perf");
if (perfScenario) {
  void import("./app/perfProbe").then((m) => m.startPerfProbe(perfScenario));
}

const actionHandlers = createActionHandlers(() => scheduler.schedule());

const rootEl = document.getElementById("app");
if (!rootEl) {
  throw new Error("missing #app root element");
}

const actions = createActionRegistry();


function messageByKey(key: string): string {
  const m = useMessages().m as unknown as Record<string, (() => string) | undefined>;
  const fn = m[key];
  return typeof fn === "function" ? fn() : key;
}

function buildActionDef(entry: ActionTableEntry): ActionDef {
  const handler = actionHandlers[entry.id] ?? { run: () => {} };
  return {
    id: entry.id,
    title: handler.title ?? (() => messageByKey(entry.titleKey)),
    subtitle: entry.subtitleKey
      ? (handler.subtitle ?? (() => messageByKey(entry.subtitleKey!)))
      : handler.subtitle,
    category: entry.category,
    scope: entry.scope,
    hidden: !entry.inPalette,
    inShortcuts: entry.inShortcuts,
    requiresDesktopHost: entry.requiresDesktopHost,
    when: handler.when,
    run: handler.run,
  };
}

for (const entry of ACTION_TABLE) {
  actions.register(buildActionDef(entry));
}

function syncActionKeymap(): void {
  actions.applyKeymap(ACTION_TABLE, readConfiguredKeymap(), appStore.get().platform);
}

syncActionKeymap();

const scheduler = createRenderScheduler(() => {
  const wiz = wizardStore.get();
  if (wiz.open) {
    // First launch without a library: the wizard replaces the app, so nothing library-scoped renders.
    render(renderWizard(() => scheduler.schedule()), rootEl);
    syncWizardFocus(rootEl);
  } else if (wiz.checking) {
    render(nothing, rootEl);
  } else {
    render(renderShell(router.current(), actions.list(), () => scheduler.schedule()), rootEl);
  }
});

let lastRemoteSyncEnabled = Boolean(appStore.get().capabilities.remoteSync);
appStore.subscribe(() => {
  const curRemoteSync = Boolean(appStore.get().capabilities.remoteSync);
  if (lastRemoteSyncEnabled && !curRemoteSync) {
    // clear write-only token drafts, stuck delete overlay, and cached sync state
    // when remote_sync transitions from enabled to disabled at runtime.
    resetSyncSectionDrafts();
    resetSyncState();
  }
  lastRemoteSyncEnabled = curRemoteSync;
  syncActionKeymap();
  scheduler.schedule();
});
wizardStore.subscribe(() => scheduler.schedule());
libraryStore.subscribe(() => scheduler.schedule());
bindDockBadge(libraryStore);
jobsStore.subscribe(() => scheduler.schedule());
ocrParseStore.subscribe(() => scheduler.schedule());
quickPasteStore.subscribe(() => scheduler.schedule());
exportStore.subscribe(() => scheduler.schedule());
settingsStore.subscribe(() => {
  syncActionKeymap();
  scheduler.schedule();
});
mcpPolicyStore.subscribe(() => scheduler.schedule());
backupStore.subscribe(() => scheduler.schedule());
parseDockerStore.subscribe(() => scheduler.schedule());
citationTemplateStore.subscribe(() => scheduler.schedule());
librariesStore.subscribe(() => scheduler.schedule());
subscriptionsStore.subscribe(() => scheduler.schedule());
discoverStore.subscribe(() => scheduler.schedule());
graphStore.subscribe(() => scheduler.schedule());
extractionStore.subscribe(() => scheduler.schedule());
syncStore.subscribe(() => scheduler.schedule());
candidatesDialogStore.subscribe(() => scheduler.schedule());
mergeDialogStore.subscribe(() => scheduler.schedule());
router.subscribe((next, prev) => {
  if (next.name !== prev.name || (prev.name === "settings" && next.name === "settings" && next.section !== prev.section)) {
    runRouteLeaveResets(prev.name);
  }
  if (next.name === "subscriptions") {
    if (discoverStore.get().sources.length === 0) {
      void loadDiscoverSources();
    }
    void loadSubscriptions();
  } else if (next.name === "graph") {
    void loadGraph(next.paperId ?? null);
  } else if (next.name === "discover") {
    void loadDiscoverSources();
  } else if (next.name === "reader") {
    if (next.paperId && libraryStore.get().detailPaper?.id !== next.paperId) {
      void loadPaperDetail(next.paperId);
    }
  } else if (next.name === "jobs") {
    void loadJobs(true);
  } else if (next.name === "settings") {
    void loadSettings();
    if (next.section === "remote") {
      void loadRemoteAuth();
    } else if (next.section === "sync" && appStore.get().capabilities.remoteSync) {
      void loadSyncStatus({ probeTools: true, includeConflicts: true });
    }
  } else if (next.name === "quick-paste") {
    resetQuickPasteState();
    void searchQuickPaste("");
    focusQuickPasteInput();
  }
  scheduler.schedule();
});

window.addEventListener("keydown", (e) => {
  if (router.current().name === "quick-paste") return;
  const app = appStore.get();
  const hasOverlay = hasActiveModalOverlay();
  if (actions.handleKeyDown(e, app.platform, hasOverlay)) return;
  // Space previews the selected paper even when the click left focus outside the list (body).
  if (!hasOverlay && router.current().name === "library") handleQuickLookFallbackKeydown(e);
});

scheduler.schedule();

const isQuickPasteWindow = router.current().name === "quick-paste";

/**
 * After the desktop switches libraries every library-scoped store describes the wrong library:
 * clear the library view, leave routes that name an entity of the old library, and reload the rest.
 */
const reloadForLibrary = async (): Promise<void> => {
  bumpLibraryScope();
  await runLibraryScopedResets();
  const route = router.current();
  if (route.name === "reader") {
    navigate({ name: "library" });
  } else if (route.name === "graph" && route.paperId) {
    navigate({ name: "graph" });
  } else if (route.name === "subscriptions" && route.subscriptionId) {
    navigate({ name: "subscriptions" });
  }
  await Promise.all([
    loadAppInfo(),
    loadLibrary(true),
    loadJobs(true),
    loadSettings(),
    loadSubscriptions(),
    refreshLocaleState(),
  ]);
  const cur = router.current();
  if (cur.name === "graph") {
    // The old library's seed paper means nothing in the new one.
    void loadGraph(null);
  } else if (cur.name === "discover") {
    void loadDiscoverSources();
  } else if (cur.name === "settings" && cur.section === "remote") {
    void loadRemoteAuth();
  }
  if (appStore.get().capabilities.remoteSync) {
    const onSyncPage = cur.name === "settings" && cur.section === "sync";
    void loadSyncStatus({ probeTools: onSyncPage, includeConflicts: onSyncPage });
  }
};
registerBeforeLibrarySwitch(flushAllPendingNoteSaves);
registerLibraryScopeReloader(reloadForLibrary);
// The first-run wizard created the library: load it like a library switch does, plus the switcher list.
registerWizardCompletion(async () => {
  await reloadForLibrary();
  void loadLibraries();
});

// ui-lint fixture hook: only wired when the audit opens the UI with ?armari_ui_lint=1, never in normal use.
if (new URLSearchParams(window.location.search).has("armari_ui_lint")) {
  void import("./app/uiLintSeed").then((mod) => mod.installUiLintSeed());
}
// The wizard decision comes first so a first launch never requests anything from a library that does not exist yet.
const setupChecked: Promise<boolean> = isQuickPasteWindow
  ? Promise.resolve(false).then((v) => {
      wizardStore.update((w) => ({ ...w, checking: false }));
      return v;
    })
  : loadWizardSetup();
void setupChecked.then(() => initAppShell({
  onPaperDomainChanged: (ids) => {
    if (isQuickPasteWindow) {
      void searchQuickPaste(quickPasteStore.get().query);
      return;
    }
    void refreshLibraryOnEvent(ids);
    void refreshReaderOnPaperEvent(ids);
    if (router.current().name === "graph") {
      void loadGraph();
    }
  },
  onJobDomainChanged: () => {
    if (!isQuickPasteWindow) {
      void loadJobs(true);
      void loadSubscriptions();
      const cur = router.current();
      if (cur.name === "graph") {
        void loadGraph();
      } else if (cur.name === "settings" && cur.section === "parsers") {
        void loadModels();
      } else if (appStore.get().capabilities.remoteSync) {
        const onSyncPage = cur.name === "settings" && cur.section === "sync";
        void handleSyncJobDomainEvent(onSyncPage);
      }
    }
  },
  onConfigDomainChanged: () => {
    void Promise.all([loadAppInfo(), loadSettings(), refreshLocaleState()]).then(() => {
      if (appStore.get().capabilities.remoteSync) {
        const cur = router.current();
        const onSyncPage = cur.name === "settings" && cur.section === "sync";
        void loadSyncStatus({
          probeTools: onSyncPage && syncStore.get().tools === null,
          includeConflicts: onSyncPage,
        });
      }
    });
  },
  onResync: () => {
    if (isQuickPasteWindow) {
      void searchQuickPaste(quickPasteStore.get().query);
      return;
    }
    void Promise.all([
      loadAppInfo(),
      refreshLibraryOnEvent(),
      loadJobs(true),
      loadSettings(),
      loadSubscriptions(),
      refreshLocaleState(),
    ]).then(() => {
      if (appStore.get().capabilities.remoteSync) {
        const cur = router.current();
        const onSyncPage = cur.name === "settings" && cur.section === "sync";
        void loadSyncStatus({
          probeTools: onSyncPage && syncStore.get().tools === null,
          includeConflicts: onSyncPage,
        });
      }
    });
    if (router.current().name === "graph") {
      void loadGraph();
    }
  },
  onAction: (actionId) => {
    if (isQuickPasteWindow) return;
    void actions.run(actionId);
  },
  onQuickPasteShown: () => {
    if (router.current().name === "quick-paste") {
      resetQuickPasteState();
      void searchQuickPaste("");
      focusQuickPasteInput();
    }
  },
})).then(() => {
  if (router.current().name === "quick-paste") {
    resetQuickPasteState();
    void searchQuickPaste("");
    focusQuickPasteInput();
    return;
  }
  // Without a library the wizard is showing; its completion loads everything.
  if (wizardStore.get().open) return;
  void Promise.all([loadLibrary(true), loadJobs(true), loadSettings(), loadSubscriptions()]);
  void loadLibraries();
  const cur = router.current();
  if (cur.name === "graph") {
    void loadGraph(cur.paperId ?? null);
  } else if (cur.name === "discover") {
    void loadDiscoverSources();
  } else if (cur.name === "settings" && cur.section === "remote") {
    void loadRemoteAuth();
  } else if (cur.name === "settings" && cur.section === "sync" && appStore.get().capabilities.remoteSync) {
    void loadSyncStatus({ probeTools: true, includeConflicts: true });
  }
  if (appStore.get().capabilities.remoteSync && !(cur.name === "settings" && cur.section === "sync")) {
    void loadSyncStatus({ probeTools: false, includeConflicts: false });
  }
});


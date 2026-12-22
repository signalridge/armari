import { html, nothing, type TemplateResult } from "lit-html";
import {
  appStore,
  dismissToast,
  holdToast,
  isCompactDetailViewport,
  isNarrowSidebarViewport,
  loadAppInfo,
  navigate,
  openCmdk,
  toggleSidebar,
} from "./app";
import { libraryStore, setSearchQuery } from "../features/library/state";
import type { AppRoute } from "./router";
import { formatPaletteShortcut } from "./paletteShortcut";
import { badge } from "../ui/badge";
import { button, iconButton, toastHost } from "../ui/controls";
import { dialog } from "../ui/dialog";
import { icon } from "../ui/icons";
import type { ActionDef } from "../ui/keyboard";
import { useMessages } from "../i18n/i18n";
import {
  renderNoticesDialog,
  renderSettingsTopbar,
  renderSettingsView,
} from "../features/settings";
import { renderCommandPalette } from "./CommandPalette";
import {
  renderDetailBar,
  renderDetailPane,
  renderLibraryOrgDialog,
  renderLibraryTopbar,
  renderLibraryView,
  renderMergeDialog,
} from "../features/library";
import { renderDiscoverTopbar, renderDiscoverView } from "../features/discover";
import {
  renderExportDialog,
  renderQuickPasteModal,
  renderQuickPasteStandalone,
} from "../features/cite";
import { graphStatusSummary, renderGraphTopbar, renderGraphView } from "../features/graph";
import {
  renderImportDialog,
  renderMetadataCandidatesDialog,
} from "../features/import";
import { renderJobsTopbar, renderJobsView } from "../features/jobs";
import { renderReaderMountView } from "../features/reader";
import { renderSidebar } from "./Sidebar";
import { renderStatusBar } from "./StatusBar";
import { renderSubscriptionsTopbar, renderSubscriptionsView } from "../features/subscriptions";

let devGalleryRenderer: ((onRefresh: () => void) => TemplateResult) | null = null;
let devGalleryLoading = false;

function renderBlockingOverlay(): TemplateResult | typeof nothing {
  const app = appStore.get();
  if (!app.blockingError) return nothing;
  const { m } = useMessages();

  if (app.blockingError.code === "schemaMismatch") {
    return dialog({
      open: true,
      size: "sm",
      title: m.schemaMismatchTitle(),
      closeLabel: m.dismissBtn(),
      dismissOnScrim: false,
      className: "err-modal",
      content: html`
        <div class="set-cluster">
          <span class="st-ic danger">${icon("database-x", 20)}</span>
          <div class="set-desc">${m.schemaMismatchDesc()}</div>
        </div>
        ${app.blockingError.dataDir
          ? html`<div class="mono muted set-desc set-desc-path">${app.blockingError.dataDir}</div>`
          : nothing}
      `,
    });
  }

  return html`<div class="daemon-strip shell-daemon-strip">
    ${icon("server-off", 14)}
    <span class="grow ellipsis"><strong>${m.daemonUnavailableTitle()}</strong> · ${app.blockingError.message}</span>
    ${button({
      label: m.retryBtn(),
      size: "sm",
      variant: "secondary",
      onClick: () => void loadAppInfo(),
    })}
  </div>`;
}

function isLibraryEmptyState(): boolean {
  const lib = libraryStore.get();
  if (lib.loading) return false;
  const hasQuery = lib.query.trim().length > 0;
  if (hasQuery) {
    return lib.searchHits.length === 0;
  }
  return lib.items.length === 0;
}

export function renderWindowTitlebar(
  route: AppRoute,
  actions: ActionDef[],
  topbar: TemplateResult | typeof nothing = nothing,
): TemplateResult {
  const app = appStore.get();
  const lib = libraryStore.get();
  const { m } = useMessages();
  const isWeb = app.headless || !app.canExposePaths;
  const isSettings = route.name === "settings";
  const narrow = isNarrowSidebarViewport(app.viewportWidth);
  const compact = isCompactDetailViewport(app.viewportWidth);
  const railHidden = narrow || app.sidebarCollapsed;
  const sidebarHidden = narrow ? !app.mobileSidebarOpen : app.sidebarCollapsed;
  const railDocked = !isSettings && !railHidden;
  const settingsNavDocked = isSettings && !narrow;
  const inspectorDocked =
    !compact &&
    (route.name === "graph" || (route.name === "library" && !isLibraryEmptyState()));
  const detailBar = inspectorDocked && route.name === "library" ? renderDetailBar() : nothing;
  // The list header carries the search field; every other header (and the narrow one) gets the icon.
  const showSearchIcon = narrow || route.name !== "library";
  const paletteShortcutText = formatPaletteShortcut(actions, app.platform);
  const hasQuery = route.name === "library" && lib.query.trim().length > 0;
  const compactSearchTitle = hasQuery
    ? lib.query
    : paletteShortcutText
      ? `${m.cmdTriggerPlaceholder()} (${paletteShortcutText})`
      : m.cmdTriggerPlaceholder();

  return html`<div
    class="win-titlebar"
    role="banner"
    data-rail-docked=${railDocked ? "true" : "false"}
    data-settings-nav=${settingsNavDocked ? "true" : "false"}
    data-inspector-docked=${inspectorDocked ? "true" : "false"}
  >
    <div class="win-titlebar-start">
      ${isSettings
        ? html`
            ${narrow
              ? iconButton({
                  iconName: "panel-left",
                  size: "sm",
                  ariaLabel: m.settingsNavAria(),
                  title: m.settingsNavAria(),
                  onClick: () => toggleSidebar(),
                })
              : nothing}
            ${button({
              label: m.viewBackToLibrary(),
              variant: "ghost",
              size: "sm",
              iconName: "arrow-left",
              onClick: () => navigate({ name: "library" }),
            })}
          `
        : html`
            ${iconButton({
              iconName: "panel-left",
              size: "sm",
              ariaLabel: sidebarHidden ? m.navExpandRail() : m.navCollapseRail(),
              title: sidebarHidden ? m.navExpandRail() : m.navCollapseRail(),
              onClick: () => toggleSidebar(),
            })}
            ${showSearchIcon
              ? html`<div class="win-titlebar-search-compact">
                  <button
                    type="button"
                    class="cmd-trigger is-compact ${hasQuery ? "has-query" : ""}"
                    aria-label=${m.toolbarSearchAria()}
                    title=${compactSearchTitle}
                    @click=${() => openCmdk()}
                  >
                    ${icon("search", 14)}
                  </button>
                  ${hasQuery
                    ? iconButton({
                        iconName: "x",
                        ariaLabel: m.toolbarClearSearch(),
                        size: "sm",
                        onClick: () => setSearchQuery(""),
                      })
                    : nothing}
                </div>`
              : nothing}
          `}
      ${isWeb && !isSettings /* settings says so itself, under its title */ ? badge({ label: m.headlessWebBadge(), tone: "accent", className: "st-hide-xs" }) : nothing}
    </div>

    ${topbar}

    <div class="win-titlebar-end">${detailBar}</div>
  </div>`;
}

export function renderShell(
  route: AppRoute,
  actions: ActionDef[],
  onRefresh: () => void,
): TemplateResult {
  const app = appStore.get();
  const { m } = useMessages();

  if (route.name === "quick-paste") {
    return html`<div class="qp-window-root">
      ${renderQuickPasteStandalone()}
    </div>`;
  }

  if (import.meta.env.DEV && route.name === "ui-gallery") {
    if (!devGalleryRenderer && !devGalleryLoading) {
      devGalleryLoading = true;
      void import("../ui/gallery/GalleryView").then((mod) => {
        devGalleryRenderer = mod.renderGalleryView;
        devGalleryLoading = false;
        onRefresh();
      });
    }
    if (devGalleryRenderer) {
      return devGalleryRenderer(onRefresh);
    }
    return html`<div class="gal-loading-placeholder">Loading UI Kit Gallery…</div>`;
  }

  const narrow = isNarrowSidebarViewport(app.viewportWidth);
  const railHidden = narrow || app.sidebarCollapsed;
  const wsClass = `workspace ${railHidden ? "is-rail-hidden" : ""}`;

  let topbar: TemplateResult | typeof nothing = nothing;
  let body: TemplateResult;
  if (route.name === "settings") {
    topbar = renderSettingsTopbar(route);
    body = renderSettingsView(route, actions, onRefresh);
  } else if (route.name === "reader") {
    body = html`<div class="workspace is-reader">${renderReaderMountView(route)}</div>`;
  } else if (route.name === "jobs") {
    topbar = renderJobsTopbar();
    body = html`<div class=${wsClass}>${renderSidebar(route, actions)}<div class="workspace-frame">${renderJobsView()}</div></div>`;
  } else if (route.name === "subscriptions") {
    topbar = renderSubscriptionsTopbar(onRefresh);
    body = html`<div class=${wsClass}>${renderSidebar(route, actions)}<div class="workspace-frame">${renderSubscriptionsView(onRefresh)}</div></div>`;
  } else if (route.name === "graph") {
    topbar = renderGraphTopbar();
    body = html`<div class=${wsClass}>${renderSidebar(route, actions)}<div class="workspace-frame">${renderGraphView()}</div></div>`;
  } else if (route.name === "discover") {
    topbar = renderDiscoverTopbar();
    body = html`<div class=${wsClass}>${renderSidebar(route, actions)}<div class="workspace-frame">${renderDiscoverView()}</div></div>`;
  } else {
    const paletteAction = actions.find((a) => a.id === "palette.toggle");
    const hideInspectorForEmpty = isLibraryEmptyState();
    topbar = renderLibraryTopbar(paletteAction);
    body = html`<div class=${wsClass}>
      ${renderSidebar(route, actions)}
      <div class="workspace-frame">
        ${renderLibraryView(onRefresh, paletteAction)}
        ${hideInspectorForEmpty ? nothing : renderDetailPane()}
      </div>
    </div>`;
  }

  return html`<div class="shell ${route.name === "reader" ? "is-reader" : ""}">
    ${route.name === "reader" ? nothing : renderWindowTitlebar(route, actions, topbar)}
    ${app.blockingError?.code === "daemonUnavailable" ? renderBlockingOverlay() : nothing}
    ${body}
    ${route.name === "reader"
      ? nothing
      : renderStatusBar(route, route.name === "graph" ? graphStatusSummary() : undefined)}
    ${app.blockingError?.code === "schemaMismatch" ? renderBlockingOverlay() : nothing}
    ${renderCommandPalette(actions, onRefresh)}
    ${renderQuickPasteModal()}
    ${renderImportDialog(onRefresh)}
    ${renderLibraryOrgDialog()}
    ${renderExportDialog()}
    ${renderMetadataCandidatesDialog(onRefresh)}
    ${renderMergeDialog(onRefresh)}
    ${renderNoticesDialog()}
    ${toastHost(app.toasts, dismissToast, m.dismissBtn(), m.opErrDetailsBtn(), holdToast)}
  </div>`;
}

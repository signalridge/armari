import { html, nothing, type TemplateResult } from "lit-html";
import {
  appStore,
  dismissToast,
  holdToast,
  loadAppInfo,
} from "./app";
import { libraryStore } from "../features/library/state";
import type { AppRoute } from "./router";
import { button, toastHost } from "../ui/controls";
import { dialog } from "../ui/dialog";
import { icon } from "../ui/icons";
import type { ActionDef } from "../ui/keyboard";
import { useMessages } from "../i18n/i18n";
import {
  renderNoticesDialog,
  renderSettingsView,
} from "../features/settings";
import { renderCommandPalette } from "./CommandPalette";
import {
  renderDetailPane,
  renderLibraryOrgDialog,
  renderLibraryView,
  renderMergeDialog,
} from "../features/library";
import { renderDiscoverView } from "../features/discover";
import {
  renderExportDialog,
  renderQuickPasteModal,
  renderQuickPasteStandalone,
} from "../features/cite";
import { renderGraphView } from "../features/graph";
import {
  renderImportDialog,
  renderMetadataCandidatesDialog,
} from "../features/import";
import { renderJobsView } from "../features/jobs";
import { renderReaderMountView } from "../features/reader";
import { renderSidebar } from "./Sidebar";
import { renderStatusBar } from "./StatusBar";
import { renderSubscriptionsView } from "../features/subscriptions";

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
    return lib.searchGrouping === "passage"
      ? lib.passageHits.length === 0
      : lib.searchHits.length === 0;
  }
  return lib.items.length === 0;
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

  let body: TemplateResult;
  if (route.name === "settings") {
    body = renderSettingsView(route, actions, onRefresh);
  } else if (route.name === "reader") {
    body = html`<div class="workspace">${renderReaderMountView(route)}</div>`;
  } else if (route.name === "jobs") {
    body = html`<div class="workspace">${renderSidebar(route)}${renderJobsView()}</div>`;
  } else if (route.name === "subscriptions") {
    body = html`<div class="workspace">${renderSidebar(route)}${renderSubscriptionsView(onRefresh)}</div>`;
  } else if (route.name === "graph") {
    body = html`<div class="workspace">${renderSidebar(route)}${renderGraphView()}</div>`;
  } else if (route.name === "discover") {
    body = html`<div class="workspace">${renderSidebar(route)}${renderDiscoverView()}</div>`;
  } else {
    const paletteAction = actions.find((a) => a.id === "palette.toggle");
    const hideInspectorForEmpty = isLibraryEmptyState();
    body = html`<div class="workspace">
      ${renderSidebar(route)}
      ${renderLibraryView(onRefresh, paletteAction)}
      ${hideInspectorForEmpty ? nothing : renderDetailPane()}
    </div>`;
  }

  return html`<div class="shell">
    ${app.blockingError?.code === "daemonUnavailable" ? renderBlockingOverlay() : nothing}
    ${body}
    ${route.name === "reader" ? nothing : renderStatusBar(route)}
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

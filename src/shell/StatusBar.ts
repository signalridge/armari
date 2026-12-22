import { html, nothing, type TemplateResult } from "lit-html";
import { appStore, navigate, openNoticesDialog, router } from "./app";
import { jobsStore } from "../features/jobs/state";
import { libraryStore } from "../features/library/state";
import type { AppRoute } from "./router";
import {
  settingsStore,
  syncStore,
} from "../features/settings/state";
import { icon } from "../ui/icons";
import { formatRelativeTime } from "../ui/format";
import { formatPrivacyModeLabel, useMessages } from "../i18n/i18n";
import { canSwitchLibraries, currentLibraryName } from "./libraries";
import { renderLibrarySwitcher } from "./LibrarySwitcher";
import { resolveEffectiveSourceUrl } from "../features/settings";

export function renderStatusBar(
  activeRoute: AppRoute = router.current(),
  routeCountSummary?: string,
): TemplateResult {
  const app = appStore.get();
  const lib = libraryStore.get();
  const jobs = jobsStore.get();
  const settings = settingsStore.get();
  const sync = syncStore.get();
  const { m, locale } = useMessages();

  const isWeb = app.headless || !app.canExposePaths;
  const activeCount = (jobs.processing.running ?? 0) + (jobs.processing.queued ?? 0);
  const doneCount = jobs.processing.done ?? 0;
  const totalJobs = jobs.processing.total ?? 0;
  const pct = totalJobs > 0 ? Math.min(100, Math.round((doneCount / totalJobs) * 100)) : 0;

  const libraryLabel = currentLibraryName(m);
  const effectivePrivacyMode = settings.privacy?.effectiveMode;
  const outbound = effectivePrivacyMode ? formatPrivacyModeLabel(effectivePrivacyMode, m) : "";
  const mcpHttpRaw = settings.configItems["mcp.http_enabled"];
  const publish = isWeb
    ? m.publishWebHost()
    : mcpHttpRaw === true
      ? m.publishLocalHttp()
      : mcpHttpRaw === false
        ? m.publishOff()
        : "";

  const mcpText = isWeb
    ? m.webSessionStatus()
    : settings.mcpClients.length > 0
      ? m.mcpStatusConnected(settings.mcpClients.length)
      : m.mcpStatusReady();
  const mcpDotClass = isWeb || settings.unavailable || settings.mcpClients.length === 0 ? "" : "agent";
  const privacySummary =
    outbound && publish
      ? m.privacySummaryBar(outbound, publish)
      : outbound || publish;
  const jobLabel =
    activeCount > 0
      ? m.statusProcessingShort(doneCount, totalJobs)
      : jobs.stats.failed > 0
        ? `${m.navJobs()} · ${m.jobsFailedInline(jobs.stats.failed)}`
        : m.statusIdle();

  const syncFlagOn = Boolean(app.capabilities.remoteSync);
  const syncActive = sync.runningSync || sync.activeJob !== null;
  const syncProgressPct =
    sync.activeJob?.progress && sync.activeJob.progress.total > 0
      ? Math.min(100, Math.round((sync.activeJob.progress.current / sync.activeJob.progress.total) * 100))
      : null;
  const syncHasGitRemote = sync.remotes.some((r) => r.kind !== "webdav");
  const syncToolsMissing = Boolean(
    sync.tools && (!sync.tools.gitAvailable || !sync.tools.lfsAvailable) && syncHasGitRemote,
  );
  const syncLabel = syncActive
    ? m.syncStatusBarSyncing()
    : sync.unresolvedConflicts > 0
      ? m.syncStatusBarConflicts(sync.unresolvedConflicts)
      : syncToolsMissing
        ? m.syncStatusBarToolsMissing()
        : sync.lastSyncAt
          ? m.syncStatusBarSynced(formatRelativeTime(sync.lastSyncAt, locale))
          : m.syncStatusBarReady();
  const syncTooltipParts: string[] = [syncLabel];
  if (sync.lastSyncAt) {
    syncTooltipParts.push(`${m.syncLastSyncLabel()}: ${formatRelativeTime(sync.lastSyncAt, locale)}`);
  }
  if (sync.unresolvedConflicts > 0) {
    syncTooltipParts.push(m.syncStatusBarConflicts(sync.unresolvedConflicts));
  }
  if (sync.tools) {
    syncTooltipParts.push(
      `${m.syncToolGitLabel()}: ${sync.tools.gitAvailable ? m.syncToolAvailable() : m.syncToolMissing()}`,
      `${m.syncToolLfsLabel()}: ${sync.tools.lfsAvailable ? m.syncToolAvailable() : m.syncToolMissing()}`,
    );
  }
  const syncTooltip = syncTooltipParts.join(" · ");

  return html`<footer class="statusbar">
    ${renderLibrarySwitcher({ switchable: canSwitchLibraries(), fallbackLabel: libraryLabel })}

    <span class="st-sep"></span>

    <button
      type="button"
      class="st-btn"
      aria-label=${mcpText}
      title=${mcpText}
      @click=${() => navigate({ name: "settings", section: "mcp" })}
    >
      <span class="st-dot ${mcpDotClass}"></span>
      <span>${mcpText}</span>
    </button>

    <span class="st-sep"></span>

    ${activeRoute.name === "jobs"
      ? html`<span class="st-btn" aria-current="page" title=${jobLabel}>
          ${jobs.stats.failed > 0
            ? html`<span class="st-danger-ic">${icon("circle-x", 12)}</span>`
            : nothing}
          <span>${jobLabel}</span>
          ${activeCount > 0
            ? html`<span class="mini-bar"><i style="width:${pct}%"></i></span>`
            : nothing}
        </span>`
      : html`<button
          type="button"
          class="st-btn"
          aria-label=${jobLabel}
          title=${jobLabel}
          @click=${() => navigate({ name: "jobs" })}
        >
          ${jobs.stats.failed > 0
            ? html`<span class="st-danger-ic">${icon("circle-x", 12)}</span>`
            : nothing}
          <span>${jobLabel}</span>
          ${activeCount > 0
            ? html`<span class="mini-bar"><i style="width:${pct}%"></i></span>`
            : nothing}
        </button>`}

    ${syncFlagOn
      ? html`
          <span class="st-sep"></span>
          <button
            type="button"
            class="st-btn"
            data-testid="statusbar-sync"
            aria-label=${syncLabel}
            title=${syncTooltip}
            @click=${() => navigate({ name: "settings", section: "sync" })}
          >
            ${sync.unresolvedConflicts > 0 || syncToolsMissing
              ? html`<span class="st-danger-ic">${icon("triangle-alert", 12)}</span>`
              : icon("cloud", 14)}
            <span>${syncLabel}</span>
            ${syncActive && syncProgressPct !== null
              ? html`<span class="mini-bar"><i style="width:${syncProgressPct}%"></i></span>`
              : nothing}
          </button>
        `
      : nothing}

    <span class="grow"></span>

    ${routeCountSummary
      ? html`
          <span class="tnum st-hide-sm">${routeCountSummary}</span>
          <span class="st-sep st-hide-sm"></span>
        `
      : lib.allTotal !== null
        ? html`
            <span class="tnum st-hide-md">${m.toolbarResultCount(lib.allTotal)}</span>
            <span class="st-sep st-hide-md"></span>
          `
        : nothing}

    ${privacySummary
      ? html`<button
          type="button"
          class="st-btn st-hide-md st-privacy-btn"
          title=${privacySummary}
          @click=${() => navigate({ name: "settings", section: "privacy" })}
        >
          ${icon("shield", 14)}
          <span class="ui-truncate ui-truncate-1" title=${privacySummary}>${privacySummary}</span>
        </button>`
      : nothing}

    ${activeRoute.name !== "settings"
      ? html`
          <span class="st-sep st-hide-sm"></span>
          <button
            type="button"
            class="st-btn"
            aria-label=${m.navSettings()}
            title=${m.navSettings()}
            @click=${() => navigate({ name: "settings", section: "general" })}
          >
            ${icon("settings", 14)}
            <span class="st-collapse-xs">${m.navSettings()}</span>
          </button>
        `
      : nothing}

    ${isWeb && activeRoute.name !== "settings"
      ? html`
          <span class="st-sep"></span>
          <a
            class="st-btn st-link st-hide-xs"
            href=${resolveEffectiveSourceUrl()}
            target="_blank"
            rel="noopener noreferrer"
            title=${m.aboutFreeSoftwareDesc()}
          >
            <span>${m.aboutSourceCode()}</span>
            ${icon("external-link", 12)}
          </a>
          <button
            type="button"
            class="st-btn st-link st-hide-md"
            @click=${() => void openNoticesDialog()}
          >${m.aboutThirdPartyNotices()}</button>
        `
      : nothing}
  </footer>`;
}

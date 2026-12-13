import { html, nothing, type TemplateResult } from "lit-html";
import "./jobs.css";
import type { PaperSummaryView } from "../../../api/ops.gen";
import { appStore, isNarrowSidebarViewport, navigate, toggleSidebar } from "../../../shell/app";
import { currentLibraryScope } from "../../../shell/libraryScope";
import {
  cancelJob,
  jobsStore,
  loadJobs,
  pauseAllJobs,
  rebuildIndex,
  resumeAllJobs,
  retryAllFailedJobs,
  retryJob,
  setJobsFilter,
  type JobStatusFilter,
} from "../state/jobs";
import { libraryStore } from "../../library/state";
import { badge, countBadge } from "../../../ui/badge";
import { button, emptyState, iconButton } from "../../../ui/controls";
import { icon } from "../../../ui/icons";
import { sanitizePaperText } from "../../../ui/sanitizer";
import { formatRelativeTime } from "../../../ui/format";
import {
  formatJobKindLabel,
  formatJobMessageLabel,
  formatJobStatusLabel,
  useMessages,
} from "../../../i18n/i18n";

const BARE_ID_TITLE_RE =
  /^(?:(?:arXiv:)?\d{4}\.\d{4,5}(?:v\d+)?|[a-z-]+(?:\.[A-Z]{2})?\/\d{7}(?:v\d+)?|10\.\d{4,9}\/\S+)$/i;

function isIdentifierOnlyTitle(title: string, arxivId?: string, doi?: string): boolean {
  const trimmed = title.trim();
  if (!trimmed) return true;
  if (arxivId) {
    const a = arxivId.trim().toLowerCase();
    const t = trimmed.toLowerCase();
    if (t === a || t === `arxiv:${a}`) return true;
  }
  if (doi) {
    const d = doi.trim().toLowerCase();
    const t = trimmed.toLowerCase();
    if (t === d || t === `doi:${d}`) return true;
  }
  return BARE_ID_TITLE_RE.test(trimmed);
}

function resolveJobPaperSecondary(
  paperId: string | undefined,
  jobsPapersById: Record<string, PaperSummaryView>,
  libPaperById: Map<string, PaperSummaryView>,
): { kind: "title" | "id"; text: string } | null {
  if (!paperId) return null;
  const fresh = jobsPapersById[paperId];
  const cached = libPaperById.get(paperId);
  for (const cand of [fresh, cached]) {
    if (!cand) continue;
    const clean = sanitizePaperText(cand.title).trim();
    if (clean && !isIdentifierOnlyTitle(clean, cand.arxivId, cand.doi)) {
      return { kind: "title", text: clean };
    }
  }
  const ref = fresh ?? cached;
  if (ref?.arxivId) {
    return { kind: "id", text: `arXiv:${ref.arxivId}` };
  }
  if (ref?.doi) {
    return { kind: "id", text: `DOI:${ref.doi}` };
  }
  const fallbackRaw = sanitizePaperText(ref?.title ?? "").trim();
  if (fallbackRaw) {
    return { kind: "id", text: fallbackRaw };
  }
  return { kind: "id", text: `#${paperId.slice(0, 8)}` };
}

function resolveSkippedSettingsSection(error: string | undefined): "parsers" | "privacy" | null {
  const trimmed = (error ?? "").trim();
  if (
    /\b(?:(?:embedding|llm|parser)\s+(?:service|provider)\s+not\s+configured|grobid\s+service\s+unavailable|no\s+external\s+layout\s+parser)\b/i.test(
      trimmed,
    )
  ) {
    return "parsers";
  }
  if (
    /\bprivacy:\s|outbound\s+requests\s+disabled|outbound\s+request\s+denied|outbound\s+approval\s+required|non-loopback\s+service\s+url\s+requires\s+user\s+confirmation/i.test(
      trimmed,
    )
  ) {
    return "privacy";
  }
  return null;
}

export function renderJobsView(): TemplateResult {
  const app = appStore.get();
  const st = jobsStore.get();
  const lib = libraryStore.get();
  const { m, locale } = useMessages();
  const narrowSidebar = app.sidebarCollapsed || isNarrowSidebarViewport(app.viewportWidth);
  const rowScope = st.libraryScope;
  const rowActionsEnabled = rowScope === currentLibraryScope();

  const filters: Array<{
    value: JobStatusFilter;
    label: string;
    count: number;
    tone?: "default" | "accent";
  }> = [
    { value: "", label: m.jobsFilterAll(), count: st.stats.total },
    { value: "running", label: m.jobsStatusRunning(), count: st.stats.running, tone: "accent" },
    { value: "queued", label: m.jobsStatusQueued(), count: st.stats.queued },
    { value: "failed", label: m.jobsStatusFailed(), count: st.stats.failed },
    { value: "skipped", label: m.jobsStatusSkipped(), count: st.stats.skipped },
    { value: "done", label: m.jobsStatusDone(), count: st.stats.done },
  ];

  const libPaperById = new Map(lib.items.map((p) => [p.id, p]));

  interface SkippedGroup {
    key: string;
    kind: string;
    rawError: string;
    count: number;
    latestCreatedAt: number;
    settingsSection: "parsers" | "privacy" | null;
  }

  const skippedCounts = new Map<string, number>();
  for (const job of st.items) {
    if (job.status === "skipped") {
      const normErr = (job.error ?? "").trim().toLowerCase();
      const key = `${job.kind}::${normErr}`;
      skippedCounts.set(key, (skippedCounts.get(key) ?? 0) + 1);
    }
  }

  const groupedSkipped = new Map<string, SkippedGroup>();
  const singleJobs: typeof st.items = [];
  for (const job of st.items) {
    if (job.status === "skipped") {
      const normErr = (job.error ?? "").trim().toLowerCase();
      const key = `${job.kind}::${normErr}`;
      const settingsSection = resolveSkippedSettingsSection(job.error);
      if (settingsSection !== null || (skippedCounts.get(key) ?? 0) > 1) {
        const existing = groupedSkipped.get(key);
        if (existing) {
          existing.count += 1;
          if (job.createdAt > existing.latestCreatedAt) {
            existing.latestCreatedAt = job.createdAt;
          }
        } else {
          groupedSkipped.set(key, {
            key,
            kind: job.kind,
            rawError: job.error ?? "",
            count: 1,
            latestCreatedAt: job.createdAt,
            settingsSection,
          });
        }
        continue;
      }
    }
    singleJobs.push(job);
  }

  return html`<main class="main-col">
    <header class="topbar ${narrowSidebar ? "is-rail-collapsed" : ""}">
      ${narrowSidebar
        ? iconButton({
            iconName: "panel-left",
            size: "sm",
            ariaLabel: m.navExpandRail(),
            title: m.navExpandRail(),
            onClick: () => toggleSidebar(),
          })
        : nothing}
      ${button({
        label: m.viewBackToLibrary(),
        size: "sm",
        variant: "ghost",
        iconName: "arrow-left",
        onClick: () => navigate({ name: "library" }),
      })}
      <div class="crumb"><span>${m.navJobs()}</span></div>
      <span class="grow"></span>
      ${st.stats.paused
        ? button({
            label: m.jobsResumeAll(),
            size: "sm",
            variant: "primary",
            iconName: "play",
            disabled: !rowActionsEnabled,
            onClick: () => void resumeAllJobs(),
          })
        : button({
            label: m.jobsPauseAll(),
            size: "sm",
            variant: "secondary",
            iconName: "pause",
            disabled: !rowActionsEnabled,
            onClick: () => void pauseAllJobs(),
          })}
      ${st.stats.failed > 0
        ? button({
            label: m.jobsRetryFailed(st.stats.failed),
            size: "sm",
            variant: "secondary",
            iconName: "rotate-ccw",
            disabled: !rowActionsEnabled,
            onClick: () => void retryAllFailedJobs(),
          })
        : nothing}
      ${button({
        label: m.settingsRebuildIndex(),
        size: "sm",
        variant: "secondary",
        iconName: "refresh-cw",
        disabled: !rowActionsEnabled,
        onClick: () => void rebuildIndex(false),
      })}
    </header>

    <div class="ws-bar">
      <div class="ws-inline" role="group" aria-label=${m.navJobs()}>
        ${filters.map((f) =>
          button({
            label: html`<span class="job-filter-chip">
              <span>${f.label}</span>
              ${countBadge({ count: f.count, tone: f.tone })}
            </span>`,
            size: "xs",
            variant: "secondary",
            selected: st.statusFilter === f.value,
            onClick: () => void setJobsFilter(f.value),
          }),
        )}
      </div>
    </div>

    ${st.unavailable
      ? html`<div class="warn-box ws-banner">
          <div class="ws-inline-nowrap">
            ${icon("server-off", 14)}
            <span class="grow">${m.serviceTemporarilyUnavailable()}</span>
            ${button({
              label: m.retryBtn(),
              size: "sm",
              variant: "secondary",
              onClick: () => void loadJobs(true),
            })}
          </div>
        </div>`
      : nothing}

    ${st.items.length === 0
      ? emptyState({
          iconName: "cpu",
          title: m.statusIdle(),
          description: st.unavailable
            ? m.serviceTemporarilyUnavailable()
            : m.jobsEmpty(),
        })
      : html`<div class="vlist-scroll ui-list">
          ${Array.from(groupedSkipped.values()).map((grp) => {
            const kindLabel = formatJobKindLabel(grp.kind, m);
            const reasonMsg = formatJobMessageLabel(grp.rawError, m);
            return html`<div class="ui-list-item job-row job-summary-row">
              <div class="ws-inline">
                <span class="job-kind-title" title=${grp.kind}>${kindLabel}</span>
                ${badge({ label: formatJobStatusLabel("skipped", m) })}
                ${countBadge({ count: grp.count })}
                ${reasonMsg
                  ? html`<span class="ws-note ui-truncate ui-truncate-1" title=${reasonMsg}>${reasonMsg}</span>`
                  : nothing}
                <span class="grow"></span>
                <span class="ws-note">${formatRelativeTime(grp.latestCreatedAt, locale)}</span>
                ${grp.settingsSection
                  ? button({
                      label: m.jobsConfigureServiceBtn(),
                      size: "xs",
                      variant: "secondary",
                      iconName: "settings",
                      onClick: () => navigate({ name: "settings", section: grp.settingsSection! }),
                    })
                  : nothing}
              </div>
            </div>`;
          })}
          ${singleJobs.map((job) => {
            const kindLabel = formatJobKindLabel(job.kind, m);
            const paperSecondary = resolveJobPaperSecondary(job.paperId, st.papersById, libPaperById);
            const isActive = job.status === "queued" || job.status === "running";
            const canRetry =
              job.status === "failed" ||
              job.status === "canceled" ||
              (job.status === "skipped" && resolveSkippedSettingsSection(job.error) === null);
            return html`<div class="ui-list-item job-row">
              <div class="ws-inline">
                <span class="job-kind-title" title=${job.kind}>${kindLabel}</span>
                ${badge({
                  label: formatJobStatusLabel(job.status, m),
                  tone:
                    job.status === "done"
                      ? "ok"
                      : job.status === "failed"
                        ? "danger"
                        : job.status === "running"
                          ? "accent"
                          : "default",
                })}
                <span class="tnum ws-note">${m.jobsAttempts(job.attempts)}</span>
                <span class="grow"></span>
                <span class="ws-note">${formatRelativeTime(job.createdAt, locale)}</span>
                ${canRetry
                  ? button({
                      label: m.retryBtn(),
                      size: "xs",
                      variant: "secondary",
                      disabled: !rowActionsEnabled,
                      onClick: () => void retryJob(job.id, rowScope),
                    })
                  : nothing}
                ${isActive
                  ? button({
                      label: m.jobsCancel(),
                      size: "xs",
                      variant: "danger",
                      disabled: !rowActionsEnabled,
                      onClick: () => void cancelJob(job.id, rowScope),
                    })
                  : nothing}
              </div>
              ${paperSecondary || job.error
                ? html`<div class="ws-inline">
                    ${paperSecondary
                      ? paperSecondary.kind === "title"
                        ? html`<span class="ws-note ui-truncate ui-truncate-1" data-paper-content title=${paperSecondary.text}>${paperSecondary.text}</span>`
                        : html`<span class="mono ws-note" data-allow-hash="true">${paperSecondary.text}</span>`
                      : nothing}
                    ${job.error
                      ? (() => {
                          const msg = formatJobMessageLabel(job.error, m);
                          return html`<span
                            class="${job.status === "failed" ? "dlg-error" : "ws-note"} ui-truncate ui-truncate-1"
                            title=${msg}
                          >${msg}</span>`;
                        })()
                      : nothing}
                  </div>`
                : nothing}
            </div>`;
          })}
          ${st.hasMore
            ? html`<div class="ws-load-more">
                ${button({
                  label: m.jobsLoadMore(),
                  size: "sm",
                  variant: "secondary",
                  onClick: () => void loadJobs(false),
                })}
              </div>`
            : nothing}
        </div>`}
  </main>`;
}

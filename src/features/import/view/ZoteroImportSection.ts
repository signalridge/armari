import { html, nothing, type TemplateResult } from "lit-html";
import "./zoteroImport.css";
import { formatOpError, getOpClient } from "../../../api/client";
import { isDesktopHost, pickDirectoryHost, pickZoteroSourceHost } from "../../../api/host";
import {
  OpClientError,
  type ImportZoteroOut,
  type Job,
  type JobRef,
  type ZoteroImportCounts,
  type ZoteroImportPreviewItem,
} from "../../../api/ops.gen";
import type { Messages } from "../../../locales";
import { appStore, showToast, showOpError } from "../../../shell/app";
import { loadLibrary } from "../../library/state";
import { settingsStore } from "../../settings/state";
import { badge, type BadgeTone } from "../../../ui/badge";
import { button, segmentedControl, textInput, toggle } from "../../../ui/controls";
import { select } from "../../../ui/select";
import { useMessages } from "../../../i18n/i18n";

export type ZoteroStage = "configure" | "preview" | "running" | "result";

export interface ZoteroDraftState {
  stage: ZoteroStage;
  path: string;
  dataDir: string;
  linkMode: "managed" | "linked";
  conflictPolicy: "skip" | "keep_both";
  collectionId: string;
  includeAnnotations: boolean;
  includeNotes: boolean;
  includeGroupLibraries: boolean;
  isPrivate: boolean;
  loading: boolean;
  canceling: boolean;
  error: string;
  planChanged: boolean;
  preview: ImportZoteroOut | null;
  jobId: string;
  progressPhase: string;
  progressCurrent: number;
  progressTotal: number;
  progressMessage: string;
  result: ImportZoteroOut | null;
  resultStatus: "done" | "canceled" | "failed";
}

function createInitialZoteroDraft(): ZoteroDraftState {
  return {
    stage: "configure",
    path: "",
    dataDir: "",
    linkMode: "managed",
    conflictPolicy: "skip",
    collectionId: "",
    includeAnnotations: true,
    includeNotes: true,
    includeGroupLibraries: false,
    isPrivate: false,
    loading: false,
    canceling: false,
    error: "",
    planChanged: false,
    preview: null,
    jobId: "",
    progressPhase: "parsing",
    progressCurrent: 0,
    progressTotal: 0,
    progressMessage: "",
    result: null,
    resultStatus: "done",
  };
}

let zoteroDraft: ZoteroDraftState = createInitialZoteroDraft();
let pollTimer: ReturnType<typeof setTimeout> | null = null;
let pollSeq = 0;

function stopZoteroPolling(): void {
  pollSeq += 1;
  if (pollTimer !== null) {
    clearTimeout(pollTimer);
    pollTimer = null;
  }
}

export function getZoteroDraftForTests(): ZoteroDraftState {
  return zoteroDraft;
}

export function isZoteroImportBusy(): boolean {
  return zoteroDraft.loading || zoteroDraft.stage === "running";
}

export function resetZoteroDraft(): void {
  stopZoteroPolling();
  zoteroDraft = createInitialZoteroDraft();
}

function isZoteroJobRef(res: ImportZoteroOut | JobRef): res is JobRef {
  return typeof (res as JobRef).jobId === "string" && !("counts" in res);
}

function formatZoteroReason(reason: string | undefined, m: Messages): string {
  switch (reason) {
    case "duplicate_zotero_key":
      return m.zoteroReasonDuplicateZoteroKey();
    case "duplicate_doi":
      return m.zoteroReasonDuplicateDoi();
    case "duplicate_arxiv":
      return m.zoteroReasonDuplicateArxiv();
    case "duplicate_isbn":
      return m.zoteroReasonDuplicateIsbn();
    case "duplicate_sha256":
      return m.zoteroReasonDuplicateSha256();
    case "duplicate_title_year":
      return m.zoteroReasonDuplicateTitleYear();
    case "empty_title":
      return m.zoteroReasonEmptyTitle();
    default:
      return reason ?? "";
  }
}

function formatZoteroStatusBadge(
  status: string,
  m: Messages,
): { label: string; tone: BadgeTone } {
  switch (status) {
    case "import":
      return { label: m.zoteroStatusImport(), tone: "accent" };
    case "imported":
      return { label: m.zoteroStatusImported(), tone: "ok" };
    case "conflict":
      return { label: m.zoteroStatusConflict(), tone: "warn" };
    case "skip":
      return { label: m.zoteroStatusSkip(), tone: "default" };
    case "skipped":
      return { label: m.zoteroStatusSkipped(), tone: "default" };
    case "failed":
      return { label: m.zoteroStatusFailed(), tone: "danger" };
    default:
      return { label: status, tone: "default" };
  }
}

function formatProgressPhaseLabel(m: Messages): string {
  switch (zoteroDraft.progressPhase) {
    case "collections":
      return m.zoteroPhaseCollections();
    case "items":
      return m.zoteroPhaseItems(zoteroDraft.progressCurrent, zoteroDraft.progressTotal);
    case "done":
    case "finalizing":
      return m.zoteroPhaseFinalizing();
    default:
      return m.zoteroPhaseParsing();
  }
}

function decodeSummaryFromJob(job: Job): ImportZoteroOut | null {
  const summary = job.progress?.summary;
  if (!summary || typeof summary !== "object") return null;
  const candidate = summary as unknown as ImportZoteroOut;
  if (!candidate.counts || typeof candidate.counts !== "object") return null;
  return {
    ...candidate,
    jobId: job.id,
    status: job.status,
  };
}

function finishZoteroResult(
  status: "done" | "canceled" | "failed",
  out: ImportZoteroOut | null,
  errorMsg: string,
  onRefresh: () => void,
): void {
  stopZoteroPolling();
  zoteroDraft.stage = "result";
  zoteroDraft.loading = false;
  zoteroDraft.canceling = false;
  zoteroDraft.resultStatus = status;
  zoteroDraft.result = out;
  zoteroDraft.error = errorMsg;

  const imported = out?.counts?.imported ?? 0;
  const createdCols = out?.counts?.collections ?? 0;
  const createdTags = out?.counts?.tags ?? 0;
  if (imported > 0 || createdCols > 0 || createdTags > 0) {
    void loadLibrary(true);
  }
  const { m } = useMessages();
  if (status === "done") {
    showToast(m.zoteroResultComplete(), (out?.counts?.failed ?? 0) > 0 ? "warn" : "ok", 4000);
  } else if (status === "canceled") {
    showToast(m.zoteroResultCanceled(), "warn", 3500);
  } else if (errorMsg) {
    showToast(errorMsg, "danger", 4500);
  }
  onRefresh();
}

function startZoteroJobPolling(jobId: string, onRefresh: () => void): void {
  stopZoteroPolling();
  const seq = pollSeq;
  const poll = async () => {
    if (seq !== pollSeq) return;
    try {
      const res = await getOpClient().job.get({ id: jobId });
      if (seq !== pollSeq) return;
      const job = res.job;
      if (job.progress) {
        zoteroDraft.progressPhase = job.progress.phase || zoteroDraft.progressPhase;
        zoteroDraft.progressCurrent = job.progress.current ?? zoteroDraft.progressCurrent;
        zoteroDraft.progressTotal = job.progress.total ?? zoteroDraft.progressTotal;
        zoteroDraft.progressMessage = job.progress.message ?? "";
      }
      if (job.status === "done") {
        finishZoteroResult("done", decodeSummaryFromJob(job), "", onRefresh);
        return;
      }
      if (job.status === "canceled") {
        finishZoteroResult("canceled", decodeSummaryFromJob(job), job.error ?? "", onRefresh);
        return;
      }
      if (job.status === "failed") {
        finishZoteroResult("failed", decodeSummaryFromJob(job), job.error || useMessages().m.zoteroResultFailed(), onRefresh);
        return;
      }
      onRefresh();
    } catch (err) {
      if (seq !== pollSeq) return;
      finishZoteroResult("failed", null, formatOpError(err), onRefresh);
      return;
    }
    if (seq === pollSeq) {
      pollTimer = setTimeout(() => void poll(), 350);
    }
  };
  pollTimer = setTimeout(() => void poll(), 200);
}

export async function runZoteroPreview(onRefresh: () => void): Promise<void> {
  const path = zoteroDraft.path.trim();
  if (!path) return;
  zoteroDraft.loading = true;
  zoteroDraft.error = "";
  zoteroDraft.planChanged = false;
  onRefresh();
  try {
    const res = await getOpClient().import.zotero({
      path,
      dataDir: zoteroDraft.dataDir.trim() || undefined,
      linkMode: zoteroDraft.linkMode,
      conflictPolicy: zoteroDraft.conflictPolicy,
      collectionId: zoteroDraft.collectionId || undefined,
      includeAnnotations: zoteroDraft.includeAnnotations,
      includeNotes: zoteroDraft.includeNotes,
      includeGroupLibraries: zoteroDraft.includeGroupLibraries,
      private: zoteroDraft.isPrivate,
      dryRun: true,
    });
    if (isZoteroJobRef(res)) {
      throw new Error("Unexpected async job for dry-run preview");
    }
    zoteroDraft.preview = res;
    zoteroDraft.stage = "preview";
    zoteroDraft.loading = false;
    onRefresh();
  } catch (err) {
    zoteroDraft.loading = false;
    zoteroDraft.error = formatOpError(err);
    onRefresh();
  }
}

export async function runZoteroCommit(onRefresh: () => void): Promise<void> {
  const path = zoteroDraft.path.trim();
  if (!path) return;
  zoteroDraft.loading = true;
  zoteroDraft.canceling = false;
  zoteroDraft.error = "";
  zoteroDraft.planChanged = false;
  zoteroDraft.stage = "running";
  zoteroDraft.progressPhase = "parsing";
  zoteroDraft.progressCurrent = 0;
  zoteroDraft.progressTotal = zoteroDraft.preview?.counts?.totalItems ?? 0;
  zoteroDraft.progressMessage = "";
  onRefresh();
  try {
    const res = await getOpClient().import.zotero({
      path,
      dataDir: zoteroDraft.dataDir.trim() || undefined,
      linkMode: zoteroDraft.linkMode,
      conflictPolicy: zoteroDraft.conflictPolicy,
      collectionId: zoteroDraft.collectionId || undefined,
      includeAnnotations: zoteroDraft.includeAnnotations,
      includeNotes: zoteroDraft.includeNotes,
      includeGroupLibraries: zoteroDraft.includeGroupLibraries,
      private: zoteroDraft.isPrivate,
      dryRun: false,
      planToken: zoteroDraft.preview?.planToken || undefined,
    });
    if (isZoteroJobRef(res)) {
      zoteroDraft.jobId = res.jobId;
      onRefresh();
      startZoteroJobPolling(res.jobId, onRefresh);
      return;
    }
    const status =
      res.status === "canceled" ? "canceled" : res.status === "failed" ? "failed" : "done";
    finishZoteroResult(status, res, "", onRefresh);
  } catch (err) {
    if (err instanceof OpClientError && err.code === "plan_changed") {
      zoteroDraft.planChanged = true;
    }
    finishZoteroResult("failed", null, formatOpError(err), onRefresh);
  }
}

export async function cancelZoteroImport(onRefresh: () => void): Promise<void> {
  if (!zoteroDraft.jobId || zoteroDraft.canceling) return;
  zoteroDraft.canceling = true;
  onRefresh();
  try {
    await getOpClient().job.cancel({ id: zoteroDraft.jobId });
  } catch (err) {
    zoteroDraft.canceling = false;
    showOpError(err, "danger");
    onRefresh();
  }
}

function renderCountsStrip(counts: ZoteroImportCounts, isResult: boolean, m: Messages): TemplateResult {
  const metrics: Array<{ label: string; value: number; tone?: BadgeTone }> = isResult
    ? [
        { label: m.zoteroSummaryImported(), value: counts.imported, tone: "ok" },
        { label: m.zoteroSummarySkipped(), value: counts.skipped, tone: counts.skipped > 0 ? "warn" : "default" },
        { label: m.zoteroSummaryFailed(), value: counts.failed, tone: counts.failed > 0 ? "danger" : "default" },
        { label: m.zoteroSummaryCollections(), value: counts.collections },
        { label: m.zoteroSummaryTags(), value: counts.tags },
        { label: m.zoteroSummaryAttachments(), value: counts.attachments },
        { label: m.zoteroSummaryAnnotations(), value: counts.annotations },
        { label: m.zoteroSummaryNotes(), value: counts.notes },
      ]
    : [
        { label: m.zoteroSummaryTotal(), value: counts.totalItems },
        { label: m.zoteroSummaryToImport(), value: counts.toImport ?? 0, tone: "accent" },
        { label: m.zoteroSummaryConflicts(), value: counts.conflicts, tone: counts.conflicts > 0 ? "warn" : "default" },
        { label: m.zoteroSummarySkipped(), value: counts.skipped },
        { label: m.zoteroSummaryCollections(), value: counts.collections },
        { label: m.zoteroSummaryTags(), value: counts.tags },
        { label: m.zoteroSummaryAttachments(), value: counts.attachments },
        { label: m.zoteroSummaryAnnotations(), value: counts.annotations },
        { label: m.zoteroSummaryNotes(), value: counts.notes },
      ];

  return html`<div class="zotero-metrics">
    ${metrics.map(
      (metric) => html`<div class="zotero-metric" data-tone=${metric.tone ?? "default"}>
        <span class="zotero-metric-val">${metric.value}</span>
        <span class="zotero-metric-lbl">${metric.label}</span>
      </div>`,
    )}
  </div>`;
}

function renderPreviewTable(items: ZoteroImportPreviewItem[], m: Messages): TemplateResult {
  return html`<div class="zotero-table-wrap">
    <table class="zotero-table">
      <thead>
        <tr>
          <th>${m.zoteroColTitle()}</th>
          <th>${m.zoteroColMeta()}</th>
          <th>${m.zoteroColContent()}</th>
          <th>${m.zoteroColStatus()}</th>
        </tr>
      </thead>
      <tbody>
        ${items.map((it) => {
          const st = formatZoteroStatusBadge(it.status, m);
          const reason = formatZoteroReason(it.reason, m);
          const metaParts = [it.authors, it.year ? String(it.year) : "", it.venue].filter(Boolean);
          const countsSummary = [
            it.attachments ? m.zoteroFilesCount(it.attachments) : "",
            it.missingAttachments ? m.zoteroMissingCount(it.missingAttachments) : "",
            it.notes ? m.zoteroNotesCount(it.notes) : "",
            it.annotations ? m.zoteroAnnotationsCount(it.annotations) : "",
          ].filter(Boolean);
          return html`<tr>
            <td>
              <div class="zotero-cell-title ui-truncate ui-truncate-1" title=${it.title}>
                ${it.title || it.zoteroKey}
              </div>
              ${metaParts.length > 0
                ? html`<div class="zotero-cell-sub ui-truncate ui-truncate-1">
                    ${metaParts.join(" · ")}
                  </div>`
                : nothing}
              ${reason || it.error
                ? html`<div class="zotero-cell-sub">
                    ${it.error
                      ? html`<span class="dlg-error">${it.error}</span>`
                      : html`${reason}${it.existingTitle ? ` — ${it.existingTitle}` : ""}`}
                  </div>`
                : nothing}
            </td>
            <td>
              <div class="zotero-cell-tags">
                ${(it.collections ?? []).slice(0, 2).map((c) => badge({ label: c, tone: "default" }))}
                ${(it.tags ?? []).slice(0, 2).map((t) => badge({ label: t, tone: "accent" }))}
              </div>
            </td>
            <td class="zotero-cell-sub">${countsSummary.join(" · ") || "—"}</td>
            <td>${badge({ label: st.label, tone: st.tone })}</td>
          </tr>`;
        })}
      </tbody>
    </table>
  </div>`;
}

export function renderZoteroImportBody(onRefresh: () => void): TemplateResult {
  const app = appStore.get();
  const settings = settingsStore.get();
  const { m } = useMessages();
  const canUseLocalPaths = isDesktopHost() || app.canExposePaths;

  if (!canUseLocalPaths) {
    return html`<div class="zotero-stack">
      <div class="zotero-banner" data-tone="warn">${m.zoteroWebUnavailable()}</div>
    </div>`;
  }

  if (zoteroDraft.stage === "running") {
    const pct =
      zoteroDraft.progressTotal > 0
        ? Math.min(100, Math.round((zoteroDraft.progressCurrent / zoteroDraft.progressTotal) * 100))
        : 15;
    return html`<div class="zotero-stack">
      <div class="zotero-progress">
        <div class="zotero-progress-head">
          <span>${formatProgressPhaseLabel(m)}</span>
          ${zoteroDraft.progressTotal > 0 ? html`<span class="mono">${pct}%</span>` : nothing}
        </div>
        <div
          class="zotero-progress-track"
          role="progressbar"
          aria-valuemin="0"
          aria-valuemax="100"
          aria-valuenow=${String(pct)}
        >
          <div class="zotero-progress-fill" style=${`width: ${pct}%`}></div>
        </div>
        ${zoteroDraft.progressMessage
          ? html`<div class="dlg-note ui-truncate ui-truncate-1">${zoteroDraft.progressMessage}</div>`
          : nothing}
      </div>
    </div>`;
  }

  if (zoteroDraft.stage === "result") {
    const res = zoteroDraft.result;
    const tone =
      zoteroDraft.resultStatus === "done"
        ? (res?.counts?.failed ?? 0) > 0
          ? "warn"
          : "ok"
        : zoteroDraft.resultStatus === "canceled"
          ? "warn"
          : "danger";
    const heading =
      zoteroDraft.resultStatus === "done"
        ? m.zoteroResultComplete()
        : zoteroDraft.resultStatus === "canceled"
          ? m.zoteroResultCanceled()
          : m.zoteroResultFailed();

    return html`<div class="zotero-stack">
      <div class="zotero-banner" data-tone=${tone} role="status">
        <strong>${heading}</strong>
        ${zoteroDraft.error ? html`<div class="dlg-error">${zoteroDraft.error}</div>` : nothing}
      </div>

      ${res ? renderCountsStrip(res.counts, true, m) : nothing}

      ${res && (res.preview?.length ?? 0) > 0 ? renderPreviewTable(res.preview ?? [], m) : nothing}

      ${res && (res.errors?.length ?? 0) > 0
        ? html`<div class="zotero-log-box" data-tone="danger" role="alert">
            <div class="dlg-label">${m.zoteroErrorsHeading(res.errors?.length ?? 0)}</div>
            ${(res.errors ?? []).slice(0, 20).map((e) => html`<div class="dlg-error">${e}</div>`)}
          </div>`
        : nothing}

      ${res && (res.warnings?.length ?? 0) > 0
        ? html`<div class="zotero-log-box" data-tone="warn">
            <div class="dlg-label">${m.zoteroWarningsHeading(res.warnings?.length ?? 0)}</div>
            ${(res.warnings ?? []).slice(0, 20).map((w) => html`<div class="dlg-note">${w}</div>`)}
          </div>`
        : nothing}
    </div>`;
  }

  if (zoteroDraft.stage === "preview" && zoteroDraft.preview) {
    const prev = zoteroDraft.preview;
    return html`<div class="zotero-stack">
      ${renderCountsStrip(prev.counts, false, m)}

      ${prev.counts.missingAttachments > 0
        ? html`<div class="zotero-banner" data-tone="warn">
            ${m.zoteroMissingAttachmentsNote(prev.counts.missingAttachments)}
          </div>`
        : nothing}

      ${(prev.preview?.length ?? 0) > 0 ? renderPreviewTable(prev.preview ?? [], m) : nothing}

      ${prev.previewTruncated
        ? html`<div class="dlg-note">
            ${m.zoteroPreviewTruncatedNote(prev.preview?.length ?? 0, prev.counts.totalItems)}
          </div>`
        : nothing}

      ${(prev.warnings?.length ?? 0) > 0
        ? html`<div class="zotero-log-box" data-tone="warn">
            <div class="dlg-label">${m.zoteroWarningsHeading(prev.warnings?.length ?? 0)}</div>
            ${(prev.warnings ?? []).slice(0, 10).map((w) => html`<div class="dlg-note">${w}</div>`)}
          </div>`
        : nothing}

      ${zoteroDraft.error
        ? html`<div class="dlg-error" role="alert">${zoteroDraft.error}</div>`
        : nothing}
    </div>`;
  }

  return html`<div class="zotero-stack">
    <div class="zotero-picker">
      <div class="dlg-label">${m.zoteroSourceLabel()}</div>
      <div class="dlg-inline-nowrap">
        <div class="zotero-picker-input">
          ${textInput({
            size: "sm",
            value: zoteroDraft.path,
            placeholder: m.zoteroSourcePlaceholder(),
            ariaLabel: m.zoteroSourceLabel(),
            disabled: zoteroDraft.loading,
            onInput: (val) => {
              zoteroDraft.path = val;
              zoteroDraft.error = "";
              onRefresh();
            },
          })}
        </div>
        ${isDesktopHost()
          ? button({
              label: m.zoteroBrowseBtn(),
              size: "sm",
              variant: "secondary",
              iconName: "folder",
              disabled: zoteroDraft.loading,
              onClick: async () => {
                const picked = await pickZoteroSourceHost();
                if (picked) {
                  zoteroDraft.path = picked;
                  zoteroDraft.error = "";
                  onRefresh();
                }
              },
            })
          : nothing}
      </div>
      <div class="dlg-note">${m.zoteroSourceHint()}</div>
    </div>

    <div class="zotero-picker">
      <div class="dlg-label">${m.zoteroDataDirLabel()}</div>
      <div class="dlg-inline-nowrap">
        <div class="zotero-picker-input">
          ${textInput({
            size: "sm",
            value: zoteroDraft.dataDir,
            placeholder: m.zoteroDataDirPlaceholder(),
            ariaLabel: m.zoteroDataDirLabel(),
            disabled: zoteroDraft.loading,
            onInput: (val) => {
              zoteroDraft.dataDir = val;
              onRefresh();
            },
          })}
        </div>
        ${isDesktopHost()
          ? button({
              label: m.zoteroBrowseBtn(),
              size: "sm",
              variant: "secondary",
              iconName: "folder",
              disabled: zoteroDraft.loading,
              onClick: async () => {
                const picked = await pickDirectoryHost(m.zoteroDataDirLabel());
                if (picked) {
                  zoteroDraft.dataDir = picked;
                  onRefresh();
                }
              },
            })
          : nothing}
      </div>
    </div>

    <div class="zotero-controls">
      <div class="dlg-inline">
        <span class="dlg-label">${m.importStorageLabel()}</span>
        ${segmentedControl({
          ariaLabel: m.importStorageLabel(),
          size: "sm",
          value: zoteroDraft.linkMode,
          options: [
            { value: "managed", label: m.importPolicyManaged() },
            { value: "linked", label: m.importPolicyLinked() },
          ],
          onChange: (next) => {
            zoteroDraft.linkMode = next;
            onRefresh();
          },
        })}
      </div>

      <div class="dlg-inline">
        <span class="dlg-label">${m.zoteroConflictLabel()}</span>
        ${segmentedControl({
          ariaLabel: m.zoteroConflictLabel(),
          size: "sm",
          value: zoteroDraft.conflictPolicy,
          options: [
            { value: "skip", label: m.zoteroConflictSkip() },
            { value: "keep_both", label: m.zoteroConflictKeepBoth() },
          ],
          onChange: (next) => {
            zoteroDraft.conflictPolicy = next;
            onRefresh();
          },
        })}
      </div>
    </div>

    ${settings.collections.length > 0
      ? html`<div class="import-target-bar">
          <span class="dlg-label">${m.importTargetFolderLabel()}</span>
          ${select({
            size: "sm",
            className: "import-target-select",
            ariaLabel: m.importTargetFolderLabel(),
            value: zoteroDraft.collectionId,
            disabled: zoteroDraft.loading,
            options: [
              { value: "", label: m.importNoFolderOption() },
              ...settings.collections.map((c) => ({ value: c.id, label: c.name })),
            ],
            onChange: (next) => {
              zoteroDraft.collectionId = next;
              onRefresh();
            },
          })}
        </div>`
      : nothing}

    <div class="zotero-toggles">
      ${toggle({
        checked: zoteroDraft.includeAnnotations,
        label: m.zoteroIncludeAnnotations(),
        ariaLabel: m.zoteroIncludeAnnotations(),
        disabled: zoteroDraft.loading,
        onToggle: (next) => {
          zoteroDraft.includeAnnotations = next;
          onRefresh();
        },
      })}
      ${toggle({
        checked: zoteroDraft.includeNotes,
        label: m.zoteroIncludeNotes(),
        ariaLabel: m.zoteroIncludeNotes(),
        disabled: zoteroDraft.loading,
        onToggle: (next) => {
          zoteroDraft.includeNotes = next;
          onRefresh();
        },
      })}
      ${toggle({
        checked: zoteroDraft.includeGroupLibraries,
        label: m.zoteroIncludeGroups(),
        ariaLabel: m.zoteroIncludeGroups(),
        disabled: zoteroDraft.loading,
        onToggle: (next) => {
          zoteroDraft.includeGroupLibraries = next;
          onRefresh();
        },
      })}
      ${toggle({
        checked: zoteroDraft.isPrivate,
        label: m.zoteroMarkPrivate(),
        ariaLabel: m.zoteroMarkPrivate(),
        disabled: zoteroDraft.loading,
        onToggle: (next) => {
          zoteroDraft.isPrivate = next;
          onRefresh();
        },
      })}
    </div>

    ${zoteroDraft.error
      ? html`<div class="dlg-error" role="alert">${zoteroDraft.error}</div>`
      : nothing}
  </div>`;
}

export function renderZoteroImportFooter(
  onRefresh: () => void,
  onClose: () => void,
): TemplateResult {
  const app = appStore.get();
  const { m } = useMessages();
  const canUseLocalPaths = isDesktopHost() || app.canExposePaths;

  if (!canUseLocalPaths) {
    return html`<span class="grow"></span>
      ${button({
        label: m.zoteroDoneBtn(),
        variant: "secondary",
        onClick: onClose,
      })}`;
  }

  if (zoteroDraft.stage === "running") {
    return html`<span class="dlg-note">${formatProgressPhaseLabel(m)}</span>
      <span class="grow"></span>
      ${button({
        label: m.zoteroCancelImportBtn(),
        variant: "danger",
        disabled: !zoteroDraft.jobId || zoteroDraft.canceling,
        onClick: () => void cancelZoteroImport(onRefresh),
      })}`;
  }

  if (zoteroDraft.stage === "result") {
    return html`<span class="grow"></span>
      ${button({
        label: m.zoteroBackToOptionsBtn(),
        variant: "secondary",
        onClick: () => {
          zoteroDraft.stage = "configure";
          zoteroDraft.preview = null;
          zoteroDraft.result = null;
          zoteroDraft.error = "";
          zoteroDraft.planChanged = false;
          onRefresh();
        },
      })}
      ${zoteroDraft.planChanged
        ? button({
            label: m.zoteroRerunPreviewBtn(),
            variant: "primary",
            disabled: zoteroDraft.loading,
            onClick: () => void runZoteroPreview(onRefresh),
          })
        : button({
            label: m.zoteroDoneBtn(),
            variant: "primary",
            onClick: onClose,
          })}`;
  }

  if (zoteroDraft.stage === "preview" && zoteroDraft.preview) {
    const toImport = zoteroDraft.preview.counts.toImport ?? 0;
    return html`${button({
        label: m.zoteroBackToOptionsBtn(),
        variant: "secondary",
        disabled: zoteroDraft.loading,
        onClick: () => {
          zoteroDraft.stage = "configure";
          zoteroDraft.error = "";
          onRefresh();
        },
      })}
      <span class="grow"></span>
      ${button({
        label: m.settingsCancel(),
        variant: "secondary",
        disabled: zoteroDraft.loading,
        onClick: onClose,
      })}
      ${button({
        label: zoteroDraft.loading ? m.zoteroImportingBtn() : m.zoteroStartImportBtn(toImport),
        variant: "primary",
        iconName: zoteroDraft.loading ? undefined : "check",
        disabled: zoteroDraft.loading || toImport === 0,
        onClick: () => void runZoteroCommit(onRefresh),
      })}`;
  }

  return html`<span class="grow"></span>
    ${button({
      label: m.settingsCancel(),
      variant: "secondary",
      disabled: zoteroDraft.loading,
      onClick: onClose,
    })}
    ${button({
      label: zoteroDraft.loading ? m.zoteroPreviewingBtn() : m.zoteroPreviewBtn(),
      variant: "primary",
      disabled: zoteroDraft.loading || !zoteroDraft.path.trim(),
      onClick: () => void runZoteroPreview(onRefresh),
    })}`;
}

import { html, nothing, type TemplateResult } from "lit-html";
import "./mergeDialog.css";
import { formatOpError, getOpClient } from "../../../api/client";
import { parseOpError } from "../../../api/ops.gen";
import type {
  MergeExtractionEditConflict,
  MergeExtractionEditResolution,
  PaperGetOut,
  PaperSummaryView,
} from "../../../api/ops.gen";
import { showToast } from "../../../shell/app";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import { registerModalOverlay } from "../../../ui/overlay";
import { createStore } from "../../../ui/store";
import {
  formatPaperCreators,
  libraryStore,
  loadLibrary,
  reloadDetailIfSelected,
  selectPaper,
} from "../state/library";
import { badge } from "../../../ui/badge";
import { button, textInput, toggle } from "../../../ui/controls";
import { dialog, openDialogFocus, restoreDialogFocus } from "../../../ui/dialog";
import { icon } from "../../../ui/icons";
import { sanitizePaperText } from "../../../ui/sanitizer";
import {
  formatDuplicateReasonLabel,
  formatPaperStatusLabel,
  formatReadStatusLabel,
  useMessages,
} from "../../../i18n/i18n";
import { formatVenueBadge } from "../../../ui/venue";

export interface MergeFieldDef {
  sqlCol: string;
  label: () => string;
  read: (p: PaperGetOut) => string;
  fieldSourceKey?: string;
}

function getMergeFieldDefs(): MergeFieldDef[] {
  const { m } = useMessages();
  return [
    { sqlCol: "title", label: () => m.mergeFieldTitle(), read: (p) => p.title || "", fieldSourceKey: "title" },
    {
      sqlCol: "creators",
      label: () => m.mergeFieldCreators(),
      read: (p) => formatPaperCreators(p.creators),
      fieldSourceKey: "creators",
    },
    {
      sqlCol: "year",
      label: () => m.mergeFieldYear(),
      read: (p) => (p.year != null ? String(p.year) : ""),
      fieldSourceKey: "year",
    },
    { sqlCol: "date", label: () => m.mergeFieldDate(), read: (p) => p.date || "", fieldSourceKey: "date" },
    { sqlCol: "venue", label: () => m.mergeFieldVenue(), read: (p) => p.venue || "", fieldSourceKey: "venue" },
    {
      sqlCol: "venue_short",
      label: () => m.mergeFieldVenueShort(),
      read: (p) => p.venueShort || "",
      fieldSourceKey: "venue_short",
    },
    { sqlCol: "volume", label: () => m.mergeFieldVolume(), read: (p) => p.volume || "", fieldSourceKey: "volume" },
    { sqlCol: "issue", label: () => m.mergeFieldIssue(), read: (p) => p.issue || "", fieldSourceKey: "issue" },
    { sqlCol: "pages", label: () => m.mergeFieldPages(), read: (p) => p.pages || "", fieldSourceKey: "pages" },
    {
      sqlCol: "publisher",
      label: () => m.mergeFieldPublisher(),
      read: (p) => p.publisher || "",
      fieldSourceKey: "publisher",
    },
    { sqlCol: "doi", label: () => m.mergeFieldDoi(), read: (p) => p.doi || "", fieldSourceKey: "doi" },
    {
      sqlCol: "arxiv_id",
      label: () => m.mergeFieldArxiv(),
      read: (p) => p.arxivId || "",
      fieldSourceKey: "arxiv_id",
    },
    { sqlCol: "pmid", label: () => m.mergeFieldPmid(), read: (p) => p.pmid || "", fieldSourceKey: "pmid" },
    { sqlCol: "url", label: () => m.mergeFieldUrl(), read: (p) => p.url || "", fieldSourceKey: "url" },
    {
      sqlCol: "language",
      label: () => m.mergeFieldLanguage(),
      read: (p) => p.language || "",
      fieldSourceKey: "language",
    },
    { sqlCol: "type", label: () => m.mergeFieldType(), read: (p) => p.type || "", fieldSourceKey: "type" },
    {
      sqlCol: "status",
      label: () => m.mergeFieldStatus(),
      read: (p) => formatPaperStatusLabel(p.status, m),
    },
    {
      sqlCol: "abstract",
      label: () => m.mergeFieldAbstract(),
      read: (p) => p.abstract || "",
      fieldSourceKey: "abstract",
    },
    { sqlCol: "rating", label: () => m.mergeFieldRating(), read: (p) => String(p.rating ?? 0) },
    {
      sqlCol: "flagged",
      label: () => m.mergeFieldFlagged(),
      read: (p) => (p.flagged ? m.valueYes() : m.valueNo()),
    },
    {
      sqlCol: "private",
      label: () => m.mergeFieldPrivate(),
      read: (p) => (p.private ? m.valueYes() : m.valueNo()),
    },
    {
      sqlCol: "read_status",
      label: () => m.mergeFieldReadStatus(),
      read: (p) => formatReadStatusLabel(p.readStatus, m),
    },
  ];
}

export interface MergeDialogState {
  keepId: string | null;
  sourceId: string | null;
  keepPaper: PaperGetOut | null;
  sourcePaper: PaperGetOut | null;
  takeFromSource: Set<string>;
  conflicts: MergeExtractionEditConflict[];
  editChoices: Map<string, "keep" | "source">;
  planToken: string;
  onlyDiffs: boolean;
  loading: boolean;
  submitting: boolean;
  revisionStale: boolean;
  error: string | null;
  pickerQuery: string;
  pickerItems: PaperSummaryView[];
  pickerLoading: boolean;
  loadedPairKey: string;
}

const state: MergeDialogState = {
  keepId: null,
  sourceId: null,
  keepPaper: null,
  sourcePaper: null,
  takeFromSource: new Set<string>(),
  conflicts: [],
  editChoices: new Map<string, "keep" | "source">(),
  planToken: "",
  onlyDiffs: true,
  loading: false,
  submitting: false,
  revisionStale: false,
  error: null,
  pickerQuery: "",
  pickerItems: [],
  pickerLoading: false,
  loadedPairKey: "",
};

let loadEpoch = 0;

export const mergeDialogStore = createStore<{ keepId: string; sourceId?: string } | null>(null);

export function getMergeDialogTarget(): { keepId: string; sourceId?: string } | null {
  return mergeDialogStore.get();
}

export function openMergeDialog(keepId: string, sourceId?: string): void {
  if (!keepId) return;
  mergeDialogStore.set({ keepId, sourceId });
  openDialogFocus();
}

export function closeMergeDialog(): void {
  if (!mergeDialogStore.get() || state.submitting) return;
  resetMergeDialogState();
  mergeDialogStore.set(null);
  restoreDialogFocus();
}

export function getMergeDialogState(): MergeDialogState {
  return state;
}

export function resetMergeDialogState(): void {
  loadEpoch++;
  state.keepId = null;
  state.sourceId = null;
  state.keepPaper = null;
  state.sourcePaper = null;
  state.takeFromSource = new Set<string>();
  state.conflicts = [];
  state.editChoices = new Map<string, "keep" | "source">();
  state.planToken = "";
  state.onlyDiffs = true;
  state.loading = false;
  state.submitting = false;
  state.revisionStale = false;
  state.error = null;
  state.pickerQuery = "";
  state.pickerItems = [];
  state.pickerLoading = false;
  state.loadedPairKey = "";
}

registerLibraryScopedReset(() => {
  resetMergeDialogState();
  mergeDialogStore.set(null);
});

registerModalOverlay("library.mergeDialog", () => Boolean(mergeDialogStore.get()));

function conflictKey(c: MergeExtractionEditConflict): string {
  return `${c.schemaId}\u0000${c.path}`;
}

export function resolveMergeEditConflict(
  schemaId: string,
  path: string,
  choice: "keep" | "source",
): void {
  state.editChoices.set(`${schemaId}\u0000${path}`, choice);
}

export async function loadMergeTargetCandidates(query: string, excludeId: string, onRefresh?: () => void): Promise<void> {
  state.pickerLoading = true;
  onRefresh?.();
  try {
    const client = getOpClient();
    const trimmed = query.trim();
    if (trimmed) {
      const res = await client.paper.search({ query: trimmed, page: { limit: 20 } });
      state.pickerItems = (res.data ?? [])
        .filter((h) => h.paperId !== excludeId)
        .map((h) => ({
          id: h.paperId,
          seq: 0,
          revision: 0,
          status: "ok",
          type: "article",
          title: h.title,
          year: h.year,
          venue: h.venue ?? "",
          venueShort: "",
          rating: 0,
          flagged: false,
          private: false,
          readStatus: "unread",
          addedAt: 0,
          updatedAt: 0,
          creators: h.authors.map((a) => ({ family: a, given: "", role: "author" })),
          tags: [],
          collections: [],
          hasPdf: Boolean(h.file),
        }));
    } else {
      const res = await client.paper.list({ sort: "addedDesc", page: { limit: 25 } });
      state.pickerItems = (res.data ?? []).filter((p) => p.id !== excludeId);
    }
  } catch (err) {
    state.error = formatOpError(err);
  } finally {
    state.pickerLoading = false;
    onRefresh?.();
  }
}

export async function loadMergePreview(
  keepId: string,
  sourceId: string,
  onRefresh?: () => void,
): Promise<void> {
  const epoch = ++loadEpoch;
  state.keepId = keepId;
  state.sourceId = sourceId;
  state.loadedPairKey = `${keepId}:${sourceId}`;
  state.loading = true;
  state.revisionStale = false;
  state.error = null;
  state.takeFromSource = new Set<string>();
  state.editChoices = new Map<string, "keep" | "source">();
  onRefresh?.();

  try {
    const client = getOpClient();
    const [keepRes, srcRes, dryRes] = await Promise.all([
      client.paper.get({ selector: { id: keepId } }),
      client.paper.get({ selector: { id: sourceId } }),
      client.paper.merge({ dryRun: true, keepId, sourceId }),
    ]);
    if (epoch !== loadEpoch) return;
    state.keepPaper = keepRes;
    state.sourcePaper = srcRes;
    state.conflicts = dryRes.conflicts ?? [];
    state.planToken = dryRes.planToken ?? "";
    state.loading = false;
    onRefresh?.();
  } catch (err) {
    if (epoch !== loadEpoch) return;
    state.loading = false;
    state.error = formatOpError(err);
    onRefresh?.();
  }
}

export async function swapMergePapers(onRefresh?: () => void): Promise<void> {
  if (!state.keepId || !state.sourceId || state.loading || state.submitting) return;
  await loadMergePreview(state.sourceId, state.keepId, onRefresh);
}

export async function confirmMergeTransaction(onRefresh?: () => void): Promise<boolean> {
  if (!state.keepId || !state.sourceId || !state.keepPaper || !state.sourcePaper || !state.planToken) {
    return false;
  }
  for (const c of state.conflicts) {
    if (!state.editChoices.has(conflictKey(c))) {
      return false;
    }
  }
  const { m } = useMessages();
  state.submitting = true;
  state.error = null;
  state.revisionStale = false;
  onRefresh?.();

  const takeList = Array.from(state.takeFromSource);
  const resolutions: MergeExtractionEditResolution[] = state.conflicts.map((c) => ({
    schemaId: c.schemaId,
    path: c.path,
    choice: state.editChoices.get(conflictKey(c)) ?? "keep",
  }));

  try {
    const client = getOpClient();
    await client.paper.merge({
      dryRun: false,
      planToken: state.planToken,
      keepId: state.keepId,
      sourceId: state.sourceId,
      takeFromSource: takeList,
      extractionEditResolutions: resolutions,
    });

    const keptId = state.keepId;
    showToast(m.mergeSuccessToast(), "ok");
    state.submitting = false;
    closeMergeDialog();
    selectPaper(keptId);
    await Promise.all([reloadDetailIfSelected(keptId), loadLibrary(true, { preserveSelection: true })]);
    return true;
  } catch (err) {
    state.submitting = false;
    const parsed = parseOpError(err);
    if (parsed.code === "planChanged" || parsed.code === "revisionConflict") {
      state.revisionStale = true;
      state.error = m.mergeRevisionChangedError();
    } else {
      state.error = formatOpError(err);
    }
    onRefresh?.();
    return false;
  }
}

function renderPaperSideCard(
  paper: PaperGetOut,
  roleLabel: string,
  isKept: boolean,
  onSelectAsKept: () => void,
): TemplateResult {
  const { m } = useMessages();
  const meta =
    [formatPaperCreators(paper.creators), formatVenueBadge(paper.venue, paper.venueShort, paper.year).text]
      .filter(Boolean)
      .join(" · ") || m.detailNoAuthors();
  return html`<button
    type="button"
    class="merge-side-card ${isKept ? "is-kept" : ""}"
    aria-pressed=${isKept ? "true" : "false"}
    @click=${onSelectAsKept}
  >
    <div class="dlg-inline">
      ${badge({ label: roleLabel, tone: isKept ? "accent" : "default" })}
      <span class="mono dlg-note" data-allow-hash="true">${paper.citationKey || paper.id.slice(0, 8)}</span>
      <span class="grow"></span>
      <span class="mono dlg-note">${m.revisionLabel(paper.revision)}</span>
    </div>
    <div class="merge-side-title">${sanitizePaperText(paper.title)}</div>
    <div class="dlg-note ui-truncate ui-truncate-1" title=${meta}>${meta}</div>
  </button>`;
}

export function renderMergeDialog(onRefresh: () => void): TemplateResult | typeof nothing {
  const target = mergeDialogStore.get();
  if (!target) return nothing;

  const { m } = useMessages();
  const lib = libraryStore.get();

  if (state.keepId !== target.keepId && state.sourceId !== target.keepId) {
    if (target.sourceId) {
      void loadMergePreview(target.keepId, target.sourceId, onRefresh);
    } else if (state.loadedPairKey !== `${target.keepId}:pick`) {
      state.keepId = target.keepId;
      state.sourceId = null;
      state.keepPaper = lib.detailPaper?.id === target.keepId ? lib.detailPaper : null;
      state.sourcePaper = null;
      state.loadedPairKey = `${target.keepId}:pick`;
      void loadMergeTargetCandidates("", target.keepId, onRefresh);
    }
  } else if (target.sourceId && state.loadedPairKey !== `${target.keepId}:${target.sourceId}` && !state.loading) {
    if (state.loadedPairKey !== `${target.sourceId}:${target.keepId}`) {
      void loadMergePreview(target.keepId, target.sourceId, onRefresh);
    }
  }

  const close = () => {
    if (state.submitting) return;
    resetMergeDialogState();
    closeMergeDialog();
  };

  if (!state.sourceId) {
    const dups = lib.detailDuplicates;
    const dupIds = new Set(dups.map((d) => d.paperId));
    const otherItems = state.pickerItems.filter((p) => !dupIds.has(p.id));

    const content = html`<div class="dlg-stack">
      <div class="dlg-slot">
        <span class="dlg-label">${m.mergePickTargetLabel()}</span>
        ${textInput({
          value: state.pickerQuery,
          placeholder: m.mergePickTargetPlaceholder(),
          ariaLabel: m.mergePickTargetPlaceholder(),
          dialogFocus: true,
          onInput: (val) => {
            state.pickerQuery = val;
            void loadMergeTargetCandidates(val, target.keepId, onRefresh);
          },
        })}
      </div>

      ${dups.length > 0
        ? html`<div class="dlg-slot">
            <span class="dlg-label">${m.mergeDuplicatesBannerTitle(dups.length)}</span>
            <div class="cand-entries">
              ${dups.map(
                (d) => html`<button
                  type="button"
                  class="cand-entry"
                  @click=${() => void loadMergePreview(target.keepId, d.paperId, onRefresh)}
                >
                  <div class="dlg-inline">
                    <span class="cand-title">${sanitizePaperText(d.title)}</span>
                    ${badge({ label: formatDuplicateReasonLabel(d.reason, m), tone: "warn" })}
                  </div>
                  <div class="cand-meta">
                    ${d.year ? html`<span class="tnum">${d.year}</span>` : nothing}
                    ${d.doi ? html`<span class="mono">DOI:${d.doi}</span>` : nothing}
                    ${d.arxivId ? html`<span class="mono">arXiv:${d.arxivId}</span>` : nothing}
                  </div>
                </button>`,
              )}
            </div>
          </div>`
        : nothing}

      <div class="cand-entries">
        ${state.pickerLoading
          ? html`<div class="dlg-empty">${m.backendLoading()}</div>`
          : otherItems.length === 0
            ? html`<div class="dlg-empty">${m.candidatesEmpty()}</div>`
            : otherItems.map(
                (p) => html`<button
                  type="button"
                  class="cand-entry"
                  @click=${() => void loadMergePreview(target.keepId, p.id, onRefresh)}
                >
                  <div class="dlg-inline">
                    <span class="cand-title">${sanitizePaperText(p.title)}</span>
                    ${p.year ? badge({ label: String(p.year) }) : nothing}
                  </div>
                  <div class="cand-meta">
                    <span>${formatPaperCreators(p.creators) || m.detailNoAuthors()}</span>
                    ${p.citationKey
                      ? html`<span class="mono" data-allow-hash="true">· ${p.citationKey}</span>`
                      : nothing}
                  </div>
                </button>`,
              )}
      </div>
    </div>`;

    return dialog({
      open: true,
      title: m.mergeDialogTitle(),
      ariaLabel: m.mergeDialogTitle(),
      closeLabel: m.dismissBtn(),
      size: "lg",
      onClose: close,
      content,
      footer: html`
        <span class="grow"></span>
        ${button({ label: m.settingsCancel(), variant: "secondary", onClick: close })}
      `,
    });
  }

  const keep = state.keepPaper;
  const src = state.sourcePaper;
  const fields = getMergeFieldDefs();
  const visibleFields = keep && src
    ? fields.filter((f) => !state.onlyDiffs || f.read(keep) !== f.read(src))
    : [];
  const allConflictsResolved = state.conflicts.every((c) => state.editChoices.has(conflictKey(c)));

  const content = html`<div class="dlg-stack">
    ${state.error
      ? html`<div class="warn-box">
          <div class="dlg-inline-nowrap">
            ${icon("circle-x", 14)}
            <span class="grow dlg-error">${state.error}</span>
            ${state.revisionStale && state.keepId && state.sourceId
              ? button({
                  label: m.mergeReloadPreviewBtn(),
                  size: "sm",
                  variant: "secondary",
                  onClick: () => void loadMergePreview(state.keepId!, state.sourceId!, onRefresh),
                })
              : nothing}
          </div>
        </div>`
      : nothing}

    ${state.loading || !keep || !src
      ? html`<div class="dlg-empty">${m.backendLoading()}</div>`
      : html`<div class="dlg-stack">
          <div class="merge-sides">
            ${renderPaperSideCard(keep, m.mergeKeepChoiceLabel(), true, () => {})}
            ${renderPaperSideCard(src, m.mergeSourceChoiceLabel(), false, () => void swapMergePapers(onRefresh))}
          </div>

          <div class="dlg-inline">
            <span class="dlg-note" data-allow-hash="true">
              ${keep.citationKey
                ? m.mergeCiteKeyHint(keep.citationKey)
                : m.mergeCiteKeyGeneratedHint()}
            </span>
            <span class="grow"></span>
            ${button({
              label: m.mergeSwapBtn(),
              size: "xs",
              variant: "secondary",
              iconName: "rotate-ccw",
              disabled: state.loading || state.submitting,
              onClick: () => void swapMergePapers(onRefresh),
            })}
            <div class="dlg-inline">
              ${toggle({
                checked: state.onlyDiffs,
                ariaLabel: m.mergeOnlyDiffsToggle(),
                onToggle: (next) => {
                  state.onlyDiffs = next;
                  onRefresh();
                },
              })}
              <span class="dlg-label">${m.mergeOnlyDiffsToggle()}</span>
            </div>
          </div>

          <div class="merge-table-wrap">
            <table class="merge-tbl">
              <thead>
                <tr>
                  <th class="merge-col-name">${m.mergeColField()}</th>
                  <th>${m.mergeColKept()}</th>
                  <th>${m.mergeColSource()}</th>
                  <th>${m.mergeColResult()}</th>
                </tr>
              </thead>
              <tbody>
                ${visibleFields.map((f) => {
                  const kv = f.read(keep);
                  const sv = f.read(src);
                  const useSrc = state.takeFromSource.has(f.sqlCol);
                  const resultVal = useSrc ? sv : kv;
                  const keepLocked = Boolean(
                    f.fieldSourceKey && keep.fieldSources?.[f.fieldSourceKey] === "user",
                  );
                  const srcLocked = Boolean(
                    f.fieldSourceKey && src.fieldSources?.[f.fieldSourceKey] === "user",
                  );
                  return html`<tr>
                    <td class="merge-col-name">${f.label()}</td>
                    <td>
                      <label class="merge-choice ${!useSrc ? "is-chosen" : ""}">
                        <input
                          type="radio"
                          name=${`mf-${f.sqlCol}`}
                          .checked=${!useSrc}
                          ?disabled=${state.submitting}
                          @change=${() => {
                            state.takeFromSource.delete(f.sqlCol);
                            onRefresh();
                          }}
                        />
                        <span class="merge-val">
                          ${kv ? sanitizePaperText(kv) : html`<span class="dlg-note">${m.settingsValueNotSet()}</span>`}
                        </span>
                        ${keepLocked ? badge({ label: m.mergeUserLockedBadge(), tone: "accent" }) : nothing}
                      </label>
                    </td>
                    <td>
                      <label class="merge-choice ${useSrc ? "is-chosen" : ""}">
                        <input
                          type="radio"
                          name=${`mf-${f.sqlCol}`}
                          .checked=${useSrc}
                          ?disabled=${state.submitting}
                          @change=${() => {
                            state.takeFromSource.add(f.sqlCol);
                            onRefresh();
                          }}
                        />
                        <span class="merge-val">
                          ${sv ? sanitizePaperText(sv) : html`<span class="dlg-note">${m.settingsValueNotSet()}</span>`}
                        </span>
                        ${srcLocked ? badge({ label: m.mergeUserLockedBadge(), tone: "accent" }) : nothing}
                      </label>
                    </td>
                    <td class="merge-col-result">
                      <span class="merge-val">
                        ${resultVal ? sanitizePaperText(resultVal) : html`<span class="dlg-note">${m.settingsValueNotSet()}</span>`}
                      </span>
                    </td>
                  </tr>`;
                })}
              </tbody>
            </table>
          </div>

          <div class="merge-conflicts-box">
            <strong>${m.mergeCardConflictsTitle(state.conflicts.length)}</strong>
            ${state.conflicts.length === 0
              ? html`<div class="dlg-note">${m.mergeNoCardConflicts()}</div>`
              : html`<div class="dlg-note">${m.mergeCardConflictsDesc()}</div>
                  <div class="dlg-stack">
                    ${state.conflicts.map((c) => {
                      const key = conflictKey(c);
                      const chosen = state.editChoices.get(key);
                      const kVal = c.keep.value ?? c.keep.op;
                      const sVal = c.source.value ?? c.source.op;
                      return html`<div class="merge-conflict-card">
                        <div class="mono dlg-label">${c.schemaId} · ${c.path}</div>
                        <div class="merge-conflict-opts">
                          <label class="merge-choice ${chosen === "keep" ? "is-chosen" : ""}">
                            <input
                              type="radio"
                              name=${`mc-${key}`}
                              .checked=${chosen === "keep"}
                              ?disabled=${state.submitting}
                              @change=${() => {
                                state.editChoices.set(key, "keep");
                                onRefresh();
                              }}
                            />
                            <span><strong>${m.mergeColKept()}:</strong> ${sanitizePaperText(kVal)}</span>
                          </label>
                          <label class="merge-choice ${chosen === "source" ? "is-chosen" : ""}">
                            <input
                              type="radio"
                              name=${`mc-${key}`}
                              .checked=${chosen === "source"}
                              ?disabled=${state.submitting}
                              @change=${() => {
                                state.editChoices.set(key, "source");
                                onRefresh();
                              }}
                            />
                            <span><strong>${m.mergeColSource()}:</strong> ${sanitizePaperText(sVal)}</span>
                          </label>
                        </div>
                      </div>`;
                    })}
                  </div>`}
          </div>

          <div class="card-callout">
            <span>
              ${m.mergeAssetsSummary(
                keep.attachments?.length ?? 0,
                src.attachments?.length ?? 0,
                keep.notes?.length ?? 0,
                src.notes?.length ?? 0,
              )}
            </span>
          </div>
        </div>`}
  </div>`;

  const footer = html`
    <span class="grow"></span>
    ${button({
      label: m.settingsCancel(),
      variant: "secondary",
      disabled: state.submitting,
      onClick: close,
    })}
    ${button({
      label: state.submitting ? m.mergeSubmittingBtn() : m.mergeConfirmBtn(),
      variant: "primary",
      iconName: "check",
      disabled:
        state.loading ||
        state.submitting ||
        !keep ||
        !src ||
        !allConflictsResolved ||
        state.revisionStale,
      onClick: () => void confirmMergeTransaction(onRefresh),
    })}
  `;

  return dialog({
    open: true,
    title: m.mergeDialogTitle(),
    ariaLabel: m.mergeDialogTitle(),
    closeLabel: m.dismissBtn(),
    size: "lg",
    onClose: state.submitting ? undefined : close,
    content,
    footer,
  });
}

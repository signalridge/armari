import { html, nothing, type TemplateResult } from "lit-html";
import "./metadataCandidates.css";
import { formatOpError, getOpClient } from "../../../api/client";
import { parseOpError, type MetadataCandidateView, type ScholarFallbackHint } from "../../../api/ops.gen";
import { appStore, showToast } from "../../../shell/app";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import { registerModalOverlay } from "../../../ui/overlay";
import { createStore } from "../../../ui/store";
import {
  formatPaperCreators,
  libraryStore,
  loadLibrary,
  reloadDetailIfSelected,
  rejectPaperCandidates,
} from "../../library/state";
import { badge } from "../../../ui/badge";
import { button, textInput, toggle } from "../../../ui/controls";
import { dialog, openDialogFocus, restoreDialogFocus } from "../../../ui/dialog";
import { icon } from "../../../ui/icons";
import { sanitizePaperText } from "../../../ui/sanitizer";
import { formatCandidateQueryKindLabel, formatProviderDisplayName, useMessages } from "../../../i18n/i18n";
import { formatVenueBadge } from "../../../ui/venue";

export interface CandidatesDialogState {
  paperId: string | null;
  fetchedRevision: number | null;
  loading: boolean;
  applying: boolean;
  error: string | null;
  blockedReason: string;
  titleSearchSkipped: boolean;
  sourcesAttempted: string[];
  warnings: string[];
  candidates: MetadataCandidateView[];
  selectedIndex: number;
  resetExternalFields: boolean;
  manualDoi: string;
  manualArxiv: string;
  manualTitle: string;
  loadedForPaperId: string | null;
  scholarFallback: ScholarFallbackHint | null;
  scholarDisclosureOpen: boolean;
  scholarOpening: boolean;
}

const state: CandidatesDialogState = {
  paperId: null,
  fetchedRevision: null,
  loading: false,
  applying: false,
  error: null,
  blockedReason: "",
  titleSearchSkipped: false,
  sourcesAttempted: [],
  warnings: [],
  candidates: [],
  selectedIndex: 0,
  resetExternalFields: true,
  manualDoi: "",
  manualArxiv: "",
  manualTitle: "",
  loadedForPaperId: null,
  scholarFallback: null,
  scholarDisclosureOpen: false,
  scholarOpening: false,
};

let fetchEpoch = 0;

export const candidatesDialogStore = createStore<{ paperId: string | null }>({ paperId: null });

export function getCandidatesPaperId(): string | null {
  return candidatesDialogStore.get().paperId;
}

export function openCandidatesDialog(paperId: string): void {
  if (!paperId) return;
  candidatesDialogStore.set({ paperId });
  openDialogFocus();
}

export function closeCandidatesDialog(): void {
  if (!candidatesDialogStore.get().paperId || state.applying) return;
  resetCandidatesDialogState();
  candidatesDialogStore.set({ paperId: null });
  restoreDialogFocus();
}

export function getCandidatesDialogState(): CandidatesDialogState {
  return state;
}

export function resetCandidatesDialogState(): void {
  fetchEpoch++;
  state.paperId = null;
  state.fetchedRevision = null;
  state.loading = false;
  state.applying = false;
  state.error = null;
  state.blockedReason = "";
  state.titleSearchSkipped = false;
  state.sourcesAttempted = [];
  state.warnings = [];
  state.candidates = [];
  state.selectedIndex = 0;
  state.resetExternalFields = true;
  state.manualDoi = "";
  state.manualArxiv = "";
  state.manualTitle = "";
  state.loadedForPaperId = null;
  state.scholarFallback = null;
  state.scholarDisclosureOpen = false;
  state.scholarOpening = false;
}

registerLibraryScopedReset(() => {
  resetCandidatesDialogState();
  candidatesDialogStore.set({ paperId: null });
});

registerModalOverlay("import.candidatesDialog", () => Boolean(candidatesDialogStore.get().paperId));

export async function loadMetadataCandidates(
  paperId: string,
  overrides?: { doi?: string; arxivId?: string; queryTitle?: string },
  onRefresh?: () => void,
): Promise<void> {
  const epoch = ++fetchEpoch;
  state.paperId = paperId;
  state.loadedForPaperId = paperId;
  state.loading = true;
  state.error = null;
  onRefresh?.();

  try {
    const res = await getOpClient().metadata.candidates({
      selector: { id: paperId },
      doi: overrides?.doi?.trim() || undefined,
      arxivId: overrides?.arxivId?.trim() || undefined,
      queryTitle: overrides?.queryTitle?.trim() || undefined,
    });
    if (epoch !== fetchEpoch) return;
    state.fetchedRevision = res.paperRevision;
    state.blockedReason = res.blockedReason ?? "";
    state.titleSearchSkipped = Boolean(res.titleSearchSkipped);
    state.sourcesAttempted = res.sourcesAttempted ?? [];
    state.warnings = res.warnings ?? [];
    state.candidates = res.candidates ?? [];
    state.scholarFallback = res.scholarFallback ?? null;
    state.scholarDisclosureOpen = false;
    state.selectedIndex = 0;
    state.loading = false;
    onRefresh?.();
  } catch (err) {
    if (epoch !== fetchEpoch) return;
    state.loading = false;
    state.error = formatOpError(err);
    onRefresh?.();
  }
}

export async function applySelectedMetadataCandidate(onRefresh?: () => void): Promise<boolean> {
  if (!state.paperId || state.fetchedRevision === null) return false;
  const cand = state.candidates[state.selectedIndex];
  if (!cand) return false;
  const { m } = useMessages();
  const detail = libraryStore.get().detailPaper;
  if (detail && detail.id === state.paperId && detail.revision !== state.fetchedRevision) {
    state.error = m.candidatesStaleBanner(state.fetchedRevision, detail.revision);
    onRefresh?.();
    return false;
  }

  state.applying = true;
  state.error = null;
  onRefresh?.();

  try {
    await getOpClient().metadata.apply({
      selector: { id: state.paperId },
      expectedRevision: state.fetchedRevision,
      candidateToken: cand.candidateToken,
      candidate: cand,
      resetExternalFields: state.resetExternalFields,
    });
    const targetId = state.paperId;
    showToast(m.candidatesAppliedToast(), "ok");
    resetCandidatesDialogState();
    closeCandidatesDialog();
    await Promise.all([reloadDetailIfSelected(targetId), loadLibrary(true, { preserveSelection: true })]);
    return true;
  } catch (err) {
    state.applying = false;
    const parsed = parseOpError(err);
    state.error = formatOpError(err);
    if (parsed.code === "planChanged" || parsed.code === "revisionConflict") {
      void reloadDetailIfSelected(state.paperId);
    }
    onRefresh?.();
    return false;
  }
}

export async function rejectAllMetadataCandidates(onRefresh?: () => void): Promise<boolean> {
  if (!state.paperId || state.fetchedRevision === null) return false;
  const { m } = useMessages();
  const lib = libraryStore.get();
  const curPaper = lib.detailPaper?.id === state.paperId ? lib.detailPaper : null;
  if (curPaper && curPaper.revision !== state.fetchedRevision) {
    state.error = m.candidatesStaleBanner(state.fetchedRevision, curPaper.revision);
    onRefresh?.();
    return false;
  }

  let paperRecord = curPaper;
  if (!paperRecord) {
    try {
      paperRecord = await getOpClient().paper.get({ selector: { id: state.paperId } });
    } catch (err) {
      state.error = formatOpError(err);
      onRefresh?.();
      return false;
    }
    if (paperRecord.revision !== state.fetchedRevision) {
      state.error = m.candidatesStaleBanner(state.fetchedRevision, paperRecord.revision);
      onRefresh?.();
      return false;
    }
  }

  const hasPersisted =
    paperRecord.extra?.needs_review_candidates !== undefined ||
    paperRecord.extra?.needs_review_reason !== undefined;

  state.error = null;
  if (hasPersisted) {
    state.applying = true;
    onRefresh?.();
    const ok = await rejectPaperCandidates(state.paperId, state.fetchedRevision);
    state.applying = false;
    if (!ok) {
      onRefresh?.();
      return false;
    }
    state.fetchedRevision = libraryStore.get().detailPaper?.revision ?? state.fetchedRevision;
  } else {
    showToast(m.candidatesRejectedToast(), "info");
  }

  state.candidates = [];
  state.selectedIndex = 0;
  onRefresh?.();
  return true;
}

export function requestScholarFallbackDisclosure(onRefresh?: () => void): void {
  state.scholarDisclosureOpen = true;
  onRefresh?.();
}

export async function confirmScholarFallbackSearch(onRefresh?: () => void): Promise<boolean> {
  const paperId = state.paperId;
  if (!paperId) return false;
  const app = appStore.get();
  const curPaper = libraryStore.get().detailPaper?.id === paperId ? libraryStore.get().detailPaper : null;
  const title = state.scholarFallback?.title || state.manualTitle.trim() || curPaper?.title || "";
  if (!title) return false;

  state.scholarOpening = true;
  onRefresh?.();
  try {
    const isWeb = app.headless || !app.canExposePaths;
    const res = await getOpClient().scholar.search({
      paper: { id: paperId },
      title,
      confirm: true,
      openBrowser: !isWeb,
    });
    if (!res.opened && res.url && typeof window !== "undefined") {
      window.open(res.url, "_blank", "noopener,noreferrer");
    }
    state.scholarDisclosureOpen = false;
    return true;
  } catch (err) {
    state.error = formatOpError(err);
    return false;
  } finally {
    state.scholarOpening = false;
    onRefresh?.();
  }
}

export function renderMetadataCandidatesDialog(onRefresh: () => void): TemplateResult | typeof nothing {
  const paperId = candidatesDialogStore.get().paperId;
  if (!paperId) return nothing;

  if (state.loadedForPaperId !== paperId && !state.loading) {
    const detail = libraryStore.get().detailPaper;
    state.manualDoi = detail?.id === paperId ? detail.doi ?? "" : "";
    state.manualArxiv = detail?.id === paperId ? detail.arxivId ?? "" : "";
    state.manualTitle = "";
    void loadMetadataCandidates(paperId, undefined, onRefresh);
  }

  const lib = libraryStore.get();
  const curPaper = lib.detailPaper?.id === paperId ? lib.detailPaper : null;
  const { m } = useMessages();
  const isStaleRevision =
    curPaper !== null &&
    state.fetchedRevision !== null &&
    curPaper.revision !== state.fetchedRevision;

  const close = () => {
    if (state.applying) return;
    resetCandidatesDialogState();
    closeCandidatesDialog();
  };

  const triggerManualRefetch = () => {
    void loadMetadataCandidates(
      paperId,
      {
        doi: state.manualDoi,
        arxivId: state.manualArxiv,
        queryTitle: state.manualTitle,
      },
      onRefresh,
    );
  };

  const selectedCand = state.candidates[state.selectedIndex];

  const title = html`<span class="dlg-inline">
    <span>${m.candidatesTitle()}</span>
    ${state.fetchedRevision !== null
      ? html`<span data-allow-hash="true">
          ${badge({ label: m.candidatesBindingBadge(paperId.slice(0, 8), state.fetchedRevision), tone: "accent" })}
        </span>`
      : nothing}
  </span>`;

  const content = html`<div class="dlg-stack">
    <div class="cand-query-box">
      <div class="cand-query-ids">
        ${textInput({
          value: state.manualDoi,
          placeholder: m.candidatesManualDoiPlaceholder(),
          ariaLabel: m.candidatesManualDoiPlaceholder(),
          disabled: state.loading || state.applying,
          dialogFocus: true,
          onInput: (v) => {
            state.manualDoi = v;
            onRefresh();
          },
          onKeyDown: (e) => {
            if (e.key === "Enter") {
              e.preventDefault();
              triggerManualRefetch();
            }
          },
        })}
        ${textInput({
          value: state.manualArxiv,
          placeholder: m.candidatesManualArxivPlaceholder(),
          ariaLabel: m.candidatesManualArxivPlaceholder(),
          disabled: state.loading || state.applying,
          onInput: (v) => {
            state.manualArxiv = v;
            onRefresh();
          },
          onKeyDown: (e) => {
            if (e.key === "Enter") {
              e.preventDefault();
              triggerManualRefetch();
            }
          },
        })}
      </div>
      <div class="cand-query-title-bar">
        ${textInput({
          value: state.manualTitle,
          placeholder: m.candidatesManualTitlePlaceholder(),
          ariaLabel: m.candidatesManualTitlePlaceholder(),
          disabled: state.loading || state.applying,
          onInput: (v) => {
            state.manualTitle = v;
            onRefresh();
          },
          onKeyDown: (e) => {
            if (e.key === "Enter") {
              e.preventDefault();
              triggerManualRefetch();
            }
          },
        })}
        ${button({
          label: m.candidatesRefetchBtn(),
          size: "sm",
          variant: "secondary",
          iconName: "refresh-cw",
          disabled: state.loading || state.applying,
          onClick: triggerManualRefetch,
        })}
        ${(state.scholarFallback?.available ?? true) &&
        (state.scholarFallback?.title || state.manualTitle.trim() || curPaper?.title)
          ? button({
              label: m.scholarOpenBrowserBtn(),
              size: "sm",
              variant: "secondary",
              iconName: "external-link",
              disabled: state.loading || state.applying || state.scholarOpening,
              onClick: () => requestScholarFallbackDisclosure(onRefresh),
            })
          : nothing}
      </div>
    </div>

    ${state.scholarDisclosureOpen
      ? html`<div class="warn-box" role="alert" aria-label=${m.scholarOpenBrowserBtn()}>
          <div>${m.scholarDisclosure()}</div>
          <div class="dlg-inline">
            <span class="grow"></span>
            ${button({
              label: m.settingsCancel(),
              size: "sm",
              variant: "secondary",
              disabled: state.scholarOpening,
              onClick: () => {
                state.scholarDisclosureOpen = false;
                onRefresh();
              },
            })}
            ${button({
              label: m.scholarConfirmOpenBtn(),
              size: "sm",
              variant: "primary",
              disabled: state.scholarOpening,
              onClick: () => void confirmScholarFallbackSearch(onRefresh),
            })}
          </div>
        </div>`
      : nothing}

    ${isStaleRevision && curPaper && state.fetchedRevision !== null
      ? html`<div class="warn-box">
          <div class="dlg-inline-nowrap">
            ${icon("triangle-alert", 14)}
            <span class="grow">${m.candidatesStaleBanner(state.fetchedRevision, curPaper.revision)}</span>
            ${button({
              label: m.candidatesRefetchBtn(),
              size: "sm",
              variant: "secondary",
              onClick: triggerManualRefetch,
            })}
          </div>
        </div>`
      : nothing}

    ${state.blockedReason
      ? html`<div class="warn-box">
          <div class="dlg-inline-nowrap">
            ${icon("shield", 14)}
            <span>${state.blockedReason}</span>
          </div>
        </div>`
      : nothing}

    ${state.titleSearchSkipped
      ? html`<div class="dlg-note">${m.candidatesTitleSkipped()}</div>`
      : nothing}

    ${state.error
      ? html`<div class="warn-box">
          <div class="dlg-inline-nowrap">
            ${icon("circle-x", 14)}
            <span class="grow dlg-error">${state.error}</span>
          </div>
        </div>`
      : nothing}

    ${state.warnings.length > 0
      ? html`<div class="dlg-note">${state.warnings.join(" · ")}</div>`
      : nothing}

    <div class="cand-entries" role="radiogroup" aria-label=${m.candidatesTitle()}>
      ${state.loading
        ? html`<div class="dlg-empty">${m.candidatesLoading()}</div>`
        : state.candidates.length === 0
          ? html`<div class="dlg-empty">${m.candidatesEmpty()}</div>`
          : state.candidates.map((cand, idx) => {
              const selected = idx === state.selectedIndex;
              const creators = formatPaperCreators(cand.creators);
              const pct = Math.round((cand.similarity ?? 0) * 100);
              const oa = cand.openAccessEvidence;
              const cleanTitle = sanitizePaperText(cand.title);
              return html`<button
                type="button"
                role="radio"
                aria-checked=${selected ? "true" : "false"}
                class="cand-entry ${selected ? "is-selected" : ""}"
                @click=${() => {
                  state.selectedIndex = idx;
                  onRefresh();
                }}
              >
                <div class="dlg-inline">
                  <span class="cand-title">${cleanTitle}</span>
                  ${badge({ label: formatProviderDisplayName(cand.source), tone: "accent" })}
                  ${cand.queryKind
                    ? badge({ label: formatCandidateQueryKindLabel(cand.queryKind, m) })
                    : nothing}
                  ${pct > 0
                    ? badge({ label: m.candidatesSimilarityBadge(pct), tone: pct >= 82 ? "ok" : "warn" })
                    : nothing}
                </div>
                <div class="cand-meta">
                  <span>${creators || m.detailNoAuthors()}</span>
                  ${(() => {
                    const venueBadge = formatVenueBadge(cand.venue, cand.venueShort, cand.year).text;
                    return venueBadge ? html`<span class="tnum">· ${venueBadge}</span>` : nothing;
                  })()}
                  ${cand.doi ? html`<span class="mono">· DOI:${cand.doi}</span>` : nothing}
                  ${cand.arxivId ? html`<span class="mono">· arXiv:${cand.arxivId}</span>` : nothing}
                </div>
                ${oa
                  ? html`<div class="cand-oa">
                      ${badge({
                        label: `${m.oaSourceLabel()}: ${formatProviderDisplayName(oa.source || cand.source)} · ${oa.criterion}`,
                        tone: "ok",
                      })}
                      <span class="mono dlg-note ui-truncate ui-truncate-1" title=${oa.url}>${oa.url}</span>
                    </div>`
                  : nothing}
              </button>`;
            })}
    </div>

    <div class="cand-options-bar">
      <div class="dlg-inline">
        ${toggle({
          checked: state.resetExternalFields,
          disabled: state.applying,
          ariaLabel: m.candidatesResetExternalLabel(),
          onToggle: (next) => {
            state.resetExternalFields = next;
            onRefresh();
          },
        })}
        <span class="dlg-label">${m.candidatesResetExternalLabel()}</span>
      </div>
      <span class="dlg-note">${m.candidatesLockHint()}</span>
    </div>
  </div>`;

  const footer = html`
    ${button({
      label: m.candidatesRejectAllBtn(),
      variant: "danger",
      disabled:
        state.loading ||
        state.applying ||
        state.candidates.length === 0 ||
        isStaleRevision,
      onClick: () => void rejectAllMetadataCandidates(onRefresh),
    })}
    <span class="grow"></span>
    ${button({
      label: m.settingsCancel(),
      variant: "secondary",
      disabled: state.applying,
      onClick: close,
    })}
    ${button({
      label: m.candidatesApply(),
      variant: "primary",
      iconName: "check",
      disabled:
        state.loading ||
        state.applying ||
        !selectedCand ||
        !selectedCand.candidateToken ||
        isStaleRevision,
      onClick: () => void applySelectedMetadataCandidate(onRefresh),
    })}
  `;

  return dialog({
    open: true,
    title,
    ariaLabel: m.candidatesTitle(),
    closeLabel: m.dismissBtn(),
    size: "lg",
    onClose: state.applying ? undefined : close,
    content,
    footer,
  });
}

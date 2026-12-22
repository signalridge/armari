import { html, nothing, type TemplateResult } from "lit-html";
import { ref } from "lit-html/directives/ref.js";
import { formatOpError, getOpClient } from "../../../api/client";
import {
  downloadAnnotatedPDFWebHost,
  isDesktopHost,
  pickSavePDFPathHost,
} from "../../../api/host";
import type { Annotation } from "../engine/types";
import { appStore, showToast, showOpError } from "../../../shell/app";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import { hasActiveModalOverlay, registerModalOverlay } from "../../../ui/overlay";
import { buildAgentContextMarkdown } from "../../library/state";
import { button, iconButton } from "../../../ui/controls";
import { isEditableTarget, isImeComposing, isInteractiveTarget } from "../../../ui/keyboard";
import { dialog } from "../../../ui/dialog";
import { useMessages } from "../../../i18n/i18n";
import { copyToClipboard, formatBytes } from "../../../ui/platform";
import {
  exportPdfAnnotations,
  flushAllPendingNoteSaves,
  importPdfAnnotations,
} from "./annotationsState";
import { renderAnnotationPopover, resetAnnotationDraft } from "./AnnotationPopover";
import { renderExportMarkdownModal } from "./ExportMarkdownModal";
import { readerIcon } from "./icons";
import { renderNotesEditor, resetNotesEditorState } from "./NotesEditor";
import { renderReaderSearchBar, type SearchBarFocusState } from "./ReaderSearchBar";
import { renderReaderSidebar } from "./ReaderSidebar";
import { renderReaderToolbar } from "./ReaderToolbar";
import { renderReaderViewport, resetViewportInteractionState } from "./ReaderViewport";
import {
  cancelOpenExternalLink,
  clearSearch,
  closeTab,
  confirmOpenExternalLink,
  dismissActionError,
  retryActiveDocument,
  dismissFontWarning,
  dismissToolHint,
  closeReaderOverlaySidebar,
  dismissLocatorBanner,
  fitPage,
  fitWidth,
  getActiveTab,
  navigateBack,
  navigateForward,
  nextPage,
  prevPage,
  rangeStatsStore,
  readerStore,
  setActiveTool,
  switchTab,
  zoomIn,
  zoomOut,
} from "./readerState";
import "./reader-layer.css";

export interface ReaderViewOptions {
  onClose?: () => void;
  onChanged: () => void;
}

interface PendingPdfExportOverwrite {
  attachmentId: string;
  destPath: string;
  filename: string;
  planToken?: string;
  isSource: boolean;
}

let activePopoverAnnotation: Annotation | null = null;
let exportModalOpen = false;
let pdfAnnotBusy = false;
let pendingExportOverwrite: PendingPdfExportOverwrite | null = null;
const searchFocusState: SearchBarFocusState = { focusSeq: 0 };
let boundKeyboardElement: HTMLElement | null = null;
let keyboardDispose: (() => void) | null = null;
let latestRootOnChanged: (() => void) | null = null;
let latestRootOnClose: (() => void) | null = null;
let rangeStatsSpan: HTMLElement | null = null;
let rangeStatsUnsub: (() => void) | null = null;

export function resetReaderUiForSwitch(): void {
  activePopoverAnnotation = null;
  exportModalOpen = false;
  pdfAnnotBusy = false;
  pendingExportOverwrite = null;
  resetAnnotationDraft();
  resetNotesEditorState();
  resetViewportInteractionState();
}

registerLibraryScopedReset(resetReaderUiForSwitch);
registerModalOverlay(
  "reader.modals",
  () => exportModalOpen || activePopoverAnnotation !== null || pendingExportOverwrite !== null,
);

/** Copies the open paper's reference and context for an external Agent; private papers are refused unless paths may be shown. */
async function copyOpenPaperToAgent(): Promise<void> {
  const tab = getActiveTab();
  if (!tab) return;
  const { m } = useMessages();
  try {
    const paper = await getOpClient().paper.get({ selector: { id: tab.paperId } });
    const text = buildAgentContextMarkdown({ paper, canExposePaths: appStore.get().canExposePaths });
    if (!text) {
      showToast(m.privateAgentBlocked(), "warn");
      return;
    }
    await copyToClipboard(text);
    showToast(m.filerefCopied());
  } catch (err) {
    showOpError(err, "warn");
  }
}

function formatRangeStatsText(): string {
  const { m, locale } = useMessages();
  const stats = rangeStatsStore.get();
  if (stats.totalBytes <= 0) {
    return m.readerRangeReadyLabel();
  }
  return m.readerRangeStats(
    formatBytes(stats.fetchedBytes, locale),
    formatBytes(stats.totalBytes, locale),
    stats.requestCount,
  );
}

function bindRangeStatsRef(el: Element | undefined): void {
  if (!(el instanceof HTMLElement)) {
    rangeStatsUnsub?.();
    rangeStatsUnsub = null;
    rangeStatsSpan = null;
    return;
  }
  const syncTooltip = (target: HTMLElement) => {
    const info = formatRangeStatsText();
    target.title = info;
    target.dataset.rangeTelemetry = info;
  };
  if (rangeStatsSpan !== el) {
    rangeStatsUnsub?.();
    rangeStatsSpan = el;
    rangeStatsUnsub = rangeStatsStore.subscribe(() => {
      if (rangeStatsSpan) {
        syncTooltip(rangeStatsSpan);
      }
    });
  }
  syncTooltip(el);
}

export function disposeReaderShortcuts(): void {
  keyboardDispose?.();
  keyboardDispose = null;
  boundKeyboardElement = null;
  rangeStatsUnsub?.();
  rangeStatsUnsub = null;
  rangeStatsSpan = null;
  latestRootOnClose = null;
}

function bindRootShortcutsRef(el: Element | undefined): void {
  attachGlobalShortcuts(el, latestRootOnChanged ?? (() => {}));
}

function attachGlobalShortcuts(el: Element | undefined, onChanged: () => void): void {
  if (!(el instanceof HTMLElement)) {
    disposeReaderShortcuts();
    return;
  }
  if (boundKeyboardElement === el) return;
  if (keyboardDispose) {
    keyboardDispose();
    keyboardDispose = null;
  }
  boundKeyboardElement = el;

  const onKeyDown = (ev: KeyboardEvent) => {
    if (ev.defaultPrevented || isImeComposing(ev)) return;
    const isMeta = ev.metaKey || ev.ctrlKey;
    const key = ev.key.toLowerCase();

    if (isMeta && key === "f") {
      ev.preventDefault();
      searchFocusState.focusSeq += 1;
      readerStore.update((s) => ({ ...s, searchOpen: true }));
      onChanged();
      return;
    }

    if (isMeta && (ev.key === "=" || ev.key === "+")) {
      ev.preventDefault();
      zoomIn();
      return;
    }
    if (isMeta && ev.key === "-") {
      ev.preventDefault();
      zoomOut();
      return;
    }
    if (isMeta && ev.key === "0") {
      ev.preventDefault();
      const vp = document.querySelector<HTMLElement>(".reader-viewport");
      fitWidth(vp?.clientWidth ?? 960);
      return;
    }

    if ((isMeta && ev.key === "[") || (ev.altKey && !isMeta && ev.key === "ArrowLeft")) {
      ev.preventDefault();
      navigateBack();
      return;
    }
    if ((isMeta && ev.key === "]") || (ev.altKey && !isMeta && ev.key === "ArrowRight")) {
      ev.preventDefault();
      navigateForward();
      return;
    }

    if (isEditableTarget(ev.target)) return;

    if (ev.key === "Escape") {
      if (hasActiveModalOverlay()) return;
      const state = readerStore.get();
      if (exportModalOpen || activePopoverAnnotation || pendingExportOverwrite || state.pendingExternalUrl) {
        return;
      }
      if (state.searchOpen) {
        ev.preventDefault();
        ev.stopPropagation();
        clearSearch(true);
      } else if (state.activeTool !== "select") {
        ev.preventDefault();
        ev.stopPropagation();
        setActiveTool("select");
      } else if (closeReaderOverlaySidebar(true)) {
        // The narrow overlay sidebar is the innermost layer: Escape dismisses it, not the reader.
        ev.preventDefault();
        ev.stopPropagation();
      } else if (latestRootOnClose) {
        ev.preventDefault();
        ev.stopPropagation();
        latestRootOnClose();
      }
      return;
    }

    if (isInteractiveTarget(ev.target)) return;

    if (ev.key === "ArrowLeft" || ev.key === "PageUp") {
      ev.preventDefault();
      prevPage();
      return;
    }
    if (ev.key === "ArrowRight" || ev.key === "PageDown") {
      ev.preventDefault();
      nextPage();
    }
  };

  window.addEventListener("keydown", onKeyDown);
  keyboardDispose = () => {
    window.removeEventListener("keydown", onKeyDown);
  };
}

export function renderReaderViewShell(opts: ReaderViewOptions): TemplateResult {
  const { m } = useMessages();
  const state = readerStore.get();
  const tab = getActiveTab();
  latestRootOnChanged = opts.onChanged;
  latestRootOnClose = opts.onClose ?? null;

  const fontMissingMsg = (() => {
    const fs = state.fontStatus;
    if (!fs || fs.available || state.fontBannerDismissed) return null;
    if (fs.missingCharsets.length > 0) {
      return m.readerFontWarningMissing(fs.missingCharsets.join(", "));
    }
    return m.readerFontWarningEmpty();
  })();

  const toolHint = (() => {
    if (state.toolHintTabId === null || state.toolHintTabId !== state.activeTabId) return null;
    if (state.activeTool === "highlight") {
      return m.readerAnnotationHintText(m.readerToolHighlight());
    }
    if (state.activeTool === "underline") {
      return m.readerAnnotationHintText(m.readerToolUnderline());
    }
    if (state.activeTool === "note") {
      return m.readerAnnotationHintNote();
    }
    if (state.activeTool === "image") {
      return m.readerAnnotationHintImage();
    }
    return null;
  })();

  const handleCloseTab = async (tabId: string, ev?: MouseEvent) => {
    ev?.stopPropagation();
    void flushAllPendingNoteSaves();
    await closeTab(tabId);
  };

  return html`
    <section
      class="reader-root"
      data-paper=${state.paperSurface}
      aria-label=${m.readerTitle()}
      ${ref(bindRootShortcutsRef)}
    >
      ${state.tabs.length > 0
        ? html`
            <div class="reader-tabstrip" role="tablist" aria-label=${m.readerTitle()}>
              ${state.tabs.map((t, index) => {
                const isActive = t.id === state.activeTabId;
                return html`
                  <div
                    role="tab"
                    tabindex=${isActive ? "0" : "-1"}
                    aria-selected=${isActive ? "true" : "false"}
                    class="reader-tab ${isActive ? "is-active" : ""}"
                    title=${t.title}
                    @click=${() => void switchTab(t.id)}
                    @keydown=${(ev: KeyboardEvent) => {
                      if (isImeComposing(ev)) return;
                      if (ev.key === "ArrowRight") {
                        ev.preventDefault();
                        ev.stopPropagation();
                        const next = state.tabs[(index + 1) % state.tabs.length];
                        if (next) void switchTab(next.id);
                      } else if (ev.key === "ArrowLeft") {
                        ev.preventDefault();
                        ev.stopPropagation();
                        const prev = state.tabs[(index - 1 + state.tabs.length) % state.tabs.length];
                        if (prev) void switchTab(prev.id);
                      } else if (ev.key === "Enter" || ev.key === " ") {
                        ev.preventDefault();
                        ev.stopPropagation();
                        void switchTab(t.id);
                      }
                    }}
                  >
                    <span class="reader-tab-title" dir="auto" data-paper-content title=${t.title}>${t.title}</span>
                    ${iconButton({
                      iconName: "x",
                      size: "xs",
                      className: "reader-tab-close",
                      ariaLabel: m.readerCloseTab(),
                      title: m.readerCloseTab(),
                      onClick: (ev) => void handleCloseTab(t.id, ev),
                    })}
                  </div>
                `;
              })}
            </div>
          `
        : nothing}

      ${renderReaderToolbar({
        onBack: opts.onClose,
        pdfAnnotBusy,
        onCopyToAgent: () => void copyOpenPaperToAgent(),
        onOpenExportModal: () => {
          exportModalOpen = true;
          opts.onChanged();
        },
        onImportPdfAnnotations: () => {
          const curTab = getActiveTab();
          if (!curTab || pdfAnnotBusy) return;
          pdfAnnotBusy = true;
          opts.onChanged();
          void importPdfAnnotations(curTab.attachmentId)
            .then((res) => {
              const msgs = useMessages().m;
              if (res.found === 0) {
                showToast(msgs.readerImportPdfNoneFound(), "info", 3500);
              } else if (res.imported === 0 && res.duplicates > 0) {
                showToast(msgs.readerImportPdfAllDuplicates(res.duplicates), "info", 3500);
              } else {
                showToast(msgs.readerImportPdfSuccess(res.imported, res.duplicates), "ok", 4000);
              }
            })
            .catch((err) => {
              showOpError(err, "danger", 4500);
            })
            .finally(() => {
              pdfAnnotBusy = false;
              opts.onChanged();
            });
        },
        onExportPdfAnnotations: () => {
          const curTab = getActiveTab();
          if (!curTab || pdfAnnotBusy) return;
          const suggested = curTab.citationKey || curTab.title || curTab.attachmentId;
          pdfAnnotBusy = true;
          opts.onChanged();
          void (async () => {
            try {
              const msgs = useMessages().m;
              if (!isDesktopHost()) {
                const dl = await downloadAnnotatedPDFWebHost(curTab.attachmentId, suggested);
                showToast(msgs.readerExportPdfSuccess(dl.filename || `${suggested}-annotated.pdf`), "ok", 4000);
                return;
              }
              const destPath = await pickSavePDFPathHost(suggested);
              if (!destPath) return;
              const preview = await exportPdfAnnotations(curTab.attachmentId, destPath, { dryRun: true });
              if (preview.wouldOverwriteSource || preview.wouldOverwriteExisting) {
                pendingExportOverwrite = {
                  attachmentId: curTab.attachmentId,
                  destPath,
                  filename: preview.filename || destPath,
                  planToken: preview.planToken,
                  isSource: Boolean(preview.wouldOverwriteSource),
                };
                return;
              }
              const exported = await exportPdfAnnotations(curTab.attachmentId, destPath, {
                planToken: preview.planToken,
                confirmOverwrite: false,
              });
              showToast(msgs.readerExportPdfSuccess(exported.filename || destPath), "ok", 4000);
            } catch (err) {
              showOpError(err, "danger", 4500);
            } finally {
              pdfAnnotBusy = false;
              opts.onChanged();
            }
          })();
        },
      })}

      ${renderReaderSearchBar(searchFocusState)}

      ${fontMissingMsg
        ? html`
            <div class="reader-banner is-warning" role="status">
              <span>
                <strong>${m.readerFontWarningPrefix()}</strong> ${fontMissingMsg}
              </span>
              ${button({
                label: m.readerLocatorDismiss(),
                size: "sm",
                variant: "secondary",
                onClick: dismissFontWarning,
              })}
            </div>
          `
        : nothing}

      ${state.actionError
        ? html`
            <div class="reader-banner is-danger" role="alert">
              <span class="reader-banner-msg">
                ${readerIcon("circle-x", 14)}
                <span>${state.actionErrorKind === "crash"
                  ? m.readerRendererCrashed()
                  : state.actionErrorKind === "render"
                    ? m.readerPageRenderFailed(state.actionError)
                    : m.readerAnnotationSaveFailed(state.actionError)}</span>
              </span>
              ${state.actionErrorKind === "render" || state.actionErrorKind === "crash"
                ? button({
                    label: m.retryBtn(),
                    size: "sm",
                    variant: "secondary",
                    onClick: () => void retryActiveDocument(),
                  })
                : nothing}
              ${button({
                label: m.readerLocatorDismiss(),
                size: "sm",
                variant: "secondary",
                onClick: dismissActionError,
              })}
            </div>
          `
        : nothing}

      ${state.locatorBanner
        ? html`
            <div class="reader-banner is-warning" role="status">
              <span>
                ${state.locatorBanner.status === "relocated"
                  ? m.readerLocatorRelocated(state.locatorBanner.page)
                  : m.readerLocatorMoved()}
              </span>
              ${button({
                label: m.readerLocatorDismiss(),
                size: "sm",
                variant: "secondary",
                onClick: dismissLocatorBanner,
              })}
            </div>
          `
        : nothing}

      <div
        class="reader-body"
        @click=${(ev: Event) => {
          // Click outside the floating sidebar dismisses it (the toolbar toggle lives outside .reader-body).
          if (!(ev.target as Element | null)?.closest?.(".reader-sidebar")) closeReaderOverlaySidebar(false);
        }}
      >
        ${renderReaderSidebar({
          onSelectAnnotation: (ann) => {
            activePopoverAnnotation = ann;
            opts.onChanged();
          },
          onChanged: opts.onChanged,
        })}

        ${renderReaderViewport({
          onSelectAnnotation: (ann) => {
            activePopoverAnnotation = ann;
            opts.onChanged();
          },
          onChanged: opts.onChanged,
        })}

        ${renderNotesEditor({ onChanged: opts.onChanged })}
      </div>

      <footer class="reader-statusbar">
        ${tab
          ? html`
              <span>${m.listPageLabel(String(state.currentPage))} ${m.readerPageOf(state.numPages)}</span>
              <span>·</span>
              <button
                type="button"
                class="reader-statusbar-btn"
                title=${state.zoomPreset === "fit-width" ? m.readerZoomFitPage() : m.readerZoomFitWidth()}
                @click=${() => {
                  const vp = document.querySelector<HTMLElement>(".reader-viewport");
                  if (state.zoomPreset === "fit-width") {
                    fitPage(vp?.clientWidth ?? 960, vp?.clientHeight ?? 760);
                  } else {
                    fitWidth(vp?.clientWidth ?? 960);
                  }
                }}
              >
                ${Math.round(state.scale * 100)}%
              </button>
              <span>·</span>
              <span class="reader-statusbar-surface" ${ref(bindRangeStatsRef)}>
                ${state.paperSurface === "dim" ? m.readerPaperDim() : m.readerPaperWhite()}
              </span>
            `
          : html`<span>${m.readerNoTabsOpen()}</span>`}
        ${tab && toolHint
          ? html`<span class="reader-statusbar-hint" role="status">
              <span class="reader-statusbar-hint-text" title=${toolHint}>${toolHint}</span>
              ${iconButton({
                iconName: "x",
                size: "xs",
                ariaLabel: m.readerLocatorDismiss(),
                onClick: dismissToolHint,
              })}
            </span>`
          : nothing}
      </footer>

      ${renderAnnotationPopover({
        annotation: activePopoverAnnotation,
        onClose: () => {
          activePopoverAnnotation = null;
          opts.onChanged();
        },
        onChanged: opts.onChanged,
      })}

      ${renderExportMarkdownModal({
        open: exportModalOpen,
        onClose: () => {
          exportModalOpen = false;
          opts.onChanged();
        },
        onChanged: opts.onChanged,
      })}

      ${pendingExportOverwrite
        ? dialog({
            open: true,
            size: "sm",
            title: m.readerExportPdfConfirmTitle(),
            closeLabel: m.dismissBtn(),
            onClose: () => {
              pendingExportOverwrite = null;
              opts.onChanged();
            },
            content: html`<div class="dlg-stack">
              <div class="dlg-note">
                ${pendingExportOverwrite.isSource
                  ? m.readerExportPdfConfirmSourceBody()
                  : m.readerExportPdfConfirmExistingBody()}
              </div>
              <div class="mono dlg-note">${pendingExportOverwrite.filename}</div>
            </div>`,
            footer: html`<span class="grow"></span>
              ${button({
                label: m.settingsCancel(),
                variant: "secondary",
                disabled: pdfAnnotBusy,
                onClick: () => {
                  pendingExportOverwrite = null;
                  opts.onChanged();
                },
              })}
              ${button({
                label: m.readerExportPdfConfirmOverwriteBtn(),
                variant: "danger",
                disabled: pdfAnnotBusy,
                onClick: () => {
                  const req = pendingExportOverwrite;
                  if (!req) return;
                  pdfAnnotBusy = true;
                  opts.onChanged();
                  void exportPdfAnnotations(req.attachmentId, req.destPath, {
                    confirmOverwrite: true,
                    planToken: req.planToken,
                  })
                    .then((res) => {
                      pendingExportOverwrite = null;
                      showToast(
                        useMessages().m.readerExportPdfSuccess(res.filename || req.filename),
                        "ok",
                        4000,
                      );
                    })
                    .catch((err) => {
                      showOpError(err, "danger", 4500);
                    })
                    .finally(() => {
                      pdfAnnotBusy = false;
                      opts.onChanged();
                    });
                },
              })}`,
          })
        : nothing}
      ${state.pendingExternalUrl
        ? dialog({
            open: true,
            size: "sm",
            title: m.readerExternalLinkTitle(),
            closeLabel: m.dismissBtn(),
            onClose: () => {
              cancelOpenExternalLink();
              opts.onChanged();
            },
            content: html`<div class="dlg-stack">
              <div class="dlg-note">${m.readerExternalLinkBody()}</div>
              <div class="mono dlg-note reader-external-url">${state.pendingExternalUrl}</div>
            </div>`,
            footer: html`<span class="grow"></span>
              ${button({
                label: m.settingsCancel(),
                variant: "secondary",
                onClick: () => {
                  cancelOpenExternalLink();
                  opts.onChanged();
                },
              })}
              ${button({
                label: m.readerExternalLinkConfirmBtn(),
                variant: "primary",
                onClick: () => {
                  confirmOpenExternalLink();
                  opts.onChanged();
                },
              })}`,
          })
        : nothing}
    </section>
  `;
}

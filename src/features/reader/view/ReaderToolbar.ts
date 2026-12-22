import { html, nothing, type TemplateResult } from "lit-html";
import { live } from "lit-html/directives/live.js";
import type { ReaderTool } from "../engine/types";
import { button, iconButton, menuPopover, type MenuItem } from "../../../ui/controls";
import { isImeComposing } from "../../../ui/keyboard";
import type { IconName } from "../../../ui/icons";
import { select } from "../../../ui/select";
import { useMessages } from "../../../i18n/i18n";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import { SEMANTIC_HIGHLIGHTS, semanticColorLabel } from "./annotationsState";
import { readerIcon } from "./icons";
import {
  canNavigateBack,
  canNavigateForward,
  clearSearch,
  fitPage,
  fitWidth,
  getActiveTab,
  goToPage,
  navigateBack,
  navigateForward,
  nextPage,
  prevPage,
  readerStore,
  setActiveColor,
  setActiveTool,
  setScale,
  setPaperSurface,
  zoomIn,
  zoomOut,
} from "./readerState";

export interface ReaderToolbarProps {
  onBack?: () => void;
  onOpenExportModal: () => void;
  onImportPdfAnnotations?: () => void;
  onExportPdfAnnotations?: () => void;
  /** Copies the open paper's reference and context for an external Agent (spec 12.1, M-P-09). */
  onCopyToAgent?: () => void;
  pdfAnnotBusy?: boolean;
  viewportWidth?: number;
}

export const READER_COMPACT_TOOLBAR_MAX_W = 960;
let readerOverflowOpen = false;
let readerExportMenuOpen = false;
let readerPaperMenuOpen = false;

export function resetReaderToolbarMenus(): void {
  readerOverflowOpen = false;
  readerExportMenuOpen = false;
  readerPaperMenuOpen = false;
}

registerLibraryScopedReset(resetReaderToolbarMenus);

export function isCompactReaderToolbar(viewportWidth?: number): boolean {
  const w =
    viewportWidth ??
    (typeof window !== "undefined" && typeof window.innerWidth === "number" && window.innerWidth > 0
      ? window.innerWidth
      : 1280);
  return w < READER_COMPACT_TOOLBAR_MAX_W;
}

/**
 * Drops the native `title` tooltip of a clicked page-navigation button until the pointer leaves it.
 * Otherwise the tooltip lingers after the click and covers the adjacent page input.
 */
export function dismissNativeTooltip(ev: MouseEvent): void {
  const btn = ev.currentTarget as HTMLElement | null;
  if (!btn || typeof btn.getAttribute !== "function") return;
  const title = btn.getAttribute("title");
  if (!title) return;
  btn.removeAttribute("title");
  // Restore on pointerleave, or on blur for keyboard activation (no pointerleave follows).
  const restore = (): void => {
    btn.setAttribute("title", title);
    btn.removeEventListener("pointerleave", restore);
    btn.removeEventListener("blur", restore);
  };
  btn.addEventListener("pointerleave", restore);
  btn.addEventListener("blur", restore);
}

export function renderReaderToolbar(props: ReaderToolbarProps): TemplateResult {
  const { m } = useMessages();
  const state = readerStore.get();
  const tab = getActiveTab();

  const numPages = state.numPages;
  const currentPage = state.currentPage;
  const activeTool = state.activeTool;
  const activeColor = state.activeColor;
  const hasTab = tab !== null;

  const tools: Array<{ id: ReaderTool; label: string; iconName: IconName }> = [
    { id: "select", label: m.readerToolSelect(), iconName: "mouse-pointer" },
    { id: "highlight", label: m.readerToolHighlight(), iconName: "highlighter" },
    { id: "underline", label: m.readerToolUnderline(), iconName: "underline" },
    { id: "note", label: m.readerToolNote(), iconName: "message-square-plus" },
    { id: "image", label: m.readerToolImage(), iconName: "square-dashed" },
  ];

  const handlePageSubmit = (ev: Event) => {
    const input = ev.target as HTMLInputElement;
    const n = Number(input.value.trim());
    if (Number.isFinite(n) && n >= 1) {
      goToPage(Math.trunc(n), true);
    } else {
      input.value = String(currentPage);
    }
  };

  const handleToggleSearch = () => {
    if (state.searchOpen) {
      clearSearch(true);
    } else {
      readerStore.update((s) => ({ ...s, searchOpen: true }));
    }
  };

  const ZOOM_PRESETS = [0.5, 0.75, 1, 1.25, 1.5, 2] as const;
  const compactToolbar = isCompactReaderToolbar(props.viewportWidth);
  const handleFitWidth = () => {
    const vp =
      typeof document !== "undefined" ? document.querySelector<HTMLElement>(".reader-viewport") : null;
    fitWidth(vp?.clientWidth ?? 960);
  };
  const handleFitPage = () => {
    const vp =
      typeof document !== "undefined" ? document.querySelector<HTMLElement>(".reader-viewport") : null;
    fitPage(vp?.clientWidth ?? 960, vp?.clientHeight ?? 760);
  };
  const annotIOItems: MenuItem[] = [
    ...(props.onImportPdfAnnotations
      ? [
          {
            id: "import-pdf-annots",
            label: m.readerImportPdfAnnotations(),
            disabled: !hasTab || Boolean(props.pdfAnnotBusy),
            onSelect: props.onImportPdfAnnotations,
          },
        ]
      : []),
    ...(props.onExportPdfAnnotations
      ? [
          {
            id: "export-pdf-annots",
            label: m.readerExportPdfAnnotations(),
            disabled: !hasTab || Boolean(props.pdfAnnotBusy),
            onSelect: props.onExportPdfAnnotations,
          },
        ]
      : []),
    {
      id: "export-md",
      label: m.readerExportMarkdown(),
      disabled: !hasTab,
      onSelect: props.onOpenExportModal,
    },
  ];
  const paperItems: MenuItem[] = (["white", "dim"] as const).map((mode, i) => ({
    id: `paper-${mode}`,
    label: mode === "dim" ? m.readerPaperDim() : m.readerPaperWhite(),
    role: "menuitemradio" as const,
    checked: state.paperSurface === mode,
    separatorBefore: i === 0,
    onSelect: () => setPaperSurface(mode),
  }));
  const overflowItems: MenuItem[] = [
    {
      id: "fit-width",
      label: m.readerZoomFitWidth(),
      checked: state.zoomPreset === "fit-width",
      disabled: !hasTab,
      onSelect: handleFitWidth,
    },
    {
      id: "fit-page",
      label: m.readerZoomFitPage(),
      checked: state.zoomPreset === "fit-page",
      disabled: !hasTab,
      onSelect: handleFitPage,
    },
    ...paperItems,
    ...annotIOItems,
  ];

  const roundedScale = String(
    ZOOM_PRESETS.some((z) => Math.abs(z - state.scale) < 0.01)
      ? ZOOM_PRESETS.find((z) => Math.abs(z - state.scale) < 0.01)!
      : Math.round(state.scale * 100) / 100,
  );
  const zoomOptions = [
    ...(!ZOOM_PRESETS.some((z) => Math.abs(z - state.scale) < 0.01)
      ? [{ value: roundedScale, label: `${Math.round(state.scale * 100)}%` }]
      : []),
    ...ZOOM_PRESETS.map((z) => ({ value: String(z), label: `${Math.round(z * 100)}%` })),
  ];

  return html`
    <header class="reader-toolbar" role="toolbar" aria-label=${m.readerTitle()}>
      ${props.onBack
        ? html`
            ${compactToolbar
              ? iconButton({
                  iconName: "arrow-left",
                  size: "sm",
                  className: "reader-back-btn",
                  ariaLabel: m.readerBackToLibrary(),
                  title: m.readerBackToLibrary(),
                  onClick: props.onBack,
                })
              : button({
                  label: m.readerBackLabel(),
                  iconName: "arrow-left",
                  variant: "ghost",
                  size: "sm",
                  className: "reader-back-btn",
                  ariaLabel: m.readerBackToLibrary(),
                  title: m.readerBackToLibrary(),
                  onClick: props.onBack,
                })}
            <span class="reader-toolbar-sep" aria-hidden="true"></span>
          `
        : nothing}

      ${iconButton({
        iconName: "panel-left",
        size: "sm",
        active: state.sidebarOpen,
        ariaPressed: state.sidebarOpen,
        dataAction: "toggle-reader-sidebar",
        ariaExpanded: state.sidebarOpen,
        ariaLabel: m.readerToggleSidebar(),
        title: m.readerToggleSidebar(),
        onClick: () => readerStore.update((s) => ({ ...s, sidebarOpen: !s.sidebarOpen })),
      })}

      <div class="reader-history-nav" role="group" aria-label=${m.readerNavHistoryBack()}>
        ${iconButton({
          iconName: "chevron-left",
          size: "sm",
          disabled: !hasTab || !canNavigateBack(state),
          ariaLabel: m.readerNavHistoryBack(),
          title: `${m.readerNavHistoryBack()} (${typeof navigator !== "undefined" && /mac/i.test(navigator.platform) ? "⌘[" : "Alt+←"})`,
          onClick: (ev) => {
            dismissNativeTooltip(ev);
            navigateBack();
          },
        })}
        ${iconButton({
          iconName: "chevron-right",
          size: "sm",
          disabled: !hasTab || !canNavigateForward(state),
          ariaLabel: m.readerNavHistoryForward(),
          title: `${m.readerNavHistoryForward()} (${typeof navigator !== "undefined" && /mac/i.test(navigator.platform) ? "⌘]" : "Alt+→"})`,
          onClick: (ev) => {
            dismissNativeTooltip(ev);
            navigateForward();
          },
        })}
      </div>

      <div class="reader-page-nav" role="group" aria-label=${m.readerPageNavAria()}>
        ${iconButton({
          iconName: "chevron-up",
          size: "sm",
          className: "reader-page-nav-btn",
          disabled: !hasTab || currentPage <= 1,
          ariaLabel: m.readerPrevPage(),
          title: m.readerPrevPage(),
          onClick: (ev) => {
            dismissNativeTooltip(ev);
            prevPage();
          },
        })}

        <input
          type="text"
          inputmode="numeric"
          class="ui-input ui-control-sm reader-page-input"
          ?disabled=${!hasTab}
          aria-label=${m.readerPageInputAria()}
          .value=${live(hasTab ? String(currentPage) : "0")}
          @change=${handlePageSubmit}
          @keydown=${(ev: KeyboardEvent) => {
            if (isImeComposing(ev)) return;
            if (ev.key === "Enter") {
              handlePageSubmit(ev);
              (ev.target as HTMLInputElement).blur();
            }
          }}
        />
        <span class="reader-page-total">${m.readerPageOf(numPages)}</span>

        ${iconButton({
          iconName: "chevron-down",
          size: "sm",
          className: "reader-page-nav-btn",
          disabled: !hasTab || currentPage >= numPages,
          ariaLabel: m.readerNextPage(),
          title: m.readerNextPage(),
          onClick: (ev) => {
            dismissNativeTooltip(ev);
            nextPage();
          },
        })}
      </div>

      <span class="reader-toolbar-sep" aria-hidden="true"></span>

      <div class="reader-zoom-bar">
        ${iconButton({
          iconName: "minus",
          size: "sm",
          disabled: !hasTab,
          ariaLabel: m.readerZoomOut(),
          title: m.readerZoomOut(),
          onClick: zoomOut,
        })}

        ${select({
          size: "sm",
          className: "reader-zoom-select-wrap",
          disabled: !hasTab,
          ariaLabel: m.readerZoomSelectAria(),
          value: roundedScale,
          options: zoomOptions,
          onChange: (next) => {
            const val = Number(next);
            if (Number.isFinite(val) && val > 0) setScale(val);
          },
        })}

        ${iconButton({
          iconName: "plus",
          size: "sm",
          disabled: !hasTab,
          ariaLabel: m.readerZoomIn(),
          title: m.readerZoomIn(),
          onClick: zoomIn,
        })}

        ${compactToolbar
          ? nothing
          : html`
              ${iconButton({
                iconName: "columns-3",
                size: "sm",
                active: state.zoomPreset === "fit-width",
                ariaPressed: state.zoomPreset === "fit-width",
                disabled: !hasTab,
                ariaLabel: m.readerZoomFitWidth(),
                title: m.readerZoomFitWidth(),
                onClick: handleFitWidth,
              })}

              ${iconButton({
                iconName: "maximize-2",
                size: "sm",
                active: state.zoomPreset === "fit-page",
                ariaPressed: state.zoomPreset === "fit-page",
                disabled: !hasTab,
                ariaLabel: m.readerZoomFitPage(),
                title: m.readerZoomFitPage(),
                onClick: handleFitPage,
              })}
            `}
      </div>

      <span class="reader-toolbar-sep" aria-hidden="true"></span>

      <div class="reader-tool-bar" role="group" aria-label=${m.readerToolAria()}>
        ${tools.map((tool) =>
          iconButton({
            iconName: tool.iconName,
            size: "sm",
            active: activeTool === tool.id,
            ariaPressed: activeTool === tool.id,
            ariaLabel: tool.label,
            title: tool.label,
            dataAction: `reader-tool-${tool.id}`,
            onClick: () => setActiveTool(tool.id),
          }),
        )}
      </div>

      <div class="reader-swatch-row" role="group" aria-label=${m.readerSemanticAria()}>
        ${SEMANTIC_HIGHLIGHTS.map((sem) => {
          const isSelected = activeColor === sem.id;
          const label = semanticColorLabel(sem.id, m);
          return html`
            <button
              type="button"
              class=${isSelected ? "reader-semantic-swatch is-active" : "reader-semantic-swatch"}
              data-semantic=${sem.id}
              data-color=${sem.id}
              data-line=${sem.lineStyle}
              aria-pressed=${isSelected ? "true" : "false"}
              aria-label=${label}
              title=${label}
              @click=${() => setActiveColor(sem.id)}
            >
              <span
                class="reader-semantic-dot"
                style=${`background-color: ${sem.lineVar}`}
              ></span>
              <span class="reader-semantic-line" data-line=${sem.lineStyle}></span>
            </button>
          `;
        })}
      </div>

      <div class="reader-toolbar-spacer"></div>

      ${compactToolbar
        ? nothing
        : html`<div class="popover-anchor reader-paper-anchor" data-paper-toggle=${state.paperSurface}>
            ${iconButton({
              iconName: state.paperSurface === "dim" ? "moon" : "sun",
              size: "sm",
              active: readerPaperMenuOpen,
              ariaLabel: m.readerPaperSurfaceAria(),
              title: state.paperSurface === "dim" ? m.readerPaperTooltipDim() : m.readerPaperTooltipWhite(),
              ariaExpanded: readerPaperMenuOpen,
              ariaHasPopup: "menu",
              dataAction: "reader-paper-menu",
              onClick: () => {
                readerPaperMenuOpen = !readerPaperMenuOpen;
                readerStore.update((s) => ({ ...s }));
              },
            })}
            ${menuPopover({
              open: readerPaperMenuOpen,
              ariaLabel: m.readerPaperSurfaceAria(),
              items: paperItems.map((it) => ({ ...it, separatorBefore: false })),
              onClose: () => {
                readerPaperMenuOpen = false;
                readerStore.update((s) => ({ ...s }));
              },
            })}
          </div>`}

      ${iconButton({
        iconName: "search",
        size: "sm",
        active: state.searchOpen,
        ariaPressed: state.searchOpen,
        disabled: !hasTab,
        ariaLabel: m.readerToggleSearch(),
        title: m.readerToggleSearch(),
        onClick: handleToggleSearch,
      })}

      ${compactToolbar
        ? nothing
        : html`<div class="popover-anchor reader-export-anchor">
            ${iconButton({
              iconName: "download",
              size: "sm",
              active: readerExportMenuOpen,
              disabled: !hasTab || Boolean(props.pdfAnnotBusy),
              ariaLabel: m.readerAnnotationsIOMenu(),
              title: m.readerAnnotationsIOMenu(),
              ariaExpanded: readerExportMenuOpen,
              onClick: () => {
                readerExportMenuOpen = !readerExportMenuOpen;
                readerStore.update((s) => ({ ...s }));
              },
            })}
            ${menuPopover({
              open: readerExportMenuOpen,
              ariaLabel: m.readerAnnotationsIOMenu(),
              items: annotIOItems,
              onClose: () => {
                readerExportMenuOpen = false;
                readerStore.update((s) => ({ ...s }));
              },
            })}
          </div>`}

      <span class="reader-toolbar-sep" aria-hidden="true"></span>

      ${props.onCopyToAgent
        ? iconButton({
            iconName: "terminal",
            size: "sm",
            disabled: !hasTab,
            ariaLabel: m.copyForAgent(),
            title: m.copyForAgent(),
            onClick: props.onCopyToAgent,
          })
        : nothing}

      ${iconButton({
        iconName: "panel-right",
        size: "sm",
        active: state.notesPanelOpen,
        ariaPressed: state.notesPanelOpen,
        ariaLabel: m.readerToggleNotes(),
        title: m.readerToggleNotes(),
        onClick: () =>
          readerStore.update((s) => ({ ...s, notesPanelOpen: !s.notesPanelOpen })),
      })}

      ${compactToolbar
        ? html`<div class="popover-anchor reader-more-anchor">
            ${iconButton({
              iconName: "more-horizontal",
              size: "sm",
              active: readerOverflowOpen,
              ariaLabel: m.toolbarMoreActions(),
              title: m.toolbarMoreActions(),
              ariaExpanded: readerOverflowOpen,
              onClick: () => {
                readerOverflowOpen = !readerOverflowOpen;
                readerStore.update((s) => ({ ...s }));
              },
            })}
            ${menuPopover({
              open: readerOverflowOpen,
              ariaLabel: m.toolbarMoreActions(),
              items: overflowItems,
              onClose: () => {
                readerOverflowOpen = false;
                readerStore.update((s) => ({ ...s }));
              },
            })}
          </div>`
        : nothing}
    </header>
  `;
}

import { html, nothing, type TemplateResult } from "lit-html";
import "./libraryRows.css";
import "./library.css";
import { ACTION_TABLE_BY_ID } from "../../../api/actions.gen";
import {
  appStore,
  isCompactDetailViewport,
  isNarrowSidebarViewport,
  navigate,
  openCmdk,
  openDetailDrawer,
  openImportDialog,
  toggleSidebar,
} from "../../../shell/app";
import { openExportDialog } from "../../cite/state";
import {
  closeBatchExtractDialog,
  extractionStore,
  openBatchExtractDialog,
  setBatchExtractForce,
  setBatchExtractScopeKind,
  submitBatchExtract,
} from "../../card/state";
import {
  libraryStore,
  loadLibrary,
  matchAnySearch,
  resolveSmartFilterInheritedInfo,
  setSearchGrouping,
  setSearchQuery,
  setSelection,
  setSort,
  setViewMode,
  toggleColumnVisibility,
  toggleColumnsMenu,
  type LibrarySortKey,
  getDescendantIds,
} from "../state/library";
import { settingsStore } from "../../settings/state";
import { badge, keycap } from "../../../ui/badge";
import {
  button,
  emptyState,
  iconButton,
  menuPopover,
  segmentedControl,
} from "../../../ui/controls";
import { dialog } from "../../../ui/dialog";
import { icon } from "../../../ui/icons";
import { skeletonList } from "../../../ui/list";
import { formatShortcut, parseAccelerator, type ActionDef } from "../../../ui/keyboard";
import { card } from "../../../ui/section";
import { select } from "../../../ui/select";
import { bucketEmpty } from "./bucketEmpty";
import { formatSearchWarnings, useMessages } from "../../../i18n/i18n";
import {
  openSmartFilterCreateDialog,
  openSmartFilterEditDialog,
  requestEmptyTrashConfirm,
} from "./LibraryOrgDialogs";
import { renderBatchBar, renderComfortableVirtualList, renderSearchResultsList } from "./libraryLists";
import { breadcrumbLabel, columnLabel, scheduleScrollContainerSync } from "./libraryRows";
import { renderCompactTable } from "./libraryTable";

/** True when the shown folder has subfolders: its list (and count) then includes their papers. */
function folderHasSubfolders(lib: ReturnType<typeof libraryStore.get>): boolean {
  if (lib.query.trim().length > 0 || lib.selection.kind !== "collection") return false;
  return getDescendantIds(lib.collections, lib.selection.collectionId).size > 1;
}

export function renderLibraryView(onRefresh?: () => void, paletteAction?: ActionDef): TemplateResult {
  scheduleScrollContainerSync(onRefresh);
  const app = appStore.get();
  const lib = libraryStore.get();
  const { m, locale } = useMessages();
  const paletteSpec =
    paletteAction !== undefined
      ? paletteAction.shortcut
      : parseAccelerator(ACTION_TABLE_BY_ID["palette.toggle"]?.defaultShortcut ?? "", app.platform) ?? undefined;
  const paletteShortcutText = paletteSpec ? formatShortcut(paletteSpec, app.platform) : "";
  const importSpec = parseAccelerator(ACTION_TABLE_BY_ID["import.open"]?.defaultShortcut ?? "Mod+I", app.platform);
  const importShortcutText = importSpec ? formatShortcut(importSpec, app.platform) : "";
  const hasQuery = lib.query.trim().length > 0;
  const searchNotice = hasQuery ? formatSearchWarnings(lib.searchWarnings, m) : undefined;
  const isWeb = app.headless || !app.canExposePaths;
  const showSidebarToggle = app.sidebarCollapsed || isNarrowSidebarViewport(app.viewportWidth);
  const showDetailToggle = isCompactDetailViewport(app.viewportWidth) && Boolean(lib.selectedPaperId);

  const activeCount = hasQuery ? lib.searchTotal : lib.total ?? lib.items.length;
  const isZeroLibrary =
    !hasQuery &&
    !lib.loading &&
    lib.items.length === 0 &&
    (lib.allTotal === 0 || lib.allTotal === null) &&
    lib.selection.kind === "bucket" &&
    lib.selection.bucket === "all";

  const isEmpty = hasQuery
    ? lib.searchGrouping === "passage"
      ? lib.passageHits.length === 0
      : lib.searchHits.length === 0
    : lib.items.length === 0;

  const inTrash = lib.selection.kind === "bucket" && lib.selection.bucket === "trash";
  const llmSvc = settingsStore.get().services.find((svc) => svc.kind === "llm");
  const llmMissing = llmSvc !== undefined && !llmSvc.enabled;
  const activeFilterId = lib.selection.kind === "smartFilter" ? lib.selection.filterId : null;
  const activeSmartFilter = activeFilterId
    ? lib.smartFilters.find((f) => f.id === activeFilterId)
    : undefined;
  const smartFilterInfo = activeFilterId
    ? resolveSmartFilterInheritedInfo(lib.smartFilters, activeFilterId)
    : null;
  const crumbText = breadcrumbLabel();

  return html`<main class="main-col">
    <header class="topbar ${showSidebarToggle ? "is-rail-collapsed" : ""}">
      ${showSidebarToggle
        ? iconButton({
            iconName: "panel-left",
            ariaLabel: m.navExpandRail(),
            onClick: () => toggleSidebar(),
          })
        : nothing}

      <div class="crumb">
        <span class="crumb-title" title=${crumbText}>${crumbText}</span>
        ${activeCount > 0 && !hasQuery /* the subbar already carries the search count */
          ? html`<span class="sub-count">${folderHasSubfolders(lib)
                ? m.toolbarResultCountSubfolders(activeCount)
                : m.toolbarResultCount(activeCount)}</span>`
          : nothing}
      </div>

      <div class="topbar-search ${hasQuery ? "is-query" : ""}">
        <button
          type="button"
          class="cmd-trigger ${hasQuery ? "has-query" : ""}"
          aria-label=${m.toolbarSearchAria()}
          title=${hasQuery ? lib.query : m.cmdTriggerPlaceholder()}
          @click=${() => openCmdk()}
        >
          ${icon("search", 14)}
          <span class="q-text">${hasQuery ? lib.query : m.topbarSearchPlaceholder()}</span>
          ${!hasQuery && paletteShortcutText ? keycap({ keys: paletteShortcutText }) : nothing}
        </button>
        ${hasQuery
          ? iconButton({
              iconName: "x",
              ariaLabel: m.toolbarClearSearch(),
              size: "sm",
              onClick: () => setSearchQuery(""),
            })
          : nothing}
      </div>

      ${hasQuery
        ? inTrash
          ? nothing
          : segmentedControl({
              ariaLabel: m.toolbarGroupAria(),
              size: "sm",
              value: lib.searchGrouping,
              options: [
                { value: "paper", label: m.toolbarByPaper() },
                { value: "passage", label: m.toolbarByPassage() },
              ],
              onChange: (next) => setSearchGrouping(next),
            })
        : segmentedControl({
            ariaLabel: m.toolbarViewAria(),
            size: "sm",
            value: lib.viewMode,
            options: [
              { value: "list", label: "", iconName: "list", ariaLabel: m.listViewComfortable() },
              { value: "table", label: "", iconName: "table", ariaLabel: m.listViewCompactTable() },
            ],
            onChange: (next) => setViewMode(next),
          })}

      ${button({
        label: m.toolbarExport(),
        variant: "secondary",
        size: "sm",
        iconName: "download",
        disabled: isZeroLibrary,
        dataAction: "open-export",
        // While searching, the topbar is crowded: below 1400px the label hides and the tooltip carries it.
        className: hasQuery ? "tb-export-compact" : undefined,
        title: hasQuery ? m.toolbarExport() : undefined,
        ariaLabel: hasQuery ? m.toolbarExport() : undefined,
        onClick: () =>
          openExportDialog({
            tab: "bibliography",
            scopeKind:
              lib.selectedPaperIds.length > 0
                ? "selected"
                : lib.selection.kind === "bucket" && lib.selection.bucket === "all" && !hasQuery
                  ? "all"
                  : "currentView",
          }),
      })}

      ${button({
        label: m.toolbarImport(),
        variant: "primary",
        size: "sm",
        iconName: "plus",
        onClick: () => openImportDialog(),
      })}

      ${showDetailToggle
        ? iconButton({
            iconName: "file-text",
            ariaLabel: m.detailAria(),
            active: app.detailDrawerOpen,
            dataAction: "toggle-inspector",
            onClick: () => openDetailDrawer(),
          })
        : nothing}
    </header>

    ${isZeroLibrary
      ? nothing
      : html`<div class="subbar">
          ${hasQuery
            ? html`
                <strong class="sec-ink">${lib.searchGrouping === "passage"
                  ? m.toolbarPassageCount(lib.searchTotal)
                  : m.toolbarResultCount(lib.searchTotal)}</strong>
                <span>·</span>
                <span>${m.toolbarHybridSearch(lib.searchLatencyMs)}</span>
                ${searchNotice
                  ? badge({ label: searchNotice, tone: "warn", truncate: true })
                  : nothing}
                ${button({
                  label: m.smartFilterSaveFromSearch(),
                  iconName: "filter",
                  size: "xs",
                  variant: "ghost",
                  onClick: () => openSmartFilterCreateDialog(lib.query.trim()),
                })}
                <span class="grow"></span>
                <span class="muted ui-truncate ui-truncate-1" title=${isWeb ? m.headlessWebSummary() : m.desktopSummary()}>${isWeb ? m.headlessWebSummary() : m.desktopSummary()}</span>
              `
            : html`
                <label class="subbar-sort">
                  <span>${m.sortLabel()}</span>
                  ${select<LibrarySortKey>({
                    ariaLabel: m.sortLabel(),
                    size: "sm",
                    className: "lib-sort-select",
                    value: lib.sort,
                    options: [
                      { value: "addedDesc", label: m.sortAddedDesc() },
                      { value: "addedAsc", label: m.sortAddedAsc() },
                      { value: "updatedDesc", label: m.sortUpdatedDesc() },
                      { value: "yearDesc", label: m.sortYearDesc() },
                      { value: "yearAsc", label: m.sortYearAsc() },
                      { value: "titleAsc", label: m.sortTitleAsc() },
                      { value: "titleDesc", label: m.sortTitleDesc() },
                      { value: "ratingDesc", label: m.sortRatingDesc() },
                    ],
                    onChange: (next) => setSort(next),
                  })}
                </label>
                ${smartFilterInfo
                  ? html`
                      <span>·</span>
                      ${smartFilterInfo.inheritedQueries.length > 0
                        ? badge({
                            label: m.smartFilterInheritedLabel(smartFilterInfo.inheritedQueries.join(" ")),
                            tone: "accent",
                            truncate: true,
                          })
                        : nothing}
                      <span
                        class="mono muted ui-truncate ui-truncate-1 subbar-filter-query"
                        title=${activeSmartFilter?.query ?? (lib.selection.kind === "smartFilter" ? lib.selection.query : "")}
                      >
                        ${activeSmartFilter?.query ?? (lib.selection.kind === "smartFilter" ? lib.selection.query : "")}
                      </span>
                      ${activeSmartFilter
                        ? button({
                            label: m.toolbarEdit(),
                            size: "xs",
                            variant: "ghost",
                            onClick: () =>
                              openSmartFilterEditDialog({
                                id: activeSmartFilter.id,
                                expectedRevision: activeSmartFilter.revision,
                                name: activeSmartFilter.name,
                                query: activeSmartFilter.query,
                                parentId: activeSmartFilter.parentId,
                              }),
                          })
                        : nothing}
                    `
                  : lib.selection.kind === "bucket" && lib.selection.bucket === "all" && lib.unreadCount !== null && lib.unreadCount > 0
                    ? html`<span>·</span><span>${m.unreadInlineCount(lib.unreadCount)}</span>`
                    : nothing}
                <span class="grow"></span>
                ${!inTrash
                  ? llmMissing
                    ? button({
                        // Visible but disabled so §10.6 stays discoverable; no second "Configure" button here
                        // (the Card tab owns that call to action).
                        label: m.cardBatchButton(),
                        variant: "secondary",
                        size: "xs",
                        iconName: "sparkles",
                        disabled: true,
                        title: m.cardBatchNeedsLlmHint(),
                      })
                    : button({
                        label: m.cardBatchButton(),
                        variant: "secondary",
                        size: "xs",
                        iconName: "sparkles",
                        disabled: lib.items.length === 0,
                        onClick: () => openBatchExtractDialog("currentView"),
                      })
                  : button({
                      label: m.trashEmptyBtn(),
                      variant: "danger",
                      size: "xs",
                      iconName: "trash-2",
                      disabled: (lib.trashCount ?? lib.items.length) === 0,
                      onClick: () => void requestEmptyTrashConfirm(),
                    })}
                ${lib.viewMode === "table"
                  ? html`<div class="popover-anchor">
                      ${button({
                        label: m.tableColumns(),
                        variant: "secondary",
                        size: "xs",
                        iconName: "columns-3",
                        onClick: () => toggleColumnsMenu(),
                      })}
                      ${menuPopover({
                        open: lib.columnsMenuOpen,
                        ariaLabel: m.tableColumns(),
                        onClose: () => toggleColumnsMenu(false),
                        items: lib.columns
                          .filter((c) => c.key !== "status" && c.key !== "title")
                          .map((c) => ({
                            id: c.key,
                            label: columnLabel(c.key),
                            checked: c.visible,
                            onSelect: () => toggleColumnVisibility(c.key),
                          })),
                      })}
                    </div>`
                  : nothing}
              `}
        </div>`}

    ${renderBatchBar()}

    ${lib.error
      ? html`<div class="daemon-strip">
          ${icon("circle-x", 14)}
          <span class="grow ui-truncate ui-truncate-1" title=${lib.error}>${lib.error}</span>
          ${button({
            label: m.retryBtn(),
            size: "sm",
            variant: "secondary",
            onClick: () => void loadLibrary(true),
          })}
        </div>`
      : nothing}

    ${lib.loading && isEmpty
      ? skeletonList({ label: m.backendLoading(), shape: lib.viewMode === "table" ? "table" : "list" })
      : isEmpty
        ? hasQuery
          ? (() => {
              const isScopedSelection = !(
                lib.selection.kind === "bucket" && lib.selection.bucket === "all"
              );
              return emptyState({
                iconName: "search",
                title: m.emptySearchTitle(lib.query),
                description: m.emptySearchDesc(),
                actions: html`
                  ${button({
                    label:
                      isScopedSelection && lib.allTotal !== null
                        ? m.emptySearchReset(lib.allTotal)
                        : m.toolbarClearSearch(),
                    variant: "primary",
                    size: "sm",
                    onClick: () => {
                      if (isScopedSelection) {
                        setSelection({ kind: "bucket", bucket: "all" });
                      } else {
                        setSearchQuery("");
                      }
                    },
                  })}
                  ${lib.searchMatchAnyTerms.length > 0
                    ? button({
                        label: m.searchMatchAnyBtn(),
                        variant: "secondary",
                        size: "sm",
                        title: lib.searchMatchAnyTerms.join(" · "),
                        onClick: () => void matchAnySearch(),
                      })
                    : nothing}
                `,
              });
            })()
          : (lib.allTotal ?? 0) > 0
            ? (() => {
                const empty = bucketEmpty(lib.selection, m);
                const notAll = lib.selection.kind !== "bucket" || lib.selection.bucket !== "all";
                return emptyState({
                  iconName: empty.iconName,
                  title: empty.title,
                  description: empty.description,
                  actions: html`
                    ${empty.setupMcp
                      ? button({
                          label: m.emptyMcpSetup(),
                          variant: "primary",
                          size: "sm",
                          onClick: () => navigate({ name: "settings", section: "mcp" }),
                        })
                      : nothing}
                    ${notAll
                      ? button({
                          label: m.navAll(),
                          variant: empty.setupMcp ? "secondary" : "primary",
                          size: "sm",
                          onClick: () => setSelection({ kind: "bucket", bucket: "all" }),
                        })
                      : nothing}
                  `,
                });
              })()
            : emptyState({
                iconName: "library",
                title: m.emptyLibraryTitle(),
                description: m.emptyLibraryDesc(),
                hint: m.emptyLibraryShortcuts(
                  importShortcutText || formatShortcut({ mod: true, key: "i" }, app.platform),
                  paletteShortcutText || formatShortcut({ mod: true, key: "k" }, app.platform),
                ),
                actions: html`
                  ${isWeb
                    ? button({
                        label: m.importBibtexDoiBtn(),
                        variant: "primary",
                        iconName: "upload",
                        onClick: () => openImportDialog(),
                      })
                    : html`
                        ${button({
                          label: m.importPickFiles(),
                          variant: "primary",
                          iconName: "upload",
                          onClick: () => openImportDialog(),
                        })}
                        ${button({
                          label: m.importBibtexDoiBtn(),
                          variant: "secondary",
                          onClick: () => openImportDialog(),
                        })}
                      `}
                `,
              })
        : hasQuery
          ? renderSearchResultsList(onRefresh)
          : lib.viewMode === "table"
            ? renderCompactTable(onRefresh)
            : renderComfortableVirtualList(onRefresh)}
    ${renderBatchExtractDialog()}
    <span style="display:none" data-locale=${locale}></span>
  </main>`;
}

export function renderBatchExtractDialog(): TemplateResult | typeof nothing {
  const modal = extractionStore.get().batchModal;
  if (!modal.open) return nothing;
  const lib = libraryStore.get();
  const { m } = useMessages();
  const selectedPaper = lib.selectedPaperId
    ? lib.items.find((p) => p.id === lib.selectedPaperId) ??
      (lib.detailPaper?.id === lib.selectedPaperId ? lib.detailPaper : undefined)
    : undefined;
  const preview = modal.preview;
  const canSubmit =
    !modal.loadingPreview &&
    !modal.submitting &&
    Boolean(preview && preview.eligiblePapers > 0 && preview.llmConfigured);

  return dialog({
    open: true,
    size: "md",
    title: m.cardBatchTitle(),
    closeLabel: m.dismissBtn(),
    className: "batch-extract-dialog",
    onClose: () => closeBatchExtractDialog(),
    content: html`
      <div class="insp-stack">
        <div class="meta-label-block">
          <div class="meta-label-text">${m.cardBatchScopeLabel()}</div>
          <label class="insp-inline">
            <input
              type="radio"
              name="batch-extract-scope"
              value="currentView"
              .checked=${modal.scopeKind === "currentView"}
              @change=${() => setBatchExtractScopeKind("currentView")}
            />
            <span>${m.cardBatchScopeCurrentView(breadcrumbLabel())}</span>
          </label>
          ${lib.selectedPaperId
            ? html`<label class="insp-inline">
                <input
                  type="radio"
                  name="batch-extract-scope"
                  value="selectedPaper"
                  .checked=${modal.scopeKind === "selectedPaper"}
                  @change=${() => setBatchExtractScopeKind("selectedPaper")}
                />
                <span class="ui-truncate ui-truncate-1">
                  ${m.cardBatchScopeSelectedPaper(selectedPaper?.title || lib.selectedPaperId)}
                </span>
              </label>`
            : nothing}
        </div>

        <label class="insp-inline">
          <input
            type="checkbox"
            .checked=${modal.force}
            @change=${(e: Event) => setBatchExtractForce((e.target as HTMLInputElement).checked)}
          />
          <span>${m.cardBatchForceReextract()}</span>
        </label>

        ${modal.loadingPreview
          ? html`<div class="muted">${m.backendLoading()}</div>`
          : modal.previewError
            ? card({
                tone: "danger",
                padding: "sm",
                children: html`<div class="insp-inline">
                  ${icon("circle-x", 14)}
                  <span>${modal.previewError}</span>
                </div>`,
              })
            : preview
              ? card({
                  tone: "subtle",
                  padding: "sm",
                  children: html`<div class="insp-stack">
                    <div class="insp-inline">
                      <strong>${m.tableBatchExtract(preview.estimatedLlmCalls)}</strong>
                      ${preview.model ? html`<span class="mono muted">${preview.model}</span>` : nothing}
                    </div>
                    <div class="muted">
                      ${m.cardBatchPreviewSummary(
                        preview.eligiblePapers,
                        preview.skippedCached,
                        preview.skippedNoChunks,
                        preview.skippedPrivate,
                      )}
                    </div>
                    ${!preview.llmConfigured
                      ? html`<div class="warn-box">${m.cardBatchNoLlmWarning()}</div>`
                      : nothing}
                  </div>`,
                })
              : nothing}
      </div>
    `,
    footer: html`
      ${button({
        label: m.settingsCancel(),
        variant: "secondary",
        dialogFocus: !canSubmit,
        onClick: () => closeBatchExtractDialog(),
      })}
      ${button({
        label: m.cardBatchSubmit(),
        variant: "primary",
        iconName: "sparkles",
        disabled: !canSubmit,
        dialogFocus: canSubmit,
        onClick: () => void submitBatchExtract(),
      })}
    `,
  });
}


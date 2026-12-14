import { html, nothing, type TemplateResult } from "lit-html";
import "./graph.css";
import "./graphWorkspace.css";
import {
  appStore,
  closeDetailDrawer,
  isCompactDetailViewport,
  navigate,
  openDetailDrawer,
} from "../../../shell/app";
import {
  graphStore,
  loadGraph,
  openGraphExpandPanel,
  setGraphFiltersOpen,
  setGraphOptions,
  setGraphViewMode,
  type GraphDirection,
  type GraphViewMode,
} from "../state/graph";
import { libraryStore } from "../../library/state";
import { button, emptyState, iconButton, popoverPanel, segmentedControl, toggle } from "../../../ui/controls";
import { icon, type IconName } from "../../../ui/icons";
import { sanitizePaperText } from "../../../ui/sanitizer";
import { select } from "../../../ui/select";
import { useMessages } from "../../../i18n/i18n";
import { expandSeedIsPrivate, renderExpandDialog } from "./GraphExpandDialog";
import { renderGraphInspector } from "./GraphInspector";
import { renderGraphPaperList } from "./GraphPaperList";
import { renderGraphStage } from "./GraphStage";
import { truncateVisualUnits } from "./text";

export function renderGraphView(): TemplateResult {
  const app = appStore.get();
  const st = graphStore.get();
  const lib = libraryStore.get();
  const { m } = useMessages();
  const compact = isCompactDetailViewport(app.viewportWidth);
  const showMap = st.viewMode !== "list";

  const seedOptions = [
    { value: "", label: m.graphAllLocalOption() },
    ...(st.seedPaperId && !lib.items.some((p) => p.id === st.seedPaperId)
      ? [
          {
            value: st.seedPaperId,
            label: truncateVisualUnits(
              sanitizePaperText(
                st.nodes.find((n) => n.paperId === st.seedPaperId)?.title || m.graphSeedUnknownOption(),
              ),
              38,
            ),
          },
        ]
      : []),
    ...lib.items.map((p) => ({
      value: p.id,
      label: truncateVisualUnits(sanitizePaperText(p.title), 38),
    })),
  ];

  const hasCustomFilters =
    st.direction !== "both" ||
    st.depth !== 1 ||
    !st.includeExternal ||
    st.includeUnmatchedRefs;

  return html`<div class="graph-body">
    <main class="main-col">
      <header class="topbar">
        <div class="crumb">
          <span class="crumb-title" title=${m.graphTitle()}>${m.graphTitle()}</span>
          ${st.nodes.length > 0
            ? html`<span class="sub-count">${m.graphStatsSummary(st.nodes.length, st.edges.length)}</span>`
            : nothing}
        </div>

        <span class="grow"></span>

        ${segmentedControl<GraphViewMode>({
          ariaLabel: m.graphViewModeAria(),
          size: "sm",
          value: st.viewMode,
          options: [
            ["map", m.graphMapMode(), "git-fork"],
            ["timeline", m.graphTimelineMode(), "sliders-horizontal"],
            ["list", m.graphListMode(), "list"],
          ].map(([value, text, iconName]) => ({
            value: value as GraphViewMode,
            // Labels drop out on compact viewports so the toolbar never overflows; the name stays in aria/title.
            label: compact ? undefined : text,
            ariaLabel: text,
            title: text,
            iconName: iconName as IconName,
          })),
          onChange: (mode) => setGraphViewMode(mode),
        })}

        <div class="popover-anchor">
          ${iconButton({
            iconName: "filter",
            size: "sm",
            ariaLabel: m.graphFiltersBtn(),
            title: m.graphFiltersBtn(),
            dataAction: "graph-filters",
            active: st.filtersOpen || hasCustomFilters,
            ariaExpanded: st.filtersOpen,
            onClick: () => setGraphFiltersOpen(!st.filtersOpen),
          })}
          ${popoverPanel({
            open: st.filtersOpen,
            panelId: "graph-filters-popover",
            ariaLabel: m.graphFiltersBtn(),
            className: "graph-filter-popover",
            onClose: () => setGraphFiltersOpen(false),
            content: html`
              <div class="graph-filter-section">
                <div class="ws-inline-nowrap">
                  <span class="ws-label grow">${m.graphSeedSelectAria()}</span>
                  ${st.seedPaperId
                    ? button({
                        label: m.graphClearSeedBtn(),
                        size: "xs",
                        variant: "ghost",
                        iconName: "x",
                        onClick: () => void loadGraph(null),
                      })
                    : nothing}
                </div>
                ${select({
                  size: "sm",
                  className: "graph-seed-select",
                  ariaLabel: m.graphSeedSelectAria(),
                  value: st.seedPaperId ?? "",
                  options: seedOptions,
                  onChange: (val) => void loadGraph(val || null),
                })}
              </div>

              <div class="graph-filter-section">
                <span class="ws-label">${m.graphDirectionLabel()}</span>
                ${segmentedControl<GraphDirection>({
                  ariaLabel: m.graphDirectionLabel(),
                  size: "sm",
                  value: st.direction,
                  options: [
                    { value: "both", label: m.graphDirBoth() },
                    { value: "outgoing", label: m.graphDirOutgoing() },
                    { value: "incoming", label: m.graphDirIncoming() },
                  ],
                  onChange: (direction) => setGraphOptions({ direction }),
                })}
              </div>

              <div class="graph-filter-section">
                <span class="ws-label">${m.graphDepthLabel()}</span>
                ${segmentedControl<"1" | "2" | "3">({
                  ariaLabel: m.graphDepthLabel(),
                  size: "sm",
                  value: String(st.depth) as "1" | "2" | "3",
                  options: [
                    { value: "1", label: "1" },
                    { value: "2", label: "2" },
                    { value: "3", label: "3" },
                  ],
                  onChange: (d) => setGraphOptions({ depth: Number(d) as 1 | 2 | 3 }),
                })}
              </div>

              <div class="graph-filter-rule" role="separator"></div>

              <div class="ws-stack">
                <div class="graph-filter-toggle" data-testid="graph-include-external">
                  <span class="ws-label">${m.graphIncludeExternal()}</span>
                  ${toggle({
                    checked: st.includeExternal,
                    ariaLabel: m.graphIncludeExternal(),
                    onToggle: (includeExternal) => setGraphOptions({ includeExternal }),
                  })}
                </div>

                <div class="graph-filter-toggle" data-testid="graph-include-unmatched">
                  <span class="ws-label">${m.graphIncludeUnmatched()}</span>
                  ${toggle({
                    checked: st.includeUnmatchedRefs,
                    ariaLabel: m.graphIncludeUnmatched(),
                    onToggle: (includeUnmatchedRefs) => setGraphOptions({ includeUnmatchedRefs }),
                  })}
                </div>
              </div>
            `,
          })}
        </div>

        ${button({
          label: m.graphExpandBtn(),
          dataAction: "graph-expand",
          size: "sm",
          variant: "primary",
          iconName: "sparkles",
          disabled: expandSeedIsPrivate(),
          title: expandSeedIsPrivate() ? m.graphExpandPrivateSeedWarn() : undefined,
          onClick: () => void openGraphExpandPanel(),
        })}

        ${compact
          ? iconButton({
              iconName: "info",
              size: "sm",
              ariaLabel: m.graphInspectorAria(),
              title: m.graphInspectorAria(),
              active: app.detailDrawerOpen,
              onClick: () => (app.detailDrawerOpen ? closeDetailDrawer() : openDetailDrawer()),
            })
          : nothing}
      </header>

      ${st.unavailable || st.error
        ? html`<div class="warn-box ws-banner">
            <div class="ws-inline-nowrap">
              ${icon(st.unavailable ? "server-off" : "triangle-alert", 14)}
              <span class="grow">${st.error || m.serviceTemporarilyUnavailable()}</span>
              ${button({
                label: m.retryBtn(),
                size: "sm",
                variant: "secondary",
                onClick: () => void loadGraph(),
              })}
            </div>
            ${st.errorDetail
              ? html`<div class="ws-banner-detail" data-testid="graph-error-detail">${m.opErrDetailLine(st.errorDetail)}</div>`
              : nothing}
          </div>`
        : nothing}

      ${st.truncated
        ? html`<div class="warn-box ws-banner">
            <div class="ws-inline-nowrap">
              ${icon("triangle-alert", 14)}
              <span>${m.graphTruncatedNotice()}</span>
            </div>
          </div>`
        : nothing}

      ${st.nodes.length === 0
        ? st.error || st.unavailable
          ? nothing
          : emptyState({
            iconName: "git-fork",
            title: m.graphTitle(),
            description: m.graphEmptyDesc(),
            actions: button({
              label: m.viewBackToLibrary(),
              size: "sm",
              variant: "secondary",
              onClick: () => navigate({ name: "library" }),
            }),
          })
        : showMap
          ? renderGraphStage()
          : renderGraphPaperList({ wide: true })}
    </main>

    ${renderGraphInspector()}
    ${renderExpandDialog()}
  </div>`;
}

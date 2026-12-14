import { html, nothing, type TemplateResult } from "lit-html";
import "./graph.css";
import "./graphWorkspace.css";
import {
  appStore,
  closeDetailDrawer,
  isCompactDetailViewport,
  isNarrowSidebarViewport,
  navigate,
  openDetailDrawer,
  toggleSidebar,
} from "../../../shell/app";
import {
  graphStore,
  loadGraph,
  openGraphExpandPanel,
  setGraphOptions,
  setGraphViewMode,
  type GraphDirection,
  type GraphViewMode,
} from "../state/graph";
import { libraryStore } from "../../library/state";
import { button, emptyState, iconButton, segmentedControl, toggle } from "../../../ui/controls";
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
  const narrowSidebar = app.sidebarCollapsed || isNarrowSidebarViewport(app.viewportWidth);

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

  return html`<div class="graph-body">
    <main class="main-col">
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
        <div class="crumb">
          <span class="crumb-title" title=${m.graphTitle()}>${m.graphTitle()}</span>
          ${st.nodes.length > 0
            ? html`<span class="sub-count">${m.graphStatsSummary(st.nodes.length, st.edges.length)}</span>`
            : nothing}
        </div>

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

        <span class="grow"></span>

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

      <div class="graph-subbar">
        ${select({
          size: "sm",
          className: "graph-seed-select",
          ariaLabel: m.graphSeedSelectAria(),
          value: st.seedPaperId ?? "",
          options: seedOptions,
          onChange: (val) => void loadGraph(val || null),
        })}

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

        ${st.seedPaperId
          ? button({
              label: m.graphClearSeedBtn(),
              size: "xs",
              variant: "ghost",
              iconName: "x",
              onClick: () => void loadGraph(null),
            })
          : nothing}

        <div class="ws-inline-nowrap" data-testid="graph-include-external">
          ${toggle({
            checked: st.includeExternal,
            ariaLabel: m.graphIncludeExternal(),
            onToggle: (includeExternal) => setGraphOptions({ includeExternal }),
          })}
          <span class="ws-label">${m.graphIncludeExternal()}</span>
        </div>

        <div class="ws-inline-nowrap" data-testid="graph-include-unmatched">
          ${toggle({
            checked: st.includeUnmatchedRefs,
            ariaLabel: m.graphIncludeUnmatched(),
            onToggle: (includeUnmatchedRefs) => setGraphOptions({ includeUnmatchedRefs }),
          })}
          <span class="ws-label">${m.graphIncludeUnmatched()}</span>
        </div>

        <span class="grow"></span>

      </div>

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

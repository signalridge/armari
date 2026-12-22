import { html, nothing, type TemplateResult } from "lit-html";
import "./graph.css";
import "./graphWorkspace.css";
import {
  appStore,
  closeDetailDrawer,
  isCompactDetailViewport,
  isNarrowSidebarViewport,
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
import { button, iconButton, popoverPanel, segmentedControl, toggle } from "../../../ui/controls";
import { icon, type IconName } from "../../../ui/icons";
import type { UIPlatform } from "../../../ui/platform";
import { sanitizePaperText } from "../../../ui/sanitizer";
import { select } from "../../../ui/select";
import { useMessages } from "../../../i18n/i18n";
import { expandSeedIsPrivate } from "./GraphExpandDialog";
import { displayTitle, nodeLabel, truncateVisualUnits } from "./text";

const RAIL_WIDTH_PX = 232;
const INSPECTOR_END_WIDTH_PX = 376;
const START_COLLAPSED_MAC_PX = 160;
const START_COLLAPSED_OTHER_PX = 88;
const END_WIN_PX = 146;
const END_LINUX_PX = 128;
const END_MAC_PX = 8;
const SEG_COMPACT_ROOM_PX = 585;
const EXPAND_COMPACT_ROOM_PX = 440;
/** Below this room the filter button drops its summary; the tooltip and popover still carry it. */
const SCOPE_META_ROOM_PX = 720;

function estimateGraphTopbarRoom(
  viewportWidth: number,
  railDocked: boolean,
  inspectorDocked: boolean,
  platform: UIPlatform,
): number {
  const startW = railDocked
    ? RAIL_WIDTH_PX
    : platform === "mac"
      ? START_COLLAPSED_MAC_PX
      : START_COLLAPSED_OTHER_PX;
  const endW = inspectorDocked
    ? INSPECTOR_END_WIDTH_PX
    : platform === "win"
      ? END_WIN_PX
      : platform === "linux"
        ? END_LINUX_PX
        : END_MAC_PX;
  return Math.max(0, viewportWidth - startW - endW);
}

/** Returns the localized node/edge summary displayed in the status bar on the Graph route. */
export function graphStatusSummary(): string {
  const st = graphStore.get();
  const { m } = useMessages();
  return m.graphStatsSummary(st.nodes.length, st.edges.length);
}

/** Unified titlebar toolbar for the Citation Graph workspace. */
export function renderGraphTopbar(): TemplateResult {
  const app = appStore.get();
  const st = graphStore.get();
  const lib = libraryStore.get();
  const { m } = useMessages();

  const compact = isCompactDetailViewport(app.viewportWidth);
  const railDocked = !isNarrowSidebarViewport(app.viewportWidth) && !app.sidebarCollapsed;
  const room = estimateGraphTopbarRoom(app.viewportWidth, railDocked, !compact, app.platform);
  const segCompact = room < SEG_COMPACT_ROOM_PX;
  const expandCompact = room < EXPAND_COMPACT_ROOM_PX;
  const showScopeMeta = room >= SCOPE_META_ROOM_PX;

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

  const seedNode = st.seedPaperId
    ? st.nodes.find((n) => n.paperId === st.seedPaperId) ?? null
    : null;
  const seedShort = seedNode
    ? nodeLabel(seedNode)
    : st.seedPaperId
      ? m.graphSeedUnknownOption()
      : "";
  const filterMeta: string[] = [];
  if (st.direction === "outgoing") filterMeta.push(m.graphDirOutgoing());
  else if (st.direction === "incoming") filterMeta.push(m.graphDirIncoming());
  if (st.depth > 1) filterMeta.push(String(st.depth));
  if (st.includeUnmatchedRefs) filterMeta.push(m.graphIncludeUnmatched());

  const hasCustomFilters =
    st.direction !== "both" ||
    st.depth !== 1 ||
    !st.includeExternal ||
    st.includeUnmatchedRefs;
  const isFiltered = Boolean(st.seedPaperId || hasCustomFilters);
  const scopeLabel = seedShort || m.graphAllLocalOption();
  const scopeTitle = seedNode
    ? displayTitle(seedNode).raw
    : filterMeta.length > 0
      ? `${scopeLabel} · ${filterMeta.join(" · ")}`
      : m.graphFiltersBtn();

  return html`<header class="topbar graph-topbar">
    <h1 class="graph-sr-only">${m.graphTitle()}</h1>

    <div class="popover-anchor graph-scope ${st.seedPaperId ? "has-seed" : ""}">
      <button
        type="button"
        class="graph-scope-btn ${st.filtersOpen ? "is-open" : ""} ${isFiltered ? "is-filtered" : ""}"
        data-action="graph-filters"
        aria-label=${m.graphFiltersBtn()}
        aria-expanded=${st.filtersOpen ? "true" : "false"}
        title=${scopeTitle}
        @click=${() => setGraphFiltersOpen(!st.filtersOpen)}
      >
        <span class="graph-scope-ic" aria-hidden="true">${icon("filter", 14)}</span>
        <span class="graph-scope-label">${scopeLabel}</span>
        ${showScopeMeta && filterMeta.length > 0
          ? html`<span class="graph-scope-meta">${filterMeta.join(" · ")}</span>`
          : nothing}
        <span class="graph-scope-caret" aria-hidden="true">${icon("chevron-down", 12)}</span>
      </button>
      ${st.seedPaperId
        ? iconButton({
            iconName: "x",
            size: "sm",
            className: "graph-scope-clear",
            ariaLabel: m.graphClearSeedBtn(),
            title: m.graphClearSeedBtn(),
            onClick: () => void loadGraph(null),
          })
        : nothing}
      ${popoverPanel({
        open: st.filtersOpen,
        align: "start",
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

    <span class="grow graph-topbar-drag"></span>

    ${segmentedControl<GraphViewMode>({
      ariaLabel: m.graphViewModeAria(),
      size: "sm",
      value: st.viewMode,
      options: [
        ["map", m.graphMapMode(), "git-fork"],
        ["timeline", m.graphTimelineMode(), "clock"],
        ["list", m.graphListMode(), "list"],
      ].map(([value, text, iconName]) => ({
        value: value as GraphViewMode,
        label: segCompact ? undefined : text,
        ariaLabel: text,
        title: text,
        iconName: iconName as IconName,
      })),
      onChange: (mode) => setGraphViewMode(mode),
    })}

    ${expandCompact
      ? iconButton({
          iconName: "sparkles",
          size: "sm",
          ariaLabel: m.graphExpandBtn(),
          title: expandSeedIsPrivate() ? m.graphExpandPrivateSeedWarn() : m.graphExpandBtn(),
          dataAction: "graph-expand",
          disabled: expandSeedIsPrivate(),
          className: "graph-expand-compact",
          onClick: () => void openGraphExpandPanel(),
        })
      : button({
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
  </header>`;
}

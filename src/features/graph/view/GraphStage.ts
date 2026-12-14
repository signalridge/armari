import { html, nothing, type TemplateResult } from "lit-html";
import { ref } from "lit-html/directives/ref.js";
import { appStore } from "../../../shell/app";
import {
  clearGraphSelection,
  graphStore,
  loadGraph,
  openGraphExpandPanel,
  setGraphFiltersOpen,
  setGraphLegendOpen,
  setGraphOptions,
  setGraphSideListOpen,
} from "../state/graph";
import { button, iconButton } from "../../../ui/controls";
import { formatNumber } from "../../../ui/format";
import { useMessages } from "../../../i18n/i18n";
import { activateGraphNode } from "./actions";
import { graphMap } from "./controller";
import { renderGraphLegend } from "./GraphLegend";
import { renderGraphPaperList } from "./GraphPaperList";
import { displayTitle, nodeLabel } from "./text";
import { openGraphPaper, renderGraphTooltip } from "./GraphTooltip";
import { yearScale } from "./scales";
import { timelineAxisEmpty } from "./scene";
import { openGraphExpandPanel as expandFrom } from "../state/graph";

/** Minimum app viewport width (px) at which the paper list can sit beside the canvas. */
export const SIDE_LIST_MIN_VIEWPORT = 900;
/** Viewport width (px) at which the paper list opens automatically without squeezing the canvas. */
export const SIDE_LIST_AUTO_OPEN_VIEWPORT = 1520;

let lastScrolledSelection: string | null = null;

/** Module-level so lit sees the same ref callback on every render (a fresh closure would detach and re-attach the canvas). */
const mapRef = (el?: Element): void => {
  if (el) graphMap.attach(el);
  else graphMap.detach();
};

function markFocus(id: string | null): void {
  if (typeof document === "undefined") return;
  for (const el of document.querySelectorAll<HTMLElement>("[data-graph-node]")) {
    if (el.dataset.graphNode === id) el.setAttribute("data-hover", "true");
    else el.removeAttribute("data-hover");
  }
}

function scrollSelectionIntoView(selectedId: string | null): void {
  if (selectedId === lastScrolledSelection) return;
  lastScrolledSelection = selectedId;
  if (!selectedId || typeof document === "undefined") return;
  queueMicrotask(() => {
    const row = [...document.querySelectorAll<HTMLElement>("[data-graph-node]")].find((el) => el.dataset.graphNode === selectedId);
    row?.scrollIntoView?.({ block: "nearest" });
  });
}

/** Map / timeline stage: canvas host, optional paper list beside it, legend and hints. */
export function renderGraphStage(): TemplateResult {
  const st = graphStore.get();
  const app = appStore.get();
  const { m, locale } = useMessages();
  const mode = st.viewMode === "timeline" ? "timeline" : "map";
  const listOpen =
    (st.sideListOpen ?? app.viewportWidth >= SIDE_LIST_AUTO_OPEN_VIEWPORT) &&
    app.viewportWidth >= SIDE_LIST_MIN_VIEWPORT;

  const years = st.nodes.map((n) => n.year).filter((y): y is number => typeof y === "number");
  const ys = yearScale(years);
  const { minYear, maxYear } = ys;
  const legendOpen =
    st.legendOpen ?? (!listOpen && st.edges.length > 0 && app.viewportWidth >= 1200);

  graphMap.setAriaLabel(m.graphCanvasAria());
  graphMap.setCallbacks({
    onSelect: (id) => activateGraphNode(id),
    onActivate: (id) => {
      const paperId = graphStore.get().nodes.find((n) => n.id === id)?.paperId;
      if (paperId) void loadGraph(paperId);
    },
    onClear: () => clearGraphSelection(),
    onFocusChange: (id) => markFocus(id),
    renderTooltip: (el, node) => renderGraphTooltip(el, node),
    describe: (sn) => {
      const title = displayTitle(sn.node).text;
      const citations = formatNumber(sn.citations, locale);
      const connections = formatNumber(sn.counts.citedBy + sn.counts.cites, locale);
      return sn.node.year
        ? m.graphNodeAnnounce(title, String(sn.node.year), citations, connections)
        : m.graphNodeAnnounceNoYear(title, citations, connections);
    },
    onOpen: (sn) => openGraphPaper(sn.node),
    onExpandFrom: (sn) => void expandFrom(sn.node.paperId ?? null),
  });
  const pathNodeIds = new Set<string>();
  const pathEdgeKeys = new Set<string>();
  for (const p of st.paths.items) {
    for (const nid of p.nodeIds) pathNodeIds.add(nid);
    for (const e of p.edges) pathEdgeKeys.add(`${e.citingId}->${e.citedId}`);
  }
  graphMap.update({
    nodes: st.nodes,
    edges: st.edges,
    seedIds: st.seedNodeIds,
    mode,
    selectedId: st.selectedNodeId,
    pathNodeIds,
    pathEdgeKeys,
    unknownYearLabel: m.graphTimelineUnknownYear(),
    beforeYearLabel: m.graphTimelineBefore(String(ys.minYear)),
    shelfLabel: m.graphIsolatedShelf(),
  });
  scrollSelectionIntoView(st.selectedNodeId);

  const seedNode = st.seedPaperId
    ? st.nodes.find((n) => n.paperId === st.seedPaperId) ?? null
    : null;
  const seedShort = seedNode ? nodeLabel(seedNode) : st.seedPaperId ? m.graphSeedUnknownOption() : "";
  const filterMeta: string[] = [];
  if (st.direction === "outgoing") filterMeta.push(m.graphDirOutgoing());
  else if (st.direction === "incoming") filterMeta.push(m.graphDirIncoming());
  if (st.depth > 1) filterMeta.push(`${st.depth}`);
  if (st.includeUnmatchedRefs) filterMeta.push(m.graphIncludeUnmatched());
  const showContextPill = Boolean(st.seedPaperId || filterMeta.length > 0);

  return html`<div class="graph-stage">
    ${listOpen
      ? html`<aside class="graph-side" aria-label=${m.graphToggleList()}>${renderGraphPaperList()}</aside>`
      : nothing}
    <div class="graph-canvas-stage" role="region" aria-label=${m.graphTitle()}>
      <div class="graph-map" ${ref(mapRef)}></div>
      ${listOpen ? nothing : renderGraphPaperList({ mirrorOnly: true })}
      ${showContextPill || st.edges.length === 0
        ? html`<div class="graph-top-stack">
            ${showContextPill
              ? html`<div class="graph-context-pill">
                  <button
                    type="button"
                    class="graph-context-btn"
                    title=${seedNode ? displayTitle(seedNode).raw : m.graphFiltersBtn()}
                    @click=${() => setGraphFiltersOpen(true)}
                  >
                    ${st.seedPaperId ? html`<span class="graph-context-dot" aria-hidden="true"></span>` : nothing}
                    <span class="graph-context-text">${seedShort || m.graphAllLocalOption()}</span>
                    ${filterMeta.length > 0
                      ? html`<span class="graph-context-meta">${filterMeta.join(" · ")}</span>`
                      : nothing}
                  </button>
                  ${st.seedPaperId
                    ? iconButton({
                        iconName: "x",
                        size: "xs",
                        ariaLabel: m.graphClearSeedBtn(),
                        title: m.graphClearSeedBtn(),
                        onClick: () => void loadGraph(null),
                      })
                    : nothing}
                </div>`
              : nothing}
            ${st.edges.length === 0
              ? html`<div class="graph-isolated-hint">
                  <p class="graph-isolated-text">${m.graphNoCachedEdgesHint()}</p>
                  <div class="ws-inline">
                    ${!st.includeUnmatchedRefs
                      ? button({
                          label: m.graphIncludeUnmatched(),
                          size: "sm",
                          variant: "secondary",
                          onClick: () => setGraphOptions({ includeUnmatchedRefs: true }),
                        })
                      : nothing}
                    ${button({
                      label: m.graphExpandTitle(),
                      size: "sm",
                      variant: "secondary",
                      iconName: "sparkles",
                      onClick: () => void openGraphExpandPanel(),
                    })}
                  </div>
                </div>`
              : nothing}
          </div>`
        : nothing}
      <div class="graph-bottom-bar">
        <div class="graph-controls" role="group" aria-label=${m.graphViewModeAria()}>
          ${app.viewportWidth >= SIDE_LIST_MIN_VIEWPORT
            ? iconButton({
                iconName: "panel-left",
                size: "sm",
                ariaLabel: m.graphToggleList(),
                title: m.graphToggleList(),
                active: listOpen,
                ariaExpanded: listOpen,
                onClick: () => setGraphSideListOpen(!listOpen),
              })
            : nothing}
          ${iconButton({ iconName: "minus", size: "sm", ariaLabel: m.graphZoomOut(), title: m.graphZoomOut(), onClick: () => graphMap.zoomBy(0.8) })}
          ${iconButton({ iconName: "plus", size: "sm", ariaLabel: m.graphZoomIn(), title: m.graphZoomIn(), onClick: () => graphMap.zoomBy(1.25) })}
          ${iconButton({ iconName: "maximize-2", size: "sm", ariaLabel: m.graphFitView(), title: m.graphFitView(), onClick: () => graphMap.fit() })}
        </div>
        ${renderGraphLegend({
          mode,
          minYear,
          maxYear,
          clampedBelow: ys.clampedBelow,
          open: legendOpen,
          onToggle: setGraphLegendOpen,
        })}
      </div>
      ${mode === "timeline" && !timelineAxisEmpty(graphMap.getScene() ?? { nodes: [] })
        ? html`<p class="graph-axis-label" aria-hidden="true">
            ${graphMap.getScene()?.yMetric === "degree" ? m.graphTimelineYAxisDegree() : m.graphTimelineYAxis()}
          </p>`
        : nothing}
    </div>
  </div>`;
}

import { html, nothing, type TemplateResult } from "lit-html";
import type { Node } from "../../../api/ops.gen";
import { graphStore } from "../state/graph";
import { badge } from "../../../ui/badge";
import { formatNumber } from "../../../ui/format";
import { useMessages } from "../../../i18n/i18n";
import { formatVenueBadge } from "../../../ui/venue";
import { activateGraphNode } from "./actions";
import { graphMap, graphNodeDomId } from "./controller";
import { connectionCounts, directionalCounts } from "./degree";
import { yearScale } from "./scales";
import { authorsShort, displayTitle } from "./text";
import { readGraphTheme, yearColor } from "./theme";

/** Seeds first, then most cited, then newest: the order of the list beside the map. */
export function sortedGraphNodes(nodes: readonly Node[], seedIds: readonly string[]): Node[] {
  const seeds = new Set(seedIds);
  return [...nodes].sort(
    (a, b) =>
      Number(seeds.has(b.id)) - Number(seeds.has(a.id)) ||
      (b.citationCount ?? 0) - (a.citationCount ?? 0) ||
      (b.year ?? 0) - (a.year ?? 0) ||
      (a.id < b.id ? -1 : 1),
  );
}

export interface PaperListProps {
  /** Visually hidden (but still exposed to assistive tech) mirror of the canvas. */
  mirrorOnly?: boolean;
  /** Full-width list mode (no side-panel chrome). */
  wide?: boolean;
}

/** Selectable paper list kept in sync with the canvas: selection via the store, hover via the controller. */
export function renderGraphPaperList(props: PaperListProps = {}): TemplateResult {
  const st = graphStore.get();
  const { m, locale } = useMessages();
  const seeds = new Set(st.seedNodeIds);
  const years = st.nodes.map((n) => n.year).filter((y): y is number => typeof y === "number");
  const ys = yearScale(years);
  const localCounts = directionalCounts(st.edges);
  const theme = readGraphTheme();
  const cls = ["ui-list", props.mirrorOnly ? "graph-sr-only" : "", props.wide ? "graph-wide-list" : "graph-side-body"]
    .filter(Boolean)
    .join(" ");

  return html`<div
    class=${cls}
    role="listbox"
    aria-label=${m.graphTitle()}
    ?data-mirror=${props.mirrorOnly}
    @pointerleave=${() => graphMap.setExternalHover(null)}
  >
    ${sortedGraphNodes(st.nodes, st.seedNodeIds).map((node) => {
      const selected = st.selectedNodeId === node.id;
      const { text: title, raw: rawTitle } = displayTitle(node);
      const venue = formatVenueBadge(node.venue, undefined, node.year);
      const who = authorsShort(node);
      const counts = connectionCounts(node, localCounts.get(node.id));
      const color = yearColor(theme, ys.t(node.year));
      const dotCls = `graph-dot ${node.inLibrary ? "is-filled" : "is-hollow"} ${seeds.has(node.id) ? "is-seed" : ""}`;
      return html`<div
        class="ui-list-item is-interactive ${selected ? "is-selected" : ""}"
        id=${graphNodeDomId(node.id)}
        data-graph-node=${node.id}
        role="option"
        tabindex=${props.mirrorOnly ? "-1" : "0"}
        aria-selected=${selected ? "true" : "false"}
        @click=${() => activateGraphNode(node.id)}
        @pointerenter=${() => graphMap.setExternalHover(node.id)}
        @focus=${() => graphMap.setExternalHover(node.id)}
        @blur=${() => graphMap.setExternalHover(null)}
        @keydown=${(e: KeyboardEvent) => {
          if (e.key === "Enter" || e.key === " ") {
            e.preventDefault();
            activateGraphNode(node.id);
          }
        }}
      >
        <span class=${dotCls} style="--dot:${color}" aria-hidden="true"></span>
        <span class="graph-side-text">
          <span class="graph-side-title ui-truncate ui-truncate-2" data-paper-content title=${rawTitle}>${title}</span>
          <span class="graph-side-meta">
            ${seeds.has(node.id) ? badge({ label: m.graphSeedBadge(), tone: "accent" }) : nothing}
            ${who ? html`<span class="ui-truncate ui-truncate-1" data-paper-content>${who}</span>` : nothing}
            ${venue.text
              ? html`<span class="ui-truncate ui-truncate-1" title=${venue.tooltip}>${venue.text}</span>`
              : node.year
                ? html`<span class="tnum">${node.year}</span>`
                : nothing}
            ${typeof node.citationCount === "number"
              ? html`<span class="tnum">${m.discoverCitationsCount(node.citationCount)}</span>`
              : nothing}
            ${node.inLibrary
              ? badge({ label: m.feedInLibraryPill(), tone: "ok" })
              : badge({ label: m.graphExternalCacheBadge() })}
            <span class="tnum">↓${formatNumber(counts.citedBy, locale)} ↑${formatNumber(counts.cites, locale)}</span>
          </span>
        </span>
      </div>`;
    })}
  </div>`;
}

import { html, nothing, render } from "lit-html";
import { appStore, navigate } from "../../../shell/app";
import { addGraphNodeToLibrary, graphStore, openGraphExpandPanel } from "../state/graph";
import { selectPaper } from "../../library/state";
import { badge } from "../../../ui/badge";
import { button } from "../../../ui/controls";
import { formatNumber } from "../../../ui/format";
import { useMessages } from "../../../i18n/i18n";
import { formatVenueBadge } from "../../../ui/venue";
import type { SceneNode } from "./scene";
import { authorsShort, displayTitle } from "./text";

/** Best external URL for a graph paper that is not in the library (null when none is known). */
export function externalPaperUrl(node: {
  url?: string;
  doi?: string;
  arxivId?: string;
}): string | null {
  if (node.url && /^https?:\/\//i.test(node.url)) return node.url;
  if (node.doi) return `https://doi.org/${encodeURIComponent(node.doi).replace(/%2F/gi, "/")}`;
  if (node.arxivId) return `https://arxiv.org/abs/${node.arxivId}`;
  return null;
}

/** Opens a graph paper: library papers in the Library view, external ones in the system browser. */
export function openGraphPaper(node: SceneNode["node"]): void {
  if (node.paperId) {
    selectPaper(node.paperId);
    navigate({ name: "library" });
    return;
  }
  const url = externalPaperUrl(node);
  if (url) window.open(url, "_blank", "noopener,noreferrer");
}

/** Renders the hover/keyboard tooltip card for a node into the controller-owned element. */
export function renderGraphTooltip(el: HTMLElement, sn: SceneNode | null): void {
  if (!sn) {
    render(nothing, el);
    return;
  }
  const n = sn.node;
  const { m, locale } = useMessages();
  void appStore;
  const { text: title, raw: rawTitle } = displayTitle(n);
  const who = authorsShort(n);
  const venue = formatVenueBadge(n.venue, undefined, n.year);
  const adding = graphStore.get().addingNodeIds.includes(n.id);
  const canOpen = Boolean(n.paperId || externalPaperUrl(n));
  render(
    html`<div class="graph-tip-body" role="group" aria-label=${title}>
      <p class="graph-tip-title" data-paper-content title=${rawTitle}>${title}</p>
      <p class="graph-tip-meta">
        ${who ? html`<span data-paper-content>${who}</span>` : nothing}
        ${venue.text
          ? html`<span class="ui-truncate ui-truncate-1" title=${venue.tooltip}>${venue.text}</span>`
          : n.year
            ? html`<span class="tnum">${n.year}</span>`
            : nothing}
      </p>
      <p class="graph-tip-meta">
        ${n.inLibrary
          ? badge({ label: m.feedInLibraryPill(), tone: "ok" })
          : badge({ label: m.graphExternalCacheBadge() })}
        ${typeof n.citationCount === "number"
          ? html`<span class="tnum">${m.discoverCitationsCount(n.citationCount)}</span>`
          : nothing}
        <span class="tnum">${m.graphDegreeStats(formatNumber(sn.counts.citedBy, locale), formatNumber(sn.counts.cites, locale))}</span>
      </p>
      <div class="graph-tip-actions">
        ${button({
          label: m.graphTipOpen(),
          size: "xs",
          variant: "secondary",
          iconName: n.inLibrary ? "book-open" : "external-link",
          disabled: !canOpen,
          onClick: () => openGraphPaper(n),
        })}
        ${!n.inLibrary && n.title.trim()
          ? button({
              label: m.discoverAddToLibrary(),
              size: "xs",
              variant: "secondary",
              iconName: "plus",
              disabled: adding,
              onClick: () => void addGraphNodeToLibrary(n),
            })
          : nothing}
        ${button({
          label: m.graphTipExpandFrom(),
          size: "xs",
          variant: "ghost",
          iconName: "sparkles",
          disabled: !n.paperId,
          onClick: () => void openGraphExpandPanel(n.paperId ?? null),
        })}
      </div>
    </div>`,
    el,
  );
}

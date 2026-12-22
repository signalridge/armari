import { html, nothing, type TemplateResult } from "lit-html";
import { appStore, closeDetailDrawer, isCompactDetailViewport, navigate } from "../../../shell/app";
import {
  addGraphNodeToLibrary,
  findGraphPaths,
  graphStore,
  loadGraph,
  loadGraphNeighbors,
  setGraphInspectorTab,
  setGraphNeighborSort,
  setGraphPathsInput,
  type GraphInspectorTab,
  type GraphNeighborSort,
} from "../state/graph";
import { libraryStore, selectPaper } from "../../library/state";
import { badge } from "../../../ui/badge";
import { button } from "../../../ui/controls";
import { drawer } from "../../../ui/drawer";
import { sanitizePaperText } from "../../../ui/sanitizer";
import { card } from "../../../ui/section";
import { select } from "../../../ui/select";
import { tabs } from "../../../ui/tabs";
import type { ToolbarActionItem } from "../../../ui/toolbar";
import { formatCreatorName } from "../../../ui/creators";
import { formatNumber } from "../../../ui/format";
import { formatCitationIntentLabel, formatGraphDirectionLabel, useMessages } from "../../../i18n/i18n";
import { textInput } from "../../../ui/controls";
import { directionalCounts, inspectorCounts } from "./degree";
import { displayTitle, truncateVisualUnits } from "./text";
import { activateGraphNode } from "./actions";

/** Right-hand inspector (or compact drawer): neighbours, citation contexts and shortest paths. */
export function renderGraphInspector(): TemplateResult | typeof nothing {
  const app = appStore.get();
  const st = graphStore.get();
  const lib = libraryStore.get();
  const { m, locale } = useMessages();

  const compact = isCompactDetailViewport(app.viewportWidth);
  if (compact && !app.detailDrawerOpen) {
    return nothing;
  }

  const node = st.nodes.find((n) => n.id === st.selectedNodeId) ?? null;
  // Counts and neighbours follow the edges currently drawn; the server list (cached provider data)
  // is used while it is at least as complete, otherwise the visible graph's own links are listed.
  const localEdges = node ? st.edges.filter((e) => e.citingId === node.id || e.citedId === node.id) : [];
  const counts = node ? inspectorCounts(node, directionalCounts(st.edges).get(node.id), st.neighbors.seed) : null;
  const byId = new Map(st.nodes.map((n) => [n.id, n]));
  const localNeighbors = localEdges.flatMap((e) => {
    const outgoing = e.citingId === node!.id;
    const other = byId.get(outgoing ? e.citedId : e.citingId);
    if (!other || other.id === node!.id) return [];
    return [{ node: other, direction: outgoing ? ("outgoing" as const) : ("incoming" as const), isInfluential: Boolean(e.isInfluential) }];
  });
  const useServer =
    st.neighbors.items.length > 0 && (st.neighbors.hasMore || st.neighbors.items.length >= localNeighbors.length);
  const neighborItems = useServer ? st.neighbors.items : localNeighbors;
  const neighborCount = useServer ? Math.max(st.neighbors.total ?? 0, st.neighbors.items.length) : localNeighbors.length;
  const tabItems: Array<{ id: GraphInspectorTab; label: string; count?: number }> = [
    { id: "neighbors", label: m.graphTabNeighbors(), count: neighborCount },
    { id: "contexts", label: m.graphTabContexts(), count: st.contexts.items.length },
    { id: "paths", label: m.graphTabPaths(), count: st.paths.items.length },
  ];

  const seenCandidates = new Set<string>();
  const candidatePapers: Array<{ id: string; title: string }> = [];
  for (const p of lib.items) {
    if (!seenCandidates.has(p.id)) {
      seenCandidates.add(p.id);
      candidatePapers.push({ id: p.id, title: p.title });
    }
  }
  for (const gn of st.nodes) {
    if (gn.paperId && !seenCandidates.has(gn.paperId)) {
      seenCandidates.add(gn.paperId);
      candidatePapers.push({ id: gn.paperId, title: gn.title || gn.paperId });
    }
  }

  const nodeAuthors = (node?.authors ?? [])
    .map((raw) => formatCreatorName({ literal: raw }))
    .filter(Boolean)
    .join(", ");

  const headerActions: ToolbarActionItem[] = node?.paperId
    ? [
        {
          id: "focus-seed",
          label: m.graphFocusSeedBtn(),
          iconName: "git-fork",
          variant: "ghost",
          priority: 6,
          onSelect: () => void loadGraph(node.paperId!),
        },
        {
          id: "view-library",
          label: m.discoverViewInLibrary(),
          iconName: "book-open",
          variant: "secondary",
          pinned: true,
          iconOnlyWhenCompact: false,
          onSelect: () => {
            selectPaper(node.paperId!);
            navigate({ name: "library" });
          },
        },
      ]
    : node && !node.inLibrary && node.title
      ? [
          {
            id: "add-library",
            label: m.discoverAddToLibrary(),
            iconName: "plus",
            variant: "secondary",
            pinned: true,
            iconOnlyWhenCompact: false,
            disabled: st.addingNodeIds.includes(node.id),
            onSelect: () => void addGraphNodeToLibrary(node),
          },
        ]
      : [];

  const nodeIdLabel =
    node?.citationKey || (node?.doi ? `DOI:${node.doi}` : m.graphInspectorAria());

  const inspectorInner = html`
    ${node
      ? html`
          <div class="insp-head">
            <h2 class="insp-title" title=${displayTitle(node).raw}>${displayTitle(node).text}</h2>
            <p class="insp-authors">
              ${nodeAuthors || html`<span class="muted">${m.detailNoAuthors()}</span>`}
            </p>
            <div class="ws-inline graph-insp-facts">
              ${node.inLibrary
                ? badge({ label: m.feedInLibraryPill(), tone: "ok" })
                : badge({ label: m.graphExternalCacheBadge() })}
              ${node.year ? badge({ label: String(node.year) }) : nothing}
              ${typeof node.citationCount === "number"
                ? badge({ label: m.discoverCitationsCount(node.citationCount) })
                : nothing}
              <span class="tnum ws-note">
                ${m.graphDegreeStats(formatNumber(counts!.cache.citedBy, locale), formatNumber(counts!.cache.cites, locale))}
              </span>
              ${counts!.differs
                ? html`<span class="tnum ws-note">
                    ${m.graphDegreeInGraph(formatNumber(counts!.graph.citedBy, locale), formatNumber(counts!.graph.cites, locale))}
                  </span>`
                : nothing}
              ${!compact && (node.citationKey || node.doi)
                ? html`<span
                    class="mono muted ui-truncate ui-truncate-1 graph-insp-key"
                    title=${nodeIdLabel}
                    data-allow-hash="true"
                  >${nodeIdLabel}</span>`
                : nothing}
            </div>
            ${!compact && headerActions.length > 0
              ? html`<div class="graph-insp-actions">
                  ${node.paperId
                    ? html`
                        ${button({
                          label: m.discoverViewInLibrary(),
                          iconName: "book-open",
                          size: "xs",
                          variant: "secondary",
                          onClick: () => {
                            selectPaper(node.paperId!);
                            navigate({ name: "library" });
                          },
                        })}
                        ${button({
                          label: m.graphFocusSeedBtn(),
                          iconName: "git-fork",
                          size: "xs",
                          variant: "ghost",
                          onClick: () => void loadGraph(node.paperId!),
                        })}
                      `
                    : !node.inLibrary && node.title
                      ? button({
                          label: m.discoverAddToLibrary(),
                          iconName: "plus",
                          size: "xs",
                          variant: "secondary",
                          disabled: st.addingNodeIds.includes(node.id),
                          onClick: () => void addGraphNodeToLibrary(node),
                        })
                      : nothing}
                </div>`
              : nothing}
          </div>
        `
      : nothing}

    ${tabs({
      items: tabItems,
      activeId: st.inspectorTab,
      ariaLabel: m.graphInspectorAria(),
      className: "insp-tabs",
      onChange: (next) => setGraphInspectorTab(next),
    })}

    <div class="insp-body">
      ${st.inspectorTab === "neighbors"
        ? html`
            <div class="ws-inline-nowrap">
              <span class="ws-label">${m.graphSortLabel()}</span>
              ${select<GraphNeighborSort>({
                size: "sm",
                className: "is-quiet",
                ariaLabel: m.graphSortLabel(),
                value: st.neighbors.sort,
                options: [
                  { value: "influential", label: m.graphSortInfluential() },
                  { value: "yearDesc", label: m.graphSortYearDesc() },
                  { value: "citationsDesc", label: m.graphSortCitationsDesc() },
                  { value: "titleAsc", label: m.graphSortTitleAsc() },
                ],
                onChange: (next) => setGraphNeighborSort(next),
              })}
            </div>
            ${neighborItems.length === 0
              ? html`<div class="ws-note">${m.graphNoNeighbors()}</div>`
              : html`<div class="ui-list ws-stack">
                  ${neighborItems.map((nb) => {
                    const nbAuthors = (nb.node.authors ?? [])
                      .slice(0, 3)
                      .map((raw) => formatCreatorName({ literal: raw }))
                      .filter(Boolean)
                      .join(", ");
                    return card({
                      padding: "sm",
                      children: html`<div class="ws-stack">
                        <div class="ws-inline">
                          ${badge({ label: formatGraphDirectionLabel(nb.direction, m) })}
                          ${nb.isInfluential ? badge({ label: m.graphInfluentialBadge(), tone: "agent" }) : nothing}
                          <span class="grow"></span>
                          ${nb.node.year ? html`<span class="tnum ws-note">${nb.node.year}</span>` : nothing}
                        </div>
                        <button
                          type="button"
                          class="graph-nb-title"
                          data-paper-content
                          @click=${() => activateGraphNode(nb.node.id)}
                          title=${displayTitle(nb.node).raw}
                        >${displayTitle(nb.node).text}</button>
                        <div class="ws-inline">
                          <span
                            class="grow ws-note ui-truncate ui-truncate-1"
                            ?data-paper-content=${Boolean(nbAuthors)}
                            title=${nbAuthors || m.detailNoAuthors()}
                          >
                            ${nbAuthors || m.detailNoAuthors()}
                          </span>
                          ${nb.node.paperId
                            ? button({
                                label: m.graphFocusSeedBtn(),
                                size: "xs",
                                variant: "ghost",
                                onClick: () => void loadGraph(nb.node.paperId!),
                              })
                            : nothing}
                        </div>
                      </div>`,
                    });
                  })}
                </div>`}
            ${st.neighbors.hasMore
              ? html`<div class="ws-load-more">
                  ${button({
                    label: m.jobsLoadMore(),
                    size: "sm",
                    variant: "secondary",
                    disabled: st.neighbors.loading,
                    onClick: () => void loadGraphNeighbors(false),
                  })}
                </div>`
              : nothing}
          `
        : st.inspectorTab === "contexts"
          ? html`
              ${!node?.paperId
                ? html`<div class="ws-note">${m.graphContextsLibraryOnly()}</div>`
                : st.contexts.error
                  ? html`<div class="warn-box">${st.contexts.error}</div>`
                  : st.contexts.items.length === 0
                    ? html`<div class="ws-note">${m.graphNoContexts()}</div>`
                    : html`<div class="ui-list ws-stack">
                        ${st.contexts.items.map((ctx) =>
                          card({
                            padding: "sm",
                            children: html`<div class="ws-stack">
                              <div class="ws-inline">
                                ${badge({ label: formatGraphDirectionLabel(ctx.direction, m) })}
                                ${ctx.isInfluential ? badge({ label: m.graphInfluentialBadge(), tone: "agent" }) : nothing}
                                ${(ctx.intents ?? []).map((intent) => badge({ label: formatCitationIntentLabel(intent, m), tone: "accent" }))}
                              </div>
                              <strong data-paper-content>
                                ${sanitizePaperText(
                                  ctx.direction === "outgoing"
                                    ? ctx.citedTitle || ctx.citedNodeId
                                    : ctx.citingTitle || ctx.citingNodeId,
                                )}
                              </strong>
                              ${(ctx.contexts ?? []).map(
                                (snippet) => html`<blockquote class="graph-ctx-quote" data-paper-content>${sanitizePaperText(snippet)}</blockquote>`,
                              )}
                              ${ctx.rawRef
                                ? html`<div class="mono ws-note">${sanitizePaperText(ctx.rawRef)}</div>`
                                : nothing}
                            </div>`,
                          }),
                        )}
                      </div>`}
            `
          : html`
              <div class="ws-stack">
                <div class="dlg-slot">
                  <span class="ws-label">${m.graphPathFromLabel()}</span>
                  ${select({
                    size: "sm",
                    ariaLabel: m.graphPathFromLabel(),
                    value: st.paths.fromPaperId,
                    options: [
                      { value: "", label: m.graphSelectPaperPlaceholder() },
                      ...candidatePapers.map((p) => ({
                        value: p.id,
                        label: truncateVisualUnits(sanitizePaperText(p.title), 44),
                      })),
                    ],
                    onChange: (next) => setGraphPathsInput({ fromPaperId: next }),
                  })}
                </div>
                <div class="dlg-slot">
                  <span class="ws-label">${m.graphPathToLabel()}</span>
                  ${select({
                    size: "sm",
                    ariaLabel: m.graphPathToLabel(),
                    value: st.paths.toPaperId,
                    options: [
                      { value: "", label: m.graphSelectPaperPlaceholder() },
                      ...candidatePapers.map((p) => ({
                        value: p.id,
                        label: truncateVisualUnits(sanitizePaperText(p.title), 44),
                      })),
                    ],
                    onChange: (next) => setGraphPathsInput({ toPaperId: next }),
                  })}
                </div>
                <div class="ws-inline">
                  <span class="ws-label">${m.graphMaxHopsLabel()}</span>
                  ${textInput({
                    size: "sm",
                    type: "text",
                    className: "graph-hops-input",
                    ariaLabel: m.graphMaxHopsLabel(),
                    value: String(st.paths.maxHops),
                    onInput: (val) => {
                      const n = Number.parseInt(val, 10);
                      if (Number.isFinite(n) && n >= 1 && n <= 6) {
                        setGraphPathsInput({ maxHops: n });
                      }
                    },
                  })}
                  <span class="grow"></span>
                  ${button({
                    label: m.graphFindPathsBtn(),
                    size: "sm",
                    variant: "primary",
                    disabled: st.paths.loading || !st.paths.fromPaperId || !st.paths.toPaperId,
                    onClick: () => void findGraphPaths(),
                  })}
                </div>
              </div>
              ${st.paths.error ? html`<div class="warn-box">${st.paths.error}</div>` : nothing}
              ${st.paths.items.length === 0
                ? html`<div class="ws-note">${m.graphNoPathsFound()}</div>`
                : html`<div class="ui-list ws-stack">
                    ${st.paths.items.map((path, idx) => {
                      const nodeById = new Map(st.paths.nodes.map((n) => [n.id, n]));
                      return card({
                        padding: "sm",
                        children: html`<div class="ws-stack">
                          <div class="ws-inline">
                            ${badge({ label: `#${idx + 1}`, tone: "accent" })}
                            <span class="tnum ws-note">${m.graphPathHops(path.length)}</span>
                          </div>
                          <div class="ws-stack">
                            ${path.nodeIds.map((nid, i) => {
                              const pn = nodeById.get(nid);
                              const stepTitle = sanitizePaperText(pn?.title || nid);
                              return html`<div class="ws-inline-nowrap">
                                <span class="mono ws-note">${i + 1}.</span>
                                <span class="ui-truncate ui-truncate-1" data-paper-content title=${stepTitle}>${stepTitle}</span>
                              </div>`;
                            })}
                          </div>
                        </div>`,
                      });
                    })}
                  </div>`}
            `}
    </div>
  `;

  if (compact) {
    return drawer({
      open: app.detailDrawerOpen,
      side: "end",
      size: "md",
      title: nodeIdLabel,
      ariaLabel: m.graphInspectorAria(),
      closeLabel: m.dismissBtn(),
      className: "inspector is-drawer",
      headerActions: html`${headerActions.map((act) =>
        button({
          label: act.label,
          size: "xs",
          variant: act.variant ?? "ghost",
          iconName: act.iconName,
          disabled: act.disabled,
          onClick: () => act.onSelect(),
        }),
      )}`,
      onClose: () => closeDetailDrawer(),
      content: inspectorInner,
    });
  }

  return html`<aside class="inspector" aria-label=${m.graphInspectorAria()}>
    ${inspectorInner}
  </aside>`;
}


import { html, nothing, type TemplateResult } from "lit-html";
import { getOpClient } from "../api/client";
import type { FileRefView, LocatorView, PaperSearchHitView } from "../api/ops.gen";
import { appStore, closeCmdk, navigate, openReader } from "./app";
import { selectPaper, setDetailTab, setSearchQuery } from "../features/library/state";
import { badge, keycap } from "../ui/badge";
import { dialog } from "../ui/dialog";
import { icon, type IconName } from "../ui/icons";
import { formatShortcut, type ActionCategory, type ActionDef } from "../ui/keyboard";
import { listItem } from "../ui/list";
import { buildHighlightSlices, sanitizePaperText, windowSnippetAroundHit } from "../ui/sanitizer";
import { formatCreatorName } from "../ui/creators";
import { useMessages } from "../i18n/i18n";
import { formatVenueBadge } from "../ui/venue";

/** Category glyphs keep palette rows scannable (one generic icon made every command look alike). */
function actionCategoryIcon(category: ActionCategory): IconName {
  switch (category) {
    case "agent":
      return "terminal";
    case "import":
      return "upload";
    case "settings":
      return "settings";
    case "navigation":
      return "book-open";
    case "view":
      return "panel-left";
    case "paper":
      return "file-text";
  }
}


/**
 * Badge text for a passage hit; notes and abstracts have no PDF page, so they
 * are labelled by kind, and annotation hits carry both kind and page.
 */
export function passageBadgeLabel(
  p: { kind?: string; section?: string; locator?: { page?: number } | null },
  notesLabel: string,
  pageLabel: (page: number) => string,
  annotationsLabel: string,
  abstractLabel = "Abstract",
): string {
  if (p.kind === "note") return notesLabel;
  if (p.kind === "abstract") return abstractLabel;
  if (p.kind === "annotation") return `${annotationsLabel} · ${pageLabel(p.locator?.page ?? 1)}`;
  return `${p.section || "§"} · ${pageLabel(p.locator?.page ?? 1)}`;
}
export interface CmdkItem {
  kind: "passage" | "paper" | "action" | "matchAny";
  id: string;
  run: () => void;
}

interface CmdkSnippetHit {
  hitId: string;
  paperId: string;
  title: string;
  kind?: string;
  section?: string;
  text: string;
  highlights?: number[][];
  file?: FileRefView | null;
  locator?: LocatorView | null;
}

interface CmdkLocalState {
  query: string;
  activeIndex: number;
  passages: CmdkSnippetHit[];
  papers: PaperSearchHitView[];
  latencyMs: number;
  searching: boolean;
  /** The user chose "match any word" for the current query. */
  matchAny: boolean;
  /** Words a match-any rerun would use; set when a plain multi-word query found nothing. */
  matchAnyTerms: string[];
}

const state: CmdkLocalState = {
  query: "",
  activeIndex: 0,
  passages: [],
  papers: [],
  latencyMs: 0,
  searching: false,
  matchAny: false,
  matchAnyTerms: [],
};

let searchTimer: ReturnType<typeof setTimeout> | null = null;
let searchSeq = 0;

export function resetCmdkState(): void {
  if (searchTimer) {
    clearTimeout(searchTimer);
    searchTimer = null;
  }
  searchSeq += 1;
  state.query = "";
  state.activeIndex = 0;
  state.passages = [];
  state.papers = [];
  state.latencyMs = 0;
  state.searching = false;
  state.matchAny = false;
  state.matchAnyTerms = [];
}

export function focusCmdkInput(): void {
  if (typeof document === "undefined") return;
  queueMicrotask(() => {
    document.querySelector<HTMLInputElement>(".pal-input")?.focus();
  });
}

function scheduleSearch(query: string, onRefresh: () => void): void {
  if (searchTimer) {
    clearTimeout(searchTimer);
    searchTimer = null;
  }
  const trimmed = query.trim();
  if (!trimmed || trimmed.startsWith(">")) {
    searchSeq += 1;
    state.passages = [];
    state.papers = [];
    state.matchAnyTerms = [];
    state.searching = false;
    onRefresh();
    return;
  }

  state.searching = true;
  const seq = ++searchSeq;
  searchTimer = setTimeout(async () => {
    searchTimer = null;
    const start = performance.now();
    const client = getOpClient();
    let allPapers: PaperSearchHitView[] = [];
    let matchAnyTerms: string[] = [];
    try {
      const res = await client.paper.search({
        query: trimmed,
        matchAny: state.matchAny || undefined,
        page: { limit: 5 },
      });
      if (seq !== searchSeq) return;
      allPapers = res.data ?? [];
      matchAnyTerms = res.matchAnyTerms ?? [];
    } catch {
      if (seq !== searchSeq) return;
    }
    state.latencyMs = Math.max(1, Math.round(performance.now() - start));
    // Diversify passage hits across papers (round-robin: 1 per paper first, then backfill).
    const flatSnippets: CmdkSnippetHit[] = [];
    for (let slot = 0; slot < 3 && flatSnippets.length < 3; slot++) {
      let added = false;
      for (const paper of allPapers) {
        const sn = paper.snippets?.[slot];
        if (!sn) continue;
        flatSnippets.push({
          hitId: sn.hitId || `${paper.paperId}:${sn.sectionId || flatSnippets.length}`,
          paperId: paper.paperId,
          title: paper.title,
          kind: sn.kind,
          section: sn.section,
          text: sn.text,
          highlights: sn.highlights,
          file: sn.file ?? paper.file,
          locator: sn.locator,
        });
        added = true;
        if (flatSnippets.length >= 3) break;
      }
      if (!added) break;
    }
    state.passages = flatSnippets;
    state.papers = allPapers.slice(0, 4);
    state.matchAnyTerms = matchAnyTerms;
    state.searching = false;
    state.activeIndex = 0;
    onRefresh();
  }, 110);
}

export function renderCommandPalette(
  actions: ActionDef[],
  onRefresh: () => void,
): TemplateResult | typeof nothing {
  const app = appStore.get();
  if (!app.cmdkOpen) return nothing;

  const { m } = useMessages();
  const q = state.query.trim();
  const commandsOnly = q.startsWith(">");
  const filterTerm = (commandsOnly ? q.slice(1) : q).trim().toLowerCase();

  const filteredActions = actions.filter((a) => {
    if (a.hidden) return false;
    if (a.when && !a.when()) return false;
    if (!filterTerm) return true;
    const hay = `${a.title()} ${a.subtitle?.() ?? ""} ${a.id}`.toLowerCase();
    return hay.includes(filterTerm);
  });

  const flatItems: CmdkItem[] = [];
  const offerMatchAny = !commandsOnly && state.passages.length === 0 && state.papers.length === 0 && state.matchAnyTerms.length > 0;
  if (offerMatchAny) {
    flatItems.push({
      kind: "matchAny",
      id: "cmdk-match-any",
      run: () => {
        state.matchAny = true;
        state.matchAnyTerms = [];
        scheduleSearch(state.query, onRefresh);
      },
    });
  }
  if (!commandsOnly) {
    for (let i = 0; i < state.passages.length; i += 1) {
      const p = state.passages[i]!;
      flatItems.push({
        kind: "passage",
        id: `cmdk-passage-${flatItems.length}`,
        run: () => {
          closeCmdk();
          const attId = p.locator?.attachmentId || p.file?.attachmentId;
          if (p.kind === "note" || p.kind === "abstract" || !attId) {
            selectPaper(p.paperId);
            setDetailTab(p.kind === "note" ? "notes" : "info");
            navigate({ name: "library" });
            return;
          }
          openReader(p.paperId, attId, p.locator?.page, p.locator ?? null);
        },
      });
    }
    for (let i = 0; i < state.papers.length; i += 1) {
      const p = state.papers[i]!;
      flatItems.push({
        kind: "paper",
        id: `cmdk-paper-${flatItems.length}`,
        run: () => {
          closeCmdk();
          selectPaper(p.paperId);
          navigate({ name: "library" });
        },
      });
    }
  }
  for (const a of filteredActions) {
    flatItems.push({
      kind: "action",
      id: `cmdk-action-${a.id}`,
      run: () => {
        closeCmdk();
        void a.run();
      },
    });
  }

  const clampedActive =
    flatItems.length > 0 ? Math.max(0, Math.min(state.activeIndex, flatItems.length - 1)) : 0;
  const activeDomId = flatItems[clampedActive] ? `ui-list-item-${flatItems[clampedActive]!.id}` : undefined;

  let itemCursor = 0;

  const content = html`
    <div class="ui-search pal-search-wrap">
      <span class="ui-search-ic" aria-hidden="true">${icon("search", 16)}</span>
      <input
        type="text"
        class="ui-search-input pal-input"
        data-dialog-focus
        role="combobox"
        aria-autocomplete="list"
        aria-expanded=${flatItems.length > 0 ? "true" : "false"}
        aria-controls="cmdk-results"
        aria-activedescendant=${activeDomId ?? nothing}
        aria-label=${m.cmdTriggerPlaceholder()}
        .value=${state.query}
        placeholder=${m.cmdTriggerPlaceholder()}
        @input=${(e: InputEvent) => {
          state.query = (e.target as HTMLInputElement).value;
          state.activeIndex = 0;
          state.matchAny = false;
          scheduleSearch(state.query, onRefresh);
          onRefresh();
        }}
        @keydown=${(e: KeyboardEvent) => {
          if (e.isComposing || e.keyCode === 229) {
            return;
          }
          if (e.key === "ArrowDown") {
            e.preventDefault();
            e.stopPropagation();
            if (flatItems.length > 0) {
              state.activeIndex = (clampedActive + 1) % flatItems.length;
              onRefresh();
            }
          } else if (e.key === "ArrowUp") {
            e.preventDefault();
            e.stopPropagation();
            if (flatItems.length > 0) {
              state.activeIndex = (clampedActive - 1 + flatItems.length) % flatItems.length;
              onRefresh();
            }
          } else if (e.key === "Enter") {
            e.preventDefault();
            e.stopPropagation();
            if (e.shiftKey && state.query.trim() && !commandsOnly) {
              setSearchQuery(state.query.trim());
              navigate({ name: "library" });
              closeCmdk();
              return;
            }
            const chosen = flatItems[clampedActive];
            if (chosen) {
              chosen.run();
            } else if (state.query.trim() && !commandsOnly) {
              setSearchQuery(state.query.trim());
              navigate({ name: "library" });
              closeCmdk();
            }
          } else if (e.key === "Escape") {
            e.preventDefault();
            e.stopPropagation();
            closeCmdk();
          }
        }}
      />
      ${state.latencyMs > 0 && !commandsOnly
        ? html`<span class="mono dlg-note">${state.latencyMs} ms</span>`
        : nothing}
      ${keycap({ keys: m.keyEscape() })}
    </div>

    <div class="ui-list ui-list-compact pal-results" id="cmdk-results" role="listbox" aria-label=${m.cmdkTitle()}>
      ${offerMatchAny
        ? (() => {
            const myIdx = itemCursor++;
            return listItem({
              id: "cmdk-match-any",
              role: "option",
              selected: myIdx === clampedActive,
              className: "pal-row",
              leading: icon("search", 16),
              title: m.searchMatchAnyBtn(),
              subtitle: state.matchAnyTerms.join(" · "),
              onClick: () => flatItems[myIdx]?.run(),
            });
          })()
        : nothing}

      ${!commandsOnly && state.passages.length > 0
        ? html`
            <div class="pal-section-hd">${m.cmdkPassageGroup()}</div>
            ${state.passages.map((p) => {
              const myIdx = itemCursor++;
              const active = myIdx === clampedActive;
              const cleanTitle = sanitizePaperText(p.title);
              const cleanText = sanitizePaperText(p.text);
              const windowed = windowSnippetAroundHit(p.text, p.highlights);
              const badgeText = passageBadgeLabel(
                p,
                m.detailTabNotes(),
                (n) => m.listPageLabel(String(n)),
                m.detailTabAnnotations(),
                m.abstractHeading(),
              );
              return listItem({
                id: `cmdk-passage-${myIdx}`,
                role: "option",
                selected: active,
                className: "pal-row",
                leading: icon("text-quote", 16),
                title: cleanTitle,
                subtitle: html`<span data-paper-content>${buildHighlightSlices(windowed.text, windowed.highlights).map((sl) =>
                  sl.mark ? html`<mark class="hit">${sl.text}</mark>` : html`${sl.text}`,
                )}</span>`,
                subtitleTooltip: cleanText,
                trailing: badge({
                  label: badgeText,
                  tone: "accent",
                  title: badgeText,
                  truncate: true,
                  className: "pal-hit-badge",
                }),
                onClick: () => flatItems[myIdx]?.run(),
              });
            })}
          `
        : nothing}

      ${!commandsOnly && state.papers.length > 0
        ? html`
            <div class="pal-section-hd">${m.cmdkPaperGroup()}</div>
            ${state.papers.map((p) => {
              const myIdx = itemCursor++;
              const active = myIdx === clampedActive;
              const cleanTitle = sanitizePaperText(p.title);
              const authors = p.authors
                .slice(0, 2)
                .map((raw) => formatCreatorName({ literal: raw }))
                .filter(Boolean)
                .join(", ");
              const sub = [
                authors,
                formatVenueBadge(p.venue, undefined, p.year).text,
                p.citationKey,
                p.matchedTerms?.length ? m.searchMatchedTerms(p.matchedTerms.join(", ")) : "",
              ]
                .filter(Boolean)
                .join(" · ");
              return listItem({
                id: `cmdk-paper-${myIdx}`,
                role: "option",
                selected: active,
                className: "pal-row",
                leading: icon("file-text", 16),
                title: cleanTitle,
                subtitle: sub ? html`<span data-allow-hash="true">${sub}</span>` : undefined,
                subtitleTooltip: sub || undefined,
                onClick: () => flatItems[myIdx]?.run(),
              });
            })}
          `
        : nothing}

      ${filteredActions.length > 0
        ? html`
            <div class="pal-section-hd">${m.cmdkActionsGroup()}</div>
            ${filteredActions.map((a) => {
              const myIdx = itemCursor++;
              const active = myIdx === clampedActive;
              const actTitle = a.title();
              const actSub = a.subtitle?.() ?? "";
              return listItem({
                id: `cmdk-action-${a.id}`,
                role: "option",
                selected: active,
                className: `pal-row ${a.category === "agent" ? "is-agent" : ""}`,
                leading: icon(actionCategoryIcon(a.category), 16),
                title: actTitle,
                subtitle: actSub || undefined,
                trailing: a.shortcut ? keycap({ keys: formatShortcut(a.shortcut, app.platform, m) }) : nothing,
                onClick: () => flatItems[myIdx]?.run(),
              });
            })}
          `
        : nothing}

      ${flatItems.length === 0
        ? html`<div class="dlg-empty">${m.cmdkNoMatches()}</div>`
        : nothing}
    </div>
  `;

  const footer = html`<div class="pal-foot">
    <span>${m.cmdkFooterSelect()}</span>
    <span>${m.cmdkFooterOpen()}</span>
    <span>${m.cmdkFooterCommandsOnly()}</span>
    <span class="grow"></span>
    <span>${m.cmdkFooterClose()}</span>
  </div>`;

  return dialog({
    open: true,
    title: m.cmdkTitle(),
    closeLabel: m.dismissBtn(),
    size: "md",
    alignTop: true,
    className: "palette-dlg",
    onClose: () => closeCmdk(),
    content,
    footer,
  });
}

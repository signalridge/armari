import { html, nothing, type TemplateResult } from "lit-html";
import { ref } from "lit-html/directives/ref.js";
import { button, iconButton } from "../../../ui/controls";
import { isImeComposing } from "../../../ui/keyboard";
import { useMessages } from "../../../i18n/i18n";
import { readerIcon } from "./icons";
import {
  cancelSearchDebounce,
  clearSearch,
  readerStore,
  runSearch,
  scheduleSearch,
  stepSearchMatch,
} from "./readerState";

let lastFocusReqSeq = -1;

export interface SearchBarFocusState {
  focusSeq: number;
}

export function renderReaderSearchBar(focusState?: SearchBarFocusState): TemplateResult | typeof nothing {
  const state = readerStore.get();
  if (!state.searchOpen) return nothing;

  const { m } = useMessages();
  const total = state.searchMatches.length;
  const activeIdx = state.activeSearchMatchIndex;

  let countLabel = "";
  if (state.searching) {
    countLabel = m.readerSearching();
  } else if (state.searchError) {
    countLabel = m.readerSearchFailed(state.searchError);
  } else if (total > 0) {
    countLabel = m.readerSearchCount(activeIdx + 1, total);
  } else if (state.searchQuery.trim().length > 0) {
    countLabel = m.readerSearchNoMatches();
  }

  const attachInputRef = (el?: Element) => {
    if (!(el instanceof HTMLInputElement)) return;
    if (focusState && focusState.focusSeq !== lastFocusReqSeq) {
      lastFocusReqSeq = focusState.focusSeq;
      queueMicrotask(() => {
        el.focus();
        el.select();
      });
    }
  };

  const triggerDebouncedSearch = (value: string) => {
    scheduleSearch(value, 180);
  };

  const handleToggleCase = () => {
    const nextCase = !readerStore.get().searchCaseSensitive;
    readerStore.update((s) => ({ ...s, searchCaseSensitive: nextCase }));
    const query = readerStore.get().searchQuery;
    if (query.trim()) {
      void runSearch(query);
    }
  };

  return html`
    <div class="reader-search-bar" role="search" aria-label=${m.readerSearchAria()}>
      <span class="reader-search-ic">${readerIcon("search", 14)}</span>
      <input
        type="search"
        class="ui-input ui-control-sm reader-search-input"
        placeholder=${m.readerSearchPlaceholder()}
        aria-label=${m.readerSearchAria()}
        ${ref(attachInputRef)}
        .value=${state.searchQuery}
        @input=${(ev: Event) => {
          triggerDebouncedSearch((ev.target as HTMLInputElement).value);
        }}
        @keydown=${(ev: KeyboardEvent) => {
          if (isImeComposing(ev)) return;
          if (ev.key === "Enter") {
            ev.preventDefault();
            cancelSearchDebounce();
            const q = (ev.target as HTMLInputElement).value;
            if (readerStore.get().searchMatches.length === 0 || q !== readerStore.get().searchQuery) {
              void runSearch(q);
            } else {
              stepSearchMatch(ev.shiftKey ? -1 : 1);
            }
          } else if (ev.key === "Escape") {
            ev.preventDefault();
            ev.stopPropagation();
            clearSearch(true);
          }
        }}
      />

      ${button({
        label: "Aa",
        size: "sm",
        variant: "ghost",
        selected: state.searchCaseSensitive,
        title: m.readerSearchCaseSensitive(),
        ariaLabel: m.readerSearchCaseSensitive(),
        className: "reader-case-btn",
        onClick: handleToggleCase,
      })}

      ${state.searchError
        ? html`<span class="reader-search-count is-error" role="alert" title=${countLabel}>${readerIcon("circle-x", 12)}<span>${countLabel}</span></span>`
        : countLabel
          ? html`<span class="reader-search-count" role="status" aria-live="polite">${countLabel}</span>`
          : nothing}

      ${iconButton({
        iconName: "chevron-up",
        size: "sm",
        disabled: total === 0,
        ariaLabel: m.readerSearchPrev(),
        title: m.readerSearchPrev(),
        onClick: () => stepSearchMatch(-1),
      })}

      ${iconButton({
        iconName: "chevron-down",
        size: "sm",
        disabled: total === 0,
        ariaLabel: m.readerSearchNext(),
        title: m.readerSearchNext(),
        onClick: () => stepSearchMatch(1),
      })}

      ${iconButton({
        iconName: "x",
        size: "sm",
        ariaLabel: m.readerClose(),
        title: m.readerClose(),
        onClick: () => clearSearch(true),
      })}
    </div>
  `;
}

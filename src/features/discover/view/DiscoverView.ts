import { html, nothing, type TemplateResult } from "lit-html";
import "./discover.css";
import { appStore, isNarrowSidebarViewport, navigate, toggleSidebar } from "../../../shell/app";
import {
  ALPHAXIV_SOURCE,
  addDiscoverResultToLibrary,
  cancelDiscoverSearch,
  discoverResultKey,
  discoverStore,
  loadDiscoverSources,
  saveDiscoverQueryAsSubscription,
  searchDiscover,
  setDiscoverFilters,
  setDiscoverInput,
  toggleDiscoverSource,
} from "../state/discover";
import { selectPaper } from "../../library/state";
import { findActiveApproval, grantApproval, revokeApproval, settingsStore } from "../../settings/state";
import { badge } from "../../../ui/badge";
import { button, emptyState, iconButton, textInput } from "../../../ui/controls";
import { icon } from "../../../ui/icons";
import { sanitizePaperText } from "../../../ui/sanitizer";
import { formatCreatorList } from "../../../ui/creators";
import { formatDiscoverStatusLabel, formatProviderDisplayName, useMessages } from "../../../i18n/i18n";
import { formatVenueBadge } from "../../../ui/venue";
import { renderAlphaXivAccount } from "./AlphaXivAccount";

export function renderDiscoverView(): TemplateResult {
  const app = appStore.get();
  const st = discoverStore.get();
  settingsStore.get();
  const { m, locale } = useMessages();

  const hasSelectedSources = st.selectedSources.length > 0;
  const canSearch = Boolean((st.keywords.trim() || st.author.trim()) && hasSelectedSources);
  const selectedOriginEntries = Array.from(
    new Map(
      st.sources
        .filter((s) => st.selectedSources.includes(s.name) && s.endpointOrigin)
        .map((s) => [
          s.endpointOrigin!,
          {
            source: s.name,
            origin: s.endpointOrigin!,
            approval: findActiveApproval("discover", s.endpointOrigin!),
          },
        ]),
    ).values(),
  );
  const pendingOriginEntries = selectedOriginEntries.filter((x) => !x.approval);

  const narrowSidebar = app.sidebarCollapsed || isNarrowSidebarViewport(app.viewportWidth);

  return html`<main class="main-col">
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
      <div class="crumb"><span>${m.discoverTitle()}</span></div>
      <div class="disc-topbar-search">
        ${textInput({
          size: "sm",
          value: st.keywords,
          placeholder: m.discoverPlaceholder(),
          ariaLabel: m.discoverTitle(),
          onInput: (val) => setDiscoverInput(val),
          onKeyDown: (e) => {
            if (e.key === "Enter") {
              e.preventDefault();
              void searchDiscover(true);
            }
          },
        })}
      </div>
      ${st.loading
        ? button({
            label: m.discoverStopBtn(),
            size: "sm",
            variant: "secondary",
            iconName: "x",
            onClick: () => cancelDiscoverSearch(),
          })
        : button({
            label: m.discoverSearchBtn(),
            size: "sm",
            variant: "primary",
            iconName: "search",
            disabled: !canSearch,
            onClick: () => void searchDiscover(true),
          })}
      ${canSearch
        ? button({
            label: m.discoverSaveAsSub(),
            size: "sm",
            variant: "secondary",
            iconName: "rss",
            onClick: () => void saveDiscoverQueryAsSubscription(),
          })
        : nothing}
    </header>

    <div class="ws-bar">
      <div class="ws-inline">
        <div class="disc-author-slot">
          ${textInput({
            size: "sm",
            value: st.author,
            placeholder: m.discoverAuthorPlaceholder(),
            ariaLabel: m.discoverAuthorPlaceholder(),
            onInput: (val) => setDiscoverFilters({ author: val }),
            onKeyDown: (e) => {
              if (e.key === "Enter") {
                e.preventDefault();
                void searchDiscover(true);
              }
            },
          })}
        </div>
        <div class="disc-year-slot">
          ${textInput({
            size: "sm",
            type: "text",
            value: st.yearFrom,
            placeholder: m.discoverYearFromPlaceholder(),
            ariaLabel: m.discoverYearFromPlaceholder(),
            onInput: (val) => setDiscoverFilters({ yearFrom: val.replace(/[^\d]/g, "").slice(0, 4) }),
          })}
        </div>
        <span class="ws-note" aria-hidden="true">–</span>
        <div class="disc-year-slot">
          ${textInput({
            size: "sm",
            type: "text",
            value: st.yearTo,
            placeholder: m.discoverYearToPlaceholder(),
            ariaLabel: m.discoverYearToPlaceholder(),
            onInput: (val) => setDiscoverFilters({ yearTo: val.replace(/[^\d]/g, "").slice(0, 4) }),
          })}
        </div>
        <span class="grow"></span>
        ${st.total > 0 ? html`<span class="tnum ws-note">${m.discoverResultsCount(st.total)}</span>` : nothing}
      </div>

      <div class="ws-inline">
        <span class="ws-label">${m.discoverSourcesLabel()}</span>
        <div class="disc-sources" role="group" aria-label=${m.discoverSourcesLabel()}>
          ${st.sources.map((src) => {
            const active = st.selectedSources.includes(src.name);
            const displayName = formatProviderDisplayName(src.name);
            // alphaXiv can be searched only while the account is connected.
            const needsConnect = src.name === ALPHAXIV_SOURCE && src.auth !== "connected";
            const run = st.runs.find((r) => r.source === src.name);
            const tooltip = [
              src.description,
              needsConnect ? m.discoverAlphaxivNotConnected() : src.disabledReason,
              src.hasApiKey ? m.discoverSourceApiKey() : "",
            ]
              .filter(Boolean)
              .join(" — ");
            return button({
              label: displayName,
              size: "xs",
              variant: "secondary",
              selected: active,
              disabled: needsConnect,
              loading: run?.status === "pending",
              iconName: run?.status === "failed" ? "circle-x" : active ? "check" : undefined,
              title: tooltip || displayName,
              onClick: () => void toggleDiscoverSource(src.name),
            });
          })}
        </div>
      </div>
    </div>

    ${renderAlphaXivAccount(st, m)}

    ${st.sources.length > 0 && !hasSelectedSources
      ? html`<div class="warn-box ws-banner">
          <div class="ws-inline-nowrap">
            ${icon("shield", 14)}
            <span class="grow">${m.discoverSelectSourceRequired()}</span>
          </div>
        </div>`
      : nothing}

    ${pendingOriginEntries.length > 0
      ? html`<div class="warn-box ws-banner">
          <div class="ws-inline">
            ${icon("shield", 14)}
            <span>${m.discoverApprovalsNeeded()}</span>
            ${pendingOriginEntries.map(
              (entry) => html`<span class="ws-inline-nowrap">
                ${button({
                  label: `${m.graphApproveBtn()} ${formatProviderDisplayName(entry.source)}`,
                  size: "xs",
                  variant: "secondary",
                  onClick: () => void grantApproval("discover", entry.origin),
                })}
                <code class="ws-origin ui-truncate ui-truncate-1" title=${entry.origin}>${entry.origin}</code>
              </span>`,
            )}
          </div>
        </div>`
      : selectedOriginEntries.length > 0
        ? html`<div class="ws-bar">
            <div class="ws-inline">
              <span class="ws-label">${m.settingsApprovalsTitle()}:</span>
              ${selectedOriginEntries.map((entry) =>
                entry.approval
                  ? button({
                      label: `${formatProviderDisplayName(entry.source)} · ${m.settingsRevokeBtn()}`,
                      size: "xs",
                      variant: "ghost",
                      onClick: () => void revokeApproval(entry.approval!.id),
                    })
                  : nothing,
              )}
            </div>
          </div>`
        : nothing}

    ${st.runs.length > 0
      ? html`<div class="ws-bar" data-testid="discover-runs">
          <div class="ws-inline">
            ${st.runs.map((r) => {
              const name = formatProviderDisplayName(r.source);
              if (r.status === "pending") return badge({ label: m.discoverProviderPending(name), tone: "default" });
              if (r.status === "cancelled") return badge({ label: m.discoverProviderStopped(name), tone: "default" });
              const p = r.provider;
              if (!p || p.status === "ok") return badge({ label: m.discoverProviderOk(name, p?.count ?? r.loaded), tone: "ok" });
              const tone = p.status === "rate_limited" ? "warn" : p.status === "disabled" ? "default" : "danger";
              return badge({ label: m.discoverProviderError(name, formatDiscoverStatusLabel(p.status, m)), tone });
            })}
          </div>
        </div>`
      : nothing}

    ${st.unavailable || st.error
      ? html`<div class="warn-box ws-banner">
          <div class="ws-inline-nowrap">
            ${icon("circle-x", 14)}
            <span class="grow">
              ${st.error || m.serviceTemporarilyUnavailable()}
              ${st.errorDetail
                ? html`<details class="toast-details" data-testid="discover-error-details">
                    <summary>${m.opErrDetailsBtn()}</summary>
                    <code class="toast-detail-text">${st.errorDetail}</code>
                  </details>`
                : nothing}
            </span>
            ${button({
              label: m.retryBtn(),
              size: "sm",
              variant: "secondary",
              onClick: () => void (st.unavailable ? loadDiscoverSources() : searchDiscover(true)),
            })}
          </div>
        </div>`
      : nothing}

    ${st.items.length === 0
      ? emptyState({
          iconName: "globe",
          title: m.discoverTitle(),
          description: m.discoverEmpty(),
        })
      : html`<div class="vlist-scroll ui-list" role="list" aria-label=${m.discoverTitle()}>
          ${st.items.map((item) => {
            const key = discoverResultKey(item);
            const adding = st.addingKeys.includes(key);
            const creators = formatCreatorList(item.creators);
            const cleanTitle = sanitizePaperText(item.title);
            const venue = formatVenueBadge(item.venue, item.venueShort, item.year);
            const possibleDuplicate = !item.inLibrary && item.matchReason === "title" && Boolean(item.libraryPaperId);
            return html`<article class="ui-list-item ws-block-item" role="listitem">
              <div class="ws-inline-nowrap">
                <span class="c-title ui-truncate ui-truncate-1" title=${cleanTitle}>${cleanTitle}</span>
                ${venue.text ? html`<span class="c-venue" title=${venue.tooltip}>${venue.text}</span>` : nothing}
              </div>
              <div class="ws-inline">
                <span
                  class="grow ws-note ui-truncate ui-truncate-1"
                  ?data-paper-content=${Boolean(creators)}
                  title=${creators || m.detailNoAuthors()}
                >
                  ${creators || m.detailNoAuthors()}
                </span>
                ${item.doi ? html`<span class="mono ws-note">DOI:${item.doi}</span>` : nothing}
                ${!item.doi && item.arxivId ? html`<span class="mono ws-note">arXiv:${item.arxivId}</span>` : nothing}
                ${typeof item.citationCount === "number" && item.citationCount > 0
                  ? html`<span class="tnum ws-note">${m.discoverCitationsCount(item.citationCount)}</span>`
                  : nothing}
                ${item.canDownloadPdf ? badge({ label: m.discoverOpenAccessPdf(), tone: "ok" }) : nothing}
                ${item.sources.map((src) => badge({ label: formatProviderDisplayName(src) }))}
              </div>
              ${item.abstract
                ? html`<p class="disc-abstract" data-paper-content>${sanitizePaperText(item.abstract)}</p>`
                : nothing}
              <div class="ws-inline">
                ${possibleDuplicate
                  ? html`<span class="ws-inline">
                      ${badge({ label: m.discoverPossibleDuplicate(), tone: "warn" })}
                      ${button({
                        label: m.discoverViewInLibrary(),
                        size: "xs",
                        variant: "ghost",
                        onClick: () => {
                          selectPaper(item.libraryPaperId!);
                          navigate({ name: "library" });
                        },
                      })}
                    </span>`
                  : nothing}
                <span class="grow"></span>
                ${item.inLibrary && item.libraryPaperId
                  ? button({
                      label: m.discoverViewInLibrary(),
                      size: "sm",
                      variant: "secondary",
                      iconName: "check",
                      onClick: () => {
                        selectPaper(item.libraryPaperId!);
                        navigate({ name: "library" });
                      },
                    })
                  : button({
                      label: adding ? m.discoverAddingToLibrary() : m.discoverAddToLibrary(),
                      size: "sm",
                      variant: "secondary",
                      iconName: "plus",
                      disabled: adding,
                      onClick: () => void addDiscoverResultToLibrary(item),
                    })}
              </div>
            </article>`;
          })}
          ${st.hasMore
            ? html`<div class="ws-load-more">
                ${button({
                  label: m.jobsLoadMore(),
                  size: "sm",
                  variant: "secondary",
                  disabled: st.loading,
                  onClick: () => void searchDiscover(false),
                })}
              </div>`
            : nothing}
        </div>`}
  </main>`;
}

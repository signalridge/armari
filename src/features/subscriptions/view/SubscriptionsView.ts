import { html, nothing, type TemplateResult } from "lit-html";
import "./subscriptions.css";
import { navigate } from "../../../shell/app";
import { discoverStore, loadDiscoverSources, subscribableSources } from "../../discover/state";
import { selectPaper } from "../../library/state";
import {
  findActiveApproval,
  grantApproval,
  normalizeApprovalOrigin,
  revokeApproval,
  settingsStore,
} from "../../settings/state";
import {
  addFeedEntryToLibrary,
  createSubscription,
  deleteSubscription,
  loadFeedEntries,
  loadSubscriptions,
  markAllFeedRead,
  refreshSubscriptions,
  selectFeedEntry,
  selectSubscription,
  setSubscriptionsUnreadOnly,
  subscriptionsStore,
  toggleFeedEntryRead,
  updateSubscription,
} from "../state/subscriptions";
import { badge } from "../../../ui/badge";
import { button, emptyState, iconButton, textInput } from "../../../ui/controls";
import { icon } from "../../../ui/icons";
import { navItem, navList } from "../../../ui/list";
import { sanitizePaperText } from "../../../ui/sanitizer";
import { select } from "../../../ui/select";
import { formatCreatorName } from "../../../ui/creators";
import { formatRelativeTime } from "../../../ui/format";
import { formatProviderDisplayName, useMessages } from "../../../i18n/i18n";
import { formatVenueBadge } from "../../../ui/venue";

let newSubName = "";
let newSubKind: "query" | "rss" = "query";
let newSubTarget = "";
const DEFAULT_INTERVAL_MIN = "1440";
let newSubInterval = DEFAULT_INTERVAL_MIN;
let newSubSources: string[] = [];
let showCreateForm = false;

let editingSubId: string | null = null;
let editSubName = "";
let editSubTarget = "";
let editSubInterval = "1440";
let editSubSources: string[] = [];
let confirmDeleteSubId: string | null = null;

function toggleSubscriptionsCreateForm(onRefresh: () => void): void {
  const disc = discoverStore.get();
  const subSources = subscribableSources(disc.sources);
  showCreateForm = !showCreateForm;
  if (showCreateForm && subSources.length === 0) {
    void loadDiscoverSources();
  }
  onRefresh();
}

/** Unified titlebar toolbar for the Subscriptions workspace. */
export function renderSubscriptionsTopbar(onRefresh: () => void): TemplateResult {
  const st = subscriptionsStore.get();
  const { m } = useMessages();
  const activeSub = st.selectedId
    ? st.subscriptions.find((s) => s.id === st.selectedId) ?? null
    : null;
  const hasUnreadInView = activeSub ? activeSub.unreadCount > 0 : st.unreadTotal > 0;
  const hasSubscriptions = st.subscriptions.length > 0;

  return html`<header class="topbar">
    <div class="crumb"><span>${m.subscriptionsTitle()}</span></div>
    <span class="grow"></span>
    ${button({
      label: m.subscriptionsUnreadOnly(),
      collapsible: true,
      size: "sm",
      variant: st.unreadOnly ? "primary" : "secondary",
      selected: st.unreadOnly,
      iconName: "bookmark",
      disabled: !hasSubscriptions && !st.unreadOnly,
      onClick: () => setSubscriptionsUnreadOnly(!st.unreadOnly),
    })}
    ${hasUnreadInView
      ? button({
          label: m.subscriptionsMarkAllRead(),
          collapsible: true,
          size: "sm",
          variant: "secondary",
          iconName: "check",
          onClick: () => void markAllFeedRead(),
        })
      : nothing}
    ${button({
      label: m.subscriptionsRefreshBtn(),
      collapsible: true,
      size: "sm",
      variant: "secondary",
      iconName: "refresh-cw",
      disabled: st.refreshing || !hasSubscriptions,
      onClick: () => void refreshSubscriptions(),
    })}
    ${button({
      label: m.subscriptionsAddBtn(),
      collapsible: true,
      size: "sm",
      variant: "primary",
      iconName: "plus",
      onClick: () => toggleSubscriptionsCreateForm(onRefresh),
    })}
  </header>`;
}

export function renderSubscriptionsView(onRefresh: () => void): TemplateResult {
  const st = subscriptionsStore.get();
  const disc = discoverStore.get();
  // alphaXiv spends account quota on every search, so subscriptions never offer it.
  const subSources = subscribableSources(disc.sources);
  settingsStore.get();
  const { m, locale } = useMessages();

  const activeSub = st.selectedId
    ? st.subscriptions.find((s) => s.id === st.selectedId) ?? null
    : null;
  const hasSubscriptions = st.subscriptions.length > 0;

  const toggleCreateForm = (): void => toggleSubscriptionsCreateForm(onRefresh);

  return html`<main class="main-col">

    ${showCreateForm
      ? html`<div class="ws-bar">
          <div class="ws-inline">
            <div class="subs-form-name">
              ${textInput({
                size: "sm",
                value: newSubName,
                placeholder: m.subscriptionsNamePlaceholder(),
                ariaLabel: m.subscriptionsNamePlaceholder(),
                onInput: (v) => {
                  newSubName = v;
                },
              })}
            </div>
            ${select({
              size: "sm",
              className: "subs-form-kind",
              ariaLabel: m.subscriptionsQueryKind(),
              value: newSubKind,
              options: [
                { value: "query" as const, label: m.subscriptionsQueryKind() },
                { value: "rss" as const, label: m.subscriptionsRssKind() },
              ],
              onChange: (next) => {
                newSubKind = next;
                onRefresh();
              },
            })}
            <div class="subs-form-target">
              ${textInput({
                size: "sm",
                value: newSubTarget,
                placeholder: newSubKind === "rss" ? "https://arxiv.org/rss/cs.LG" : m.subscriptionsQueryPlaceholder(),
                ariaLabel: m.subscriptionsQueryPlaceholder(),
                onInput: (v) => {
                  newSubTarget = v;
                },
              })}
            </div>
            <div class="subs-form-interval">
              ${textInput({
                size: "sm",
                type: "text",
                value: newSubInterval,
                // The unit is the adjacent "min" suffix: the placeholder is only the default value.
                placeholder: DEFAULT_INTERVAL_MIN,
                ariaLabel: m.subscriptionsIntervalLabel(),
                onInput: (v) => {
                  newSubInterval = v.replace(/[^\d]/g, "");
                },
              })}
              <span class="subs-form-interval-unit">${m.subscriptionsIntervalUnit()}</span>
            </div>
            ${button({
              label: m.subscriptionsCreateBtn(),
              size: "sm",
              variant: "primary",
              onClick: async () => {
                if (!newSubName.trim() || !newSubTarget.trim()) return;
                const interval = Number.parseInt(newSubInterval, 10);
                const ok = await createSubscription({
                  name: newSubName.trim(),
                  kind: newSubKind,
                  query: newSubKind === "query" ? newSubTarget.trim() : undefined,
                  sources:
                    newSubKind === "query" && newSubSources.length > 0
                      ? newSubSources
                      : undefined,
                  feedUrl: newSubKind === "rss" ? newSubTarget.trim() : undefined,
                  intervalMinutes: Number.isFinite(interval) && interval > 0 ? interval : undefined,
                });
                if (ok) {
                  newSubName = "";
                  newSubTarget = "";
                  newSubSources = [];
                  showCreateForm = false;
                  onRefresh();
                }
              },
            })}
            ${button({
              label: m.subscriptionsCancelBtn(),
              size: "sm",
              variant: "ghost",
              onClick: () => {
                showCreateForm = false;
                onRefresh();
              },
            })}
          </div>
          ${newSubKind === "query" && subSources.length > 0
            ? html`<div class="ws-inline">
                <span class="ws-label">${m.discoverSourcesLabel()}</span>
                <div class="disc-sources">
                  ${subSources.map((s) => {
                    const selected = newSubSources.includes(s.name);
                    const displayName = formatProviderDisplayName(s.name);
                    return button({
                      label: displayName,
                      size: "xs",
                      variant: "secondary",
                      selected,
                      iconName: selected ? "check" : undefined,
                      title: [s.description, s.disabledReason].filter(Boolean).join(" — ") || displayName,
                      onClick: () => {
                        newSubSources = selected
                          ? newSubSources.filter((x) => x !== s.name)
                          : [...newSubSources, s.name];
                        onRefresh();
                      },
                    });
                  })}
                </div>
              </div>`
            : nothing}
        </div>`
      : nothing}

    ${st.unavailable || st.error
      ? html`<div class="warn-box ws-banner">
          <div class="ws-inline-nowrap">
            ${icon("server-off", 14)}
            <span class="grow">${st.error || m.serviceTemporarilyUnavailable()}</span>
            ${button({
              label: m.retryBtn(),
              size: "sm",
              variant: "secondary",
              onClick: () => void loadSubscriptions(),
            })}
          </div>
        </div>`
      : nothing}

    ${st.subscriptions.length === 0 && st.feedEntries.length === 0
      ? emptyState({
          iconName: "rss",
          title: m.subscriptionsEmptyTitle(),
          description: m.subscriptionsEmpty(),
          actions: showCreateForm
            ? nothing
            : button({
                label: m.subscriptionsEmptyCta(),
                size: "sm",
                variant: "primary",
                iconName: "plus",
                onClick: toggleCreateForm,
              }),
        })
      : html`<div class="subs-split">
          <div class="subs-rail">
            ${navList({
              ariaLabel: m.subscriptionsTitle(),
              items: [
                navItem({
                  id: "subs-all",
                  label: m.feedTitle(),
                  iconName: "rss",
                  active: st.selectedId === null,
                  count: st.unreadTotal,
                  countTone: "unread",
                  onClick: () => selectSubscription(null),
                }),
                ...st.subscriptions.map((sub) =>
                  navItem({
                    id: sub.id,
                    label: sub.name,
                    iconName: sub.kind === "rss" ? "rss" : "search",
                    active: st.selectedId === sub.id,
                    count: sub.unreadCount,
                    countTone: "unread",
                    trailing: sub.lastError
                      ? html`<span class="dlg-error" title=${sub.lastError}>${icon("triangle-alert", 12)}</span>`
                      : !sub.enabled
                        ? badge({ label: m.subscriptionsPausedBadge() })
                        : nothing,
                    onClick: () => selectSubscription(sub.id),
                  }),
                ),
              ],
            })}
          </div>

          <div class="subs-main">
            ${activeSub
              ? html`<div class="ws-bar">
                  <div class="ws-inline">
                    <div class="ws-stack grow">
                      <div class="ws-inline">
                        <strong>${activeSub.name}</strong>
                        ${badge({ label: activeSub.kind === "rss" ? m.subscriptionsRssKind() : m.subscriptionsQueryKind() })}
                        ${!activeSub.enabled ? badge({ label: m.subscriptionsPausedBadge(), tone: "warn" }) : nothing}
                        ${activeSub.lastFetchedAt
                          ? html`<span class="ws-note">${m.subscriptionsLastFetched(formatRelativeTime(activeSub.lastFetchedAt, locale))}</span>`
                          : nothing}
                      </div>
                      <span class="mono ws-note ui-truncate ui-truncate-1" title=${(activeSub.kind === "rss" ? activeSub.feedUrl : activeSub.query) || m.settingsValueNotSet()}>
                        ${(activeSub.kind === "rss" ? activeSub.feedUrl : activeSub.query) || m.settingsValueNotSet()}
                      </span>
                      ${activeSub.lastError
                        ? html`<span class="dlg-error">${m.subscriptionsErrorLabel()}: ${activeSub.lastError}</span>`
                        : nothing}
                    </div>
                    <div class="ws-inline">
                      ${button({
                        label: m.subscriptionsRefreshOne(),
                        size: "sm",
                        variant: "secondary",
                        iconName: "refresh-cw",
                        disabled: st.refreshing,
                        onClick: () => void refreshSubscriptions(activeSub.id),
                      })}
                      ${button({
                        label: activeSub.enabled ? m.subscriptionsPauseBtn() : m.subscriptionsResumeBtn(),
                        size: "sm",
                        variant: "secondary",
                        iconName: activeSub.enabled ? "pause" : "play",
                        onClick: () =>
                          void updateSubscription({
                            id: activeSub.id,
                            expectedRevision: activeSub.revision,
                            enabled: !activeSub.enabled,
                          }),
                      })}
                      ${button({
                        label: m.subscriptionsEditBtn(),
                        size: "sm",
                        variant: "secondary",
                        onClick: () => {
                          if (editingSubId === activeSub.id) {
                            editingSubId = null;
                          } else {
                            editingSubId = activeSub.id;
                            editSubName = activeSub.name;
                            editSubTarget = activeSub.kind === "rss" ? activeSub.feedUrl || "" : activeSub.query || "";
                            editSubInterval = String(activeSub.intervalMinutes || 1440);
                            editSubSources = [...(activeSub.sources ?? [])];
                            if (activeSub.kind === "query" && subSources.length === 0) {
                              void loadDiscoverSources();
                            }
                          }
                          onRefresh();
                        },
                      })}
                      ${confirmDeleteSubId === activeSub.id
                        ? html`
                            ${button({
                              label: m.subscriptionsDeleteBtn(),
                              size: "sm",
                              variant: "danger",
                              onClick: async () => {
                                await deleteSubscription(activeSub.id, activeSub.revision);
                                confirmDeleteSubId = null;
                                onRefresh();
                              },
                            })}
                            ${button({
                              label: m.subscriptionsCancelBtn(),
                              size: "sm",
                              variant: "ghost",
                              onClick: () => {
                                confirmDeleteSubId = null;
                                onRefresh();
                              },
                            })}
                          `
                        : iconButton({
                            iconName: "trash-2",
                            size: "sm",
                            ariaLabel: m.subscriptionsDeleteBtn(),
                            title: m.subscriptionsDeleteBtn(),
                            onClick: () => {
                              confirmDeleteSubId = activeSub.id;
                              onRefresh();
                            },
                          })}
                    </div>
                  </div>
                </div>`
              : nothing}

            ${activeSub && editingSubId === activeSub.id
              ? html`<div class="ws-bar">
                  <div class="ws-inline">
                    <div class="subs-form-name">
                      ${textInput({
                        size: "sm",
                        value: editSubName,
                        ariaLabel: m.subscriptionsNamePlaceholder(),
                        onInput: (v) => {
                          editSubName = v;
                        },
                      })}
                    </div>
                    <div class="subs-form-target">
                      ${textInput({
                        size: "sm",
                        value: editSubTarget,
                        ariaLabel: m.subscriptionsQueryPlaceholder(),
                        onInput: (v) => {
                          editSubTarget = v;
                        },
                      })}
                    </div>
                    <div class="subs-form-interval">
                      ${textInput({
                        size: "sm",
                        type: "text",
                        value: editSubInterval,
                        ariaLabel: m.subscriptionsIntervalLabel(),
                        onInput: (v) => {
                          editSubInterval = v.replace(/[^\d]/g, "");
                        },
                      })}
                      <span class="subs-form-interval-unit">${m.subscriptionsIntervalUnit()}</span>
                    </div>
                    ${button({
                      label: m.subscriptionsSaveBtn(),
                      size: "sm",
                      variant: "primary",
                      onClick: async () => {
                        const interval = Number.parseInt(editSubInterval, 10);
                        const ok = await updateSubscription({
                          id: activeSub.id,
                          expectedRevision: activeSub.revision,
                          name: editSubName.trim() || undefined,
                          query: activeSub.kind === "query" ? editSubTarget.trim() : undefined,
                          sources: activeSub.kind === "query" ? editSubSources : undefined,
                          feedUrl: activeSub.kind === "rss" ? editSubTarget.trim() : undefined,
                          intervalMinutes: Number.isFinite(interval) && interval > 0 ? interval : undefined,
                        });
                        if (ok) {
                          editingSubId = null;
                          onRefresh();
                        }
                      },
                    })}
                    ${button({
                      label: m.subscriptionsCancelBtn(),
                      size: "sm",
                      variant: "ghost",
                      onClick: () => {
                        editingSubId = null;
                        onRefresh();
                      },
                    })}
                  </div>
                  ${activeSub.kind === "query" && subSources.length > 0
                    ? html`<div class="ws-inline">
                        <span class="ws-label">${m.discoverSourcesLabel()}</span>
                        <div class="disc-sources">
                          ${subSources.map((s) => {
                            const selected = editSubSources.includes(s.name);
                            const displayName = formatProviderDisplayName(s.name);
                            return button({
                              label: displayName,
                              size: "xs",
                              variant: "secondary",
                              selected,
                              iconName: selected ? "check" : undefined,
                              title: [s.description, s.disabledReason].filter(Boolean).join(" — ") || displayName,
                              onClick: () => {
                                editSubSources = selected
                                  ? editSubSources.filter((x) => x !== s.name)
                                  : [...editSubSources, s.name];
                                onRefresh();
                              },
                            });
                          })}
                        </div>
                      </div>`
                    : nothing}
                </div>`
              : nothing}

            ${(() => {
              const targetRssSubs = activeSub
                ? activeSub.kind === "rss" && activeSub.feedUrl
                  ? [activeSub]
                  : []
                : st.subscriptions.filter((s) => s.kind === "rss" && Boolean(s.feedUrl));
              const unapprovedRss = targetRssSubs
                .map((sub) => ({
                  sub,
                  origin: normalizeApprovalOrigin(sub.feedUrl || ""),
                  approval: findActiveApproval("feed", sub.feedUrl || ""),
                }))
                .filter((x) => x.origin);
              const pendingRss = unapprovedRss.filter((x) => !x.approval);
              const approvedRss = unapprovedRss.filter((x) => x.approval);

              const querySources =
                activeSub?.kind === "query"
                  ? activeSub.sources && activeSub.sources.length > 0
                    ? activeSub.sources
                    : subSources.filter((s) => s.enabled).map((s) => s.name)
                  : [];
              const pendingQueryOrigins = Array.from(
                new Map(
                  subSources
                    .filter((s) => querySources.includes(s.name) && s.endpointOrigin && !findActiveApproval("discover", s.endpointOrigin))
                    .map((s) => [s.endpointOrigin!, { source: s.name, origin: s.endpointOrigin! }]),
                ).values(),
              );
              if (pendingRss.length === 0 && approvedRss.length === 0 && pendingQueryOrigins.length === 0) {
                return nothing;
              }
              if (pendingRss.length > 0 || pendingQueryOrigins.length > 0) {
                return html`<div class="warn-box ws-banner">
                  <div class="ws-inline">
                    ${icon("shield", 14)}
                    <span class="grow">${m.subscriptionsFeedApprovalHint()}</span>
                    ${pendingRss.map(
                      (x) => html`<span class="ws-inline">
                        <code class="mono">${x.origin}</code>
                        ${button({
                          label: `${m.graphApproveBtn()} ${m.subscriptionsRssKind()}`,
                          size: "xs",
                          variant: "secondary",
                          onClick: () => void grantApproval("feed", x.sub.feedUrl!),
                        })}
                      </span>`,
                    )}
                    ${pendingQueryOrigins.map(
                      (x) => html`<span class="ws-inline">
                        <code class="mono">${x.origin}</code>
                        ${button({
                          label: `${m.graphApproveBtn()} ${formatProviderDisplayName(x.source)}`,
                          size: "xs",
                          variant: "secondary",
                          onClick: () => void grantApproval("discover", x.origin),
                        })}
                      </span>`,
                    )}
                  </div>
                </div>`;
              }
              return activeSub?.kind === "rss"
                ? html`<div class="ws-bar">
                    <div class="ws-inline">
                      ${approvedRss.map(
                        (x) => html`<span class="ws-inline">
                          ${badge({ label: `${x.origin}: ${m.settingsApprovalGranted()}`, tone: "ok" })}
                          ${button({
                            label: m.settingsRevokeBtn(),
                            size: "xs",
                            variant: "ghost",
                            onClick: () => void revokeApproval(x.approval!.id),
                          })}
                        </span>`,
                      )}
                    </div>
                  </div>`
                : nothing;
            })()}

            ${st.feedEntries.length === 0
              ? emptyState({
                  iconName: "rss",
                  title: m.feedTitle(),
                  description: m.subscriptionsEntriesEmpty(),
                })
              : html`<div class="vlist-scroll ui-list" role="list" aria-label=${m.feedTitle()}>
                  ${st.feedEntries.map((entry) => {
                    const expanded = st.selectedEntryId === entry.id;
                    const isRead = Boolean(entry.readAt);
                    const cleanTitle = sanitizePaperText(entry.title);
                    const venue = formatVenueBadge(entry.venue, undefined, entry.year);
                    const authors = (entry.authors ?? [])
                      .map((raw) => formatCreatorName({ literal: raw }))
                      .filter(Boolean)
                      .join(", ");
                    const subText = authors || entry.venue || m.detailNoAuthors();
                    return html`<article
                      class="ui-list-item is-interactive sub-entry ${expanded ? "is-selected" : ""}"
                      role="listitem"
                      tabindex="0"
                      aria-expanded=${expanded ? "true" : "false"}
                      @click=${() => selectFeedEntry(entry.id)}
                      @keydown=${(e: KeyboardEvent) => {
                        if (e.target === e.currentTarget && (e.key === "Enter" || e.key === " ")) {
                          e.preventDefault();
                          selectFeedEntry(entry.id);
                        }
                      }}
                    >
                      <div class="ws-inline-nowrap">
                        <span class="subs-unread-gutter" aria-hidden=${isRead ? "true" : "false"}>
                          ${!isRead
                            ? html`<span class="ui-list-unread-dot" role="img" aria-label=${m.navUnread()} title=${m.navUnread()}></span>`
                            : nothing}
                        </span>
                        <span class="c-title ui-truncate ui-truncate-1" title=${cleanTitle}>${cleanTitle}</span>
                        ${venue.text ? html`<span class="c-venue" title=${venue.tooltip}>${venue.text}</span>` : nothing}
                      </div>
                      <div class="ws-inline" @click=${(e: MouseEvent) => e.stopPropagation()}>
                        <span
                          class="grow ws-note ui-truncate ui-truncate-1"
                          ?data-paper-content=${Boolean(authors || entry.venue)}
                          title=${subText}
                        >${subText}</span>
                        ${entry.source ? badge({ label: formatProviderDisplayName(entry.source) }) : nothing}
                        ${button({
                          label: isRead ? m.subscriptionsMarkUnread() : m.subscriptionsMarkRead(),
                          iconName: isRead ? "eye-off" : "eye",
                          size: "xs",
                          variant: "ghost",
                          onClick: () => void toggleFeedEntryRead(entry.id, !isRead),
                        })}
                        ${entry.paperId
                          ? html`
                              ${badge({ label: m.feedInLibraryPill(), tone: "ok" })}
                              ${button({
                                label: m.discoverViewInLibrary(),
                                size: "sm",
                                variant: "secondary",
                                onClick: () => {
                                  selectPaper(entry.paperId!);
                                  navigate({ name: "library" });
                                },
                              })}
                            `
                          : button({
                              label: m.feedAddToLibrary(),
                              size: "sm",
                              variant: "secondary",
                              iconName: "plus",
                              onClick: () => void addFeedEntryToLibrary(entry.id),
                            })}
                      </div>
                      ${expanded
                        ? html`<div class="subs-entry-detail" @click=${(e: MouseEvent) => e.stopPropagation()}>
                            ${entry.abstract
                              ? html`<p class="disc-abstract" data-paper-content>${sanitizePaperText(entry.abstract)}</p>`
                              : nothing}
                            <div class="ws-inline ws-note">
                              ${entry.doi ? html`<span class="mono">DOI:${entry.doi}</span>` : nothing}
                              ${entry.arxivId ? html`<span class="mono">arXiv:${entry.arxivId}</span>` : nothing}
                              ${entry.fetchedAt
                                ? html`<span>${formatRelativeTime(entry.fetchedAt, locale)}</span>`
                                : nothing}
                            </div>
                          </div>`
                        : nothing}
                    </article>`;
                  })}
                  ${st.feedHasMore
                    ? html`<div class="ws-load-more">
                        ${button({
                          label: m.jobsLoadMore(),
                          size: "sm",
                          variant: "secondary",
                          onClick: () => void loadFeedEntries(false),
                        })}
                      </div>`
                    : nothing}
                </div>`}
          </div>
        </div>`}
  </main>`;
}

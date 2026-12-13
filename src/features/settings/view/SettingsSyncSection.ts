import { html, nothing, type TemplateResult } from "lit-html";
import type { SyncConflictView, SyncRemoteView } from "../../../api/ops.gen";
import { isRemoteSyncEnabled, navigate } from "../../../shell/app";
import { registerLibraryScopedReset, registerRouteLeaveReset } from "../../../shell/libraryScope";
import { registerModalOverlay } from "../../../ui/overlay";
import { settingsStore } from "../state/settings";
import {
  deleteSyncRemote,
  loadMoreSyncConflicts,
  loadSyncStatus,
  resolveSyncConflict,
  runSyncNow,
  syncStore,
} from "../state/sync";
import { badge, countBadge } from "../../../ui/badge";
import { button, emptyState } from "../../../ui/controls";
import { dialog } from "../../../ui/dialog";
import { icon } from "../../../ui/icons";
import { fieldRow, propertyList } from "../../../ui/propertyList";
import { card, section } from "../../../ui/section";
import { formatBytesLocale, formatDateTime, formatRelativeTime } from "../../../ui/format";
import { formatPrivacyModeLabel, useMessages } from "../../../i18n/i18n";
import { isOutboundBlockedMode, resolveEffectiveNetworkMode } from "../settingsPrivacyRules";
import {
  isSyncHttpUrl,
  renderSyncAddRemoteForm,
  renderSyncRemoteCard,
  resetSyncRemoteFormDrafts,
} from "./SettingsSyncRemoteForm";

const MAX_CONFLICT_PREVIEW_CHARS = 240;

let confirmDeleteRemote: SyncRemoteView | null = null;
let deleteSubmitting = false;

const conflictPreviewCache = new Map<string, string>();

/**
 * Clears all unsaved form drafts, write-only tokens, and delete confirmation
 * state when leaving the Sync settings section or disabling remote_sync.
 */
export function resetSyncSectionDrafts(): void {
  resetSyncRemoteFormDrafts();
  confirmDeleteRemote = null;
  deleteSubmitting = false;
  conflictPreviewCache.clear();
}

export function isSyncDeleteConfirmOpen(): boolean {
  return isRemoteSyncEnabled() && confirmDeleteRemote !== null;
}

export function closeSyncDeleteConfirm(): void {
  if (deleteSubmitting) return;
  confirmDeleteRemote = null;
}

registerRouteLeaveReset("settings", resetSyncSectionDrafts);
registerLibraryScopedReset(resetSyncSectionDrafts);
registerModalOverlay("settings.syncDeleteConfirm", isSyncDeleteConfirmOpen);

function formatConflictPreview(raw?: string): { preview: string; full: string } {
  const trimmed = (raw ?? "").trim();
  if (!trimmed) return { preview: "—", full: "" };
  const cached = conflictPreviewCache.get(trimmed);
  if (cached !== undefined) {
    return {
      preview:
        cached.length > MAX_CONFLICT_PREVIEW_CHARS
          ? `${cached.slice(0, MAX_CONFLICT_PREVIEW_CHARS)}…`
          : cached,
      full: cached,
    };
  }
  let full = trimmed;
  if (trimmed.length <= 16_384) {
    try {
      const parsed = JSON.parse(trimmed);
      full = typeof parsed === "string" ? parsed : JSON.stringify(parsed);
    } catch {
      full = trimmed;
    }
  } else if (trimmed.startsWith('"') && trimmed.endsWith('"')) {
    full = trimmed.slice(1, -1);
  }
  if (conflictPreviewCache.size > 500) {
    conflictPreviewCache.clear();
  }
  conflictPreviewCache.set(trimmed, full);
  return {
    preview:
      full.length > MAX_CONFLICT_PREVIEW_CHARS
        ? `${full.slice(0, MAX_CONFLICT_PREVIEW_CHARS)}…`
        : full,
    full,
  };
}

function renderStatusSection(): TemplateResult {
  const st = syncStore.get();
  const settings = settingsStore.get();
  const { m, locale } = useMessages();

  const effectiveMode = resolveEffectiveNetworkMode(settings.privacy);
  const offlineBlocked = isOutboundBlockedMode(effectiveMode);
  const activeJob = st.activeJob;
  const isActive = st.runningSync || activeJob !== null;
  const hasEnabledRemotes = st.remotes.some((r) => r.enabled);
  const hasOnlineOnlyRemotes =
    st.remotes.length > 0 && st.remotes.every((r) => !r.enabled || isSyncHttpUrl(r.url));
  const hasHfRemote = st.remotes.some((r) => r.isHuggingFace);
  const tools = st.tools;
  const toolsMissing = Boolean(tools && (!tools.gitAvailable || !tools.lfsAvailable));

  const progressPct =
    activeJob?.progress && activeJob.progress.total > 0
      ? Math.min(100, Math.round((activeJob.progress.current / activeJob.progress.total) * 100))
      : null;

  const statusValue = activeJob
    ? html`<div class="sync-stack">
        <div class="sync-inline">
          ${badge({
            label: activeJob.status === "queued" ? m.syncQueuedLabel() : m.syncInProgressLabel(),
            tone: "accent",
          })}
          ${activeJob.progress && activeJob.progress.total > 0
            ? html`<span class="mono muted">
                ${m.syncProgressSummary(activeJob.progress.current, activeJob.progress.total)}
              </span>`
            : nothing}
          ${activeJob.progress?.message
            ? html`<span class="muted">${activeJob.progress.message}</span>`
            : nothing}
        </div>
        ${progressPct !== null
          ? html`<div class="sync-progress-track" role="progressbar" aria-valuenow=${progressPct} aria-valuemin="0" aria-valuemax="100">
              <div class="sync-progress-fill" style="width:${progressPct}%"></div>
            </div>`
          : nothing}
      </div>`
    : st.lastSyncAt
      ? html`<span title=${formatDateTime(st.lastSyncAt, locale)}>
          ${formatRelativeTime(st.lastSyncAt, locale)} · ${formatDateTime(st.lastSyncAt, locale)}
        </span>`
      : html`<span class="muted">${m.syncNeverSynced()}</span>`;

  const storageValue = st.storage
    ? html`<div class="sync-stack">
        <span>
          ${m.syncStorageSummary(
            formatBytesLocale(st.storage.usedBytes, locale),
            st.storage.paperCount,
            st.storage.fileCount,
          )}
        </span>
        ${hasHfRemote
          ? html`<span class="muted">
              ${m.syncStorageHfQuota(formatBytesLocale(st.storage.usedBytes, locale))}
            </span>`
          : nothing}
        ${st.storage.nearFileLimit
          ? badge({ label: m.syncStorageNearLimit(), tone: "warn" })
          : nothing}
      </div>`
    : html`<span class="muted">${m.settingsValueNotSet()}</span>`;

  const toolsValue = tools
    ? html`<div class="sync-inline">
        ${badge({
          label: `${m.syncToolGitLabel()}: ${tools.gitAvailable ? tools.gitVersion || m.syncToolAvailable() : m.syncToolMissing()}`,
          tone: tools.gitAvailable ? "ok" : "danger",
        })}
        ${badge({
          label: `${m.syncToolLfsLabel()}: ${tools.lfsAvailable ? tools.lfsVersion || m.syncToolAvailable() : m.syncToolMissing()}`,
          tone: tools.lfsAvailable ? "ok" : "warn",
        })}
      </div>`
    : html`<span class="muted">${m.settingsValueNotSet()}</span>`;

  return section({
    title: m.syncStatusTitle(),
    subtitle: m.syncSectionSub(),
    actions: html`<div class="sync-inline">
      ${button({
        label: m.syncRefreshBtn(),
        size: "sm",
        variant: "secondary",
        iconName: "refresh-cw",
        loading: st.loading,
        onClick: () => void loadSyncStatus({ probeTools: true, includeConflicts: true }),
      })}
      ${button({
        label: isActive ? m.syncSyncingBtn() : m.syncNowBtn(),
        size: "sm",
        variant: "primary",
        iconName: "cloud",
        loading: isActive,
        disabled:
          isActive ||
          !hasEnabledRemotes ||
          st.unavailable ||
          st.localOnly ||
          (offlineBlocked && hasOnlineOnlyRemotes),
        onClick: () => void runSyncNow(),
      })}
    </div>`,
    children: html`
      ${st.error || st.actionError
        ? card({
            tone: "danger",
            padding: "sm",
            children: html`<div role="alert" class="sync-inline">
              ${icon("circle-x", 14)}
              <span>${st.actionError || st.error}</span>
            </div>`,
          })
        : nothing}

      ${offlineBlocked
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`<div class="sync-inline">
              ${icon("shield", 14)}
              <span class="grow">${m.syncPrivacyOfflineNotice(formatPrivacyModeLabel(effectiveMode, m))}</span>
              ${button({
                label: m.settingsLlmOpenPrivacyBtn(),
                size: "sm",
                variant: "secondary",
                onClick: () => navigate({ name: "settings", section: "privacy" }),
              })}
            </div>`,
          })
        : nothing}

      ${toolsMissing
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`<div role="status" class="sync-inline">
              ${icon("triangle-alert", 14)}
              <span>${m.syncToolsMissingWarning()}</span>
            </div>`,
          })
        : nothing}

      ${card({
        padding: "md",
        children: propertyList({
          divided: true,
          ariaLabel: m.syncStatusTitle(),
          rows: [
            fieldRow({
              label: activeJob ? m.syncInProgressLabel() : m.syncLastSyncLabel(),
              value: statusValue,
            }),
            fieldRow({
              label: m.syncUnresolvedConflictsLabel(),
              value: html`<div class="sync-inline">
                ${badge({
                  label: String(st.unresolvedConflicts),
                  tone: st.unresolvedConflicts > 0 ? "warn" : "ok",
                })}
              </div>`,
            }),
            fieldRow({
              label: m.syncToolsLabel(),
              value: toolsValue,
            }),
            fieldRow({
              label: m.syncStorageLabel(),
              value: storageValue,
            }),
          ],
        }),
      })}
    `,
  });
}

function renderConflictItem(c: SyncConflictView): TemplateResult {
  const st = syncStore.get();
  const { m, locale } = useMessages();
  const busy = st.resolvingConflictId === c.id;
  const kept = formatConflictPreview(c.kept);
  const discarded = formatConflictPreview(c.discarded);

  return card({
    padding: "md",
    header: html`<div class="sync-header">
      <div class="sync-inline">
        ${badge({ label: c.entity, tone: "warn" })}
        <strong class="ui-truncate ui-truncate-1" title=${c.entityTitle || c.entityId}>
          ${c.entityTitle || c.entityId}
        </strong>
        ${c.field ? html`<span class="muted">${m.syncConflictFieldLabel(c.field)}</span>` : nothing}
      </div>
      <div class="sync-inline">
        <span class="muted sync-meta">${m.syncConflictFromDevice(c.discardedFrom)}</span>
        <span class="muted sync-meta">${formatDateTime(c.createdAt, locale)}</span>
      </div>
    </div>`,
    children: html`<div class="sync-stack">
      ${propertyList({
        divided: true,
        compact: true,
        rows: [
          fieldRow({
            label: m.syncConflictKeptLabel(),
            mono: true,
            value: html`<span class="sync-code" title=${kept.full}>${kept.preview}</span>`,
          }),
          fieldRow({
            label: m.syncConflictDiscardedLabel(),
            mono: true,
            value: html`<span class="sync-code" title=${discarded.full}>${discarded.preview}</span>`,
          }),
        ],
      })}
      <div class="sync-inline">
        <span class="grow"></span>
        ${button({
          label: m.syncConflictKeepBtn(),
          size: "sm",
          variant: "secondary",
          disabled: busy,
          onClick: () => void resolveSyncConflict(c.id, "kept"),
        })}
        ${button({
          label: m.syncConflictRestoreBtn(),
          size: "sm",
          variant: "primary",
          disabled: busy,
          onClick: () => void resolveSyncConflict(c.id, "discarded"),
        })}
      </div>
    </div>`,
  });
}

export function renderSyncSection(onRefresh?: () => void): TemplateResult | typeof nothing {
  if (!isRemoteSyncEnabled()) {
    return nothing;
  }
  const st = syncStore.get();
  const { m } = useMessages();
  const canLoadMore = st.hasMoreConflicts || st.conflicts.length < st.unresolvedConflicts;

  return html`<div class="sync-page" data-testid="settings-sync-section">
    ${renderStatusSection()}

    ${section({
      title: m.syncRemotesTitle(),
      subtitle: m.syncRemotesSub(),
      children: html`<div class="sync-stack">
        ${st.remotes.length === 0
          ? card({
              padding: "md",
              children: emptyState({
                iconName: "cloud",
                title: m.syncRemotesEmpty(),
                description: m.syncRemotesEmptyDesc(),
              }),
            })
          : st.remotes.map((rem) =>
              renderSyncRemoteCard(
                rem,
                (target) => {
                  confirmDeleteRemote = target;
                  onRefresh?.();
                },
                onRefresh,
              ),
            )}
        ${renderSyncAddRemoteForm(onRefresh)}
      </div>`,
    })}

    ${section({
      title: html`<span class="sync-inline">
        <span>${m.syncConflictsTitle()}</span>
        ${countBadge({ count: st.unresolvedConflicts, tone: "accent" })}
      </span>`,
      subtitle: m.syncConflictsSub(),
      children:
        st.conflicts.length === 0 && !canLoadMore
          ? card({
              padding: "md",
              children: html`<div class="muted">${m.syncConflictsEmpty()}</div>`,
            })
          : html`<div class="sync-stack">
              ${st.conflicts.map((c) => renderConflictItem(c))}
              ${canLoadMore
                ? html`<div class="sync-inline">
                    ${button({
                      label: m.syncConflictsLoadMoreBtn(
                        st.conflicts.length,
                        st.unresolvedConflicts,
                      ),
                      size: "sm",
                      variant: "secondary",
                      loading: st.loadingMoreConflicts,
                      onClick: () => void loadMoreSyncConflicts(),
                    })}
                  </div>`
                : nothing}
            </div>`,
    })}

    ${dialog({
      open: confirmDeleteRemote !== null,
      size: "sm",
      title: m.syncRemoveRemoteConfirmTitle(),
      closeLabel: m.dismissBtn(),
      onClose: () => {
        if (deleteSubmitting) return;
        confirmDeleteRemote = null;
        onRefresh?.();
      },
      content: confirmDeleteRemote
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`<div>
              ${m.syncRemoveRemoteConfirmDesc(confirmDeleteRemote.name || confirmDeleteRemote.url)}
            </div>`,
          })
        : html``,
      footer: html`
        ${button({
          label: m.readerCancel(),
          variant: "secondary",
          disabled: deleteSubmitting,
          onClick: () => {
            confirmDeleteRemote = null;
            onRefresh?.();
          },
        })}
        ${button({
          label: m.syncRemoveRemoteBtn(),
          variant: "danger",
          loading: deleteSubmitting,
          onClick: async () => {
            if (!confirmDeleteRemote || deleteSubmitting) return;
            const targetId = confirmDeleteRemote.id;
            deleteSubmitting = true;
            onRefresh?.();
            try {
              if (await deleteSyncRemote(targetId)) {
                confirmDeleteRemote = null;
              }
            } finally {
              deleteSubmitting = false;
              onRefresh?.();
            }
          },
        })}
      `,
    })}
  </div>`;
}

import { html, nothing, type TemplateResult } from "lit-html";
import { appStore, navigate, showToast } from "../../../shell/app";
import { rebuildIndex } from "../../jobs/state";
import {
  deleteCollectionBib,
  resumeCollectionBib,
  setCollectionBibBinding,
  settingsStore,
  syncCollectionBib,
} from "../state/settings";
import { badge } from "../../../ui/badge";
import { button, textInput, toggle } from "../../../ui/controls";
import { dialog } from "../../../ui/dialog";
import { card, section } from "../../../ui/section";
import { select } from "../../../ui/select";
import { formatLibraryDisplayName, useMessages } from "../../../i18n/i18n";
import { isDesktopHost } from "../../../api/host";
import { registerLibraryScopedReset, registerRouteLeaveReset } from "../../../shell/libraryScope";
import { registerModalOverlay } from "../../../ui/overlay";
import { backupStore } from "../state/backup";
import { closeRestoreConfirm, isRestoreConfirmOpen, renderBackupSection } from "./SettingsBackupSection";
import {
  closeLibraryManageDialog,
  isLibraryManageDialogOpen,
  renderLibrariesSection,
  resetLibraryManageDrafts,
} from "./SettingsLibrariesSection";

let bibCollectionId = "";
let bibTargetPath = "";
let bibIncludePrivate = false;
let bibPendingOverwriteKey = "";
let confirmRebuildDerivedOpen = false;
let rebuildDerivedSubmitting = false;

export function isStorageRebuildConfirmOpen(): boolean {
  return confirmRebuildDerivedOpen || isRestoreConfirmOpen() || isLibraryManageDialogOpen();
}

export function closeStorageRebuildConfirm(): void {
  if (rebuildDerivedSubmitting) return;
  confirmRebuildDerivedOpen = false;
  closeRestoreConfirm();
  closeLibraryManageDialog();
}

export function resetStorageSectionDrafts(): void {
  bibCollectionId = "";
  bibTargetPath = "";
  bibIncludePrivate = false;
  bibPendingOverwriteKey = "";
  confirmRebuildDerivedOpen = false;
  rebuildDerivedSubmitting = false;
  closeRestoreConfirm();
  resetLibraryManageDrafts();
}

registerRouteLeaveReset("settings", resetStorageSectionDrafts);
registerLibraryScopedReset(resetStorageSectionDrafts);
registerModalOverlay("settings.storageRebuildConfirm", isStorageRebuildConfirmOpen);

export function renderStorageSection(onRefresh?: () => void): TemplateResult {
  const app = appStore.get();
  const st = settingsStore.get();
  const { m } = useMessages();
  const selectedColId = bibCollectionId || st.collections[0]?.id || "";
  const draftKey = `${selectedColId}::${bibTargetPath.trim()}`;
  const needsOverwriteConfirm = Boolean(bibPendingOverwriteKey && bibPendingOverwriteKey === draftKey);

  const dirsSummary = app.canExposePaths
    ? [app.dataDir, app.libraryDir].filter(Boolean).join(" · ") || m.settingsValueNotSet()
    : m.headlessWebSummary();

  return html`
    ${renderLibrariesSection(() => onRefresh?.())}

    ${section({
      ariaLabel: m.settingsNavStorage(),
      children: card({
        padding: "none",
        divided: true,
        children: html`
          <div class="set-entry">
            <div class="set-copy">
              <div class="set-title">${m.settingsDirsLabel()}</div>
              <div class="set-desc ${app.canExposePaths && (app.dataDir || app.libraryDir) ? "mono" : ""}">
                ${dirsSummary}
              </div>
            </div>
          </div>

          <div class="set-entry">
            <div class="set-copy">
              <div class="set-title">${m.jobsTitle()}</div>
              <div class="set-desc">${m.jobsSubtitle()}</div>
            </div>
            ${button({
              label: m.navJobs(),
              size: "sm",
              variant: "secondary",
              onClick: () => navigate({ name: "jobs" }),
            })}
          </div>

          <div class="set-entry">
            <div class="set-copy">
              <div class="set-title">${m.settingsRebuildIndex()}</div>
              <div class="set-desc">${m.settingsRebuildIndexDesc()}</div>
            </div>
            <div class="set-cluster set-cluster-wrap">
              ${button({
                label: m.settingsRebuildIndex(),
                size: "sm",
                variant: "secondary",
                onClick: async () => {
                  if (await rebuildIndex(false)) {
                    showToast(m.settingsRebuildIndex());
                  }
                },
              })}
              ${button({
                label: m.settingsRebuildDerived(),
                size: "sm",
                variant: "danger",
                onClick: () => {
                  confirmRebuildDerivedOpen = true;
                  onRefresh?.();
                },
              })}
            </div>
          </div>
        `,
      }),
    })}

    ${renderBackupSection(isDesktopHost() || backupStore.get().seeded, () => onRefresh?.())}

    ${app.canExposePaths
      ? section({
          title: m.collectionBibSectionTitle(),
          subtitle: m.collectionBibSectionDesc(),
          children: card({
            padding: "none",
            divided: true,
            children: html`
              ${st.collections.length > 0
                ? html`<div class="set-entry set-entry-stack">
                    <div class="set-form-line">
                      ${select({
                        size: "sm",
                        ariaLabel: m.collectionBibFolderLabel(),
                        value: selectedColId,
                        options: st.collections.map((c) => ({ value: c.id, label: c.name })),
                        onChange: (next) => {
                          bibCollectionId = next;
                          bibPendingOverwriteKey = "";
                          onRefresh?.();
                        },
                      })}
                      <div class="grow">
                        ${textInput({
                          type: "text",
                          size: "sm",
                          value: bibTargetPath,
                          placeholder: m.collectionBibPathPlaceholder(),
                          ariaLabel: m.collectionBibPathLabel(),
                          onInput: (val) => {
                            bibTargetPath = val;
                            bibPendingOverwriteKey = "";
                          },
                        })}
                      </div>
                      ${toggle({
                        checked: bibIncludePrivate,
                        label: m.collectionBibIncludePrivate(),
                        ariaLabel: m.collectionBibIncludePrivate(),
                        onToggle: (next) => {
                          bibIncludePrivate = next;
                          onRefresh?.();
                        },
                      })}
                      ${button({
                        label: needsOverwriteConfirm ? m.collectionBibConfirmOverwriteBtn() : m.collectionBibBindBtn(),
                        size: "sm",
                        variant: needsOverwriteConfirm ? "danger" : "primary",
                        disabled: !selectedColId || !bibTargetPath.trim() || st.unavailable,
                        onClick: async () => {
                          const target = bibTargetPath.trim();
                          if (!selectedColId || !target) return;
                          if (!needsOverwriteConfirm) {
                            const check = await setCollectionBibBinding({
                              collectionId: selectedColId,
                              targetPath: target,
                              includePrivate: bibIncludePrivate,
                              dryRun: true,
                            });
                            if (!check) return;
                            if (check.willOverwrite) {
                              bibPendingOverwriteKey = `${selectedColId}::${target}`;
                              onRefresh?.();
                              return;
                            }
                          }
                          const saved = await setCollectionBibBinding({
                            collectionId: selectedColId,
                            targetPath: target,
                            includePrivate: bibIncludePrivate,
                            confirmOverwrite: needsOverwriteConfirm,
                          });
                          if (saved) {
                            bibPendingOverwriteKey = "";
                            bibTargetPath = "";
                            onRefresh?.();
                          }
                        },
                      })}
                    </div>
                    ${needsOverwriteConfirm
                      ? card({
                          tone: "warn",
                          padding: "sm",
                          children: html`<div role="alert" class="set-desc">${m.collectionBibOverwriteWarning()}</div>`,
                        })
                      : nothing}
                  </div>`
                : nothing}

              ${st.collectionBibs.length === 0
                ? html`<div class="set-entry"><span class="muted set-desc">${m.collectionBibEmpty()}</span></div>`
                : st.collectionBibs.map((b) => {
                    const colName =
                      st.collections.find((c) => c.id === b.collectionId)?.name ??
                      formatLibraryDisplayName(b.collectionId, m);
                    return html`<div class="set-entry">
                      <div class="set-copy">
                        <div class="set-cluster set-cluster-wrap">
                          <span class="set-title">${colName}</span>
                          ${b.includePrivate ? badge({ label: m.collectionBibIncludePrivate() }) : nothing}
                          ${b.paused
                            ? badge({ label: m.collectionBibPausedBadge(b.pauseReason || ""), tone: "warn" })
                            : nothing}
                        </div>
                        <div class="set-desc ${b.targetPath ? "mono" : ""}">${b.targetPath || m.settingsValueNotSet()}</div>
                      </div>
                      <div class="set-cluster">
                        ${b.paused
                          ? button({
                              label: m.collectionBibResumeBtn(),
                              size: "sm",
                              variant: "secondary",
                              onClick: () => void resumeCollectionBib(b),
                            })
                          : button({
                              label: m.collectionBibSyncNowBtn(),
                              size: "sm",
                              variant: "secondary",
                              onClick: () => void syncCollectionBib(b.collectionId),
                            })}
                        ${button({
                          label: m.collectionBibUnbindBtn(),
                          size: "sm",
                          variant: "danger",
                          onClick: () => void deleteCollectionBib(b.collectionId),
                        })}
                      </div>
                    </div>`;
                  })}
            `,
          }),
        })
      : nothing}

    ${dialog({
      open: confirmRebuildDerivedOpen,
      size: "sm",
      title: m.settingsRebuildDerived(),
      closeLabel: m.dismissBtn(),
      onClose: () => {
        if (rebuildDerivedSubmitting) return;
        confirmRebuildDerivedOpen = false;
        onRefresh?.();
      },
      content: card({
        tone: "warn",
        padding: "sm",
        children: html`<div class="set-desc">${m.settingsRebuildDerivedConfirmDesc()}</div>`,
      }),
      footer: html`
        ${button({
          label: m.readerCancel(),
          variant: "secondary",
          disabled: rebuildDerivedSubmitting,
          onClick: () => {
            confirmRebuildDerivedOpen = false;
            onRefresh?.();
          },
        })}
        ${button({
          label: m.settingsRebuildDerived(),
          variant: "danger",
          loading: rebuildDerivedSubmitting,
          onClick: async () => {
            if (rebuildDerivedSubmitting) return;
            rebuildDerivedSubmitting = true;
            onRefresh?.();
            try {
              if (await rebuildIndex(true)) {
                showToast(m.settingsRebuildDerived());
              }
              confirmRebuildDerivedOpen = false;
            } finally {
              rebuildDerivedSubmitting = false;
              onRefresh?.();
            }
          },
        })}
      `,
    })}
  `;
}

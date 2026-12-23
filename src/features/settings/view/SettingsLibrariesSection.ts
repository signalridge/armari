import { html, nothing, type TemplateResult } from "lit-html";
import { appStore } from "../../../shell/app";
import {
  canSwitchLibraries,
  deleteLibrary,
  librariesStore,
  renameLibrary,
  switchLibrary,
} from "../../../shell/libraries";
import { libraryDisplayName } from "../../../shell/LibrarySwitcher";
import { useMessages } from "../../../i18n/i18n";
import { badge } from "../../../ui/badge";
import { button, textInput, toggle } from "../../../ui/controls";
import { dialog } from "../../../ui/dialog";
import { isImeComposing } from "../../../ui/keyboard";
import { card, section } from "../../../ui/section";
import { settingRow } from "./settingRow";

// Store target IDs (not snapshots) so dialogs always reflect live catalog state.
let renameTargetId: string | null = null;
let renameDraft = "";
let renameSubmitting = false;

let deleteTargetId: string | null = null;
let deletePurgeFiles = false;
let deleteSubmitting = false;

export function isLibraryManageDialogOpen(): boolean {
  return Boolean(renameTargetId || deleteTargetId);
}

export function closeLibraryManageDialog(): void {
  if (renameSubmitting || deleteSubmitting) return;
  renameTargetId = null;
  renameDraft = "";
  deleteTargetId = null;
  deletePurgeFiles = false;
}

export function resetLibraryManageDrafts(): void {
  renameTargetId = null;
  renameDraft = "";
  renameSubmitting = false;
  deleteTargetId = null;
  deletePurgeFiles = false;
  deleteSubmitting = false;
}

export function renderLibrariesSection(onRefresh?: () => void): TemplateResult | typeof nothing {
  const libsState = librariesStore.get();
  if (!canSwitchLibraries() && libsState.items.length === 0) {
    return nothing;
  }
  const app = appStore.get();
  const { m } = useMessages();
  const items = libsState.items;
  const renameTarget = renameTargetId ? (items.find((l) => l.id === renameTargetId) ?? null) : null;
  const deleteTarget = deleteTargetId ? (items.find((l) => l.id === deleteTargetId) ?? null) : null;
  if (renameTargetId && !renameTarget && !renameSubmitting) {
    renameTargetId = null;
    renameDraft = "";
  }
  if (deleteTargetId && !deleteTarget && !deleteSubmitting) {
    deleteTargetId = null;
    deletePurgeFiles = false;
  }
  const canDeleteAny = items.length > 1;
  const busy = Boolean(libsState.switchingTo || renameSubmitting || deleteSubmitting);

  const submitRename = async () => {
    if (!renameTarget || renameSubmitting) return;
    const next = renameDraft.trim();
    if (!next) return;
    renameSubmitting = true;
    onRefresh?.();
    try {
      if (await renameLibrary(renameTarget, next)) {
        renameTargetId = null;
        renameDraft = "";
      }
    } finally {
      renameSubmitting = false;
      onRefresh?.();
    }
  };

  const submitDelete = async () => {
    if (!deleteTarget || deleteSubmitting) return;
    const target = deleteTarget;
    const purge = target.available ? deletePurgeFiles : false;
    deleteSubmitting = true;
    onRefresh?.();
    try {
      if (await deleteLibrary(target, purge)) {
        deleteTargetId = null;
        deletePurgeFiles = false;
      }
    } finally {
      deleteSubmitting = false;
      onRefresh?.();
    }
  };

  const deleteDisplayName = deleteTarget ? libraryDisplayName(deleteTarget, m) : "";
  const deleteCanPurge = Boolean(deleteTarget?.available);
  const deletePathLabel =
    deleteTarget && app.canExposePaths && deleteTarget.attachmentDir
      ? deleteTarget.attachmentDir
      : deleteDisplayName;

  return html`
    ${section({
      title: m.libManageSectionTitle(),
      subtitle: m.libManageSectionDesc(),
      children: card({
        padding: "none",
        divided: true,
        children: html`
          ${items.map((lib) => {
            const name = libraryDisplayName(lib, m);
            const desc = !lib.available
              ? lib.upgrading
                ? m.libSwitchUpgradingHint()
                : [m.libSwitchUnavailable(), lib.unavailableReason].filter(Boolean).join(": ")
              : app.canExposePaths && lib.attachmentDir
                ? lib.attachmentDir
                : m.settingsValueNotSet();
            return settingRow({
              title: html`<div class="set-cluster set-cluster-wrap">
                <span>${name}</span>
                ${lib.current ? badge({ label: m.libManageCurrentBadge(), tone: "accent" }) : nothing}
                ${lib.available && lib.paperCount != null
                  ? badge({ label: m.toolbarResultCount(lib.paperCount) })
                  : nothing}
                ${!lib.available ? badge({ label: lib.upgrading ? m.libSwitchUpgrading() : m.libSwitchUnavailable(), tone: "warn" }) : nothing}
              </div>`,
              description: desc,
              descriptionClass: lib.available && app.canExposePaths && lib.attachmentDir ? "mono" : undefined,
              control: html`<div class="set-cluster">
                ${!lib.current && lib.available
                  ? button({
                      label: m.libManageSwitchBtn(),
                      ariaLabel: `${m.libManageSwitchBtn()}: ${name}`,
                      size: "sm",
                      variant: "secondary",
                      disabled: busy,
                      onClick: () => void switchLibrary(lib),
                    })
                  : nothing}
                ${button({
                  label: m.libManageRenameBtn(),
                  ariaLabel: `${m.libManageRenameBtn()}: ${name}`,
                  size: "sm",
                  variant: "secondary",
                  disabled: busy,
                  onClick: () => {
                    renameTargetId = lib.id;
                    renameDraft = lib.name;
                    onRefresh?.();
                  },
                })}
                ${button({
                  label: m.libManageDeleteBtn(),
                  ariaLabel: `${m.libManageDeleteBtn()}: ${name}`,
                  size: "sm",
                  variant: "danger",
                  disabled: busy || !canDeleteAny,
                  title: canDeleteAny ? undefined : m.libManageCannotDeleteLastTitle(),
                  onClick: () => {
                    deleteTargetId = lib.id;
                    deletePurgeFiles = false;
                    onRefresh?.();
                  },
                })}
              </div>`,
            });
          })}
        `,
      }),
    })}

    ${dialog({
      open: Boolean(renameTarget),
      size: "sm",
      title: m.libRenameDialogTitle(),
      closeLabel: m.dismissBtn(),
      onClose: () => {
        if (renameSubmitting) return;
        renameTargetId = null;
        renameDraft = "";
        onRefresh?.();
      },
      content: html`
        <div class="set-copy">
          <div class="set-title">${m.libRenameNameLabel()}</div>
          ${textInput({
            type: "text",
            size: "md",
            dialogFocus: true,
            value: renameDraft,
            placeholder: m.libRenameNamePlaceholder(),
            ariaLabel: m.libRenameNameLabel(),
            onInput: (val) => {
              renameDraft = val;
              onRefresh?.();
            },
            onKeyDown: (e) => {
              if (e.key === "Enter" && !isImeComposing(e)) {
                e.preventDefault();
                void submitRename();
              }
            },
          })}
        </div>
      `,
      footer: html`
        ${button({
          label: m.readerCancel(),
          variant: "secondary",
          disabled: renameSubmitting,
          onClick: () => {
            renameTargetId = null;
            renameDraft = "";
            onRefresh?.();
          },
        })}
        ${button({
          label: m.libManageRenameBtn(),
          variant: "primary",
          loading: renameSubmitting,
          disabled: !renameDraft.trim() || renameSubmitting,
          onClick: () => void submitRename(),
        })}
      `,
    })}

    ${dialog({
      open: Boolean(deleteTarget),
      size: "sm",
      title: m.libDeleteDialogTitle(),
      closeLabel: m.dismissBtn(),
      onClose: () => {
        if (deleteSubmitting) return;
        deleteTargetId = null;
        deletePurgeFiles = false;
        onRefresh?.();
      },
      content: html`
        <div class="set-copy">
          <div class="set-desc">${m.libDeleteUnbindDesc(deleteDisplayName)}</div>
          ${deleteCanPurge
            ? toggle({
                checked: deletePurgeFiles,
                disabled: deleteSubmitting,
                label: m.libDeletePurgeToggle(),
                ariaLabel: m.libDeletePurgeToggle(),
                onToggle: (next) => {
                  deletePurgeFiles = next;
                  onRefresh?.();
                },
              })
            : nothing}
          ${deleteCanPurge && deletePurgeFiles
            ? card({
                tone: "warn",
                padding: "sm",
                children: html`<div role="alert" class="set-desc">${m.libDeletePurgeWarning(deletePathLabel)}</div>`,
              })
            : nothing}
        </div>
      `,
      footer: html`
        ${button({
          label: m.readerCancel(),
          variant: "secondary",
          disabled: deleteSubmitting,
          onClick: () => {
            deleteTargetId = null;
            deletePurgeFiles = false;
            onRefresh?.();
          },
        })}
        ${button({
          label: m.libManageDeleteBtn(),
          variant: "danger",
          loading: deleteSubmitting,
          onClick: () => void submitDelete(),
        })}
      `,
    })}
  `;
}

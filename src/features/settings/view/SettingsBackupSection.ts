import { html, nothing, type TemplateResult } from "lit-html";
import { showToast } from "../../../shell/app";
import { button, textInput, toggle } from "../../../ui/controls";
import { dialog } from "../../../ui/dialog";
import { card, section } from "../../../ui/section";
import { useMessages } from "../../../i18n/i18n";
import {
  backupStore,
  backupWarningCount,
  runBackup,
  runRestore,
  setBackupIncludeLinked,
  setRestoreConfirmOpen,
} from "../state/backup";
import {
  citationTemplateStore,
  saveCitationTemplate,
  setCitationTemplateDraft,
} from "../state/citationTemplate";
import { settingRow } from "./settingRow";

/** Whether the restore confirmation dialog is open (Escape handling in the settings shell). */
export function isRestoreConfirmOpen(): boolean {
  return backupStore.get().confirmRestoreOpen;
}

export function closeRestoreConfirm(): void {
  setRestoreConfirmOpen(false);
}

/** Library-level rows of the Storage page: citation key template, full backup, restore. Desktop only for backup. */
export function renderBackupSection(canBackup: boolean, onRefresh: () => void): TemplateResult {
  const { m } = useMessages();
  const b = backupStore.get();
  const ct = citationTemplateStore.get();
  const busy = b.busy !== null;
  const backupWarnings = backupWarningCount(b.lastBackup);
  const rerender = () => onRefresh();

  const backupDesc = b.lastBackup
    ? m.settingsBackupDone(b.lastBackup.dir ?? "", b.lastBackup.verified ?? 0, b.lastBackup.files ?? 0)
    : m.settingsBackupDesc();
  const restoreDesc = b.lastRestore
    ? m.settingsRestoreSuccess(b.lastRestore.dataDir ?? "", b.lastRestore.libraryDir ?? "")
    : m.settingsRestoreDesc();

  return html`
    ${ct.loaded
      ? section({
          ariaLabel: m.settingsCitationTemplateTitle(),
          children: html`${card({
            padding: "none",
            divided: true,
            children: settingRow({
              title: m.settingsCitationTemplateTitle(),
              description: m.settingsCitationTemplateDesc(),
              control: html`<div class="set-cluster">
                ${textInput({
                  type: "text",
                  size: "sm",
                  value: ct.draft,
                  ariaLabel: m.settingsCitationTemplateTitle(),
                  onInput: (val) => {
                    setCitationTemplateDraft(val);
                    rerender();
                  },
                })}
                ${button({
                  label: m.settingsCitationTemplateSave(),
                  size: "sm",
                  variant: "primary",
                  loading: ct.saving,
                  disabled: ct.saving || !ct.draft.trim() || ct.draft.trim() === ct.saved,
                  onClick: async () => {
                    await saveCitationTemplate(m.settingsCitationTemplateSaved());
                    rerender();
                  },
                })}
              </div>`,
            }),
          })}
          ${ct.error
            ? card({ tone: "warn", padding: "sm", children: html`<div role="alert" class="set-desc">${ct.error}</div>` })
            : nothing}`,
        })
      : nothing}
    ${canBackup
      ? section({
          title: m.settingsSecBackup(),
          children: html`${card({
            padding: "none",
            divided: true,
            children: html`
              ${settingRow({
                title: m.settingsBackupTitle(),
                description: backupDesc,
                descriptionClass: b.lastBackup ? "mono set-desc-path" : "",
                control: html`<div class="set-cluster set-cluster-wrap">
                  ${toggle({
                    checked: b.includeLinked,
                    disabled: busy,
                    label: m.settingsBackupIncludeLinked(),
                    ariaLabel: m.settingsBackupIncludeLinked(),
                    onToggle: (next) => {
                      setBackupIncludeLinked(next);
                      rerender();
                    },
                  })}
                  ${button({
                    label: m.settingsBackupNow(),
                    size: "sm",
                    variant: "primary",
                    loading: b.busy === "backup",
                    disabled: busy,
                    onClick: async () => {
                      const p = runBackup();
                      rerender();
                      const res = await p;
                      if (res) showToast(m.settingsBackupDone(res.dir ?? "", res.verified ?? 0, res.files ?? 0), "ok");
                      rerender();
                    },
                  })}
                </div>`,
              })}
              ${settingRow({
                title: m.settingsRestoreTitle(),
                description: restoreDesc,
                descriptionClass: b.lastRestore ? "mono set-desc-path" : "",
                control: button({
                  label: m.settingsRestoreTitle(),
                  size: "sm",
                  variant: "secondary",
                  disabled: busy,
                  onClick: () => {
                    setRestoreConfirmOpen(true);
                    rerender();
                  },
                }),
              })}
            `,
          })}
          ${b.error
            ? card({ tone: "warn", padding: "sm", children: html`<div role="alert" class="set-desc">${b.error}</div>` })
            : nothing}
          ${backupWarnings > 0 && !b.error
            ? card({
                padding: "sm",
                children: html`<div role="status" class="set-desc" data-testid="backup-warnings">${m.settingsBackupWarnings(backupWarnings)}</div>`,
              })
            : nothing}`,
        })
      : nothing}
    ${dialog({
      open: b.confirmRestoreOpen,
      size: "sm",
      title: m.settingsRestoreTitle(),
      closeLabel: m.dismissBtn(),
      onClose: () => {
        if (b.busy === "restore") return;
        setRestoreConfirmOpen(false);
        rerender();
      },
      content: card({
        tone: "warn",
        padding: "sm",
        children: html`<div class="set-desc">${m.settingsRestoreConfirmDesc()}</div>`,
      }),
      footer: html`
        ${button({
          label: m.readerCancel(),
          variant: "secondary",
          disabled: b.busy === "restore",
          onClick: () => {
            setRestoreConfirmOpen(false);
            rerender();
          },
        })}
        ${button({
          label: m.settingsRestoreNow(),
          variant: "primary",
          loading: b.busy === "restore",
          onClick: async () => {
            const p = runRestore();
            rerender();
            const res = await p;
            if (res) showToast(m.settingsRestoreSuccess(res.dataDir ?? "", res.libraryDir ?? ""), "ok");
            rerender();
          },
        })}
      `,
    })}
  `;
}

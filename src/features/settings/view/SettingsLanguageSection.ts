import { html, nothing, type TemplateResult } from "lit-html";
import { ACTION_TABLE } from "../../../api/actions.gen";
import { appStore, setLocale } from "../../../shell/app";
import { applySettingsChanges, readConfiguredKeymap, settingsStore } from "../state/settings";
import { badge, keycap } from "../../../ui/badge";
import { button, textInput } from "../../../ui/controls";
import {
  eventToAcceleratorString,
  formatShortcut,
  resolveActionKeymap,
  type ActionDef,
} from "../../../ui/keyboard";
import { list, listItem } from "../../../ui/list";
import { card, section } from "../../../ui/section";
import { select } from "../../../ui/select";
import { useMessages } from "../../../i18n/i18n";

let editingActionId: string | null = null;
let shortcutDraft = "";

export function renderLangAndShortcutsSection(actions: ActionDef[], onRefresh?: () => void): TemplateResult {
  const app = appStore.get();
  const st = settingsStore.get();
  const { m } = useMessages();
  const langOptions: Array<{ value: string; label: string }> = [
    { value: "system", label: m.settingsLanguageSystem() },
    ...app.localeOptions
      .filter((o) => o.tag !== "system")
      .map((o) => ({ value: o.tag, label: o.label })),
  ];
  const overrides = readConfiguredKeymap();
  const resolution = resolveActionKeymap(ACTION_TABLE, overrides, app.platform);
  const visibleActions = actions.filter((a) => (a.inShortcuts ?? (Boolean(a.shortcut) && !a.hidden)));

  return html`
    ${section({
      ariaLabel: m.settingsLanguage(),
      children: card({
        padding: "none",
        divided: true,
        children: html`
          <div class="set-entry">
            <div class="set-copy">
              <div class="set-title">${m.settingsLanguage()}</div>
              <div class="set-desc">${m.settingsLanguageDesc()}</div>
            </div>
            ${select({
              ariaLabel: m.settingsLanguage(),
              size: "md",
              className: "set-lang-select",
              value: app.chosenLocale || "system",
              options: langOptions,
              onChange: (next) => void setLocale(next === "system" ? "" : next),
            })}
          </div>
        `,
      }),
    })}

    ${section({
      title: m.settingsShortcutsLabel(),
      subtitle: m.settingsShortcutsSub(),
      children: html`
        ${resolution.conflicts.length > 0
          ? card({
              tone: "danger",
              padding: "sm",
              className: "keymap-conflict-banner",
              children: html`<div role="alert">
                ${resolution.conflicts.map(
                  (c) => html`<div>${m.keymapConflictError(c.shortcut, c.actionIds.join(", "))}</div>`,
                )}
              </div>`,
            })
          : nothing}
        ${card({
          padding: "none",
          children: list({
            role: "list",
            divided: true,
            className: "set-shortcut-list",
            ariaLabel: m.settingsShortcutsLabel(),
            items: visibleActions.map((a) => {
              const isEditing = editingActionId === a.id;
              const rawTitle = a.title();
              const actionLabel =
                a.id === "agent.copyContext" && rawTitle !== "agent.copyContext"
                  ? m.cmdkActionCopyAgentDefault()
                  : rawTitle;
              const subtitleText = a.subtitle ? a.subtitle() : "";
              let draftError = "";
              if (isEditing) {
                const candidateOverrides = { ...overrides, [a.id]: shortcutDraft };
                const candRes = resolveActionKeymap(ACTION_TABLE, candidateOverrides, app.platform);
                const bad = candRes.invalid.find((x) => x.actionId === a.id);
                if (bad) {
                  draftError = m.keymapInvalidError(bad.shortcut);
                } else {
                  const conflict = candRes.conflicts.find((c) => c.actionIds.includes(a.id));
                  if (conflict) {
                    const others = conflict.actionIds.filter((id) => id !== a.id).join(", ");
                    draftError = m.keymapConflictError(conflict.shortcut, others);
                  }
                }
              }
              const subtitleContent =
                subtitleText || (isEditing && draftError)
                  ? html`
                      ${subtitleText ? html`<span>${subtitleText}</span>` : nothing}
                      ${isEditing && draftError
                        ? html`<span class="keymap-error" role="alert">${draftError}</span>`
                        : nothing}
                    `
                  : undefined;
              return listItem({
                id: a.id,
                role: "listitem",
                wrapTitle: true,
                className: "set-shortcut",
                titleTooltip: actionLabel,
                title:
                  a.scope === "global"
                    ? html`<span class="set-cluster">
                        <span>${actionLabel}</span>
                        ${badge({ label: m.keymapScopeGlobal(), tone: "accent" })}
                      </span>`
                    : actionLabel,
                subtitle: subtitleContent,
                subtitleTooltip: subtitleText || undefined,
                trailing: isEditing
                  ? html`<div class="set-shortcut-editor">
                      ${textInput({
                        type: "text",
                        size: "sm",
                        className: "mono set-shortcut-input",
                        value: shortcutDraft,
                        placeholder: m.keymapPlaceholder(),
                        ariaLabel: actionLabel,
                        onInput: (val) => {
                          shortcutDraft = val;
                          onRefresh?.();
                        },
                        onKeyDown: (e: KeyboardEvent) => {
                          if (e.key === "Escape") {
                            e.preventDefault();
                            e.stopPropagation();
                            editingActionId = null;
                            onRefresh?.();
                            return;
                          }
                          if (e.key === "Enter" && !e.metaKey && !e.ctrlKey && !e.altKey && !e.shiftKey) {
                            return;
                          }
                          if (e.metaKey || e.ctrlKey || e.altKey) {
                            const acc = eventToAcceleratorString(e, app.platform);
                            if (acc) {
                              e.preventDefault();
                              shortcutDraft = acc;
                              onRefresh?.();
                            }
                          }
                        },
                      })}
                      ${button({
                        label: m.settingsSaveBtn(),
                        size: "sm",
                        variant: "primary",
                        disabled: Boolean(draftError) || st.saving || !st.configRevision,
                        onClick: async () => {
                          const ok = await applySettingsChanges({
                            [`ui.keymap.${a.id}`]: shortcutDraft.trim(),
                          });
                          if (ok) {
                            editingActionId = null;
                            onRefresh?.();
                          }
                        },
                      })}
                      ${button({
                        label: m.settingsCancel(),
                        size: "sm",
                        variant: "ghost",
                        onClick: () => {
                          editingActionId = null;
                          onRefresh?.();
                        },
                      })}
                    </div>`
                  : html`<div class="set-cluster">
                      ${a.shortcut
                        ? keycap({ keys: formatShortcut(a.shortcut, app.platform, m) })
                        : html`<span class="muted set-unbound">${m.keymapUnbound()}</span>`}
                      ${button({
                        label: m.keymapEditBtn(),
                        size: "sm",
                        variant: "ghost",
                        disabled: !st.configRevision,
                        onClick: () => {
                          editingActionId = a.id;
                          shortcutDraft = a.accelerator ?? "";
                          onRefresh?.();
                        },
                      })}
                      ${a.overridden
                        ? button({
                            label: m.keymapResetBtn(),
                            size: "sm",
                            variant: "ghost",
                            disabled: st.saving || !st.configRevision,
                            onClick: async () => {
                              await applySettingsChanges({ [`ui.keymap.${a.id}`]: null });
                              onRefresh?.();
                            },
                          })
                        : nothing}
                    </div>`,
              });
            }),
          }),
        })}
      `,
    })}
  `;
}

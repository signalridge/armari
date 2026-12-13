import { html, nothing, type TemplateResult } from "lit-html";
import { showToast } from "../../../shell/app";
import { deleteSecretValue, rotateSecretValue, setSecretValue, settingsStore } from "../state/settings";
import { badge } from "../../../ui/badge";
import { button, textInput } from "../../../ui/controls";
import { card, section } from "../../../ui/section";
import { dialog } from "../../../ui/dialog";
import { useMessages } from "../../../i18n/i18n";
import { copyToClipboard } from "../../../ui/platform";
import { registerLibraryScopedReset, registerRouteLeaveReset } from "../../../shell/libraryScope";
import { registerModalOverlay } from "../../../ui/overlay";

const secretDrafts: Record<string, string> = {};
/** Slot awaiting the user's confirmation to be cleared; stored values are write-only, so clearing cannot be undone. */
let confirmClearSlot: string | null = null;
let clearSubmitting = false;

export function isSecretClearConfirmOpen(): boolean {
  return confirmClearSlot !== null;
}

export function closeSecretClearConfirm(): void {
  if (clearSubmitting) return;
  confirmClearSlot = null;
}

export function resetSecretsSectionDrafts(): void {
  for (const key of Object.keys(secretDrafts)) {
    delete secretDrafts[key];
  }
  confirmClearSlot = null;
  clearSubmitting = false;
}

registerRouteLeaveReset("settings", resetSecretsSectionDrafts);
registerLibraryScopedReset(resetSecretsSectionDrafts);
registerModalOverlay("settings.secretClearConfirm", isSecretClearConfirmOpen);

export function renderSecretsSection(onRefresh?: () => void): TemplateResult {
  const st = settingsStore.get();
  const { m } = useMessages();

  return section({
    ariaLabel: m.settingsNavSecrets(),
    subtitle: m.settingsSecretsSub(),
    children: html`
      ${st.lastRotatedMcpToken
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`
              <div class="set-cluster">
                <strong>${m.settingsSecretRotatedBanner()}</strong>
                <span class="grow"></span>
                ${button({
                  label: m.copyBtn(),
                  size: "sm",
                  variant: "primary",
                  iconName: "copy",
                  onClick: async () => {
                    await copyToClipboard(st.lastRotatedMcpToken!);
                    showToast(m.filerefCopied());
                  },
                })}
              </div>
              <div class="mono set-token-value" data-allow-hash="true">${st.lastRotatedMcpToken}</div>
            `,
          })
        : nothing}

      ${card({
        padding: "none",
        divided: true,
        children:
          st.secrets.length === 0
            ? html`<div class="set-entry"><span class="muted set-desc">${m.settingsSecretsEmpty()}</span></div>`
            : st.secrets.map((slot) => {
                const isConfigured = slot.status === "configured";
                const needsReauth = slot.status === "reauth_required" || slot.status === "reauthRequired";
                return html`<div class="set-entry">
                  <div class="set-copy">
                    <div class="set-title mono">${slot.slot}</div>
                    <div class="set-desc">
                      ${needsReauth
                        ? badge({ label: m.settingsSecretReauth(), tone: "danger" })
                        : isConfigured
                          ? badge({ label: m.settingsSecretConfigured(), tone: "ok" })
                          : badge({ label: m.settingsSecretUnconfigured() })}
                    </div>
                  </div>
                  <div class="set-cluster set-secret-controls">
                    ${textInput({
                      type: "password",
                      size: "sm",
                      value: secretDrafts[slot.slot] ?? "",
                      placeholder: isConfigured ? m.settingsSecretPlaceholderOverwrite() : m.settingsSecretPlaceholderNew(),
                      ariaLabel: slot.slot,
                      onInput: (val) => {
                        secretDrafts[slot.slot] = val;
                        onRefresh?.();
                      },
                    })}
                    ${button({
                      label: m.settingsSaveBtn(),
                      size: "sm",
                      variant: "primary",
                      disabled: !(secretDrafts[slot.slot] ?? "").trim(),
                      onClick: async () => {
                        const val = secretDrafts[slot.slot] ?? "";
                        if (await setSecretValue(slot.slot, val)) {
                          secretDrafts[slot.slot] = "";
                          onRefresh?.();
                          showToast(m.settingsSecretSavedToast());
                        }
                      },
                    })}
                    ${slot.slot === "mcp_http_token"
                      ? button({
                          label: m.settingsRotateTokenBtn(),
                          size: "sm",
                          variant: "secondary",
                          onClick: () => void rotateSecretValue(slot.slot),
                        })
                      : nothing}
                    ${isConfigured
                      ? button({
                          label: m.settingsClearBtn(),
                          size: "sm",
                          variant: "danger",
                          onClick: () => {
                            confirmClearSlot = slot.slot;
                            onRefresh?.();
                          },
                        })
                      : nothing}
                  </div>
                </div>`;
              }),
      })}
      ${dialog({
        open: confirmClearSlot !== null,
        size: "sm",
        title: m.settingsSecretClearConfirmTitle(),
        closeLabel: m.dismissBtn(),
        onClose: () => {
          if (clearSubmitting) return;
          confirmClearSlot = null;
          onRefresh?.();
        },
        content: card({
          tone: "warn",
          padding: "sm",
          children: html`<div class="set-desc">${m.settingsSecretClearConfirmDesc(confirmClearSlot ?? "")}</div>`,
        }),
        footer: html`
          ${button({
            label: m.readerCancel(),
            variant: "secondary",
            disabled: clearSubmitting,
            onClick: () => {
              confirmClearSlot = null;
              onRefresh?.();
            },
          })}
          ${button({
            label: m.settingsClearBtn(),
            variant: "danger",
            loading: clearSubmitting,
            onClick: async () => {
              const target = confirmClearSlot;
              if (!target || clearSubmitting) return;
              clearSubmitting = true;
              onRefresh?.();
              try {
                await deleteSecretValue(target);
                confirmClearSlot = null;
              } finally {
                clearSubmitting = false;
                onRefresh?.();
              }
            },
          })}
        `,
      })}
    `,
  });
}

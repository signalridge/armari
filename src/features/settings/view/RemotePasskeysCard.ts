import { html, nothing, type TemplateResult } from "lit-html";
import { createPasskeyBootstrap, revokePasskey, settingsStore } from "../state/settings";
import { badge } from "../../../ui/badge";
import { button, textInput } from "../../../ui/controls";
import { card, section } from "../../../ui/section";
import { formatDateTime } from "../../../ui/format";
import { useMessages } from "../../../i18n/i18n";
import { remoteDraftStore } from "./remoteDraftStore";

export function renderRemotePasskeysCard(onRefresh: () => void): TemplateResult {
  const st = settingsStore.get();
  const draft = remoteDraftStore.get();
  const { m, locale } = useMessages();

  return section({
    title: m.remotePasskeySectionTitle(),
    actions: button({
      label: m.remoteBootstrapBtn(),
      size: "sm",
      variant: "secondary",
      iconName: "plus",
      onClick: () => {
        remoteDraftStore.update((d) => ({ ...d, showBootstrapForm: !d.showBootstrapForm }));
        onRefresh();
      },
    }),
    children: html`
      ${draft.showBootstrapForm
        ? card({
            padding: "md",
            children: html`<div class="set-form-line">
              <div class="grow">
                ${textInput({
                  size: "sm",
                  value: draft.bootstrapLabelDraft,
                  placeholder: m.remoteBootstrapLabelPlaceholder(),
                  ariaLabel: m.remoteBootstrapLabelPlaceholder(),
                  onInput: (v) =>
                    remoteDraftStore.update((d) => ({ ...d, bootstrapLabelDraft: v })),
                })}
              </div>
              <div class="set-num-box">
                ${textInput({
                  type: "number",
                  size: "sm",
                  value: draft.bootstrapTtlSecondsDraft,
                  placeholder: m.remoteTtlSecondsPlaceholder(),
                  ariaLabel: m.remoteTtlSecondsPlaceholder(),
                  onInput: (v) =>
                    remoteDraftStore.update((d) => ({ ...d, bootstrapTtlSecondsDraft: v })),
                })}
              </div>
              ${button({
                label: m.subscriptionsCreateBtn(),
                size: "sm",
                variant: "primary",
                onClick: async () => {
                  const cur = remoteDraftStore.get();
                  const ttlSeconds = Number.parseInt(cur.bootstrapTtlSecondsDraft, 10);
                  const ok = await createPasskeyBootstrap({
                    label: cur.bootstrapLabelDraft,
                    ttlSeconds: Number.isFinite(ttlSeconds) && ttlSeconds > 0 ? ttlSeconds : 900,
                  });
                  if (ok) {
                    remoteDraftStore.update((d) => ({
                      ...d,
                      bootstrapLabelDraft: "",
                      showBootstrapForm: false,
                    }));
                    onRefresh();
                  }
                },
              })}
            </div>`,
          })
        : nothing}

      ${card({
        padding: "none",
        divided: true,
        children:
          st.passkeys.length === 0
            ? html`<div class="set-entry"><span class="muted set-desc">${m.remotePasskeysEmpty()}</span></div>`
            : st.passkeys.map((pk) => {
                const revoked = Boolean(pk.revokedAt);
                return html`<div class="set-entry">
                  <div class="set-copy">
                    <div class="set-cluster">
                      <span class="set-title" data-allow-hash="true">${pk.label || pk.credentialId.slice(0, 16)}</span>
                      ${revoked
                        ? badge({ label: m.settingsApprovalRevoked(), tone: "danger" })
                        : badge({ label: m.remoteActiveBadge(), tone: "ok" })}
                    </div>
                    <div class="set-desc mono" data-allow-hash="true">
                      ${pk.credentialId.slice(0, 24)} · ${formatDateTime(pk.createdAt, locale)}
                      ${pk.lastUsedAt ? ` · ${m.remoteLastUsedLabel(formatDateTime(pk.lastUsedAt, locale))}` : ""}
                    </div>
                  </div>
                  ${!revoked
                    ? button({
                        label: m.settingsRevokeBtn(),
                        size: "sm",
                        variant: "danger",
                        onClick: () => void revokePasskey(pk.id),
                      })
                    : nothing}
                </div>`;
              }),
      })}
    `,
  });
}

import { html, nothing, type TemplateResult } from "lit-html";
import { findActiveApproval, grantApproval } from "../../settings/state";
import { badge, type BadgeTone } from "../../../ui/badge";
import { button, textInput } from "../../../ui/controls";
import type { Messages } from "../../../locales";
import {
  ALPHAXIV_HELP_URL,
  alphaXivSource,
  cancelAlphaXivConnect,
  connectAlphaXiv,
  disconnectAlphaXiv,
  removeAlphaXivApiKey,
  saveAlphaXivApiKey,
  setAlphaXivKeyDraft,
  setAlphaXivKeyFormOpen,
  type DiscoverState,
} from "../state/discover";

/**
 * The alphaXiv account row of Discover: connection state, Connect or
 * Disconnect, the API key alternative and the quota note. It renders nothing
 * when the backend does not list alphaXiv.
 */
export function renderAlphaXivAccount(st: DiscoverState, m: Messages): TemplateResult | typeof nothing {
  const src = alphaXivSource(st.sources);
  if (!src) return nothing;
  const ui = st.alphaxiv;
  const auth = src.auth ?? "not_connected";
  const viaKey = src.authMethod === "api_key";
  const origin = src.endpointOrigin ?? "";
  const approved = !origin || Boolean(findActiveApproval("discover", origin));

  let statusLabel = m.discoverAlphaxivNotConnected();
  let tone: BadgeTone = "default";
  if (auth === "connected") {
    statusLabel = viaKey ? m.discoverAlphaxivConnectedKey() : m.discoverAlphaxivConnected();
    tone = "ok";
  } else if (auth === "expired") {
    statusLabel = m.discoverAlphaxivReconnect();
    tone = "warn";
  }
  const disconnected = auth !== "connected";
  const canConnect = Boolean(src.canConnect);

  return html`<div class="ws-bar disc-account" data-testid="alphaxiv-account">
    <div class="ws-inline">
      <span class="ws-label">${m.discoverAlphaxivLabel()}</span>
      ${badge({ label: statusLabel, tone, dot: true })}
      ${ui.connecting
        ? html`<span class="ws-note">${m.discoverAlphaxivWaiting()}</span>
            ${ui.authUrl
              ? html`<a class="disc-account-link" href=${ui.authUrl} target="_blank" rel="noopener noreferrer"
                  >${m.discoverAlphaxivOpenLink()}</a
                >`
              : nothing}
            ${button({
              label: m.discoverAlphaxivCancelBtn(),
              size: "xs",
              variant: "ghost",
              onClick: () => void cancelAlphaXivConnect(),
            })}`
        : html`${disconnected && canConnect
            ? approved
              ? button({
                  label: auth === "expired" ? m.discoverAlphaxivReconnectBtn() : m.discoverAlphaxivConnectBtn(),
                  size: "xs",
                  variant: "primary",
                  onClick: () => void connectAlphaXiv(),
                })
              : html`<span class="ws-inline-nowrap">
                  ${button({
                    label: m.discoverAlphaxivApproveBtn("alphaXiv"),
                    size: "xs",
                    variant: "secondary",
                    onClick: () => void grantApproval("discover", origin),
                  })}
                  <code class="ws-origin ui-truncate ui-truncate-1" title=${origin}>${origin}</code>
                </span>`
            : nothing}
          ${disconnected && !canConnect ? html`<span class="ws-note">${m.discoverAlphaxivReadOnlyHint()}</span>` : nothing}
          ${src.hasOauth || (auth !== "none" && src.authMethod === "oauth")
            ? button({
                label: src.hasApiKey ? m.discoverAlphaxivDisconnectOauthBtn() : m.discoverAlphaxivDisconnectBtn(),
                size: "xs",
                variant: "ghost",
                disabled: ui.disconnecting,
                onClick: () => void disconnectAlphaXiv(),
              })
            : nothing}
          ${viaKey
            ? button({
                label: m.discoverAlphaxivKeyRemove(),
                size: "xs",
                variant: "ghost",
                disabled: ui.keyBusy,
                onClick: () => void removeAlphaXivApiKey(),
              })
            : button({
                label: m.discoverAlphaxivUseKey(),
                size: "xs",
                variant: "ghost",
                ariaExpanded: ui.keyFormOpen,
                onClick: () => setAlphaXivKeyFormOpen(!ui.keyFormOpen),
              })}`}
      <span class="grow"></span>
      ${src.quotaNote ? html`<span class="ws-note">${m.discoverAlphaxivQuotaNote()}</span>` : nothing}
    </div>
    ${ui.keyFormOpen && !viaKey
      ? html`<div class="ws-inline disc-account-key">
          <div class="disc-key-input">
            ${textInput({
              size: "sm",
              type: "password",
              value: ui.keyDraft,
              placeholder: m.discoverAlphaxivKeyPlaceholder(),
              ariaLabel: m.discoverAlphaxivKeyPlaceholder(),
              onInput: (val) => setAlphaXivKeyDraft(val),
              onKeyDown: (e) => {
                if (e.key === "Enter") {
                  e.preventDefault();
                  void saveAlphaXivApiKey();
                }
              },
            })}
          </div>
          ${button({
            label: m.discoverAlphaxivKeySave(),
            size: "sm",
            variant: "primary",
            disabled: ui.keyBusy || !ui.keyDraft.trim(),
            onClick: () => void saveAlphaXivApiKey(),
          })}
          <a class="disc-account-link" href=${ALPHAXIV_HELP_URL} target="_blank" rel="noopener noreferrer"
            >${m.discoverAlphaxivKeyHelp()}</a
          >
        </div>`
      : nothing}
  </div>`;
}

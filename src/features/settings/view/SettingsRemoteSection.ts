import { html, nothing, type TemplateResult } from "lit-html";
import { showToast } from "../../../shell/app";
import {
  clearRotatedMcpToken,
  loadRemoteAuth,
  settingsStore,
} from "../state/settings";
import { button, iconButton } from "../../../ui/controls";
import { icon } from "../../../ui/icons";
import { card } from "../../../ui/section";
import { formatDateTime } from "../../../ui/format";
import { useMessages } from "../../../i18n/i18n";
import { copyToClipboard } from "../../../ui/platform";
import { registerLibraryScopedReset, registerRouteLeaveReset } from "../../../shell/libraryScope";
import { remoteDraftStore } from "./remoteDraftStore";
import { renderRemoteListenerCard } from "./RemoteListenerCard";
import { renderRemoteTokensCard } from "./RemoteTokensCard";
import { renderRemoteOAuthCard } from "./RemoteOAuthCard";
import { renderRemotePasskeysCard } from "./RemotePasskeysCard";
import { renderRemoteAuditCard } from "./RemoteAuditCard";

export function resetRemoteSectionDrafts(): void {
  remoteDraftStore.reset();
}

registerRouteLeaveReset("settings", resetRemoteSectionDrafts);
registerLibraryScopedReset(resetRemoteSectionDrafts);

export function renderRemoteSection(onRefresh: () => void): TemplateResult {
  const st = settingsStore.get();
  const { m, locale } = useMessages();
  const showRemoteBanner = (st.remoteUnavailable || st.remoteError) && !(st.unavailable || st.error);

  return html`
    ${st.remoteLocalOnly && !st.localOnly
      ? card({
          tone: "subtle",
          padding: "sm",
          children: html`<div class="set-cluster set-desc">
            ${icon("shield", 14)}
            <span>${m.localOnlyWebNotice()}</span>
          </div>`,
        })
      : nothing}

    ${showRemoteBanner
      ? html`<div class="daemon-strip">
          ${icon("server-off", 14)}
          <span class="grow ellipsis">${st.remoteError || m.serviceTemporarilyUnavailable()}</span>
          ${button({
            label: m.retryBtn(),
            size: "sm",
            variant: "secondary",
            onClick: () => void loadRemoteAuth(),
          })}
        </div>`
      : nothing}

    ${st.lastCreatedPatPlaintext
      ? card({
          tone: "warn",
          padding: "sm",
          children: html`
            <div class="set-cluster">
              <strong>${m.remotePatOnceBanner()}</strong>
              <span class="grow"></span>
              ${button({
                label: m.copyBtn(),
                size: "sm",
                variant: "primary",
                iconName: "copy",
                onClick: async () => {
                  await copyToClipboard(st.lastCreatedPatPlaintext!);
                  showToast(m.filerefCopied());
                },
              })}
              ${iconButton({
                iconName: "x",
                ariaLabel: m.dismissBtn(),
                onClick: () => clearRotatedMcpToken(),
              })}
            </div>
            <div class="mono set-token-value" data-allow-hash="true">${st.lastCreatedPatPlaintext}</div>
          `,
        })
      : nothing}

    ${st.lastCreatedOAuthSecret
      ? card({
          tone: "warn",
          padding: "sm",
          children: html`
            <div class="set-cluster">
              <strong>${m.remoteOAuthClientSecretOnceBanner()}</strong>
              <span class="grow"></span>
              ${button({
                label: m.copyBtn(),
                size: "sm",
                variant: "primary",
                iconName: "copy",
                onClick: async () => {
                  await copyToClipboard(st.lastCreatedOAuthSecret!.secret);
                  showToast(m.filerefCopied());
                },
              })}
              ${iconButton({
                iconName: "x",
                ariaLabel: m.dismissBtn(),
                onClick: () => clearRotatedMcpToken(),
              })}
            </div>
            <div class="set-desc">
              ${st.lastCreatedOAuthSecret.name
                ? `${st.lastCreatedOAuthSecret.name} · `
                : ""}<span class="mono" data-allow-hash="true">${st.lastCreatedOAuthSecret.clientId}</span>
            </div>
            <div class="mono set-token-value" data-allow-hash="true">${st.lastCreatedOAuthSecret.secret}</div>
          `,
        })
      : nothing}

    ${st.lastBootstrapLink
      ? (() => {
          const rawPub = st.configItems["remote.public_url"];
          const pubBase = typeof rawPub === "string" ? rawPub.trim().replace(/\/+$/, "") : "";
          const bootstrapDisplay = st.lastBootstrapLink.path
            ? `${pubBase}${st.lastBootstrapLink.path}`
            : st.lastBootstrapLink.token;
          return card({
            tone: "warn",
            padding: "sm",
            children: html`
              <div class="set-cluster">
                <strong>${m.remoteBootstrapOnceBanner()}</strong>
                <span class="grow"></span>
                ${button({
                  label: m.copyBtn(),
                  size: "sm",
                  variant: "primary",
                  iconName: "copy",
                  onClick: async () => {
                    await copyToClipboard(bootstrapDisplay);
                    showToast(m.filerefCopied());
                  },
                })}
                ${iconButton({
                  iconName: "x",
                  ariaLabel: m.dismissBtn(),
                  onClick: () => clearRotatedMcpToken(),
                })}
              </div>
              <div class="mono set-token-value" data-allow-hash="true">${bootstrapDisplay}</div>
              <div class="set-desc">${m.remoteExpiresLabel(formatDateTime(st.lastBootstrapLink.expiresAt, locale))}</div>
            `,
          });
        })()
      : nothing}

    ${renderRemoteListenerCard(onRefresh)}
    ${renderRemoteTokensCard(onRefresh)}
    ${renderRemoteOAuthCard(onRefresh)}
    ${renderRemotePasskeysCard(onRefresh)}
    ${renderRemoteAuditCard()}
  `;
}

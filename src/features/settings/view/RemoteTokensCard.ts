import { html, nothing, type TemplateResult } from "lit-html";
import { appStore } from "../../../shell/app";
import {
  createPat,
  issueDerivedToken,
  loadRemoteAuth,
  revokeRemoteToken,
  setIncludeRevokedAuth,
  settingsStore,
} from "../state/settings";
import { badge, tag } from "../../../ui/badge";
import { button, textInput, toggle } from "../../../ui/controls";
import { card, section } from "../../../ui/section";
import { formatDateTime } from "../../../ui/format";
import { formatLibraryDisplayName, useMessages } from "../../../i18n/i18n";
import { AVAILABLE_REMOTE_SCOPES, remoteDraftStore } from "./remoteDraftStore";

export function renderRemoteTokensCard(onRefresh: () => void): TemplateResult {
  const app = appStore.get();
  const st = settingsStore.get();
  const draft = remoteDraftStore.get();
  const { m, locale } = useMessages();
  const now = Date.now();
  const pats = st.tokens.filter((t) => t.kind === "pat");

  return section({
    title: m.remotePatSectionTitle(),
    subtitle: m.remoteAccessSub(),
    actions: html`<div class="set-cluster set-cluster-wrap">
      ${toggle({
        checked: st.includeRevokedAuth,
        label: m.remoteIncludeRevoked(),
        ariaLabel: m.remoteIncludeRevoked(),
        onToggle: (next) => setIncludeRevokedAuth(next),
      })}
      ${button({
        label: m.subscriptionsRefreshOne(),
        size: "sm",
        variant: "secondary",
        iconName: "refresh-cw",
        disabled: st.remoteLoading,
        onClick: () => void loadRemoteAuth(),
      })}
      ${button({
        label: m.remoteCreatePatBtn(),
        size: "sm",
        variant: "secondary",
        iconName: "plus",
        onClick: () => {
          remoteDraftStore.update((d) => ({ ...d, showCreatePatForm: !d.showCreatePatForm }));
          onRefresh();
        },
      })}
    </div>`,
    children: html`
      ${draft.showCreatePatForm
        ? card({
            padding: "md",
            children: html`<div class="set-col">
              <div class="set-form-line">
                <div class="grow">
                  ${textInput({
                    size: "sm",
                    value: draft.patLabelDraft,
                    placeholder: m.remoteTokenLabelPlaceholder(),
                    ariaLabel: m.remoteTokenLabelPlaceholder(),
                    onInput: (v) => remoteDraftStore.update((d) => ({ ...d, patLabelDraft: v })),
                  })}
                </div>
                <div class="set-num-box">
                  ${textInput({
                    type: "number",
                    size: "sm",
                    value: draft.patTtlDaysDraft,
                    placeholder: m.remoteTtlDaysPlaceholder(),
                    ariaLabel: m.remoteTtlDaysPlaceholder(),
                    onInput: (v) => remoteDraftStore.update((d) => ({ ...d, patTtlDaysDraft: v })),
                  })}
                </div>
              </div>
              <div class="set-cluster set-cluster-wrap">
                <span class="set-desc">${m.remoteScopesLabel()}</span>
                ${AVAILABLE_REMOTE_SCOPES.map((sc) => {
                  const checked = draft.patScopesDraft.includes(sc);
                  return tag({
                    label: sc,
                    selected: checked,
                    onClick: () => {
                      remoteDraftStore.update((d) => ({
                        ...d,
                        patScopesDraft: checked
                          ? d.patScopesDraft.filter((x) => x !== sc)
                          : Array.from(new Set([...d.patScopesDraft, sc])),
                      }));
                      onRefresh();
                    },
                  });
                })}
              </div>
              ${textInput({
                size: "sm",
                value: draft.patAllowlistDraft,
                placeholder: m.remoteToolAllowlistPlaceholder(),
                ariaLabel: m.remoteToolAllowlistPlaceholder(),
                onInput: (v) => remoteDraftStore.update((d) => ({ ...d, patAllowlistDraft: v })),
              })}
              <div class="set-cluster set-cluster-end">
                ${button({
                  label: m.subscriptionsCancelBtn(),
                  size: "sm",
                  variant: "ghost",
                  onClick: () => {
                    remoteDraftStore.update((d) => ({ ...d, showCreatePatForm: false }));
                    onRefresh();
                  },
                })}
                ${button({
                  label: m.remoteCreatePatBtn(),
                  size: "sm",
                  variant: "primary",
                  disabled: draft.patScopesDraft.length === 0,
                  onClick: async () => {
                    const cur = remoteDraftStore.get();
                    const ttlDays = Number.parseInt(cur.patTtlDaysDraft, 10);
                    const allowlist = cur.patAllowlistDraft
                      .split(",")
                      .map((s) => s.trim())
                      .filter(Boolean);
                    const ok = await createPat({
                      libraryId: app.libraryId || undefined,
                      label: cur.patLabelDraft,
                      scopes: cur.patScopesDraft,
                      toolAllowlist: allowlist.length > 0 ? allowlist : undefined,
                      ttlDays: Number.isFinite(ttlDays) && ttlDays > 0 ? ttlDays : 90,
                    });
                    if (ok) {
                      remoteDraftStore.update((d) => ({
                        ...d,
                        patLabelDraft: "",
                        patAllowlistDraft: "",
                        showCreatePatForm: false,
                      }));
                      onRefresh();
                    }
                  },
                })}
              </div>
            </div>`,
          })
        : nothing}

      ${card({
        padding: "none",
        divided: true,
        children:
          pats.length === 0
            ? html`<div class="set-entry"><span class="muted set-desc">${m.remotePatEmpty()}</span></div>`
            : pats.map((tok) => {
                const isRevoked = Boolean(tok.revokedAt);
                const isExpired = !isRevoked && tok.expiresAt <= now;
                const isDerived = Boolean(tok.parentId);
                const isDeriving = draft.deriveParentId === tok.id;
                return html`<div class="set-entry set-entry-stack">
                  <div class="set-cluster set-cluster-wrap">
                    <strong class="set-title" data-allow-hash="true">${tok.label || tok.id.slice(0, 12)}</strong>
                    <span class="muted set-desc">${formatLibraryDisplayName(tok.libraryId, m)}</span>
                    ${isDerived ? badge({ label: m.remoteDerivedBadge(), tone: "agent" }) : nothing}
                    ${isRevoked
                      ? badge({ label: m.settingsApprovalRevoked(), tone: "danger" })
                      : isExpired
                        ? badge({ label: m.remoteExpiredBadge(), tone: "warn" })
                        : badge({ label: m.remoteActiveBadge(), tone: "ok" })}
                    <span class="grow"></span>
                    ${!isRevoked && !isExpired && !isDerived
                      ? button({
                          label: m.remoteDeriveShortBtn(),
                          size: "sm",
                          variant: "secondary",
                          onClick: () => {
                            remoteDraftStore.update((d) =>
                              isDeriving
                                ? { ...d, deriveParentId: null }
                                : {
                                    ...d,
                                    deriveParentId: tok.id,
                                    deriveLabelDraft: "",
                                    deriveTtlSecondsDraft: "3600",
                                  },
                            );
                            onRefresh();
                          },
                        })
                      : nothing}
                    ${!isRevoked
                      ? button({
                          label: m.settingsRevokeBtn(),
                          size: "sm",
                          variant: "danger",
                          onClick: () => void revokeRemoteToken({ tokenId: tok.id }),
                        })
                      : nothing}
                  </div>
                  <div class="set-cluster set-cluster-wrap">
                    ${(tok.scopes ?? []).map((sc) => badge({ label: sc, tone: "accent" }))}
                    ${(tok.toolAllowlist ?? []).length > 0
                      ? badge({ label: m.remoteToolAllowlistCount(tok.toolAllowlist.length) })
                      : nothing}
                    <span class="set-desc">
                      ${m.remoteExpiresLabel(formatDateTime(tok.expiresAt, locale))}
                    </span>
                  </div>
                  ${isDeriving
                    ? html`<div class="set-derive-box">
                        <div class="set-form-line">
                          <div class="grow">
                            ${textInput({
                              size: "sm",
                              value: draft.deriveLabelDraft,
                              placeholder: m.remoteTokenLabelPlaceholder(),
                              ariaLabel: m.remoteTokenLabelPlaceholder(),
                              onInput: (v) =>
                                remoteDraftStore.update((d) => ({ ...d, deriveLabelDraft: v })),
                            })}
                          </div>
                          <div class="set-num-box">
                            ${textInput({
                              type: "number",
                              size: "sm",
                              value: draft.deriveTtlSecondsDraft,
                              placeholder: m.remoteTtlSecondsPlaceholder(),
                              ariaLabel: m.remoteTtlSecondsPlaceholder(),
                              onInput: (v) =>
                                remoteDraftStore.update((d) => ({ ...d, deriveTtlSecondsDraft: v })),
                            })}
                          </div>
                          ${button({
                            label: m.remoteIssueDerivedBtn(),
                            size: "sm",
                            variant: "primary",
                            onClick: async () => {
                              const cur = remoteDraftStore.get();
                              const ttlSeconds = Number.parseInt(cur.deriveTtlSecondsDraft, 10);
                              if (!Number.isFinite(ttlSeconds) || ttlSeconds <= 0) return;
                              const ok = await issueDerivedToken({
                                parentTokenId: tok.id,
                                label: cur.deriveLabelDraft,
                                ttlSeconds,
                              });
                              if (ok) {
                                remoteDraftStore.update((d) => ({
                                  ...d,
                                  deriveParentId: null,
                                  deriveLabelDraft: "",
                                }));
                                onRefresh();
                              }
                            },
                          })}
                        </div>
                      </div>`
                    : nothing}
                </div>`;
              }),
      })}
    `,
  });
}

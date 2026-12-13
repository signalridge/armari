import { html, nothing, type TemplateResult } from "lit-html";
import {
  createOAuthClient,
  revokeOAuthClient,
  revokeRemoteToken,
  settingsStore,
} from "../state/settings";
import { badge, tag } from "../../../ui/badge";
import { button, segmentedControl, textarea, textInput } from "../../../ui/controls";
import { card, section } from "../../../ui/section";
import { formatDateTime } from "../../../ui/format";
import {
  formatLibraryDisplayName,
  formatOAuthAuthMethodLabel,
  useMessages,
} from "../../../i18n/i18n";
import { AVAILABLE_REMOTE_SCOPES, remoteDraftStore } from "./remoteDraftStore";

export function renderRemoteOAuthCard(onRefresh: () => void): TemplateResult {
  const st = settingsStore.get();
  const draft = remoteDraftStore.get();
  const { m, locale } = useMessages();
  const now = Date.now();

  const oauthTokens = st.tokens.filter(
    (t) => t.kind === "oauth_access" || t.kind === "oauth_refresh",
  );
  const oauthGroups = new Map<
    string,
    {
      familyKey: string;
      tokenId: string;
      familyId?: string;
      clientId: string;
      libraryId: string;
      resource?: string;
      scopes: string[];
      createdAt: number;
      expiresAt: number;
      revokedAt?: number | null;
      tokenCount: number;
    }
  >();
  for (const tok of oauthTokens) {
    const key = tok.familyId || tok.clientId || tok.id;
    const existing = oauthGroups.get(key);
    if (!existing) {
      oauthGroups.set(key, {
        familyKey: key,
        tokenId: tok.id,
        familyId: tok.familyId,
        clientId: tok.clientId || key,
        libraryId: tok.libraryId,
        resource: tok.resource,
        scopes: [...(tok.scopes ?? [])],
        createdAt: tok.createdAt,
        expiresAt: tok.expiresAt,
        revokedAt: tok.revokedAt,
        tokenCount: 1,
      });
    } else {
      existing.tokenCount += 1;
      existing.expiresAt = Math.max(existing.expiresAt, tok.expiresAt);
      if (!tok.revokedAt) {
        existing.revokedAt = null;
        existing.tokenId = tok.id;
      }
    }
  }
  const oauthGrants = Array.from(oauthGroups.values());

  return section({
    title: m.remoteOAuthSectionTitle(),
    subtitle: m.remoteOAuthSub(),
    actions: button({
      label: m.remoteOAuthClientCreateBtn(),
      size: "sm",
      variant: "secondary",
      iconName: "plus",
      onClick: () => {
        remoteDraftStore.update((d) => ({
          ...d,
          showCreateOAuthClientForm: !d.showCreateOAuthClientForm,
        }));
        onRefresh();
      },
    }),
    children: html`
      ${draft.showCreateOAuthClientForm
        ? card({
            padding: "md",
            children: html`<div class="set-col">
              <div class="set-form-line">
                <div class="grow">
                  ${textInput({
                    size: "sm",
                    value: draft.oauthClientNameDraft,
                    placeholder: m.remoteOAuthClientNamePlaceholder(),
                    ariaLabel: m.remoteOAuthClientNamePlaceholder(),
                    onInput: (v) =>
                      remoteDraftStore.update((d) => ({ ...d, oauthClientNameDraft: v })),
                  })}
                </div>
                <div class="grow">
                  ${textInput({
                    size: "sm",
                    value: draft.oauthClientIdDraft,
                    placeholder: m.remoteOAuthClientIdPlaceholder(),
                    ariaLabel: m.remoteOAuthClientIdPlaceholder(),
                    onInput: (v) =>
                      remoteDraftStore.update((d) => ({ ...d, oauthClientIdDraft: v })),
                  })}
                </div>
              </div>
              ${textarea({
                rows: 2,
                value: draft.oauthRedirectUrisDraft,
                placeholder: m.remoteOAuthRedirectUrisPlaceholder(),
                ariaLabel: m.remoteOAuthRedirectUrisPlaceholder(),
                onInput: (val) =>
                  remoteDraftStore.update((d) => ({ ...d, oauthRedirectUrisDraft: val })),
              })}
              <div class="set-cluster set-cluster-wrap">
                ${segmentedControl<"public" | "confidential">({
                  ariaLabel: m.remoteOAuthSectionTitle(),
                  size: "sm",
                  value: draft.oauthClientConfidentialDraft ? "confidential" : "public",
                  options: [
                    { value: "public", label: m.remoteOAuthClientTypePublic() },
                    { value: "confidential", label: m.remoteOAuthClientTypeConfidential() },
                  ],
                  onChange: (v) => {
                    remoteDraftStore.update((d) => ({
                      ...d,
                      oauthClientConfidentialDraft: v === "confidential",
                    }));
                    onRefresh();
                  },
                })}
              </div>
              <div class="set-cluster set-cluster-wrap">
                <span class="set-desc">${m.remoteScopesLabel()}</span>
                ${AVAILABLE_REMOTE_SCOPES.map((sc) => {
                  const checked = draft.oauthClientScopesDraft.includes(sc);
                  return tag({
                    label: sc,
                    selected: checked,
                    onClick: () => {
                      remoteDraftStore.update((d) => ({
                        ...d,
                        oauthClientScopesDraft: checked
                          ? d.oauthClientScopesDraft.filter((x) => x !== sc)
                          : Array.from(new Set([...d.oauthClientScopesDraft, sc])),
                      }));
                      onRefresh();
                    },
                  });
                })}
              </div>
              <div class="set-cluster set-cluster-end">
                ${button({
                  label: m.subscriptionsCancelBtn(),
                  size: "sm",
                  variant: "ghost",
                  onClick: () => {
                    remoteDraftStore.update((d) => ({ ...d, showCreateOAuthClientForm: false }));
                    onRefresh();
                  },
                })}
                ${button({
                  label: m.remoteOAuthClientCreateBtn(),
                  size: "sm",
                  variant: "primary",
                  disabled: draft.oauthClientScopesDraft.length === 0,
                  onClick: async () => {
                    const cur = remoteDraftStore.get();
                    const redirectUris = cur.oauthRedirectUrisDraft
                      .split(/[\n,]+/)
                      .map((s) => s.trim())
                      .filter(Boolean);
                    if (!cur.oauthClientNameDraft.trim() || redirectUris.length === 0) return;
                    const ok = await createOAuthClient({
                      clientId: cur.oauthClientIdDraft,
                      name: cur.oauthClientNameDraft,
                      redirectUris,
                      confidential: cur.oauthClientConfidentialDraft,
                      scopes: cur.oauthClientScopesDraft,
                    });
                    if (ok) {
                      remoteDraftStore.update((d) => ({
                        ...d,
                        oauthClientNameDraft: "",
                        oauthClientIdDraft: "",
                        oauthRedirectUrisDraft: "",
                        oauthClientConfidentialDraft: false,
                        showCreateOAuthClientForm: false,
                      }));
                      onRefresh();
                    }
                  },
                })}
              </div>
            </div>`,
          })
        : nothing}

      <div class="set-subhead">${m.remoteOAuthClientRegisteredTitle()}</div>
      ${card({
        padding: "none",
        divided: true,
        children:
          st.oauthClients.length === 0
            ? html`<div class="set-entry"><span class="muted set-desc">${m.remoteOAuthClientRegisteredEmpty()}</span></div>`
            : st.oauthClients.map((client) => {
                const isRevoked = Boolean(client.revokedAt);
                const kindLabel =
                  client.kind === "cimd"
                    ? m.remoteOAuthKindCIMD()
                    : client.kind === "dcr"
                      ? m.remoteOAuthKindDCR()
                      : m.remoteOAuthKindPreregistered();
                return html`<div class="set-entry">
                  <div class="set-copy">
                    <div class="set-cluster set-cluster-wrap">
                      <strong class="set-title">${client.name || client.clientId}</strong>
                      <span class="mono muted set-desc" data-allow-hash="true">${client.clientId}</span>
                      ${badge({ label: kindLabel })}
                      ${badge({ label: formatOAuthAuthMethodLabel(client.tokenEndpointAuthMethod, m) })}
                      ${isRevoked
                        ? badge({ label: m.settingsApprovalRevoked(), tone: "danger" })
                        : badge({ label: m.remoteActiveBadge(), tone: "ok" })}
                    </div>
                    <div class="set-cluster set-cluster-wrap">
                      ${(client.scopes ?? []).map((sc) => badge({ label: sc, tone: "accent" }))}
                      <span class="set-desc mono">${(client.redirectUris ?? []).join(", ")}</span>
                    </div>
                  </div>
                  ${!isRevoked
                    ? button({
                        label: m.settingsRevokeBtn(),
                        size: "sm",
                        variant: "danger",
                        onClick: () => void revokeOAuthClient(client.clientId),
                      })
                    : nothing}
                </div>`;
              }),
      })}

      <div class="set-subhead">${m.remoteOAuthGrantsTitle()}</div>
      ${card({
        padding: "none",
        divided: true,
        children:
          oauthGrants.length === 0
            ? html`<div class="set-entry"><span class="muted set-desc">${m.remoteOAuthEmpty()}</span></div>`
            : oauthGrants.map((oc) => {
                const isRevoked = Boolean(oc.revokedAt);
                const isExpired = !isRevoked && oc.expiresAt <= now;
                return html`<div class="set-entry">
                  <div class="set-copy">
                    <div class="set-cluster set-cluster-wrap">
                      <strong class="set-title mono ui-truncate ui-truncate-1" title=${oc.clientId} data-allow-hash="true">
                        ${oc.clientId}
                      </strong>
                      ${isRevoked
                        ? badge({ label: m.settingsApprovalRevoked(), tone: "danger" })
                        : isExpired
                          ? badge({ label: m.remoteExpiredBadge(), tone: "warn" })
                          : badge({ label: m.remoteActiveBadge(), tone: "ok" })}
                    </div>
                    <div class="set-cluster set-cluster-wrap">
                      ${oc.scopes.map((sc) => badge({ label: sc, tone: "accent" }))}
                      <span class="set-desc">
                        ${formatLibraryDisplayName(oc.libraryId, m)}${oc.resource ? ` · ${oc.resource}` : ""} · ${m.remoteExpiresLabel(formatDateTime(oc.expiresAt, locale))}
                      </span>
                    </div>
                  </div>
                  ${!isRevoked && (oc.familyId || oc.tokenId)
                    ? button({
                        label: m.settingsRevokeBtn(),
                        size: "sm",
                        variant: "danger",
                        onClick: () =>
                          void revokeRemoteToken(
                            oc.familyId ? { familyId: oc.familyId } : { tokenId: oc.tokenId },
                          ),
                      })
                    : nothing}
                </div>`;
              }),
      })}
    `,
  });
}

import { html, nothing, type TemplateResult } from "lit-html";
import { useMessages } from "../../../i18n/i18n";
import { libraryNameById } from "../../../shell/libraries";
import { registerLibraryScopedReset, registerRouteLeaveReset } from "../../../shell/libraryScope";
import { badge } from "../../../ui/badge";
import { button, textInput } from "../../../ui/controls";
import { card, section } from "../../../ui/section";
import { select } from "../../../ui/select";
import { APPROVAL_PURPOSES, type ApprovalPurpose } from "../approvalPurposes";
import { approvalUrlProblem, type ApprovalUrlProblem } from "../approvalUrl";
import { currentApprovals } from "../approvalRows";
import { denyApproval, grantApproval, revokeApproval, settingsStore } from "../state/settings";

type Msgs = ReturnType<typeof useMessages>["m"];

let purposeDraft: ApprovalPurpose = "discover";
let urlDraft = "";
let urlProblem: ApprovalUrlProblem | null = null;

export function resetApprovalsSectionDrafts(): void {
  purposeDraft = "discover";
  urlDraft = "";
  urlProblem = null;
}

registerRouteLeaveReset("settings", resetApprovalsSectionDrafts);
registerLibraryScopedReset(resetApprovalsSectionDrafts);

/** Display name of an approval purpose; unknown values (older records) are shown as stored. */
export function approvalPurposeLabel(purpose: string, m: Msgs): string {
  switch (purpose) {
    case "metadata":
      return m.settingsApprovalPurposeMetadata();
    case "oa_pdf":
      return m.settingsApprovalPurposeOaPdf();
    case "discover":
      return m.workspaceDiscover();
    case "feed":
      return m.subscriptionsRssKind();
    case "graph":
      return m.workspaceGraph();
    case "site_scrape":
      return m.settingsFlowSiteScrapeTitle();
    case "parse":
      return m.serviceKindParser();
    case "embed":
      return m.settingsEmbeddingTitle();
    case "rerank":
      return m.settingsRerankTitle();
    case "llm":
      return m.settingsLlmTitle();
    case "sync":
      return m.settingsFlowRemoteSyncTitle();
    default:
      return purpose;
  }
}

/**
 * Settings > Privacy > External Service Approvals: every recorded approval for every purpose,
 * revoked ones included (so a revocation made from the CLI is visible), with revoke / approve
 * again per (purpose, origin) and a Deny action that records a revoked entry even for an origin
 * that was never approved, such as a built-in metadata source.
 */
export function renderApprovalsSection(onRefresh?: () => void): TemplateResult {
  const { m } = useMessages();
  const rows = currentApprovals(settingsStore.get().approvals);
  const submit = async (act: typeof grantApproval): Promise<void> => {
    const target = urlDraft.trim();
    urlProblem = approvalUrlProblem(target);
    if (urlProblem) {
      onRefresh?.();
      return;
    }
    if (await act(purposeDraft, target)) {
      urlDraft = "";
      onRefresh?.();
    }
  };
  return section({
    title: m.settingsApprovalsTitle(),
    subtitle: m.settingsApprovalsSub(),
    children: card({
      padding: "none",
      divided: true,
      children: html`
        <div class="set-entry">
          <div class="set-form-line grow" data-testid="approvals-form">
            ${select({
              size: "sm",
              ariaLabel: m.settingsApprovalsTitle(),
              value: purposeDraft,
              options: APPROVAL_PURPOSES.map((p) => ({ value: p, label: approvalPurposeLabel(p, m) })),
              onChange: (next) => {
                purposeDraft = next as ApprovalPurpose;
                onRefresh?.();
              },
            })}
            <div class="grow">
              ${textInput({
                size: "sm",
                value: urlDraft,
                placeholder: "https://export.arxiv.org",
                ariaLabel: m.settingsApprovalsTitle(),
                error: urlProblem ? "1" : undefined,
                onInput: (v) => {
                  urlDraft = v;
                  if (urlProblem) {
                    urlProblem = null;
                    onRefresh?.();
                  }
                },
              })}
            </div>
            ${button({
              label: m.graphApproveBtn(),
              size: "sm",
              variant: "secondary",
              onClick: () => void submit(grantApproval),
            })}
            ${button({
              label: m.settingsDenyBtn(),
              size: "sm",
              variant: "secondary",
              onClick: () => void submit(denyApproval),
            })}
          </div>
          ${urlProblem
            ? html`<div class="set-input-error" role="alert">${urlProblem === "credentials"
                ? m.settingsApprovalsUrlCredentials()
                : m.settingsApprovalsUrlInvalid()}</div>`
            : nothing}
        </div>
        ${rows.length === 0
          ? html`<div class="set-entry"><span class="muted set-desc">${m.settingsApprovalsEmpty()}</span></div>`
          : rows.map((a) => {
              const label = approvalPurposeLabel(a.purpose, m);
              const lib = libraryNameById(a.libraryId, m);
              return html`<div class="set-appr-grid">
                <strong class="ui-truncate ui-truncate-1" title=${label}>${label}</strong>
                <span class="mono ui-truncate ui-truncate-1" title=${a.normalizedOrigin}>${a.normalizedOrigin}</span>
                <span class="sec-ink ui-truncate ui-truncate-1" title=${lib}>${lib}</span>
                ${badge({
                  label: a.revokedAt ? m.settingsApprovalRevoked() : m.settingsApprovalGranted(),
                  tone: a.revokedAt ? "warn" : "accent",
                })}
                ${a.revokedAt
                  ? button({
                      label: m.settingsReapproveBtn(),
                      variant: "secondary",
                      size: "sm",
                      onClick: () => void grantApproval(a.purpose, a.normalizedOrigin).then((ok) => ok && onRefresh?.()),
                    })
                  : button({
                      label: m.settingsRevokeBtn(),
                      variant: "danger",
                      size: "sm",
                      onClick: () => void revokeApproval(a.id).then((ok) => ok && onRefresh?.()),
                    })}
              </div>`;
            })}
      `,
    }),
  });
}

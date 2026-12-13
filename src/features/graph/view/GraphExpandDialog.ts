import { html, nothing, type TemplateResult } from "lit-html";
import { libraryStore } from "../../library/state";
import {
  approveGraphProvider,
  closeGraphExpandPanel,
  GRAPH_PROVIDER_ORIGINS,
  graphStore,
  isGraphProviderApproved,
  previewGraphExpansion,
  resolveExpandSeedIds,
  runGraphExpansion,
  setGraphExpandOptions,
  type GraphExpandDirection,
} from "../state/graph";
import { badge } from "../../../ui/badge";
import { button, textInput, toggle } from "../../../ui/controls";
import { dialog } from "../../../ui/dialog";
import { icon } from "../../../ui/icons";
import { card } from "../../../ui/section";
import { select } from "../../../ui/select";
import { formatProviderDisplayName, useMessages } from "../../../i18n/i18n";

/**
 * True when an online expansion would start from a private paper. Private papers never cause
 * outbound requests (spec.md section 13.3, M-R-09), so the expansion is disabled for them.
 */
export function expandSeedIsPrivate(): boolean {
  const ids = new Set(resolveExpandSeedIds());
  const known = graphStore.get().privateById;
  for (const id of ids) if (known[id]) return true;
  return libraryStore.get().items.some((p) => p.private && ids.has(p.id));
}

/** Approval-gated online expansion dialog (dry-run preview, budgets, provider approvals). */
export function renderExpandDialog(): TemplateResult | typeof nothing {
  const st = graphStore.get();
  if (!st.expand.open) return nothing;
  const { m } = useMessages();
  const exp = st.expand;

  const isOffline = exp.privacyMode === "offline" || exp.privacyMode === "no_upstream";
  const allProviders = ["openalex", "semanticscholar"];
  const hasApprovedProvider = exp.providers.some((p) => isGraphProviderApproved(p, exp.approvals));
  const privateSeed = expandSeedIsPrivate();
  const actionDisabled =
    exp.running || exp.providers.length === 0 || isOffline || !hasApprovedProvider || privateSeed;

  const content = html`<div class="dlg-stack">
    <div class="dlg-notes">
      <p class="dlg-note">${m.graphExpandDesc()}</p>
      <p class="dlg-note" data-testid="graph-expand-private-note">${m.graphExpandPrivateNote()}</p>
    </div>

    ${privateSeed
      ? html`<div class="warn-box" role="alert" data-testid="graph-expand-private-warn">
          <div class="ws-inline-nowrap">
            ${icon("shield", 14)}
            <strong>${m.graphExpandPrivateSeedWarn()}</strong>
          </div>
        </div>`
      : nothing}

    ${isOffline
      ? html`<div class="warn-box">
          <div class="ws-inline-nowrap">
            ${icon("shield", 14)}
            <strong>${m.graphExpandOfflineWarn()}</strong>
          </div>
        </div>`
      : nothing}

    <div class="dlg-slot">
      <span class="dlg-label">${m.graphExpandProvidersLabel()}</span>
      <div class="ui-list ws-stack">
        ${allProviders.map((prov) => {
          const checked = exp.providers.includes(prov);
          const approved = isGraphProviderApproved(prov, exp.approvals);
          const origin = GRAPH_PROVIDER_ORIGINS[prov] ?? "";
          const provLabel = formatProviderDisplayName(prov);
          return card({
            padding: "sm",
            children: html`<div class="ws-inline">
              ${toggle({
                checked,
                ariaLabel: provLabel,
                onToggle: (on) => {
                  const next = on
                    ? Array.from(new Set([...exp.providers, prov]))
                    : exp.providers.filter((x) => x !== prov);
                  setGraphExpandOptions({ providers: next });
                },
              })}
              <div class="grow">
                <div class="dlg-label">${provLabel}</div>
                <div class="mono dlg-note">${origin}</div>
              </div>
              <div class="ws-inline">
                ${approved
                  ? badge({ label: m.settingsApprovalGranted(), tone: "ok" })
                  : html`
                      ${badge({ label: m.graphApprovalRequired(), tone: "warn" })}
                      ${button({
                        label: m.graphApproveBtn(),
                        size: "xs",
                        variant: "secondary",
                        disabled: exp.loadingApprovals,
                        onClick: () => void approveGraphProvider(prov),
                      })}
                    `}
              </div>
            </div>`,
          });
        })}
      </div>
    </div>

    <div class="graph-budget-grid">
      <div class="dlg-slot">
        <span class="dlg-label">${m.graphDirectionLabel()}</span>
        ${select<GraphExpandDirection>({
          size: "sm",
          ariaLabel: m.graphDirectionLabel(),
          value: exp.direction,
          options: [
            { value: "both", label: m.graphDirBoth() },
            { value: "references", label: m.graphDirOutgoing() },
            { value: "citations", label: m.graphDirIncoming() },
          ],
          onChange: (direction) => setGraphExpandOptions({ direction }),
        })}
      </div>
      <div class="dlg-slot">
        <span class="dlg-label">${m.graphMaxRequestsLabel()}</span>
        ${textInput({
          size: "sm",
          type: "text",
          ariaLabel: m.graphMaxRequestsLabel(),
          value: String(exp.maxRequests),
          onInput: (val) => {
            const n = Number.parseInt(val, 10);
            if (Number.isFinite(n) && n >= 1 && n <= 50) {
              setGraphExpandOptions({ maxRequests: n });
            }
          },
        })}
      </div>
      <div class="dlg-slot">
        <span class="dlg-label">${m.graphMaxNodesLabel()}</span>
        ${textInput({
          size: "sm",
          type: "text",
          ariaLabel: m.graphMaxNodesLabel(),
          value: String(exp.maxNodes),
          onInput: (val) => {
            const n = Number.parseInt(val, 10);
            if (Number.isFinite(n) && n >= 1 && n <= 500) {
              setGraphExpandOptions({ maxNodes: n });
            }
          },
        })}
      </div>
      <div class="dlg-slot">
        <span class="dlg-label">${m.graphMaxEdgesLabel()}</span>
        ${textInput({
          size: "sm",
          type: "text",
          ariaLabel: m.graphMaxEdgesLabel(),
          value: String(exp.maxEdges),
          onInput: (val) => {
            const n = Number.parseInt(val, 10);
            if (Number.isFinite(n) && n >= 1 && n <= 1000) {
              setGraphExpandOptions({ maxEdges: n });
            }
          },
        })}
      </div>
    </div>

    <div class="ws-inline">
      ${toggle({
        checked: exp.force,
        ariaLabel: m.graphExpandForceBypass(),
        onToggle: (force) => setGraphExpandOptions({ force }),
      })}
      <span class="dlg-label">${m.graphExpandForceBypass()}</span>
    </div>

    ${exp.dryRunError
      ? html`<div class="warn-box">
          <div class="ws-inline-nowrap">
            ${icon("circle-x", 14)}
            <span class="dlg-error">${exp.dryRunError}</span>
          </div>
        </div>`
      : nothing}

    ${exp.dryRunResult
      ? html`<div class="card-callout">
          <div class="ws-inline">
            <strong>${m.graphExpandPreviewTitle()}</strong>
            ${exp.dryRunResult.cacheHit ? badge({ label: m.graphExpandCacheHitBadge(), tone: "ok" }) : nothing}
          </div>
          ${(exp.dryRunResult.changes ?? []).map(
            (ch) => html`<div class="mono dlg-note">${ch.detail || ch.target}</div>`,
          )}
        </div>`
      : nothing}
  </div>`;

  const footer = html`
    ${button({
      label: m.graphExpandPreviewBtn(),
      size: "sm",
      variant: "secondary",
      disabled: actionDisabled,
      onClick: () => void previewGraphExpansion(),
    })}
    <span class="grow"></span>
    ${button({
      label: m.subscriptionsCancelBtn(),
      size: "sm",
      variant: "secondary",
      onClick: () => closeGraphExpandPanel(),
    })}
    ${button({
      label: m.graphExpandRunBtn(),
      size: "sm",
      variant: "primary",
      iconName: "sparkles",
      disabled: actionDisabled,
      onClick: () => void runGraphExpansion(),
    })}
  `;

  return dialog({
    open: exp.open,
    title: m.graphExpandTitle(),
    ariaLabel: m.graphExpandTitle(),
    closeLabel: m.dismissBtn(),
    size: "md",
    onClose: () => closeGraphExpandPanel(),
    content,
    footer,
  });
}


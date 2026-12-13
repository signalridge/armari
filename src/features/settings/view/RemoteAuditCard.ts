import { html, type TemplateResult } from "lit-html";
import { setAuditFilter, settingsStore, type AuditFilterMode } from "../state/settings";
import { badge } from "../../../ui/badge";
import { segmentedControl } from "../../../ui/controls";
import { card, section } from "../../../ui/section";
import { formatDateTime } from "../../../ui/format";
import { useMessages } from "../../../i18n/i18n";

export function renderRemoteAuditCard(): TemplateResult {
  const st = settingsStore.get();
  const { m, locale } = useMessages();

  return section({
    title: m.remoteAuditSectionTitle(),
    subtitle: m.remoteAuditSub(),
    actions: segmentedControl<AuditFilterMode>({
      ariaLabel: m.remoteAuditSectionTitle(),
      size: "sm",
      value: st.auditFilter,
      options: [
        { value: "all", label: m.remoteAuditFilterAll() },
        { value: "failed", label: m.remoteAuditFilterFailed() },
        { value: "ok", label: m.remoteAuditFilterOk() },
      ],
      onChange: (next) => setAuditFilter(next),
    }),
    children: card({
      padding: "none",
      divided: true,
      children:
        st.auditLogs.length === 0
          ? html`<div class="set-entry"><span class="muted set-desc">${m.remoteAuditEmpty()}</span></div>`
          : st.auditLogs.map(
              (entry) => html`<div class="set-audit-grid">
                <span class="mono muted">${formatDateTime(entry.createdAt, locale)}</span>
                <span class="mono ui-truncate ui-truncate-1" title=${entry.opName} data-allow-hash="true">${entry.opName}</span>
                ${badge({
                  label: entry.outcomeCode,
                  tone: entry.authFailed
                    ? "danger"
                    : entry.outcomeCode === "ok"
                      ? "ok"
                      : "warn",
                })}
                <span
                  class="mono muted ui-truncate ui-truncate-1"
                  data-allow-hash="true"
                  title=${[entry.clientId, entry.tokenId ? `tok:${entry.tokenId.slice(0, 8)}` : "", entry.sourceAddr]
                    .filter(Boolean)
                    .join(" · ") || entry.subject || ""}
                >
                  ${[entry.clientId, entry.tokenId ? `tok:${entry.tokenId.slice(0, 8)}` : "", entry.sourceAddr]
                    .filter(Boolean)
                    .join(" · ") || entry.subject || m.settingsValueNotSet()}
                </span>
                <span class="mono muted tnum">${entry.durationMs}ms</span>
              </div>`,
            ),
    }),
  });
}

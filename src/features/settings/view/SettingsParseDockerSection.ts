import { html, nothing, type TemplateResult } from "lit-html";
import { button } from "../../../ui/controls";
import { card, section } from "../../../ui/section";
import { useMessages } from "../../../i18n/i18n";
import {
  loadParseDockerStatus,
  parseDockerAvailable,
  parseDockerStore,
  startParseServices,
} from "../state/parseDocker";
import { settingRow } from "./settingRow";

/**
 * Settings, Parsers: "Start parse services" row (spec section 8.5, P1). Shown only
 * when the desktop host finds Docker; the web host never shows it.
 */
export function renderParseDockerSection(onRefresh?: () => void): TemplateResult | typeof nothing {
  const rerender = () => onRefresh?.();
  if (!parseDockerStore.get().checked) {
    void loadParseDockerStatus();
  }
  const s = parseDockerStore.get();
  if (!parseDockerAvailable(s)) return nothing;
  const { m } = useMessages();

  const notice = s.error
    ? { tone: "warn" as const, text: s.error }
    : s.last === "failed"
      ? { tone: "warn" as const, text: m.settingsParseDockerFailed(s.output || "-") }
      : s.last === "not_running" || (s.docker === "not_running" && !s.busy)
        ? { tone: "warn" as const, text: m.settingsParseDockerNotRunning() }
        : s.last === "started"
          ? { tone: "subtle" as const, text: m.settingsParseDockerStarted() }
          : null;

  return section({
    title: m.settingsParseDockerTitle(),
    children: html`<div class="set-ai-stack" data-testid="parse-docker-section">
      ${card({
        padding: "none",
        divided: true,
        // The section heading above already says "Local parse services (Docker)"; the row only carries the description.
        children: settingRow({
          description: s.busy ? m.settingsParseDockerStarting() : m.settingsParseDockerDesc(),
          control: button({
            label: m.settingsParseDockerStart(),
            size: "sm",
            variant: "primary",
            loading: s.busy,
            disabled: s.busy,
            onClick: () => {
              const p = startParseServices();
              rerender();
              void p.then(rerender);
            },
          }),
        }),
      })}
      ${notice
        ? card({
            tone: notice.tone,
            padding: "sm",
            children: html`<div role="status" class="set-desc" data-testid="parse-docker-notice">${notice.text}</div>`,
          })
        : nothing}
    </div>`,
  });
}

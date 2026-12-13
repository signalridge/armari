import { html, nothing, type TemplateResult } from "lit-html";
import { applySettingsChanges, clearRestartRequiredBanner, settingsStore } from "../state/settings";
import { iconButton } from "../../../ui/controls";
import { fieldRow, propertyList } from "../../../ui/propertyList";
import { card, section } from "../../../ui/section";
import { select } from "../../../ui/select";
import { useMessages } from "../../../i18n/i18n";

/** The default lane sizes of the Go scheduler (sched.DefaultParse*Workers). */
export const DEFAULT_PARSE_CONCURRENCY = 2;
export const DEFAULT_PARSE_REMOTE_CONCURRENCY = 4;
const MAX_SHOWN = 8;

function numCfg(items: Record<string, unknown>, key: string, fallback: number): number {
  const v = items[key];
  return typeof v === "number" && Number.isFinite(v) && v >= 1 ? Math.floor(v) : fallback;
}

function options(current: number): Array<{ value: string; label: string }> {
  const max = Math.max(MAX_SHOWN, current);
  return Array.from({ length: max }, (_, i) => ({ value: String(i + 1), label: String(i + 1) }));
}

/**
 * How many PDFs are parsed at once: the local lane (CPU-bound) and the remote
 * lane (cloud and other-machine parsers). The lanes are sized when the app
 * starts, so a change shows the restart notice.
 */
export function renderParseConcurrencySection(): TemplateResult {
  const st = settingsStore.get();
  const { m } = useMessages();
  const items = st.configItems ?? {};
  const local = numCfg(items, "runtime.parse_concurrency", DEFAULT_PARSE_CONCURRENCY);
  const remote = numCfg(items, "runtime.parse_remote_concurrency", DEFAULT_PARSE_REMOTE_CONCURRENCY);
  const busy = st.saving || st.unavailable;

  const row = (
    id: string,
    key: string,
    label: string,
    note: string,
    value: number,
  ): TemplateResult =>
    fieldRow({
      label,
      interactive: true,
      description: note,
      value: select({
        id,
        ariaLabel: label,
        size: "sm",
        value: String(value),
        options: options(value),
        disabled: busy,
        onChange: (next) =>
          void applySettingsChanges({ [key]: Number.parseInt(next, 10) }, { successToast: m.settingsSaved() }).then(
            (ok) => {
              if (ok) settingsStore.update((s) => ({ ...s, parseRestartPending: true }));
            },
          ),
      }),
    });

  return section({
    title: m.settingsParseConcurrencyTitle(),
    subtitle: m.settingsParseConcurrencySub(),
    children: html`<div class="set-ai-stack" data-testid="parse-concurrency">
      ${card({
        padding: "md",
        children: propertyList({
          divided: true,
          rows: [
            row(
              "parse-concurrency-local",
              "runtime.parse_concurrency",
              m.settingsParseConcurrencyLocal(),
              m.settingsParseConcurrencyLocalNote(),
              local,
            ),
            row(
              "parse-concurrency-remote",
              "runtime.parse_remote_concurrency",
              m.settingsParseConcurrencyRemote(),
              m.settingsParseConcurrencyRemoteNote(),
              remote,
            ),
          ],
        }),
      })}
      ${
        st.restartRequired && st.parseRestartPending
          ? card({
              tone: "warn",
              padding: "sm",
              children: html`<div class="set-cluster">
                <span class="grow set-desc">${m.settingsParseConcurrencyRestart()}</span>
                ${iconButton({
                  iconName: "x",
                  ariaLabel: m.dismissBtn(),
                  onClick: () => clearRestartRequiredBanner(),
                })}
              </div>`,
            })
          : nothing
      }
    </div>`,
  });
}

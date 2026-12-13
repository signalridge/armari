import { html, type TemplateResult } from "lit-html";
import { appStore, setAppearance } from "../../../shell/app";
import { applySettingsChanges, reloadConfigFromDisk, settingsStore } from "../state/settings";
import { button, segmentedControl, toggle } from "../../../ui/controls";
import { card, section } from "../../../ui/section";
import { useMessages } from "../../../i18n/i18n";
import { type AppearanceMode } from "../../../ui/platform";
import { readerStore, setPaperSurface, type PaperSurfaceMode } from "../../reader/state";
import { renderLicensesSection } from "./AboutLicenseSection";
import { settingRow } from "./settingRow";

export function renderGeneralSection(onRefresh?: () => void): TemplateResult {
  const app = appStore.get();
  const st = settingsStore.get();
  const { m } = useMessages();
  const hasConfigPath = Boolean(st.configPath && st.configPath.trim() !== "");
  const configPathLabel = hasConfigPath
    ? st.configPath!
    : !app.canExposePaths || st.localOnly
      ? m.settingsConfigPathHostManaged()
      : m.settingsValueNotSet();

  return html`
    ${section({
      ariaLabel: m.settingsNavGeneral(),
      children: card({
        padding: "none",
        divided: true,
        children: html`
          ${settingRow({
            title: m.settingsThemeLabel(),
            description: m.settingsAppearanceDesc(),
            control: segmentedControl<AppearanceMode>({
              ariaLabel: m.settingsThemeLabel(),
              size: "sm",
              value: app.appearance,
              options: [
                { value: "system", label: m.settingsAppearanceSystem(), iconName: "monitor" },
                { value: "light", label: m.settingsAppearanceLight(), iconName: "sun" },
                { value: "dark", label: m.settingsAppearanceDark(), iconName: "moon" },
              ],
              onChange: (next) => {
                setAppearance(next);
                if (st.configRevision) {
                  void applySettingsChanges({ "ui.theme": next });
                }
              },
            }),
          })}

          ${settingRow({
            title: m.settingsReaderPaperTitle(),
            description: m.settingsReaderPaperDesc(),
            control: segmentedControl<PaperSurfaceMode>({
              ariaLabel: m.settingsReaderPaperTitle(),
              size: "sm",
              value: readerStore.get().paperSurface,
              options: [
                { value: "white", label: m.readerPaperWhite(), iconName: "sun" },
                { value: "dim", label: m.readerPaperDim(), iconName: "moon" },
              ],
              onChange: (next) => {
                setPaperSurface(next);
                onRefresh?.();
              },
            }),
          })}

          ${settingRow({
            title: m.settingsConfigPath(),
            description: configPathLabel,
            descriptionClass: `${hasConfigPath ? "mono " : ""}ui-truncate ui-truncate-1`,
            control: button({
              label: m.settingsReloadConfig(),
              size: "sm",
              variant: "secondary",
              iconName: "refresh-cw",
              disabled: !st.configRevision,
              onClick: () => void reloadConfigFromDisk(),
            }),
          })}

          ${settingRow({
            title: m.settingsPauseOnBattery(),
            control: toggle({
              checked: Boolean(st.configItems["runtime.pause_on_battery"]),
              disabled: !st.configRevision,
              ariaLabel: m.settingsPauseOnBattery(),
              onToggle: (next) => void applySettingsChanges({ "runtime.pause_on_battery": next }),
            }),
          })}
        `,
      }),
    })}

    ${renderLicensesSection()}
  `;
}

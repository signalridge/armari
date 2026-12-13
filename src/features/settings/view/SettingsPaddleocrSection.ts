import type { TemplateResult } from "lit-html";
import { applySettingsChanges } from "../state/settings";
import { toggle } from "../../../ui/controls";
import { fieldRow } from "../../../ui/propertyList";
import { createStore } from "../../../ui/store";
import { boolCfg } from "./parsersHelpers";
import { renderCloudParserSection, type CloudParserConfig } from "./CloudParserSection";

/** The origin whose "parse" approval lets whole PDFs go to Baidu AI Studio. */
export const PADDLEOCR_CLOUD_ORIGIN = "https://paddleocr.aistudio-app.com";
/** The secret slot of the AI Studio access token. */
export const PADDLEOCR_TOKEN_SLOT = "paddleocr_api_token";
/** The AI Studio page where an access token is created. */
export const PADDLEOCR_TOKEN_URL = "https://aistudio.baidu.com/account/accessToken";
/** The cloud model used when none is configured. */
export const PADDLEOCR_DEFAULT_MODEL = "PaddleOCR-VL-1.5";
const PADDLEOCR_V3_MODEL = "PP-StructureV3";

const paddleocrTokenDraftStore = createStore("");

/** Resets the token draft (navigation away from Settings and unit tests). */
export function resetPaddleocrDrafts(): void {
  paddleocrTokenDraftStore.reset();
}

const PADDLEOCR_CONFIG: CloudParserConfig = {
  serviceKey: "paddleocr",
  testId: "paddleocr-section",
  cloudOrigin: PADDLEOCR_CLOUD_ORIGIN,
  tokenSlot: PADDLEOCR_TOKEN_SLOT,
  tokenUrl: PADDLEOCR_TOKEN_URL,
  defaultLocalUrl: "http://127.0.0.1:8080",
  draftStore: paddleocrTokenDraftStore,
  resolveCloudModel: (raw) => raw || PADDLEOCR_DEFAULT_MODEL,
  modelOptions: (m, currentModel) => {
    const opts = [
      { value: PADDLEOCR_DEFAULT_MODEL, label: m.settingsPaddleocrModelVl() },
      { value: PADDLEOCR_V3_MODEL, label: m.settingsPaddleocrModelV3() },
    ];
    if (!opts.some((o) => o.value === currentModel)) {
      opts.push({ value: currentModel, label: currentModel });
    }
    return opts;
  },
  messages: (m, modeLabel) => ({
    title: m.settingsPaddleocrTitle(),
    subtitle: m.settingsPaddleocrSub(),
    enabledLabel: m.settingsPaddleocrEnabledLabel(),
    modeLabel: m.settingsPaddleocrModeLabel(),
    modeLocal: m.settingsPaddleocrModeLocal(),
    modeCloud: m.settingsPaddleocrModeCloud(),
    localUrlLabel: m.settingsPaddleocrLocalUrlLabel(),
    localNote: m.settingsPaddleocrLocalNote(),
    modelLabel: m.settingsPaddleocrModelLabel(),
    tokenLabel: m.settingsPaddleocrTokenLabel(),
    tokenPlaceholder: m.settingsPaddleocrTokenPlaceholder(),
    tokenSet: m.settingsPaddleocrTokenSet(),
    tokenSave: m.settingsPaddleocrTokenSave(),
    tokenClear: m.settingsPaddleocrTokenClear(),
    tokenHelp: m.settingsPaddleocrTokenHelp(),
    cloudWarn: m.settingsPaddleocrCloudWarn(),
    quotaNote: m.settingsPaddleocrQuotaNote(),
    modeBlocked: m.settingsPaddleocrModeBlocked(modeLabel),
    approved: m.settingsPaddleocrApproved(),
    revokeBtn: m.settingsPaddleocrRevokeBtn(),
    approvalNeeded: m.settingsPaddleocrApprovalNeeded(),
    approveBtn: m.settingsPaddleocrApproveBtn(),
  }),
  extraRows: ({ m, items, cloud, model, busy }) => {
    const isV3 = model.toLowerCase().includes("structure");
    return [
      fieldRow({
        label: m.settingsPaddleocrChartLabel(),
        interactive: true,
        value: toggle({
          checked: boolCfg(items, "services.paddleocr.chart_recognition"),
          disabled: busy,
          ariaLabel: m.settingsPaddleocrChartLabel(),
          onToggle: (next) =>
            void applySettingsChanges(
              { "services.paddleocr.chart_recognition": next },
              { successToast: m.settingsSaved() },
            ),
        }),
        description: m.settingsPaddleocrChartNote(),
      }),
      fieldRow({
        label: m.settingsPaddleocrRestructureLabel(),
        interactive: true,
        value: toggle({
          checked: boolCfg(items, "services.paddleocr.restructure_pages"),
          disabled: busy || (cloud && isV3),
          ariaLabel: m.settingsPaddleocrRestructureLabel(),
          onToggle: (next) =>
            void applySettingsChanges(
              { "services.paddleocr.restructure_pages": next },
              { successToast: m.settingsSaved() },
            ),
        }),
        description: m.settingsPaddleocrRestructureNote(),
      }),
    ];
  },
};

/**
 * The PaddleOCR parser (PaddleOCR-VL, PP-StructureV3): a PaddleX serving
 * instance the user runs or Baidu AI Studio. The cloud uploads whole PDFs to a
 * third party, so the section states that, needs a per-library approval of the
 * AI Studio origin, and never shows the stored token. Both modes share the
 * request options below the mode switch.
 */
export function renderPaddleocrSection(onRefresh: () => void = () => {}): TemplateResult {
  return renderCloudParserSection(PADDLEOCR_CONFIG, onRefresh);
}

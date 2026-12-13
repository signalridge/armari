import type { TemplateResult } from "lit-html";
import { createStore } from "../../../ui/store";
import { renderCloudParserSection, type CloudParserConfig } from "./CloudParserSection";

/** The origin whose "parse" approval lets whole PDFs go to the MinerU cloud. */
export const MINERU_CLOUD_ORIGIN = "https://mineru.net";
/** The secret slot of the MinerU cloud API token. */
export const MINERU_TOKEN_SLOT = "mineru_api_token";
/** The MinerU console page where a token is created. */
export const MINERU_TOKEN_URL = "https://mineru.net/apiManage/token";

const mineruTokenDraftStore = createStore("");

/** Resets the token draft (navigation away from Settings and unit tests). */
export function resetMineruDrafts(): void {
  mineruTokenDraftStore.reset();
}

const MINERU_CONFIG: CloudParserConfig = {
  serviceKey: "mineru",
  testId: "mineru-section",
  cloudOrigin: MINERU_CLOUD_ORIGIN,
  tokenSlot: MINERU_TOKEN_SLOT,
  tokenUrl: MINERU_TOKEN_URL,
  defaultLocalUrl: "http://127.0.0.1:8000",
  draftStore: mineruTokenDraftStore,
  resolveCloudModel: (raw) => (raw === "pipeline" ? "pipeline" : "vlm"),
  modelOptions: (m) => [
    { value: "vlm", label: m.settingsMineruModelVlm() },
    { value: "pipeline", label: m.settingsMineruModelPipeline() },
  ],
  messages: (m, modeLabel) => ({
    title: m.settingsMineruTitle(),
    subtitle: m.settingsMineruSub(),
    enabledLabel: m.settingsMineruEnabledLabel(),
    modeLabel: m.settingsMineruModeLabel(),
    modeLocal: m.settingsMineruModeLocal(),
    modeCloud: m.settingsMineruModeCloud(),
    localUrlLabel: m.settingsMineruLocalUrlLabel(),
    localNote: m.settingsMineruLocalNote(),
    modelLabel: m.settingsMineruModelLabel(),
    tokenLabel: m.settingsMineruTokenLabel(),
    tokenPlaceholder: m.settingsMineruTokenPlaceholder(),
    tokenSet: m.settingsMineruTokenSet(),
    tokenSave: m.settingsMineruTokenSave(),
    tokenClear: m.settingsMineruTokenClear(),
    tokenHelp: m.settingsMineruTokenHelp(),
    cloudWarn: m.settingsMineruCloudWarn(),
    quotaNote: m.settingsMineruQuotaNote(),
    modeBlocked: m.settingsMineruModeBlocked(modeLabel),
    approved: m.settingsMineruApproved(),
    revokeBtn: m.settingsMineruRevokeBtn(),
    approvalNeeded: m.settingsMineruApprovalNeeded(),
    approveBtn: m.settingsMineruApproveBtn(),
  }),
};

/**
 * The MinerU parser: a service the user runs or the MinerU cloud. The cloud
 * uploads whole PDFs to a third party, so the section states that, needs a
 * per-library approval of mineru.net, and never shows the stored token.
 */
export function renderMineruSection(onRefresh: () => void = () => {}): TemplateResult {
  return renderCloudParserSection(MINERU_CONFIG, onRefresh);
}

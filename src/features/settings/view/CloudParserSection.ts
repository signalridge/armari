import { html, nothing, type TemplateResult } from "lit-html";
import { navigate } from "../../../shell/app";
import {
  applySettingsChanges,
  deleteSecretSlots,
  findActiveApproval,
  grantApproval,
  revokeApproval,
  setSecretValue,
  settingsStore,
} from "../state/settings";
import { badge } from "../../../ui/badge";
import { button, textInput, toggle } from "../../../ui/controls";
import { fieldRow, propertyList } from "../../../ui/propertyList";
import { card, section } from "../../../ui/section";
import { select, type SelectOption } from "../../../ui/select";
import type { Store } from "../../../ui/store";
import { formatPrivacyModeLabel, useMessages } from "../../../i18n/i18n";
import {
  isOutboundBlockedMode,
  resolveEffectiveNetworkMode,
} from "../settingsPrivacyRules";
import { boolCfg, strCfg, type Messages } from "./parsersHelpers";
import { capabilitiesRow } from "./parserCapabilities";

export interface CloudParserMessages {
  title: string;
  subtitle: string;
  enabledLabel: string;
  modeLabel: string;
  modeLocal: string;
  modeCloud: string;
  localUrlLabel: string;
  localNote: string;
  modelLabel: string;
  tokenLabel: string;
  tokenPlaceholder: string;
  tokenSet: string;
  tokenSave: string;
  tokenClear: string;
  tokenHelp: string;
  cloudWarn: string;
  quotaNote: string;
  modeBlocked: string;
  approved: string;
  revokeBtn: string;
  approvalNeeded: string;
  approveBtn: string;
}

export interface CloudParserExtraContext {
  m: Messages;
  items: Record<string, unknown>;
  cloud: boolean;
  model: string;
  busy: boolean;
}

export interface CloudParserConfig {
  serviceKey: string;
  testId: string;
  cloudOrigin: string;
  tokenSlot: string;
  tokenUrl: string;
  defaultLocalUrl: string;
  draftStore: Store<string>;
  resolveCloudModel: (rawModel: string) => string;
  modelOptions: (m: Messages, currentModel: string) => SelectOption[];
  messages: (m: Messages, modeLabel: string) => CloudParserMessages;
  extraRows?: (ctx: CloudParserExtraContext) => Array<TemplateResult | typeof nothing>;
}

/**
 * Shared renderer for layout parser services that support both a user-run
 * local service and a third-party cloud endpoint requiring write-only token
 * storage and explicit per-library outbound PDF approval.
 */
export function renderCloudParserSection(
  config: CloudParserConfig,
  onRefresh: () => void = () => {},
): TemplateResult {
  const st = settingsStore.get();
  const { m } = useMessages();
  const items = st.configItems ?? {};
  const enabledKey = `services.${config.serviceKey}.enabled`;
  const modeKey = `services.${config.serviceKey}.mode`;
  const modelKey = `services.${config.serviceKey}.cloud_model`;
  const urlKey = `services.${config.serviceKey}.url`;

  const enabled = boolCfg(items, enabledKey);
  const cloud = strCfg(items, modeKey).toLowerCase() === "cloud";
  const model = config.resolveCloudModel(strCfg(items, modelKey));
  const busy = st.saving || st.unavailable;
  const hasToken = st.secrets.some(
    (s) => s.slot === config.tokenSlot && s.status === "configured",
  );
  const approval = findActiveApproval("parse", config.cloudOrigin);
  const mode = resolveEffectiveNetworkMode(st.privacy);
  const blocked = isOutboundBlockedMode(mode);
  const localUrl = strCfg(items, urlKey);
  const probe = st.serviceStatuses.find((p) => p.service === config.serviceKey);
  const copy = config.messages(m, formatPrivacyModeLabel(mode, m));
  const tokenDraft = config.draftStore.get();

  const saveToken = async (): Promise<void> => {
    const value = config.draftStore.get().trim();
    if (!value) return;
    if (await setSecretValue(config.tokenSlot, value)) {
      config.draftStore.reset();
      onRefresh();
    }
  };

  const rows: Array<TemplateResult | typeof nothing> = [
    fieldRow({
      label: copy.enabledLabel,
      interactive: true,
      value: toggle({
        checked: enabled,
        disabled: busy,
        ariaLabel: copy.enabledLabel,
        onToggle: (next) =>
          void applySettingsChanges(
            { [enabledKey]: next },
            { successToast: m.settingsSaved() },
          ),
      }),
    }),
    fieldRow({
      label: copy.modeLabel,
      interactive: true,
      value: select({
        id: `${config.serviceKey}-mode-select`,
        ariaLabel: copy.modeLabel,
        size: "sm",
        value: cloud ? "cloud" : "local",
        options: [
          { value: "local", label: copy.modeLocal },
          { value: "cloud", label: copy.modeCloud },
        ],
        disabled: busy,
        onChange: (next) =>
          void applySettingsChanges(
            { [modeKey]: next },
            { successToast: m.settingsSaved() },
          ),
      }),
    }),
  ];

  if (!cloud) {
    rows.push(
      fieldRow({
        label: copy.localUrlLabel,
        value: html`<span class="mono">${localUrl || config.defaultLocalUrl}</span>`,
        description: copy.localNote,
      }),
    );
  } else {
    rows.push(
      fieldRow({
        label: copy.modelLabel,
        interactive: true,
        value: select({
          id: `${config.serviceKey}-model-select`,
          ariaLabel: copy.modelLabel,
          size: "sm",
          value: model,
          options: config.modelOptions(m, model),
          disabled: busy,
          onChange: (next) =>
            void applySettingsChanges(
              { [modelKey]: next },
              { successToast: m.settingsSaved() },
            ),
        }),
      }),
      fieldRow({
        label: copy.tokenLabel,
        interactive: true,
        value: html`<div class="set-ai-inline">
          ${textInput({
            type: "password",
            size: "sm",
            value: tokenDraft,
            ariaLabel: copy.tokenLabel,
            placeholder: hasToken
              ? m.settingsSecretPlaceholderOverwrite()
              : copy.tokenPlaceholder,
            disabled: busy,
            onInput: (val) => {
              config.draftStore.set(val);
              onRefresh();
            },
            onKeyDown: (e) => {
              if (e.key === "Enter") {
                e.preventDefault();
                void saveToken();
              }
            },
          })}
          ${
            hasToken
              ? badge({ label: copy.tokenSet, tone: "ok" })
              : badge({
                  label: m.settingsSecretUnconfigured(),
                  tone: "default",
                })
          }
        </div>`,
        description: html`<a
          class="set-inline-link"
          href=${config.tokenUrl}
          target="_blank"
          rel="noopener noreferrer"
          >${copy.tokenHelp}</a
        >`,
        actions: html`<div class="set-ai-inline">
          ${button({
            label: copy.tokenSave,
            size: "sm",
            variant: "primary",
            disabled: busy || !tokenDraft.trim(),
            onClick: () => void saveToken(),
          })}
          ${
            hasToken
              ? button({
                  label: copy.tokenClear,
                  size: "sm",
                  variant: "secondary",
                  disabled: busy,
                  onClick: () => void deleteSecretSlots([config.tokenSlot]),
                })
              : nothing
          }
        </div>`,
      }),
    );
  }

  if (config.extraRows) {
    rows.push(...config.extraRows({ m, items, cloud, model, busy }));
  }

  rows.push(
    capabilitiesRow(
      m,
      enabled ? probe?.capabilities : undefined,
      enabled && !cloud && probe?.available === false,
    ),
  );

  return section({
    title: copy.title,
    subtitle: copy.subtitle,
    children: html`<div class="set-ai-stack" data-testid=${config.testId}>
      ${card({ padding: "md", children: propertyList({ divided: true, rows }) })}
      ${
        cloud
          ? html`${card({
              tone: "warn",
              padding: "sm",
              children: html`<div class="set-ai-stack">
                <div class="set-desc">${copy.cloudWarn}</div>
                <div class="set-desc">${copy.quotaNote}</div>
              </div>`,
            })}
            ${
              blocked
                ? card({
                    tone: "warn",
                    padding: "sm",
                    children: html`<div class="set-ai-banner">
                      <span class="set-desc">${copy.modeBlocked}</span>
                      ${button({
                        label: m.settingsLlmOpenPrivacyBtn(),
                        size: "sm",
                        variant: "secondary",
                        onClick: () =>
                          navigate({ name: "settings", section: "privacy" }),
                      })}
                    </div>`,
                  })
                : approval
                  ? card({
                      tone: "subtle",
                      padding: "sm",
                      children: html`<div class="set-ai-banner">
                        <span class="set-desc">${copy.approved}</span>
                        ${button({
                          label: copy.revokeBtn,
                          size: "sm",
                          variant: "secondary",
                          disabled: busy,
                          onClick: () => void revokeApproval(approval.id),
                        })}
                      </div>`,
                    })
                  : card({
                      tone: "warn",
                      padding: "sm",
                      children: html`<div class="set-ai-banner">
                        <span class="set-desc">${copy.approvalNeeded}</span>
                        ${button({
                          label: copy.approveBtn,
                          size: "sm",
                          variant: "secondary",
                          disabled: busy,
                          onClick: () =>
                            void grantApproval("parse", config.cloudOrigin),
                        })}
                      </div>`,
                    })
            }`
          : nothing
      }
    </div>`,
  });
}

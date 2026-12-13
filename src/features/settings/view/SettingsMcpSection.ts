import { html, nothing, type TemplateResult } from "lit-html";
import { OP_MANIFEST, type OpMeta } from "../../../api/ops.gen";
import { appStore, showToast } from "../../../shell/app";
import {
  applySettingsChanges,
  installSkills,
  setSkillScope,
  settingsStore,
  uninstallSkills,
} from "../state/settings";
import { badge } from "../../../ui/badge";
import { button, segmentedControl, textInput, toggle } from "../../../ui/controls";
import { card, section } from "../../../ui/section";
import { useMessages } from "../../../i18n/i18n";
import { currentLibraryName } from "../../../shell/libraries";
import { formatMcpToolLabel } from "../mcpTools";
import { copyToClipboard } from "../../../ui/platform";
import { renderMcpPolicySection } from "./SettingsMcpPolicySection";
import { registerLibraryScopedReset, registerRouteLeaveReset } from "../../../shell/libraryScope";

let skillProjectDirDraft: string | null = null;

export function resetMcpSectionDrafts(): void {
  skillProjectDirDraft = null;
}

registerRouteLeaveReset("settings", resetMcpSectionDrafts);
registerLibraryScopedReset(resetMcpSectionDrafts);

function mcpToolHint(toolName: string, m: ReturnType<typeof useMessages>["m"]): string {
  switch (toolName) {
    case "import_identifier":
      return m.settingsMcpLimitAddPaper();
    case "import_file":
      return m.settingsMcpLimitImportFile();
    case "create_note":
      return m.settingsMcpLimitAddNote();
    case "apply_tags":
      return m.settingsMcpLimitSetTags();
    case "add_to_collection":
      return m.settingsMcpLimitAddToCollection();
    default:
      return "";
  }
}

function renderMcpToolGroup(
  title: string,
  tools: OpMeta[],
  toolStateMap: Record<string, boolean>,
  disabled: boolean,
  m: ReturnType<typeof useMessages>["m"],
): TemplateResult | typeof nothing {
  if (tools.length === 0) return nothing;
  return html`
    <div class="set-entry set-entry-stack">
      <div class="set-title">${title}</div>
      <div class="set-switch-grid">
        ${tools.map((meta) => {
          const toolName = meta.mcpTool!;
          const humanLabel = formatMcpToolLabel(toolName, m);
          const checked =
            toolName in toolStateMap ? Boolean(toolStateMap[toolName]) : meta.effect === "read";
          const hint = mcpToolHint(toolName, m);
          const secondaryText = hint ? `${toolName} · ${hint}` : toolName;
          return html`<div class="mcp-cell ${checked ? "on" : ""}">
            <div class="set-copy">
              <div class="set-cell-label">${humanLabel}</div>
              <div class="mono set-desc ui-truncate ui-truncate-1" title=${secondaryText}>${secondaryText}</div>
            </div>
            ${toggle({
              checked,
              disabled,
              ariaLabel: `${humanLabel} (${toolName})`,
              onToggle: (next) => void applySettingsChanges({ [`mcp.tools.${toolName}`]: next }),
            })}
          </div>`;
        })}
      </div>
    </div>
  `;
}

export function renderMcpSection(onRefresh?: () => void): TemplateResult {
  const app = appStore.get();
  const st = settingsStore.get();
  const { m } = useMessages();
  const libLabel = currentLibraryName(m);

  const mcpHttpRaw = st.configItems["mcp.http_enabled"];
  const mcpHttpKnown = typeof mcpHttpRaw === "boolean";
  const mcpHttpEnabled = mcpHttpRaw === true;
  const mcpPortRaw = st.configItems["mcp.http_port"];
  const mcpPort = typeof mcpPortRaw === "number" ? mcpPortRaw : null;

  const rawTools = st.configItems["mcp.tools"];
  const toolStateMap: Record<string, boolean> =
    rawTools && typeof rawTools === "object" ? (rawTools as Record<string, boolean>) : {};
  const mcpTools = Object.values(OP_MANIFEST).filter(
    (meta) => meta.mcpTool && meta.surfaces?.mcp?.mode !== "off",
  );
  const readTools = mcpTools.filter((meta) => meta.effect === "read");
  const writeTools = mcpTools.filter((meta) => meta.effect === "write");
  const networkTools = mcpTools.filter((meta) => meta.effect === "network");
  const skillProjVal = skillProjectDirDraft ?? st.skillsProjectDir;

  return html`
    ${section({
      title: m.settingsPublishTitle(),
      subtitle: m.settingsMcpBoundLib(libLabel),
      children: html`
        ${card({
          tone: "warn",
          padding: "sm",
          children: html`<div role="note" class="set-desc">${m.settingsMcpPrivacyWarning()}</div>`,
        })}
        ${card({
          padding: "none",
          divided: true,
          children: html`
            <div class="set-entry">
              <div class="set-copy">
                <div class="set-title">
                  ${mcpPort !== null ? `127.0.0.1:${mcpPort}` : m.publishLocalHttp()}
                </div>
                <div class="set-desc">
                  ${mcpPort !== null ? m.settingsPublishDesc(mcpPort) : m.settingsPublishDescNoPort()}
                </div>
              </div>
              <div class="set-cluster">
                ${mcpHttpKnown
                  ? badge({
                      label: mcpHttpEnabled ? m.settingsPublishHttpOn() : m.settingsPublishHttpOff(),
                      tone: mcpHttpEnabled ? "ok" : "default",
                    })
                  : nothing}
                ${toggle({
                  checked: mcpHttpEnabled,
                  disabled: !st.configRevision,
                  ariaLabel: m.settingsPublishTitle(),
                  onToggle: (next) => void applySettingsChanges({ "mcp.http_enabled": next }),
                })}
              </div>
            </div>
          `,
        })}
      `,
    })}

    ${renderMcpPolicySection(onRefresh)}

    ${section({
      title: m.settingsMcpToolsTitle(),
      subtitle: m.settingsMcpPolicyToolsNote(),
      children: card({
        padding: "none",
        divided: true,
        children: html`
          ${renderMcpToolGroup(m.settingsMcpReadTools(), readTools, toolStateMap, !st.configRevision, m)}
          ${renderMcpToolGroup(m.settingsMcpWriteTools(), writeTools, toolStateMap, !st.configRevision, m)}
          ${renderMcpToolGroup(m.settingsMcpNetworkTools(), networkTools, toolStateMap, !st.configRevision, m)}
        `,
      }),
    })}

    ${app.canExposePaths
      ? section({
          title: m.settingsMcpSkillsTitle(),
          subtitle: m.settingsMcpSkillsDesc(),
          children: card({
            padding: "none",
            divided: true,
            children: html`
              <div class="set-entry set-cluster-wrap">
                ${segmentedControl<"user" | "project">({
                  ariaLabel: m.settingsMcpSkillsTitle(),
                  size: "sm",
                  value: st.skillsScope,
                  options: [
                    { value: "user", label: m.settingsMcpSkillsScopeUser() },
                    { value: "project", label: m.settingsMcpSkillsScopeProject() },
                  ],
                  onChange: (next) => void setSkillScope(next, skillProjVal),
                })}
                ${st.skillsScope === "project"
                  ? html`<div class="set-cluster grow">
                      ${textInput({
                        type: "text",
                        size: "sm",
                        value: skillProjVal,
                        placeholder: m.settingsMcpSkillsProjectDir(),
                        ariaLabel: m.settingsMcpSkillsProjectDir(),
                        onInput: (val) => {
                          skillProjectDirDraft = val;
                          onRefresh?.();
                        },
                      })}
                      ${button({
                        label: m.settingsMcpSkillsLoadDirBtn(),
                        size: "sm",
                        variant: "secondary",
                        onClick: () => void setSkillScope("project", skillProjVal),
                      })}
                    </div>`
                  : nothing}
                <span class="grow"></span>
                ${button({
                  label: m.settingsMcpSkillsInstallAll(),
                  size: "sm",
                  variant: "primary",
                  disabled: st.unavailable || st.skills.length === 0,
                  onClick: () => void installSkills(),
                })}
              </div>
              ${st.skillsTargetDir
                ? html`<div class="set-entry"><span class="muted mono set-desc set-desc-path">${st.skillsTargetDir}</span></div>`
                : nothing}
              ${st.skills.map(
                (sk) => html`<div class="set-entry" title=${sk.id}>
                  <div class="set-copy">
                    <div class="set-cluster set-cluster-wrap">
                      <span class="set-title">${sk.title || sk.id}</span>
                      ${sk.readOnly ? badge({ label: m.settingsMcpSkillsReadOnly() }) : nothing}
                      ${badge({
                        label: sk.installed ? m.settingsMcpSkillsInstalled() : m.settingsMcpSkillsNotInstalled(),
                        tone: sk.installed ? "ok" : "default",
                      })}
                    </div>
                    <div class="set-desc">${sk.description}</div>
                    ${sk.installPath ? html`<div class="mono muted set-desc set-desc-path">${sk.installPath}</div>` : nothing}
                  </div>
                  <div class="set-cluster">
                    ${sk.installed
                      ? button({
                          label: m.settingsMcpSkillsUninstallOne(),
                          size: "sm",
                          variant: "danger",
                          onClick: () => void uninstallSkills([sk.id]),
                        })
                      : button({
                          label: m.settingsMcpSkillsInstallOne(),
                          size: "sm",
                          variant: "secondary",
                          onClick: () => void installSkills([sk.id]),
                        })}
                  </div>
                </div>`,
              )}
            `,
          }),
        })
      : nothing}

    ${section({
      title: m.settingsMcpSnippets(),
      children: card({
        padding: "none",
        divided: true,
        children:
          st.mcpClients.length === 0
            ? html`<div class="set-entry"><span class="muted set-desc">${m.settingsMcpNoClients()}</span></div>`
            : st.mcpClients.map(
                (c) => html`<div class="set-snippet">
                  <div class="set-cluster">
                    <strong class="set-title">${c.client}</strong>
                    <span class="muted mono set-desc">${c.transport}${c.filePath ? ` · ${c.filePath}` : ""}</span>
                    <span class="grow"></span>
                    ${button({
                      label: m.settingsCopySnippet(),
                      size: "sm",
                      variant: "secondary",
                      iconName: "copy",
                      onClick: async () => {
                        await copyToClipboard(c.content);
                        showToast(m.filerefCopied());
                      },
                    })}
                  </div>
                  <pre class="mono set-snippet-pre">${c.content}</pre>
                </div>`,
              ),
      }),
    })}
  `;
}

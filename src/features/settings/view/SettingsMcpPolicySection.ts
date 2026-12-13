import { html, nothing, type TemplateResult } from "lit-html";
import "./mcpPolicy.css";
import { isDesktopHost, pickDirectoryHost } from "../../../api/host";
import { formatLibraryDisplayName, useMessages } from "../../../i18n/i18n";
import { badge } from "../../../ui/badge";
import { button, iconButton, textInput, toggle } from "../../../ui/controls";
import { fieldRow, propertyList } from "../../../ui/propertyList";
import { card, section } from "../../../ui/section";
import { changeMcpPolicy, mcpPolicyStore } from "../state/mcpPolicy";
import { registerLibraryScopedReset, registerRouteLeaveReset } from "../../../shell/libraryScope";

let dirDraft = "";

/** Clears the unsaved directory draft when leaving the MCP settings page. */
export function resetMcpPolicyDrafts(): void {
  dirDraft = "";
}

registerRouteLeaveReset("settings", resetMcpPolicyDrafts);
registerLibraryScopedReset(resetMcpPolicyDrafts);

async function addDir(raw: string, onRefresh?: () => void): Promise<void> {
  const dir = raw.trim();
  if (!dir) return;
  if (await changeMcpPolicy({ addImportDirs: [dir] })) {
    dirDraft = "";
    onRefresh?.();
  }
}

async function pickAndAddDir(title: string, onRefresh?: () => void): Promise<void> {
  const picked = (await pickDirectoryHost(title)).trim();
  if (picked) await addDir(picked, onRefresh);
}

/**
 * Settings > MCP: the per device x library local MCP policy for the library
 * currently shown (write tools, private-item visibility, import directories).
 * Remote access is never affected by these switches.
 */
export function renderMcpPolicySection(onRefresh?: () => void): TemplateResult {
  const st = mcpPolicyStore.get();
  const { m } = useMessages();
  const policy = st.policy;

  if (st.unavailable) return html`${nothing}`;

  if (!policy) {
    if (st.loading) return html`${nothing}`;
    return section({
      title: m.settingsMcpPolicyTitle(""),
      children: card({
        tone: "warn",
        padding: "sm",
        children: html`<div role="alert" class="set-desc" data-testid="mcp-policy-error">
          ${m.settingsMcpPolicyLoadFailed(st.error ?? "")}
        </div>`,
      }),
    });
  }

  const busy = st.saving;
  const canPick = isDesktopHost();
  const name = formatLibraryDisplayName(policy.libraryName || policy.libraryId, m);

  return section({
    title: m.settingsMcpPolicyTitle(name),
    subtitle: m.settingsMcpPolicySubtitle(),
    children: html`
      ${!policy.valid
        ? card({
            tone: "warn",
            padding: "sm",
            children: html`<div role="alert" class="set-desc" data-testid="mcp-policy-invalid">
              ${m.settingsMcpPolicyInvalid()}
            </div>`,
          })
        : nothing}
      ${card({
        padding: "sm",
        children: propertyList({
          divided: true,
          rows: [
            fieldRow({
              label: m.settingsMcpPolicyWriteTitle(),
              description: m.settingsMcpPolicyWriteDesc(),
              value: html`<div class="set-cluster" data-testid="mcp-policy-write">
                ${badge({
                  label: policy.writeEnabled ? m.settingsEnabled() : m.settingsDisabled(),
                  tone: policy.writeEnabled ? "ok" : "default",
                })}
                ${toggle({
                  checked: policy.writeEnabled,
                  disabled: busy,
                  ariaLabel: m.settingsMcpPolicyWriteTitle(),
                  onToggle: (next) => void changeMcpPolicy({ writeEnabled: next }),
                })}
              </div>`,
            }),
            fieldRow({
              label: m.settingsMcpPolicyPrivateTitle(),
              description: m.settingsMcpPolicyPrivateDesc(),
              value: html`<div class="set-cluster" data-testid="mcp-policy-private">
                ${badge({
                  label: policy.privateVisible ? m.settingsEnabled() : m.settingsDisabled(),
                  tone: policy.privateVisible ? "warn" : "default",
                })}
                ${toggle({
                  checked: policy.privateVisible,
                  disabled: busy,
                  ariaLabel: m.settingsMcpPolicyPrivateTitle(),
                  onToggle: (next) => void changeMcpPolicy({ privateVisible: next }),
                })}
              </div>`,
            }),
            policy.privateVisible
              ? html`<div class="mcp-policy-warn" role="alert" data-testid="mcp-policy-private-warn">
                  ${m.settingsMcpPolicyPrivateWarn()}
                </div>`
              : nothing,
            fieldRow({
              label: m.settingsMcpPolicyDirsTitle(),
              description: m.settingsMcpPolicyDirsDesc(),
              value: html`<div class="mcp-policy-dirs-wrap" data-testid="mcp-policy-dirs">
            ${policy.importDirs.length === 0
              ? html`<div class="ui-field-desc" data-testid="mcp-policy-dirs-empty">${m.settingsMcpPolicyDirsEmpty()}</div>`
              : html`<ul class="mcp-policy-dirs">
                  ${policy.importDirs.map(
                    (dir) => html`<li class="mcp-policy-dir">
                      <span class="mono ui-truncate ui-truncate-1" title=${dir}>${dir}</span>
                      ${iconButton({
                        iconName: "x",
                        ariaLabel: m.settingsMcpPolicyDirRemove(dir),
                        size: "sm",
                        disabled: busy,
                        onClick: () => void changeMcpPolicy({ removeImportDirs: [dir] }),
                      })}
                    </li>`,
                  )}
                </ul>`}
            <div class="mcp-policy-add">
              ${textInput({
                type: "text",
                size: "sm",
                value: dirDraft,
                placeholder: m.settingsMcpPolicyDirPlaceholder(),
                ariaLabel: m.settingsMcpPolicyDirPlaceholder(),
                disabled: busy,
                className: "mcp-policy-input",
                onInput: (val) => {
                  dirDraft = val;
                  onRefresh?.();
                },
                onKeyDown: (e) => {
                  if (e.key === "Enter") void addDir(dirDraft, onRefresh);
                },
              })}
              ${button({
                label: m.settingsMcpPolicyDirAdd(),
                size: "sm",
                variant: "secondary",
                disabled: busy || dirDraft.trim() === "",
                onClick: () => void addDir(dirDraft, onRefresh),
              })}
              ${canPick
                ? button({
                    label: m.settingsMcpPolicyAddFolder(),
                    size: "sm",
                    variant: "secondary",
                    disabled: busy,
                    onClick: () => void pickAndAddDir(m.settingsMcpPolicyFolderPickerTitle(), onRefresh),
                  })
                : nothing}
            </div>
              </div>`,
            }),
          ],
        }),
      })}
    `,
  });
}

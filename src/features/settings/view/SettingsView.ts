import "./settings.css";
import { html, nothing, type TemplateResult } from "lit-html";
import {
  appStore,
  closeMobileSidebar,
  isNarrowSidebarViewport,
  navigate,
} from "../../../shell/app";
import { type AppRoute, type SettingsSection } from "../../../shell/router";
import { loadSettings, settingsStore } from "../state/settings";
import { button, emptyState } from "../../../ui/controls";
import { drawer } from "../../../ui/drawer";
import { icon } from "../../../ui/icons";
import { type ActionDef } from "../../../ui/keyboard";
import { navItem, navList } from "../../../ui/list";
import { useMessages } from "../../../i18n/i18n";
import { currentLibraryName } from "../../../shell/libraries";
import { renderParsersSection } from "./SettingsParsersSection";
import { renderRemoteSection } from "./SettingsRemoteSection";
import { renderStorageSection } from "./SettingsStorageSection";
import { renderSyncSection } from "./SettingsSyncSection";
import { renderGeneralSection } from "./SettingsGeneralSection";
import { renderLangAndShortcutsSection } from "./SettingsLanguageSection";
import { renderPrivacySection } from "./SettingsPrivacySection";
import { renderMcpSection } from "./SettingsMcpSection";
import { renderSecretsSection } from "./SettingsSecretsSection";

function buildSettingsNavDefs(
  m: ReturnType<typeof useMessages>["m"],
  remoteSync: boolean,
): Array<{
  section: SettingsSection;
  label: string;
  iconName: Parameters<typeof icon>[0];
  bucket: "app" | "lib" | "sec";
}> {
  return [
    { section: "general", label: m.settingsNavGeneral(), iconName: "sliders-horizontal", bucket: "app" },
    { section: "language", label: m.settingsNavLanguageShortcuts(), iconName: "globe", bucket: "app" },
    { section: "privacy", label: m.settingsNavPrivacy(), iconName: "shield", bucket: "lib" },
    { section: "parsers", label: m.settingsNavParsers(), iconName: "cpu", bucket: "lib" },
    { section: "storage", label: m.settingsNavStorage(), iconName: "database", bucket: "lib" },
    ...(remoteSync
      ? [{ section: "sync" as const, label: m.settingsNavSync(), iconName: "cloud" as const, bucket: "lib" as const }]
      : []),
    { section: "mcp", label: m.settingsNavMcp(), iconName: "terminal", bucket: "sec" },
    { section: "remote", label: m.settingsNavRemote(), iconName: "link", bucket: "sec" },
    { section: "secrets", label: m.settingsNavSecrets(), iconName: "key", bucket: "sec" },
  ];
}

/** Unified titlebar breadcrumb for the Settings workspace. */
export function renderSettingsTopbar(
  route: Extract<AppRoute, { name: "settings" }>,
): TemplateResult {
  const app = appStore.get();
  const { m } = useMessages();
  const navDefs = buildSettingsNavDefs(m, Boolean(app.capabilities.remoteSync));
  const activeItem = navDefs.find((i) => i.section === route.section) ?? navDefs[0]!;
  return html`<header class="topbar settings-topbar">
    <nav class="breadcrumb-trail" aria-label=${m.settingsNavAria()}>
      <span class="breadcrumb-root">${m.navSettings()}</span>
      <span class="breadcrumb-sep" aria-hidden="true">/</span>
      <strong class="settings-section-crumb" aria-current="page">${activeItem.label}</strong>
    </nav>
  </header>`;
}

export function renderSettingsView(
  route: Extract<AppRoute, { name: "settings" }>,
  actions: ActionDef[],
  onRefresh: () => void = () => {},
): TemplateResult {
  const st = settingsStore.get();
  const app = appStore.get();
  const { m } = useMessages();
  const narrow = isNarrowSidebarViewport(app.viewportWidth);
  const libLabel = currentLibraryName(m);
  const libHeadingFull = `${m.settingsLibraryGroup()} · ${libLabel}`;

  const navDefs = buildSettingsNavDefs(m, Boolean(app.capabilities.remoteSync));
  const onSelectSection = (sec: SettingsSection) => {
    if (narrow) closeMobileSidebar();
    navigate({ name: "settings", section: sec });
  };

  const navGroups = html`
    <div class="rail-scroll set-nav-scroll">
      ${navList({
        ariaLabel: m.settingsAppPrefsGroup(),
        heading: m.settingsAppPrefsGroup(),
        variant: "secondary",
        items: navDefs
          .filter((i) => i.bucket === "app")
          .map((i) =>
            navItem({
              id: `set-${i.section}`,
              label: i.label,
              iconName: i.iconName,
              active: route.section === i.section,
              onClick: () => onSelectSection(i.section),
            }),
          ),
      })}
      ${navList({
        ariaLabel: libHeadingFull,
        heading: libLabel,
        headingTitle: libHeadingFull,
        variant: "secondary",
        items: navDefs
          .filter((i) => i.bucket === "lib")
          .map((i) =>
            navItem({
              id: `set-${i.section}`,
              label: i.label,
              iconName: i.iconName,
              active: route.section === i.section,
              onClick: () => onSelectSection(i.section),
            }),
          ),
      })}
      ${navList({
        ariaLabel: m.settingsSecurityGroup(),
        heading: m.settingsSecurityGroup(),
        variant: "secondary",
        items: navDefs
          .filter((i) => i.bucket === "sec")
          .map((i) =>
            navItem({
              id: `set-${i.section}`,
              label: i.label,
              iconName: i.iconName,
              active: route.section === i.section,
              onClick: () => onSelectSection(i.section),
            }),
          ),
      })}
    </div>
  `;

  return html`<div class="set-body ${narrow ? "is-nav-hidden" : ""}">
    ${narrow
      ? drawer({
          open: app.mobileSidebarOpen,
          side: "start",
          size: "sm",
          title: m.settingsNavAria(),
          closeLabel: m.dismissBtn(),
          onClose: () => closeMobileSidebar(),
          content: navGroups,
        })
      : html`<aside class="set-nav" aria-label=${m.settingsNavAria()}>
          ${navGroups}
        </aside>`}

    <main class="set-stage">
      ${st.unavailable || st.error
        ? html`<div class="daemon-strip">
            ${icon("server-off", 14)}
            <span class="grow ellipsis">${st.error || m.serviceTemporarilyUnavailable()}</span>
            ${button({
              label: m.retryBtn(),
              size: "sm",
              variant: "secondary",
              onClick: () => void loadSettings(),
            })}
          </div>`
        : st.localOnly
          ? html`<div class="set-web-notice">
              ${icon("shield", 14)}
              <span>${m.localOnlyWebNotice()}</span>
            </div>`
          : nothing}

      <div class="set-scroll">
        <div class="set-inner">
          ${st.loading && !st.unavailable && Object.keys(st.configItems).length === 0
            ? emptyState({
                iconName: "settings",
                title: m.backendLoading(),
                description: "",
              })
            : route.section === "general"
              ? renderGeneralSection(onRefresh)
              : route.section === "language"
                ? renderLangAndShortcutsSection(actions, onRefresh)
                : route.section === "privacy"
                  ? renderPrivacySection(onRefresh)
                  : route.section === "parsers"
                    ? renderParsersSection(onRefresh)
                    : route.section === "storage"
                      ? renderStorageSection(onRefresh)
                      : route.section === "sync"
                        ? app.capabilities.remoteSync
                          ? renderSyncSection(onRefresh)
                          : renderGeneralSection(onRefresh)
                        : route.section === "mcp"
                          ? renderMcpSection(onRefresh)
                          : route.section === "remote"
                            ? renderRemoteSection(onRefresh)
                            : renderSecretsSection(onRefresh)}
        </div>
      </div>
    </main>
  </div>`;
}

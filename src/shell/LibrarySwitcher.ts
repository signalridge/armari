import { html, nothing, type TemplateResult } from "lit-html";
import type { LibraryItemView } from "../api/ops.gen";
import { navigate } from "./app";
import { formatLibraryDisplayName, useMessages } from "../i18n/i18n";
import type { Messages } from "../locales";
import { menuPopover, type MenuItem } from "../ui/controls";
import { icon } from "../ui/icons";
import {
  closeLibraryMenu,
  currentLibrary,
  librariesStore,
  openLibraryMenu,
  switchLibrary,
} from "./libraries";

const TRIGGER_ATTR = "data-library-switcher";
const MENU_ID = "library-switcher-menu";

/** Display name of a bound library: the reserved "default" name is localized. */
export function libraryDisplayName(lib: Pick<LibraryItemView, "name">, m: Messages): string {
  return formatLibraryDisplayName(lib.name, m);
}

function libraryMenuItem(lib: LibraryItemView, m: Messages): MenuItem {
  const count = lib.paperCount;
  // The menu shows a short localized label; the technical cause is only a tooltip.
  const description = !lib.available
    ? lib.upgrading
      ? m.libSwitchUpgrading()
      : m.libSwitchUnavailable()
    : count != null
      ? m.toolbarResultCount(count)
      : undefined;
  return {
    id: `library-${lib.id}`,
    label: libraryDisplayName(lib, m),
    role: "menuitemradio",
    checked: lib.current,
    unavailable: !lib.available,
    description,
    title: lib.available
      ? lib.attachmentDir
        ? `${libraryDisplayName(lib, m)} · ${lib.attachmentDir}`
        : description
      : lib.upgrading
        ? m.libSwitchUpgradingHint()
        : [description, lib.unavailableReason].filter(Boolean).join(": "),
    onSelect: () => {
      void switchLibrary(lib);
    },
  };
}

/** Moves focus back to the status-bar trigger once the menu has closed. */
function restoreTriggerFocus(): void {
  if (typeof document === "undefined") return;
  requestAnimationFrame(() => {
    document.querySelector<HTMLElement>(`[${TRIGGER_ATTR}]`)?.focus();
  });
}

/** Focuses the checked library (or the first enabled item) as soon as the menu has rendered. */
function focusMenuEntry(attemptsLeft = 8): void {
  if (typeof document === "undefined" || attemptsLeft <= 0) return;
  requestAnimationFrame(() => {
    const menu = document.getElementById(MENU_ID);
    const target =
      menu?.querySelector<HTMLElement>('[role="menuitemradio"][aria-checked="true"]:not([aria-disabled="true"])') ??
      menu?.querySelector<HTMLElement>('[role^="menuitem"]:not([aria-disabled="true"])');
    if (target) {
      target.focus();
    } else {
      focusMenuEntry(attemptsLeft - 1);
    }
  });
}

/**
 * Status-bar library button. On the desktop it opens a menu of the bound libraries (current one
 * checked, unavailable ones announced as disabled with a short reason) plus "Library settings…"; hosts that cannot
 * switch libraries get the plain button that opens Settings, General.
 */
export function renderLibrarySwitcher(opts: { switchable: boolean; fallbackLabel: string }): TemplateResult {
  const { m } = useMessages();
  const state = librariesStore.get();
  const cur = currentLibrary(state);
  const label = cur ? libraryDisplayName(cur, m) : opts.fallbackLabel;
  const openSettings = () => navigate({ name: "settings", section: "storage" });

  const trigger = (extra: TemplateResult | typeof nothing, onClick: () => void) => html`<button
    type="button"
    class="st-btn"
    data-library-switcher
    data-testid="statusbar-library"
    aria-label=${label}
    title=${label}
    aria-haspopup=${opts.switchable ? "menu" : nothing}
    aria-expanded=${opts.switchable ? String(state.menuOpen) : nothing}
    aria-controls=${opts.switchable && state.menuOpen ? MENU_ID : nothing}
    @click=${onClick}
  >
    ${icon("database", 14)}
    <strong class="st-lib-name" title=${label}>${label}</strong>
    ${icon("chevron-down", 12)} ${extra}
  </button>`;

  if (!opts.switchable) {
    return trigger(nothing, openSettings);
  }

  const items: MenuItem[] = [
    ...state.items.map((lib) => libraryMenuItem(lib, m)),
    {
      id: "library-settings",
      label: m.libSwitchSettings(),
      separatorBefore: true,
      onSelect: openSettings,
    },
  ];
  return html`<div class="popover-anchor st-lib-anchor ${state.menuOpen ? "is-open" : ""}">
    ${trigger(nothing, () => {
      if (state.menuOpen) {
        closeLibraryMenu();
      } else {
        openLibraryMenu();
        focusMenuEntry();
      }
    })}
    ${menuPopover({
      open: state.menuOpen,
      ariaLabel: m.libSwitchAria(),
      items,
      menuId: MENU_ID,
      onClose: () => {
        closeLibraryMenu();
        restoreTriggerFocus();
      },
    })}
  </div>`;
}

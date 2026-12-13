import { html, nothing, type TemplateResult } from "lit-html";
import { countBadge } from "./badge";
import { icon, type IconName } from "./icons";
import { isImeComposing } from "./keyboard";

export interface TabItem<T extends string = string> {
  id: T;
  label: string;
  iconName?: IconName;
  /** Optional count; zero is hidden automatically via `countBadge`. */
  count?: number;
  disabled?: boolean;
  panelId?: string;
}

export type TabsVariant = "underline" | "pill";

export interface TabsProps<T extends string = string> {
  items: Array<TabItem<T>>;
  activeId: T;
  ariaLabel: string;
  variant?: TabsVariant;
  className?: string;
  onChange: (nextId: T) => void;
}

function focusEnabledTab(container: HTMLElement | null, targetId: string, enabledIndex: number): void {
  if (!container || typeof container.querySelectorAll !== "function") return;
  const tabButtons = Array.from(container.querySelectorAll<HTMLElement>('[role="tab"]')).filter(
    (el) => !el.hasAttribute("disabled") && el.getAttribute("aria-disabled") !== "true",
  );
  const byId = tabButtons.find((el) => el.getAttribute("data-tab-id") === targetId);
  const target = byId ?? tabButtons[enabledIndex];
  target?.focus?.();
}

/**
 * Keyboard navigation handler for horizontal `tabs()` (ArrowLeft / ArrowRight / Home / End).
 * Moves DOM focus to the newly selected tab (roving tabindex) and guards against IME composition.
 */
export function handleTabsKeyDown<T extends string>(
  e: KeyboardEvent,
  items: ReadonlyArray<TabItem<T>>,
  activeId: T,
  onChange: (nextId: T) => void,
): boolean {
  if (isImeComposing(e)) return false;
  const enabled = items.filter((item) => !item.disabled);
  if (enabled.length === 0) return false;
  const idx = enabled.findIndex((item) => item.id === activeId);
  const tablist =
    (e.currentTarget as HTMLElement | null) ??
    ((e.target as HTMLElement | null)?.closest?.('[role="tablist"]') as HTMLElement | null);

  let nextIdx = -1;
  if (e.key === "ArrowRight") {
    nextIdx = idx < 0 ? 0 : (idx + 1) % enabled.length;
  } else if (e.key === "ArrowLeft") {
    nextIdx = idx < 0 ? enabled.length - 1 : (idx - 1 + enabled.length) % enabled.length;
  } else if (e.key === "Home") {
    nextIdx = 0;
  } else if (e.key === "End") {
    nextIdx = enabled.length - 1;
  } else {
    return false;
  }

  e.preventDefault();
  const next = enabled[nextIdx];
  if (next) {
    onChange(next.id);
    focusEnabledTab(tablist, next.id, nextIdx);
  }
  return true;
}

/**
 * Accessible horizontal tab bar (`role="tablist"` / `role="tab"`) with roving
 * `tabindex`, explicit spacing gaps, zero-jitter bold width reservation via
 * `data-label`, pre-unmount focus anchoring on click, and zero-hiding count badges.
 */
export function tabs<T extends string = string>(props: TabsProps<T>): TemplateResult {
  const variant = props.variant ?? "underline";

  return html`<div
    role="tablist"
    class="ui-tabs ui-tabs-${variant} ${props.className ?? ""}"
    aria-label=${props.ariaLabel}
    @keydown=${(e: KeyboardEvent) => handleTabsKeyDown(e, props.items, props.activeId, props.onChange)}
  >
    ${props.items.map((item) => {
      const active = item.id === props.activeId;
      return html`<button
        type="button"
        role="tab"
        class="ui-tab ${active ? "is-active" : ""}"
        data-tab-id=${item.id}
        aria-selected=${active ? "true" : "false"}
        aria-controls=${item.panelId ?? nothing}
        tabindex=${active ? "0" : "-1"}
        ?disabled=${Boolean(item.disabled)}
        @mousedown=${(e: MouseEvent) => {
          // Anchor focus on the target tab before the old panel unmounts (P26).
          if (e.button === 0 && !item.disabled) {
            (e.currentTarget as HTMLElement | null)?.focus?.();
          }
        }}
        @click=${() => {
          if (!item.disabled) props.onChange(item.id);
        }}
      >
        ${item.iconName ? icon(item.iconName, 14, { active }) : nothing}
        <span class="ui-tab-label" data-label=${item.label}>${item.label}</span>
        ${item.count !== undefined ? countBadge({ count: item.count }) : nothing}
      </button>`;
    })}
  </div>`;
}

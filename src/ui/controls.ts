import { html, nothing, type TemplateResult } from "lit-html";
import { AsyncDirective, directive, PartType, type ElementPart } from "lit-html/async-directive.js";
import { icon, type IconName, type IconSize } from "./icons";
import { isImeComposing } from "./keyboard";
import { focusOverlayPanel, hasActiveModalOverlay, pushPopoverOverlay } from "./overlay";
import type { ControlSize } from "./select";

export type ButtonVariant = "primary" | "secondary" | "agent" | "ghost" | "danger";
export type ButtonSize = ControlSize;

export interface ButtonProps {
  label: string | TemplateResult;
  variant?: ButtonVariant;
  size?: ButtonSize;
  iconName?: IconName;
  trailingIconName?: IconName;
  loading?: boolean;
  disabled?: boolean;
  selected?: boolean;
  dialogFocus?: boolean;
  /** Header actions: show only the icon on narrow windows; the label stays as name and tooltip. */
  collapsible?: boolean;
  type?: "button" | "submit";
  title?: string;
  ariaLabel?: string;
  ariaExpanded?: boolean;
  dataAction?: string;
  className?: string;
  onClick?: (e: MouseEvent) => void;
}

/**
 * Primary interactive button primitive supporting five semantic variants,
 * four control heights (`xs` / `sm` / `md` / `lg`), leading/trailing icons,
 * loading state, neutral high-contrast disabled tokens, and `:focus-visible` rings.
 */
export function button(p: ButtonProps): TemplateResult {
  const variant = p.variant ?? "secondary";
  const size = p.size ?? "md";
  const selClass = p.selected ? "is-selected" : "";
  const loadClass = p.loading ? "is-loading" : "";
  const collClass = p.collapsible ? "is-collapsible" : "";
  const isDisabled = Boolean(p.disabled || p.loading);
  const icSize: IconSize = size === "xs" || size === "sm" ? 12 : size === "lg" ? 16 : 14;

  return html`<button
    type=${p.type ?? "button"}
    class="ui-btn ui-btn-${variant} ui-btn-${size} ${selClass} ${loadClass} ${collClass} ${p.className ?? ""}"
    ?disabled=${isDisabled}
    ?data-dialog-focus=${Boolean(p.dialogFocus)}
    title=${p.title ?? (p.collapsible ? p.label : nothing)}
    aria-label=${p.ariaLabel ?? (p.collapsible ? p.label : nothing)}
    aria-busy=${p.loading ? "true" : nothing}
    aria-pressed=${p.selected === undefined ? nothing : p.selected ? "true" : "false"}
    aria-expanded=${p.ariaExpanded === undefined ? nothing : p.ariaExpanded ? "true" : "false"}
    data-action=${p.dataAction ?? nothing}
    @click=${p.onClick ?? nothing}
  >${p.loading
    ? html`<span class="ui-spinner" aria-hidden="true"></span>`
    : p.iconName
      ? icon(p.iconName, icSize, { active: p.selected })
      : nothing}<span>${p.label}</span>${p.trailingIconName && !p.loading
    ? icon(p.trailingIconName, icSize, { active: p.selected })
    : nothing}</button>`;
}

export type IconButtonVariant = "ghost" | "secondary" | "primary";

export interface IconButtonProps {
  iconName: IconName;
  ariaLabel: string;
  /** Icon glyph size (12 | 14 | 16 | 20) OR control size ("sm" | "md" | "lg"). */
  size?: IconSize | ControlSize;
  /** Explicit icon glyph size when `size` specifies control size. */
  iconSize?: IconSize;
  variant?: IconButtonVariant;
  active?: boolean;
  ariaPressed?: boolean;
  loading?: boolean;
  disabled?: boolean;
  title?: string;
  ariaExpanded?: boolean;
  /** Marks the button as the trigger of a popup menu. */
  ariaHasPopup?: "menu";
  dataAction?: string;
  className?: string;
  onClick?: (e: MouseEvent) => void;
}

/**
 * Square icon-only button primitive. Always requires `ariaLabel` and exposes
 * a tooltip via `title` (defaulting to `ariaLabel`).
 */
export function iconButton(p: IconButtonProps): TemplateResult {
  const controlSize: ControlSize =
    p.size === "xs" || p.size === "sm" || p.size === "md" || p.size === "lg" ? p.size : "sm";
  const glyphSize: IconSize =
    p.iconSize ??
    (typeof p.size === "number"
      ? p.size
      : controlSize === "lg"
        ? 16
        : controlSize === "xs"
          ? 12
          : 14);
  const variant = p.variant ?? "ghost";
  const variantClass = variant === "ghost" ? "" : `ui-icon-btn-${variant}`;
  const loadClass = p.loading ? "is-loading" : "";
  const isDisabled = Boolean(p.disabled || p.loading);

  return html`<button
    type="button"
    class="ui-icon-btn ui-icon-btn-${controlSize} ${variantClass} ${p.active ? "is-active" : ""} ${loadClass} ${p.className ?? ""}"
    ?disabled=${isDisabled}
    title=${p.title ?? p.ariaLabel}
    aria-label=${p.ariaLabel}
    aria-pressed=${p.ariaPressed === undefined ? nothing : p.ariaPressed ? "true" : "false"}
    aria-busy=${p.loading ? "true" : nothing}
    aria-haspopup=${p.ariaHasPopup ?? nothing}
    aria-expanded=${p.ariaExpanded === undefined ? nothing : p.ariaExpanded ? "true" : "false"}
    data-action=${p.dataAction ?? nothing}
    @click=${p.onClick ?? nothing}
  >${p.loading
    ? html`<span class="ui-spinner" aria-hidden="true"></span>`
    : icon(p.iconName, glyphSize, { active: p.active })}</button>`;
}

export interface TextInputProps {
  value: string;
  placeholder?: string;
  type?: "text" | "password" | "number" | "search";
  size?: ControlSize;
  disabled?: boolean;
  dialogFocus?: boolean;
  error?: string;
  ariaLabel?: string;
  className?: string;
  onInput?: (value: string, e: InputEvent) => void;
  onChange?: (value: string, e: Event) => void;
  onKeyDown?: (e: KeyboardEvent) => void;
}

export function textInput(p: TextInputProps): TemplateResult {
  const size = p.size ?? "md";
  return html`<input
    type=${p.type ?? "text"}
    class="ui-input ui-control-${size} ${p.error ? "is-error" : ""} ${p.className ?? ""}"
    .value=${p.value}
    placeholder=${p.placeholder ?? ""}
    ?disabled=${Boolean(p.disabled)}
    ?data-dialog-focus=${Boolean(p.dialogFocus)}
    aria-label=${p.ariaLabel ?? nothing}
    aria-invalid=${p.error ? "true" : "false"}
    @input=${(e: InputEvent) => p.onInput?.((e.target as HTMLInputElement).value, e)}
    @change=${(e: Event) => p.onChange?.((e.target as HTMLInputElement).value, e)}
    @keydown=${p.onKeyDown ?? nothing}
  />`;
}

export interface TextareaProps {
  value: string;
  placeholder?: string;
  rows?: number;
  disabled?: boolean;
  dialogFocus?: boolean;
  error?: string;
  ariaLabel?: string;
  id?: string;
  className?: string;
  onInput?: (value: string, e: Event) => void;
  onChange?: (value: string, e: Event) => void;
  onKeyDown?: (e: KeyboardEvent) => void;
}

/**
 * Multi-line text input primitive sharing `--line-control` (>= 3:1) border,
 * `:focus-visible` accent outline, and neutral high-contrast disabled tokens.
 */
export function textarea(p: TextareaProps): TemplateResult {
  return html`<textarea
    id=${p.id ?? nothing}
    class="ui-textarea ${p.error ? "is-error" : ""} ${p.className ?? ""}"
    rows=${p.rows ?? 3}
    .value=${p.value}
    placeholder=${p.placeholder ?? ""}
    ?disabled=${Boolean(p.disabled)}
    ?data-dialog-focus=${Boolean(p.dialogFocus)}
    aria-label=${p.ariaLabel ?? nothing}
    aria-invalid=${p.error ? "true" : "false"}
    @input=${(e: Event) => p.onInput?.((e.target as HTMLTextAreaElement).value, e)}
    @change=${(e: Event) => p.onChange?.((e.target as HTMLTextAreaElement).value, e)}
    @keydown=${p.onKeyDown ?? nothing}
  ></textarea>`;
}

export interface RowCheckProps {
  checked: boolean;
  ariaLabel: string;
  title?: string;
  disabled?: boolean;
  className?: string;
  onClick?: (e: MouseEvent) => void;
}

/**
 * Accessible row multi-select checkbox button (>= 24x24 hit target, 16x16 box
 * with >= 3:1 `--line-control` border and accent fill when checked).
 */
export function rowCheck(p: RowCheckProps): TemplateResult {
  return html`<button
    type="button"
    class="ui-row-check ${p.checked ? "is-on" : ""} ${p.className ?? ""}"
    role="checkbox"
    aria-checked=${p.checked ? "true" : "false"}
    aria-label=${p.ariaLabel}
    title=${p.title ?? p.ariaLabel}
    ?disabled=${Boolean(p.disabled)}
    @click=${p.onClick ?? nothing}
  ><span class="ui-row-check-box">${p.checked ? icon("check", 12) : nothing}</span></button>`;
}

export interface SegmentedOption<T extends string> {
  value: T;
  label?: string;
  iconName?: IconName;
  ariaLabel?: string;
  disabled?: boolean;
  title?: string;
}

export interface SegmentedControlProps<T extends string> {
  options: Array<SegmentedOption<T>>;
  value: T;
  ariaLabel: string;
  size?: "sm" | "md";
  disabled?: boolean;
  className?: string;
  onChange: (next: T) => void;
}

function focusEnabledRadio(container: HTMLElement | null, targetValue: string, enabledIndex: number): void {
  if (!container || typeof container.querySelectorAll !== "function") return;
  const radios = Array.from(container.querySelectorAll<HTMLElement>('[role="radio"]')).filter(
    (el) => !el.hasAttribute("disabled") && el.getAttribute("aria-disabled") !== "true",
  );
  const byVal = radios.find((el) => el.getAttribute("data-seg-value") === targetValue);
  const target = byVal ?? radios[enabledIndex];
  target?.focus?.();
}

/**
 * Keyboard navigation handler for `segmentedControl()` (ArrowLeft / ArrowRight /
 * ArrowUp / ArrowDown / Home / End) that moves DOM focus along with roving tabindex.
 */
export function handleSegmentedKeyDown<T extends string>(
  e: KeyboardEvent,
  options: ReadonlyArray<SegmentedOption<T>>,
  value: T,
  onChange: (next: T) => void,
  disabled?: boolean,
): boolean {
  if (disabled || isImeComposing(e)) return false;
  const enabled = options.filter((opt) => !opt.disabled);
  if (enabled.length === 0) return false;
  const idx = enabled.findIndex((opt) => opt.value === value);
  const group =
    (e.currentTarget as HTMLElement | null) ??
    ((e.target as HTMLElement | null)?.closest?.('[role="radiogroup"]') as HTMLElement | null);

  let nextIdx = -1;
  if (e.key === "ArrowRight" || e.key === "ArrowDown") {
    nextIdx = idx < 0 ? 0 : (idx + 1) % enabled.length;
  } else if (e.key === "ArrowLeft" || e.key === "ArrowUp") {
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
    onChange(next.value);
    focusEnabledRadio(group, next.value, nextIdx);
  }
  return true;
}

/**
 * Multi-option segmented control with tactile recessed track, elevated active
 * segment, and roving-tabindex Left/Right/Home/End keyboard navigation.
 */
export function segmented<T extends string>(params: SegmentedControlProps<T>): TemplateResult {
  const size = params.size ?? "md";
  const disClass = params.disabled ? "is-disabled" : "";

  return html`<div
    class="ui-seg ui-seg-${size} ${disClass} ${params.className ?? ""}"
    role="radiogroup"
    aria-label=${params.ariaLabel}
    @keydown=${(e: KeyboardEvent) =>
      handleSegmentedKeyDown(e, params.options, params.value, params.onChange, params.disabled)}
  >
    ${params.options.map((opt) => {
      const active = opt.value === params.value;
      const optDisabled = Boolean(params.disabled || opt.disabled);
      return html`<button
        type="button"
        role="radio"
        class="ui-seg-item ${active ? "is-active" : ""}"
        data-seg-value=${opt.value}
        aria-checked=${active ? "true" : "false"}
        aria-label=${opt.ariaLabel ?? opt.label ?? opt.value}
        title=${opt.title ?? opt.ariaLabel ?? opt.label ?? nothing}
        tabindex=${active ? "0" : "-1"}
        ?disabled=${optDisabled}
        @click=${() => {
          if (!optDisabled) params.onChange(opt.value);
        }}
      >${opt.iconName ? icon(opt.iconName, 14, { active }) : nothing}${opt.label ? html`<span>${opt.label}</span>` : nothing}</button>`;
    })}
  </div>`;
}

/** Design-system alias for `segmented`. */
export const segmentedControl = segmented;

export interface ToggleProps {
  checked: boolean;
  disabled?: boolean;
  ariaLabel: string;
  /** Optional visible inline label beside the switch. */
  label?: string;
  /** Optional helper description below the label. */
  description?: string;
  id?: string;
  className?: string;
  /** Id of an element that explains the switch (for example why it is disabled). */
  ariaDescribedBy?: string;
  onToggle: (next: boolean) => void;
}

/**
 * Accessible switch toggle with >= 3:1 WCAG 2.1 non-text contrast in both off
 * and on states across light and dark appearances.
 */
export function switchToggle(params: ToggleProps): TemplateResult {
  const btn = html`<button
    id=${params.id ?? nothing}
    type="button"
    role="switch"
    class="ui-toggle ${params.checked ? "is-on" : ""} ${params.className ?? ""}"
    aria-checked=${params.checked ? "true" : "false"}
    aria-label=${params.ariaLabel}
    aria-describedby=${params.ariaDescribedBy ?? nothing}
    ?disabled=${Boolean(params.disabled)}
    @click=${() => {
      if (!params.disabled) params.onToggle(!params.checked);
    }}
  ></button>`;

  if (!params.label) {
    return btn;
  }

  return html`<label class="ui-toggle-field ${params.disabled ? "is-disabled" : ""}">
    <div class="ui-toggle-copy">
      <div class="ui-toggle-label">${params.label}</div>
      ${params.description ? html`<div class="ui-toggle-desc">${params.description}</div>` : nothing}
    </div>
    ${btn}
  </label>`;
}

/** Design-system alias for `switchToggle`. */
export const toggle = switchToggle;

export interface MenuItem {
  id: string;
  label: string;
  checked?: boolean;
  disabled?: boolean;
  /**
   * Not activatable, but still focusable and announced as `aria-disabled`, so keyboard and
   * screen-reader users can reach the item and hear its description (the reason).
   */
  unavailable?: boolean;
  danger?: boolean;
  /** Secondary muted line under the label (for example a count or the reason an item is disabled). */
  description?: string;
  /** Native tooltip for the item. */
  title?: string;
  /** ARIA role of the item; `menuitemradio` items also expose `checked` as `aria-checked`. Defaults to `menuitem`. */
  role?: "menuitem" | "menuitemradio";
  /** Draws a divider rule above the item (trailing actions such as "Settings…"). */
  separatorBefore?: boolean;
  onSelect: () => void;
}

/** Focusable items of a `[role="menu"]` in DOM order; `aria-disabled` items stay reachable, natively disabled ones do not. */
function enabledMenuItems(menu: HTMLElement): HTMLElement[] {
  return Array.from(
    menu.querySelectorAll<HTMLElement>('[role="menuitem"], [role="menuitemradio"]'),
  ).filter((el) => !(el as HTMLButtonElement).disabled);
}

/**
 * Arrow-key navigation for menus: ArrowUp/ArrowDown wrap, Home/End jump. Returns true when handled.
 * Focus moves with the keys, so the menu needs no roving tabindex.
 */
export function handleMenuKeyDown(e: KeyboardEvent, menu: HTMLElement): boolean {
  if (isImeComposing(e)) return false;
  if (!["ArrowDown", "ArrowUp", "Home", "End"].includes(e.key)) return false;
  const items = enabledMenuItems(menu);
  if (items.length === 0) return false;
  e.preventDefault();
  e.stopPropagation();
  const active = items.indexOf(document.activeElement as HTMLElement);
  let next: number;
  switch (e.key) {
    case "ArrowDown":
      next = active < 0 ? 0 : (active + 1) % items.length;
      break;
    case "ArrowUp":
      next = active < 0 ? items.length - 1 : (active - 1 + items.length) % items.length;
      break;
    case "Home":
      next = 0;
      break;
    default:
      next = items.length - 1;
  }
  items[next]?.focus();
  return true;
}

class TopLayerPopoverDirective extends AsyncDirective {
  private el: HTMLElement | null = null;
  private onCloseRef: (() => void) | null = null;
  private align: "start" | "end" = "end";
  private cleanup: (() => void) | null = null;

  render(_cfg: { onClose: () => void; align?: "start" | "end" }): typeof nothing {
    return nothing;
  }

  override update(part: ElementPart, [cfg]: [{ onClose: () => void; align?: "start" | "end" }]): typeof nothing {
    if (part.type !== PartType.ELEMENT) return nothing;
    this.onCloseRef = cfg.onClose;
    this.align = cfg.align ?? "end";
    const el = part.element as HTMLElement;
    if (this.el !== el) {
      this.teardown();
      this.el = el;
      this.attach(el);
    } else {
      this.position(el);
    }
    return nothing;
  }

  private position(el: HTMLElement): void {
    if (!el.isConnected || typeof window === "undefined") return;
    const anchor = el.closest<HTMLElement>(".popover-anchor, .ui-toolbar-overflow") ?? el.parentElement;
    if (!anchor) return;
    const anchorRect = anchor.getBoundingClientRect();
    const vw = window.innerWidth || 1280;
    const vh = window.innerHeight || 800;
    const menuRect = el.getBoundingClientRect();
    const menuW = Math.max(menuRect.width, 192);
    const menuH = menuRect.height;
    const margin = 8;
    const gap = 4;
    const isRtl =
      typeof getComputedStyle === "function" &&
      getComputedStyle(document.documentElement).direction === "rtl";
    const alignStart = this.align === "start";
    let left = alignStart
      ? isRtl
        ? anchorRect.right - menuW
        : anchorRect.left
      : isRtl
        ? anchorRect.left
        : anchorRect.right - menuW;
    left = Math.max(margin, Math.min(left, vw - menuW - margin));
    let top = anchorRect.bottom + gap;
    if (menuH > 0 && top + menuH > vh - margin && anchorRect.top - gap - menuH >= margin) {
      top = anchorRect.top - gap - menuH;
    }
    el.style.left = `${Math.round(left)}px`;
    el.style.top = `${Math.round(top)}px`;
  }

  private attach(el: HTMLElement): void {
    if (typeof window === "undefined" || typeof document === "undefined") return;
    const active = document.activeElement;
    const savedFocus =
      active && typeof (active as HTMLElement).focus === "function" && !el.contains(active)
        ? (active as HTMLElement)
        : null;
    const disposeOverlay = pushPopoverOverlay(
      () => el,
      () => this.onCloseRef ?? undefined,
    );

    const promote = () => {
      if (!this.isConnected || !el.isConnected) return;
      try {
        const popEl = el as HTMLElement & { showPopover?: () => void };
        if (typeof popEl.showPopover === "function" && !el.matches(":popover-open")) {
          popEl.showPopover();
        }
      } catch {
        // Fallback cleanly when Top Layer popover API is unavailable.
      }
      this.position(el);
      // Measure again once the popover has laid out so a tall menu near the bottom edge flips above its anchor.
      requestAnimationFrame(() => this.position(el));

      if (el.getAttribute("role") === "menu") {
        const curActive = document.activeElement;
        if (!curActive || !el.contains(curActive)) {
          const target =
            el.querySelector<HTMLElement>(
              '[role="menuitemradio"][aria-checked="true"]:not([disabled]):not([aria-disabled="true"]), [role^="menuitem"]:not([disabled]):not([aria-disabled="true"])',
            );
          target?.focus();
        }
      }
    };

    const onReposition = () => this.position(el);
    const onPointerDown = (e: PointerEvent) => {
      const target = e.target as Node | null;
      if (!target) return;
      const anchor = el.closest<HTMLElement>(".popover-anchor, .ui-toolbar-overflow") ?? el.parentElement;
      if (el.contains(target) || anchor?.contains(target)) return;
      this.onCloseRef?.();
    };

    queueMicrotask(promote);
    window.addEventListener("resize", onReposition);
    window.addEventListener("scroll", onReposition, true);
    document.addEventListener("pointerdown", onPointerDown, true);

    this.cleanup = () => {
      disposeOverlay();
      window.removeEventListener("resize", onReposition);
      window.removeEventListener("scroll", onReposition, true);
      document.removeEventListener("pointerdown", onPointerDown, true);
      try {
        const popEl = el as HTMLElement & { hidePopover?: () => void };
        if (typeof popEl.hidePopover === "function" && el.matches(":popover-open")) {
          popEl.hidePopover();
        }
      } catch {
        // Ignore teardown errors if already detached.
      }
      if (savedFocus && typeof savedFocus.focus === "function") {
        queueMicrotask(() => {
          if (typeof document.contains === "function" && !document.contains(savedFocus)) return;
          const nowActive = document.activeElement;
          if (
            nowActive &&
            nowActive !== document.body &&
            !el.contains(nowActive) &&
            hasActiveModalOverlay()
          ) {
            return;
          }
          if (!nowActive || nowActive === document.body || el.contains(nowActive)) {
            savedFocus.focus();
          }
        });
      }
    };
  }

  private teardown(): void {
    this.cleanup?.();
    this.cleanup = null;
    this.el = null;
  }

  override disconnected(): void {
    this.teardown();
  }

  override reconnected(): void {
    if (this.el) this.attach(this.el);
  }
}

const topLayerPopover = directive(TopLayerPopoverDirective);

export function menuPopover(params: {
  open: boolean;
  ariaLabel: string;
  items: MenuItem[];
  onClose: () => void;
  /** DOM id of the menu element; the caller points the trigger's `aria-controls` at it. */
  menuId?: string;
}): TemplateResult | typeof nothing {
  if (!params.open) return nothing;
  return html`<div
    class="ui-menu"
    id=${params.menuId ?? nothing}
    role="menu"
    popover="manual"
    aria-label=${params.ariaLabel}
    ${topLayerPopover({ onClose: params.onClose })}
    @keydown=${(e: KeyboardEvent) => {
      if (isImeComposing(e)) return;
      if (e.key === "Escape") {
        e.preventDefault();
        e.stopPropagation();
        params.onClose();
        return;
      }
      handleMenuKeyDown(e, e.currentTarget as HTMLElement);
    }}
  >
    ${params.items.map(
      (item) => html`<button
        type="button"
        role=${item.role ?? "menuitem"}
        aria-checked=${item.role === "menuitemradio" ? String(Boolean(item.checked)) : nothing}
        class="ui-menu-item ${item.danger ? "is-danger" : ""} ${item.description ? "has-description" : ""} ${item.separatorBefore ? "has-rule" : ""}"
        title=${item.title ?? nothing}
        ?disabled=${Boolean(item.disabled)}
        aria-disabled=${item.unavailable ? "true" : nothing}
        @click=${() => {
          if (item.unavailable) return;
          item.onSelect();
          params.onClose();
        }}
      >
        <span class="ui-menu-check">${item.checked ? icon("check", 12) : nothing}</span>
        <span class="ui-menu-label">${item.label}${
          item.description
            ? html`<span class="ui-menu-desc ui-truncate ui-truncate-1">${item.description}</span>`
            : nothing
        }</span>
      </button>`,
    )}
  </div>`;
}

export function popoverPanel(params: {
  open: boolean;
  ariaLabel: string;
  onClose: () => void;
  align?: "start" | "end";
  className?: string;
  panelId?: string;
  content: TemplateResult;
}): TemplateResult | typeof nothing {
  if (!params.open) return nothing;
  const align = params.align ?? "end";
  return html`<div
    class="ui-popover-panel ${params.className ?? ""}"
    id=${params.panelId ?? nothing}
    data-align=${align}
    role="dialog"
    popover="manual"
    aria-label=${params.ariaLabel}
    ${topLayerPopover({ onClose: params.onClose, align })}
    @keydown=${(e: KeyboardEvent) => {
      if (isImeComposing(e)) return;
      if (e.key === "Escape") {
        e.preventDefault();
        e.stopPropagation();
        params.onClose();
      }
    }}
  >
    ${params.content}
  </div>`;
}

export function focusOpenDialog(): void {
  focusOverlayPanel(".dialog-panel, .ui-dialog-panel");
}

export interface ToastItem {
  id: number;
  message: string;
  tone?: "info" | "ok" | "warn" | "danger";
  /** Technical detail (the raw server message) shown behind a "Details" disclosure. */
  detail?: string;
}

export function toastHost(
  toasts: ToastItem[],
  onDismiss: (id: number) => void,
  dismissLabel: string,
  detailsLabel = "Details",
  onDetailsOpen?: (id: number) => void,
): TemplateResult | typeof nothing {
  if (toasts.length === 0) return nothing;
  return html`<div class="toast-host" aria-live="polite">
    ${toasts.map(
      (t) => html`<div class="toast-item toast-${t.tone ?? "info"}">
        ${t.tone === "danger" || t.tone === "warn"
          ? html`<span class="ui-toast-ic">${icon(t.tone === "danger" ? "circle-x" : "triangle-alert", 14)}</span>`
          : nothing}
        <div class="toast-body grow">
          <span class="toast-msg">${t.message}</span>
          ${t.detail
            ? html`<details class="toast-details" @toggle=${(e: Event) => {
                if ((e.target as HTMLDetailsElement).open) onDetailsOpen?.(t.id);
              }}>
                <summary>${detailsLabel}</summary>
                <code class="toast-detail-text">${t.detail}</code>
              </details>`
            : nothing}
        </div>
        <button
          type="button"
          class="icon-btn"
          aria-label=${dismissLabel}
          @click=${() => onDismiss(t.id)}
        >${icon("x", 12)}</button>
      </div>`,
    )}
  </div>`;
}

export interface EmptyStateProps {
  iconName: IconName;
  title: string;
  description: string;
  actions?: TemplateResult | typeof nothing;
  hint?: string;
  tone?: "default" | "error";
  compact?: boolean;
  className?: string;
}

/**
 * Centered empty or error state panel with icon badge, heading, concise
 * explanation, optional primary actions, and subtle footer hint.
 */
export function emptyState(params: EmptyStateProps): TemplateResult {
  const toneClass = params.tone === "error" ? "is-error" : "";
  const compactClass = params.compact ? "is-compact" : "";
  return html`<div
    class="ui-empty ${toneClass} ${compactClass} ${params.className ?? ""}"
    role=${params.tone === "error" ? "alert" : "status"}
  >
    <span class="ui-empty-ic ${params.tone === "error" ? "is-error" : ""}" aria-hidden="true">${icon(params.iconName, 20)}</span>
    <div class="ui-empty-title">${params.title}</div>
    <div class="ui-empty-desc">${params.description}</div>
    ${params.actions && params.actions !== nothing ? html`<div class="ui-empty-actions">${params.actions}</div>` : nothing}
    ${params.hint ? html`<div class="ui-empty-hint">${params.hint}</div>` : nothing}
  </div>`;
}

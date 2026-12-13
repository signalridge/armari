import { html, nothing, type TemplateResult } from "lit-html";
import { countBadge, type CountTone } from "./badge";
import { icon, type IconName } from "./icons";
import { isImeComposing } from "./keyboard";

export type ListDensity = "compact" | "comfortable" | "spacious";

export interface ListItemProps {
  id: string;
  /** Primary title (truncated with ellipsis + full-text `title` tooltip by default). */
  title: string | TemplateResult;
  /** Tooltip for primary title; defaults to `title` when string. */
  titleTooltip?: string;
  /** Optional secondary line (truncated with ellipsis + tooltip when string). */
  subtitle?: string | TemplateResult;
  /** Tooltip for subtitle; defaults to `subtitle` when string. */
  subtitleTooltip?: string;
  /** Optional leading slot (icon, avatar, checkbox). */
  leading?: TemplateResult | typeof nothing;
  /** Reserve a fixed-width gutter for read/unread status dots so titles align vertically. */
  showGutter?: boolean;
  /** Renders the unread indicator inside the fixed gutter when `true`. */
  unread?: boolean;
  /** Localized accessible label for the unread indicator when present. */
  unreadLabel?: string;
  /** Optional trailing slot (counts, badges, timestamps, action buttons). */
  trailing?: TemplateResult | typeof nothing;
  /** Selected state (renders left accent bar + soft selected fill). */
  selected?: boolean;
  /** Keyboard-active highlight (distinct from hover and selection). */
  active?: boolean;
  disabled?: boolean;
  /** Role of this row; defaults to "option" inside a listbox or "listitem" otherwise. */
  role?: "option" | "listitem" | "menuitem";
  /** Allow multi-line wrapping of title instead of single-line ellipsis (default false). */
  wrapTitle?: boolean;
  className?: string;
  onClick?: (e: MouseEvent) => void;
  onDoubleClick?: (e: MouseEvent) => void;
}

export interface ListNavItem {
  id: string;
  disabled?: boolean;
}

export interface ListKeyNavOptions {
  items: readonly ListNavItem[];
  activeId: string | null;
  onNavigate: (nextId: string) => void;
  onActivate?: (id: string) => void;
  /** Wrap around from last to first and vice versa (default false). */
  loop?: boolean;
}

function focusEnabledListItem(container: HTMLElement | null, targetId: string, enabledIndex: number): void {
  if (!container || typeof container.querySelectorAll !== "function") return;
  const rows = Array.from(container.querySelectorAll<HTMLElement>("[data-item-id]")).filter(
    (el) => el.getAttribute("aria-disabled") !== "true",
  );
  const byId = rows.find((el) => el.getAttribute("data-item-id") === targetId);
  const target = byId ?? rows[enabledIndex];
  target?.focus?.();
}

/**
 * Keyboard navigation handler for `list()` (ArrowUp / ArrowDown / Home / End / Enter / Space).
 * Uses roving tabindex: skips disabled items, moves DOM focus to the newly active item,
 * and returns `true` when the event was handled.
 */
export function handleListKeyDown(e: KeyboardEvent, opts: ListKeyNavOptions): boolean {
  if (isImeComposing(e)) return false;
  const enabled = opts.items.filter((item) => !item.disabled);
  if (enabled.length === 0) return false;

  const curIdx = enabled.findIndex((item) => item.id === opts.activeId);
  const container =
    (e.currentTarget as HTMLElement | null) ??
    ((e.target as HTMLElement | null)?.closest?.('[role="listbox"], [role="list"], [role="menu"]') as HTMLElement | null);

  if (e.key === "ArrowDown") {
    e.preventDefault();
    const nextIdx = curIdx < 0 ? 0 : curIdx + 1 < enabled.length ? curIdx + 1 : opts.loop ? 0 : curIdx;
    const next = enabled[nextIdx];
    if (next) {
      if (next.id !== opts.activeId) opts.onNavigate(next.id);
      focusEnabledListItem(container, next.id, nextIdx);
    }
    return true;
  }
  if (e.key === "ArrowUp") {
    e.preventDefault();
    const nextIdx = curIdx < 0 ? enabled.length - 1 : curIdx > 0 ? curIdx - 1 : opts.loop ? enabled.length - 1 : 0;
    const next = enabled[nextIdx];
    if (next) {
      if (next.id !== opts.activeId) opts.onNavigate(next.id);
      focusEnabledListItem(container, next.id, nextIdx);
    }
    return true;
  }
  if (e.key === "Home") {
    e.preventDefault();
    const first = enabled[0];
    if (first) {
      if (first.id !== opts.activeId) opts.onNavigate(first.id);
      focusEnabledListItem(container, first.id, 0);
    }
    return true;
  }
  if (e.key === "End") {
    e.preventDefault();
    const lastIdx = enabled.length - 1;
    const last = enabled[lastIdx];
    if (last) {
      if (last.id !== opts.activeId) opts.onNavigate(last.id);
      focusEnabledListItem(container, last.id, lastIdx);
    }
    return true;
  }
  if ((e.key === "Enter" || e.key === " ") && opts.activeId && opts.onActivate) {
    const active = enabled.find((item) => item.id === opts.activeId);
    if (active) {
      e.preventDefault();
      opts.onActivate(active.id);
      return true;
    }
  }
  return false;
}

/**
 * Structured row primitive for lists, sidebars, settings rows, and picker results.
 * Guarantees consistent horizontal padding, fixed unread gutter alignment,
 * ellipsis truncation with full-text `title` tooltip, and `:focus-visible` ring.
 */
export function listItem(props: ListItemProps): TemplateResult {
  const role = props.role ?? "option";
  const titleTooltip =
    props.titleTooltip ?? (typeof props.title === "string" ? props.title : undefined);
  const subtitleTooltip =
    props.subtitleTooltip ?? (typeof props.subtitle === "string" ? props.subtitle : undefined);
  const selClass = props.selected ? "is-selected" : "";
  const actClass = props.active ? "is-active" : "";
  const disClass = props.disabled ? "is-disabled" : "";
  const interactiveClass = props.onClick || props.onDoubleClick ? "is-interactive" : "";
  const titleTruncClass = props.wrapTitle ? "ui-list-title-wrap" : "ui-truncate ui-truncate-1";

  return html`<div
    id=${`ui-list-item-${props.id}`}
    role=${role}
    class="ui-list-item ${interactiveClass} ${selClass} ${actClass} ${disClass} ${props.className ?? ""}"
    tabindex=${props.disabled ? "-1" : props.selected || props.active ? "0" : "-1"}
    aria-selected=${role === "option" ? (props.selected ? "true" : "false") : nothing}
    aria-disabled=${props.disabled ? "true" : nothing}
    data-item-id=${props.id}
    @click=${(e: MouseEvent) => {
      if (props.disabled) return;
      props.onClick?.(e);
    }}
    @dblclick=${(e: MouseEvent) => {
      if (props.disabled) return;
      props.onDoubleClick?.(e);
    }}
  >
    ${props.showGutter
      ? html`<span class="ui-list-gutter" aria-hidden=${props.unread ? "false" : "true"}>
          ${props.unread
            ? html`<span
                class="ui-list-unread-dot"
                role=${props.unreadLabel ? "img" : nothing}
                aria-hidden=${props.unreadLabel ? nothing : "true"}
                aria-label=${props.unreadLabel ?? nothing}
                title=${props.unreadLabel ?? nothing}
              ></span>`
            : nothing}
        </span>`
      : nothing}
    ${props.leading && props.leading !== nothing ? html`<span class="ui-list-leading">${props.leading}</span>` : nothing}
    <div class="ui-list-content">
      <div class="ui-list-title ${titleTruncClass}" title=${titleTooltip ?? nothing}>${props.title}</div>
      ${props.subtitle !== undefined
        ? html`<div class="ui-list-subtitle ui-truncate ui-truncate-1" title=${subtitleTooltip ?? nothing}>${props.subtitle}</div>`
        : nothing}
    </div>
    ${props.trailing && props.trailing !== nothing ? html`<div class="ui-list-trailing">${props.trailing}</div>` : nothing}
  </div>`;
}

export interface ListProps {
  items: Array<TemplateResult | typeof nothing>;
  ariaLabel: string;
  density?: ListDensity;
  role?: "listbox" | "list" | "menu";
  /** Adds subtle 1px dividers between rows. */
  divided?: boolean;
  /** Enables keyboard navigation via ArrowUp/ArrowDown/Home/End/Enter/Space. */
  navItems?: readonly ListNavItem[];
  activeId?: string | null;
  onNavigate?: (nextId: string) => void;
  onActivate?: (id: string) => void;
  loop?: boolean;
  className?: string;
}

/**
 * Container primitive for `listItem()` rows with density tokens (`compact`,
 * `comfortable`, `spacious`) and roving-tabindex keyboard navigation (single
 * Tab stop on the active item, avoiding dual-focus `aria-activedescendant` conflicts).
 */
export function list(props: ListProps): TemplateResult {
  const density = props.density ?? "comfortable";
  const role = props.role ?? "listbox";
  const divClass = props.divided ? "is-divided" : "";
  const needsContainerTabStop = Boolean(props.navItems && props.navItems.length > 0 && !props.activeId);

  return html`<div
    role=${role}
    class="ui-list ui-list-${density} ${divClass} ${props.className ?? ""}"
    aria-label=${props.ariaLabel}
    tabindex=${needsContainerTabStop ? "0" : nothing}
    @keydown=${(e: KeyboardEvent) => {
      if (!props.navItems || !props.onNavigate) return;
      handleListKeyDown(e, {
        items: props.navItems,
        activeId: props.activeId ?? null,
        onNavigate: props.onNavigate,
        onActivate: props.onActivate,
        loop: props.loop,
      });
    }}
  >${props.items}</div>`;
}

export interface NavItemProps {
  id: string;
  /** Full navigation label (full-width vertical layout with ellipsis + title tooltip fallback). */
  label: string;
  iconName?: IconName;
  /** Optional custom leading icon or tag dot. */
  leading?: TemplateResult | typeof nothing;
  /** Optional count rendered via `countBadge()` — hides zero automatically. */
  count?: number;
  countTone?: CountTone;
  /** Optional unread indicator dot (e.g. Subscriptions workspace). */
  unreadDot?: boolean;
  /** Localized accessible label for the unread indicator dot. */
  unreadLabel?: string;
  /** Active/current route item (`aria-current="page"`). */
  active?: boolean;
  disabled?: boolean;
  /** Indentation depth for nested folders / smart filters (0..4). */
  indent?: 0 | 1 | 2 | 3 | 4;
  /** Optional trailing slot (e.g. context menu trigger). */
  trailing?: TemplateResult | typeof nothing;
  title?: string;
  className?: string;
  onClick?: (e: MouseEvent) => void;
}

/**
 * Full-width vertical navigation item designed for primary workspace nav
 * (Library / Subscriptions / Graph / Discover) and sidebar/settings sections.
 * Always fits long German/Japanese labels without clipping, falls back to
 * ellipsis + full-text `title` tooltip, and automatically hides zero counts.
 */
export function navItem(props: NavItemProps): TemplateResult {
  const indent = props.indent ?? 0;
  const indentClass = indent > 0 ? `ui-nav-indent-${indent}` : "";
  const actClass = props.active ? "is-active" : "";
  const tooltip = props.title ?? props.label;

  return html`<li class="ui-nav-li" role="none">
    <button
      type="button"
      class="ui-nav-item ${actClass} ${indentClass} ${props.className ?? ""}"
      data-nav-id=${props.id}
      aria-current=${props.active ? "page" : nothing}
      ?disabled=${Boolean(props.disabled)}
      title=${tooltip}
      @click=${(e: MouseEvent) => {
        if (!props.disabled) props.onClick?.(e);
      }}
    >
      ${props.iconName
        ? html`<span class="ui-nav-ic" aria-hidden="true">${icon(props.iconName, 16, { active: props.active })}</span>`
        : props.leading && props.leading !== nothing
          ? html`<span class="ui-nav-ic">${props.leading}</span>`
          : nothing}
      <span class="ui-nav-label ui-truncate ui-truncate-1" title=${tooltip}>${props.label}</span>
      ${props.unreadDot
        ? html`<span
            class="ui-nav-dot"
            role=${props.unreadLabel ? "img" : nothing}
            aria-hidden=${props.unreadLabel ? nothing : "true"}
            aria-label=${props.unreadLabel ?? nothing}
            title=${props.unreadLabel ?? nothing}
          ></span>`
        : nothing}
      ${props.count !== undefined ? countBadge({ count: props.count, tone: props.countTone }) : nothing}
      ${props.trailing && props.trailing !== nothing
        ? html`<span class="ui-nav-trailing">${props.trailing}</span>`
        : nothing}
    </button>
  </li>`;
}

export interface NavListProps {
  ariaLabel: string;
  /** Optional group heading shown above the nav items. */
  heading?: string;
  /** Optional full tooltip override for the group heading. */
  headingTitle?: string;
  /** Optional action button beside the group heading (e.g. "+" new folder). */
  headingAction?: TemplateResult | typeof nothing;
  items: Array<TemplateResult | typeof nothing>;
  /** Visual variant: "primary" for top-level workspaces, "secondary" for filters/folders/settings. */
  variant?: "primary" | "secondary";
  className?: string;
}

/**
 * Vertical sidebar/primary navigation list primitive. Replaces cramped 2x2
 * nav grids so long German/Japanese labels (e.g. "Abonnements", "サブスクリプション")
 * never clip against the sidebar divider.
 */
export function navList(props: NavListProps): TemplateResult {
  const variant = props.variant ?? "secondary";
  const headingTooltip = props.headingTitle ?? props.heading;
  return html`<nav
    class="ui-nav ui-nav-${variant} ${props.className ?? ""}"
    aria-label=${props.ariaLabel}
  >
    ${props.heading
      ? html`<div class="ui-nav-heading">
          <span class="ui-nav-heading-text ui-truncate ui-truncate-1" title=${headingTooltip ?? nothing}>${props.heading}</span>
          ${props.headingAction && props.headingAction !== nothing ? props.headingAction : nothing}
        </div>`
      : nothing}
    <ul class="ui-nav-list" role="list">${props.items}</ul>
  </nav>`;
}

export interface SkeletonListProps {
  /** Number of placeholder rows (default 6). */
  rows?: number;
  /** Localized label, rendered as visually hidden text inside the status region so it is announced. */
  label: string;
  /** "table" renders single-bar 36px rows for the compact table; default is the two-line list shape. */
  shape?: "list" | "table";
}

/**
 * Loading placeholder for list panes: rows match the list (76px) or table (36px) rhythm and keep the
 * checkbox gutter, so content swaps in without layout shift. The label is a visually hidden text node
 * inside role="status" (announced; the decorative bars are aria-hidden).
 */
export function skeletonList(props: SkeletonListProps): TemplateResult {
  const rows = Array.from({ length: props.rows ?? 6 }, (_, i) => i);
  const shapeClass = props.shape === "table" ? "is-table" : "";
  return html`<div class="ui-skeleton-list ${shapeClass}" role="status">
    <span class="ui-visually-hidden">${props.label}</span>
    ${rows.map(
      (i) => html`<div class="ui-skeleton-row" aria-hidden="true">
        <span class="ui-skeleton-bar ui-skeleton-title" data-w=${String(i % 3)}></span>
        <span class="ui-skeleton-bar ui-skeleton-meta" data-w=${String((i + 1) % 3)}></span>
      </div>`,
    )}
  </div>`;
}

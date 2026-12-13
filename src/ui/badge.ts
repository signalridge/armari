import { html, nothing, type TemplateResult } from "lit-html";
import { icon, type IconName } from "./icons";

export type BadgeTone = "default" | "accent" | "unread" | "agent" | "ok" | "warn" | "danger";

export interface BadgeProps {
  label: string | TemplateResult;
  tone?: BadgeTone;
  iconName?: IconName;
  /** Render a small status dot before the label. */
  dot?: boolean;
  /** Optional hover tooltip; defaults to string `label` when `truncate` is enabled. */
  title?: string;
  /** Clamp width with ellipsis when labels can be long (e.g. venue badges). */
  truncate?: boolean;
  className?: string;
}

/**
 * Compact status or metadata badge. Danger badges always include the `circle-x`
 * icon per UI v2 accessibility rules (color is never the sole danger signal).
 */
export function badge(props: BadgeProps): TemplateResult {
  const tone = props.tone ?? "default";
  const toneClass = tone === "default" ? "" : `ui-badge-${tone}`;
  const truncClass = props.truncate ? "ui-badge-truncate" : "";
  const effectiveIcon: IconName | undefined =
    props.iconName ?? (tone === "danger" ? "circle-x" : undefined);
  const tooltip =
    props.title ?? (props.truncate && typeof props.label === "string" ? props.label : undefined);

  return html`<span
    class="ui-badge ${toneClass} ${truncClass} ${props.className ?? ""}"
    title=${tooltip ?? nothing}
  >
    ${props.dot ? html`<span class="ui-badge-dot" aria-hidden="true"></span>` : nothing}
    ${effectiveIcon ? icon(effectiveIcon, 12) : nothing}
    <span class=${props.truncate ? "ui-truncate ui-truncate-1" : ""}>${props.label}</span>
  </span>`;
}

export type CountTone = "default" | "accent" | "unread";

export interface CountBadgeProps {
  count: number | null | undefined;
  tone?: CountTone;
  /** Cap display at `max+` (e.g. 99 -> "99+"). */
  max?: number;
  /** Hide zero and negative counts when true (default true, per components.md §3.8). */
  hideZero?: boolean;
  /** Legacy alias inverse of `hideZero`; when true, renders "0". */
  showZero?: boolean;
  ariaLabel?: string;
  /** Native tooltip, for counts whose meaning needs a hint. */
  title?: string;
  className?: string;
}

/**
 * Consistent tabular-numeral count pill. Hides zero by default so empty lists,
 * tabs, and sidebar rows stay visually calm.
 */
export function countBadge(props: CountBadgeProps): TemplateResult | typeof nothing {
  const hideZero = props.showZero ? false : (props.hideZero ?? true);
  if (props.count == null || !Number.isFinite(props.count) || (props.count <= 0 && hideZero)) {
    return nothing;
  }
  const count = Math.max(0, Math.trunc(props.count));
  const text = props.max !== undefined && count > props.max ? `${props.max}+` : String(count);
  const tone = props.tone ?? "default";
  const toneClass = tone === "default" ? "" : `ui-count-${tone}`;

  return html`<span
    class="ui-count ${toneClass} ${props.className ?? ""}"
    data-ui="count-badge"
    aria-label=${props.ariaLabel ?? nothing}
    title=${props.title ?? nothing}
  >${text}</span>`;
}

export type TagDotIndex = 1 | 2 | 3 | 4 | 5 | 6;

export interface TagProps {
  label: string;
  tone?: BadgeTone;
  /** Optional tag color dot (1..6 mapped to --tag-1..--tag-6). */
  colorIndex?: TagDotIndex;
  selected?: boolean;
  disabled?: boolean;
  removable?: boolean;
  /** Localized accessible label for the remove button (required when `removable` is true). */
  removeLabel?: string;
  title?: string;
  className?: string;
  onClick?: (e: MouseEvent) => void;
  onRemove?: (e: MouseEvent) => void;
}

/**
 * Tag / Chip primitive for paper tags, filters, and removable tokens.
 * Supports ellipsis truncation with full-text tooltip, optional color dot, and removal.
 */
export function tag(props: TagProps): TemplateResult {
  const tone = props.tone ?? "default";
  const toneClass = tone === "default" ? "" : `ui-tag-${tone}`;
  const selClass = props.selected ? "is-selected" : "";
  const disClass = props.disabled ? "is-disabled" : "";
  const dotClass = props.colorIndex ? `ui-tag-dot-${props.colorIndex}` : "";
  const tooltip = props.title ?? props.label;

  const content = html`
    ${props.colorIndex ? html`<span class="ui-tag-dot ${dotClass}" aria-hidden="true"></span>` : nothing}
    <span class="ui-tag-label ui-truncate ui-truncate-1" title=${tooltip}>${props.label}</span>
  `;

  if (props.onClick && !props.removable) {
    return html`<button
      type="button"
      class="ui-tag is-interactive ${toneClass} ${selClass} ${disClass} ${props.className ?? ""}"
      ?disabled=${Boolean(props.disabled)}
      aria-pressed=${props.selected === undefined ? nothing : props.selected ? "true" : "false"}
      title=${tooltip}
      @click=${props.onClick}
    >${content}</button>`;
  }

  return html`<span
    class="ui-tag ${toneClass} ${selClass} ${disClass} ${props.className ?? ""}"
    title=${tooltip}
  >
    ${props.onClick
      ? html`<button
          type="button"
          class="ui-tag-main"
          ?disabled=${Boolean(props.disabled)}
          aria-pressed=${props.selected === undefined ? nothing : props.selected ? "true" : "false"}
          @click=${props.onClick}
        >${content}</button>`
      : content}
    ${props.removable
      ? html`<button
          type="button"
          class="ui-tag-remove"
          ?disabled=${Boolean(props.disabled)}
          aria-label=${props.removeLabel ?? props.label}
          title=${props.removeLabel ?? props.label}
          @click=${(e?: MouseEvent) => {
            e?.stopPropagation?.();
            props.onRemove?.(e as MouseEvent);
          }}
        >${icon("x", 12)}</button>`
      : nothing}
  </span>`;
}

export interface KeycapProps {
  /** Single key label (e.g. "⌘K") or key chord parts (e.g. ["⌘", "⇧", "P"]). */
  keys: string | readonly string[];
  className?: string;
}

/**
 * Readable keyboard shortcut keycap sized to body-small with consistent width
 * and high-contrast ink/surface pairing.
 */
export function keycap(props: KeycapProps): TemplateResult {
  if (typeof props.keys === "string") {
    return html`<kbd class="ui-keycap ${props.className ?? ""}">${props.keys}</kbd>`;
  }
  return html`<span class="ui-keycap-group ${props.className ?? ""}">
    ${props.keys.map((k) => html`<kbd class="ui-keycap">${k}</kbd>`)}
  </span>`;
}

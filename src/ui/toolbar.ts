import { html, nothing, render, type TemplateResult } from "lit-html";
import { AsyncDirective, directive, PartType, type ChildPart } from "lit-html/async-directive.js";
import { button, iconButton, menuPopover, type ButtonVariant, type MenuItem } from "./controls";
import type { IconName } from "./icons";

export interface ToolbarActionItem {
  id: string;
  label: string;
  iconName?: IconName;
  variant?: ButtonVariant;
  active?: boolean;
  checked?: boolean;
  disabled?: boolean;
  danger?: boolean;
  /**
   * Overflow priority (higher stays visible longer; default 0).
   * Pinned core items can use `priority >= 10` or `pinned: true`.
   */
  priority?: number;
  /** Never collapse this item into the overflow menu. */
  pinned?: boolean;
  /** Render only the icon with a tooltip when toolbar collapses to Stage 1 / compact mode (default true). */
  iconOnlyWhenCompact?: boolean;
  /** Render a vertical divider before this item when preceded by another visible item (auto-suppressed if orphaned). */
  dividerBefore?: boolean;
  title?: string;
  onSelect: () => void;
}

export interface ToolbarPartition {
  visible: ToolbarActionItem[];
  overflow: ToolbarActionItem[];
}

export interface ToolbarLayoutOptions {
  /** Available inline width in px for the action items area. */
  availableWidth: number;
  /** Natural full (icon + label) width of each item in px, indexed parallel to `items`. */
  itemWidths: readonly number[];
  /** Width of a collapsed icon-only button in px (default 28). */
  iconWidth?: number;
  /** Width of the `⋯` overflow menu trigger button in px (default 28). */
  overflowTriggerWidth?: number;
  /** Gap between adjacent toolbar items in px (default 8). */
  gapPx?: number;
  /** Width of a vertical divider element in px (default 1). */
  dividerWidthPx?: number;
  /** Subpixel hysteresis buffer to prevent ResizeObserver oscillation (default 2). */
  hysteresisPx?: number;
}

export interface ToolbarLayoutResult extends ToolbarPartition {
  /** 0 = full icon+label, 1 = icon-only with tooltips, 2 = icon-only + overflow menu. */
  stage: 0 | 1 | 2;
  /** Whether inline buttons should collapse labels to icons with tooltips. */
  compact: boolean;
}

/**
 * Deterministic 3-stage, oscillation-free toolbar layout solver (P16 / P17 / §3.4):
 * - Stage 0: full icon + label buttons fit within `availableWidth - hysteresisPx`.
 * - Stage 1: items with icons collapse to icon-only + tooltip (`compact: true`).
 * - Stage 2: lowest-priority non-pinned items spill right-to-left into the `⋯`
 *   overflow menu until the remaining items + overflow button fit cleanly.
 */
export function computeToolbarLayout(
  items: readonly ToolbarActionItem[],
  opts: ToolbarLayoutOptions,
): ToolbarLayoutResult {
  if (items.length === 0) {
    return { stage: 0, compact: false, visible: [], overflow: [] };
  }
  const gap = opts.gapPx ?? 8;
  const iconW = opts.iconWidth ?? 28;
  const moreW = opts.overflowTriggerWidth ?? 28;
  const dividerW = opts.dividerWidthPx ?? 1;
  const budget = Math.max(0, Math.round(opts.availableWidth) - (opts.hysteresisPx ?? 2));

  const fullWidth = (idx: number) => Math.max(iconW, Math.round(opts.itemWidths[idx] ?? iconW));
  const compactWidth = (item: ToolbarActionItem, idx: number) =>
    item.iconName && item.iconOnlyWhenCompact !== false ? iconW : fullWidth(idx);

  const measureRow = (entries: Array<{ item: ToolbarActionItem; width: number }>, includeMore: boolean): number => {
    const widths: number[] = [];
    for (let i = 0; i < entries.length; i++) {
      const entry = entries[i]!;
      if (entry.item.dividerBefore && i > 0) {
        widths.push(dividerW);
      }
      widths.push(entry.width);
    }
    if (includeMore) widths.push(moreW);
    return widths.reduce((acc, w) => acc + w, 0) + Math.max(0, widths.length - 1) * gap;
  };

  // Stage 0: everything fits at full width.
  const allFull = items.map((item, i) => ({ item, width: fullWidth(i) }));
  if (measureRow(allFull, false) <= budget) {
    return { stage: 0, compact: false, visible: [...items], overflow: [] };
  }

  // Stage 1: collapse icon-capable items to icon-only + tooltip.
  const allCompact = items.map((item, i) => ({ item, width: compactWidth(item, i) }));
  if (measureRow(allCompact, false) <= budget) {
    return { stage: 1, compact: true, visible: [...items], overflow: [] };
  }

  // Stage 2: spill lowest-priority non-pinned items (right-to-left tie break) into overflow menu.
  const hiddenIndices = new Set<number>();
  const spillOrder = items
    .map((item, index) => ({ item, index, prio: item.priority ?? 0 }))
    .filter((entry) => !entry.item.pinned)
    .sort((a, b) => (a.prio !== b.prio ? a.prio - b.prio : b.index - a.index));

  for (const entry of spillOrder) {
    hiddenIndices.add(entry.index);
    const visEntries = items
      .map((item, i) => (hiddenIndices.has(i) ? null : { item, width: compactWidth(item, i) }))
      .filter((e): e is { item: ToolbarActionItem; width: number } => e !== null);
    if (measureRow(visEntries, true) <= budget) {
      break;
    }
  }

  const visible: ToolbarActionItem[] = [];
  const overflow: ToolbarActionItem[] = [];
  items.forEach((item, i) => {
    if (hiddenIndices.has(i)) overflow.push(item);
    else visible.push(item);
  });

  return { stage: 2, compact: true, visible, overflow };
}

/**
 * Deterministically partitions toolbar items into inline visible actions and
 * overflow menu actions without ever requiring horizontal scrolling.
 */
export function computeToolbarOverflow(
  items: readonly ToolbarActionItem[],
  maxVisible?: number,
): ToolbarPartition {
  if (maxVisible === undefined || maxVisible >= items.length) {
    return { visible: [...items], overflow: [] };
  }
  const cap = Math.max(0, Math.trunc(maxVisible));
  if (cap === 0) {
    const pinned = items.filter((item) => item.pinned);
    const rest = items.filter((item) => !item.pinned);
    return { visible: pinned, overflow: rest };
  }

  const indexed = items.map((item, index) => ({
    item,
    index,
    prio: item.pinned ? Number.POSITIVE_INFINITY : (item.priority ?? 0),
  }));
  const keepIndices = new Set(
    [...indexed]
      .sort((a, b) => (b.prio !== a.prio ? b.prio - a.prio : a.index - b.index))
      .slice(0, cap)
      .map((entry) => entry.index),
  );

  const visible: ToolbarActionItem[] = [];
  const overflow: ToolbarActionItem[] = [];
  for (const entry of indexed) {
    if (keepIndices.has(entry.index)) {
      visible.push(entry.item);
    } else {
      overflow.push(entry.item);
    }
  }
  return { visible, overflow };
}

export interface ToolbarProps {
  ariaLabel: string;
  /** Localized accessible label for the overflow menu trigger button. */
  overflowLabel: string;
  /** Leading slot (e.g. back button, breadcrumb, view title). */
  leading?: TemplateResult | typeof nothing;
  /** Center/main grow slot (e.g. SearchField). */
  center?: TemplateResult | typeof nothing;
  /** Action items eligible for inline display or automatic overflow menu collapse. */
  items?: readonly ToolbarActionItem[];
  /** Explicit extra items always placed in the overflow menu. */
  overflowItems?: readonly ToolbarActionItem[];
  /** Optional static maximum inline action items (bypasses ResizeObserver auto-layout when set). */
  maxVisible?: number;
  /** Force icon-only compact mode even when full labels would fit. */
  compact?: boolean;
  /** Trailing slot rendered after action items (e.g. primary CTA). */
  trailing?: TemplateResult | typeof nothing;
  /** Controlled open state of the overflow menu (uncontrolled if omitted). */
  overflowOpen?: boolean;
  onToggleOverflow?: () => void;
  onCloseOverflow?: () => void;
  /** Visual border/surface style. */
  bordered?: boolean;
  className?: string;
}

function renderFullItemButton(item: ToolbarActionItem): TemplateResult {
  return button({
    label: item.label,
    iconName: item.iconName,
    variant: item.variant ?? (item.danger ? "danger" : "ghost"),
    size: "sm",
    selected: item.active,
    disabled: item.disabled,
    title: item.title ?? item.label,
    onClick: () => item.onSelect(),
  });
}

function itemMeasureKey(item: ToolbarActionItem, docLang: string): string {
  return `${docLang}|${item.id}|${item.label}|${item.iconName ?? ""}|${item.variant ?? ""}|${item.danger ? "1" : "0"}`;
}

function renderToolbarContent(
  props: ToolbarProps,
  layout: ToolbarLayoutResult,
  overflowOpen: boolean,
  onToggleOverflow: () => void,
  onCloseOverflow: () => void,
): TemplateResult {
  const allOverflow = [...layout.overflow, ...(props.overflowItems ?? [])];
  const hasOverflow = allOverflow.length > 0;
  const hasActiveOverflow = allOverflow.some((item) => Boolean(item.active || item.checked));
  const menuItems: MenuItem[] = allOverflow.map((item) => ({
    id: item.id,
    label: item.label,
    checked: item.checked ?? item.active,
    disabled: item.disabled,
    danger: item.danger,
    onSelect: item.onSelect,
  }));

  return html`
    ${props.leading && props.leading !== nothing ? html`<div class="ui-toolbar-leading">${props.leading}</div>` : nothing}
    ${props.center && props.center !== nothing ? html`<div class="ui-toolbar-center">${props.center}</div>` : nothing}
    <div class="ui-toolbar-actions" data-toolbar-stage=${String(layout.stage)}>
      ${layout.visible.map((item, idx) => {
        // Orphan divider guard (P18): only render a divider between two visible items.
        const showDivider = Boolean(item.dividerBefore && idx > 0);
        const isIconOnly = Boolean(layout.compact && item.iconName && item.iconOnlyWhenCompact !== false);
        const btn = isIconOnly
          ? iconButton({
              iconName: item.iconName!,
              ariaLabel: item.label,
              title: item.title ?? item.label,
              size: "sm",
              active: item.active,
              disabled: item.disabled,
              onClick: () => item.onSelect(),
            })
          : renderFullItemButton(item);
        return html`${showDivider
          ? html`<span class="ui-toolbar-divider" role="separator" aria-orientation="vertical"></span>`
          : nothing}<span class="ui-toolbar-item-slot" data-toolbar-item-id=${item.id} data-toolbar-compact=${isIconOnly ? "1" : "0"}>${btn}</span>`;
      })}
      ${hasOverflow
        ? html`<div class="popover-anchor ui-toolbar-overflow">
            ${iconButton({
              iconName: "more-horizontal",
              ariaLabel: props.overflowLabel,
              title: props.overflowLabel,
              size: "sm",
              active: overflowOpen,
              ariaExpanded: overflowOpen,
              className: hasActiveOverflow ? "has-active-overflow" : "",
              onClick: () => onToggleOverflow(),
            })}
            ${hasActiveOverflow
              ? html`<span class="ui-toolbar-overflow-dot" aria-hidden="true"></span>`
              : nothing}
            ${menuPopover({
              open: overflowOpen,
              ariaLabel: props.overflowLabel,
              items: menuItems,
              onClose: () => onCloseOverflow(),
            })}
          </div>`
        : nothing}
      ${props.trailing && props.trailing !== nothing ? html`<div class="ui-toolbar-trailing">${props.trailing}</div>` : nothing}
    </div>
  `;
}

function layoutSignature(layout: ToolbarLayoutResult): string {
  return `${layout.stage}|${layout.compact ? 1 : 0}|${layout.visible.map((i) => i.id).join(",")}|${layout.overflow.map((i) => i.id).join(",")}`;
}

class ResponsiveToolbarDirective extends AsyncDirective {
  private host: HTMLElement | null = null;
  private observer: ResizeObserver | null = null;
  private lastProps: ToolbarProps | null = null;
  private naturalWidths = new Map<string, number>();
  private measuredLayout: ToolbarLayoutResult | null = null;
  private localOverflowOpen = false;
  private measureScheduled = false;
  private tightenPasses = 0;

  private resolveLayout(props: ToolbarProps): ToolbarLayoutResult {
    const items = props.items ?? [];
    if (props.maxVisible !== undefined) {
      const part = computeToolbarOverflow(items, props.maxVisible);
      const compact = Boolean(props.compact);
      const stage: 0 | 1 | 2 = part.overflow.length > 0 ? 2 : compact ? 1 : 0;
      return { stage, compact, visible: part.visible, overflow: part.overflow };
    }
    if (this.measuredLayout && items.length > 0) {
      // Re-bind fresh item objects from latest props onto the measured partition.
      const byId = new Map(items.map((item) => [item.id, item]));
      const visibleIds = new Set(this.measuredLayout.visible.map((i) => i.id));
      const overflowIds = new Set(this.measuredLayout.overflow.map((i) => i.id));
      const allKnown = items.every((i) => visibleIds.has(i.id) || overflowIds.has(i.id));
      if (allKnown) {
        const visible = items.filter((i) => visibleIds.has(i.id) && byId.has(i.id));
        const overflow = items.filter((i) => overflowIds.has(i.id) && byId.has(i.id));
        const compact = Boolean(props.compact || this.measuredLayout.compact);
        const stage: 0 | 1 | 2 = overflow.length > 0 ? 2 : compact ? 1 : 0;
        return { stage, compact, visible, overflow };
      }
    }
    const compact = Boolean(props.compact);
    return {
      stage: compact ? 1 : 0,
      compact,
      visible: [...items],
      overflow: [],
    };
  }

  private renderCurrent(props: ToolbarProps): TemplateResult {
    const layout = this.resolveLayout(props);
    const controlled = props.overflowOpen !== undefined;
    const isOpen = controlled ? Boolean(props.overflowOpen) : this.localOverflowOpen;
    const handleToggle = () => {
      if (controlled) {
        props.onToggleOverflow?.();
      } else {
        this.localOverflowOpen = !this.localOverflowOpen;
        if (this.lastProps) this.setValue(this.renderCurrent(this.lastProps));
      }
    };
    const handleClose = () => {
      if (controlled) {
        props.onCloseOverflow?.();
      } else if (this.localOverflowOpen) {
        this.localOverflowOpen = false;
        if (this.lastProps) this.setValue(this.renderCurrent(this.lastProps));
      }
    };
    return renderToolbarContent(props, layout, isOpen, handleToggle, handleClose);
  }

  render(props: ToolbarProps): TemplateResult {
    return this.renderCurrent(props);
  }

  override update(part: ChildPart, [props]: [ToolbarProps]): TemplateResult {
    this.lastProps = props;
    if (part.type === PartType.CHILD) {
      const parent = part.parentNode instanceof HTMLElement ? part.parentNode : null;
      if (parent !== this.host) {
        this.detachObserver();
        this.host = parent;
        this.attachObserver();
      }
      if (props.maxVisible === undefined && (props.items?.length ?? 0) > 0) {
        this.tightenPasses = 0;
        this.scheduleMeasure();
      } else if (props.maxVisible !== undefined) {
        this.measuredLayout = null;
      }
    }
    return this.renderCurrent(props);
  }

  private attachObserver(): void {
    if (!this.host || typeof ResizeObserver === "undefined") return;
    this.observer = new ResizeObserver(() => {
      this.tightenPasses = 0;
      this.scheduleMeasure();
    });
    this.observer.observe(this.host);
  }

  private detachObserver(): void {
    this.observer?.disconnect();
    this.observer = null;
  }

  private scheduleMeasure(): void {
    if (this.measureScheduled) return;
    this.measureScheduled = true;
    queueMicrotask(() => {
      this.measureScheduled = false;
      this.measureNow();
    });
  }

  private measureNaturalWidths(items: readonly ToolbarActionItem[]): number[] {
    if (!this.host || typeof document === "undefined") {
      return items.map((item) => Math.max(28, item.label.length * 8 + 28));
    }
    const docLang = document.documentElement.lang || "en";

    // Harvest any currently mounted full-width item buttons first.
    const slots = this.host.querySelectorAll<HTMLElement>('.ui-toolbar-item-slot[data-toolbar-compact="0"]');
    for (const slot of Array.from(slots)) {
      const id = slot.getAttribute("data-toolbar-item-id");
      const item = items.find((i) => i.id === id);
      if (!item) continue;
      const w = Math.ceil(slot.getBoundingClientRect().width);
      if (w > 0) this.naturalWidths.set(itemMeasureKey(item, docLang), w);
    }

    // Measure any uncached items via an off-screen probe so collapsed/renamed items stay exact.
    const uncached = items.filter((item) => !this.naturalWidths.has(itemMeasureKey(item, docLang)));
    if (uncached.length > 0 && document.body) {
      const probe = document.createElement("div");
      probe.setAttribute("aria-hidden", "true");
      probe.style.cssText =
        "position:fixed;top:-9999px;left:-9999px;visibility:hidden;pointer-events:none;display:inline-flex;align-items:center;gap:0;white-space:nowrap;";
      document.body.appendChild(probe);
      try {
        render(
          html`${uncached.map(
            (item) => html`<span data-probe-id=${item.id}>${renderFullItemButton(item)}</span>`,
          )}`,
          probe,
        );
        const probeNodes = probe.querySelectorAll<HTMLElement>("[data-probe-id]");
        for (let i = 0; i < uncached.length; i++) {
          const item = uncached[i]!;
          const node = probeNodes[i];
          const w = node ? Math.ceil(node.getBoundingClientRect().width) : 0;
          this.naturalWidths.set(itemMeasureKey(item, docLang), Math.max(28, w || item.label.length * 8 + 28));
        }
      } finally {
        probe.remove();
      }
    }

    return items.map((item) => this.naturalWidths.get(itemMeasureKey(item, docLang)) ?? 64);
  }

  private measureNow(extraTrimPx = 0): void {
    if (!this.isConnected || !this.host || !this.lastProps) return;
    const props = this.lastProps;
    const items = props.items ?? [];
    if (props.maxVisible !== undefined || items.length === 0) return;

    const hostWidth = this.host.clientWidth;
    if (hostWidth <= 0) return;

    const cs = typeof getComputedStyle === "function" ? getComputedStyle(this.host) : null;
    const padX = cs
      ? (Number.parseFloat(cs.paddingLeft) || 0) + (Number.parseFloat(cs.paddingRight) || 0)
      : 32;
    const hostGap = cs ? Number.parseFloat(cs.columnGap || cs.gap) || 12 : 12;

    const leadingEl = this.host.querySelector<HTMLElement>(":scope > .ui-toolbar-leading");
    const centerEl = this.host.querySelector<HTMLElement>(":scope > .ui-toolbar-center");
    const trailingEl = this.host.querySelector<HTMLElement>(":scope > .ui-toolbar-actions > .ui-toolbar-trailing");
    const actionsEl = this.host.querySelector<HTMLElement>(":scope > .ui-toolbar-actions");

    const actionsGap =
      actionsEl && typeof getComputedStyle === "function"
        ? Number.parseFloat(getComputedStyle(actionsEl).columnGap || getComputedStyle(actionsEl).gap) || 8
        : 8;

    const leadingW = leadingEl ? Math.ceil(leadingEl.getBoundingClientRect().width) : 0;
    const trailingW = trailingEl ? Math.ceil(trailingEl.getBoundingClientRect().width) : 0;
    const innerWidth = Math.max(0, hostWidth - padX);
    const centerReserve = centerEl ? Math.min(200, Math.max(120, Math.floor(innerWidth * 0.28))) : 0;

    let topSlots = 1; // actions
    if (leadingEl) topSlots += 1;
    if (centerEl) topSlots += 1;
    const topSlotGaps = Math.max(0, topSlots - 1) * hostGap;
    const trailingGap = trailingW > 0 ? actionsGap : 0;
    const extraOverflowReserve = (props.overflowItems?.length ?? 0) > 0 ? 28 + actionsGap : 0;

    const availableWidth = Math.max(
      0,
      innerWidth - leadingW - centerReserve - trailingW - topSlotGaps - trailingGap - extraOverflowReserve - extraTrimPx,
    );

    const itemWidths = this.measureNaturalWidths(items);
    let nextLayout = computeToolbarLayout(items, {
      availableWidth,
      itemWidths,
      iconWidth: 28,
      overflowTriggerWidth: 28,
      gapPx: actionsGap,
      dividerWidthPx: 1,
      hysteresisPx: 2,
    });

    if (props.compact && nextLayout.stage === 0) {
      nextLayout = { ...nextLayout, stage: 1, compact: true };
    }

    const prevSig = this.measuredLayout ? layoutSignature(this.measuredLayout) : "";
    const nextSig = layoutSignature(nextLayout);
    if (prevSig !== nextSig) {
      this.measuredLayout = nextLayout;
      this.host.classList.toggle("is-compact", nextLayout.compact);
      this.setValue(this.renderCurrent(props));
    }

    // Safety pass: if subpixel rounding or leading/trailing slots still overflow, tighten up to 2 passes.
    if (this.tightenPasses < 2 && this.host.scrollWidth > this.host.clientWidth) {
      const deficit = this.host.scrollWidth - this.host.clientWidth;
      this.tightenPasses += 1;
      queueMicrotask(() => this.measureNow(extraTrimPx + deficit + 4));
    }
  }

  override disconnected(): void {
    this.detachObserver();
  }

  override reconnected(): void {
    this.attachObserver();
    this.scheduleMeasure();
  }
}

const responsiveToolbarBody = directive(ResponsiveToolbarDirective);

/**
 * Non-scrolling horizontal toolbar primitive. Self-measures available inline width
 * via `ResizeObserver` and drives `computeToolbarLayout()` automatically (unless
 * `maxVisible` is explicitly set): collapses labels to icon-only with tooltips and
 * spills excess actions into a Top Layer `⋯` overflow menu, never scrolling horizontally.
 */
export function toolbar(props: ToolbarProps): TemplateResult {
  const compactClass = props.compact ? "is-compact" : "";
  const borderClass = props.bordered === false ? "" : "is-bordered";

  return html`<div
    role="toolbar"
    class="ui-toolbar ${compactClass} ${borderClass} ${props.className ?? ""}"
    aria-label=${props.ariaLabel}
  >${props.maxVisible !== undefined || typeof ResizeObserver === "undefined"
    ? renderToolbarContent(
        props,
        (() => {
          const part = computeToolbarOverflow(props.items ?? [], props.maxVisible);
          const compact = Boolean(props.compact);
          const stage: 0 | 1 | 2 = part.overflow.length > 0 ? 2 : compact ? 1 : 0;
          return { stage, compact, visible: part.visible, overflow: part.overflow };
        })(),
        Boolean(props.overflowOpen),
        () => props.onToggleOverflow?.(),
        () => props.onCloseOverflow?.(),
      )
    : responsiveToolbarBody(props)}</div>`;
}

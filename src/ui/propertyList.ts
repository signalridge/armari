import { html, nothing, type TemplateResult } from "lit-html";
import { countBadge } from "./badge";
import { icon, type IconName } from "./icons";

export interface FieldRowProps {
  /** Field label (top-aligned in the subgrid label column with min-width for DE/JA). */
  label: string;
  /** Optional leading icon in the label column. */
  labelIcon?: IconName;
  /** Optional non-zero count displayed inline beside the label (zero hidden). */
  labelCount?: number;
  /** Allow ultra-long labels exceeding the 40% subgrid cap to wrap cleanly instead of clipping (default true). */
  labelWrap?: boolean;
  /** Value content (wraps cleanly across lines without shifting label alignment). */
  value: string | TemplateResult;
  /** Optional helper/error description shown below the value. */
  description?: string | TemplateResult;
  /** Optional inline actions (e.g. copy button) aligned with the first line of the value. */
  actions?: TemplateResult | typeof nothing;
  /** Render the value in monospace tabular style (e.g. SHA-256, paths, citation keys). */
  mono?: boolean;
  /** Visual emphasis for interactive rows (settings / editable inspector rows). */
  interactive?: boolean;
  /** Explicit tooltip on the label if needed. */
  labelTitle?: string;
  className?: string;
}

/**
 * Single key-value row inside a `propertyList` / `fieldGrid`. Uses CSS `subgrid`
 * so all labels in the group share an adaptive column width (`minmax(112px, fit-content(40%))`),
 * always stays top-aligned with the first line of multi-line values, and wraps
 * ultra-long compound labels gracefully without clipping.
 */
export function fieldRow(props: FieldRowProps): TemplateResult {
  const interactiveClass = props.interactive ? "is-interactive" : "";
  const monoClass = props.mono ? "mono" : "";
  const labelWrapClass = props.labelWrap === false ? "is-nowrap" : "is-wrap";

  return html`<div
    class="ui-field-row ${interactiveClass} ${props.className ?? ""}"
    data-ui="field-row"
  >
    <dt class="ui-field-label ${labelWrapClass}" title=${props.labelTitle ?? props.label}>
      ${props.labelIcon ? icon(props.labelIcon, 12) : nothing}
      <span class="ui-field-label-text">${props.label}</span>
      ${props.labelCount !== undefined ? countBadge({ count: props.labelCount }) : nothing}
    </dt>
    <dd class="ui-field-value">
      <div class="ui-field-value-line">
        <div class="ui-field-value-main ${monoClass}">${props.value}</div>
        ${props.actions && props.actions !== nothing ? html`<div class="ui-field-actions">${props.actions}</div>` : nothing}
      </div>
      ${props.description ? html`<div class="ui-field-desc">${props.description}</div>` : nothing}
    </dd>
  </div>`;
}

export interface PropertyListProps {
  rows: Array<TemplateResult | typeof nothing>;
  /** Optional divider line between rows (default false for frameless inspector look). */
  divided?: boolean;
  /** Optional compact row spacing for dense inspectors. */
  compact?: boolean;
  ariaLabel?: string;
  className?: string;
}

/**
 * Frameless two-column `<dl>` subgrid property table (`FieldGrid`) for metadata
 * inspectors, settings summaries, and detail drawers.
 */
export function propertyList(props: PropertyListProps): TemplateResult {
  const divClass = props.divided ? "is-divided" : "";
  const compactClass = props.compact ? "is-compact" : "";

  return html`<dl
    class="ui-prop-list ${divClass} ${compactClass} ${props.className ?? ""}"
    aria-label=${props.ariaLabel ?? nothing}
  >${props.rows}</dl>`;
}

/** Alias matching FieldGrid naming in design-system documentation. */
export const fieldGrid = propertyList;

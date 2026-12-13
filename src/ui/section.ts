import { html, nothing, type TemplateResult } from "lit-html";

export interface SectionProps {
  title?: string | TemplateResult;
  ariaLabel?: string;
  subtitle?: string | TemplateResult;
  actions?: TemplateResult | typeof nothing;
  children: TemplateResult | TemplateResult[];
  headingLevel?: 2 | 3 | 4;
  id?: string;
  className?: string;
}

/**
 * Semantic content section with an optional heading bar (title, optional subtitle,
 * trailing actions) and generous vertical breathing room between groups.
 */
export function section(props: SectionProps): TemplateResult {
  const level = props.headingLevel ?? 3;
  const hasTitle = Boolean(props.title && props.title !== "");
  const hasActions = Boolean(props.actions && props.actions !== nothing);
  const hasHeader = hasTitle || Boolean(props.subtitle) || hasActions;
  const headingId = hasTitle && props.id ? `${props.id}-heading` : undefined;
  const titleEl = !hasTitle
    ? nothing
    : level === 2
      ? html`<h2 id=${headingId ?? nothing} class="ui-section-title">${props.title}</h2>`
      : level === 4
        ? html`<h4 id=${headingId ?? nothing} class="ui-section-title">${props.title}</h4>`
        : html`<h3 id=${headingId ?? nothing} class="ui-section-title">${props.title}</h3>`;

  return html`<section
    id=${props.id ?? nothing}
    class="ui-section ${props.className ?? ""}"
    aria-labelledby=${headingId ?? nothing}
    aria-label=${!headingId && props.ariaLabel ? props.ariaLabel : nothing}
  >
    ${hasHeader
      ? html`<div class="ui-section-header">
          <div class="ui-section-heading">
            ${titleEl}
            ${props.subtitle ? html`<div class="ui-section-subtitle">${props.subtitle}</div>` : nothing}
          </div>
          ${hasActions ? html`<div class="ui-section-actions">${props.actions}</div>` : nothing}
        </div>`
      : nothing}
    <div class="ui-section-body">${props.children}</div>
  </section>`;
}

export type CardTone = "default" | "subtle" | "chrome" | "accent" | "warn" | "danger";
export type CardPadding = "none" | "sm" | "md" | "lg";

export interface CardProps {
  children: TemplateResult | TemplateResult[];
  header?: TemplateResult | typeof nothing;
  footer?: TemplateResult | typeof nothing;
  tone?: CardTone;
  padding?: CardPadding;
  /** Adds hairline separators between direct children (for settings groups). */
  divided?: boolean;
  className?: string;
}

/**
 * Flat architectural container surface (1px subtle hairline, zero drop-shadow)
 * for grouped settings rows, callouts, and structured panels.
 */
export function card(props: CardProps): TemplateResult {
  const tone = props.tone ?? "default";
  const padding = props.padding ?? "md";
  const toneClass = tone === "default" ? "" : `ui-card-${tone}`;
  const padClass = `ui-card-pad-${padding}`;
  const divClass = props.divided ? "is-divided" : "";

  return html`<div class="ui-card ${toneClass} ${padClass} ${divClass} ${props.className ?? ""}">
    ${props.header && props.header !== nothing ? html`<div class="ui-card-header">${props.header}</div>` : nothing}
    <div class="ui-card-body">${props.children}</div>
    ${props.footer && props.footer !== nothing ? html`<div class="ui-card-footer">${props.footer}</div>` : nothing}
  </div>`;
}

import { html, nothing, type TemplateResult } from "lit-html";
import { iconButton } from "../../../ui/controls";
import { useMessages } from "../../../i18n/i18n";
import type { LayoutMode } from "./layout";

export interface GraphLegendProps {
  mode: LayoutMode;
  minYear: number;
  maxYear: number;
  /** Some years are older than `minYear` and share the first ramp stop. */
  clampedBelow: boolean;
  open: boolean;
  onToggle(open: boolean): void;
}

/** Collapsible legend: year ramp, size, seed ring, filled/outlined, arrow direction (colour is never the only cue). */
export function renderGraphLegend(opts: GraphLegendProps): TemplateResult {
  const { m } = useMessages();
  const hasYears = opts.maxYear > 0;
  // One distinct year: a "2017 — 2017" ramp is noise, so show the year alone.
  const singleYear = opts.minYear === opts.maxYear && !opts.clampedBelow;
  // The timeline keeps its legend short so it never covers the lower axis.
  const full = opts.mode !== "timeline";
  return html`<aside class="graph-legend" data-open=${opts.open ? "true" : "false"} aria-label=${m.graphLegendTitle()}>
    <div class="graph-legend-head">
      <p class="graph-legend-title">${m.graphLegendTitle()}</p>
      ${iconButton({
        iconName: opts.open ? "chevron-down" : "chevron-up",
        size: "sm",
        ariaLabel: opts.open ? m.graphLegendHide() : m.graphLegendShow(),
        title: opts.open ? m.graphLegendHide() : m.graphLegendShow(),
        ariaExpanded: opts.open,
        onClick: () => opts.onToggle(!opts.open),
      })}
    </div>
    ${opts.open
      ? html`<div class="graph-legend-body">
          ${hasYears
            ? singleYear
              ? html`<div class="graph-legend-years" aria-label=${m.graphLegendYear()}>
                  <span class="tnum">${opts.maxYear}</span>
                </div>`
              : html`<div class="graph-legend-years" aria-label=${m.graphLegendYear()}>
                  <span class="tnum">${opts.clampedBelow ? "≤ " : ""}${opts.minYear}</span>
                  <span class="graph-ramp" aria-hidden="true"></span>
                  <span class="tnum">${opts.maxYear}</span>
                </div>`
            : nothing}
          ${full
            ? html`<p class="graph-legend-note"><span class="graph-dot is-filled graph-dot-sm" aria-hidden="true"></span><span class="graph-dot is-filled graph-dot-lg" aria-hidden="true"></span>${m.graphLegendSize()}</p>
                <p class="graph-legend-note"><span class="graph-dot is-filled is-seed" aria-hidden="true"></span>${m.graphLegendSeed()}</p>`
            : nothing}
          <p class="graph-legend-note"><span class="graph-dot is-filled" aria-hidden="true"></span>${m.graphLegendInLibrary()}</p>
          <p class="graph-legend-note"><span class="graph-dot is-hollow" aria-hidden="true"></span>${m.graphLegendExternal()}</p>
          ${full
            ? html`<p class="graph-legend-note"><span class="graph-arrow" aria-hidden="true">→</span>${m.graphLegendArrow()}</p>`
            : nothing}
        </div>`
      : nothing}
  </aside>`;
}

import { html, nothing, type TemplateResult } from "lit-html";
import type { ServiceCapabilities } from "../../../api/ops.gen";
import type { useMessages } from "../../../i18n/i18n";
import { fieldRow } from "../../../ui/propertyList";

type Messages = ReturnType<typeof useMessages>["m"];

/** The label of one feature key a parser service lists in `provides`. */
export function capabilityLabel(m: Messages, key: string): string {
  switch (key) {
    case "metadata":
      return m.settingsParserCapMetadata();
    case "authors":
      return m.settingsParserCapAuthors();
    case "abstract":
      return m.settingsParserCapAbstract();
    case "references":
      return m.settingsParserCapReferences();
    case "references_raw":
      return m.settingsParserCapReferencesRaw();
    case "sections":
      return m.settingsParserCapSections();
    case "tables":
      return m.settingsParserCapTables();
    case "formulas_latex":
      return m.settingsParserCapFormulasLatex();
    case "formulas":
      return m.settingsParserCapFormulas();
    case "figures":
      return m.settingsParserCapFigures();
    case "code":
      return m.settingsParserCapCode();
    case "charts":
      return m.settingsParserCapCharts();
    case "footnotes":
      return m.settingsParserCapFootnotes();
    case "ocr":
      return m.settingsParserCapOcr();
    default:
      return key;
  }
}

function coordsLabel(m: Messages, coords: string | undefined): string {
  switch (coords) {
    case "sentence":
      return m.settingsParserCoordsSentence();
    case "block":
      return m.settingsParserCoordsBlock();
    default:
      return m.settingsParserCoordsNone();
  }
}

/** One line: "Tables, Sections, ... · Positions: per block". */
export function formatCapabilities(m: Messages, caps: ServiceCapabilities): string {
  const features = (caps.provides ?? []).map((k) => capabilityLabel(m, k)).join(", ");
  return `${features} · ${m.settingsParserCoordsLabel()}: ${coordsLabel(m, caps.coords)}`;
}

/** The engine line: the pipeline or model the probe found behind the address. */
export function formatEngine(caps: ServiceCapabilities): string {
  const parts = [caps.engine, caps.model].filter((p): p is string => Boolean(p));
  return Array.from(new Set(parts)).join(" · ");
}

/**
 * The "Provides" row of a parser section: what the service gives armari, how
 * precise its positions are, and whether the service said so itself. `unreachable`
 * says the last probe of a service the user runs got no answer.
 */
export function capabilitiesRow(
  m: Messages,
  caps: ServiceCapabilities | undefined | null,
  unreachable = false,
): TemplateResult {
  if (!caps || !(caps.provides ?? []).length) {
    return fieldRow({
      label: m.settingsParserProvidesLabel(),
      value: html`<span class="set-desc" data-testid="parser-caps-empty">${
        unreachable ? m.settingsParserProvidesUnreachable() : m.settingsParserProvidesNone()
      }</span>`,
    });
  }
  const engine = formatEngine(caps);
  return fieldRow({
    label: m.settingsParserProvidesLabel(),
    value: html`<span data-testid="parser-caps">${formatCapabilities(m, caps)}</span>`,
    description: html`${engine ? html`${m.settingsParserEngineLabel()}: <span class="mono">${engine}</span> · ` : nothing}${
      caps.source === "probe" ? m.settingsParserCapsSourceProbe() : m.settingsParserCapsSourceStatic()
    }`,
  });
}

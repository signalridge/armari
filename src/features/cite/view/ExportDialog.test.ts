import { afterEach, describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { exportStore } from "../state/export";
import { parseSafeCslInline, renderExportDialog } from "./ExportDialog";

function renderTemplateToText(tpl: unknown): string {
  if (tpl == null || typeof tpl === "symbol") return "";
  if (typeof tpl === "string" || typeof tpl === "number" || typeof tpl === "boolean") {
    return String(tpl);
  }
  if (Array.isArray(tpl)) return tpl.map(renderTemplateToText).join("");
  if (typeof tpl === "object") {
    const maybe = tpl as Partial<TemplateResult> & {
      strings?: readonly string[];
      values?: unknown[];
    };
    if (Array.isArray(maybe.strings)) {
      let out = "";
      for (let i = 0; i < maybe.strings.length; i++) {
        out += maybe.strings[i] ?? "";
        if (maybe.values && i < maybe.values.length) {
          out += renderTemplateToText(maybe.values[i]);
        }
      }
      return out;
    }
  }
  return "";
}

describe("ExportDialog CSL formatted citation preview", () => {
  const initialExport = exportStore.get();

  afterEach(() => {
    exportStore.set(initialExport);
  });

  test("renders nested numeric CSL styles (GB/T 7714-2015 and IEEE) with full citation body and zero raw div tags", () => {
    const numericCslHtml = [
      '<div class="csl-bib-body">',
      '  <div class="csl-entry"><div class="csl-left-margin">[1]</div><div class="csl-right-inline">VASWANI A, SHAZEER N, PARMAR N, et al. Attention Is All You Need[C]//<i>Advances in Neural Information Processing Systems</i>. 2017: 5998-6008.</div></div>',
      '  <div class="csl-entry"><div class="csl-left-margin">[2]</div><div class="csl-right-inline">HU J E, SHEN Y, WALLIS P, et al. LoRA: Low-Rank Adaptation of Large Language Models[EB/OL]. arXiv, 2022.</div></div>',
      "</div>",
    ].join("\n");

    exportStore.update((s) => ({
      ...s,
      open: true,
      tab: "formatted",
      cslStyle: "gb-t-7714-2015-numeric",
      count: 2,
      loading: false,
      error: null,
      html: numericCslHtml,
      text: "[1] VASWANI A...\n[2] HU J E...",
    }));

    const rendered = renderTemplateToText(renderExportDialog());
    expect(rendered).not.toContain('class="csl-left-margin"');
    expect(rendered).not.toContain('class="csl-right-inline"');
    expect(rendered).not.toContain('class="csl-entry"');
    expect(rendered).toContain("[1]");
    expect(rendered).toContain("VASWANI A, SHAZEER N, PARMAR N");
    expect(rendered).toContain("<em>Advances in Neural Information Processing Systems</em>");
    expect(rendered).toContain("[2]");
    expect(rendered).toContain("LoRA: Low-Rank Adaptation of Large Language Models");
  });

  test("parseSafeCslInline strips csl-left-margin / csl-right-inline div wrappers cleanly with spacing", () => {
    const segs = parseSafeCslInline(
      '<div class="csl-left-margin">[1]</div><div class="csl-right-inline">Devlin, J. (2018). <i>BERT</i>.</div>',
    );
    const plain = segs.map((s) => s.text).join("");
    expect(plain).toBe("[1] Devlin, J. (2018). BERT.");
    expect(segs.some((s) => s.italic && s.text === "BERT")).toBe(true);
  });
});

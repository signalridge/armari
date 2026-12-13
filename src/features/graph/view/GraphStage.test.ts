import { describe, expect, test } from "bun:test";
import type { TemplateResult } from "lit-html";
import { renderGraphStage } from "./GraphStage";

interface DirectiveResult {
  values?: unknown[];
  _$litDirective$?: unknown;
}

/** The first `ref()` directive value found among a template's bound values. */
function refCallback(tpl: TemplateResult): unknown {
  for (const v of tpl.values as unknown[]) {
    const d = v as DirectiveResult;
    if (d && typeof d === "object" && d._$litDirective$ && Array.isArray(d.values) && typeof d.values[0] === "function") {
      return d.values[0];
    }
  }
  return undefined;
}

describe("graph stage", () => {
  test("the canvas ref callback is identical on every render (a new one would tear the canvas down)", () => {
    const first = refCallback(renderGraphStage());
    expect(typeof first).toBe("function");
    for (let i = 0; i < 5; i++) expect(refCallback(renderGraphStage())).toBe(first);
  });
});

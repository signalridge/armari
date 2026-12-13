import { describe, expect, test } from "bun:test";
import { renderTemplateToString } from "../../../shell/components.testkit";
import { renderGraphLegend } from "./GraphLegend";

const base = { mode: "map" as const, clampedBelow: false, open: true, onToggle: () => {} };

describe("GraphLegend year range", () => {
  test("a single year renders once, without a ramp", () => {
    const out = renderTemplateToString(renderGraphLegend({ ...base, minYear: 2017, maxYear: 2017 }));
    expect(out.match(/2017/g)).toHaveLength(1);
    expect(out).not.toContain("graph-ramp");
  });

  test("a year span renders both ends and the ramp", () => {
    const out = renderTemplateToString(renderGraphLegend({ ...base, minYear: 2010, maxYear: 2021 }));
    expect(out).toContain("2010");
    expect(out).toContain("2021");
    expect(out).toContain("graph-ramp");
  });
});

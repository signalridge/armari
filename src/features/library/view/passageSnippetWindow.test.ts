import { describe, expect, test } from "bun:test";
import { flattenTemplate } from "../../reader/view/dom.testkit";
import { renderPassageHitRow } from "./libraryRows";

describe("passage hit row", () => {
  test("a match late in a long passage is windowed so the one-line snippet shows it", () => {
    const text = `${"lorem ipsum dolor sit amet ".repeat(8)}NEEDLE tail`;
    const start = text.indexOf("NEEDLE");
    const hit = {
      paperId: "p1",
      title: "T",
      text,
      highlights: [[start, start + 6]],
      kind: "chunk",
    } as never;
    const out = flattenTemplate(renderPassageHitRow(hit, "k", false, false) as never);
    const values = out.values.filter((v): v is string => typeof v === "string");
    // The visible text starts with an ellipsis and a short lead, then the highlighted match.
    const lead = values.find((v) => v.startsWith("\u2026"));
    expect(lead).toBeDefined();
    expect(Array.from(lead ?? "").length).toBeLessThanOrEqual(26);
    expect(values).toContain("NEEDLE");
  });
});

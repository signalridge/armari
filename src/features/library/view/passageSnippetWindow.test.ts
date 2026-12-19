import { describe, expect, test } from "bun:test";
import { flattenTemplate } from "../../reader/view/dom.testkit";
import { renderPaperHitRow } from "./libraryRows";

describe("paper search hit row snippet window", () => {
  test("a match late in a long snippet is windowed so the one-line snippet shows it", () => {
    const text = `${"lorem ipsum dolor sit amet ".repeat(8)}NEEDLE tail`;
    const start = text.indexOf("NEEDLE");
    const hit = {
      paperId: "p1",
      title: "T",
      authors: ["A"],
      score: 1,
      snippets: [
        {
          text,
          highlights: [[start, start + 6]],
          kind: "body",
          locator: { attachmentId: "att-1", page: 2 },
        },
      ],
    } as never;
    const out = flattenTemplate(renderPaperHitRow(hit, "k", false, false) as never);
    const values = out.values.filter((v): v is string => typeof v === "string");
    // The visible text starts with an ellipsis and a short lead, then the highlighted match.
    const lead = values.find((v) => v.startsWith("\u2026"));
    expect(lead).toBeDefined();
    expect(Array.from(lead ?? "").length).toBeLessThanOrEqual(26);
    expect(values).toContain("NEEDLE");
  });
});

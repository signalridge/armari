import { describe, expect, test } from "bun:test";
import { buildHighlightSlices, windowSnippetAroundHit } from "./sanitizer";

const marked = (text: string, hl?: number[][]) =>
  buildHighlightSlices(text, hl)
    .filter((s) => s.mark)
    .map((s) => s.text);

describe("windowSnippetAroundHit", () => {
  test("keeps a short-lead snippet untouched", () => {
    const hl = [[3, 6]];
    expect(windowSnippetAroundHit("abc def ghi", hl)).toEqual({ text: "abc def ghi", highlights: hl });
  });

  test("starts shortly before a late match and shifts the highlight onto the same characters", () => {
    const text = `${"x".repeat(60)}needle and more`;
    const w = windowSnippetAroundHit(text, [[60, 66]]);
    expect(w.text.startsWith("…")).toBe(true);
    expect(marked(w.text, w.highlights)).toEqual(["needle"]);
  });

  test("CJK highlight offsets are rune offsets of the original text, layout gaps included", () => {
    const text = `${"前文".repeat(30)}曲 面求交算法的评 价`;
    const start = Array.from(text).indexOf("曲");
    const hl = [[start, start + 4]];
    expect(marked(text, hl)).toEqual(["曲 面求"]);
    const w = windowSnippetAroundHit(text, hl);
    expect(marked(w.text, w.highlights)).toEqual(["曲 面求"]);
  });

  test("astral characters count as one rune", () => {
    const text = `${"😀".repeat(40)}hit`;
    const w = windowSnippetAroundHit(text, [[40, 43]]);
    expect(marked(w.text, w.highlights)).toEqual(["hit"]);
  });
});

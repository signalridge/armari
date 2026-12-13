import { describe, expect, test } from "bun:test";
import { focusClickedRow } from "./listFocus";

function fakeClick(targetClosest: unknown) {
  const calls: unknown[] = [];
  const row = { focus: (o: unknown) => calls.push(o) };
  const target = { closest: () => targetClosest };
  return { calls, e: { currentTarget: row, target } as unknown as MouseEvent };
}

describe("focusClickedRow", () => {
  test("a click on a row focuses the row without scrolling", () => {
    const { calls, e } = fakeClick(null);
    focusClickedRow(e);
    expect(calls).toEqual([{ preventScroll: true }]);
  });

  test("a click on a text field or button inside the row keeps its own focus", () => {
    const { calls, e } = fakeClick({});
    focusClickedRow(e);
    expect(calls).toEqual([]);
  });
});

import { describe, expect, test } from "bun:test";
import { timelineAxisEmpty, type SceneNode } from "./scene";

const node = (yValue: number): SceneNode => ({ yValue }) as unknown as SceneNode;

describe("timelineAxisEmpty", () => {
  test("an axis with no citation or connection data is empty, so no ticks or caption are drawn", () => {
    expect(timelineAxisEmpty({ nodes: [] })).toBe(true);
    expect(timelineAxisEmpty({ nodes: [node(0)] })).toBe(true);
    expect(timelineAxisEmpty({ nodes: [node(0), node(3)] })).toBe(false);
  });
});

import { describe, expect, test } from "bun:test";
import path from "node:path";
import { cssBundleOrder, findOverrideBeforeBase, parseCssDecls } from "./cascadeOrder.testkit";

const SRC = path.resolve(import.meta.dir, "..");

describe("CSS bundle order", () => {
  test("a responsive override never precedes the base rule of the same selector (no allowlist)", () => {
    // Fix a failure by moving the override next to its base, after it; never by weakening this test.
    expect(findOverrideBeforeBase(SRC)).toEqual([]);
  });

  test("the bundle order covers layers.css first and every feature stylesheet", () => {
    const order = cssBundleOrder(SRC).map((f) => path.relative(SRC, f).split(path.sep).join("/"));
    expect(order[0]).toBe("styles/layers.css");
    expect(order.filter((f) => f.startsWith("features/")).length).toBeGreaterThanOrEqual(15);
  });

  test("the parser sees selector lists, shorthand conflicts and nested contexts", () => {
    const css = "@layer features {\n.a, .b { padding: 1px; }\n@media (max-width: 480px) {\n.a { padding-inline: 2px; }\n}\n}\n";
    const decls = parseCssDecls(css, "x.css", 0);
    expect(decls.map((d) => `${d.selector}|${d.prop}|${d.ctx.length}`)).toEqual([
      ".a|padding|0",
      ".b|padding|0",
      ".a|padding-inline|1",
    ]);
  });
});

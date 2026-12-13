import { describe, expect, test } from "bun:test";
import { annotationMarkColorVar, semanticHighlightId } from "./annotationColor";

describe("annotation colour mapping", () => {
  test("semantic and legacy names map onto the four families", () => {
    expect(semanticHighlightId("key")).toBe("key");
    expect(semanticHighlightId("yellow")).toBe("key");
    expect(semanticHighlightId("green")).toBe("method");
    expect(semanticHighlightId("pink")).toBe("question");
    expect(semanticHighlightId("blue")).toBe("def");
    expect(semanticHighlightId("purple")).toBe("def");
  });

  test("unknown or missing colours read as the key family", () => {
    expect(semanticHighlightId(undefined)).toBe("key");
    expect(semanticHighlightId("#123456")).toBe("key");
  });

  test("marker colour is the family line token", () => {
    expect(annotationMarkColorVar("method")).toBe("var(--hl-method-line)");
    expect(annotationMarkColorVar(undefined)).toBe("var(--hl-key-line)");
  });
});

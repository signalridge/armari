import { describe, expect, test } from "bun:test";
import { approvalUrlProblem } from "./approvalUrl";

describe("approvalUrlProblem", () => {
  test("accepts full http(s) addresses", () => {
    expect(approvalUrlProblem("https://export.arxiv.org")).toBeNull();
    expect(approvalUrlProblem("  http://localhost:8080/x ")).toBeNull();
  });
  test("rejects empty, scheme-less and non-http addresses", () => {
    for (const bad of ["", "   ", "export.arxiv.org", "ftp://example.org", "mailto:a@b.c", "https://"]) {
      expect(approvalUrlProblem(bad)).toBe("invalid");
    }
  });
  test("rejects embedded credentials", () => {
    expect(approvalUrlProblem("https://user:pw@example.org")).toBe("credentials");
  });
});

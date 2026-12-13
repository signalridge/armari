import { describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { APPROVAL_PURPOSES } from "./approvalPurposes";

/** Purpose values declared in the Go `device.Purpose*` constant block. */
function goPurposes(): string[] {
  const src = readFileSync(join(import.meta.dir, "../../../internal/platform/device/approvals.go"), "utf8");
  return [...src.matchAll(/^\s*Purpose\w+\s*=\s*"([a-z_]+)"/gm)].map((m) => m[1]!);
}

describe("approval purposes", () => {
  test("match the backend purpose identifiers exactly", () => {
    // A frontend value the backend never checks (e.g. "scrape_site" vs
    // "site_scrape") would be accepted silently and approve nothing.
    expect(([...APPROVAL_PURPOSES] as string[]).sort()).toEqual(goPurposes().sort());
  });
});

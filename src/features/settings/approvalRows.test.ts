import { describe, expect, test } from "bun:test";
import type { OutboundApproval } from "../../api/ops.gen";
import { currentApprovals } from "./approvalRows";

const row = (id: string, purpose: string, createdAt: number, revokedAt?: number, origin = "https://api.crossref.org:443"): OutboundApproval => ({
  id,
  libraryId: "l1",
  purpose,
  normalizedOrigin: origin,
  createdAt,
  revokedAt: revokedAt ?? null,
});

describe("currentApprovals", () => {
  test("keeps the newest record per library, purpose and origin", () => {
    const rows = currentApprovals([row("a", "metadata", 1, 2), row("b", "metadata", 3), row("c", "discover", 1)]);
    expect(rows.map((r) => r.id)).toEqual(["c", "b"]);
    expect(rows.find((r) => r.id === "b")?.revokedAt).toBeNull();
  });

  test("a revocation recorded after the grant is the current state", () => {
    const rows = currentApprovals([row("a", "oa_pdf", 1, 5)]);
    expect(rows).toHaveLength(1);
    expect(rows[0]?.revokedAt).toBe(5);
  });

  test("different origins and purposes stay separate", () => {
    const rows = currentApprovals([
      row("a", "metadata", 1),
      row("b", "metadata", 1, undefined, "https://export.arxiv.org:443"),
      row("c", "feed", 1),
    ]);
    expect(rows).toHaveLength(3);
  });
});

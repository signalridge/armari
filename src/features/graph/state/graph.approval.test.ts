import { describe, expect, test } from "bun:test";
import type { OutboundApproval } from "../../../api/ops.gen";
import { isGraphProviderApproved } from "./graph";

const approval = (normalizedOrigin: string, extra: Partial<OutboundApproval> = {}): OutboundApproval =>
  ({ id: "a1", libraryId: "l1", purpose: "graph", normalizedOrigin, createdAt: 1, ...extra }) as OutboundApproval;

describe("isGraphProviderApproved", () => {
  test("matches the daemon's origin with the default port spelled out", () => {
    expect(isGraphProviderApproved("openalex", [approval("https://api.openalex.org:443")])).toBe(true);
  });

  test("matches the bare origin", () => {
    expect(isGraphProviderApproved("openalex", [approval("https://api.openalex.org")])).toBe(true);
  });

  test("ignores other providers, purposes and revoked approvals", () => {
    expect(isGraphProviderApproved("openalex", [approval("https://api.semanticscholar.org:443")])).toBe(false);
    expect(isGraphProviderApproved("openalex", [approval("https://api.openalex.org:443", { purpose: "llm" })])).toBe(false);
    expect(isGraphProviderApproved("openalex", [approval("https://api.openalex.org:443", { revokedAt: 5 })])).toBe(false);
  });
});

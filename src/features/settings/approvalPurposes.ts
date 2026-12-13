/**
 * Outbound approval purposes, mirroring `device.Purpose*` in
 * internal/platform/device/approvals.go (M-C-20). The Go constants are the
 * source of truth; approvalPurposes.test.ts cross-checks this list against them.
 */
export const APPROVAL_PURPOSES = [
  "metadata",
  "oa_pdf",
  "discover",
  "feed",
  "graph",
  "site_scrape",
  "parse",
  "embed",
  "rerank",
  "llm",
  "sync",
] as const;

export type ApprovalPurpose = (typeof APPROVAL_PURPOSES)[number];

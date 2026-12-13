import type { OutboundApproval } from "../../api/ops.gen";

/**
 * The current record per (library, purpose, origin). The backend keeps every grant and revocation
 * as its own row, so a re-approved origin has an old revoked row and a newer active one; only the
 * newest is the current state. Rows come back oldest first, which breaks createdAt ties.
 */
export function currentApprovals(approvals: readonly OutboundApproval[]): OutboundApproval[] {
  const latest = new Map<string, OutboundApproval>();
  for (const a of approvals) {
    const key = [a.libraryId, a.purpose.trim().toLowerCase(), a.normalizedOrigin].join("\u0000");
    const prev = latest.get(key);
    if (!prev || a.createdAt >= prev.createdAt) latest.set(key, a);
  }
  return [...latest.values()].sort(
    (x, y) => x.purpose.localeCompare(y.purpose) || x.normalizedOrigin.localeCompare(y.normalizedOrigin),
  );
}

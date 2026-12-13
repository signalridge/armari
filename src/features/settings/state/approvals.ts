import {
  getOpClient,
  isLocalOnlyOpError,
  isUnavailableOpError,
} from "../../../api/client";
import type { OutboundApproval } from "../../../api/ops.gen";
import { showOpError } from "../../../shell/app";
import { normalizeApprovalOrigin } from "../settingsPrivacyRules";
import { settingsStore } from "./settingsStore";

export { normalizeApprovalOrigin };

export function findActiveApproval(purpose: string, rawUrl: string): OutboundApproval | undefined {
  const origin = normalizeApprovalOrigin(rawUrl);
  if (!origin) return undefined;
  return settingsStore
    .get()
    .approvals.find(
      (a) =>
        !a.revokedAt &&
        a.purpose === purpose &&
        normalizeApprovalOrigin(a.normalizedOrigin || "") === origin,
    );
}

export async function refreshApprovals(): Promise<void> {
  try {
    const res = await getOpClient().approval.list({ includeRevoked: true });
    settingsStore.update((s) => ({ ...s, approvals: res.items ?? [] }));
  } catch (err) {
    if (isLocalOnlyOpError(err) || isUnavailableOpError(err)) {
      settingsStore.update((s) => ({ ...s, approvals: [] }));
      return;
    }
    throw err;
  }
}

export async function revokeApproval(approvalId: string): Promise<boolean> {
  try {
    await getOpClient().approval.revoke({ approvalId });
    await refreshApprovals();
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

/**
 * Records a denial for (purpose, origin) with the single backend `approval.deny` op: an active
 * approval is revoked in place, otherwise a revoked record is stored. It never creates an active
 * approval, so there is no moment (and no failure path) where a Deny leaves the origin approved.
 */
export async function denyApproval(purpose: string, targetUrl: string): Promise<boolean> {
  try {
    await getOpClient().approval.deny({ purpose, targetUrl });
    await refreshApprovals();
    return true;
  } catch (err) {
    showOpError(err, "danger");
    await refreshApprovals().catch(() => undefined);
    return false;
  }
}

export async function grantApproval(purpose: string, targetUrl: string): Promise<boolean> {
  try {
    await getOpClient().approval.grant({ purpose, targetUrl });
    await refreshApprovals();
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

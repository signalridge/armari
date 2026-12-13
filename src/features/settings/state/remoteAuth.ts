import {
  formatOpError,
  getOpClient,
  isLocalOnlyOpError,
  isUnavailableOpError,
} from "../../../api/client";
import { getActiveMessages } from "../../../i18n/localeState";
import { showOpError, showToast } from "../../../shell/app";
import { currentLibraryScope } from "../../../shell/libraryScope";
import { currentCredentialGen, settingsStore, type AuditFilterMode } from "./settingsStore";

export async function loadRemoteAuth(): Promise<void> {
  const scope = currentLibraryScope();
  const cur = settingsStore.get();
  settingsStore.update((s) => ({ ...s, remoteLoading: true, remoteError: null }));
  const client = getOpClient();
  const authFailed =
    cur.auditFilter === "failed" ? true : cur.auditFilter === "ok" ? false : undefined;

  const [tokRes, ocRes, pkRes, auditRes] = await Promise.allSettled([
    client.token.list({ includeRevoked: cur.includeRevokedAuth }),
    client.oauthClient.list({ includeRevoked: cur.includeRevokedAuth }),
    client.passkey.list({ includeRevoked: cur.includeRevokedAuth }),
    client.audit.list({ authFailed, limit: 150 }),
  ]);

  let remoteUnavailable = false;
  let remoteLocalOnly = false;
  let remoteError: string | null = null;
  const next = { ...settingsStore.get(), remoteLoading: false };

  if (tokRes.status === "fulfilled") {
    next.tokens = tokRes.value.items ?? [];
  } else if (isLocalOnlyOpError(tokRes.reason)) {
    remoteLocalOnly = true;
    next.tokens = [];
  } else {
    if (isUnavailableOpError(tokRes.reason)) remoteUnavailable = true;
    remoteError = formatOpError(tokRes.reason);
  }

  if (ocRes.status === "fulfilled") {
    next.oauthClients = ocRes.value.items ?? [];
  } else if (isLocalOnlyOpError(ocRes.reason)) {
    remoteLocalOnly = true;
    next.oauthClients = [];
  } else {
    if (isUnavailableOpError(ocRes.reason)) remoteUnavailable = true;
    if (!remoteError) remoteError = formatOpError(ocRes.reason);
  }

  if (pkRes.status === "fulfilled") {
    next.passkeys = pkRes.value.items ?? [];
  } else if (isLocalOnlyOpError(pkRes.reason)) {
    remoteLocalOnly = true;
    next.passkeys = [];
  } else {
    if (isUnavailableOpError(pkRes.reason)) remoteUnavailable = true;
    if (!remoteError) remoteError = formatOpError(pkRes.reason);
  }

  if (auditRes.status === "fulfilled") {
    next.auditLogs = auditRes.value.items ?? [];
  } else if (isLocalOnlyOpError(auditRes.reason)) {
    remoteLocalOnly = true;
    next.auditLogs = [];
  } else {
    if (isUnavailableOpError(auditRes.reason)) remoteUnavailable = true;
    if (!remoteError) remoteError = formatOpError(auditRes.reason);
  }

  next.remoteUnavailable = remoteUnavailable;
  next.remoteLocalOnly = remoteLocalOnly;
  next.remoteError = remoteError;
  if (scope !== currentLibraryScope()) return;
  settingsStore.set(next);
}

export function setIncludeRevokedAuth(includeRevokedAuth: boolean): void {
  settingsStore.update((s) => ({ ...s, includeRevokedAuth }));
  void loadRemoteAuth();
}

export function setAuditFilter(auditFilter: AuditFilterMode): void {
  settingsStore.update((s) => ({ ...s, auditFilter }));
  void loadRemoteAuth();
}

export async function createPat(input: {
  libraryId?: string;
  label?: string;
  scopes: string[];
  toolAllowlist?: string[];
  ttlDays?: number;
}): Promise<boolean> {
  const credGen = currentCredentialGen();
  const libScope = currentLibraryScope();
  try {
    const res = await getOpClient().token.create({
      libraryId: input.libraryId || undefined,
      label: input.label?.trim() || undefined,
      scopes: input.scopes,
      toolAllowlist: input.toolAllowlist && input.toolAllowlist.length > 0 ? input.toolAllowlist : undefined,
      ttlDays: input.ttlDays,
    });
    if (credGen !== currentCredentialGen() || libScope !== currentLibraryScope()) {
      return false;
    }
    settingsStore.update((s) => ({
      ...s,
      lastCreatedPatPlaintext: res.plaintext ?? null,
    }));
    await loadRemoteAuth();
    showToast(getActiveMessages().remotePatCreatedToast(), "ok");
    return true;
  } catch (err) {
    if (libScope !== currentLibraryScope()) return false;
    showOpError(err, "danger");
    return false;
  }
}

export async function issueDerivedToken(input: {
  parentTokenId: string;
  label?: string;
  scopes?: string[];
  toolAllowlist?: string[];
  ttlSeconds: number;
}): Promise<boolean> {
  const credGen = currentCredentialGen();
  const libScope = currentLibraryScope();
  try {
    const res = await getOpClient().token.issue({
      parentTokenId: input.parentTokenId,
      label: input.label?.trim() || undefined,
      scopes: input.scopes && input.scopes.length > 0 ? input.scopes : undefined,
      toolAllowlist: input.toolAllowlist && input.toolAllowlist.length > 0 ? input.toolAllowlist : undefined,
      ttlSeconds: input.ttlSeconds,
    });
    if (credGen !== currentCredentialGen() || libScope !== currentLibraryScope()) {
      return false;
    }
    settingsStore.update((s) => ({
      ...s,
      lastCreatedPatPlaintext: res.plaintext ?? null,
    }));
    await loadRemoteAuth();
    showToast(getActiveMessages().remotePatCreatedToast(), "ok");
    return true;
  } catch (err) {
    if (libScope !== currentLibraryScope()) return false;
    showOpError(err, "danger");
    return false;
  }
}

export async function revokeRemoteToken(params: {
  tokenId?: string;
  familyId?: string;
  reason?: string;
}): Promise<void> {
  try {
    await getOpClient().token.revoke(params);
    await loadRemoteAuth();
    showToast(getActiveMessages().remoteTokenRevokedToast(), "ok");
  } catch (err) {
    showOpError(err, "danger");
  }
}

export async function createOAuthClient(input: {
  clientId?: string;
  name: string;
  redirectUris: string[];
  confidential: boolean;
  scopes?: string[];
}): Promise<boolean> {
  const credGen = currentCredentialGen();
  const libScope = currentLibraryScope();
  try {
    const res = await getOpClient().oauthClient.create({
      clientId: input.clientId?.trim() || undefined,
      name: input.name.trim(),
      redirectUris: input.redirectUris,
      confidential: input.confidential,
      scopes: input.scopes && input.scopes.length > 0 ? input.scopes : undefined,
    });
    if (credGen !== currentCredentialGen() || libScope !== currentLibraryScope()) {
      return false;
    }
    settingsStore.update((s) => ({
      ...s,
      lastCreatedOAuthSecret: res.clientSecret
        ? {
            clientId: res.client.clientId,
            name: res.client.name,
            secret: res.clientSecret,
          }
        : null,
    }));
    await loadRemoteAuth();
    showToast(getActiveMessages().remoteOAuthClientCreatedToast(), "ok");
    return true;
  } catch (err) {
    if (libScope !== currentLibraryScope()) return false;
    showOpError(err, "danger");
    return false;
  }
}

export async function revokeOAuthClient(clientId: string): Promise<void> {
  try {
    await getOpClient().oauthClient.revoke({ clientId });
    await loadRemoteAuth();
    showToast(getActiveMessages().remoteOAuthClientRevokedToast(), "ok");
  } catch (err) {
    showOpError(err, "danger");
  }
}

export async function createPasskeyBootstrap(input: {
  label?: string;
  ttlSeconds?: number;
}): Promise<boolean> {
  const credGen = currentCredentialGen();
  const libScope = currentLibraryScope();
  try {
    const res = await getOpClient().passkey.bootstrap({
      label: input.label?.trim() || undefined,
      ttlSeconds: input.ttlSeconds,
    });
    if (credGen !== currentCredentialGen() || libScope !== currentLibraryScope()) {
      return false;
    }
    settingsStore.update((s) => ({
      ...s,
      lastBootstrapLink: {
        label: res.link.label,
        token: res.token ?? "",
        path: res.path ?? "",
        expiresAt: res.link.expiresAt,
      },
    }));
    await loadRemoteAuth();
    showToast(getActiveMessages().remoteBootstrapCreatedToast(), "ok");
    return true;
  } catch (err) {
    if (libScope !== currentLibraryScope()) return false;
    showOpError(err, "danger");
    return false;
  }
}

export async function revokePasskey(passkeyId: string): Promise<void> {
  try {
    await getOpClient().passkey.revoke({ passkeyId });
    await loadRemoteAuth();
    showToast(getActiveMessages().remotePasskeyRevokedToast(), "ok");
  } catch (err) {
    showOpError(err, "danger");
  }
}

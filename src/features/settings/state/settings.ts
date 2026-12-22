import {
  formatOpError,
  getOpClient,
  isLocalOnlyOpError,
  isRevisionConflictError,
  isUnavailableOpError,
} from "../../../api/client";
import type {
  CollectionBibSetOut,
  CollectionBibView,
  LLMTestRequest,
  LLMTestResult,
  ModelVerifyOut,
  SecretListOut,
} from "../../../api/ops.gen";
import { getActiveMessages } from "../../../i18n/localeState";
import type { AppearanceMode } from "../../../ui/platform";
import { appStore, setAppearance, showToast, showOpError } from "../../../shell/app";
import { currentLibraryScope } from "../../../shell/libraryScope";
import { loadCitationTemplate } from "./citationTemplate";
import { loadMcpPolicy } from "./mcpPolicy";
import {
  clearRotatedMcpToken,
  currentCredentialGen,
  settingsStore,
  type AuditFilterMode,
  type BootstrapLinkBanner,
  type OAuthClientSecretBanner,
  type PendingDownloadAction,
  type SettingsState,
} from "./settingsStore";

export {
  clearRotatedMcpToken,
  settingsStore,
  type AuditFilterMode,
  type BootstrapLinkBanner,
  type OAuthClientSecretBanner,
  type PendingDownloadAction,
  type SettingsState,
};
export {
  denyApproval,
  findActiveApproval,
  grantApproval,
  normalizeApprovalOrigin,
  refreshApprovals,
  revokeApproval,
} from "./approvals";
export {
  createOAuthClient,
  createPasskeyBootstrap,
  createPat,
  issueDerivedToken,
  loadRemoteAuth,
  revokeOAuthClient,
  revokePasskey,
  revokeRemoteToken,
  setAuditFilter,
  setIncludeRevokedAuth,
} from "./remoteAuth";

export function readConfiguredKeymap(): Record<string, string> {
  const raw = settingsStore.get().configItems?.["ui.keymap"];
  if (!raw || typeof raw !== "object") return {};
  const out: Record<string, string> = {};
  for (const [k, v] of Object.entries(raw as Record<string, unknown>)) {
    if (typeof v === "string") out[k] = v;
  }
  return out;
}

export async function loadSettings(): Promise<void> {
  settingsStore.update((s) => ({ ...s, loading: true, error: null }));
  const client = getOpClient();
  const prev = settingsStore.get();
  const canExposePaths = appStore.get().canExposePaths;
  const skillQuery =
    prev.skillsScope === "project" && prev.skillsProjectDir.trim()
      ? { scope: "project" as const, projectDir: prev.skillsProjectDir.trim() }
      : { scope: "user" as const };

  const [
    settingRes,
    privacyRes,
    approvalRes,
    serviceRes,
    modelRes,
    mcpRes,
    secretRes,
    colRes,
    bibRes,
    skillRes,
    libSettingRes,
  ] = await Promise.allSettled([
    client.setting.get({}),
    client.privacy.get({}),
    client.approval.list({ includeRevoked: true }),
    client.service.list({}),
    client.model?.list
      ? client.model.list({})
      : Promise.resolve({ models: [], embeddingIndex: undefined, llmCatalog: undefined }),
    client.mcpClient.list({}),
    client.secret.list({}),
    Promise.resolve().then(() => client.collection.list({})),
    canExposePaths
      ? Promise.resolve().then(() => client.collectionBib.list({}))
      : Promise.resolve({ items: [] }),
    canExposePaths
      ? Promise.resolve().then(() => client.skill.list(skillQuery))
      : Promise.resolve({ targetDir: "", items: [] }),
    client.librarySetting?.get
      ? client.librarySetting.get({})
      : Promise.resolve({ items: {} as Record<string, unknown> }),
  ]);

  let unavailable = false;
  let localOnly = false;
  let firstError: string | null = null;

  const next = { ...settingsStore.get(), loading: false };

  if (settingRes.status === "fulfilled") {
    const st = settingRes.value;
    next.configRevision = st.revision;
    next.configPath = st.path || next.configPath;
    next.configItems = st.items ?? {};
    next.warnings = st.warnings ?? [];
    next.sectionErrors = st.sectionErrors ?? {};
    const theme = st.items?.["ui.theme"];
    if (theme === "system" || theme === "light" || theme === "dark") {
      setAppearance(theme as AppearanceMode);
    }
  } else if (isLocalOnlyOpError(settingRes.reason)) {
    localOnly = true;
  } else {
    if (isUnavailableOpError(settingRes.reason)) {
      unavailable = true;
    }
    firstError = formatOpError(settingRes.reason);
  }

  if (privacyRes.status === "fulfilled") {
    next.privacy = privacyRes.value;
  } else if (isLocalOnlyOpError(privacyRes.reason)) {
    localOnly = true;
  } else {
    if (isUnavailableOpError(privacyRes.reason)) unavailable = true;
    if (!firstError) firstError = formatOpError(privacyRes.reason);
  }

  if (approvalRes.status === "fulfilled") {
    next.approvals = approvalRes.value.items ?? [];
  } else if (isLocalOnlyOpError(approvalRes.reason)) {
    next.approvals = [];
  } else {
    if (isUnavailableOpError(approvalRes.reason)) unavailable = true;
    if (!firstError) firstError = formatOpError(approvalRes.reason);
  }

  if (serviceRes.status === "fulfilled") {
    next.services = serviceRes.value.items ?? [];
  } else if (!isLocalOnlyOpError(serviceRes.reason)) {
    if (isUnavailableOpError(serviceRes.reason)) unavailable = true;
    if (!firstError) firstError = formatOpError(serviceRes.reason);
  }

  if (modelRes.status === "fulfilled") {
    next.models = modelRes.value?.models ?? [];
    next.embeddingIndex = modelRes.value?.embeddingIndex ?? null;
    if (modelRes.value?.llmCatalog) {
      next.llmCatalog = modelRes.value.llmCatalog;
    }
  } else if (!isLocalOnlyOpError(modelRes.reason)) {
    if (isUnavailableOpError(modelRes.reason)) unavailable = true;
    if (!firstError) firstError = formatOpError(modelRes.reason);
  }

  if (mcpRes.status === "fulfilled") {
    next.mcpClients = mcpRes.value.items ?? [];
  } else if (!isLocalOnlyOpError(mcpRes.reason)) {
    if (isUnavailableOpError(mcpRes.reason)) unavailable = true;
    if (!firstError) firstError = formatOpError(mcpRes.reason);
  }

  if (secretRes.status === "fulfilled") {
    next.secrets = (secretRes.value as SecretListOut).items ?? [];
  } else if (!isLocalOnlyOpError(secretRes.reason)) {
    if (isUnavailableOpError(secretRes.reason)) unavailable = true;
    if (!firstError) firstError = formatOpError(secretRes.reason);
  }

  if (colRes.status === "fulfilled") {
    next.collections = colRes.value?.collections ?? [];
  }

  if (bibRes.status === "fulfilled") {
    next.collectionBibs = bibRes.value?.items ?? [];
  }

  if (skillRes.status === "fulfilled") {
    next.skillsTargetDir = skillRes.value?.targetDir ?? "";
    next.skills = skillRes.value?.items ?? [];
  }

  if (libSettingRes.status === "fulfilled") {
    const semRaw = libSettingRes.value?.items?.["indexing.semantic_enabled"];
    next.librarySemanticEnabled = typeof semRaw === "boolean" ? semRaw : true;
  }

  next.unavailable = unavailable;
  next.localOnly = localOnly;
  next.error = firstError;
  settingsStore.set(next);
  // The local MCP policy follows the library shown, so every settings reload
  // (route entry, library switch, config event) refreshes it too.
  void loadMcpPolicy();
  void loadCitationTemplate();
}

/**
 * Options for {@link applySettingsChanges}.
 */
export interface ApplySettingsOptions {
  dryRun?: boolean;
  trackRemoteListener?: boolean;
  successToast?: string;
}

let settingsWriteChain: Promise<void> = Promise.resolve();

function enqueueSettingsWrite<T>(fn: () => Promise<T>): Promise<T> {
  const run = settingsWriteChain.then(fn, fn);
  settingsWriteChain = run.then(
    () => undefined,
    () => undefined,
  );
  return run;
}

/**
 * Applies or previews (`dryRun`) config.toml changes using optimistic concurrency (`expectedRevision`).
 * On revisionConflict, reloads authoritative state from backend and informs user.
 */
export function applySettingsChanges(
  changes: Record<string, unknown>,
  opts: ApplySettingsOptions = {},
): Promise<boolean> {
  return enqueueSettingsWrite(async () => {
    const dryRun = Boolean(opts.dryRun);
    const trackRemote = Boolean(opts.trackRemoteListener);
    const cur = settingsStore.get();
    const m = getActiveMessages();
    if (cur.unavailable) {
      showToast(cur.error || m.settingsUnavailableError(), "warn");
      return false;
    }
    if (!cur.configRevision) {
      showToast(m.settingsRevisionRequiredError(), "warn");
      return false;
    }
    settingsStore.update((s) => ({
      ...s,
      saving: true,
      error: null,
      ...(trackRemote
        ? {
            remoteListenerError: null,
            ...(dryRun ? {} : { remoteListenerDryRun: null }),
          }
        : {}),
    }));
    try {
      const res = await getOpClient().setting.apply({
        changes,
        expectedRevision: cur.configRevision,
        dryRun,
      });
      if (dryRun) {
        settingsStore.update((s) => ({
          ...s,
          saving: false,
          ...(trackRemote
            ? {
                remoteListenerDryRun: {
                  changes: res.changes ?? [],
                  restartRequired: res.restartRequired,
                },
                remoteListenerError: null,
              }
            : {}),
        }));
        return true;
      }
      const touchesServices = Object.keys(changes).some((k) => k.startsWith("services."));
      settingsStore.update((s) => ({
        ...s,
        saving: false,
        configRevision: res.revision,
        warnings: res.warnings ?? s.warnings,
        restartRequired: s.restartRequired || res.restartRequired,
        ...(touchesServices ? { serviceStatuses: [], llmTestResult: null } : {}),
        ...(trackRemote ? { remoteListenerDryRun: null, remoteListenerError: null } : {}),
      }));
      await loadSettings();
      if (opts.successToast) {
        showToast(opts.successToast, "ok");
      }
      return true;
    } catch (err) {
      const msg = formatOpError(err);
      settingsStore.update((s) => ({
        ...s,
        saving: false,
        ...(trackRemote
          ? {
              remoteListenerError: msg,
              ...(dryRun ? { remoteListenerDryRun: null } : {}),
            }
          : { error: msg }),
      }));
      if (isRevisionConflictError(err)) {
        await loadSettings();
      }
      showToast(msg, "danger");
      return false;
    }
  });
}

export function clearRestartRequiredBanner(): void {
  settingsStore.update((s) => ({ ...s, restartRequired: false, parseRestartPending: false }));
}

export function clearRemoteListenerDraftFeedback(): void {
  settingsStore.update((s) => ({
    ...s,
    remoteListenerDryRun: null,
    remoteListenerError: null,
  }));
}

export async function reloadConfigFromDisk(): Promise<void> {
  try {
    await getOpClient().setting.reload({});
    await loadSettings();
  } catch (err) {
    showOpError(err, "danger");
  }
}

/**
 * Updates privacy mode or per-feature switches with expectedConfigRevision &
 * expectedPolicyRevision optimistic concurrency checks.
 */
export function updatePrivacy(patch: {
  libraryNetworkMode?: string;
  defaultNetworkMode?: string;
  scrapeIdentifier?: boolean;
  scrapeTitle?: boolean;
  downloadPdf?: boolean;
  layoutParse?: boolean;
  embedding?: boolean;
  extract?: boolean;
  updateCheck?: boolean;
  crossrefMailto?: string;
}): Promise<boolean> {
  return enqueueSettingsWrite(async () => {
    const cur = settingsStore.get();
    const m = getActiveMessages();
    const cfgRev = cur.privacy?.configRevision || cur.configRevision;
    const polRev = cur.privacy?.policyRevision;
    if (!cfgRev && polRev === undefined) {
      showToast(m.settingsRevisionRequiredError(), "warn");
      return false;
    }
    settingsStore.update((s) => ({ ...s, saving: true, error: null }));
    try {
      const res = await getOpClient().privacy.set({
        ...patch,
        expectedConfigRevision: cfgRev || undefined,
        expectedPolicyRevision: polRev,
      });
      settingsStore.update((s) => ({
        ...s,
        saving: false,
        privacy: res.state,
        configRevision: res.state.configRevision || s.configRevision,
        configItems:
          patch.crossrefMailto !== undefined
            ? { ...s.configItems, "privacy.crossref_mailto": patch.crossrefMailto }
            : s.configItems,
      }));
      return true;
    } catch (err) {
      settingsStore.update((s) => ({ ...s, saving: false, error: formatOpError(err) }));
      if (isRevisionConflictError(err)) {
        await loadSettings();
      }
      showOpError(err, "danger");
      return false;
    }
  });
}

export async function probeServices(): Promise<void> {
  try {
    const res = await getOpClient().service.probe({});
    settingsStore.update((s) => ({ ...s, serviceStatuses: res.items ?? [] }));
  } catch (err) {
    showOpError(err, "danger");
  }
}

export async function loadModels(): Promise<void> {
  const client = getOpClient();
  if (!client.model?.list) return;
  settingsStore.update((s) => ({ ...s, modelsLoading: true }));
  try {
    const res = await client.model.list({});
    const models = res.models ?? [];
    const curPending = settingsStore.get().pendingDownloadAction;
    let nextPending = curPending;
    let applyNow: PendingDownloadAction | null = null;
    if (curPending) {
      const matched = models.find(
        (m) => m.id === curPending.model || m.profile === curPending.model,
      );
      if (matched) {
        if (matched.installed && matched.verified) {
          applyNow = curPending;
          nextPending = null;
        } else if (matched.download?.state === "canceled" || matched.download?.state === "failed") {
          nextPending = null;
        }
      }
    }
    settingsStore.update((s) => ({
      ...s,
      modelsLoading: false,
      models,
      embeddingIndex: res.embeddingIndex ?? null,
      llmCatalog: res.llmCatalog ?? s.llmCatalog,
      pendingDownloadAction: nextPending,
    }));
    if (applyNow) {
      await applySettingsChanges(applyNow.applyChanges, {
        successToast: applyNow.successToast,
      });
    }
  } catch (err) {
    settingsStore.update((s) => ({ ...s, modelsLoading: false }));
    if (!isLocalOnlyOpError(err)) {
      showOpError(err, "danger");
    }
  }
}

export async function downloadModel(
  model: string,
  consent: boolean,
  force = false,
  pendingAction?: PendingDownloadAction,
): Promise<boolean> {
  const m = getActiveMessages();
  if (pendingAction) {
    settingsStore.update((s) => ({ ...s, pendingDownloadAction: pendingAction }));
  }
  try {
    const res = await getOpClient().model.download({ model, consent, force });
    await loadModels();
    if (res.alreadyInstalled) {
      if (pendingAction) {
        const cur = settingsStore.get().pendingDownloadAction;
        if (cur?.model === pendingAction.model) {
          settingsStore.update((s) => ({ ...s, pendingDownloadAction: null }));
          await applySettingsChanges(pendingAction.applyChanges, {
            successToast: pendingAction.successToast,
          });
        }
      } else {
        showToast(m.settingsModelInstalled(), "ok");
      }
    }
    return true;
  } catch (err) {
    if (pendingAction) {
      settingsStore.update((s) => ({ ...s, pendingDownloadAction: null }));
    }
    showOpError(err, "danger");
    return false;
  }
}

export async function cancelModelDownload(model: string): Promise<boolean> {
  const m = getActiveMessages();
  try {
    const curPending = settingsStore.get().pendingDownloadAction;
    if (curPending) {
      const targetNorm = model.trim().toLowerCase();
      const pendingNorm = curPending.model.trim().toLowerCase();
      const matchesAlias = settingsStore
        .get()
        .models.some(
          (mod) =>
            (mod.id.toLowerCase() === pendingNorm || mod.profile?.toLowerCase() === pendingNorm) &&
            (mod.id.toLowerCase() === targetNorm || mod.profile?.toLowerCase() === targetNorm),
        );
      if (pendingNorm === targetNorm || matchesAlias) {
        settingsStore.update((s) => ({ ...s, pendingDownloadAction: null }));
      }
    }
    const res = await getOpClient().model.cancel({ model });
    await loadModels();
    if (res.canceled) {
      showToast(m.settingsModelCanceled(), "ok");
    }
    return res.canceled;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function validateModel(model: string, full = true): Promise<ModelVerifyOut | null> {
  const m = getActiveMessages();
  try {
    const res = await getOpClient().model.validate({ model, full });
    await loadModels();
    if (res.verified) {
      showToast(m.settingsModelVerifyOkToast(res.verifiedFiles, res.expectedFiles), "ok");
    } else {
      showToast(m.settingsModelVerifyFailToast(), "danger", 3000, res.error || undefined);
    }
    return res;
  } catch (err) {
    showOpError(err, "danger");
    return null;
  }
}

export async function reindexEmbeddings(): Promise<boolean> {
  const m = getActiveMessages();
  try {
    const res = await getOpClient().model.reindex({});
    await loadModels();
    if (res.enqueued) {
      showToast(m.settingsReindexStartedToast(), "ok");
    }
    return res.enqueued;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function setLibrarySemanticEnabled(enabled: boolean): Promise<boolean> {
  const m = getActiveMessages();
  settingsStore.update((s) => ({ ...s, saving: true, error: null }));
  try {
    await getOpClient().librarySetting.set({
      key: "indexing.semantic_enabled",
      value: enabled,
    });
    settingsStore.update((s) => ({ ...s, saving: false, librarySemanticEnabled: enabled }));
    showToast(m.settingsSaved(), "ok");
    return true;
  } catch (err) {
    settingsStore.update((s) => ({ ...s, saving: false, error: formatOpError(err) }));
    showOpError(err, "danger");
    return false;
  }
}

export async function testLlmConnection(req?: LLMTestRequest): Promise<LLMTestResult | null> {
  settingsStore.update((s) => ({ ...s, llmTesting: true, llmTestResult: null }));
  try {
    const res = await getOpClient().llm.test(req ?? {});
    settingsStore.update((s) => ({ ...s, llmTesting: false, llmTestResult: res }));
    return res;
  } catch (err) {
    settingsStore.update((s) => ({ ...s, llmTesting: false }));
    showOpError(err, "danger");
    return null;
  }
}

export function clearLlmTestResult(): void {
  settingsStore.update((s) => (s.llmTestResult ? { ...s, llmTestResult: null } : s));
}

export async function setSecretValue(slot: string, value: string): Promise<boolean> {
  if (!value.trim()) return false;
  try {
    await getOpClient().secret.set({ slot, value });
    settingsStore.update((s) => ({ ...s, serviceStatuses: [], llmTestResult: null }));
    await loadSettings();
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function deleteSecretValue(slot: string): Promise<void> {
  await deleteSecretSlots([slot]);
}

export async function deleteSecretSlots(slots: readonly string[]): Promise<void> {
  const unique = Array.from(new Set(slots.map((s) => s.trim()).filter(Boolean)));
  if (unique.length === 0) return;
  try {
    for (const slot of unique) {
      await getOpClient().secret.delete({ slot });
    }
    settingsStore.update((s) => ({ ...s, serviceStatuses: [], llmTestResult: null }));
    await loadSettings();
  } catch (err) {
    showOpError(err, "danger");
  }
}

export async function rotateSecretValue(slot: string): Promise<string | undefined> {
  const credGen = currentCredentialGen();
  const libScope = currentLibraryScope();
  try {
    const res = await getOpClient().secret.rotate({ slot });
    if (credGen !== currentCredentialGen() || libScope !== currentLibraryScope()) {
      return undefined;
    }
    settingsStore.update((s) => ({ ...s, lastRotatedMcpToken: res.token ?? null }));
    await loadSettings();
    return res.token;
  } catch (err) {
    if (libScope !== currentLibraryScope()) return undefined;
    showOpError(err, "danger");
    return undefined;
  }
}

export async function toggleCollectionDefaultPrivate(
  collectionId: string,
  expectedRevision: number,
  defaultPrivate: boolean,
): Promise<boolean> {
  try {
    await getOpClient().collection.update({
      id: collectionId,
      expectedRevision,
      defaultPrivate,
    });
    await loadSettings();
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function setCollectionBibBinding(params: {
  collectionId: string;
  targetPath: string;
  includePrivate: boolean;
  confirmOverwrite?: boolean;
  dryRun?: boolean;
}): Promise<CollectionBibSetOut | null> {
  try {
    const res = await getOpClient().collectionBib.set({
      collectionId: params.collectionId,
      targetPath: params.targetPath.trim(),
      includePrivate: params.includePrivate,
      confirmOverwrite: params.confirmOverwrite,
      dryRun: params.dryRun,
    });
    if (!params.dryRun) {
      await loadSettings();
    }
    return res;
  } catch (err) {
    showOpError(err, "danger");
    return null;
  }
}

export async function syncCollectionBib(collectionId?: string): Promise<void> {
  const m = getActiveMessages();
  try {
    const res = await getOpClient().collectionBib.sync(collectionId ? { collectionId } : {});
    const items = res.items ?? [];
    const errored = items.find((item) => Boolean(item.error));
    if (errored?.error) {
      showToast(m.opErrInternal(), "danger", 3000, errored.error);
      await loadSettings();
      return;
    }
    const paused = items.find((item) => item.paused);
    if (paused) {
      showToast(m.collectionBibPausedBadge(paused.pauseReason || ""), "warn");
      await loadSettings();
      return;
    }
    const total = items.reduce((sum, item) => sum + (item.entryCount ?? 0), 0);
    showToast(m.collectionBibSyncedToast(total));
    await loadSettings();
  } catch (err) {
    showOpError(err, "danger");
  }
}

export async function resumeCollectionBib(binding: CollectionBibView): Promise<boolean> {
  const m = getActiveMessages();
  const targetPath = (binding.targetPath ?? "").trim();
  if (!targetPath) return false;
  const saved = await setCollectionBibBinding({
    collectionId: binding.collectionId,
    targetPath,
    includePrivate: binding.includePrivate,
    confirmOverwrite: true,
  });
  if (!saved) return false;
  showToast(m.collectionBibSyncedToast(saved.entryCount ?? 0));
  return true;
}

export async function deleteCollectionBib(collectionId: string): Promise<void> {
  try {
    await getOpClient().collectionBib.delete({ collectionId });
    await loadSettings();
  } catch (err) {
    showOpError(err, "danger");
  }
}

export async function setSkillScope(scope: "user" | "project", projectDir?: string): Promise<void> {
  settingsStore.update((s) => ({
    ...s,
    skillsScope: scope,
    skillsProjectDir: projectDir ?? s.skillsProjectDir,
  }));
  await loadSettings();
}

export async function installSkills(skills?: string[]): Promise<boolean> {
  const st = settingsStore.get();
  const m = getActiveMessages();
  try {
    const res = await getOpClient().skill.install({
      scope: st.skillsScope,
      projectDir: st.skillsScope === "project" ? st.skillsProjectDir.trim() || undefined : undefined,
      skills,
    });
    await loadSettings();
    if (res.installed?.length) {
      showToast(
        res.writeToolsEnabled
          ? m.settingsMcpSkillsWriteNotice()
          : m.settingsMcpSkillsInstalled(),
      );
    }
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

export async function uninstallSkills(skills?: string[]): Promise<boolean> {
  const st = settingsStore.get();
  try {
    await getOpClient().skill.uninstall({
      scope: st.skillsScope,
      projectDir: st.skillsScope === "project" ? st.skillsProjectDir.trim() || undefined : undefined,
      skills,
    });
    await loadSettings();
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

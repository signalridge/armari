import type {
  AuditEntry,
  CollectionBibView,
  CollectionView,
  ConfigWarning,
  DryRunChange,
  EmbeddingIndexStatusView,
  LLMCatalogView,
  LLMTestResult,
  MCPClientSnippetDTO,
  ModelInfoView,
  OAuthClientRecord,
  OutboundApproval,
  PasskeyView,
  PrivacyGetOut,
  ServiceInfoView,
  ServiceStatusInfo,
  SlotStatus,
  TokenRecord,
  Status as SkillStatus,
} from "../../../api/ops.gen";
import { registerLibraryScopedReset, registerRouteLeaveReset } from "../../../shell/libraryScope";
import { createStore } from "../../../ui/store";

export type AuditFilterMode = "all" | "failed" | "ok";

export interface BootstrapLinkBanner {
  label?: string;
  token: string;
  path: string;
  expiresAt: number;
}

export interface OAuthClientSecretBanner {
  clientId: string;
  name?: string;
  secret: string;
}

export interface PendingDownloadAction {
  model: string;
  applyChanges: Record<string, unknown>;
  successToast?: string;
}

export interface SettingsState {
  loading: boolean;
  saving: boolean;
  unavailable: boolean;
  localOnly: boolean;
  error: string | null;
  configRevision: string;
  configPath: string;
  configItems: Record<string, unknown>;
  warnings: ConfigWarning[];
  sectionErrors: Record<string, string>;
  privacy: PrivacyGetOut | null;
  approvals: OutboundApproval[];
  collections: CollectionView[];
  collectionBibs: CollectionBibView[];
  skillsScope: "user" | "project";
  skillsProjectDir: string;
  skillsTargetDir: string;
  skills: SkillStatus[];
  services: ServiceInfoView[];
  serviceStatuses: ServiceStatusInfo[];
  models: ModelInfoView[];
  embeddingIndex: EmbeddingIndexStatusView | null;
  librarySemanticEnabled: boolean;
  llmCatalog: LLMCatalogView | null;
  pendingDownloadAction: PendingDownloadAction | null;
  modelsLoading: boolean;
  llmTesting: boolean;
  llmTestResult: LLMTestResult | null;
  mcpClients: MCPClientSnippetDTO[];
  secrets: SlotStatus[];
  lastRotatedMcpToken: string | null;
  remoteLoading: boolean;
  remoteUnavailable: boolean;
  remoteLocalOnly: boolean;
  remoteError: string | null;
  includeRevokedAuth: boolean;
  tokens: TokenRecord[];
  oauthClients: OAuthClientRecord[];
  passkeys: PasskeyView[];
  auditLogs: AuditEntry[];
  auditFilter: AuditFilterMode;
  lastCreatedPatPlaintext: string | null;
  lastCreatedOAuthSecret: OAuthClientSecretBanner | null;
  lastBootstrapLink: BootstrapLinkBanner | null;
  restartRequired: boolean;
  /** A parse-speed change in this session is waiting for a restart (the parsing notice only shows for it). */
  parseRestartPending: boolean;
  remoteListenerDryRun: { changes: DryRunChange[]; restartRequired: boolean } | null;
  remoteListenerError: string | null;
}

export const settingsStore = createStore<SettingsState>({
  loading: false,
  saving: false,
  unavailable: false,
  localOnly: false,
  error: null,
  configRevision: "",
  configPath: "",
  configItems: {},
  warnings: [],
  sectionErrors: {},
  privacy: null,
  approvals: [],
  collections: [],
  collectionBibs: [],
  skillsScope: "user",
  skillsProjectDir: "",
  skillsTargetDir: "",
  skills: [],
  services: [],
  serviceStatuses: [],
  models: [],
  embeddingIndex: null,
  librarySemanticEnabled: true,
  llmCatalog: null,
  pendingDownloadAction: null,
  modelsLoading: false,
  llmTesting: false,
  llmTestResult: null,
  mcpClients: [],
  secrets: [],
  lastRotatedMcpToken: null,
  remoteLoading: false,
  remoteUnavailable: false,
  remoteLocalOnly: false,
  remoteError: null,
  includeRevokedAuth: false,
  tokens: [],
  oauthClients: [],
  passkeys: [],
  auditLogs: [],
  auditFilter: "all",
  lastCreatedPatPlaintext: null,
  lastCreatedOAuthSecret: null,
  lastBootstrapLink: null,
  restartRequired: false,
  parseRestartPending: false,
  remoteListenerDryRun: null,
  remoteListenerError: null,
});

let credentialGen = 0;

/** Returns the current credential generation counter for rejecting stale plaintext credential RPCs. */
export function currentCredentialGen(): number {
  return credentialGen;
}

/**
 * Clears one-time credentials from memory when leaving sensitive settings views.
 * Always advances `credentialGen` so in-flight credential RPCs that resolve later are discarded.
 */
export function clearRotatedMcpToken(): void {
  credentialGen += 1;
  const cur = settingsStore.get();
  if (
    !cur.lastRotatedMcpToken &&
    !cur.lastCreatedPatPlaintext &&
    !cur.lastCreatedOAuthSecret &&
    !cur.lastBootstrapLink
  ) {
    return;
  }
  settingsStore.update((s) => ({
    ...s,
    lastRotatedMcpToken: null,
    lastCreatedPatPlaintext: null,
    lastCreatedOAuthSecret: null,
    lastBootstrapLink: null,
  }));
}

registerRouteLeaveReset("settings", clearRotatedMcpToken);
registerLibraryScopedReset(clearRotatedMcpToken);

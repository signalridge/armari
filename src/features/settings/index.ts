/** Public surface of the settings feature. Other features and the shell import only from here. */
export {
  renderNoticesDialog,
  resolveEffectiveSourceUrl,
} from "./view/AboutLicenseSection";
export {
  resetApprovalsSectionDrafts,
} from "./view/SettingsApprovalsSection";
export {
  resetMcpPolicyDrafts,
} from "./view/SettingsMcpPolicySection";
export {
  resetParsersSectionDrafts,
} from "./view/SettingsParsersSection";
export {
  resetRemoteSectionDrafts,
} from "./view/SettingsRemoteSection";
export {
  closeSecretClearConfirm,
  isSecretClearConfirmOpen,
  resetSecretsSectionDrafts,
} from "./view/SettingsSecretsSection";
export {
  closeStorageRebuildConfirm,
  isStorageRebuildConfirmOpen,
  resetStorageSectionDrafts,
} from "./view/SettingsStorageSection";
export {
  closeSyncDeleteConfirm,
  isSyncDeleteConfirmOpen,
  resetSyncSectionDrafts,
} from "./view/SettingsSyncSection";
export {
  renderSettingsTopbar,
  renderSettingsView,
} from "./view/SettingsView";

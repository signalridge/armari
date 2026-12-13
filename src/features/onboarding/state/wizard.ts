import { formatOpError } from "../../../api/client";
import { completeSetupHost, getSetupStatusHost, isCloudSyncedDirHost, isDesktopHost, pickDirectoryHost } from "../../../api/host";
import type { SetupRequest, SetupResult, SetupStatus } from "../../../mygo";
import { createStore } from "../../../ui/store";

/** The four network modes of spec §13.3, in the order the wizard lists them (least to most outbound). */
export const WIZARD_MODES = ["offline", "no_upstream", "identifiers_only", "identifiers_and_title"] as const;
export type WizardMode = (typeof WIZARD_MODES)[number];

/** Wizard pages. "done" is reached only after the library exists, so there is no way back from it. */
export const WIZARD_STEPS = ["network", "library", "done"] as const;
export type WizardStep = (typeof WIZARD_STEPS)[number];

export interface WizardState {
  /** True while the desktop is still asking the host whether a library exists; nothing is drawn yet. */
  checking: boolean;
  /** True while the first-run wizard replaces the app. */
  open: boolean;
  step: WizardStep;
  mode: WizardMode;
  /** The name the user typed; null while untouched, which keeps the reserved default name (M-I-35). */
  name: string | null;
  /** The attachment folder shown in the form: the host's proposal until the user picks another. */
  libraryDir: string;
  /** The host's proposal, kept to tell a pick from the default. */
  defaultLibraryDir: string;
  /** True while the folder in {@link libraryDir} is inside a cloud-synced location; shows a warning. */
  cloudSynced: boolean;
  /** Where the host keeps device data, shown on the library page so a wrong location is visible. */
  dataDir: string;
  submitting: boolean;
  /** Localized failure of the last submission, shown above the buttons. */
  error: string | null;
}

export function initialWizardState(): WizardState {
  return {
    checking: isDesktopHost(),
    open: false,
    step: "network",
    mode: "offline", // M-C-30: a new install is offline until the user chooses otherwise
    name: null,
    libraryDir: "",
    defaultLibraryDir: "",
    cloudSynced: false,
    dataDir: "",
    submitting: false,
    error: null,
  };
}

export const wizardStore = createStore<WizardState>(initialWizardState());

// ── Pure transitions (unit-tested) ──

export function wizardSetMode(s: WizardState, mode: WizardMode): WizardState {
  return s.mode === mode ? s : { ...s, mode };
}

export function wizardSetName(s: WizardState, name: string): WizardState {
  return { ...s, name, error: null };
}

export function wizardSetLibraryDir(s: WizardState, dir: string): WizardState {
  return { ...s, libraryDir: dir, error: null };
}

/** Whether "Back" is available: only on the library page, and never while it is being submitted. */
export function wizardCanGoBack(s: WizardState): boolean {
  return s.step === "library" && !s.submitting;
}

/** Network -> library. The library page advances through {@link submitWizard}, not through here. */
export function wizardNext(s: WizardState): WizardState {
  return s.step === "network" ? { ...s, step: "library", error: null } : s;
}

export function wizardBack(s: WizardState): WizardState {
  return wizardCanGoBack(s) ? { ...s, step: "network", error: null } : s;
}

/** Whether the library page can be submitted: a folder is required, an empty name means the default name. */
export function wizardCanSubmit(s: WizardState): boolean {
  return s.step === "library" && !s.submitting && s.libraryDir.trim() !== "";
}

export function wizardSubmitStarted(s: WizardState): WizardState {
  return { ...s, submitting: true, error: null };
}

export function wizardSubmitSucceeded(s: WizardState): WizardState {
  return { ...s, submitting: false, step: "done", error: null };
}

export function wizardSubmitFailed(s: WizardState, message: string): WizardState {
  return { ...s, submitting: false, error: message };
}

/** What the host receives: an untouched or blank name stays empty so the host keeps the default name. */
export function wizardRequest(s: WizardState): { libraryName: string; libraryDir: string; networkMode: WizardMode } {
  return {
    libraryName: (s.name ?? "").trim(),
    libraryDir: s.libraryDir.trim(),
    networkMode: s.mode,
  };
}

// ── Host-backed actions ──

/** The desktop host calls the wizard needs; swapped in tests. */
export interface WizardHost {
  isDesktop(): boolean;
  status(): Promise<SetupStatus | null>;
  complete(req: SetupRequest): Promise<SetupResult>;
  pickDirectory(title: string): Promise<string>;
  isCloudSyncedDir?(dir: string): Promise<boolean>;
}

const desktopHost: WizardHost = {
  isDesktop: isDesktopHost,
  status: getSetupStatusHost,
  complete: completeSetupHost,
  pickDirectory: pickDirectoryHost,
  isCloudSyncedDir: isCloudSyncedDirHost,
};

let host: WizardHost = desktopHost;

/** Test hook: replaces the desktop host; call with no argument to restore it. */
export function setWizardHostForTests(next?: WizardHost): void {
  host = next ?? desktopHost;
}

let onCompleted: () => Promise<void> | void = () => {};

/** The entry point registers how to load a library into a UI that started without one. */
export function registerWizardCompletion(fn: () => Promise<void> | void): void {
  onCompleted = fn;
}

/**
 * Asks the host whether the first-run wizard must run. A host that cannot answer (the browser UI, a
 * failed call) means no wizard: the regular shell then shows its own errors.
 */
export async function loadWizardSetup(): Promise<boolean> {
  if (!host.isDesktop()) {
    wizardStore.update((s) => ({ ...s, checking: false }));
    return false;
  }
  const status = await host.status();
  if (!status?.needed) {
    wizardStore.update((s) => ({ ...s, checking: false, open: false }));
    return false;
  }
  wizardStore.update((s) => ({
    ...s,
    checking: false,
    open: true,
    step: "network",
    mode: isWizardMode(status.defaultNetworkMode) ? status.defaultNetworkMode : "offline",
    libraryDir: status.defaultLibraryDir,
    defaultLibraryDir: status.defaultLibraryDir,
    dataDir: status.dataDir ?? "",
  }));
  void refreshCloudSynced(status.defaultLibraryDir);
  return true;
}

/** Looks the folder up on the host and shows the warning if it is still the chosen folder. */
async function refreshCloudSynced(dir: string): Promise<void> {
  const synced = host.isCloudSyncedDir ? await host.isCloudSyncedDir(dir) : false;
  wizardStore.update((s) => (s.libraryDir === dir ? { ...s, cloudSynced: synced } : s));
}

function isWizardMode(v: string): v is WizardMode {
  return (WIZARD_MODES as readonly string[]).includes(v);
}

export function chooseWizardMode(mode: WizardMode): void {
  wizardStore.update((s) => wizardSetMode(s, mode));
}

export function advanceWizard(): void {
  wizardStore.update(wizardNext);
}

export function retreatWizard(): void {
  wizardStore.update(wizardBack);
}

export function setWizardName(name: string): void {
  wizardStore.update((s) => wizardSetName(s, name));
}

export function setWizardLibraryDir(dir: string): void {
  wizardStore.update((s) => wizardSetLibraryDir(s, dir));
  void refreshCloudSynced(dir);
}

/** Opens the native folder picker; a cancelled pick keeps the current folder. */
export async function pickWizardLibraryDir(title: string): Promise<void> {
  try {
    const dir = await host.pickDirectory(title);
    if (dir) setWizardLibraryDir(dir);
  } catch (err) {
    wizardStore.update((s) => wizardSubmitFailed(s, formatOpError(err)));
  }
}

/** Creates the library with the wizard's choices. On success the wizard moves to its last page. */
export async function submitWizard(failedTitle: string): Promise<void> {
  const s = wizardStore.get();
  if (!wizardCanSubmit(s)) return;
  wizardStore.update(wizardSubmitStarted);
  try {
    await host.complete(wizardRequest(s));
    wizardStore.update(wizardSubmitSucceeded);
  } catch (err) {
    wizardStore.update((cur) => wizardSubmitFailed(cur, `${failedTitle}: ${formatOpError(err)}`));
  }
}

/** Leaves the wizard and loads the new library into the regular UI. */
export async function finishWizard(): Promise<void> {
  if (wizardStore.get().step !== "done") return;
  wizardStore.update((s) => ({ ...s, open: false }));
  await onCompleted();
}

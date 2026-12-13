import { formatOpError } from "../../../api/client";
import { backupLibraryHost, isDesktopHost, restoreBackupHost } from "../../../api/host";
import type { BackupResult, RestoreResult } from "../../../mygo";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import { createStore } from "../../../ui/store";

/** How many files the backup only reported (missing or changed) instead of copying; 0 when the host sent none. */
export function backupWarningCount(res: BackupResult | null): number {
  return res?.warnings && res.warnings > 0 ? res.warnings : 0;
}

/** State of the desktop full backup and restore actions (spec section 13.2). */
export interface BackupState {
  /** The running action, or null when idle. Only one runs at a time. */
  busy: "backup" | "restore" | null;
  /** Copy linked attachments into the backup too (they become managed on restore). */
  includeLinked: boolean;
  /** Outcome of the last finished backup; null after the user cancelled or before the first run. */
  lastBackup: BackupResult | null;
  /** Outcome of the last finished restore. */
  lastRestore: RestoreResult | null;
  /** The restore confirmation dialog is open. */
  confirmRestoreOpen: boolean;
  /** Failure message of the last action. */
  error: string | null;
  /** Shows the section without a desktop host; set only by the ui-lint fixture hook. */
  seeded: boolean;
}

export const backupStore = createStore<BackupState>({
  busy: null,
  includeLinked: false,
  lastBackup: null,
  lastRestore: null,
  confirmRestoreOpen: false,
  error: null,
  seeded: false,
});

/** The desktop host calls the backup section needs; swapped in tests. */
export interface BackupHost {
  isDesktop(): boolean;
  backup(includeLinked: boolean): Promise<BackupResult>;
  restore(): Promise<RestoreResult>;
}

const desktopHost: BackupHost = {
  isDesktop: isDesktopHost,
  backup: backupLibraryHost,
  restore: restoreBackupHost,
};

let host: BackupHost = desktopHost;

/** Test hook: replaces the desktop host; call with no argument to restore it. */
export function setBackupHostForTests(next?: BackupHost): void {
  host = next ?? desktopHost;
}

export function resetBackupState(): void {
  backupStore.set({
    busy: null,
    includeLinked: false,
    lastBackup: null,
    lastRestore: null,
    confirmRestoreOpen: false,
    error: null,
    seeded: false,
  });
}

registerLibraryScopedReset(resetBackupState);

export function setBackupIncludeLinked(next: boolean): void {
  backupStore.update((s) => ({ ...s, includeLinked: next }));
}

export function setRestoreConfirmOpen(open: boolean): void {
  backupStore.update((s) => (s.busy ? s : { ...s, confirmRestoreOpen: open }));
}

/** Picks a folder and writes a verified backup into it. Returns the backup, or null when cancelled or failed. */
export async function runBackup(): Promise<BackupResult | null> {
  const cur = backupStore.get();
  if (cur.busy || !host.isDesktop()) return null;
  backupStore.update((s) => ({ ...s, busy: "backup", error: null }));
  try {
    const res = await host.backup(cur.includeLinked);
    backupStore.update((s) => ({ ...s, busy: null, lastBackup: res.done ? res : s.lastBackup }));
    return res.done ? res : null;
  } catch (err) {
    // A failed run must not leave the previous run's folder on screen as if it were this result.
    backupStore.update((s) => ({ ...s, busy: null, lastBackup: null, error: formatOpError(err) }));
    return null;
  }
}

/** Picks a backup and a target folder and restores into a new library folder. Returns the result, or null when cancelled or failed. */
export async function runRestore(): Promise<RestoreResult | null> {
  if (backupStore.get().busy || !host.isDesktop()) return null;
  backupStore.update((s) => ({ ...s, busy: "restore", error: null }));
  try {
    const res = await host.restore();
    backupStore.update((s) => ({
      ...s,
      busy: null,
      confirmRestoreOpen: false,
      lastRestore: res.done ? res : s.lastRestore,
    }));
    return res.done ? res : null;
  } catch (err) {
    backupStore.update((s) => ({ ...s, busy: null, confirmRestoreOpen: false, error: formatOpError(err) }));
    return null;
  }
}

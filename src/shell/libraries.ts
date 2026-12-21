import { formatOpError, getOpClient } from "../api/client";
import type { LibraryItemView } from "../api/ops.gen";
import { appStore, showToast, showOpError } from "./app";
import { formatLibraryDisplayName } from "../i18n/i18n";
import { getActiveMessages } from "../i18n/localeState";
import type { Messages } from "../locales";
import { createStore } from "../ui/store";

export interface LibrariesState {
  /** Bound libraries as last reported by `library.list`; empty until the first load. */
  items: LibraryItemView[];
  loaded: boolean;
  menuOpen: boolean;
  /** Id of the library a switch is in flight to. */
  switchingTo: string | null;
}

export const librariesStore = createStore<LibrariesState>({
  items: [],
  loaded: false,
  menuOpen: false,
  switchingTo: null,
});

/**
 * Reloads everything that belongs to the active library (list, detail, folders, tags, jobs,
 * settings, graph, ...). Registered once by the entry point, which owns the cross-feature loaders.
 */
let reloadLibraryScope: () => Promise<void> = async () => {};
let beforeLibrarySwitch: () => Promise<boolean | void> = async () => true;

export function registerLibraryScopeReloader(fn: () => Promise<void>): void {
  reloadLibraryScope = fn;
}

/**
 * Runs before `library.switch` RPC so pending edits (e.g. debounced notes) land in the old library.
 * Returning `false` vetoes the switch and keeps the current library active.
 */
export function registerBeforeLibrarySwitch(fn: () => Promise<boolean | void>): void {
  beforeLibrarySwitch = fn;
}

/** True when this host can retarget the UI at another library (the desktop shell only). */
export function canSwitchLibraries(): boolean {
  const app = appStore.get();
  return app.inMyGo && !app.headless;
}

export function currentLibrary(s: LibrariesState = librariesStore.get()): LibraryItemView | undefined {
  return s.items.find((l) => l.current);
}

/**
 * One display name for a library everywhere (status bar, switcher, settings): the bound name from
 * `library.list` (the reserved "default" name is localized), falling back to the id for hosts
 * that cannot list libraries.
 */
export function libraryNameById(id: string | undefined | null, m: Messages, s: LibrariesState = librariesStore.get()): string {
  const item = s.items.find((l) => l.id === id);
  return formatLibraryDisplayName(item ? item.name : id, m);
}

/** Display name of the library the UI currently shows. */
export function currentLibraryName(m: Messages, s: LibrariesState = librariesStore.get()): string {
  const cur = currentLibrary(s);
  return formatLibraryDisplayName(cur ? cur.name : appStore.get().libraryId, m);
}

let loadSeq = 0;

export async function loadLibraries(): Promise<void> {
  if (!canSwitchLibraries()) return;
  const seq = ++loadSeq;
  try {
    const res = await getOpClient().library.list({});
    if (seq !== loadSeq) return;
    librariesStore.update((s) => ({ ...s, items: res.libraries, loaded: true }));
  } catch {
    // The menu keeps its last known list; the status bar falls back to the generic name.
  }
}

export function openLibraryMenu(): void {
  librariesStore.update((s) => ({ ...s, menuOpen: true }));
  void loadLibraries();
}

export function closeLibraryMenu(): void {
  librariesStore.update((s) => (s.menuOpen ? { ...s, menuOpen: false } : s));
}

/**
 * Switches the desktop to `library` (an id from `library.list`) and reloads all library-scoped state.
 * Resolves true when the switch happened; failures raise a toast and leave the current library untouched.
 */
export async function switchLibrary(library: LibraryItemView): Promise<boolean> {
  const cur = librariesStore.get();
  if (library.current || !library.available || cur.switchingTo) return false;
  librariesStore.update((s) => ({ ...s, switchingTo: library.id }));
  try {
    const canSwitch = await beforeLibrarySwitch();
    if (canSwitch === false) {
      showToast(getActiveMessages().librarySwitchBlockedUnsavedNotesToast(), "warn");
      return false;
    }
    const res = await getOpClient().library.switch({ library: library.id });
    // Adopt the new id before any reload so tagged events of the new library are not dropped as stale.
    appStore.update((s) => ({ ...s, libraryId: res.libraryId }));
    librariesStore.update((s) => ({
      ...s,
      items: s.items.map((l) => ({ ...l, current: l.id === res.libraryId })),
    }));
    await reloadLibraryScope();
    void loadLibraries();
    return true;
  } catch (err) {
    showOpError(err, "danger");
    void loadLibraries();
    return false;
  } finally {
    librariesStore.update((s) => ({ ...s, switchingTo: null }));
  }
}

/**
 * Renames a bound library on this device without moving its files.
 * Resolves true when renamed; failures raise an error toast.
 */
export async function renameLibrary(library: LibraryItemView, newName: string): Promise<boolean> {
  const trimmed = newName.trim();
  if (!trimmed) return false;
  try {
    const res = await getOpClient().library.rename({ library: library.id, name: trimmed });
    librariesStore.update((s) => ({
      ...s,
      items: s.items.map((l) => (l.id === res.libraryId ? { ...l, name: res.name } : l)),
    }));
    const m = getActiveMessages();
    showToast(m.libRenameSuccessToast(formatLibraryDisplayName(res.name, m)), "ok");
    void loadLibraries();
    return true;
  } catch (err) {
    showOpError(err, "danger");
    void loadLibraries();
    return false;
  }
}

/**
 * Unbinds a library on this device and optionally deletes its database and attachment directory.
 * When deleting the currently active library, flushes pending edits first and reloads the
 * fallback library returned by the host.
 */
export async function deleteLibrary(library: LibraryItemView, purgeFiles: boolean): Promise<boolean> {
  const cur = librariesStore.get();
  if (cur.switchingTo) return false;
  const live = cur.items.find((l) => l.id === library.id) ?? library;
  const isCurrent = live.current || appStore.get().libraryId === live.id;
  if (isCurrent) {
    const canSwitch = await beforeLibrarySwitch();
    if (canSwitch === false) {
      showToast(getActiveMessages().librarySwitchBlockedUnsavedNotesToast(), "warn");
      return false;
    }
  }
  librariesStore.update((s) => ({ ...s, switchingTo: live.id }));
  try {
    const res = await getOpClient().library.delete({ library: live.id, purgeFiles });
    const m = getActiveMessages();
    const displayName = formatLibraryDisplayName(live.name, m);
    const nextActiveId = res.activeLibraryId;
    if (isCurrent && nextActiveId) {
      appStore.update((s) => ({ ...s, libraryId: nextActiveId }));
      librariesStore.update((s) => ({
        ...s,
        items: s.items
          .filter((l) => l.id !== res.libraryId)
          .map((l) => ({ ...l, current: l.id === nextActiveId })),
      }));
      await reloadLibraryScope();
    } else {
      librariesStore.update((s) => ({
        ...s,
        items: s.items.filter((l) => l.id !== res.libraryId),
      }));
    }
    showToast(
      res.purgedFiles ? m.libDeletePurgedSuccessToast(displayName) : m.libDeleteSuccessToast(displayName),
      "ok",
    );
    void loadLibraries();
    return true;
  } catch (err) {
    showOpError(err, "danger");
    // Reconcile if the backend already switched away before a post-commit purge error.
    await loadLibraries();
    const freshCurrent = currentLibrary();
    if (freshCurrent && freshCurrent.id !== appStore.get().libraryId) {
      appStore.update((s) => ({ ...s, libraryId: freshCurrent.id }));
      await reloadLibraryScope();
    }
    return false;
  } finally {
    librariesStore.update((s) => ({ ...s, switchingTo: null }));
  }
}

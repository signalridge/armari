import { currentLocale } from "mygo-runtime/i18n";
import { useMessages } from "../i18n/i18n";
import {
  formatOpError,
  getOpClient,
  isSchemaMismatchError,
  isUnavailableOpError,
  opErrorDetail,
  opErrorHeadline,
} from "../api/client";
import {
  applyHostHomeDir,
  consumePendingDeepLinkHost,
  getInitialLocale,
  isDesktopHost,
  subscribeHostEvents,
} from "../api/host";
import type { AppCapabilitiesView, LocaleOptionView, LocatorView } from "../api/ops.gen";
import { languages as catalogLanguages } from "../locales";
import type { OpenAttachmentEvent } from "../mygo";
import type { Locator } from "../api/locator";
import { normalizeReaderLocator } from "./readerTarget";
import { setActiveCatalogLocale } from "../i18n/localeState";
import {
  applyAppearanceAttribute,
  applyPlatformAttributes,
  guessNavigatorPlatform,
  normalizeOS,
  type AppearanceMode,
  type UIPlatform,
} from "../ui/platform";
import { createHashRouter, type AppRoute, type Router } from "./router";
import { registerLibraryScopedReset } from "./libraryScope";
import { createStore } from "../ui/store";
import { focusOpenDialog, type ToastItem } from "../ui/controls";
import { registerModalOverlay } from "../ui/overlay";

export interface BlockingErrorState {
  code: "schemaMismatch" | "daemonUnavailable";
  message: string;
  dataDir?: string;
  logPath?: string;
}

export const DEFAULT_LICENSE = "AGPL-3.0-or-later";
export const DEFAULT_SOURCE_URL = "https://github.com/signalridge/armari";

export interface AppState {
  platform: UIPlatform;
  arch: string;
  inMyGo: boolean;
  headless: boolean;
  canExposePaths: boolean;
  dataDir: string;
  libraryDir: string;
  configPath: string;
  libraryId: string;
  version: string;
  license: string;
  sourceUrl: string;
  noticesOpen: boolean;
  noticesLoading: boolean;
  noticesText: string;
  capabilities: AppCapabilitiesView;
  locale: string;
  chosenLocale: string;
  localeOptions: LocaleOptionView[];
  appearance: AppearanceMode;
  sidebarCollapsed: boolean;
  mobileSidebarOpen: boolean;
  detailDrawerOpen: boolean;
  viewportWidth: number;
  cmdkOpen: boolean;
  quickPasteOpen: boolean;
  importOpen: boolean;
  importOpenSeq: number;
  importInitialTab: "standard" | "zotero";
  importStagedPaths: string[];
  blockingError: BlockingErrorState | null;
  toasts: ToastItem[];
  initialized: boolean;
}

function applyDocumentLocale(tag: string): void {
  if (typeof document === "undefined") return;
  document.documentElement.lang = tag;
  document.documentElement.dir = "ltr";
}

const initialLocale = getInitialLocale(catalogLanguages);
setActiveCatalogLocale(initialLocale);
applyDocumentLocale(initialLocale);
applyPlatformAttributes(guessNavigatorPlatform(), isDesktopHost());

export const appStore = createStore<AppState>({
  platform: guessNavigatorPlatform(),
  arch: "unknown",
  inMyGo: isDesktopHost(),
  headless: !isDesktopHost(),
  canExposePaths: isDesktopHost(),
  dataDir: "",
  libraryDir: "",
  configPath: "",
  libraryId: "",
  version: "",
  license: DEFAULT_LICENSE,
  sourceUrl: DEFAULT_SOURCE_URL,
  noticesOpen: false,
  noticesLoading: false,
  noticesText: "",
  capabilities: {
    semanticSearch: false,
    llm: false,
    jobQueue: false,
    headless: !isDesktopHost(),
    canExposePaths: isDesktopHost(),
    remoteSync: false,
  },
  locale: initialLocale,
  chosenLocale: "",
  localeOptions: [
    { tag: "en", label: "English" },
    { tag: "zh-Hans", label: "简体中文" },
    { tag: "zh-Hant", label: "繁體中文" },
    { tag: "ja", label: "日本語" },
    { tag: "de", label: "Deutsch" },
  ],
  appearance: "system",
  sidebarCollapsed: false,
  mobileSidebarOpen: false,
  detailDrawerOpen: false,
  viewportWidth: typeof window !== "undefined" ? window.innerWidth : 1280,
  cmdkOpen: false,
  quickPasteOpen: false,
  importOpen: false,
  importOpenSeq: 0,
  importInitialTab: "standard",
  importStagedPaths: [],
  blockingError: null,
  toasts: [],
  initialized: false,
});

export const router: Router = createHashRouter();

let savedFocusOrigin: HTMLElement | null = null;

function rememberFocusOrigin(): void {
  if (typeof document === "undefined") return;
  const st = appStore.get();
  if (st.cmdkOpen || st.importOpen || st.quickPasteOpen || st.noticesOpen) return;
  const active = document.activeElement;
  if (active && active instanceof HTMLElement && active !== document.body) {
    savedFocusOrigin = active;
  }
}

function restoreFocusOrigin(): void {
  if (typeof document === "undefined") return;
  const st = appStore.get();
  if (st.cmdkOpen || st.importOpen || st.quickPasteOpen || st.noticesOpen) return;
  const target = savedFocusOrigin;
  savedFocusOrigin = null;
  if (target && target.isConnected) {
    queueMicrotask(() => target.focus());
  }
}

let nextToastId = 1;
const toastTimers = new Map<number, ReturnType<typeof setTimeout>>();

export function showToast(
  message: string,
  tone: ToastItem["tone"] = "info",
  durationMs = 3000,
  detail?: string,
): void {
  const id = nextToastId++;
  appStore.update((s) => ({
    ...s,
    toasts: [...s.toasts.slice(-3), { id, message, tone, ...(detail ? { detail } : {}) }],
  }));
  const timer = setTimeout(() => {
    dismissToast(id);
  }, detail ? Math.max(durationMs, TOAST_DETAIL_MIN_MS) : durationMs);
  toastTimers.set(id, timer);
}

/** A toast with a technical detail stays long enough to find the "Details" toggle. */
const TOAST_DETAIL_MIN_MS = 8000;

/**
 * The one way an operation error reaches the user: the localized headline of its error code as the
 * toast text and the raw server message behind a "Details" disclosure. Never put `err.message`
 * into a toast directly.
 */
export function showOpError(err: unknown, tone: ToastItem["tone"] = "danger", durationMs = 3000): void {
  showToast(opErrorHeadline(err), tone, durationMs, opErrorDetail(err));
}

/** Keeps a toast on screen while the reader has its details open. */
export function holdToast(id: number): void {
  const timer = toastTimers.get(id);
  if (timer !== undefined) {
    clearTimeout(timer);
    toastTimers.delete(id);
  }
}

export function dismissToast(id: number): void {
  const timer = toastTimers.get(id);
  if (timer !== undefined) {
    clearTimeout(timer);
    toastTimers.delete(id);
  }
  appStore.update((s) => ({
    ...s,
    toasts: s.toasts.filter((t) => t.id !== id),
  }));
}

export function setAppearance(mode: AppearanceMode): void {
  appStore.update((s) => ({ ...s, appearance: mode }));
  applyAppearanceAttribute(mode);
}

export const COMPACT_DETAIL_BREAKPOINT = 1100;
export const NARROW_SIDEBAR_BREAKPOINT = 800;

export function isRemoteSyncEnabled(): boolean {
  return Boolean(appStore.get().capabilities.remoteSync);
}

export function isCompactDetailViewport(width = appStore.get().viewportWidth): boolean {
  return width < COMPACT_DETAIL_BREAKPOINT;
}

export function isNarrowSidebarViewport(width = appStore.get().viewportWidth): boolean {
  return width < NARROW_SIDEBAR_BREAKPOINT;
}

export function setViewportWidth(width: number): void {
  if (!Number.isFinite(width) || width <= 0) return;
  const cur = appStore.get();
  if (cur.viewportWidth === width) return;
  appStore.update((s) => ({
    ...s,
    viewportWidth: width,
    mobileSidebarOpen: width < NARROW_SIDEBAR_BREAKPOINT ? s.mobileSidebarOpen : false,
    detailDrawerOpen: width < COMPACT_DETAIL_BREAKPOINT ? s.detailDrawerOpen : false,
  }));
}

export function toggleSidebar(): void {
  const cur = appStore.get();
  if (isNarrowSidebarViewport(cur.viewportWidth)) {
    appStore.update((s) => ({ ...s, mobileSidebarOpen: !s.mobileSidebarOpen }));
    return;
  }
  appStore.update((s) => ({ ...s, sidebarCollapsed: !s.sidebarCollapsed }));
}

export function closeMobileSidebar(): void {
  if (!appStore.get().mobileSidebarOpen) return;
  appStore.update((s) => ({ ...s, mobileSidebarOpen: false }));
}

export function openDetailDrawer(): void {
  if (!isCompactDetailViewport()) return;
  appStore.update((s) => ({ ...s, detailDrawerOpen: true }));
}

export function closeDetailDrawer(): void {
  if (!appStore.get().detailDrawerOpen) return;
  appStore.update((s) => ({ ...s, detailDrawerOpen: false }));
}

export function openCmdk(): void {
  rememberFocusOrigin();
  appStore.update((s) => ({ ...s, cmdkOpen: true }));
}

export function closeCmdk(): void {
  appStore.update((s) => ({ ...s, cmdkOpen: false }));
  restoreFocusOrigin();
}

export function openQuickPasteModal(): void {
  rememberFocusOrigin();
  appStore.update((s) => ({ ...s, quickPasteOpen: true }));
}

export function closeQuickPasteModal(): void {
  if (!appStore.get().quickPasteOpen) return;
  appStore.update((s) => ({ ...s, quickPasteOpen: false }));
  restoreFocusOrigin();
}

let nextImportOpenSeq = 1;

export function openImportDialog(
  stagedPaths: string[] = [],
  tab: "standard" | "zotero" = "standard",
): void {
  rememberFocusOrigin();
  appStore.update((s) => {
    const merged = Array.from(new Set([...s.importStagedPaths, ...stagedPaths]));
    return {
      ...s,
      importOpen: true,
      importOpenSeq: nextImportOpenSeq++,
      importInitialTab: tab,
      importStagedPaths: merged,
    };
  });
  focusOpenDialog();
}

export function closeImportDialog(): void {
  appStore.update((s) => ({
    ...s,
    importOpen: false,
    importInitialTab: "standard",
    importStagedPaths: [],
  }));
  restoreFocusOrigin();
}

export async function openNoticesDialog(): Promise<void> {
  rememberFocusOrigin();
  const cached = appStore.get().noticesText;
  appStore.update((s) => ({
    ...s,
    noticesOpen: true,
    noticesLoading: !cached,
  }));
  focusOpenDialog();
  if (cached) return;
  try {
    const res = await getOpClient().notice.get({});
    appStore.update((s) => ({
      ...s,
      noticesLoading: false,
      noticesText: res.notices || "",
      license: res.license || s.license,
      sourceUrl: res.sourceUrl || s.sourceUrl,
    }));
  } catch (err) {
    const fallback = `${appStore.get().license} — ${appStore.get().sourceUrl}`;
    appStore.update((s) => ({
      ...s,
      noticesLoading: false,
      noticesText: s.noticesText || (isUnavailableOpError(err) ? fallback : formatOpError(err)),
    }));
  }
}

export function closeNoticesDialog(): void {
  if (!appStore.get().noticesOpen) return;
  appStore.update((s) => ({ ...s, noticesOpen: false }));
  restoreFocusOrigin();
}

export function navigate(route: AppRoute, opts?: { replace?: boolean }): void {
  closeMobileSidebar();
  if (route.name !== "library") {
    closeDetailDrawer();
  }
  router.navigate(route, opts);
}

export function openReader(
  paperId: string,
  attachmentId?: string,
  page?: number,
  locator?: Locator | LocatorView | null,
): void {
  if (!paperId) return;
  const normalized = normalizeReaderLocator(locator, attachmentId, page);
  const effAttId = attachmentId || normalized?.attachment_id || undefined;
  const effPage =
    page && page > 0
      ? page
      : normalized && normalized.page_index >= 0
        ? normalized.page_index + 1
        : undefined;
  const hasRichLocator = Boolean(
    normalized &&
      (normalized.rects?.length ||
        normalized.quote ||
        normalized.page_label ||
        normalized.sha256),
  );
  router.navigate(
    hasRichLocator && normalized
      ? { name: "reader", paperId, attachmentId: effAttId, page: effPage, locator: normalized }
      : { name: "reader", paperId, attachmentId: effAttId, page: effPage },
  );
}

export function openFromAttachmentEvent(ev: OpenAttachmentEvent): void {
  if (!ev.paperId) return;
  const pageIdx = typeof ev.pageIndex === "number" ? ev.pageIndex : 0;
  const page = pageIdx >= 0 ? pageIdx + 1 : undefined;
  const locator: Locator | undefined =
    ev.rects?.length || ev.quote || ev.sha256
      ? {
          attachment_id: ev.attachmentId,
          sha256: ev.sha256 ?? "",
          page_index: Math.max(0, Math.trunc(pageIdx)),
          rects: ev.rects,
          quote: ev.quote,
        }
      : undefined;
  openReader(ev.paperId, ev.attachmentId, page, locator);
}

function resolveEffectiveClientLocale(locRes: { configured?: string; resolved?: string }): string {
  const configured = locRes.configured ?? "";
  if ((!configured || configured === "system") && !isDesktopHost() && currentLocale()) {
    return getInitialLocale(catalogLanguages);
  }
  return locRes.resolved || (configured === "" || configured === "system" ? getInitialLocale(catalogLanguages) : configured);
}

function applyLocaleStateResponse(locRes: {
  configured?: string;
  resolved?: string;
  supported?: LocaleOptionView[];
}): void {
  const activeTag = resolveEffectiveClientLocale(locRes);
  setActiveCatalogLocale(activeTag);
  applyDocumentLocale(activeTag);
  appStore.update((s) => ({
    ...s,
    locale: activeTag,
    chosenLocale: locRes.configured ?? s.chosenLocale,
    localeOptions:
      locRes.supported && locRes.supported.length > 0 ? locRes.supported : s.localeOptions,
  }));
}

export async function refreshLocaleState(): Promise<void> {
  const client = getOpClient();
  try {
    const locRes = await client.locale.get({});
    if (locRes.resolved || locRes.configured) {
      applyLocaleStateResponse(locRes);
    }
  } catch {
    // Keep current locale when locale.get is unavailable.
  }
}

export async function setLocale(tag: string): Promise<void> {
  const client = getOpClient();
  try {
    const res = await client.locale.set({ tag: tag || "system" });
    applyLocaleStateResponse({
      configured: res.configured ?? (tag || "system"),
      resolved: res.resolved,
      supported: res.supported,
    });
  } catch (err) {
    if (isUnavailableOpError(err)) {
      const next = !tag || tag === "system" ? getInitialLocale(catalogLanguages) : tag;
      setActiveCatalogLocale(next);
      applyDocumentLocale(next);
      appStore.update((s) => ({ ...s, locale: next, chosenLocale: tag || "system" }));
      return;
    }
    showOpError(err, "danger");
  }
}

/**
 * Events tagged with another library (one the desktop is not showing, or the one just left) must not
 * refresh this view. Untagged events (config, startup) and an unknown shown library always apply.
 */
export function isEventForShownLibrary(
  eventLibraryId: string | undefined,
  shownLibraryId: string,
  domain?: string,
): boolean {
  // Configuration (and model download state, which rides on it) is process-wide, whichever library
  // happened to publish it.
  if (domain === "config") return true;
  return !eventLibraryId || !shownLibraryId || eventLibraryId === shownLibraryId;
}

export interface AppInitCallbacks {
  onPaperDomainChanged?: (ids?: string[]) => void;
  onJobDomainChanged?: () => void;
  onConfigDomainChanged?: () => void;
  onResync?: () => void;
  onAction?: (actionId: string) => void;
  onQuickPasteShown?: () => void;
}

let unsubEvents: (() => void) | null = null;
let unsubHost: (() => void) | null = null;
let unsubRouter: (() => void) | null = null;
let unsubResize: (() => void) | null = null;

let configNoticesShown = false;

/** Shows one non-blocking toast per config.toml notice (newer version, invalid file, migration), once per page load. */
async function announceConfigNotices(): Promise<void> {
  if (configNoticesShown) return;
  configNoticesShown = true;
  try {
    const res = await getOpClient().setting.get({});
    const { m } = useMessages();
    let invalidShown = false;
    for (const n of res.notices ?? []) {
      switch (n.code) {
        case "newerVersion":
          showToast(m.configNewerVersion(), "warn", 10000);
          break;
        case "loadError":
        case "sectionDisabled":
          if (!invalidShown) showToast(m.configInvalid(), "danger", 10000);
          invalidShown = true;
          break;
        case "migrated":
          showToast(m.configMigrated(), "info", 8000);
          break;
        case "migrationFailed":
          showToast(m.configMigrationFailed(), "danger", 10000);
          break;
      }
    }
  } catch {
    // The notice is advisory; the settings page still reports the same state.
  }
}

export async function loadAppInfo(): Promise<void> {
  const client = getOpClient();
  try {
    const info = await client.app.get({});
    const inMyGo = isDesktopHost() && !info.capabilities.headless;
    // In headless web mode, shortcuts and UI platform follow the client browser OS (spec §12.4).
    const platform = info.capabilities.headless ? guessNavigatorPlatform() : normalizeOS(info.os);
    applyPlatformAttributes(platform, inMyGo);
    applyHostHomeDir(info.dataDir);
    if (typeof document !== "undefined") {
      document.documentElement.dataset.mode = info.capabilities.headless ? "web" : "desktop";
    }
    appStore.update((s) => ({
      ...s,
      platform,
      arch: info.arch,
      inMyGo,
      headless: info.capabilities.headless,
      canExposePaths: info.capabilities.canExposePaths,
      dataDir: info.dataDir ?? s.dataDir,
      libraryDir: info.libraryDir ?? s.libraryDir,
      configPath: info.configPath ?? s.configPath,
      libraryId: info.libraryId || s.libraryId,
      version: info.version ?? s.version,
      license: info.license || s.license,
      sourceUrl: info.sourceUrl || s.sourceUrl,
      capabilities: info.capabilities,
      blockingError: null,
    }));
    void announceConfigNotices();
  } catch (err) {
    if (isSchemaMismatchError(err)) {
      appStore.update((s) => ({
        ...s,
        blockingError: {
          code: "schemaMismatch",
          message: formatOpError(err),
          dataDir: s.dataDir,
        },
      }));
      focusOpenDialog();
      return;
    }
    if (!isUnavailableOpError(err)) {
      appStore.update((s) => ({
        ...s,
        blockingError: {
          code: "daemonUnavailable",
          message: formatOpError(err),
        },
      }));
    } else {
      const platform = guessNavigatorPlatform();
      applyPlatformAttributes(platform, isDesktopHost());
      if (typeof document !== "undefined") {
        document.documentElement.dataset.mode = isDesktopHost() ? "desktop" : "web";
      }
    }
  }
}

export async function initAppShell(callbacks: AppInitCallbacks = {}): Promise<void> {
  disposeAppShell();

  unsubRouter = router.start();
  if (typeof window !== "undefined") {
    setViewportWidth(window.innerWidth);
    const onResize = () => setViewportWidth(window.innerWidth);
    window.addEventListener("resize", onResize);
    unsubResize = () => window.removeEventListener("resize", onResize);
  }
  await loadAppInfo();
  await refreshLocaleState();

  const client = getOpClient();
  unsubEvents = client.subscribeEvents({
    onEvent: (env) => {
      if (!isEventForShownLibrary(env.libraryId, appStore.get().libraryId, env.domain)) return;
      if (env.domain === "paper") {
        callbacks.onPaperDomainChanged?.(env.ids);
      } else if (env.domain === "job") {
        callbacks.onJobDomainChanged?.();
      } else if (env.domain === "config") {
        callbacks.onConfigDomainChanged?.();
      }
    },
    onResync: () => {
      callbacks.onResync?.();
    },
  });

  unsubHost = subscribeHostEvents({
    onLocaleChanged: (tag) => {
      setActiveCatalogLocale(tag);
      applyDocumentLocale(tag);
      appStore.update((s) => ({ ...s, locale: tag }));
    },
    onFilesDropped: (ev) => {
      if (router.current().name === "quick-paste") return;
      if (ev.paths && ev.paths.length > 0) {
        openImportDialog(ev.paths);
      }
    },
    onAppAction: (ev) => {
      if (router.current().name === "quick-paste") return;
      if (ev.action === "jobs") {
        navigate({ name: "jobs" });
        return;
      }
      callbacks.onAction?.(ev.action);
    },
    onQuickPasteShown: () => {
      callbacks.onQuickPasteShown?.();
    },
    onOpenAttachment: (ev) => {
      if (router.current().name === "quick-paste") return;
      openFromAttachmentEvent(ev);
    },
    onReduceTransparencyChanged: (reduce) => {
      if (typeof document === "undefined") return;
      if (reduce) {
        delete document.documentElement.dataset.vibrancy;
      } else if (appStore.get().inMyGo) {
        document.documentElement.dataset.vibrancy = "true";
      }
    },
  });

  if (router.current().name !== "quick-paste") {
    const pending = await consumePendingDeepLinkHost();
    if (pending) {
      openFromAttachmentEvent(pending);
    }
  }

  appStore.update((s) => ({ ...s, initialized: true }));
}

export function disposeAppShell(): void {
  unsubEvents?.();
  unsubEvents = null;
  unsubHost?.();
  unsubHost = null;
  unsubRouter?.();
  unsubRouter = null;
  unsubResize?.();
  unsubResize = null;
}

registerModalOverlay("shell.overlays", () => {
  const s = appStore.get();
  return (
    s.cmdkOpen ||
    s.importOpen ||
    s.quickPasteOpen ||
    s.noticesOpen ||
    s.detailDrawerOpen ||
    s.mobileSidebarOpen ||
    Boolean(s.blockingError)
  );
});

registerLibraryScopedReset(() => {
  appStore.update((s) => ({
    ...s,
    importOpen: false,
    detailDrawerOpen: false,
  }));
});

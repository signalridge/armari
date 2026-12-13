import {
  isMyGo,
  locale as mygoLocale,
  onFileDrop,
  onLocaleChange,
  onPreferences,
  preferences,
} from "mygo-runtime";
import { currentLocale } from "mygo-runtime/i18n";
import {
  Host,
  Setup,
  events,
  type AppActionEvent,
  type BackupResult,
  type DockerResult,
  type ExportAttachmentResult,
  type FilesDroppedEvent,
  type OpenAttachmentEvent,
  type RestoreResult,
  type SetupRequest,
  type SetupResult,
  type SetupStatus,
} from "../mygo";
import {
  getOpClientAuthHeaders,
  getOpClientBaseUrl,
  getOpClientFetch,
} from "./client";
import { setCurrentHomeDir, triggerAnchorDownload, triggerBlobDownload } from "./platform";

export interface HostEventHandlers {
  onLocaleChanged?: (tag: string) => void;
  onFilesDropped?: (ev: FilesDroppedEvent) => void;
  onAppAction?: (ev: AppActionEvent) => void;
  onOpenAttachment?: (ev: OpenAttachmentEvent) => void;
  onQuickPasteShown?: () => void;
  onReduceTransparencyChanged?: (reduce: boolean) => void;
}

export function isDesktopHost(): boolean {
  return isMyGo();
}

export function resolveSystemLocaleTag(raw: string, supportedTags: readonly string[]): string {
  const cleaned = raw.split(/[.@]/)[0]?.replace(/_/g, "-").trim() ?? "";
  if (!cleaned) return "en";
  const lower = cleaned.toLowerCase();
  if (lower.startsWith("zh")) {
    const isHans = lower === "zh-hans" || lower.startsWith("zh-hans-");
    const isHant =
      !isHans &&
      (lower === "zh-hant" ||
        lower.startsWith("zh-hant-") ||
        lower === "zh-tw" ||
        lower.startsWith("zh-tw-") ||
        lower === "zh-hk" ||
        lower.startsWith("zh-hk-") ||
        lower === "zh-mo" ||
        lower.startsWith("zh-mo-"));
    const target = isHant ? "zh-Hant" : "zh-Hans";
    return supportedTags.includes(target) ? target : "en";
  }
  const exact = supportedTags.find((t) => t.toLowerCase() === lower);
  if (exact) return exact;
  const base = lower.split("-")[0];
  const baseMatch = base ? supportedTags.find((t) => t.toLowerCase() === base) : undefined;
  if (baseMatch) return baseMatch;
  return "en";
}

export function getInitialLocale(supportedTags: readonly string[]): string {
  if (isMyGo()) {
    return resolveSystemLocaleTag(mygoLocale() || "en", supportedTags);
  }
  const raw = currentLocale();
  if (!raw) return "en";
  return resolveSystemLocaleTag(raw, supportedTags);
}

export function subscribeHostEvents(handlers: HostEventHandlers): () => void {
  if (!isMyGo()) {
    return () => {};
  }
  const unsubs: Array<() => void> = [];

  if (handlers.onLocaleChanged) {
    const cb = handlers.onLocaleChanged;
    unsubs.push(onLocaleChange((tag) => cb(tag)));
  }
  if (handlers.onFilesDropped) {
    const cb = handlers.onFilesDropped;
    unsubs.push(
      onFileDrop(({ paths, x, y }) => {
        cb({ paths, x, y });
      }),
    );
    unsubs.push(events.importerDropped.on(cb));
  }
  if (handlers.onAppAction) {
    unsubs.push(events.appAction.on(handlers.onAppAction));
  }
  if (handlers.onOpenAttachment) {
    unsubs.push(events.attachmentsOpen.on(handlers.onOpenAttachment));
  }
  if (handlers.onQuickPasteShown) {
    const cb = handlers.onQuickPasteShown;
    unsubs.push(events.quickpasteShown.on(() => cb()));
  }
  if (handlers.onReduceTransparencyChanged) {
    const cb = handlers.onReduceTransparencyChanged;
    try {
      cb(preferences().reduceTransparency);
      unsubs.push(onPreferences((p) => cb(p.reduceTransparency)));
    } catch {
      // Ignore if preferences unavailable in current runtime.
    }
  }

  return () => {
    for (const off of unsubs) {
      try {
        off();
      } catch {
        // Ignore teardown errors.
      }
    }
  };
}

export async function pickLocalFilesHost(): Promise<string[]> {
  if (!isMyGo()) return [];
  return Host.pickFiles();
}

/**
 * Asks the desktop host whether the first-run wizard must run. Null when this is not the desktop or
 * the host cannot answer; the regular shell then reports its own errors.
 */
export async function getSetupStatusHost(): Promise<SetupStatus | null> {
  if (!isMyGo()) return null;
  try {
    return await Setup.status();
  } catch {
    return null;
  }
}

/** Creates the first library from the wizard's choices (spec §13.3, M-H-05). */
export async function completeSetupHost(req: SetupRequest): Promise<SetupResult> {
  return Setup.complete(req);
}

/** Whether the folder is inside a cloud-synced location (iCloud Drive, OneDrive); false when unknown. */
export async function isCloudSyncedDirHost(dir: string): Promise<boolean> {
  if (!isMyGo() || dir.trim() === "") return false;
  try {
    return (await Setup.checkLibraryDir(dir)).cloudSynced;
  } catch {
    return false;
  }
}

export async function pickDirectoryHost(title: string): Promise<string> {
  if (!isMyGo()) return "";
  return Host.pickDirectory(title);
}

/** Desktop only: folder picker, then a verified full backup of the active library. */
export async function backupLibraryHost(includeLinked: boolean): Promise<BackupResult> {
  return Host.backupLibrary(includeLinked);
}

/** Desktop only: pickers for a backup and a target folder, then a restore into a new library folder. */
export async function restoreBackupHost(): Promise<RestoreResult> {
  return Host.restoreBackup();
}

/** Desktop only: whether Docker is installed and running (spec section 8.5). */
export async function parseServicesStatusHost(): Promise<DockerResult> {
  return Host.parseServicesStatus();
}

/** Desktop only: writes the bundled compose file and runs `docker compose up -d` for GROBID and docling-serve. */
export async function startParseServicesHost(): Promise<DockerResult> {
  return Host.startParseServices();
}

/** Desktop only: shows count on the Dock icon (macOS); 0 clears it. */
export async function setDockBadgeHost(count: number): Promise<void> {
  if (!isMyGo()) return;
  await Host.setDockBadge(count);
}

export async function pickZoteroSourceHost(): Promise<string> {
  if (!isMyGo()) return "";
  return Host.pickZoteroSource();
}

export async function pickSavePDFPathHost(defaultFilename: string): Promise<string> {
  if (!isMyGo()) return "";
  return Host.pickSavePDFPath(defaultFilename);
}

export async function revealAttachmentHost(attachmentId: string): Promise<void> {
  if (!isMyGo()) return;
  await Host.revealAttachment(attachmentId);
}

export async function openAttachmentExternalHost(attachmentId: string): Promise<void> {
  if (!isMyGo()) return;
  await Host.openAttachmentExternal(attachmentId);
}

/** Shows the attachment in the macOS Quick Look panel (spec §12.4); a no-op outside the desktop shell. */
export async function previewAttachmentHost(attachmentId: string): Promise<void> {
  if (!isMyGo()) return;
  await Host.previewAttachment(attachmentId);
}

export function parseContentDispositionFilename(header: string | null): string | undefined {
  if (!header) return undefined;
  const starMatch = /filename\*\s*=\s*(?:UTF-8|utf-8)''([^;\s]+)/i.exec(header);
  if (starMatch?.[1]) {
    try {
      const decoded = decodeURIComponent(starMatch[1]);
      if (decoded) return decoded;
    } catch {
      // Fall back to quoted filename parameter.
    }
  }
  const quotedMatch = /filename\s*=\s*"([^"]+)"/i.exec(header);
  if (quotedMatch?.[1]) return quotedMatch[1];
  const bareMatch = /filename\s*=\s*([^;\s]+)/i.exec(header);
  return bareMatch?.[1] || undefined;
}

async function readHTTPDownloadError(res: Response): Promise<Error> {
  let message = `HTTP ${res.status}`;
  try {
    const data = (await res.json()) as { error?: { message?: string; code?: string } };
    if (data?.error?.message) {
      message = data.error.message;
    } else if (data?.error?.code) {
      message = data.error.code;
    }
  } catch {
    // Non-JSON or HEAD empty error body; keep HTTP status fallback.
  }
  return new Error(message);
}

export async function exportAttachmentHost(
  attachmentId: string,
  suggestedName?: string,
): Promise<ExportAttachmentResult> {
  if (isMyGo()) {
    return Host.exportAttachment(attachmentId);
  }
  const baseUrl = getOpClientBaseUrl();
  const fetchFn = getOpClientFetch();
  const url = `${baseUrl}/api/v1/attachments/${encodeURIComponent(attachmentId)}/download`;
  const headers = getOpClientAuthHeaders();

  // Without custom auth headers (e.g., same-origin cookie session auth), probe
  // via HEAD first and let the browser stream the download directly without
  // buffering potentially large files into JS heap.
  if (!headers) {
    const headRes = await fetchFn(url, { method: "HEAD" });
    if (!headRes.ok) {
      throw await readHTTPDownloadError(headRes);
    }
    const filename =
      parseContentDispositionFilename(headRes.headers.get("content-disposition")) ??
      suggestedName ??
      `${attachmentId}.pdf`;
    triggerAnchorDownload(url, filename);
    return {
      exported: true,
      filename,
    };
  }

  const res = await fetchFn(url, { headers });
  if (!res.ok) {
    throw await readHTTPDownloadError(res);
  }
  const filename =
    parseContentDispositionFilename(res.headers.get("content-disposition")) ??
    suggestedName ??
    `${attachmentId}.pdf`;
  const blob = await res.blob();
  triggerBlobDownload(blob, filename);
  return {
    exported: true,
    filename,
  };
}

export async function downloadAnnotatedPDFWebHost(
  attachmentId: string,
  suggestedName?: string,
): Promise<ExportAttachmentResult> {
  const baseUrl = getOpClientBaseUrl();
  const fetchFn = getOpClientFetch();
  const url = `${baseUrl}/api/v1/attachments/${encodeURIComponent(attachmentId)}/annotated-pdf`;
  const headers = getOpClientAuthHeaders();
  const fallbackName = suggestedName
    ? suggestedName.toLowerCase().endsWith("-annotated.pdf")
      ? suggestedName
      : `${suggestedName.replace(/\.pdf$/i, "")}-annotated.pdf`
    : `${attachmentId}-annotated.pdf`;

  const res = await fetchFn(url, headers ? { headers } : undefined);
  if (!res.ok) {
    throw await readHTTPDownloadError(res);
  }
  const filename =
    parseContentDispositionFilename(res.headers.get("content-disposition")) ?? fallbackName;
  const blob = await res.blob();
  triggerBlobDownload(blob, filename);
  return {
    exported: true,
    filename,
  };
}

export async function consumePendingDeepLinkHost(): Promise<OpenAttachmentEvent | null> {
  if (!isMyGo()) return null;
  try {
    return await Host.consumePendingOpenTarget();
  } catch {
    return null;
  }
}

export function applyHostHomeDir(dataDir?: string): void {
  if (!dataDir) return;
  // Derive home dir only if path looks like /Users/<name> or /home/<name>.
  const macMatch = /^(\/Users\/[^/]+)/.exec(dataDir);
  if (macMatch?.[1]) {
    setCurrentHomeDir(macMatch[1]);
    return;
  }
  const linuxMatch = /^(\/home\/[^/]+)/.exec(dataDir);
  if (linuxMatch?.[1]) {
    setCurrentHomeDir(linuxMatch[1]);
  }
}

export async function showQuickPasteHost(): Promise<boolean> {
  if (!isMyGo()) return false;
  try {
    await Host.showQuickPaste();
    return true;
  } catch {
    return false;
  }
}

export async function hideQuickPasteHost(): Promise<void> {
  if (!isMyGo()) return;
  try {
    await Host.hideQuickPaste();
  } catch {
    // Ignore when quick-paste panel is unavailable in headless/web test mode.
  }
}

export async function copyQuickPasteTextHost(text: string): Promise<boolean> {
  if (!isMyGo()) return false;
  try {
    await Host.copyText(text);
    return true;
  } catch {
    return false;
  }
}

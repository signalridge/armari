export type UIPlatform = "mac" | "win" | "linux";
export type AppearanceMode = "system" | "light" | "dark";

let currentHomeDir: string | null = null;

function normalizeHomeDir(homeDir?: string | null): string | null {
  if (!homeDir) return null;
  const trimmed = homeDir.trim().replace(/\/+$/, "");
  if (!trimmed || trimmed === "/") return null;
  return trimmed;
}

/**
 * Sets the verified current user's Unix home directory (for example from Go's
 * os.UserHomeDir) so `formatPlatformPath(..., true)` only abbreviates paths
 * belonging to the current user.
 */
export function setCurrentHomeDir(homeDir?: string | null): void {
  currentHomeDir = normalizeHomeDir(homeDir);
}

/** Normalizes OS identifiers returned by backend or runtime bindings into UIPlatform. */
export function normalizeOS(os: string): UIPlatform {
  const lower = os.toLowerCase();
  if (lower === "windows" || lower === "win32" || lower === "win") return "win";
  if (lower === "darwin" || lower === "mac" || lower === "macos") return "mac";
  return "linux";
}

/** Infers the host platform from `navigator` heuristics when running in a browser context. */
export function guessNavigatorPlatform(): UIPlatform {
  if (typeof navigator === "undefined") return "mac";
  const ua = `${navigator.platform} ${navigator.userAgent}`.toLowerCase();
  if (ua.includes("win")) return "win";
  if (ua.includes("mac")) return "mac";
  return "linux";
}

/**
 * Formats an attachment path per platform conventions:
 * - macOS / Linux: preserves valid Unix filename characters (including `\`),
 *   and only abbreviates the verified current user's home directory to `~` when requested.
 * - Windows: full `C:\Users\...` path without `~` abbreviation.
 */
export function formatPlatformPath(
  rawPath: string,
  platform: UIPlatform,
  abbreviateHome = false,
  homeDir?: string | null,
): string {
  if (platform === "win") {
    if (rawPath.startsWith("/Users/")) {
      return ("C:" + rawPath).replaceAll("/", "\\");
    }
    if (rawPath.startsWith("~/")) {
      return ("C:\\Users\\me\\" + rawPath.slice(2)).replaceAll("/", "\\");
    }
    return rawPath;
  }

  if (!abbreviateHome) {
    return rawPath;
  }

  const home = normalizeHomeDir(homeDir !== undefined ? homeDir : currentHomeDir);
  if (!home) {
    return rawPath;
  }
  if (rawPath === home) {
    return "~";
  }
  if (rawPath.startsWith(home + "/")) {
    return "~" + rawPath.slice(home.length);
  }
  return rawPath;
}

/** Triggers a browser download from an anchor href without leaving stale DOM nodes. */
export function triggerAnchorDownload(href: string, filename: string): boolean {
  if (typeof document === "undefined" || !document.body) return false;
  const link = document.createElement("a");
  link.href = href;
  link.download = filename;
  document.body.appendChild(link);
  link.click();
  link.remove();
  return true;
}

/**
 * Creates a temporary object URL for `blob`, triggers a download as `filename`,
 * and revokes the object URL after `revokeDelayMs`.
 */
export function triggerBlobDownload(
  blob: Blob,
  filename: string,
  revokeDelayMs = 60_000,
): boolean {
  if (
    typeof document === "undefined" ||
    typeof URL === "undefined" ||
    typeof URL.createObjectURL !== "function"
  ) {
    return false;
  }
  const url = URL.createObjectURL(blob);
  const triggered = triggerAnchorDownload(url, filename);
  if (!triggered) {
    if (typeof URL.revokeObjectURL === "function") {
      URL.revokeObjectURL(url);
    }
    return false;
  }
  setTimeout(() => {
    if (typeof URL.revokeObjectURL === "function") {
      URL.revokeObjectURL(url);
    }
  }, revokeDelayMs);
  return true;
}

import { isMyGo, onPreferences, preferences } from "mygo-runtime";
import {
  formatPlatformPath,
  guessNavigatorPlatform,
  normalizeOS,
  setCurrentHomeDir,
  triggerAnchorDownload,
  triggerBlobDownload,
  type AppearanceMode,
  type UIPlatform,
} from "../api/platform";
import { AppInfo, Host } from "../mygo";
import { formatBytesLocale } from "./format";

export {
  formatPlatformPath,
  guessNavigatorPlatform,
  normalizeOS,
  setCurrentHomeDir,
  triggerAnchorDownload,
  triggerBlobDownload,
  type AppearanceMode,
  type UIPlatform,
};

let unsubPlatformPrefs: (() => void) | null = null;

/**
 * Resolves the host OS from MyGo's AppInfo.platform() binding when inside a
 * MyGo window, falling back to navigator heuristics in `bun run dev:web`.
 */
export async function detectPlatform(): Promise<{
  platform: UIPlatform;
  arch: string;
  inMyGo: boolean;
}> {
  const inMyGo = isMyGo();
  if (inMyGo) {
    try {
      const info = await AppInfo.platform();
      const maybeHome = (info as { homeDir?: string; home_dir?: string }).homeDir ??
        (info as { homeDir?: string; home_dir?: string }).home_dir;
      if (maybeHome) {
        setCurrentHomeDir(maybeHome);
      }
      return {
        platform: normalizeOS(info.os),
        arch: info.arch,
        inMyGo: true,
      };
    } catch {
      // Fall through to navigator fallback if binding call fails.
    }
  }
  return {
    platform: guessNavigatorPlatform(),
    arch: "unknown",
    inMyGo,
  };
}

export function applyPlatformAttributes(platform: UIPlatform, inMyGo: boolean): void {
  if (typeof document === "undefined") return;
  const root = document.documentElement;
  if (!root || !root.dataset) return;
  unsubPlatformPrefs?.();
  unsubPlatformPrefs = null;
  root.dataset.platform = platform;
  root.dataset.host = inMyGo ? "desktop" : "web";
  if (inMyGo && (platform === "mac" || platform === "win")) {
    const applyPrefs = (reduceTransparency: boolean) => {
      if (reduceTransparency) {
        delete root.dataset.vibrancy;
      } else {
        root.dataset.vibrancy = "true";
      }
    };
    try {
      applyPrefs(preferences().reduceTransparency);
      unsubPlatformPrefs = onPreferences((p) => applyPrefs(p.reduceTransparency));
    } catch {
      root.dataset.vibrancy = "true";
    }
  } else {
    delete root.dataset.vibrancy;
  }
}

export function applyAppearanceAttribute(mode: AppearanceMode): void {
  if (typeof document === "undefined") return;
  const root = document.documentElement;
  if (mode === "system") {
    delete root.dataset.appearance;
  } else {
    root.dataset.appearance = mode;
  }
  if (isMyGo() && typeof Host?.setAppearance === "function") {
    void Host.setAppearance(mode).catch(() => {});
  }
}

/**
 * Returns the backend-provided path unchanged for clipboard copying.
 */
export function formatClipboardPath(rawPath: string): string {
  return rawPath;
}

export function shortHash(sha256: string, length = 8): string {
  if (!sha256) return "";
  return sha256.slice(0, length);
}

export function formatBytes(bytes: number, locale?: string): string {
  return formatBytesLocale(bytes, locale);
}

export async function copyToClipboard(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // Fallback below
  }
  try {
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    const ok = document.execCommand("copy");
    ta.remove();
    return ok;
  } catch {
    return false;
  }
}

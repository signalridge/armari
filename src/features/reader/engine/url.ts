import { isMyGo } from "mygo-runtime";
import { detectPlatform, type UIPlatform } from "../../../ui/platform";

/** Validates an external PDF URI, allowing only http(s) and mailto URLs. */
export function sanitizeExternalLinkUrl(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol === "http:" || parsed.protocol === "https:" || parsed.protocol === "mailto:") {
      return parsed.href;
    }
    return null;
  } catch {
    return null;
  }
}

export const PDF_SCHEME = "armari-pdf";
export const PDF_HOST = "localhost";
export const WINDOWS_PDF_HOST = "armari-pdf.localhost";

export const FONT_SCHEME = "armari-font";
export const FONT_HOST = "localhost";
export const WINDOWS_FONT_HOST = "armari-font.localhost";

function validateAttachmentId(attachmentId: string): string {
  const id = attachmentId.trim();
  if (!id || id === "." || id === ".." || id.includes("/") || id.includes("\\") || id.includes("\0")) {
    throw new Error(`invalid attachment ID: ${attachmentId}`);
  }
  return id;
}

/**
 * Builds the platform-appropriate URL for an attachment served by armari's
 * custom PDF protocol (`armari-pdf://localhost/<id>` on macOS/Linux,
 * `http://armari-pdf.localhost/<id>` on Windows WebView2) or HTTP API
 * (`/api/v1/attachments/<id>/pdf`) in browser/headless mode.
 */
export function pdfAttachmentURL(
  attachmentId: string,
  platform: UIPlatform,
  runtime: "desktop" | "http" = "desktop",
): string {
  const id = validateAttachmentId(attachmentId);
  const encoded = encodeURIComponent(id);
  if (runtime === "http") {
    return `/api/v1/attachments/${encoded}/pdf`;
  }
  if (platform === "win") {
    return `http://${WINDOWS_PDF_HOST}/${encoded}`;
  }
  return `${PDF_SCHEME}://${PDF_HOST}/${encoded}`;
}

/**
 * Builds the URL for the system fallback font service (`armari-font://localhost/...`
 * on macOS/Linux, `http://armari-font.localhost/...` on Windows WebView2,
 * `/api/v1/fonts/...` in browser/headless HTTP mode).
 */
export function fontProtocolURL(
  subpath: string,
  platform: UIPlatform,
  runtime: "desktop" | "http" = "desktop",
): string {
  const clean = subpath.replace(/^\/+/, "");
  if (runtime === "http") {
    return clean ? `/api/v1/fonts/${clean}` : "/api/v1/fonts/manifest";
  }
  if (platform === "win") {
    return `http://${WINDOWS_FONT_HOST}/${clean}`;
  }
  return `${FONT_SCHEME}://${FONT_HOST}/${clean}`;
}

/**
 * Normalizes a PDF protocol URL for the target platform:
 * - On Windows (`win`), maps `armari-pdf://localhost/...` to `http://armari-pdf.localhost/...`
 *   per mygo's WebView2 schemehost convention.
 * - On macOS/Linux, maps `http://armari-pdf.localhost/...` back to `armari-pdf://localhost/...`.
 * Non-protocol HTTP(S) URLs are returned unchanged.
 */
export function resolvePDFProtocolURL(rawUrl: string, platform: UIPlatform): string {
  return normalizeSchemePair(rawUrl, PDF_SCHEME, PDF_HOST, WINDOWS_PDF_HOST, platform);
}

/**
 * Normalizes a font protocol URL (`armari-font://localhost/...` <->
 * `http://armari-font.localhost/...` on Windows) for the target platform.
 */
export function resolveFontProtocolURL(rawUrl: string, platform: UIPlatform): string {
  return normalizeSchemePair(rawUrl, FONT_SCHEME, FONT_HOST, WINDOWS_FONT_HOST, platform);
}

function normalizeSchemePair(
  rawUrl: string,
  scheme: string,
  hostName: string,
  windowsHost: string,
  platform: UIPlatform,
): string {
  let parsed: URL;
  try {
    parsed = new URL(rawUrl);
  } catch {
    return rawUrl;
  }

  if (parsed.username !== "" || parsed.password !== "" || parsed.port !== "") {
    return rawUrl;
  }

  const host = parsed.hostname.toLowerCase();
  if (platform === "win") {
    if (parsed.protocol === `${scheme}:` && host === hostName) {
      return `http://${windowsHost}${parsed.pathname}${parsed.search}${parsed.hash}`;
    }
    return rawUrl;
  }

  if (parsed.protocol === "http:" && host === windowsHost) {
    return `${scheme}://${hostName}${parsed.pathname}${parsed.search}${parsed.hash}`;
  }
  return rawUrl;
}

/**
 * Resolves the initial URL for the V1 verification page (`reader-dev.html`)
 * from query string parameters or the default `"v1"` attachment ID.
 */
export function resolveDevInitialURL(search: string, platform: UIPlatform): string {
  const params = new URLSearchParams(search);
  const override = params.get("url");
  if (override && override.trim() !== "") {
    return resolvePDFProtocolURL(override.trim(), platform);
  }
  return pdfAttachmentURL("v1", platform);
}

export async function resolveHostPlatform(explicitPlatform?: UIPlatform): Promise<UIPlatform> {
  let platform = explicitPlatform;
  if (!platform && typeof document !== "undefined") {
    const attr = document.documentElement?.dataset?.platform;
    if (attr === "win" || attr === "mac" || attr === "linux") {
      platform = attr;
    }
  }
  if (!platform) {
    const detected = await detectPlatform();
    platform = detected.platform;
  }
  return platform;
}

/**
 * Resolves `rawUrl` against either an explicit platform, `<html data-platform>`,
 * or `detectPlatform()` (which queries Go's `AppInfo.Platform()` in MyGo).
 */
export async function resolveRuntimePDFURL(
  rawUrl: string,
  explicitPlatform?: UIPlatform,
): Promise<string> {
  const platform = await resolveHostPlatform(explicitPlatform);
  return resolvePDFProtocolURL(rawUrl, platform);
}

/**
 * Resolves the fallback font manifest URL for the active runtime (desktop custom
 * protocol vs headless HTTP API).
 */
export async function resolveRuntimeFontManifestURL(
  explicitPlatform?: UIPlatform,
): Promise<string> {
  const platform = await resolveHostPlatform(explicitPlatform);
  return fontProtocolURL("manifest", platform, isMyGo() ? "desktop" : "http");
}

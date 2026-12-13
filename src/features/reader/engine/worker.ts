import pdfiumWasmAssetUrl from "@embedpdf/pdfium/pdfium.wasm?url";

/**
 * Resolves an explicit URL against the current app origin so WASM assets
 * are always loaded from our own origin (never CDN or implicit paths).
 */
export function resolveOwnOriginURL(assetPath: string): string {
  const base =
    typeof globalThis.location?.origin === "string" &&
    globalThis.location.origin !== "null" &&
    globalThis.location.origin !== ""
      ? globalThis.location.origin
      : typeof globalThis.location?.href === "string"
        ? globalThis.location.href
        : "";
  if (!base) {
    return assetPath;
  }
  try {
    return new URL(assetPath, base).href;
  } catch {
    return assetPath;
  }
}

/** Explicit own-origin URL for `@embedpdf/pdfium`'s `pdfium.wasm` binary. */
export function getEmbedPDFWasmUrl(): string {
  return resolveOwnOriginURL(pdfiumWasmAssetUrl);
}

/** Instantiates the single-threaded own-origin PDFium Web Worker so Vite bundles it cleanly. */
export function createEmbedPDFWorker(): Worker {
  return new Worker(new URL("./embedpdf-worker.ts", import.meta.url), { type: "module" });
}

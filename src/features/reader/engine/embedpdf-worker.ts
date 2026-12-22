/// <reference lib="webworker" />
import {
  EmbedPDFSession,
  type FontFetcher,
  type RangeFetcher,
} from "./embedpdf-core";
import { isWasmTrap, WORKER_CRASHED_MESSAGE } from "./embedpdf-recovery";
import type { FontManifest } from "./types";

type WorkerRequest =
  | {
      id: number;
      type: "open";
      docId: number;
      wasmUrl: string;
      wasmModule?: WebAssembly.Module;
      totalBytes: number;
      chunkSize: number;
      initialChunk: ArrayBuffer;
      headers?: Record<string, string>;
      manifest: FontManifest | null;
      fontBaseUrl: string;
    }
  | {
      id: number;
      type: "getPageDimensions";
      docId: number;
      pageIndex: number;
    }
  | {
      id: number;
      type: "renderPage";
      docId: number;
      pageIndex: number;
      widthPx: number;
      heightPx: number;
    }
  | {
      id: number;
      type: "getPageText";
      docId: number;
      pageIndex: number;
    }
  | {
      id: number;
      type: "getPageLinks";
      docId: number;
      pageIndex: number;
    }
  | {
      id: number;
      type: "searchPage";
      docId: number;
      pageIndex: number;
      query: string;
      caseSensitive: boolean;
    }
  | {
      id: number;
      type: "getOutline";
      docId: number;
    }
  | {
      id: number;
      type: "getPageLabels";
      docId: number;
    }
  | {
      id: number;
      type: "closeDoc";
      docId: number;
      destroySession?: boolean;
    }
  | {
      id: number;
      type: "rangeResponse";
      rangeReqId: number;
      ok: boolean;
      buffer?: ArrayBuffer;
      error?: string;
    };

let sessionPromise: Promise<EmbedPDFSession> | null = null;
let lastWasmUrl = "";
/**
 * Set after a WebAssembly trap. The linear memory and C++ state are unusable, so every
 * later request is refused with a fatal error until the main thread terminates this
 * worker and spawns a fresh one.
 */
let poisoned = false;
let nextRangeReqId = 1;
const pendingRangeRequests = new Map<
  number,
  { resolve: (buf: Uint8Array) => void; reject: (err: Error) => void }
>();

function getSession(wasmUrl: string, wasmModule?: WebAssembly.Module): Promise<EmbedPDFSession> {
  if (!sessionPromise) {
    lastWasmUrl = wasmUrl;
    sessionPromise = EmbedPDFSession.create({ wasmUrl, wasmModule });
  }
  return sessionPromise;
}

function resolveFontAssetUrl(baseUrl: string, fontUrlPath: string): string {
  if (fontUrlPath.startsWith("http://") || fontUrlPath.startsWith("https://") || fontUrlPath.startsWith("armari-font://")) {
    return fontUrlPath;
  }
  const cleanBase = baseUrl.replace(/\/+$/, "");
  const cleanPath = fontUrlPath.replace(/^\/+/, "");
  return `${cleanBase}/${cleanPath}`;
}

function makeFontFetcher(fontBaseUrl: string, headers?: Record<string, string>): FontFetcher {
  return {
    async fetchFont(_fontId: string, urlPath: string): Promise<Uint8Array | null> {
      const targetUrl = resolveFontAssetUrl(fontBaseUrl, urlPath);
      try {
        const res = await fetch(targetUrl, { headers });
        if (!res.ok) return null;
        return new Uint8Array(await res.arrayBuffer());
      } catch {
        return null;
      }
    },
    fetchFontSync(_fontId: string, urlPath: string): Uint8Array | null {
      if (typeof XMLHttpRequest === "undefined") return null;
      const targetUrl = resolveFontAssetUrl(fontBaseUrl, urlPath);
      try {
        const xhr = new XMLHttpRequest();
        xhr.open("GET", targetUrl, false);
        if (headers) {
          for (const [k, v] of Object.entries(headers)) {
            xhr.setRequestHeader(k, v);
          }
        }
        xhr.responseType = "arraybuffer";
        xhr.send();
        if (xhr.status === 200 && xhr.response instanceof ArrayBuffer) {
          return new Uint8Array(xhr.response);
        }
        return null;
      } catch {
        return null;
      }
    },
  };
}

function makeRangeFetcher(docId: number): RangeFetcher {
  return {
    fetchRange(begin: number, end: number): Promise<Uint8Array> {
      const rangeReqId = nextRangeReqId++;
      return new Promise((resolve, reject) => {
        pendingRangeRequests.set(rangeReqId, { resolve, reject });
        self.postMessage({
          type: "needRange",
          docId,
          rangeReqId,
          begin,
          end,
        });
      });
    },
  };
}

self.onmessage = async (ev: MessageEvent<WorkerRequest>) => {
  const req = ev.data;
  if (req.type === "rangeResponse") {
    const pending = pendingRangeRequests.get(req.rangeReqId);
    if (!pending) return;
    pendingRangeRequests.delete(req.rangeReqId);
    if (req.ok && req.buffer) {
      pending.resolve(new Uint8Array(req.buffer));
    } else {
      pending.reject(new Error(req.error ?? "Range fetch failed"));
    }
    return;
  }

  if (poisoned) {
    self.postMessage({ id: req.id, ok: false, error: WORKER_CRASHED_MESSAGE, fatal: true });
    return;
  }

  try {
    switch (req.type) {
      case "open": {
        const session = await getSession(req.wasmUrl, req.wasmModule);
        session.configureFonts(req.manifest, makeFontFetcher(req.fontBaseUrl, req.headers));
        const opened = await session.openDocument({
          docId: req.docId,
          totalBytes: req.totalBytes,
          chunkSize: req.chunkSize,
          initialChunk: new Uint8Array(req.initialChunk),
          fetcher: makeRangeFetcher(req.docId),
        });
        self.postMessage({
          id: req.id,
          ok: true,
          numPages: opened.numPages,
          fontStatus: session.getFontStatus(),
        });
        break;
      }

      case "getPageDimensions": {
        const session = await getSession(lastWasmUrl);
        const dims = await session.getPageDimensions(req.docId, req.pageIndex);
        self.postMessage({ id: req.id, ok: true, width: dims.width, height: dims.height });
        break;
      }

      case "renderPage": {
        const session = await getSession(lastWasmUrl);
        const res = await session.renderPage(
          req.docId,
          req.pageIndex,
          req.widthPx,
          req.heightPx,
        );
        self.postMessage(
          {
            id: req.id,
            ok: true,
            widthPoints: res.widthPoints,
            heightPoints: res.heightPoints,
            widthPx: res.widthPx,
            heightPx: res.heightPx,
            buffer: res.buffer.buffer,
            fontStatus: session.getFontStatus(),
          },
          [res.buffer.buffer],
        );
        break;
      }

      case "getPageText": {
        const session = await getSession(lastWasmUrl);
        const data = await session.getPageTextData(req.docId, req.pageIndex);
        self.postMessage({ id: req.id, ok: true, data });
        break;
      }

      case "getPageLinks": {
        const session = await getSession(lastWasmUrl);
        const links = await session.getPageLinks(req.docId, req.pageIndex);
        self.postMessage({ id: req.id, ok: true, links });
        break;
      }

      case "searchPage": {
        const session = await getSession(lastWasmUrl);
        const matches = await session.searchPage(
          req.docId,
          req.pageIndex,
          req.query,
          req.caseSensitive,
        );
        self.postMessage({ id: req.id, ok: true, matches });
        break;
      }

      case "getOutline": {
        const session = await getSession(lastWasmUrl);
        const outline = await session.getOutline(req.docId);
        self.postMessage({ id: req.id, ok: true, outline });
        break;
      }

      case "getPageLabels": {
        const session = await getSession(lastWasmUrl);
        const labels = await session.getPageLabels(req.docId);
        self.postMessage({ id: req.id, ok: true, labels });
        break;
      }

      case "closeDoc": {
        if (sessionPromise) {
          const session = await sessionPromise;
          session.closeDocument(req.docId);
          if (req.destroySession) {
            session.destroy();
            sessionPromise = null;
          }
        }
        self.postMessage({ id: req.id, ok: true });
        break;
      }
    }
  } catch (err) {
    const fatal = isWasmTrap(err);
    if (fatal) poisoned = true;
    self.postMessage({
      id: req.id,
      ok: false,
      error: err instanceof Error ? err.message : String(err),
      fatal,
    });
  }
};

import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { patchProperties, saveProperties } from "../../../testGlobals";
import { openRangeTransport } from "./transport";
import {
  fontProtocolURL,
  pdfAttachmentURL,
  resolveDevInitialURL,
  resolveFontProtocolURL,
  resolvePDFProtocolURL,
} from "./url";

let restoreGlobals: (() => void) | null = null;

beforeEach(() => {
  restoreGlobals = saveProperties(globalThis, ["fetch", "navigator"]);
});

afterEach(() => {
  restoreGlobals?.();
  restoreGlobals = null;
});

describe("PDF protocol URL mapping", () => {
  test("builds platform-specific attachment URLs", () => {
    expect(pdfAttachmentURL("v1", "win")).toBe("http://armari-pdf.localhost/v1");
    expect(pdfAttachmentURL("v1", "mac")).toBe("armari-pdf://localhost/v1");
    expect(pdfAttachmentURL("v1", "linux")).toBe("armari-pdf://localhost/v1");
    expect(pdfAttachmentURL("att 1", "win")).toBe("http://armari-pdf.localhost/att%201");
    expect(() => pdfAttachmentURL("", "win")).toThrow();
    expect(() => pdfAttachmentURL("../secret", "mac")).toThrow();
  });

  test("normalizes protocol URLs per platform", () => {
    expect(resolvePDFProtocolURL("armari-pdf://localhost/v1?x=1#p2", "win")).toBe(
      "http://armari-pdf.localhost/v1?x=1#p2",
    );
    expect(resolvePDFProtocolURL("ARMARI-PDF://LOCALHOST/att-123", "win")).toBe(
      "http://armari-pdf.localhost/att-123",
    );
    expect(resolvePDFProtocolURL("http://armari-pdf.localhost/v1", "mac")).toBe(
      "armari-pdf://localhost/v1",
    );
    expect(resolvePDFProtocolURL("http://127.0.0.1:8080/sample.pdf", "win")).toBe(
      "http://127.0.0.1:8080/sample.pdf",
    );
  });

  test("resolves reader-dev initial URL for Windows and Unix", () => {
    expect(resolveDevInitialURL("", "win")).toBe("http://armari-pdf.localhost/v1");
    expect(resolveDevInitialURL("", "mac")).toBe("armari-pdf://localhost/v1");
    expect(resolveDevInitialURL("", "linux")).toBe("armari-pdf://localhost/v1");
    expect(resolveDevInitialURL("?url=armari-pdf://localhost/v1", "win")).toBe(
      "http://armari-pdf.localhost/v1",
    );
    expect(resolveDevInitialURL("?url=http://127.0.0.1:9000/test.pdf", "win")).toBe(
      "http://127.0.0.1:9000/test.pdf",
    );
  });

  test("openRangeTransport maps armari-pdf:// to http://armari-pdf.localhost/ on Windows", async () => {
    const requestedUrls: string[] = [];
    const payload = new Uint8Array(128);

    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      requestedUrls.push(String(input));
      const hdr = new Headers(init?.headers).get("Range") ?? "";
      const m = /^bytes=(\d+)-(\d+)$/.exec(hdr);
      const start = Number(m?.[1] ?? 0);
      const end = Math.min(Number(m?.[2] ?? 63), payload.byteLength - 1);
      const slice = payload.slice(start, end + 1);
      return new Response(slice, {
        status: 206,
        headers: {
          "Content-Type": "application/pdf",
          "Content-Range": `bytes ${start}-${end}/${payload.byteLength}`,
          "Content-Length": String(slice.byteLength),
        },
      });
    }) as unknown as typeof fetch;

    const transport = await openRangeTransport("armari-pdf://localhost/v1", {
      platform: "win",
      rangeChunkSize: 64,
    });
    expect(transport.url).toBe("http://armari-pdf.localhost/v1");

    await transport.fetchRange(64, 128);

    expect(requestedUrls).toEqual([
      "http://armari-pdf.localhost/v1",
      "http://armari-pdf.localhost/v1",
    ]);
  });

  test("openRangeTransport auto-detects Windows from navigator when platform option is omitted", async () => {
    patchProperties(globalThis, {
      navigator: { platform: "Win32", userAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64)" },
    });
    let requestedUrl = "";
    const payload = new Uint8Array(64);
    globalThis.fetch = (async (input: RequestInfo | URL) => {
      requestedUrl = String(input);
      return new Response(payload, {
        status: 206,
        headers: {
          "Content-Type": "application/pdf",
          "Content-Range": "bytes 0-63/64",
          "Content-Length": "64",
        },
      });
    }) as unknown as typeof fetch;

    await openRangeTransport("armari-pdf://localhost/v1", { rangeChunkSize: 64 });
    expect(requestedUrl).toBe("http://armari-pdf.localhost/v1");
  });

  test("maps font protocol URLs across desktop platforms and HTTP mode", () => {
    expect(fontProtocolURL("manifest", "mac", "desktop")).toBe("armari-font://localhost/manifest");
    expect(fontProtocolURL("manifest", "win", "desktop")).toBe("http://armari-font.localhost/manifest");
    expect(fontProtocolURL("gb2312", "linux", "http")).toBe("/api/v1/fonts/gb2312");
    expect(resolveFontProtocolURL("armari-font://localhost/shiftjis", "win")).toBe(
      "http://armari-font.localhost/shiftjis",
    );
    expect(resolveFontProtocolURL("http://armari-font.localhost/shiftjis", "mac")).toBe(
      "armari-font://localhost/shiftjis",
    );
  });
});

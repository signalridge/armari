import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { patchProperties, saveProperties } from "../testGlobals";
import { configureOpClient, resetOpClient } from "./client";
import { exportAttachmentHost, parseContentDispositionFilename } from "./host";

let restoreGlobalProps: (() => void) | null = null;
let restoreUrlProps: (() => void) | null = null;

beforeEach(() => {
  restoreGlobalProps = saveProperties(globalThis, ["fetch", "document", "setTimeout"]);
  restoreUrlProps = saveProperties(URL, ["createObjectURL", "revokeObjectURL"]);
});

afterEach(() => {
  restoreUrlProps?.();
  restoreUrlProps = null;
  restoreGlobalProps?.();
  restoreGlobalProps = null;
  resetOpClient();
});

describe("attachment download & export host adapter", () => {
  test("parseContentDispositionFilename decodes UTF-8 filename* and quoted fallback", () => {
    expect(
      parseContentDispositionFilename(
        `attachment; filename="paper.pdf"; filename*=UTF-8''%E8%AE%BA%E6%96%87-2026.pdf`,
      ),
    ).toBe("论文-2026.pdf");
    expect(parseContentDispositionFilename(`attachment; filename="Smith2024.pdf"`)).toBe(
      "Smith2024.pdf",
    );
    expect(parseContentDispositionFilename(null)).toBeUndefined();
  });

  test("exportAttachmentHost honors opClient baseUrl/fetch/auth and defers blob URL revocation", async () => {
    let capturedUrl = "";
    let capturedAuth = "";
    let capturedMethod = "GET";
    let clickedDownload = "";
    let clickedHref = "";
    let revokedUrl = "";

    const customFetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      capturedUrl = String(input);
      capturedMethod = init?.method ?? "GET";
      const headers = new Headers(init?.headers);
      capturedAuth = headers.get("Authorization") ?? "";
      return new Response(new Uint8Array([0x25, 0x50, 0x44, 0x46]), {
        status: 200,
        headers: {
          "Content-Type": "application/pdf",
          "Content-Disposition": `attachment; filename=Smith2024.pdf`,
        },
      });
    }) as unknown as typeof fetch;

    configureOpClient({
      baseUrl: "http://127.0.0.1:43115/",
      token: "tok-secret",
      fetch: customFetch,
    });

    const scheduledRevokes: Array<() => void> = [];
    const restoreTimeout = patchProperties(globalThis, {
      setTimeout: ((fn: () => void) => {
        scheduledRevokes.push(fn);
        return 1;
      }) as unknown as typeof setTimeout,
    });

    try {
      const fakeLink = {
        href: "",
        download: "",
        click() {
          clickedDownload = this.download;
          clickedHref = this.href;
        },
        remove() {},
      };
      patchProperties(globalThis, {
        document: {
          createElement: () => fakeLink,
          body: { appendChild: () => {} },
        },
      });
      URL.createObjectURL = () => "blob:armari-test-1";
      URL.revokeObjectURL = (u: string) => {
        revokedUrl = u;
      };

      const res = await exportAttachmentHost("att-42", "fallback.pdf");
      expect(capturedMethod).toBe("GET");
      expect(capturedUrl).toBe("http://127.0.0.1:43115/api/v1/attachments/att-42/download");
      expect(capturedAuth).toBe("Bearer tok-secret");
      expect(clickedDownload).toBe("Smith2024.pdf");
      expect(clickedHref).toBe("blob:armari-test-1");
      // Must NOT revoke synchronously before browser starts the async download.
      expect(revokedUrl).toBe("");
      expect(scheduledRevokes.length).toBe(1);
      scheduledRevokes[0]?.();
      expect(revokedUrl).toBe("blob:armari-test-1");
      expect(res).toEqual({
        exported: true,
        filename: "Smith2024.pdf",
      });
    } finally {
      restoreTimeout();
    }
  });

  test("exportAttachmentHost streams directly via HEAD + anchor download when no custom auth headers are active", async () => {
    let capturedUrl = "";
    let capturedMethod = "";
    let clickedDownload = "";
    let clickedHref = "";

    const customFetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      capturedUrl = String(input);
      capturedMethod = init?.method ?? "GET";
      return new Response(null, {
        status: 200,
        headers: {
          "Content-Type": "application/pdf",
          "Content-Disposition": `attachment; filename*=utf-8''%E8%AE%BA%E6%96%87.pdf`,
        },
      });
    }) as unknown as typeof fetch;

    configureOpClient({
      baseUrl: "http://127.0.0.1:43115",
      fetch: customFetch,
    });

    const fakeLink = {
      href: "",
      download: "",
      click() {
        clickedDownload = this.download;
        clickedHref = this.href;
      },
      remove() {},
    };
    patchProperties(globalThis, {
      document: {
        createElement: () => fakeLink,
        body: { appendChild: () => {} },
      },
    });

    const res = await exportAttachmentHost("att-42");
    expect(capturedMethod).toBe("HEAD");
    expect(capturedUrl).toBe("http://127.0.0.1:43115/api/v1/attachments/att-42/download");
    expect(clickedDownload).toBe("论文.pdf");
    expect(clickedHref).toBe("http://127.0.0.1:43115/api/v1/attachments/att-42/download");
    expect(res).toEqual({
      exported: true,
      filename: "论文.pdf",
    });
  });

  test("exportAttachmentHost surfaces structured backend error when download is rejected", async () => {
    configureOpClient({
      baseUrl: "http://127.0.0.1:43115",
      token: "tok-secret",
      fetch: (async () =>
        new Response(
          JSON.stringify({
            error: {
              code: "conflict",
              message: "attachment file digest or size does not match recorded hash",
            },
          }),
          { status: 409, headers: { "Content-Type": "application/json" } },
        )) as unknown as typeof fetch,
    });

    await expect(exportAttachmentHost("att-bad")).rejects.toThrow(
      "attachment file digest or size does not match recorded hash",
    );
  });
});

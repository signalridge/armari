import { describe, expect, test } from "bun:test";
import { EmbedPDFSession } from "./embedpdf-core";
import { openEmbedPDF } from "./embedpdf";
import {
  isWasmTrap,
  MAX_CONSECUTIVE_WORKER_CRASHES,
  recoveryBackoffMs,
  WorkerCrashedError,
} from "./embedpdf-recovery";
import { patchProperties } from "../../../testGlobals";

interface MockWorkerPlan {
  /** Called for each renderPage; return true to answer with a fatal trap instead of a bitmap. */
  trapRender: (workerIndex: number, pageIndex: number) => boolean;
  /** When set, range fetches starting at byte 100 wait for this promise before answering. */
  slowRange?: Promise<void>;
}

function installFakeWorkers(plan: MockWorkerPlan) {
  const workers: MockWorker[] = [];
  const events: string[] = [];

  class MockWorker {
    readonly index = workers.length;
    terminated = false;
    onmessage: ((ev: MessageEvent) => void) | null = null;
    onerror: ((ev: ErrorEvent) => void) | null = null;
    opens = 0;
    lastDocId = 0;
    rangeReplies: Array<Record<string, unknown>> = [];

    constructor() {
      workers.push(this);
      events.push(`spawn#${this.index}`);
    }

    postMessage(msg: Record<string, unknown>) {
      const id = msg.id as number;
      const type = msg.type as string;
      if (type === "rangeResponse") {
        this.rangeReplies.push(msg);
        return;
      }
      if (type === "open") this.lastDocId = Number(msg.docId);
      queueMicrotask(() => {
        if (this.terminated) return;
        const reply = (data: Record<string, unknown>) =>
          this.onmessage?.({ data: { id, ...data } } as MessageEvent);
        if (type === "open") {
          this.opens += 1;
          events.push(`open#${this.index}`);
          reply({ ok: true, numPages: 5, fontStatus: { available: true, missingCharsets: [], loadedFamilies: [] } });
        } else if (type === "getPageDimensions") {
          reply({ ok: true, width: 612, height: 792 });
        } else if (type === "renderPage") {
          const pageIndex = Number(msg.pageIndex);
          if (plan.trapRender(this.index, pageIndex)) {
            events.push(`trap#${this.index}:p${pageIndex}`);
            reply({ ok: false, error: "Unreachable code should not be executed", fatal: true });
            return;
          }
          events.push(`render#${this.index}:p${pageIndex}`);
          const w = Number(msg.widthPx);
          const h = Number(msg.heightPx);
          reply({ ok: true, buffer: new Uint8ClampedArray(w * h * 4).buffer });
        } else {
          reply({ ok: true });
        }
      });
    }

    terminate() {
      this.terminated = true;
      events.push(`terminate#${this.index}`);
    }
  }
  return { MockWorker, workers, events };
}

function fakeCanvas(): HTMLCanvasElement {
  const ctx = { putImageData() {}, drawImage() {} };
  return { width: 0, height: 0, style: {}, getContext: () => ctx } as unknown as HTMLCanvasElement;
}

async function withFakeEnvironment<T>(
  plan: MockWorkerPlan,
  body: (env: ReturnType<typeof installFakeWorkers>) => Promise<T>,
): Promise<T> {
  const env = installFakeWorkers(plan);
  const pdf = new TextEncoder().encode("%PDF-1.4\n".repeat(40));
  const restoreWasm = patchProperties(WebAssembly, { compile: async () => ({}) as WebAssembly.Module });
  const restoreGlobals = patchProperties(globalThis, {
    window: { devicePixelRatio: 1 },
    ImageData: class {
      constructor(
        public data: Uint8ClampedArray,
        public width: number,
        public height: number,
      ) {}
    },
    Worker: env.MockWorker,
    fetch: async (input: string | URL | Request, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (url.includes("/fonts/")) {
        return new Response(JSON.stringify({ available: true, fonts: [], missingCharsets: [] }), { status: 200 });
      }
      if (url.includes("pdfium.wasm")) return new Response(new Uint8Array([0, 97, 115, 109]), { status: 200 });
      const rangeHeader = new Headers(typeof input === "object" && "headers" in input ? input.headers : init?.headers).get("Range");
      if (plan.slowRange && rangeHeader?.startsWith("bytes=100-")) await plan.slowRange;
      return new Response(pdf.buffer as ArrayBuffer, {
        status: 206,
        headers: {
          "Content-Range": `bytes 0-${pdf.byteLength - 1}/${pdf.byteLength}`,
          "Content-Length": String(pdf.byteLength),
        },
      });
    },
    document: { documentElement: { dataset: { platform: "mac" } }, createElement: () => fakeCanvas() },
  });
  try {
    return await body(env);
  } finally {
    restoreGlobals();
    restoreWasm();
  }
}

const OPEN_OPTIONS = {
  renderMode: "managed" as const,
  platform: "mac" as const,
  fontManifestUrl: "https://localhost:7777/api/v1/fonts/manifest",
};
const PDF_URL = "https://localhost:7777/api/v1/attachments/a1/pdf";

describe("PDFium worker trap recovery", () => {
  test("a trap respawns the worker, re-opens the document, and the render succeeds on the new worker", async () => {
    await withFakeEnvironment(
      { trapRender: (workerIndex) => workerIndex === 0 },
      async ({ workers, events }) => {
        const viewer = await openEmbedPDF(null, PDF_URL, OPEN_OPTIONS);
        const result = await viewer.renderPageInto(2, fakeCanvas(), null, 1, { skipTextLayer: true });
        expect(result.page).toBe(2);
        expect(workers.length).toBe(2);
        expect(workers[0]!.terminated).toBe(true);
        // Late messages from the poisoned worker are dropped: its handlers are detached.
        expect(workers[0]!.onmessage).toBeNull();
        expect(events.indexOf("open#1")).toBeGreaterThan(events.indexOf("terminate#0"));
        expect(events.indexOf("render#1:p1")).toBeGreaterThan(events.indexOf("open#1"));
        await viewer.close();
      },
    );
  });

  test("a slow range fetch from a crashed worker is never delivered to its replacement", async () => {
    let release!: () => void;
    const slowRange = new Promise<void>((resolve) => {
      release = resolve;
    });
    await withFakeEnvironment(
      { trapRender: (workerIndex) => workerIndex === 0, slowRange },
      async ({ workers }) => {
        const viewer = await openEmbedPDF(null, PDF_URL, OPEN_OPTIONS);
        const old = workers[0]!;
        // The old worker asks for a range, then traps; the fetch is still pending.
        old.onmessage?.({
          data: { type: "needRange", docId: old.lastDocId, rangeReqId: 1, begin: 100, end: 200 },
        } as MessageEvent);
        await viewer.renderPageInto(2, fakeCanvas(), null, 1, { skipTextLayer: true });
        expect(workers.length).toBe(2);
        release();
        await new Promise((resolve) => setTimeout(resolve, 20));
        expect(workers[1]!.rangeReplies).toEqual([]);
        await viewer.close();
      },
    );
  });

  test("concurrent in-flight renders share one recovery and all succeed", async () => {
    await withFakeEnvironment(
      { trapRender: (workerIndex) => workerIndex === 0 },
      async ({ workers }) => {
        const viewer = await openEmbedPDF(null, PDF_URL, OPEN_OPTIONS);
        const [a, b, c] = await Promise.all([
          viewer.renderPageInto(1, fakeCanvas(), null, 1, { skipTextLayer: true }),
          viewer.renderPageInto(2, fakeCanvas(), null, 1, { skipTextLayer: true }),
          viewer.renderPageInto(3, fakeCanvas(), null, 1, { skipTextLayer: true }),
        ]);
        expect([a.page, b.page, c.page]).toEqual([1, 2, 3]);
        expect(workers.length).toBe(2);
        expect(workers[1]!.opens).toBe(1);
        await viewer.close();
      },
    );
  });

  test("a deterministic trap stops after the crash budget with a classified error (no respawn loop)", async () => {
    await withFakeEnvironment({ trapRender: () => true }, async ({ workers }) => {
      const viewer = await openEmbedPDF(null, PDF_URL, OPEN_OPTIONS);
      try {
        const failure = await viewer
          .renderPageInto(1, fakeCanvas(), null, 1, { skipTextLayer: true })
          .then(() => null, (err: unknown) => err);
        expect(failure).toBeInstanceOf(WorkerCrashedError);
        expect((failure as WorkerCrashedError).code).toBe("worker-crashed");
        // Initial worker plus one respawn per allowed recovery, never more.
        expect(workers.length).toBe(1 + MAX_CONSECUTIVE_WORKER_CRASHES);
        const spawned = workers.length;
        // Further calls fail fast instead of spawning more workers.
        await expect(viewer.renderPageInto(2, fakeCanvas(), null, 1, { skipTextLayer: true })).rejects.toBeInstanceOf(
          WorkerCrashedError,
        );
        expect(workers.length).toBe(spawned);
      } finally {
        await viewer.close();
      }
    });
  });

  test("retryAfterCrash after a spent budget resets it and re-opens the document in a fresh worker", async () => {
    let trapping = true;
    await withFakeEnvironment({ trapRender: () => trapping }, async ({ workers }) => {
      const viewer = await openEmbedPDF(null, PDF_URL, OPEN_OPTIONS);
      try {
        await expect(viewer.renderPageInto(1, fakeCanvas(), null, 1, { skipTextLayer: true })).rejects.toBeInstanceOf(
          WorkerCrashedError,
        );
        const spawned = workers.length;
        trapping = false;
        await viewer.retryAfterCrash!();
        // The last worker trapped and was terminated, so the retry respawns once and re-opens there.
        expect(workers.length).toBe(spawned + 1);
        const fresh = workers[spawned]!;
        expect(fresh.opens).toBe(1);
        // The crash budget is back: a render now succeeds without further respawns or opens.
        const res = await viewer.renderPageInto(2, fakeCanvas(), null, 1, { skipTextLayer: true });
        expect(res.page).toBe(2);
        expect(workers.length).toBe(spawned + 1);
        expect(fresh.opens).toBe(1);
      } finally {
        await viewer.close();
      }
    });
  });

  test("retryAfterCrash is a no-op re-open when the document is already open in the live worker", async () => {
    await withFakeEnvironment({ trapRender: () => false }, async ({ workers }) => {
      const viewer = await openEmbedPDF(null, PDF_URL, OPEN_OPTIONS);
      try {
        expect(workers[0]!.opens).toBe(1);
        await viewer.retryAfterCrash!();
        expect(workers[0]!.opens).toBe(1);
        expect(workers.length).toBe(1);
      } finally {
        await viewer.close();
      }
    });
  });

  test("retryAfterCrash rejects on a closed viewer", async () => {
    await withFakeEnvironment({ trapRender: () => false }, async () => {
      const viewer = await openEmbedPDF(null, PDF_URL, OPEN_OPTIONS);
      await viewer.close();
      await expect(viewer.retryAfterCrash!()).rejects.toThrow("closed");
    });
  });

  test("helpers: trap classification and exponential backoff", () => {
    expect(isWasmTrap(new WebAssembly.RuntimeError("unreachable"))).toBe(true);
    expect(isWasmTrap(new Error("unreachable"))).toBe(false);
    expect(recoveryBackoffMs(1)).toBeLessThan(recoveryBackoffMs(2));
    expect(recoveryBackoffMs(3)).toBe(recoveryBackoffMs(1) * 4);
  });

  test("worker poisons itself after a trap: later requests get a fatal reply and never touch the session", async () => {
    const posted: Array<Record<string, unknown>> = [];
    const origCreate = EmbedPDFSession.create;
    let creates = 0;
    EmbedPDFSession.create = (async () => {
      creates += 1;
      return {
        configureFonts() {},
        getFontStatus: () => ({ available: true, missingCharsets: [], loadedFamilies: [] }),
        async openDocument() {
          throw new WebAssembly.RuntimeError("Unreachable code should not be executed");
        },
        async getPageDimensions() {
          return { width: 1, height: 1 };
        },
      };
    }) as unknown as typeof EmbedPDFSession.create;
    const restore = patchProperties(globalThis, {
      self: { postMessage: (m: Record<string, unknown>) => posted.push(m) } as unknown as typeof globalThis,
    });
    try {
      await import("./embedpdf-worker");
      const handler = (globalThis as unknown as { self: { onmessage: (ev: { data: unknown }) => Promise<void> } }).self
        .onmessage;
      await handler({
        data: {
          id: 1,
          type: "open",
          docId: 1,
          wasmUrl: "x",
          totalBytes: 10,
          chunkSize: 10,
          initialChunk: new ArrayBuffer(10),
          manifest: null,
          fontBaseUrl: "",
        },
      });
      expect(posted[0]).toMatchObject({ id: 1, ok: false, fatal: true });
      await handler({ data: { id: 2, type: "getPageDimensions", docId: 1, pageIndex: 0 } });
      expect(posted[1]).toMatchObject({ id: 2, ok: false, fatal: true });
      expect(creates).toBe(1);
    } finally {
      EmbedPDFSession.create = origCreate;
      restore();
    }
  });
});

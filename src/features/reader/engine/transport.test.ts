import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { saveProperties } from "../../../testGlobals";
import { openRangeTransport, parseContentRange } from "./transport";

let restoreFetch: (() => void) | null = null;

beforeEach(() => {
  restoreFetch = saveProperties(globalThis, ["fetch"]);
});

afterEach(() => {
  restoreFetch?.();
  restoreFetch = null;
});

function makePayload(size: number): Uint8Array {
  const buf = new Uint8Array(size);
  for (let i = 0; i < size; i += 1) {
    buf[i] = i & 0xff;
  }
  return buf;
}

describe("ArmariRangeTransport / openRangeTransport", () => {
  test("initial 200 response aborts stream before reading full body", async () => {
    const body = makePayload(4096);
    let streamCancelled = false;
    let chunksPulled = 0;

    globalThis.fetch = (async () => {
      const stream = new ReadableStream<Uint8Array>(
        {
          pull(controller) {
            chunksPulled += 1;
            if (chunksPulled === 1) {
              controller.enqueue(body);
            } else {
              controller.close();
            }
          },
          cancel() {
            streamCancelled = true;
          },
        },
        { highWaterMark: 0 },
      );
      return new Response(stream, {
        status: 200,
        headers: {
          "Content-Type": "application/pdf",
          "Content-Length": String(body.byteLength),
        },
      });
    }) as unknown as typeof fetch;

    await expect(
      openRangeTransport("armari-pdf://localhost/v1", { rangeChunkSize: 64 }),
    ).rejects.toThrow(/200|206/);
    expect(streamCancelled).toBe(true);
    expect(chunksPulled).toBe(0);
  });

  test("subsequent fetchRange rejects 200 response without reading body", async () => {
    const full = makePayload(4096);
    let callNum = 0;
    let secondCancelled = false;
    let secondPulled = 0;

    globalThis.fetch = (async () => {
      callNum += 1;
      if (callNum === 1) {
        return new Response(full.slice(0, 64), {
          status: 206,
          headers: {
            "Content-Type": "application/pdf",
            "Content-Range": `bytes 0-63/${full.byteLength}`,
            "Content-Length": "64",
          },
        });
      }
      const stream = new ReadableStream<Uint8Array>(
        {
          pull(controller) {
            secondPulled += 1;
            if (secondPulled === 1) {
              controller.enqueue(full);
            } else {
              controller.close();
            }
          },
          cancel() {
            secondCancelled = true;
          },
        },
        { highWaterMark: 0 },
      );
      return new Response(stream, {
        status: 200,
        headers: {
          "Content-Type": "application/pdf",
          "Content-Length": String(full.byteLength),
        },
      });
    }) as unknown as typeof fetch;

    const transport = await openRangeTransport("armari-pdf://localhost/v1", {
      rangeChunkSize: 64,
    });

    await expect(transport.fetchRange(128, 192)).rejects.toThrow(/200|206/);
    expect(secondCancelled).toBe(true);
    expect(secondPulled).toBe(0);
  });

  test("rejects mismatched 206 Content-Range start, end, total, or oversized body", async () => {
    const full = makePayload(512);

    globalThis.fetch = (async () =>
      new Response(full.slice(0, 128), {
        status: 206,
        headers: {
          "Content-Range": "bytes 0-127/512",
          "Content-Length": "128",
        },
      })) as unknown as typeof fetch;
    await expect(
      openRangeTransport("armari-pdf://localhost/v1", { rangeChunkSize: 64 }),
    ).rejects.toThrow(/Content-Range end/);

    let step = 0;
    globalThis.fetch = (async () => {
      step += 1;
      if (step === 1) {
        return new Response(full.slice(0, 64), {
          status: 206,
          headers: {
            "Content-Range": "bytes 0-63/512",
            "Content-Length": "64",
          },
        });
      }
      if (step === 2) {
        return new Response(full.slice(128, 192), {
          status: 206,
          headers: {
            "Content-Range": "bytes 128-191/1024",
            "Content-Length": "64",
          },
        });
      }
      return new Response(makePayload(96).buffer as ArrayBuffer, {
        status: 206,
        headers: {
          "Content-Range": "bytes 128-191/512",
        },
      });
    }) as unknown as typeof fetch;

    const transport = await openRangeTransport("armari-pdf://localhost/v1", {
      rangeChunkSize: 64,
    });

    await expect(transport.fetchRange(128, 192)).rejects.toThrow(/Content-Range total/);
    await expect(transport.fetchRange(128, 192)).rejects.toThrow(/unexpected response body length/);
  });

  test("accepts valid 206 initial and subsequent ranges including clamped EOF chunk", async () => {
    const full = makePayload(200);
    globalThis.fetch = (async (_input: unknown, init?: RequestInit) => {
      const hdr = new Headers(init?.headers).get("Range") ?? "";
      const m = /^bytes=(\d+)-(\d+)$/.exec(hdr);
      if (!m) {
        return new Response(null, { status: 416 });
      }
      const start = Number(m[1]);
      const end = Math.min(Number(m[2]), full.byteLength - 1);
      const slice = full.slice(start, end + 1);
      return new Response(slice, {
        status: 206,
        headers: {
          "Content-Type": "application/pdf",
          "Content-Range": `bytes ${start}-${end}/${full.byteLength}`,
          "Content-Length": String(slice.byteLength),
        },
      });
    }) as unknown as typeof fetch;

    const transport = await openRangeTransport("armari-pdf://localhost/v1", {
      rangeChunkSize: 64,
    });
    expect(transport.length).toBe(200);
    expect(transport.fetchedBytes).toBe(64);
    expect(transport.requestCount).toBe(1);
    expect(transport.takeInitialChunk()).toEqual(full.slice(0, 64));

    const chunk = await transport.fetchRange(150, 250);
    expect(chunk).toEqual(full.slice(150, 200));
    expect(transport.fetchedBytes).toBe(114);
    expect(transport.requestCount).toBe(2);
  });

  test("parseContentRange rejects invalid headers", () => {
    expect(parseContentRange(null)).toBeNull();
    expect(parseContentRange("bytes */100")).toBeNull();
    expect(parseContentRange("bytes 10-5/100")).toBeNull();
    expect(parseContentRange("bytes 0-100/100")).toBeNull();
    expect(parseContentRange("bytes 0-63/100")).toEqual({ start: 0, end: 63, total: 100 });
  });
});

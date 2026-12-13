import { describe, expect, test } from "bun:test";
import {
  OP_MANIFEST,
  OpClientError,
  createDesktopOpClient,
  createHTTPOpClient,
  parseOpError,
} from "./ops.gen";

function sseStream(chunks: string[]): ReadableStream<Uint8Array> {
  const enc = new TextEncoder();
  return new ReadableStream<Uint8Array>({
    start(controller) {
      for (const c of chunks) {
        controller.enqueue(enc.encode(c));
      }
      controller.close();
    },
  });
}

describe("generated typed TS op client", () => {
  test("createHTTPOpClient never injects requestId into body and only sends Idempotency-Key for idempotent ops", async () => {
    const calls: Array<{ url: string; init?: RequestInit }> = [];
    const fakeFetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      calls.push({ url: String(input), init });
      const body = init?.body ? JSON.parse(String(init.body)) : {};
      if ("requestId" in body) {
        return new Response(
          JSON.stringify({
            error: {
              code: "invalidArgument",
              message: "unexpected field requestId",
              retryable: false,
            },
          }),
          { status: 400, headers: { "Content-Type": "application/json" } },
        );
      }
      if (body.selector?.id === "missing") {
        return new Response(
          JSON.stringify({
            error: {
              code: "notFound",
              message: "paper not found",
              retryable: false,
              commitState: "notCommitted",
            },
          }),
          { status: 404, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response(
        JSON.stringify({
          id: body.selector?.id ?? "p1",
          seq: 1,
          revision: 1,
          status: "ok",
          type: "article",
          title: "Test Paper",
          abstract: "",
          venue: "Conf",
          venueShort: "C",
          rating: 0,
          flagged: false,
          private: false,
          readStatus: "unread",
          addedAt: 1,
          updatedAt: 1,
          creators: [],
          tags: [],
          collections: [],
          attachments: [],
          notes: [],
          hasFulltext: false,
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      );
    }) as typeof globalThis.fetch;

    const client = createHTTPOpClient({
      baseUrl: "http://127.0.0.1:43115",
      token: "secret-tok",
      fetch: fakeFetch,
    });

    const out = await client.paper.get(
      { selector: { id: "p-123" } },
      { requestId: "req-1" },
    );
    expect(out.id).toBe("p-123");
    expect(calls[0]?.url).toBe("http://127.0.0.1:43115/api/v1/ops/paper.get");
    const hdrs = calls[0]?.init?.headers as Record<string, string>;
    expect(hdrs.Authorization).toBe("Bearer secret-tok");
    expect(hdrs["Idempotency-Key"]).toBeUndefined();
    expect(calls[0]?.init?.body).toBe('{"selector":{"id":"p-123"}}');

    // Simulate an op whose manifest entry accepts requestId to verify header-only delivery.
    (OP_MANIFEST["paper.get"] as { idempotent?: boolean }).idempotent = true;
    try {
      await client.paper.get({ selector: { id: "p-456" } }, { requestId: "req-2" });
      const hdrs2 = calls[1]?.init?.headers as Record<string, string>;
      expect(hdrs2["Idempotency-Key"]).toBe("req-2");
      expect(calls[1]?.init?.body).toBe('{"selector":{"id":"p-456"}}');
    } finally {
      delete (OP_MANIFEST["paper.get"] as { idempotent?: boolean }).idempotent;
    }

    await expect(client.paper.get({ selector: { id: "missing" } })).rejects.toMatchObject({
      code: "notFound",
      message: "paper not found",
      commitState: "notCommitted",
    });
  });

  test("parseOpError decodes structured JSON from Go Ops.Invoke error", () => {
    const err = parseOpError(
      new Error(
        JSON.stringify({
          code: "revisionConflict",
          message: "resource was modified concurrently",
          retryable: false,
          commitState: "notCommitted",
        }),
      ),
    );
    expect(err).toBeInstanceOf(OpClientError);
    expect(err.code).toBe("revisionConflict");
    expect(err.commitState).toBe("notCommitted");
  });

  test("createHTTPOpClient subscribeEvents authenticates with Bearer fetch stream, resumes with Last-Event-ID, and aborts", async () => {
    const requests: Array<{ url: string; headers: Record<string, string>; aborted: boolean }> = [];
    let attempt = 0;

    const fakeFetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const headers = (init?.headers ?? {}) as Record<string, string>;
      const rec = { url: String(input), headers, aborted: false };
      init?.signal?.addEventListener("abort", () => {
        rec.aborted = true;
      });
      requests.push(rec);
      attempt++;
      if (attempt === 1) {
        return new Response(
          sseStream([
            'id: 10:1\nevent: paper\ndata: {"epoch":10,"seq":1,"domain":"paper","generation":{"paper":1,"job":0,"config":0},"timestamp":1}\n\n',
            'id: 10:3\nevent: paper\ndata: {"epoch":10,"seq":3,"domain":"paper","generation":{"paper":2,"job":0,"config":0},"timestamp":2}\n\n',
          ]),
          { status: 200, headers: { "Content-Type": "text/event-stream" } },
        );
      }
      return new Response(
        sseStream([
          'id: 11:1\nevent: job\ndata: {"epoch":11,"seq":1,"domain":"job","generation":{"paper":0,"job":1,"config":0},"timestamp":3}\n\n',
        ]),
        { status: 200, headers: { "Content-Type": "text/event-stream" } },
      );
    }) as typeof globalThis.fetch;

    const client = createHTTPOpClient({
      baseUrl: "http://127.0.0.1:43115",
      token: "stream-secret",
      headers: { "X-Custom": "1" },
      fetch: fakeFetch,
    });

    const received: number[] = [];
    let resyncCount = 0;
    const unsub = await new Promise<() => void>((resolve) => {
      const stop = client.subscribeEvents({
        lastEventId: "10:0",
        onEvent(env) {
          received.push(env.seq);
          if (received.length === 3) {
            resolve(stop);
          }
        },
        onResync() {
          resyncCount++;
        },
      });
    });

    unsub();
    expect(received).toEqual([1, 3, 1]);
    expect(resyncCount).toBe(2);
    expect(requests.length).toBeGreaterThanOrEqual(2);
    expect(requests[0]?.url).toBe("http://127.0.0.1:43115/api/v1/events");
    expect(requests[0]?.headers.Authorization).toBe("Bearer stream-secret");
    expect(requests[0]?.headers["X-Custom"]).toBe("1");
    expect(requests[0]?.headers["Last-Event-ID"]).toBe("10:0");
    expect(requests[1]?.headers["Last-Event-ID"]).toBe("10:3");
  });

  test("subscribeEvents treats event: snapshot as its own frame (seeds tracker, does not emit onEvent) and preserves sequential seq", async () => {
    let attempt = 0;
    const fakeFetch = (async () => {
      attempt++;
      if (attempt === 1) {
        return new Response(
          sseStream([
            'id: 5:10\nevent: snapshot\ndata: {"epoch":5,"seq":10,"generation":{"paper":3,"job":1,"config":0}}\n\n',
            'id: 5:11\nevent: paper\ndata: {"epoch":5,"seq":11,"domain":"paper","generation":{"paper":4,"job":1,"config":0},"timestamp":100}\n\n',
          ]),
          { status: 200, headers: { "Content-Type": "text/event-stream" } },
        );
      }
      // On reconnect after daemon restart, a newer epoch snapshot triggers onResync with snapshot, not onEvent.
      return new Response(
        sseStream([
          'id: 6:2\nevent: snapshot\ndata: {"epoch":6,"seq":2,"generation":{"paper":5,"job":0,"config":0}}\n\n',
          'id: 6:3\nevent: paper\ndata: {"epoch":6,"seq":3,"domain":"paper","generation":{"paper":6,"job":0,"config":0},"timestamp":200}\n\n',
        ]),
        { status: 200, headers: { "Content-Type": "text/event-stream" } },
      );
    }) as unknown as typeof globalThis.fetch;

    const client = createHTTPOpClient({ baseUrl: "http://127.0.0.1:43115", fetch: fakeFetch });
    const events: Array<{ epoch: number; seq: number }> = [];
    const resyncs: Array<{ gap: boolean; snapshotEpoch?: number }> = [];

    const unsub = await new Promise<() => void>((resolve) => {
      const stop = client.subscribeEvents({
        onEvent(env) {
          events.push({ epoch: env.epoch, seq: env.seq });
          if (events.length === 2) {
            resolve(stop);
          }
        },
        onResync(info) {
          resyncs.push({ gap: info.gap, snapshotEpoch: info.snapshot?.epoch });
        },
      });
    });
    unsub();

    expect(events).toEqual([
      { epoch: 5, seq: 11 },
      { epoch: 6, seq: 3 },
    ]);
    // Initial snapshot (epoch 5, seq 10) seeded silently without triggering onResync or onEvent;
    // only the epoch-change snapshot on reconnect triggered onResync.
    expect(resyncs).toEqual([{ gap: true, snapshotEpoch: 6 }]);
  });

  test("remote reconnect never resumes: Last-Event-ID is sent, a fresh-epoch snapshot (seq 0) triggers exactly one resync, and the new stream's contiguous seq does not", async () => {
    const seenIds: string[] = [];
    let attempt = 0;
    const fakeFetch = (async (_url: string, init?: RequestInit) => {
      attempt++;
      seenIds.push(String((init?.headers as Record<string, string> | undefined)?.["Last-Event-ID"] ?? ""));
      if (attempt === 1) {
        return new Response(
          sseStream([
            'id: 9007:0\nevent: snapshot\ndata: {"epoch":9007,"seq":0,"generation":{"paper":0,"job":0,"config":0}}\n\n',
            'id: 9007:1\nevent: paper\ndata: {"epoch":9007,"seq":1,"domain":"paper","generation":{"paper":1,"job":0,"config":0},"timestamp":1}\n\n',
          ]),
          { status: 200, headers: { "Content-Type": "text/event-stream" } },
        );
      }
      return new Response(
        sseStream([
          'id: 4242:0\nevent: snapshot\ndata: {"epoch":4242,"seq":0,"generation":{"paper":0,"job":0,"config":0}}\n\n',
          'id: 4242:1\nevent: paper\ndata: {"epoch":4242,"seq":1,"domain":"paper","generation":{"paper":1,"job":0,"config":0},"timestamp":2}\n\n',
          'id: 4242:2\nevent: job\ndata: {"epoch":4242,"seq":2,"domain":"job","generation":{"paper":1,"job":1,"config":0},"timestamp":3}\n\n',
        ]),
        { status: 200, headers: { "Content-Type": "text/event-stream" } },
      );
    }) as unknown as typeof globalThis.fetch;

    const client = createHTTPOpClient({ baseUrl: "https://armari.example.com", token: "t", fetch: fakeFetch });
    const events: Array<{ epoch: number; seq: number }> = [];
    const resyncs: number[] = [];
    const unsub = await new Promise<() => void>((resolve) => {
      const stop = client.subscribeEvents({
        onEvent(env) {
          events.push({ epoch: env.epoch, seq: env.seq });
          if (events.length === 3) {
            resolve(stop);
          }
        },
        onResync(info) {
          resyncs.push(info.snapshot?.epoch ?? -1);
        },
      });
    });
    unsub();

    expect(seenIds[0]).toBe("");
    expect(seenIds[1]).toBe("9007:1");
    expect(events).toEqual([
      { epoch: 9007, seq: 1 },
      { epoch: 4242, seq: 1 },
      { epoch: 4242, seq: 2 },
    ]);
    expect(resyncs).toEqual([4242]);
  });

  test("a stream that drops right away does not reset the backoff (no reconnect storm behind a flapping proxy)", async () => {
    const times: number[] = [];
    const fakeFetch = (async () => {
      times.push(Date.now());
      return new Response(sseStream([": hello\n\n"]), { status: 200, headers: { "Content-Type": "text/event-stream" } });
    }) as unknown as typeof globalThis.fetch;
    const client = createHTTPOpClient({ baseUrl: "https://armari.example.com", fetch: fakeFetch });
    const stop = client.subscribeEvents({});
    const start = Date.now();
    while (times.length < 4 && Date.now() - start < 4500) {
      await new Promise((r) => setTimeout(r, 25));
    }
    stop();
    expect(times.length).toBe(4);
    // Gaps grow 250 -> 500 -> 1000 ms instead of staying at 250 ms.
    expect((times[3] ?? 0) - (times[2] ?? 0)).toBeGreaterThanOrEqual(900);
  });

  test("subscribeEvents retries with exponential backoff across daemon restarts/503 and stops on 401", async () => {
    const timestamps: number[] = [];
    let attempt = 0;

    const fakeFetch = (async () => {
      timestamps.push(Date.now());
      attempt++;
      if (attempt === 1) {
        throw new Error("ECONNREFUSED");
      }
      if (attempt === 2) {
        return new Response("starting", { status: 503 });
      }
      if (attempt === 3) {
        return new Response(
          sseStream([
            'id: 2:1\nevent: paper\ndata: {"epoch":2,"seq":1,"domain":"paper","generation":{"paper":1,"job":0,"config":0},"timestamp":10}\n\n',
          ]),
          { status: 200, headers: { "Content-Type": "text/event-stream" } },
        );
      }
      return new Response("unauthorized", { status: 401 });
    }) as unknown as typeof globalThis.fetch;

    const client = createHTTPOpClient({ baseUrl: "http://127.0.0.1:43115", fetch: fakeFetch });
    const seenSeqs: number[] = [];
    const seenErrors: string[] = [];

    await new Promise<void>((resolve) => {
      client.subscribeEvents({
        onEvent(env) {
          seenSeqs.push(env.seq);
        },
        onError(err) {
          const msg = err instanceof Error ? err.message : String(err);
          seenErrors.push(msg);
          if (attempt >= 4) {
            resolve();
          }
        },
      });
    });

    expect(seenSeqs).toEqual([1]);
    expect(attempt).toBe(4);
    expect(seenErrors.length).toBeGreaterThanOrEqual(3);
    // Attempt 1 -> 2 waits ~250ms, Attempt 2 -> 3 waits ~500ms (total >= 650ms even with timer jitter).
    expect(timestamps[1]! - timestamps[0]!).toBeGreaterThanOrEqual(200);
    expect(timestamps[2]! - timestamps[1]!).toBeGreaterThanOrEqual(450);
  });

  test("createDesktopOpClient forwards signal via with({signal}), handles mid-call abort, and keeps completed result", async () => {
    const g = globalThis as unknown as {
      mygo?: { callWith: (method: string, args: unknown[], opts?: { signal?: AbortSignal }) => Promise<string> };
    };
    const prevMyGo = g.mygo;
    const seenSignals: Array<AbortSignal | undefined> = [];

    try {
      // Case 1: resolved result is preserved even if signal aborts right after resolution.
      const ctrl1 = new AbortController();
      g.mygo = {
        callWith: async (method: string, args: unknown[], opts?: { signal?: AbortSignal }) => {
          expect(method).toBe("Ops.Invoke");
          expect(args[0]).toBe("paper.list");
          seenSignals.push(opts?.signal);
          ctrl1.abort();
          return JSON.stringify({ data: [], nextCursor: "" });
        },
      };
      const client = createDesktopOpClient();
      const out = await client.paper.list({}, { signal: ctrl1.signal });
      expect(out.data).toEqual([]);
      expect(seenSignals[0]).toBe(ctrl1.signal);

      // Case 2: mid-call abort rejects via signal.reason -> OpClientError canceled.
      const ctrl2 = new AbortController();
      g.mygo = {
        callWith: (_method: string, _args: unknown[], opts?: { signal?: AbortSignal }) =>
          new Promise<string>((_resolve, reject) => {
            opts?.signal?.addEventListener("abort", () => {
              reject(opts.signal?.reason);
            });
          }),
      };
      const pending = client.paper.list({}, { signal: ctrl2.signal });
      ctrl2.abort();
      await expect(pending).rejects.toMatchObject({
        code: "canceled",
      });
    } finally {
      g.mygo = prevMyGo;
    }
  });
});

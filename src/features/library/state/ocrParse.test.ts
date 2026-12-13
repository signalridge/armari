import { afterEach, describe, expect, test } from "bun:test";
import { setOpClientForTests } from "../../../api/client";
import { OpClientError, type Job, type OpClient } from "../../../api/ops.gen";
import { appStore } from "../../../shell/app";
import { jobsStore } from "../../jobs/state";
import { installLibraryTestReset, makeFakeOpClient } from "./library.testkit";
import { ensureOcrOffer, followOcrJob, ocrParseStore, ocrRunState, startOcrParse } from "./ocrParse";

installLibraryTestReset();

function install(calls: string[], parse: (req: { id: string; dryRun?: boolean }) => Promise<unknown>): void {
  const base = makeFakeOpClient({});
  setOpClientForTests(
    new Proxy(base, {
      get(t, p, r) {
        if (p === "attachment") {
          return {
            parse: (req: { id: string; dryRun?: boolean }) => {
              calls.push(JSON.stringify(req));
              return parse(req);
            },
          };
        }
        return Reflect.get(t, p, r);
      },
    }) as OpClient,
  );
}

const flush = () => new Promise((r) => setTimeout(r, 0));
const job = (over: Partial<Job>): Job => ({ id: "j1", kind: "parse.layout", status: "queued", priority: 1, attempts: 0, createdAt: 1, ...over });

describe("ocr parse state", () => {
  afterEach(() => {
    ocrParseStore.update(() => ({ offers: {}, queued: {} }));
    jobsStore.update((s) => ({ ...s, items: [] }));
  });

  test("the offer is learned from a dry run, once per TTL, and maps denial and absence", async () => {
    const calls: string[] = [];
    install(calls, async () => ({ service: "mineru", remote: true, dryRun: true }));
    ensureOcrOffer("a1", 1000);
    ensureOcrOffer("a1", 1001); // in flight: no second call
    await flush();
    expect(calls).toEqual([JSON.stringify({ id: "a1", dryRun: true })]);
    expect(ocrParseStore.get().offers.a1?.offer).toEqual({ status: "available", service: "mineru", remote: true });
    ensureOcrOffer("a1", Date.now() + 1000); // fresh: cached
    await flush();
    expect(calls.length).toBe(1);

    install(calls, async () => {
      throw new OpClientError({ code: "policyDenied", message: "no", retryable: false });
    });
    ensureOcrOffer("a2");
    await flush();
    expect(ocrParseStore.get().offers.a2?.offer).toEqual({ status: "denied" });
    install(calls, async () => {
      throw new OpClientError({ code: "unavailable", message: "none", retryable: false });
    });
    ensureOcrOffer("a3");
    await flush();
    expect(ocrParseStore.get().offers.a3?.offer).toEqual({ status: "none" });
  });

  test("starting the parse queues one job and tracks it until the job events say otherwise", async () => {
    const calls: string[] = [];
    install(calls, async () => ({ service: "docling", remote: false, job: job({ id: "j9" }) }));
    expect(await startOcrParse({ id: "a1" })).toBe(true);
    expect(calls).toEqual([JSON.stringify({ id: "a1" })]);
    expect(ocrRunState("a1", [])).toEqual({ kind: "running", service: "docling" });
    expect(ocrRunState("a1", [job({ id: "j9", status: "running" })])).toEqual({ kind: "running", service: "docling" });
    expect(ocrRunState("a1", [job({ id: "j9", status: "skipped", error: "denied by privacy policy" })])).toEqual({
      kind: "failed",
      service: "docling",
      reason: "denied by privacy policy",
    });
    expect(ocrRunState("a1", [job({ id: "j9", status: "done" })])).toEqual({ kind: "idle" });
    expect(ocrRunState("a1", [], Date.now() + 11 * 60_000)).toEqual({ kind: "idle" });
    expect(ocrRunState("other", [])).toEqual({ kind: "idle" });
  });

  test("a refused parse returns false and drops the cached offer", async () => {
    const calls: string[] = [];
    install(calls, async () => {
      throw new OpClientError({ code: "policyDenied", message: "no", retryable: false });
    });
    ocrParseStore.update((s) => ({ ...s, offers: { a1: { offer: { status: "available", service: "mineru", remote: false }, probing: false, at: Date.now() } } }));
    expect(await startOcrParse({ id: "a1" })).toBe(false);
    expect(ocrParseStore.get().offers.a1?.at).toBe(0);
    expect(ocrParseStore.get().queued.a1).toBeUndefined();
  });

  test("a failed job that is not in the jobs list is still seen, by its id", async () => {
    const gets: string[] = [];
    const base = makeFakeOpClient({});
    const statuses = ["running", "failed"];
    setOpClientForTests(
      new Proxy(base, {
        get(t, p, r) {
          if (p === "job") {
            return {
              get: async (req: { id: string }) => {
                gets.push(req.id);
                return { job: job({ id: "j7", status: statuses.shift() ?? "failed", error: "mineru: quota exceeded" }) };
              },
            };
          }
          return Reflect.get(t, p, r);
        },
      }) as OpClient,
    );
    jobsStore.update((s) => ({ ...s, items: [] })); // the job is not among the first listed rows
    ocrParseStore.update((x) => ({ ...x, queued: { a1: { jobId: "j7", service: "mineru", at: Date.now() } } }));
    await followOcrJob("a1", "j7", 1);
    expect(gets).toEqual(["j7", "j7"]);
    expect(ocrRunState("a1")).toEqual({ kind: "failed", service: "mineru", reason: "mineru: quota exceeded" });
    // Retrying queues a fresh job and the failure is replaced by the running state.
    ocrParseStore.update((s) => ({ ...s, queued: { a1: { jobId: "j8", service: "mineru", at: Date.now() } } }));
    expect(ocrRunState("a1")).toEqual({ kind: "running", service: "mineru" });
  });

  function installJobGet(get: (id: string) => Promise<{ job: Job }>, extra: Record<string, unknown> = {}): void {
    const base = makeFakeOpClient({});
    setOpClientForTests(
      new Proxy(base, {
        get(t, p, r) {
          if (p === "job") return { get: (req: { id: string }) => get(req.id) };
          if (p === "attachment" && extra.attachment) return extra.attachment;
          return Reflect.get(t, p, r);
        },
      }) as OpClient,
    );
  }
  const queue = (jobId: string, at = Date.now()) =>
    ocrParseStore.update((x) => ({ ...x, queued: { a1: { jobId, service: "mineru", at } } }));

  test("a job still running at the cutoff does not freeze the notice: the jobs list decides", async () => {
    installJobGet(async (id) => ({ job: job({ id, status: "running" }) }));
    queue("j7", Date.now() - 10 * 60_000 + 20); // the wait limit is reached in ~20 ms
    ocrParseStore.update((x) => ({ ...x, queued: { a1: { ...x.queued.a1!, job: job({ id: "j7", status: "running" }) } } }));
    await followOcrJob("a1", "j7", 5);
    expect(ocrParseStore.get().queued.a1?.job).toBeUndefined();
    expect(ocrRunState("a1", [job({ id: "j7", status: "failed", error: "boom" })])).toEqual({ kind: "failed", service: "mineru", reason: "boom" });
    expect(ocrRunState("a1", [])).toEqual({ kind: "idle" });
  });

  test("the jobs list entry wins over a stale polled snapshot", () => {
    queue("j7");
    ocrParseStore.update((x) => ({ ...x, queued: { a1: { ...x.queued.a1!, job: job({ id: "j7", status: "running" }) } } }));
    expect(ocrRunState("a1", [job({ id: "j7", status: "done" })])).toEqual({ kind: "idle" });
  });

  test("a job that no longer exists stops the follower", async () => {
    let n = 0;
    installJobGet(async () => {
      n++;
      throw new OpClientError({ code: "notFound", message: "gone", retryable: false });
    });
    queue("j7");
    await followOcrJob("a1", "j7", 1);
    expect(n).toBe(1);
  });

  test("a retry that replaces the job stops the old follower and starts one for the new job", async () => {
    const seen: string[] = [];
    installJobGet(
      async (id) => {
        seen.push(id);
        return { job: job({ id, status: id === "j2" ? "done" : "running" }) };
      },
      { attachment: { parse: async () => ({ service: "mineru", remote: true, job: job({ id: "j2" }) }) } },
    );
    queue("j1");
    const old = followOcrJob("a1", "j1", 3);
    await flush();
    await startOcrParse({ id: "a1" }); // replaces the entry with j2 and follows it
    await old;
    await flush();
    await new Promise((r) => setTimeout(r, 20));
    const afterOld = seen.filter((i) => i === "j1").length;
    await new Promise((r) => setTimeout(r, 20));
    expect(seen.filter((i) => i === "j1").length).toBe(afterOld);
    expect(ocrParseStore.get().queued.a1?.jobId).toBe("j2");
    expect(ocrParseStore.get().queued.a1?.job?.status).toBe("done");
  });

  test("switching library drops offers and queued parses", () => {
    ensureOcrOffer("zz"); // first use arms the library watcher
    queue("j7");
    appStore.update((s) => ({ ...s, libraryId: "other-library" }));
    expect(ocrParseStore.get().queued).toEqual({});
  });
});

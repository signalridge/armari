import { afterEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import { OpClientError } from "../../../api/ops.gen";
import type { DiscoverResultView, DiscoverSearchOut, OpClient } from "../../../api/ops.gen";
import { cancelDiscoverSearch, discoverStore, mergeDiscoverItems, searchDiscover } from "./discover";

const initial = discoverStore.get();
afterEach(() => {
  discoverStore.set(initial);
  resetOpClient();
});

function row(title: string, over: Partial<DiscoverResultView> = {}): DiscoverResultView {
  return { type: "article", title, canDownloadPdf: false, sources: ["x"], inLibrary: false, ...over };
}

function out(items: DiscoverResultView[], source: string, extra: Partial<DiscoverSearchOut> = {}): DiscoverSearchOut {
  return { data: items, providers: [{ source, status: "ok", count: items.length, durationMs: 1 }], total: items.length, ...extra };
}

type Resolver = (v: DiscoverSearchOut) => void;

/** A fake client whose discover.search answers are released by the test, per source. */
function fakeClient() {
  const pending = new Map<string, { resolve: Resolver; reject: (e: unknown) => void; input: { page?: { cursor?: string } } }[]>();
  const calls: string[] = [];
  const signals: AbortSignal[] = [];
  const cursors: Record<string, (string | undefined)[]> = {};
  const queries: { keywords?: string; author?: string; yearFrom?: number; yearTo?: number }[] = [];
  const client = {
    discover: {
      search: (input: { sources?: string[]; keywords?: string; author?: string; yearFrom?: number; yearTo?: number; page?: { cursor?: string } }, opts?: { signal?: AbortSignal }) =>
        new Promise<DiscoverSearchOut>((resolve, reject) => {
          const src = input.sources![0]!;
          calls.push(src);
          queries.push({ keywords: input.keywords, author: input.author, yearFrom: input.yearFrom, yearTo: input.yearTo });
          if (opts?.signal) signals.push(opts.signal);
          (cursors[src] ??= []).push(input.page?.cursor);
          pending.set(src, [...(pending.get(src) ?? []), { resolve, reject, input }]);
        }),
    },
  } as unknown as OpClient;
  setOpClientForTests(client);
  return {
    calls,
    signals,
    answer: (src: string, v: DiscoverSearchOut) => pending.get(src)!.shift()!.resolve(v),
    fail: (src: string, e: unknown) => pending.get(src)!.shift()!.reject(e),
    cursors,
    queries,
  };
}

function setup(selected: string[]) {
  discoverStore.update((s) => ({ ...s, keywords: "attention", selectedSources: selected, items: [], runs: [], error: null }));
}

const tick = () => new Promise((r) => setTimeout(r, 0));

describe("mergeDiscoverItems", () => {
  test("merges the same paper by arXiv ID or DOI in place and appends new ones", () => {
    const a = row("Attention Is All You Need", { arxivId: "1706.03762v5", sources: ["arxiv"] });
    const b = row("Other", { doi: "10.1/B", sources: ["arxiv"] });
    const merged = mergeDiscoverItems(
      [a, b],
      [
        row("Attention is all you need!", { arxivId: "arXiv:1706.03762", doi: "10.5555/3295222", citationCount: 9, sources: ["openalex"] }),
        row("Other", { doi: "https://doi.org/10.1/b", canDownloadPdf: true, sources: ["crossref"] }),
        row("Brand new", { sources: ["openalex"] }),
      ],
    );
    expect(merged.map((m) => m.title)).toEqual(["Attention Is All You Need", "Other", "Brand new"]);
    expect(merged[0]!.sources).toEqual(["arxiv", "openalex"]);
    expect(merged[0]!.doi).toBe("10.5555/3295222");
    expect(merged[0]!.citationCount).toBe(9);
    expect(merged[1]!.sources).toEqual(["arxiv", "crossref"]);
    expect(merged[1]!.canDownloadPdf).toBe(true);
  });

  test("does not merge same-title papers whose DOIs or years disagree", () => {
    const merged = mergeDiscoverItems(
      [row("Survey", { doi: "10.1/a", year: 2020 })],
      [row("Survey", { doi: "10.1/b", year: 2020 }), row("Survey", { year: 2022 })],
    );
    expect(merged).toHaveLength(3);
  });

  test("merges a preprint and its venue version: arXiv DOI mismatch ignored, year off by one", () => {
    const merged = mergeDiscoverItems(
      [row("A Long Enough Paper Title", { doi: "10.48550/arXiv.2401.12345", year: 2023 })],
      [row("A Long Enough Paper Title", { doi: "10.1145/3600000", year: 2024 })],
    );
    expect(merged).toHaveLength(1);
  });

  test("a missing year needs a title of at least 12 characters to merge", () => {
    const short = mergeDiscoverItems([row("Editorial", { year: 2020 })], [row("Editorial")]);
    expect(short).toHaveLength(2);
    const long = mergeDiscoverItems([row("A Reasonably Long Title", { year: 2020 })], [row("A Reasonably Long Title")]);
    expect(long).toHaveLength(1);
  });

  test("maps a 10.48550/arXiv DOI onto the arXiv ID", () => {
    const merged = mergeDiscoverItems([row("P", { arxivId: "2401.00001" })], [row("Different title", { doi: "10.48550/arXiv.2401.00001" })]);
    expect(merged).toHaveLength(1);
  });
});

describe("searchDiscover progressive results", () => {
  test("shows the fast source's rows while the slow one is still pending, then merges the slow one without moving rows", async () => {
    const fake = fakeClient();
    setup(["arxiv", "alphaxiv"]);
    const run = searchDiscover(true);
    await tick();
    expect(fake.calls.sort()).toEqual(["alphaxiv", "arxiv"]);
    expect(discoverStore.get().loading).toBe(true);
    expect(discoverStore.get().runs.map((r) => r.status)).toEqual(["pending", "pending"]);

    fake.answer("arxiv", out([row("A", { arxivId: "1.1" }), row("B", { arxivId: "2.2" })], "arxiv"));
    await tick();
    let st = discoverStore.get();
    expect(st.items.map((i) => i.title)).toEqual(["A", "B"]);
    expect(st.loading).toBe(true);
    expect(st.runs.find((r) => r.source === "arxiv")!.status).toBe("done");
    expect(st.runs.find((r) => r.source === "alphaxiv")!.status).toBe("pending");

    // The slow source answers: B is merged in place, C is appended after.
    fake.answer("alphaxiv", out([row("C", { arxivId: "3.3", sources: ["alphaxiv"] }), row("B", { arxivId: "2.2", sources: ["alphaxiv"] })], "alphaxiv"));
    await run;
    st = discoverStore.get();
    expect(st.items.map((i) => i.title)).toEqual(["A", "B", "C"]);
    expect(st.items[1]!.sources).toEqual(["x", "alphaxiv"]);
    expect(st.loading).toBe(false);
  });

  test("handles out-of-order arrival regardless of selection order", async () => {
    const fake = fakeClient();
    setup(["arxiv", "openalex"]);
    const run = searchDiscover(true);
    await tick();
    fake.answer("openalex", out([row("O1", { doi: "10.1/o" })], "openalex"));
    await tick();
    fake.answer("arxiv", out([row("A1", { arxivId: "1.1" })], "arxiv"));
    await run;
    expect(discoverStore.get().items.map((i) => i.title)).toEqual(["O1", "A1"]);
  });

  test("a failed source is marked and the others still show; the banner stays empty", async () => {
    const fake = fakeClient();
    setup(["arxiv", "alphaxiv"]);
    const run = searchDiscover(true);
    await tick();
    fake.answer("arxiv", out([row("A")], "arxiv"));
    fake.fail("alphaxiv", new Error("boom"));
    await run;
    const st = discoverStore.get();
    expect(st.items).toHaveLength(1);
    expect(st.runs.find((r) => r.source === "alphaxiv")!.status).toBe("failed");
    expect(st.runs.find((r) => r.source === "alphaxiv")!.provider?.status).toBe("error");
    expect(st.error).toBeNull();
  });

  test("a provider reporting a non-ok status is a failed run; all sources failing sets the banner", async () => {
    const fake = fakeClient();
    setup(["arxiv"]);
    const run = searchDiscover(true);
    await tick();
    fake.fail("arxiv", new Error("down"));
    await run;
    expect(discoverStore.get().runs[0]!.status).toBe("failed");
    expect(discoverStore.get().error).not.toBeNull();

    setup(["openalex"]);
    const run2 = searchDiscover(true);
    await tick();
    fake.answer("openalex", { data: [], providers: [{ source: "openalex", status: "rate_limited", count: 0, durationMs: 1 }], total: 0 });
    await run2;
    expect(discoverStore.get().runs[0]!.status).toBe("failed");
    expect(discoverStore.get().runs[0]!.provider?.status).toBe("rate_limited");
  });

  test("cancel keeps shown rows, marks pending sources cancelled, and drops their late answers", async () => {
    const fake = fakeClient();
    setup(["arxiv", "alphaxiv"]);
    const run = searchDiscover(true);
    await tick();
    fake.answer("arxiv", out([row("A")], "arxiv"));
    await tick();
    cancelDiscoverSearch();
    let st = discoverStore.get();
    expect(st.loading).toBe(false);
    expect(st.runs.map((r) => r.status)).toEqual(["done", "cancelled"]);
    fake.answer("alphaxiv", out([row("LATE")], "alphaxiv"));
    await run;
    await tick();
    st = discoverStore.get();
    expect(st.items.map((i) => i.title)).toEqual(["A"]);
    expect(st.runs[1]!.status).toBe("cancelled");
  });

  test("a newer search drops the answers of the older one", async () => {
    const fake = fakeClient();
    setup(["arxiv"]);
    const first = searchDiscover(true);
    await tick();
    const second = searchDiscover(true);
    await tick();
    fake.answer("arxiv", out([row("OLD")], "arxiv"));
    fake.answer("arxiv", out([row("NEW")], "arxiv"));
    await Promise.all([first, second]);
    expect(discoverStore.get().items.map((i) => i.title)).toEqual(["NEW"]);
  });

  test("load more fetches the next page of each source that has one and appends", async () => {
    const fake = fakeClient();
    setup(["arxiv", "openalex"]);
    const run = searchDiscover(true);
    await tick();
    fake.answer("arxiv", out([row("A1", { arxivId: "1.1" })], "arxiv", { nextCursor: "ca", total: 3 }));
    fake.answer("openalex", out([row("O1", { doi: "10.1/o" })], "openalex"));
    await run;
    expect(discoverStore.get().hasMore).toBe(true);
    expect(discoverStore.get().total).toBe(4);

    const more = searchDiscover(false);
    await tick();
    expect(fake.calls.filter((c) => c === "openalex")).toHaveLength(1);
    expect(fake.cursors.arxiv).toEqual([undefined, "ca"]);
    fake.answer("arxiv", out([row("A2", { arxivId: "2.2" })], "arxiv"));
    await more;
    const st = discoverStore.get();
    expect(st.items.map((i) => i.title)).toEqual(["A1", "O1", "A2"]);
    expect(st.hasMore).toBe(false);
  });
});

describe("Stop", () => {
  test("aborts the in-flight backend calls so their pool slots are released", async () => {
    const fake = fakeClient();
    setup(["arxiv", "alphaxiv"]);
    const run = searchDiscover(true);
    await tick();
    expect(fake.signals).toHaveLength(2);
    expect(fake.signals.some((sg) => sg.aborted)).toBe(false);
    cancelDiscoverSearch();
    expect(fake.signals.every((sg) => sg.aborted)).toBe(true);
    fake.fail("arxiv", new Error("aborted"));
    fake.fail("alphaxiv", new Error("aborted"));
    await run;
    expect(discoverStore.get().error).toBeNull();
  });

  test("a cancelled load-more keeps the cursor of its source", async () => {
    const fake = fakeClient();
    setup(["arxiv", "openalex"]);
    const run = searchDiscover(true);
    await tick();
    fake.answer("arxiv", out([row("A1", { arxivId: "1.1" })], "arxiv", { nextCursor: "ca", total: 3 }));
    fake.answer("openalex", out([row("O1", { doi: "10.1/o" })], "openalex", { nextCursor: "co", total: 2 }));
    await run;

    const more = searchDiscover(false);
    await tick();
    fake.answer("arxiv", out([row("A2", { arxivId: "2.2" })], "arxiv", { nextCursor: "ca2", total: 3 }));
    await tick();
    cancelDiscoverSearch();
    fake.fail("openalex", new Error("aborted"));
    await more;
    const st = discoverStore.get();
    const oa = st.runs.find((r) => r.source === "openalex")!;
    expect(oa.cursor).toBe("co");
    expect(oa.status).toBe("done");
    expect(oa.hasMore).toBe(true);
    expect(st.runs.find((r) => r.source === "arxiv")!.cursor).toBe("ca2");

    const again = searchDiscover(false);
    await tick();
    expect(fake.cursors.openalex).toEqual([undefined, "co", "co"]);
    fake.answer("arxiv", out([], "arxiv"));
    fake.answer("openalex", out([row("O2", { doi: "10.1/o2" })], "openalex"));
    await again;
  });
});

describe("searchDiscover offline error", () => {
  test("a policy denial shows the localized headline and keeps the raw message as detail", async () => {
    const fake = fakeClient();
    setup(["arxiv"]);
    const run = searchDiscover(true);
    await tick();
    const raw = "privacy: network mode is offline (kind=scrape_title)";
    fake.fail("arxiv", new OpClientError({ code: "policyDenied", message: raw, retryable: false }));
    await run;
    const st = discoverStore.get();
    expect(st.error).not.toContain("privacy:");
    expect(st.error).not.toContain("kind=");
    expect(st.errorDetail).toBe(raw);
  });
});

describe("load more after the inputs were edited", () => {
  test("pages the submitted query with its cursors, not the live input boxes", async () => {
    const c = fakeClient();
    setup(["arxiv"]);
    discoverStore.update((s) => ({ ...s, keywords: "diffusion", author: "Ho", yearFrom: "2020" }));
    const first = searchDiscover();
    c.answer("arxiv", out([row("A")], "arxiv", { nextCursor: "c1", total: 5 }));
    await first;
    // The user types something new without submitting, then clicks Load more.
    discoverStore.update((s) => ({ ...s, keywords: "transformers", author: "Vaswani", yearFrom: "2010", yearTo: "2012" }));
    const more = searchDiscover(false);
    c.answer("arxiv", out([row("B")], "arxiv", { total: 5 }));
    await more;
    expect(c.queries[1]).toEqual({ keywords: "diffusion", author: "Ho", yearFrom: 2020, yearTo: undefined });
    expect(c.cursors.arxiv).toEqual([undefined, "c1"]);
    expect(discoverStore.get().items.map((i) => i.title)).toEqual(["A", "B"]);
    // A fresh search takes the edited inputs and becomes the new submitted query.
    const again = searchDiscover();
    c.answer("arxiv", out([row("C")], "arxiv"));
    await again;
    expect(c.queries[2]?.keywords).toBe("transformers");
    expect(discoverStore.get().submitted?.keywords).toBe("transformers");
  });

  test("load more does not need any source chip selected", async () => {
    const c = fakeClient();
    setup(["arxiv"]);
    const first = searchDiscover();
    c.answer("arxiv", out([row("A")], "arxiv", { nextCursor: "c1", total: 5 }));
    await first;
    discoverStore.update((s) => ({ ...s, selectedSources: [] }));
    const more = searchDiscover(false);
    c.answer("arxiv", out([row("B")], "arxiv"));
    await more;
    expect(discoverStore.get().items.map((i) => i.title)).toEqual(["A", "B"]);
    expect(discoverStore.get().error).toBeNull();
  });
});

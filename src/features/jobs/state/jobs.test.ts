import { afterEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { JobStats } from "../../../api/ops.gen";
import { renderTemplateToString } from "../../../shell/components.testkit";
import {
  bumpLibraryScope,
  currentLibraryScope,
  runLibraryScopedResets,
} from "../../../shell/libraryScope";
import { renderJobsView } from "../view/JobsView";
import { cancelJob, jobsStore, loadJobs, retryJob } from "./jobs";

const initialJobs = jobsStore.get();

const emptyStats = (over: Partial<JobStats> = {}): JobStats => ({
  queued: 0,
  running: 0,
  done: 0,
  failed: 0,
  skipped: 0,
  canceled: 0,
  total: 0,
  paused: false,
  ...over,
});

afterEach(() => {
  resetOpClient();
  jobsStore.set(initialJobs);
});

describe("jobs library isolation", () => {
  test("library switch clears old job rows, summaries, counters, cursors, and error state and drops stale loads", async () => {
    let releaseStale: () => void = () => {};
    const staleGate = new Promise<void>((resolve) => {
      releaseStale = resolve;
    });
    const canceledIds: string[] = [];
    const retriedIds: string[] = [];

    setOpClientForTests({
      job: {
        list: async (req: { kinds?: string[] }) => {
          if (req.kinds) {
            return { items: [], data: [], stats: emptyStats({ running: 1, total: 1 }) };
          }
          return {
            items: [],
            data: [
              {
                id: "river:17",
                kind: "parse.builtin",
                status: "running",
                priority: 0,
                attempts: 1,
                paperId: "paper-old",
                createdAt: Date.now(),
              },
              {
                id: "river:18",
                kind: "embed",
                status: "failed",
                priority: 0,
                attempts: 2,
                error: "old library error",
                paperId: "paper-old",
                createdAt: Date.now(),
              },
            ],
            stats: emptyStats({ running: 1, failed: 1, total: 2 }),
            nextCursor: "cursor-old",
          };
        },
        cancel: async ({ id }: { id: string }) => {
          canceledIds.push(id);
          return { canceled: true };
        },
        retry: async ({ id }: { id: string }) => {
          retriedIds.push(id);
          return { retried: 1 };
        },
      },
      paper: {
        list: async () => ({
          data: [{ id: "paper-old", title: "Old Library Paper" }],
        }),
      },
    } as never);

    await loadJobs(true);
    expect(jobsStore.get().items).toHaveLength(2);
    expect(jobsStore.get().papersById["paper-old"]?.title).toBe("Old Library Paper");
    expect(jobsStore.get().stats.total).toBe(2);
    expect(jobsStore.get().nextCursor).toBe("cursor-old");
    expect(jobsStore.get().hasMore).toBe(true);

    // Simulate a late loadJobs response in flight across a library switch.
    setOpClientForTests({
      job: {
        list: async () => {
          await staleGate;
          return {
            items: [],
            data: [
              {
                id: "river:99",
                kind: "embed",
                status: "running",
                priority: 0,
                attempts: 1,
                createdAt: Date.now(),
              },
            ],
            stats: emptyStats({ running: 1, total: 1 }),
            nextCursor: "cursor-stale",
          };
        },
        cancel: async ({ id }: { id: string }) => {
          canceledIds.push(id);
          return { canceled: true };
        },
        retry: async ({ id }: { id: string }) => {
          retriedIds.push(id);
          return { retried: 1 };
        },
      },
    } as never);

    const oldScope = currentLibraryScope();
    const inFlightLoad = loadJobs(true);

    // Before reset runs, bumping scope disables row actions on stale rendered rows and blocks row ops.
    bumpLibraryScope();
    const staleHtml = renderTemplateToString(renderJobsView());
    const rowButtons = staleHtml.split("<button").slice(1);
    const cancelBtn = rowButtons.find((b) => b.includes("<span>Cancel</span>")) ?? "";
    const retryBtn = rowButtons.find((b) => b.includes("<span>Retry</span>")) ?? "";
    expect(cancelBtn).toContain("?disabled=true");
    expect(retryBtn).toContain("?disabled=true");

    await cancelJob("river:17", oldScope);
    await retryJob("river:18", oldScope);
    expect(canceledIds).toEqual([]);
    expect(retriedIds).toEqual([]);

    // Library-scoped reset immediately clears rows, summaries, counters, cursors, and errors.
    await runLibraryScopedResets();
    const afterReset = jobsStore.get();
    expect(afterReset.items).toEqual([]);
    expect(afterReset.papersById).toEqual({});
    expect(afterReset.stats).toEqual(emptyStats());
    expect(afterReset.processing).toEqual(emptyStats());
    expect(afterReset.nextCursor).toBeUndefined();
    expect(afterReset.hasMore).toBe(false);
    expect(afterReset.loading).toBe(false);
    expect(afterReset.unavailable).toBe(false);
    expect(afterReset.error).toBeNull();
    expect(afterReset.libraryScope).toBe(currentLibraryScope());

    // Late response from the previous library scope is discarded.
    releaseStale();
    await inFlightLoad;
    expect(jobsStore.get().items).toEqual([]);
    expect(jobsStore.get().nextCursor).toBeUndefined();
    expect(jobsStore.get().stats.total).toBe(0);
  });

  test("renders an error banner with Retry instead of idle empty state when loadJobs fails", async () => {
    setOpClientForTests({
      job: {
        list: async () => {
          throw new Error("sqlite busy");
        },
      },
    } as never);

    await loadJobs(true);
    expect(jobsStore.get().error).toContain("sqlite busy");
    const html = renderTemplateToString(renderJobsView());
    expect(html).toContain("sqlite busy");
    expect(html).toContain("Retry");
    expect(html).not.toContain("No background jobs yet.");
  });

  test("preserveLoaded keeps pagination window across job event refreshes", async () => {
    const seenLimits: number[] = [];
    setOpClientForTests({
      job: {
        list: async (req: { kinds?: string[]; page?: { limit?: number } }) => {
          if (!req.kinds) seenLimits.push(req.page?.limit ?? 50);
          return {
            items: [],
            data: Array.from({ length: 80 }, (_, i) => ({
              id: `j-${i}`,
              kind: "embed",
              status: "done",
              priority: 0,
              attempts: 1,
              createdAt: 1000,
            })),
            stats: emptyStats({ done: 80, total: 80 }),
          };
        },
      },
    } as never);

    jobsStore.update((s) => ({
      ...s,
      items: Array.from({ length: 80 }, (_, i) => ({
        id: `j-${i}`,
        kind: "embed",
        status: "done",
        priority: 0,
        attempts: 1,
        createdAt: 1000,
      })) as never,
    }));
    await loadJobs(true, { preserveLoaded: true });
    expect(seenLimits).toEqual([80]);
  });
});

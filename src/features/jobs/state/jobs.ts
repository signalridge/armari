import { formatOpError, getOpClient, isUnavailableOpError } from "../../../api/client";
import type { Job, JobStats, PaperSummaryView } from "../../../api/ops.gen";
import { showToast, showOpError } from "../../../shell/app";
import { currentLibraryScope, registerLibraryScopedReset } from "../../../shell/libraryScope";
import { createStore } from "../../../ui/store";

export type JobStatusFilter = "" | "queued" | "running" | "done" | "failed" | "skipped" | "canceled";

export interface JobsState {
  items: Job[];
  papersById: Record<string, PaperSummaryView>;
  stats: JobStats;
  /** Counts of paper-processing jobs only: what the status bar shows as activity. */
  processing: JobStats;
  statusFilter: JobStatusFilter;
  nextCursor?: string;
  hasMore: boolean;
  loading: boolean;
  unavailable: boolean;
  error: string | null;
  /** Library scope epoch that produced `items` and `stats`. */
  libraryScope: number;
}

const EMPTY_STATS: JobStats = {
  queued: 0,
  running: 0,
  done: 0,
  failed: 0,
  skipped: 0,
  canceled: 0,
  total: 0,
  paused: false,
};

// Pipeline stages of a paper. Maintenance sweeps (rematch, retraction checks, ...) are left out of
// the status bar activity; they stay visible on the Jobs page.
const PAPER_PROCESSING_KINDS = ["identify", "scrape", "fetch_pdf", "parse.builtin", "parse.grobid", "parse.layout", "chunk", "embed"];

export const jobsStore = createStore<JobsState>({
  items: [],
  papersById: {},
  stats: EMPTY_STATS,
  processing: EMPTY_STATS,
  statusFilter: "",
  nextCursor: undefined,
  hasMore: false,
  loading: false,
  unavailable: false,
  error: null,
  libraryScope: currentLibraryScope(),
});

export function resetJobsForSwitch(): void {
  jobsStore.update((s) => ({
    ...s,
    items: [],
    papersById: {},
    stats: EMPTY_STATS,
    processing: EMPTY_STATS,
    nextCursor: undefined,
    hasMore: false,
    loading: false,
    unavailable: false,
    error: null,
    libraryScope: currentLibraryScope(),
  }));
}

registerLibraryScopedReset(resetJobsForSwitch);

export async function loadJobs(
  reset = true,
  opts: { preserveLoaded?: boolean } = {},
): Promise<void> {
  const cur = jobsStore.get();
  const scope = currentLibraryScope();
  if (!reset && (!cur.hasMore || !cur.nextCursor || cur.libraryScope !== scope)) return;
  const pageLimit =
    reset && opts.preserveLoaded
      ? Math.min(200, Math.max(50, cur.items.length))
      : 50;
  jobsStore.update((s) => ({ ...s, loading: true, error: null }));

  try {
    const client = getOpClient();
    const [res, activity] = await Promise.all([
      client.job.list({
        statuses: cur.statusFilter ? [cur.statusFilter] : undefined,
        page: {
          limit: pageLimit,
          cursor: reset ? undefined : cur.nextCursor,
        },
      }),
      client.job.list({ kinds: PAPER_PROCESSING_KINDS, page: { limit: 1 } }),
    ]);
    if (scope !== currentLibraryScope()) return;
    const nextItems = reset ? res.data ?? [] : [...jobsStore.get().items, ...(res.data ?? [])];
    const paperIds = Array.from(
      new Set(nextItems.map((j) => j.paperId).filter((id): id is string => Boolean(id))),
    );
    const fetchedPapers: Record<string, PaperSummaryView> = {};
    if (paperIds.length > 0 && typeof client.paper?.list === "function") {
      try {
        const pRes = await client.paper.list({
          scope: { ids: paperIds },
          page: { limit: Math.min(200, Math.max(50, paperIds.length)) },
        });
        for (const p of pRes.data ?? []) {
          fetchedPapers[p.id] = p;
        }
      } catch {
        // Keep existing cached paper summaries when paper.list is unavailable.
      }
    }
    if (scope !== currentLibraryScope()) return;
    jobsStore.update((s) => ({
      ...s,
      items: reset ? res.data ?? [] : [...s.items, ...(res.data ?? [])],
      papersById: reset ? fetchedPapers : { ...s.papersById, ...fetchedPapers },
      stats: res.stats ?? EMPTY_STATS,
      processing: activity.stats ?? EMPTY_STATS,
      nextCursor: res.nextCursor,
      hasMore: Boolean(res.nextCursor),
      loading: false,
      unavailable: false,
      libraryScope: scope,
    }));
  } catch (err) {
    if (scope !== currentLibraryScope()) return;
    if (isUnavailableOpError(err)) {
      jobsStore.update((s) => ({
        ...s,
        loading: false,
        unavailable: true,
        error: formatOpError(err),
        libraryScope: scope,
      }));
      return;
    }
    jobsStore.update((s) => ({
      ...s,
      loading: false,
      error: formatOpError(err),
      libraryScope: scope,
    }));
  }
}

export async function setJobsFilter(status: JobStatusFilter): Promise<void> {
  jobsStore.update((s) => ({ ...s, statusFilter: status }));
  await loadJobs(true);
}

export async function pauseAllJobs(): Promise<void> {
  try {
    await getOpClient().job.pause({});
    await loadJobs(true);
  } catch (err) {
    showOpError(err, "warn");
  }
}

export async function resumeAllJobs(): Promise<void> {
  try {
    await getOpClient().job.resume({});
    await loadJobs(true);
  } catch (err) {
    showOpError(err, "warn");
  }
}

export async function retryJob(
  id: string,
  expectedScope = jobsStore.get().libraryScope,
): Promise<void> {
  const curScope = currentLibraryScope();
  if (expectedScope !== curScope || jobsStore.get().libraryScope !== curScope) {
    return;
  }
  try {
    await getOpClient().job.retry({ id });
    await loadJobs(true);
  } catch (err) {
    showOpError(err, "warn");
  }
}

export async function retryAllFailedJobs(): Promise<void> {
  try {
    await getOpClient().job.retry({ status: "failed" });
    await loadJobs(true);
  } catch (err) {
    showOpError(err, "warn");
  }
}

export async function cancelJob(
  id: string,
  expectedScope = jobsStore.get().libraryScope,
): Promise<void> {
  const curScope = currentLibraryScope();
  if (expectedScope !== curScope || jobsStore.get().libraryScope !== curScope) {
    return;
  }
  try {
    await getOpClient().job.cancel({ id });
    await loadJobs(true);
  } catch (err) {
    showOpError(err, "warn");
  }
}

export async function rebuildIndex(allDerived = false): Promise<boolean> {
  try {
    await getOpClient().index.rebuild({ allDerived });
    await loadJobs(true);
    return true;
  } catch (err) {
    showOpError(err, "warn");
    return false;
  }
}

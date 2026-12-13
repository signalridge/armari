import { getOpClient } from "../../../api/client";
import { OpClientError, type AttachmentView, type Job } from "../../../api/ops.gen";
import { getActiveMessages } from "../../../i18n/localeState";
import { appStore, showOpError, showToast } from "../../../shell/app";
import { createStore } from "../../../ui/store";
import { jobsStore, loadJobs } from "../../jobs/state";

/**
 * What the needs-OCR notice may offer for one scanned PDF (spec §8.3): re-parse it with the
 * enabled external layout parser. Learned from `attachment.parse` with `dryRun`, which applies the
 * same privacy gate as the job itself, so an offer means the job would be allowed to run.
 */
export type OcrOffer =
  | { status: "available"; service: string; remote: boolean }
  /** A parser is set up but sending this PDF to it is not approved. */
  | { status: "denied" }
  /** No layout parser is enabled and reachable. */
  | { status: "none" };

interface OfferEntry {
  offer: OcrOffer | null;
  probing: boolean;
  at: number;
}

interface QueuedParse {
  jobId: string | null;
  service: string;
  at: number;
  /** The queued job as last read by id (`job.get`), independent of the paged, filtered Jobs list. */
  job?: Job;
}

export interface OcrParseState {
  offers: Record<string, OfferEntry>;
  queued: Record<string, QueuedParse>;
}

export const ocrParseStore = createStore<OcrParseState>({ offers: {}, queued: {} });

/** An offer is re-read after this long, so a service started or approved meanwhile shows up. */
export const OCR_OFFER_TTL_MS = 30_000;
/** A queued job that the jobs list never shows is not waited on forever. */
export const OCR_QUEUED_WAIT_MS = 10 * 60_000;
/** How often the queued job is read by id while it has not reached a final status. */
export const OCR_JOB_POLL_MS = 2_000;

/** Attachments whose queued job is being polled right now, so one job is never polled twice. */
const followed = new Set<string>();

// Offers and queued parses belong to one library: a switch drops them, which also ends their pollers.
// Subscribed on first use, not at import: the shell module imports this one.
let watchingLibrary = false;
function watchLibrarySwitch(): void {
  if (watchingLibrary) return;
  watchingLibrary = true;
  let trackedLibraryId = appStore.get().libraryId;
  appStore.subscribe(() => {
    const id = appStore.get().libraryId;
    if (id === trackedLibraryId) return;
    trackedLibraryId = id;
    ocrParseStore.set({ offers: {}, queued: {} });
  });
}

const FINAL_JOB_STATUSES = new Set(["done", "failed", "skipped", "canceled"]);

const SERVICE_LABELS: Record<string, string> = { mineru: "MinerU", paddleocr: "PaddleOCR", docling: "Docling" };

/** Product name of a layout service for display. */
export function ocrServiceLabel(service: string): string {
  return SERVICE_LABELS[service] ?? service;
}

/**
 * Starts reading what can OCR this attachment, once per TTL. Safe to call from a render: it only
 * sets state when nothing is cached or in flight.
 */
export function ensureOcrOffer(attachmentId: string, now: number = Date.now()): void {
  watchLibrarySwitch();
  const cur = ocrParseStore.get().offers[attachmentId];
  if (cur && (cur.probing || now - cur.at < OCR_OFFER_TTL_MS)) return;
  const put = (entry: OfferEntry): void =>
    ocrParseStore.update((s) => ({ ...s, offers: { ...s.offers, [attachmentId]: entry } }));
  put({ offer: cur?.offer ?? null, probing: true, at: now });
  void (async () => {
    let offer: OcrOffer;
    try {
      const res = await getOpClient().attachment.parse({ id: attachmentId, dryRun: true });
      offer = { status: "available", service: res.service, remote: res.remote };
    } catch (err) {
      offer = err instanceof OpClientError && err.code === "policyDenied" ? { status: "denied" } : { status: "none" };
    }
    put({ offer, probing: false, at: Date.now() });
  })();
}

/** Queues the layout parse of one attachment; progress then arrives through the job events. */
export async function startOcrParse(att: Pick<AttachmentView, "id">): Promise<boolean> {
  watchLibrarySwitch();
  const m = getActiveMessages();
  try {
    const res = await getOpClient().attachment.parse({ id: att.id });
    ocrParseStore.update((s) => ({
      ...s,
      queued: { ...s.queued, [att.id]: { jobId: res.job?.id ?? null, service: res.service, at: Date.now() } },
    }));
    showToast(m.detailNeedsOcrQueued(ocrServiceLabel(res.service)), "ok");
    void loadJobs(true);
    if (res.job?.id) void followOcrJob(att.id, res.job.id);
    return true;
  } catch (err) {
    // The offer may be stale (service stopped, approval revoked): read it again.
    ocrParseStore.update((s) => ({ ...s, offers: { ...s.offers, [att.id]: { offer: null, probing: false, at: 0 } } }));
    showOpError(err, "warn");
    return false;
  }
}

/**
 * Follows the queued job by its id until it reaches a final status, so a job pushed out of the
 * first page of the Jobs list (or hidden by its status filter) is still seen when it fails. Stops
 * when a newer parse replaces this one, after the wait limit, or when the job no longer exists.
 */
export async function followOcrJob(attachmentId: string, jobId: string, pollMs: number = OCR_JOB_POLL_MS): Promise<void> {
  const key = `${attachmentId}/${jobId}`;
  if (followed.has(key)) return;
  followed.add(key);
  const current = (): QueuedParse | undefined => {
    const q = ocrParseStore.get().queued[attachmentId];
    return q && q.jobId === jobId ? q : undefined;
  };
  try {
    while (current() && Date.now() - current()!.at < OCR_QUEUED_WAIT_MS) {
      try {
        const { job } = await getOpClient().job.get({ id: jobId });
        const q = current();
        if (!q) return;
        ocrParseStore.update((s) => ({ ...s, queued: { ...s.queued, [attachmentId]: { ...q, job } } }));
        if (FINAL_JOB_STATUSES.has(job.status)) return;
      } catch (err) {
        if (err instanceof OpClientError && err.code === "notFound") return;
      }
      await new Promise((r) => setTimeout(r, pollMs));
    }
    // Gave up without a final status: forget the frozen snapshot so the Jobs list (kept current by
    // job events) or the wait limit decides what the notice shows.
    const q = current();
    if (q?.job && !FINAL_JOB_STATUSES.has(q.job.status)) {
      ocrParseStore.update((s) => ({ ...s, queued: { ...s.queued, [attachmentId]: { ...q, job: undefined } } }));
    }
  } finally {
    followed.delete(key);
  }
}

/** Where the queued layout parse of an attachment stands, as the notice shows it. */
export type OcrRunState =
  | { kind: "idle" }
  | { kind: "running"; service: string }
  | { kind: "failed"; service: string; reason: string };

/** Derives the run state from the queued job and the jobs list kept fresh by job events. */
export function ocrRunState(
  attachmentId: string,
  jobs: readonly Job[] = jobsStore.get().items,
  now: number = Date.now(),
): OcrRunState {
  const q = ocrParseStore.get().queued[attachmentId];
  if (!q) return { kind: "idle" };
  const job = (q.jobId ? jobs.find((j) => j.id === q.jobId) : undefined) ?? q.job;
  if (!job) return now - q.at < OCR_QUEUED_WAIT_MS ? { kind: "running", service: q.service } : { kind: "idle" };
  switch (job.status) {
    case "queued":
    case "running":
      return { kind: "running", service: q.service };
    case "failed":
    case "skipped":
    case "canceled":
      return { kind: "failed", service: q.service, reason: job.error?.trim() || job.status };
    default:
      return { kind: "idle" };
  }
}

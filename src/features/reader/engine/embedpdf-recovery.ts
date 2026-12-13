/** Message shown when the PDFium worker aborted and is being restarted. */
export const WORKER_CRASHED_MESSAGE = "PDFium worker crashed";

/** Max consecutive worker crashes a viewer recovers from before surfacing the failure. */
export const MAX_CONSECUTIVE_WORKER_CRASHES = 3;

const RECOVERY_BACKOFF_BASE_MS = 150;

/**
 * Error rejected for every request that was in flight when the PDFium worker aborted
 * (WebAssembly trap) or died. Callers can retry after the viewer re-opens the document.
 */
export class WorkerCrashedError extends Error {
  readonly code = "worker-crashed";
  constructor(message = WORKER_CRASHED_MESSAGE) {
    super(message);
    this.name = "WorkerCrashedError";
  }
}

/** True for a WebAssembly abort such as the PDFium "unreachable" trap. */
export function isWasmTrap(err: unknown): boolean {
  return typeof WebAssembly !== "undefined" && typeof WebAssembly.RuntimeError === "function" &&
    err instanceof WebAssembly.RuntimeError;
}

/** Exponential backoff before respawning the worker for crash number `attempt` (1-based). */
export function recoveryBackoffMs(attempt: number): number {
  return RECOVERY_BACKOFF_BASE_MS * 2 ** Math.max(0, attempt - 1);
}

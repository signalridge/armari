import {
  createOpClient,
  OpClientError,
  parseOpError,
  type OpClient,
  type OpClientOptions,
} from "./ops.gen";
import { getActiveMessages } from "../i18n/localeState";
import type { Messages } from "../locales";

let activeClient: OpClient = createOpClient();
let activeHTTPHeaders: Record<string, string> = {};
let activeBaseUrl = "";
let activeFetch: typeof fetch | undefined;

function headersFromOptions(options?: OpClientOptions): Record<string, string> {
  const out: Record<string, string> = { ...(options?.headers ?? {}) };
  if (options?.token) {
    out.Authorization = `Bearer ${options.token}`;
  }
  return out;
}

/**
 * Configures the active OpClient (and stores HTTP baseUrl/fetch/auth headers
 * for PDF range, font, and download fetches in headless web mode).
 */
export function configureOpClient(options: OpClientOptions = {}): OpClient {
  activeHTTPHeaders = headersFromOptions(options);
  activeBaseUrl = (options.baseUrl ?? "").replace(/\/+$/, "");
  activeFetch = options.fetch;
  activeClient = createOpClient(options);
  return activeClient;
}

/**
 * Returns HTTP headers (e.g. Authorization) for HTTP-mode asset fetches
 * matching the active OpClient.
 */
export function getOpClientAuthHeaders(): Record<string, string> | undefined {
  return Object.keys(activeHTTPHeaders).length > 0 ? { ...activeHTTPHeaders } : undefined;
}

/**
 * Returns the configured OpClient HTTP base URL (empty string for same-origin).
 */
export function getOpClientBaseUrl(): string {
  return activeBaseUrl;
}

/**
 * Returns the configured OpClient fetch implementation (defaults to globalThis.fetch).
 */
export function getOpClientFetch(): typeof fetch {
  return activeFetch ?? globalThis.fetch;
}

/**
 * Returns the active OpClient (desktop Ops.Invoke or HTTP /api/v1/ops + SSE).
 * Never falls back to mock data in production.
 */
export function getOpClient(): OpClient {
  return activeClient;
}

/**
 * Replaces the active OpClient (used exclusively by unit tests).
 */
export function setOpClientForTests(client: OpClient, authHeaders?: Record<string, string>): void {
  activeClient = client;
  activeHTTPHeaders = authHeaders ? { ...authHeaders } : {};
  activeBaseUrl = "";
  activeFetch = undefined;
}

export function resetOpClient(): void {
  activeClient = createOpClient();
  activeHTTPHeaders = {};
  activeBaseUrl = "";
  activeFetch = undefined;
}

export function isUnavailableOpError(err: unknown): boolean {
  const parsed = parseOpError(err);
  return parsed.code === "unavailable" || parsed.code === "notImplemented";
}

export function isLocalOnlyOpError(err: unknown): boolean {
  const parsed = parseOpError(err);
  return parsed.code === "policyDenied" && /local-only/i.test(parsed.message ?? "");
}

export function isSchemaMismatchError(err: unknown): boolean {
  return parseOpError(err).code === "schemaMismatch";
}

export function isRevisionConflictError(err: unknown): boolean {
  return parseOpError(err).code === "revisionConflict";
}

/**
 * Localized text per operation error code (the `errs.Code*` values). The raw server message of a
 * localized code is never shown as the headline: toasts keep it behind a "Details" disclosure
 * (`showOpError`). Codes that are absent (budgetTooSmall, schemaMismatch, ...) are not user-facing
 * failures and keep their raw message.
 */
const OP_ERROR_MESSAGES: Record<string, (m: Messages) => string> = {
  notFound: (m) => m.opErrNotFound(),
  conflict: (m) => m.opErrConflict(),
  revisionConflict: (m) => m.opErrConflict(),
  requestIdConflict: (m) => m.opErrConflict(),
  planChanged: (m) => m.opErrConflict(),
  ambiguousSelector: (m) => m.opErrAmbiguousSelector(),
  alreadyExists: (m) => m.opErrAlreadyExists(),
  forbidden: (m) => m.opErrForbidden(),
  insufficientScope: (m) => m.opErrForbidden(),
  unauthenticated: (m) => m.opErrUnauthenticated(),
  policyDenied: (m) => m.opErrPolicyDenied(),
  unavailable: (m) => m.opErrUnavailable(),
  noExecutor: (m) => m.opErrUnavailable(),
  busy: (m) => m.opErrBusy(),
  rateLimited: (m) => m.opErrRateLimited(),
  timeout: (m) => m.opErrTimeout(),
  canceled: (m) => m.opErrCanceled(),
  staleCursor: (m) => m.opErrStaleCursor(),
  cursorExpired: (m) => m.opErrStaleCursor(),
  invalidArgument: (m) => m.opErrInvalidArgument(),
  internal: (m) => m.opErrInternal(),
  unsupported: (m) => m.opErrUnsupported(),
};

/** The error codes that formatOpError replaces with localized text (for the coverage test). */
export function localizedOpErrorCodes(): string[] {
  return Object.keys(OP_ERROR_MESSAGES);
}

/**
 * True for an error that came from the operation layer (an OpClientError or its JSON wire form). A
 * plain JS error (fetch failure, thrown string) is parsed into a synthetic `internal` code; its
 * message is the only information there is, so it is shown as is.
 */
function isStructuredOpError(err: unknown): boolean {
  if (err instanceof OpClientError) return true;
  const msg = err instanceof Error ? err.message : typeof err === "string" ? err : (err as { message?: unknown } | null)?.message;
  return typeof msg === "string" && msg.startsWith("{");
}

function localizedOpError(parsed: OpClientError, err: unknown): string | undefined {
  if (!isStructuredOpError(err)) return undefined;
  return OP_ERROR_MESSAGES[parsed.code]?.(getActiveMessages());
}

/** The localized headline of an operation error, or its raw message for codes without one. */
export function opErrorHeadline(err: unknown): string {
  const parsed = err instanceof OpClientError ? err : parseOpError(err);
  return localizedOpError(parsed, err) ?? (parsed.message || parsed.code);
}

/**
 * The user-facing text of an operation error: the localized headline for the error code followed by
 * the original server message in parentheses, so a generic family ("unavailable", "forbidden") still
 * shows its specific cause (git missing, WebDAV 403, ...). Codes without a localized message show
 * the raw message alone.
 */
export function formatOpError(err: unknown): string {
  const headline = opErrorHeadline(err);
  const detail = opErrorDetail(err);
  return detail ? `${headline} (${detail})` : headline;
}

/**
 * The raw server message when {@link formatOpError} replaced it with localized
 * text, for secondary display (tooltip or detail line). Undefined when the
 * displayed text already is the raw message.
 */
export function opErrorDetail(err: unknown): string | undefined {
  const parsed = err instanceof OpClientError ? err : parseOpError(err);
  const shown = localizedOpError(parsed, err);
  return shown !== undefined && parsed.message && parsed.message !== shown ? parsed.message : undefined;
}

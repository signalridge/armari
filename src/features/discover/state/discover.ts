import { formatOpError, getOpClient, isUnavailableOpError, opErrorDetail, opErrorHeadline } from "../../../api/client";
import type {
  DiscoverProviderStatus,
  DiscoverResultView,
  DiscoverSourceInfo,
} from "../../../api/ops.gen";
import { getActiveMessages } from "../../../i18n/localeState";
import { showToast, showOpError } from "../../../shell/app";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import {
  applySettingsChanges,
  deleteSecretValue,
  loadSettings,
  refreshApprovals,
  setSecretValue,
  settingsStore,
} from "../../settings/state";
import { createStore } from "../../../ui/store";
import { loadSubscriptions } from "../../subscriptions/state";

/** Name of the discover source that needs an account (alphaXiv). */
export const ALPHAXIV_SOURCE = "alphaxiv";
/** Secret slot of the pasted alphaXiv API key. */
export const ALPHAXIV_KEY_SLOT = "alphaxiv_api_key";
/** Where alphaXiv explains its MCP access and API keys. */
export const ALPHAXIV_HELP_URL = "https://www.alphaxiv.org/docs/mcp";

/** View state of the alphaXiv account row. */
export interface AlphaXivAccountState {
  /** True while a sign-in is open in the browser. */
  connecting: boolean;
  /** Sign-in page to open by hand when the browser did not open by itself. */
  authUrl: string;
  keyFormOpen: boolean;
  keyDraft: string;
  /** True while the API key is being saved or removed. */
  keyBusy: boolean;
  disconnecting: boolean;
}

/** Progress of one source within the current Discover search. */
export type DiscoverRunStatus = "pending" | "done" | "failed" | "cancelled";

/** One source's share of the current search: it is queried on its own so its rows show as soon as it answers. */
export interface DiscoverSourceRun {
  source: string;
  status: DiscoverRunStatus;
  /** Cursor of the next page of this source; set only while `hasMore`. */
  cursor?: string;
  hasMore: boolean;
  /** Rows this source reported in total, and how many of them were fetched so far. */
  total: number;
  loaded: number;
  /** What the backend said about this source (or a synthesized error when the call itself failed). */
  provider?: DiscoverProviderStatus;
}

export interface DiscoverState {
  sources: DiscoverSourceInfo[];
  alphaxiv: AlphaXivAccountState;
  selectedSources: string[];
  keywords: string;
  author: string;
  yearFrom: string;
  yearTo: string;
  /**
   * The query as submitted by the last fresh search. Load more pages that query, not whatever has
   * been typed into the boxes since (the cursors only fit the submitted one).
   */
  submitted: { keywords: string; author: string; yearFrom: string; yearTo: string } | null;
  items: DiscoverResultView[];
  runs: DiscoverSourceRun[];
  addingKeys: string[];
  hasMore: boolean;
  total: number;
  loading: boolean;
  unavailable: boolean;
  error: string | null;
  /** The raw server message behind a localized banner headline (shown under "Details"). */
  errorDetail: string | null;
}

export const discoverStore = createStore<DiscoverState>({
  sources: [],
  alphaxiv: {
    connecting: false,
    authUrl: "",
    keyFormOpen: false,
    keyDraft: "",
    keyBusy: false,
    disconnecting: false,
  },
  selectedSources: [],
  keywords: "",
  author: "",
  yearFrom: "",
  yearTo: "",
  submitted: null,
  items: [],
  runs: [],
  addingKeys: [],
  hasMore: false,
  total: 0,
  loading: false,
  unavailable: false,
  error: null,
  errorDetail: null,
});

export function discoverResultKey(item: DiscoverResultView): string {
  return (
    item.doi ||
    item.arxivId ||
    item.pmid ||
    item.url ||
    `${item.title}::${item.year ?? ""}`
  );
}

export async function loadDiscoverSources(): Promise<void> {
  try {
    const [res] = await Promise.all([
      getOpClient().discover.list({}),
      refreshApprovals(),
    ]);
    const sources = res.items ?? [];
    discoverStore.update((s) => ({
      ...s,
      sources,
      selectedSources: sources.filter((src) => src.enabled).map((src) => src.name),
      unavailable: false,
      error: null,
      errorDetail: null,
    }));
  } catch (err) {
    discoverStore.update((s) => ({
      ...s,
      unavailable: isUnavailableOpError(err),
      error: opErrorHeadline(err),
      errorDetail: opErrorDetail(err) ?? null,
    }));
  }
}

function parseOptionalYear(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (!trimmed) return undefined;
  const n = Number.parseInt(trimmed, 10);
  return Number.isFinite(n) && n > 0 ? n : undefined;
}

const PAGE_LIMIT = 25;

/** Bumped by every new search and by cancel; answers of an older generation are dropped. */
let searchGeneration = 0;

/** Aborts the in-flight per-source backend calls of the current search, so Stop frees their pool slots. */
let searchAbort: AbortController | null = null;

export function resetDiscoverForSwitch(): void {
  searchGeneration += 1;
  if (searchAbort) {
    searchAbort.abort();
    searchAbort = null;
  }
  discoverStore.set({
    sources: [],
    alphaxiv: {
      connecting: false,
      authUrl: "",
      keyFormOpen: false,
      keyDraft: "",
      keyBusy: false,
      disconnecting: false,
    },
    selectedSources: [],
    keywords: "",
    author: "",
    yearFrom: "",
    yearTo: "",
    submitted: null,
    items: [],
    runs: [],
    addingKeys: [],
    hasMore: false,
    total: 0,
    loading: false,
    unavailable: false,
    error: null,
    errorDetail: null,
  });
}

registerLibraryScopedReset(resetDiscoverForSwitch);

function normalizeDoi(raw: string | undefined): string {
  return (raw ?? "")
    .trim()
    .toLowerCase()
    .replace(/^https?:\/\/(dx\.)?doi\.org\//, "")
    .replace(/^doi:\s*/, "");
}

function normalizeArxiv(raw: string | undefined): string {
  return (raw ?? "")
    .trim()
    .toLowerCase()
    .replace(/^arxiv:\s*/, "")
    .replace(/v\d+$/, "");
}

function normalizeTitle(raw: string): string {
  return raw.toLowerCase().replace(/[^\p{L}\p{N}]+/gu, "");
}

function isRealDoi(doi: string): boolean {
  return doi !== "" && !doi.startsWith("10.48550/arxiv.");
}

function arxivOf(item: DiscoverResultView): string {
  const direct = normalizeArxiv(item.arxivId);
  if (direct) return direct;
  const doi = normalizeDoi(item.doi);
  return doi.startsWith("10.48550/arxiv.") ? normalizeArxiv(doi.slice("10.48550/arxiv.".length)) : "";
}

/** Folds `incoming` into `base` in place: fills gaps, unions the sources, never replaces what is shown. */
function foldDiscoverItem(base: DiscoverResultView, incoming: DiscoverResultView): DiscoverResultView {
  const out: DiscoverResultView = { ...base };
  const fillable = [
    "abstract", "year", "date", "venue", "venueShort", "volume", "issue", "pages", "publisher",
    "doi", "arxivId", "pmid", "pmcid", "url", "language", "openAccessPdfUrl", "libraryPaperId", "matchReason",
  ] as const;
  for (const k of fillable) {
    const cur = out[k];
    if ((cur === undefined || cur === null || cur === "") && incoming[k] !== undefined && incoming[k] !== null && incoming[k] !== "") {
      (out as unknown as Record<string, unknown>)[k] = incoming[k];
    }
  }
  if (!out.creators || out.creators.length === 0) out.creators = incoming.creators;
  out.sources = [...base.sources, ...incoming.sources.filter((src) => !base.sources.includes(src))];
  if (base.sourceUrls || incoming.sourceUrls) out.sourceUrls = { ...incoming.sourceUrls, ...base.sourceUrls };
  out.canDownloadPdf = base.canDownloadPdf || incoming.canDownloadPdf;
  out.inLibrary = base.inLibrary || incoming.inLibrary;
  const counts = [base.citationCount, incoming.citationCount].filter((n): n is number => typeof n === "number");
  if (counts.length > 0) out.citationCount = Math.max(...counts);
  return out;
}

/**
 * Merges one source's rows into the rows already shown. A row that is the same paper (same DOI,
 * arXiv ID, or title and year) is merged in place, so rows already on screen never move; new papers
 * are appended in the order the source returned them.
 */
export function mergeDiscoverItems(
  existing: readonly DiscoverResultView[],
  incoming: readonly DiscoverResultView[],
): DiscoverResultView[] {
  const out = [...existing];
  const byDoi = new Map<string, number>();
  const byArxiv = new Map<string, number>();
  const byTitle = new Map<string, number[]>();
  const index = (item: DiscoverResultView, i: number): void => {
    const doi = normalizeDoi(item.doi);
    if (doi) byDoi.set(doi, i);
    const ax = arxivOf(item);
    if (ax) byArxiv.set(ax, i);
    const t = normalizeTitle(item.title);
    if (t) byTitle.set(t, [...(byTitle.get(t) ?? []), i]);
  };
  out.forEach(index);
  for (const item of incoming) {
    const doi = normalizeDoi(item.doi);
    const ax = arxivOf(item);
    let target = doi ? byDoi.get(doi) : undefined;
    if (target === undefined && ax) target = byArxiv.get(ax);
    if (target === undefined) {
      const t = normalizeTitle(item.title);
      for (const i of byTitle.get(t) ?? []) {
        const row = out[i]!;
        const rowDoi = normalizeDoi(row.doi);
        // Same rules as the backend DeduplicateAndMerge: two different non-arXiv DOIs never merge,
        // years may differ by one (preprint vs venue version), and a missing year needs a 12+ char title.
        const bothDois = isRealDoi(rowDoi) && isRealDoi(doi) && rowDoi !== doi;
        const yearsAgree =
          row.year != null && item.year != null ? Math.abs(row.year - item.year) <= 1 : t.length >= 12;
        if (yearsAgree && !bothDois) {
          target = i;
          break;
        }
      }
    }
    if (target === undefined) {
      out.push(item);
      index(item, out.length - 1);
    } else {
      out[target] = foldDiscoverItem(out[target]!, item);
      index(out[target]!, target);
    }
  }
  return out;
}

function withDerived(s: DiscoverState): DiscoverState {
  const remaining = s.runs.reduce((n, r) => (r.hasMore ? n + Math.max(0, r.total - r.loaded) : n), 0);
  return {
    ...s,
    hasMore: s.runs.some((r) => r.status === "done" && r.hasMore && r.cursor),
    total: s.items.length + remaining,
  };
}

/**
 * A pending run that was stopped. A load-more run still holds the cursor of the page it was fetching
 * (only a first page has none), so it goes back to "done with more" and Load more can retry it.
 */
function cancelledRun(r: DiscoverSourceRun): DiscoverSourceRun {
  return r.cursor ? { ...r, status: "done", hasMore: true } : { ...r, status: "cancelled" };
}

function patchRun(s: DiscoverState, source: string, patch: Partial<DiscoverSourceRun>): DiscoverSourceRun[] {
  return s.runs.map((r) => (r.source === source ? { ...r, ...patch } : r));
}

/**
 * Searches every selected source on its own, in parallel, and shows each source's rows the moment it
 * answers, so a slow source (alphaXiv can take tens of seconds) never hides the fast ones. With
 * `reset` false it fetches the next page of every source that has one.
 */
export async function searchDiscover(reset = true): Promise<void> {
  const cur = discoverStore.get();
  const q = reset || !cur.submitted
    ? { keywords: cur.keywords, author: cur.author, yearFrom: cur.yearFrom, yearTo: cur.yearTo }
    : cur.submitted;
  if (!q.keywords.trim() && !q.author.trim()) return;
  if (reset && cur.selectedSources.length === 0) {
    const msg = getActiveMessages().discoverSelectSourceRequired();
    discoverStore.update((s) => ({ ...s, error: msg, errorDetail: null }));
    showToast(msg, "warn");
    return;
  }
  if (!reset && cur.loading) return;
  const cursors = new Map(cur.runs.map((r) => [r.source, r.cursor] as const));
  const targets = reset
    ? [...cur.selectedSources]
    : cur.runs.filter((r) => r.status === "done" && r.hasMore && r.cursor).map((r) => r.source);
  if (targets.length === 0) return;

  const gen = ++searchGeneration;
  searchAbort?.abort();
  const abort = new AbortController();
  searchAbort = abort;
  const query = {
    keywords: q.keywords.trim() || undefined,
    author: q.author.trim() || undefined,
    yearFrom: parseOptionalYear(q.yearFrom),
    yearTo: parseOptionalYear(q.yearTo),
  };
  discoverStore.update((s) =>
    withDerived({
      ...s,
      submitted: reset ? q : s.submitted,
      loading: true,
      errorDetail: null,
      error: null,
      items: reset ? [] : s.items,
      runs: reset
        ? targets.map((source) => ({ source, status: "pending", hasMore: false, total: 0, loaded: 0 }))
        : s.runs.map((r) => (targets.includes(r.source) ? { ...r, status: "pending", hasMore: false } : r)),
    }),
  );

  const failures: unknown[] = [];
  await Promise.all(
    targets.map(async (source) => {
      try {
        const res = await getOpClient().discover.search({
          ...query,
          sources: [source],
          page: { limit: PAGE_LIMIT, cursor: reset ? undefined : cursors.get(source) },
        }, { signal: abort.signal });
        if (gen !== searchGeneration) return;
        const provider = (res.providers ?? []).find((p) => p.source === source);
        const ok = !provider || provider.status === "ok";
        discoverStore.update((s) => {
          const prev = s.runs.find((r) => r.source === source);
          const loaded = (reset ? 0 : (prev?.loaded ?? 0)) + (res.data ?? []).length;
          return withDerived({
            ...s,
            unavailable: false,
            items: mergeDiscoverItems(s.items, res.data ?? []),
            runs: patchRun(s, source, {
              status: ok ? "done" : "failed",
              cursor: res.nextCursor,
              hasMore: Boolean(res.nextCursor),
              total: res.total ?? loaded,
              loaded,
              provider: provider ?? { source, status: "ok", count: (res.data ?? []).length, durationMs: 0 },
            }),
          });
        });
        // A rejected or missing alphaXiv sign-in changes the account status: reload
        // the source list so the account row shows "reconnect".
        if (source === ALPHAXIV_SOURCE && provider?.errorClass === "needs_user") {
          void loadDiscoverSources();
        }
      } catch (err) {
        if (gen !== searchGeneration) return;
        failures.push(err);
        discoverStore.update((s) =>
          withDerived({
            ...s,
            runs: patchRun(s, source, {
              status: "failed",
              hasMore: false,
              provider: { source, status: "error", count: 0, durationMs: 0, error: formatOpError(err) },
            }),
          }),
        );
      }
    }),
  );
  if (gen !== searchGeneration) return;
  discoverStore.update((s) => {
    const allFailed = failures.length === targets.length;
    return {
      ...s,
      loading: false,
      // One failed source is shown on its own badge; the banner is for a search nothing answered.
      unavailable: allFailed && s.items.length === 0 && isUnavailableOpError(failures[0]),
      error: allFailed && s.items.length === 0 ? opErrorHeadline(failures[0]) : null,
      errorDetail: allFailed && s.items.length === 0 ? (opErrorDetail(failures[0]) ?? null) : null,
    };
  });
}

/**
 * Stops waiting for the sources that have not answered. Rows already shown stay. The backend call of
 * pending source is aborted, which cancels the backend context and frees its pool slot; a late answer is
 * dropped.
 */
export function cancelDiscoverSearch(): void {
  if (!discoverStore.get().loading) return;
  searchGeneration++;
  searchAbort?.abort();
  searchAbort = null;
  discoverStore.update((s) =>
    withDerived({
      ...s,
      loading: false,
      runs: s.runs.map((r) => (r.status === "pending" ? cancelledRun(r) : r)),
    }),
  );
}

export function setDiscoverInput(keywords: string): void {
  discoverStore.update((s) => ({ ...s, keywords }));
}

export function setDiscoverFilters(patch: {
  author?: string;
  yearFrom?: string;
  yearTo?: string;
}): void {
  discoverStore.update((s) => ({
    ...s,
    author: patch.author ?? s.author,
    yearFrom: patch.yearFrom ?? s.yearFrom,
    yearTo: patch.yearTo ?? s.yearTo,
  }));
}

export async function toggleDiscoverSource(name: string): Promise<boolean> {
  const cur = discoverStore.get();
  const prevSelected = cur.selectedSources;
  const wasSelected = prevSelected.includes(name);
  const nextEnabled = !wasSelected;
  const nextSelected = nextEnabled
    ? [...prevSelected, name]
    : prevSelected.filter((x) => x !== name);

  discoverStore.update((s) => ({
    ...s,
    selectedSources: nextSelected,
    error: nextSelected.length > 0 ? null : s.error,
    errorDetail: nextSelected.length > 0 ? null : s.errorDetail,
  }));

  if (!settingsStore.get().configRevision) {
    await loadSettings();
  }
  const ok = await applySettingsChanges({ [`discover.sources.${name}`]: nextEnabled });
  if (!ok) {
    discoverStore.update((s) => ({ ...s, selectedSources: prevSelected }));
    return false;
  }
  await loadDiscoverSources();
  return true;
}

/**
 * Adds a discover result to the library. A result that has a DOI or arXiv ID
 * but no authors (for example a Lacuna search hit) goes through
 * import.identifier so the normal pipeline fills in the metadata and fetches
 * the PDF; every other result is created from the metadata it carries. A
 * result created without authors gets one metadata refresh queued (best
 * effort; the network mode may refuse it).
 */
async function createLibraryPaperFromDiscover(item: DiscoverResultView): Promise<string> {
  const client = getOpClient();
  const creators = item.creators ?? [];
  const identifier = item.arxivId || item.doi;
  if (identifier && creators.length === 0) {
    try {
      const res = await client.import.identifier({ identifier });
      return res.paper.id;
    } catch {
      // Fall back to the metadata the result carries (e.g. identifier lookup not approved).
    }
  }
  const created = await client.paper.create({
    status: "ok",
    type: item.type || "article",
    title: item.title,
    abstract: item.abstract,
    year: item.year ?? undefined,
    date: item.date,
    venue: item.venue,
    venueShort: item.venueShort,
    volume: item.volume,
    issue: item.issue,
    pages: item.pages,
    publisher: item.publisher,
    doi: item.doi,
    arxivId: item.arxivId,
    pmid: item.pmid,
    url: item.url,
    language: item.language,
    creators: creators.map((c) => ({
      family: c.family,
      given: c.given,
      literal: c.literal,
      orcid: c.orcid,
      role: c.role || "author",
    })),
    extra:
      item.openAccessPdfUrl && item.canDownloadPdf
        ? { open_access_pdf_url: item.openAccessPdfUrl }
        : undefined,
  });
  if (creators.length === 0) {
    try {
      await client.paper.refresh({ scope: { ids: [created.id] } });
    } catch {
      // Best effort: the entry is already in the library without authors.
    }
  }
  return created.id;
}

export async function addDiscoverResultToLibrary(
  item: DiscoverResultView,
): Promise<string | null> {
  const key = discoverResultKey(item);
  if (discoverStore.get().addingKeys.includes(key)) return null;

  discoverStore.update((s) => ({
    ...s,
    addingKeys: [...s.addingKeys, key],
  }));

  try {
    const created = { id: await createLibraryPaperFromDiscover(item) };
    discoverStore.update((s) => ({
      ...s,
      addingKeys: s.addingKeys.filter((k) => k !== key),
      items: s.items.map((row) =>
        discoverResultKey(row) === key
          ? {
              ...row,
              inLibrary: true,
              libraryPaperId: created.id,
              matchReason: "added",
            }
          : row,
      ),
    }));
    showToast(getActiveMessages().discoverAddedToast(), "ok");
    return created.id;
  } catch (err) {
    discoverStore.update((s) => ({
      ...s,
      addingKeys: s.addingKeys.filter((k) => k !== key),
    }));
    showOpError(err, "danger");
    return null;
  }
}

/** Sources a subscription may use: everything except alphaXiv (it spends account quota on every search). */
export function subscribableSources<T extends { name: string }>(sources: readonly T[]): T[] {
  return sources.filter((s) => s.name !== ALPHAXIV_SOURCE);
}

export async function saveDiscoverQueryAsSubscription(): Promise<boolean> {
  const cur = discoverStore.get();
  const baseQuery = cur.keywords.trim();
  const authorPart = cur.author.trim();
  const query = [baseQuery, authorPart].filter(Boolean).join(" ");
  if (!query) return false;
  const sources = cur.selectedSources.filter((n) => n !== ALPHAXIV_SOURCE);
  if (sources.length === 0) {
    const m = getActiveMessages();
    const msg = cur.selectedSources.length === 0 ? m.discoverSelectSourceRequired() : m.discoverSubscriptionNoSource();
    discoverStore.update((s) => ({ ...s, error: msg, errorDetail: null }));
    showToast(msg, "warn");
    return false;
  }
  try {
    await getOpClient().subscription.create({
      name: query.slice(0, 80),
      kind: "query",
      query,
      sources,
    });
    await loadSubscriptions();
    showToast(getActiveMessages().discoverSavedSubToast(), "ok");
    return true;
  } catch (err) {
    showOpError(err, "danger");
    return false;
  }
}

/** Returns the alphaXiv entry of discover.list, if the backend lists it. */
export function alphaXivSource(sources: readonly DiscoverSourceInfo[]): DiscoverSourceInfo | undefined {
  return sources.find((s) => s.name === ALPHAXIV_SOURCE);
}

function patchAlphaXiv(patch: Partial<AlphaXivAccountState>): void {
  discoverStore.update((s) => ({ ...s, alphaxiv: { ...s.alphaxiv, ...patch } }));
}

/**
 * Connects the alphaXiv account: the backend opens the browser (or returns the
 * sign-in page to open by hand) and this waits until the sign-in ends. Searches
 * never start this; only the Connect button does.
 */
export async function connectAlphaXiv(): Promise<void> {
  if (discoverStore.get().alphaxiv.connecting) return;
  const m = getActiveMessages();
  patchAlphaXiv({ connecting: true, authUrl: "" });
  try {
    const client = getOpClient();
    const begin = await client.discoverAuth.begin({ source: ALPHAXIV_SOURCE });
    if (!begin.opened) patchAlphaXiv({ authUrl: begin.authUrl });
    const res = await client.discoverAuth.wait({ flowId: begin.flowId });
    switch (res.state) {
      case "connected":
        showToast(m.discoverAlphaxivConnectedToast(), "ok");
        break;
      case "cancelled":
        showToast(m.discoverAlphaxivCancelledToast(), "warn");
        break;
      case "expired":
        showToast(m.discoverAlphaxivExpiredToast(), "warn");
        break;
      default:
        showToast(m.discoverAlphaxivFailedToast(), "danger");
    }
  } catch (err) {
    showOpError(err, "danger");
  } finally {
    patchAlphaXiv({ connecting: false, authUrl: "" });
    await loadDiscoverSources();
  }
}

/** Cancels a sign-in that waits for the browser; the pending connect call then reports it as cancelled. */
export async function cancelAlphaXivConnect(): Promise<void> {
  try {
    await getOpClient().discoverAuth.disconnect({ source: ALPHAXIV_SOURCE });
  } catch (err) {
    showOpError(err, "danger");
  }
}

/** Disconnects the alphaXiv account on this device and tells whether alphaXiv confirmed the revocation. */
export async function disconnectAlphaXiv(): Promise<void> {
  if (discoverStore.get().alphaxiv.disconnecting) return;
  const m = getActiveMessages();
  patchAlphaXiv({ disconnecting: true });
  try {
    const res = await getOpClient().discoverAuth.disconnect({ source: ALPHAXIV_SOURCE });
    if (res.revoked) showToast(m.discoverAlphaxivDisconnectedToast(), "ok");
    else showToast(m.discoverAlphaxivRevokeFailedToast(), "warn");
  } catch (err) {
    showOpError(err, "danger");
  } finally {
    patchAlphaXiv({ disconnecting: false });
    await loadDiscoverSources();
  }
}

export function setAlphaXivKeyFormOpen(open: boolean): void {
  patchAlphaXiv({ keyFormOpen: open, keyDraft: open ? discoverStore.get().alphaxiv.keyDraft : "" });
}

export function setAlphaXivKeyDraft(keyDraft: string): void {
  patchAlphaXiv({ keyDraft });
}

/** Stores the pasted alphaXiv API key (write-only secret slot) and refreshes the account state. */
export async function saveAlphaXivApiKey(): Promise<boolean> {
  const cur = discoverStore.get().alphaxiv;
  const value = cur.keyDraft.trim();
  if (!value || cur.keyBusy) return false;
  patchAlphaXiv({ keyBusy: true });
  const ok = await setSecretValue(ALPHAXIV_KEY_SLOT, value);
  patchAlphaXiv({ keyBusy: false, ...(ok ? { keyDraft: "", keyFormOpen: false } : {}) });
  if (ok) {
    showToast(getActiveMessages().discoverAlphaxivKeySavedToast(), "ok");
    await loadDiscoverSources();
  }
  return ok;
}

/** Removes the stored alphaXiv API key. */
export async function removeAlphaXivApiKey(): Promise<void> {
  if (discoverStore.get().alphaxiv.keyBusy) return;
  patchAlphaXiv({ keyBusy: true });
  try {
    await deleteSecretValue(ALPHAXIV_KEY_SLOT);
  } finally {
    patchAlphaXiv({ keyBusy: false });
    await loadDiscoverSources();
  }
}

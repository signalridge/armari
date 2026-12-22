import { formatOpError, getOpClient, isUnavailableOpError } from "../../../api/client";
import { copyQuickPasteTextHost, hideQuickPasteHost } from "../../../api/host";
import type { CitationStyleView, PaperSearchHitView, PaperSummaryView } from "../../../api/ops.gen";
import { formatCreatorName } from "../../../ui/creators";
import { getActiveMessages } from "../../../i18n/localeState";
import { copyToClipboard } from "../../../ui/platform";
import { closeQuickPasteModal, showOpError, showToast } from "../../../shell/app";
import { createStore } from "../../../ui/store";
import { formatCitationKey, readStoredKeyFormat, writeStoredKeyFormat, type CitationKeyFormat } from "./keyFormat";

export type QuickPasteCopyMode = "key" | "bibtex" | "formatted";

export const CSL_STYLE_STORAGE_KEY = "armari.csl.style";

export const DEFAULT_CSL_STYLES: CitationStyleView[] = [
  {
    id: "apa",
    title: "APA Style 7th edition",
    category: "author-date",
    defaultLocale: "en-US",
    license: "CC-BY-SA-3.0",
  },
  {
    id: "gb-t-7714-2015",
    title: "GB/T 7714-2015 (中文)",
    category: "numeric",
    defaultLocale: "zh-CN",
    license: "CC-BY-SA-3.0",
  },
  {
    id: "ieee",
    title: "IEEE",
    category: "numeric",
    defaultLocale: "en-US",
    license: "CC-BY-SA-3.0",
  },
  {
    id: "chicago-author-date",
    title: "Chicago 18th (author-date)",
    category: "author-date",
    defaultLocale: "en-US",
    license: "CC-BY-SA-3.0",
  },
];

export function readStoredCSLStyle(): string {
  try {
    if (typeof localStorage !== "undefined") {
      const saved = localStorage.getItem(CSL_STYLE_STORAGE_KEY)?.trim();
      if (saved) return saved;
    }
  } catch {
    // Ignore storage unavailability in restricted contexts.
  }
  return "apa";
}

export function writeStoredCSLStyle(style: string): void {
  try {
    if (typeof localStorage !== "undefined") {
      localStorage.setItem(CSL_STYLE_STORAGE_KEY, style);
    }
  } catch {
    // Ignore storage unavailability in restricted contexts.
  }
}

export interface QuickPasteItem {
  paperId: string;
  citationKey: string;
  title: string;
  authors: string[];
  year?: number | null;
  venue: string;
}

export interface QuickPasteDetectedIdentifier {
  kind: "doi" | "arxiv";
  id: string;
}

export interface QuickPasteState {
  query: string;
  loading: boolean;
  error: string | null;
  items: QuickPasteItem[];
  activeIndex: number;
  detectedIdentifier: QuickPasteDetectedIdentifier | null;
  copyingMode: QuickPasteCopyMode | null;
  feedback: string | null;
  keyFormat: CitationKeyFormat;
  formatStyle: string;
  formatLocale: string;
  availableStyles: CitationStyleView[];
}

export const quickPasteStore = createStore<QuickPasteState>({
  query: "",
  loading: false,
  error: null,
  items: [],
  activeIndex: 0,
  detectedIdentifier: null,
  copyingMode: null,
  feedback: null,
  keyFormat: readStoredKeyFormat(),
  formatStyle: readStoredCSLStyle(),
  formatLocale: "",
  availableStyles: DEFAULT_CSL_STYLES,
});

let stylesLoaded = false;

export async function loadQuickPasteStyles(): Promise<void> {
  if (stylesLoaded) return;
  try {
    const res = await getOpClient().citationStyle.list({});
    if (res.styles && res.styles.length > 0) {
      stylesLoaded = true;
      quickPasteStore.update((s) => ({
        ...s,
        availableStyles: res.styles,
      }));
    }
  } catch {
    // Keep bundled fallback metadata if backend is temporarily unreachable.
  }
}

export function setQuickPasteFormatStyle(style: string): void {
  const clean = style.trim() || "apa";
  writeStoredCSLStyle(clean);
  quickPasteStore.update((s) => ({ ...s, formatStyle: clean }));
}

export function setQuickPasteKeyFormat(keyFormat: CitationKeyFormat): void {
  writeStoredKeyFormat(keyFormat);
  quickPasteStore.update((s) => ({ ...s, keyFormat }));
}

/** Makes every style list read the catalog again after a style was added or removed. */
export function setQuickPasteStyles(availableStyles: CitationStyleView[]): void {
  quickPasteStore.update((s) => ({ ...s, availableStyles }));
}

let searchSeq = 0;

const DOI_RE = /^(?:https?:\/\/(?:dx\.)?doi\.org\/|doi:\s*)?(10\.\d{4,9}\/[-._;()/:A-Za-z0-9]+)$/i;
const ARXIV_URL_RE = /^https?:\/\/arxiv\.org\/(?:abs|pdf)\/([^\s?#]+?)(?:\.pdf)?$/i;
const ARXIV_ID_RE = /^(?:arXiv:\s*)?(\d{4}\.\d{4,5}(?:v\d+)?|[a-z-]+(?:\.[A-Z]{2})?\/\d{7}(?:v\d+)?)$/i;
const SINGLE_KEY_TOKEN_RE = /^[A-Za-z0-9._:-]{2,}$/;

export function detectQuickPasteIdentifier(raw: string): QuickPasteDetectedIdentifier | null {
  const line = raw.trim();
  if (!line || line.includes("\n") || /\s/.test(line)) return null;
  const doiMatch = DOI_RE.exec(line);
  if (doiMatch?.[1]) {
    return { kind: "doi", id: doiMatch[1] };
  }
  const arxivUrl = ARXIV_URL_RE.exec(line);
  if (arxivUrl?.[1]) {
    return { kind: "arxiv", id: arxivUrl[1] };
  }
  const arxivId = ARXIV_ID_RE.exec(line);
  if (arxivId?.[1]) {
    return { kind: "arxiv", id: arxivId[1] };
  }
  return null;
}

function fromSearchHit(hit: PaperSearchHitView): QuickPasteItem {
  return {
    paperId: hit.paperId,
    citationKey: hit.citationKey ?? "",
    title: hit.title,
    authors: hit.authors ?? [],
    year: hit.year,
    venue: hit.venue ?? "",
  };
}

function fromPaperSummary(p: PaperSummaryView): QuickPasteItem {
  return {
    paperId: p.id,
    citationKey: p.citationKey ?? "",
    title: p.title,
    authors: (p.creators ?? []).map(formatCreatorName).filter(Boolean),
    year: p.year,
    venue: p.venueShort || p.venue || "",
  };
}

export function resetQuickPasteState(): void {
  searchSeq += 1;
  stylesLoaded = false; // Styles may be added in the main window while this one stays loaded.
  quickPasteStore.update((s) => ({
    ...s,
    query: "",
    loading: false,
    error: null,
    items: [],
    activeIndex: 0,
    detectedIdentifier: null,
    copyingMode: null,
    feedback: null,
    keyFormat: readStoredKeyFormat(),
    formatStyle: readStoredCSLStyle(),
  }));
}

export function setQuickPasteQuery(query: string): void {
  quickPasteStore.update((s) => ({
    ...s,
    query,
    activeIndex: 0,
    detectedIdentifier: detectQuickPasteIdentifier(query),
    feedback: null,
  }));
}

export function moveQuickPasteSelection(delta: number): void {
  quickPasteStore.update((s) => {
    const count = s.items.length + (s.detectedIdentifier ? 1 : 0);
    if (count <= 0) return s;
    const next = (s.activeIndex + delta + count) % count;
    return { ...s, activeIndex: next };
  });
}

/**
 * Searches the entire backend library via ops (`paper.search` + citationKey
 * exact lookup, or `paper.list` when query is empty / search unavailable).
 */
export async function searchQuickPaste(
  rawQuery: string,
  opts: { preserveSelection?: boolean } = {},
): Promise<void> {
  const trimmed = rawQuery.trim();
  const detected = detectQuickPasteIdentifier(rawQuery);
  const seq = ++searchSeq;
  const prevState = quickPasteStore.get();
  const prevActivePaperId = opts.preserveSelection
    ? (prevState.items[prevState.activeIndex]?.paperId ?? null)
    : null;
  const nextActiveIndex = (items: QuickPasteItem[]): number => {
    if (!prevActivePaperId) return 0;
    const idx = items.findIndex((it) => it.paperId === prevActivePaperId);
    return idx >= 0 ? idx : 0;
  };
  quickPasteStore.update((s) => ({
    ...s,
    loading: true,
    error: null,
    detectedIdentifier: detected,
  }));

  const client = getOpClient();
  try {
    if (!trimmed) {
      const listRes = await client.paper.list({
        page: { limit: 20 },
        sort: "addedDesc",
      });
      if (seq !== searchSeq) return;
      const nextItems = (listRes.data ?? []).map(fromPaperSummary);
      quickPasteStore.update((s) => ({
        ...s,
        loading: false,
        items: nextItems,
        activeIndex: nextActiveIndex(nextItems),
      }));
      return;
    }

    const strippedAt = trimmed.startsWith("@") ? trimmed.slice(1).trim() : trimmed;
    const searchQuery = detected ? detected.id : strippedAt || trimmed;
    const wantKeyLookup = !detected && SINGLE_KEY_TOKEN_RE.test(strippedAt);
    const [searchSettled, keySettled, identSettled] = await Promise.allSettled([
      client.paper.search({ query: searchQuery, page: { limit: 20 } }),
      wantKeyLookup
        ? client.paper.get({ selector: { citationKey: strippedAt } })
        : Promise.reject(new Error("skip")),
      detected
        ? client.paper.get({
            selector: detected.kind === "doi" ? { doi: detected.id } : { arxiv: detected.id },
          })
        : Promise.reject(new Error("skip")),
    ]);
    if (seq !== searchSeq) return;

    const merged: QuickPasteItem[] = [];
    const seen = new Set<string>();
    const addPaperView = (p: {
      id: string;
      citationKey?: string;
      title: string;
      creators?: Array<{ literal?: string; given?: string; family?: string }>;
      year?: number | null;
      venueShort?: string;
      venue?: string;
    }) => {
      if (seen.has(p.id)) return;
      seen.add(p.id);
      merged.push({
        paperId: p.id,
        citationKey: p.citationKey ?? "",
        title: p.title,
        authors: (p.creators ?? []).map(formatCreatorName).filter(Boolean),
        year: p.year,
        venue: p.venueShort || p.venue || "",
      });
    };

    if (identSettled.status === "fulfilled" && identSettled.value?.id) {
      addPaperView(identSettled.value);
    }
    if (keySettled.status === "fulfilled" && keySettled.value?.id) {
      addPaperView(keySettled.value);
    }

    if (searchSettled.status === "fulfilled") {
      for (const hit of searchSettled.value.data ?? []) {
        if (!seen.has(hit.paperId)) {
          seen.add(hit.paperId);
          merged.push(fromSearchHit(hit));
        }
      }
      quickPasteStore.update((s) => ({
        ...s,
        loading: false,
        items: merged,
        detectedIdentifier:
          detected && (identSettled.status === "fulfilled" && identSettled.value?.id)
            ? null
            : detected,
        activeIndex: nextActiveIndex(merged),
      }));
      return;
    }

    if (isUnavailableOpError(searchSettled.reason)) {
      const fallbackRes = await client.paper.list({
        scope: { filter: trimmed },
        page: { limit: 20 },
      });
      if (seq !== searchSeq) return;
      for (const p of fallbackRes.data ?? []) {
        if (!seen.has(p.id)) {
          seen.add(p.id);
          merged.push(fromPaperSummary(p));
        }
      }
      quickPasteStore.update((s) => ({
        ...s,
        loading: false,
        items: merged,
        detectedIdentifier:
          detected && (identSettled.status === "fulfilled" && identSettled.value?.id)
            ? null
            : detected,
        activeIndex: nextActiveIndex(merged),
      }));
      return;
    }

    if (merged.length > 0) {
      quickPasteStore.update((s) => ({
        ...s,
        loading: false,
        items: merged,
        detectedIdentifier:
          detected && (identSettled.status === "fulfilled" && identSettled.value?.id)
            ? null
            : detected,
        activeIndex: nextActiveIndex(merged),
      }));
      return;
    }

    quickPasteStore.update((s) => ({
      ...s,
      loading: false,
      error: formatOpError(searchSettled.reason),
      items: [],
    }));
  } catch (err) {
    if (seq !== searchSeq) return;
    quickPasteStore.update((s) => ({
      ...s,
      loading: false,
      error: formatOpError(err),
      items: [],
    }));
  }
}

async function copyTextAnyHost(text: string): Promise<boolean> {
  if (await copyQuickPasteTextHost(text)) {
    return true;
  }
  return copyToClipboard(text);
}

export async function copyQuickPasteItem(
  item: QuickPasteItem,
  mode: QuickPasteCopyMode,
  opts: { hideAfterCopy?: boolean; copyFn?: (text: string) => Promise<boolean> } = {},
): Promise<boolean> {
  const m = getActiveMessages();
  const client = getOpClient();
  quickPasteStore.update((s) => ({ ...s, copyingMode: mode, feedback: null }));

  try {
    let text = "";
    let toastMsg = "";

    if (mode === "key") {
      let key = item.citationKey.trim();
      if (!key) {
        const exp = await client.citation.export({ scope: { ids: [item.paperId] }, format: "csl-json" });
        const parsed = JSON.parse(exp.text || "[]") as Array<{ id?: string }>;
        key = parsed[0]?.id?.trim() ?? "";
      }
      if (!key) {
        quickPasteStore.update((s) => ({ ...s, copyingMode: null, feedback: m.quickPasteNoKey() }));
        showToast(m.quickPasteNoKey(), "warn");
        return false;
      }
      text = formatCitationKey(key, quickPasteStore.get().keyFormat);
      toastMsg = m.quickPasteCopiedKey(text);
    } else if (mode === "bibtex") {
      const exp = await client.citation.export({ scope: { ids: [item.paperId] }, format: "bibtex" });
      text = exp.text.trim();
      toastMsg = m.quickPasteCopiedBibtex();
    } else {
      const st = quickPasteStore.get();
      const fmt = await client.citation.format({
        scope: { ids: [item.paperId] },
        style: st.formatStyle || "apa",
        ...(st.formatLocale ? { locale: st.formatLocale } : {}),
        mode: "bibliography",
      });
      text = fmt.text.trim();
      toastMsg = m.quickPasteCopiedFormatted();
    }

    if (!text) {
      quickPasteStore.update((s) => ({ ...s, copyingMode: null }));
      return false;
    }

    const copied = await (opts.copyFn ? opts.copyFn(text) : copyTextAnyHost(text));
    if (!copied) {
      const errMsg = m.quickPasteCopyFailed();
      quickPasteStore.update((s) => ({ ...s, copyingMode: null, feedback: errMsg }));
      showToast(errMsg, "danger");
      return false;
    }
    quickPasteStore.update((s) => ({ ...s, copyingMode: null, feedback: toastMsg }));
    showToast(toastMsg);

    if (opts.hideAfterCopy) {
      closeQuickPasteModal();
      await hideQuickPasteHost();
    }
    return true;
  } catch (err) {
    const msg = formatOpError(err);
    quickPasteStore.update((s) => ({ ...s, copyingMode: null, feedback: msg }));
    showOpError(err, "danger");
    return false;
  }
}

export async function importIdentifierFromQuickPaste(
  ident: QuickPasteDetectedIdentifier,
  opts: { hideAfterImport?: boolean } = {},
): Promise<boolean> {
  const client = getOpClient();
  try {
    await client.import.identifier({
      identifier: ident.kind === "arxiv" ? `arXiv:${ident.id}` : ident.id,
    });
    if (opts.hideAfterImport) {
      closeQuickPasteModal();
      await hideQuickPasteHost();
    } else {
      await searchQuickPaste(quickPasteStore.get().query);
    }
    return true;
  } catch (err) {
    const msg = formatOpError(err);
    quickPasteStore.update((s) => ({ ...s, feedback: msg }));
    showOpError(err, "danger");
    return false;
  }
}

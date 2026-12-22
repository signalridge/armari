import { formatOpError, getOpClient } from "../../../api/client";
import type { CitationStyleView, Scope } from "../../../api/ops.gen";
import { getActiveMessages } from "../../../i18n/localeState";
import { copyToClipboard, triggerBlobDownload } from "../../../ui/platform";
import { showOpError, showToast } from "../../../shell/app";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import { openDialogFocus, restoreDialogFocus } from "../../../ui/dialog";
import { registerModalOverlay } from "../../../ui/overlay";
import { libraryStore } from "../../library/state";
import {
  DEFAULT_CSL_STYLES,
  readStoredCSLStyle,
  setQuickPasteFormatStyle,
  setQuickPasteStyles,
  writeStoredCSLStyle,
} from "./quickPaste";
import { createStore } from "../../../ui/store";

export type ExportDialogTab = "formatted" | "bibliography";
export type ExportScopeKind = "selected" | "currentView" | "all";
export type ExportBibFormat = "bibtex" | "biblatex" | "ris" | "csl-json";
export type ExportCSLMode = "bibliography" | "citation";

export interface ExportDialogState {
  open: boolean;
  tab: ExportDialogTab;
  scopeKind: ExportScopeKind;
  paperId: string | null;
  selectedIds: string[];
  bibFormat: ExportBibFormat;
  cslStyle: string;
  cslLocale: string;
  cslMode: ExportCSLMode;
  styles: CitationStyleView[];
  locales: string[];
  loading: boolean;
  error: string | null;
  count: number;
  text: string;
  html: string;
}

const DEFAULT_CSL_LOCALES = ["en-US", "zh-CN", "zh-TW", "de-DE", "ar"];

export const exportStore = createStore<ExportDialogState>({
  open: false,
  tab: "formatted",
  scopeKind: "selected",
  paperId: null,
  selectedIds: [],
  bibFormat: "bibtex",
  cslStyle: readStoredCSLStyle(),
  cslLocale: "",
  cslMode: "bibliography",
  styles: DEFAULT_CSL_STYLES,
  locales: DEFAULT_CSL_LOCALES,
  loading: false,
  error: null,
  count: 0,
  text: "",
  html: "",
});

let previewSeq = 0;
let catalogLoaded = false;

export function resetExportForSwitch(): void {
  previewSeq += 1;
  exportStore.update((s) => ({
    ...s,
    open: false,
    paperId: null,
    selectedIds: [],
    loading: false,
    error: null,
    count: 0,
    text: "",
    html: "",
  }));
}

registerLibraryScopedReset(resetExportForSwitch);
registerModalOverlay("cite.exportDialog", () => exportStore.get().open);

export interface ExportScopeResolution {
  scope: Scope;
  smartFilterId?: string;
  onlyDeleted?: boolean;
  empty?: boolean;
}

export function resolveExportScope(
  scopeKind: ExportScopeKind,
  paperId: string | null,
  selectedIds: string[] = [],
): ExportScopeResolution {
  if (scopeKind === "selected") {
    if (selectedIds.length > 0) {
      return { scope: { ids: selectedIds } };
    }
    if (paperId) {
      return { scope: { ids: [paperId] } };
    }
  }
  if (scopeKind === "currentView") {
    const lib = libraryStore.get();
    if (lib.query.trim()) {
      const ids = lib.searchHits.map((h) => h.paperId);
      if (ids.length === 0) {
        return { scope: { ids: [] }, empty: true };
      }
      return { scope: { ids } };
    }
    switch (lib.selection.kind) {
      case "collection":
        return { scope: { collection: { id: lib.selection.collectionId }, recursive: true } };
      case "tag": {
        const escaped = lib.selection.tagName.replaceAll("\\", "\\\\").replaceAll('"', '\\"');
        return { scope: { filter: `tag:"${escaped}"` } };
      }
      case "smartFilter":
        return { scope: { all: true }, smartFilterId: lib.selection.filterId };
      case "bucket":
        if (lib.selection.bucket === "trash") {
          return { scope: { all: true }, onlyDeleted: true };
        }
        if (lib.selection.bucket === "unread") {
          return { scope: { filter: "is:unread" } };
        }
        if (lib.selection.bucket === "needs_review") {
          return { scope: { filter: "is:needs_review" } };
        }
        return { scope: { all: true } };
    }
  }
  return { scope: { all: true } };
}

export async function loadExportStyleCatalog(): Promise<void> {
  if (catalogLoaded) return;
  try {
    const res = await getOpClient().citationStyle.list({});
    if (res.styles && res.styles.length > 0) {
      catalogLoaded = true;
      exportStore.update((s) => ({
        ...s,
        styles: res.styles,
        locales: res.locales && res.locales.length > 0 ? res.locales : s.locales,
      }));
    }
  } catch {
    // Keep bundled metadata fallback.
  }
}

async function reloadExportStyles(select: string): Promise<void> {
  catalogLoaded = false;
  await loadExportStyleCatalog();
  setQuickPasteStyles(exportStore.get().styles);
  setExportCSLStyle(select);
}

/** Adds a CSL style from a local file and selects it. */
export async function addExportStyle(path: string): Promise<void> {
  try {
    const added = await getOpClient().citationStyle.add({ path });
    await reloadExportStyles(added.id);
    showToast(getActiveMessages().exportStyleAddedToast(added.title), "ok");
  } catch (err) {
    showOpError(err, "danger");
  }
}

/** Removes a user-added CSL style; the export falls back to APA. */
export async function removeExportStyle(id: string): Promise<void> {
  try {
    await getOpClient().citationStyle.remove({ id });
    await reloadExportStyles("apa");
  } catch (err) {
    showOpError(err, "danger");
  }
}

export async function refreshExportPreview(): Promise<void> {
  const st = exportStore.get();
  if (!st.open) return;

  const seq = ++previewSeq;
  const resolved = resolveExportScope(st.scopeKind, st.paperId, st.selectedIds);
  if (resolved.empty) {
    exportStore.update((s) => ({
      ...s,
      loading: false,
      error: null,
      count: 0,
      text: "",
      html: "",
    }));
    return;
  }

  exportStore.update((s) => ({ ...s, loading: true, error: null }));

  const client = getOpClient();
  try {
    if (st.tab === "bibliography") {
      const res = await client.citation.export({
        scope: resolved.scope,
        format: st.bibFormat,
        ...(resolved.smartFilterId ? { smartFilterId: resolved.smartFilterId } : {}),
        ...(resolved.onlyDeleted ? { onlyDeleted: true } : {}),
      });
      if (seq !== previewSeq) return;
      exportStore.update((s) => ({
        ...s,
        loading: false,
        error: null,
        count: res.count,
        text: res.text,
        html: "",
      }));
    } else {
      const res = await client.citation.format({
        scope: resolved.scope,
        style: st.cslStyle || "apa",
        ...(st.cslLocale ? { locale: st.cslLocale } : {}),
        mode: st.cslMode,
        ...(resolved.smartFilterId ? { smartFilterId: resolved.smartFilterId } : {}),
        ...(resolved.onlyDeleted ? { onlyDeleted: true } : {}),
      });
      if (seq !== previewSeq) return;
      exportStore.update((s) => ({
        ...s,
        loading: false,
        error: null,
        count: res.count,
        text: res.text,
        html: res.html,
      }));
    }
  } catch (err) {
    if (seq !== previewSeq) return;
    exportStore.update((s) => ({
      ...s,
      loading: false,
      error: formatOpError(err),
      count: 0,
      text: "",
      html: "",
    }));
  }
}

export function openExportDialogState(opts: {
  tab?: ExportDialogTab;
  paperId?: string | null;
  selectedIds?: string[];
  scopeKind?: ExportScopeKind;
  bibFormat?: ExportBibFormat;
} = {}): void {
  const lib = libraryStore.get();
  const explicitSingle = opts.paperId !== undefined;
  const effectiveSelectedIds =
    opts.selectedIds !== undefined
      ? opts.selectedIds
      : !explicitSingle && lib.selectedPaperIds.length > 0
        ? [...lib.selectedPaperIds]
        : [];
  const effectivePaperId =
    opts.paperId !== undefined
      ? opts.paperId
      : effectiveSelectedIds[0] ?? lib.detailPaper?.id ?? lib.selectedPaperId ?? null;
  const hasSelection = effectiveSelectedIds.length > 0 || Boolean(effectivePaperId);
  const scopeKind: ExportScopeKind =
    opts.scopeKind ?? (hasSelection ? "selected" : "currentView");
  exportStore.update((s) => ({
    ...s,
    open: true,
    tab: opts.tab ?? s.tab,
    paperId: effectivePaperId,
    selectedIds: effectiveSelectedIds,
    scopeKind: scopeKind === "selected" && !hasSelection ? "currentView" : scopeKind,
    bibFormat: opts.bibFormat ?? s.bibFormat,
    cslStyle: readStoredCSLStyle(),
    error: null,
  }));
  void loadExportStyleCatalog();
  void refreshExportPreview();
}

export function closeExportDialogState(): void {
  previewSeq += 1;
  exportStore.update((s) => ({
    ...s,
    open: false,
    loading: false,
    error: null,
  }));
}

export function openExportDialog(opts?: {
  tab?: ExportDialogTab;
  paperId?: string | null;
  scopeKind?: ExportScopeKind;
  bibFormat?: ExportBibFormat;
}): void {
  openExportDialogState(opts);
  openDialogFocus();
}

export function closeExportDialog(): void {
  closeExportDialogState();
  restoreDialogFocus();
}

export function setExportTab(tab: ExportDialogTab): void {
  exportStore.update((s) => ({ ...s, tab }));
  void refreshExportPreview();
}

export function setExportScopeKind(scopeKind: ExportScopeKind): void {
  exportStore.update((s) => ({ ...s, scopeKind }));
  void refreshExportPreview();
}

export function setExportBibFormat(bibFormat: ExportBibFormat): void {
  exportStore.update((s) => ({ ...s, bibFormat }));
  void refreshExportPreview();
}

export function setExportCSLStyle(style: string): void {
  const clean = style.trim() || "apa";
  writeStoredCSLStyle(clean);
  setQuickPasteFormatStyle(clean);
  exportStore.update((s) => ({ ...s, cslStyle: clean }));
  void refreshExportPreview();
}

export function setExportCSLLocale(locale: string): void {
  exportStore.update((s) => ({ ...s, cslLocale: locale.trim() }));
  void refreshExportPreview();
}

export function setExportCSLMode(mode: ExportCSLMode): void {
  exportStore.update((s) => ({ ...s, cslMode: mode }));
  void refreshExportPreview();
}

export function formatBibFormatDisplayName(fmt: ExportBibFormat): string {
  switch (fmt) {
    case "bibtex":
      return "BibTeX";
    case "biblatex":
      return "BibLaTeX";
    case "ris":
      return "RIS";
    case "csl-json":
      return "CSL-JSON";
  }
}

export function exportDownloadFilename(st: ExportDialogState): string {
  if (st.tab === "bibliography") {
    switch (st.bibFormat) {
      case "bibtex":
        return "armari-references.bib";
      case "biblatex":
        return "armari-references-biblatex.bib";
      case "ris":
        return "armari-references.ris";
      case "csl-json":
        return "armari-references.csl.json";
    }
  }
  return `armari-${st.cslStyle || "apa"}.txt`;
}

export async function copyExportText(copyFn: (text: string) => Promise<boolean> = copyToClipboard): Promise<boolean> {
  const st = exportStore.get();
  if (!st.text.trim()) return false;
  const ok = await copyFn(st.text);
  const m = getActiveMessages();
  if (!ok) {
    showToast(m.quickPasteCopyFailed(), "danger");
    return false;
  }
  if (st.tab === "formatted") {
    showToast(m.quickPasteCopiedFormatted());
  } else {
    showToast(m.exportCopiedFormat(formatBibFormatDisplayName(st.bibFormat)));
  }
  return true;
}

export async function copyRichHtmlToClipboard(
  htmlStr: string,
  plainStr: string,
  fallbackCopy: (text: string) => Promise<boolean> = copyToClipboard,
): Promise<boolean> {
  if (
    typeof navigator !== "undefined" &&
    navigator.clipboard &&
    typeof navigator.clipboard.write === "function" &&
    typeof ClipboardItem !== "undefined" &&
    typeof Blob !== "undefined"
  ) {
    try {
      const item = new ClipboardItem({
        "text/html": new Blob([htmlStr], { type: "text/html" }),
        "text/plain": new Blob([plainStr || htmlStr], { type: "text/plain" }),
      });
      await navigator.clipboard.write([item]);
      return true;
    } catch {
      // Fall back to plain HTML text copy below.
    }
  }
  return fallbackCopy(htmlStr);
}

export async function copyExportHtml(
  copyFn?: (text: string) => Promise<boolean>,
): Promise<boolean> {
  const st = exportStore.get();
  if (!st.html.trim()) return false;
  const ok = copyFn
    ? await copyFn(st.html)
    : await copyRichHtmlToClipboard(st.html, st.text, copyToClipboard);
  const m = getActiveMessages();
  if (!ok) {
    showToast(m.quickPasteCopyFailed(), "danger");
    return false;
  }
  showToast(m.exportCopiedHtml());
  return true;
}

export function downloadExportOutput(): boolean {
  const st = exportStore.get();
  if (!st.text.trim()) {
    return false;
  }
  const filename = exportDownloadFilename(st);
  const mime =
    st.tab === "bibliography" && st.bibFormat === "csl-json"
      ? "application/json;charset=utf-8"
      : "text/plain;charset=utf-8";
  const blob = new Blob([st.text], { type: mime });
  if (!triggerBlobDownload(blob, filename, 1000)) {
    return false;
  }
  showToast(getActiveMessages().detailExportedToast(filename));
  return true;
}

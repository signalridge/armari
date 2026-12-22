import {
  formatOpError,
  getOpClient,
  isRevisionConflictError,
  opErrorDetail,
} from "../../../api/client";
import type {
  ExtractionBatchOut,
  ExtractionEvidenceView,
  ExtractionSchemaView,
  ExtractionSummaryView,
  ExtractionViewOut,
  JobRef,
  LocatorInput,
  LocatorView,
  Scope,
} from "../../../api/ops.gen";
import type { Locator } from "../../../api/locator";
import { focusOpenDialog } from "../../../ui/controls";
import { getActiveMessages } from "../../../i18n/localeState";
import { copyToClipboard, triggerBlobDownload } from "../../../ui/platform";
import { openReader, showToast, showOpError } from "../../../shell/app";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import { libraryStore, loadLibrary, reloadDetailIfSelected, type SidebarSelection } from "../../library/state";
import { registerModalOverlay } from "../../../ui/overlay";
import { createStore } from "../../../ui/store";

export const DEFAULT_EXTRACTION_SCHEMA_ID = "paper_card";

export type BatchScopeKind = "currentView" | "selectedPaper";

export interface BatchExtractModalState {
  open: boolean;
  scopeKind: BatchScopeKind;
  force: boolean;
  schemaId: string;
  loadingPreview: boolean;
  preview: ExtractionBatchOut | null;
  previewError: string | null;
  submitting: boolean;
}

export interface ExtractionState {
  schemas: ExtractionSchemaView[];
  schemasLoaded: boolean;
  activeSchemaId: string;
  runningPaperIds: Record<string, boolean>;
  busyPaperIds: Record<string, boolean>;
  /** Last extraction failure per paper and schema (see extractionErrorKey), shown inline on the Card tab until an extraction for that pair succeeds. */
  errorByPaperId: Record<string, string>;
  summariesByPaperId: Record<string, ExtractionSummaryView>;
  summariesLoading: boolean;
  batchModal: BatchExtractModalState;
}

const initialBatchModal = (): BatchExtractModalState => ({
  open: false,
  scopeKind: "currentView",
  force: false,
  schemaId: DEFAULT_EXTRACTION_SCHEMA_ID,
  loadingPreview: false,
  preview: null,
  previewError: null,
  submitting: false,
});

/** Key of `errorByPaperId`: failures are tracked per paper and schema. */
export function extractionErrorKey(paperId: string, schemaId: string): string {
  return `${paperId}:${schemaId || DEFAULT_EXTRACTION_SCHEMA_ID}`;
}

function withoutExtractionErrors(
  errors: Record<string, string>,
  drop: (key: string) => boolean,
): Record<string, string> {
  return Object.fromEntries(Object.entries(errors).filter(([key]) => !drop(key)));
}

export const extractionStore = createStore<ExtractionState>({
  schemas: [],
  schemasLoaded: false,
  activeSchemaId: DEFAULT_EXTRACTION_SCHEMA_ID,
  runningPaperIds: {},
  busyPaperIds: {},
  errorByPaperId: {},
  summariesByPaperId: {},
  summariesLoading: false,
  batchModal: initialBatchModal(),
});

let batchPreviewEpoch = 0;
let detailExtractionSeq = 0;
let summariesEpoch = 0;
const summaryGenById = new Map<string, number>();
const inFlightSummaryIds = new Set<string>();

function isJobRefResult(res: ExtractionViewOut | JobRef): res is JobRef {
  return typeof (res as JobRef).jobId === "string" && !("extracted" in res);
}

export function bumpDetailExtractionSeq(): void {
  detailExtractionSeq++;
}

export function resetExtractionStateForTests(): void {
  batchPreviewEpoch++;
  detailExtractionSeq++;
  summariesEpoch++;
  summaryGenById.clear();
  inFlightSummaryIds.clear();
  extractionStore.set({
    schemas: [],
    schemasLoaded: false,
    activeSchemaId: DEFAULT_EXTRACTION_SCHEMA_ID,
    runningPaperIds: {},
    busyPaperIds: {},
    errorByPaperId: {},
    summariesByPaperId: {},
    summariesLoading: false,
    batchModal: initialBatchModal(),
  });
}

export function resetExtractionForSwitch(): void {
  resetExtractionStateForTests();
}

registerLibraryScopedReset(resetExtractionForSwitch);
registerModalOverlay("card.batchModal", () => extractionStore.get().batchModal.open);

export async function regenerateCitationKey(
  paperId: string,
  expectedRevision: number,
): Promise<void> {
  try {
    await getOpClient().citation.regenerate({
      paper: { id: paperId },
      expectedRevision,
    });
    await reloadDetailIfSelected(paperId);
  } catch (err) {
    showOpError(err, "danger");
  }
}

export async function loadExtractionSchemas(): Promise<void> {
  try {
    const res = await getOpClient().extractionSchema.list({});
    extractionStore.update((s) => ({
      ...s,
      schemas: res.items ?? [],
      schemasLoaded: true,
    }));
  } catch {
    // Non-fatal; built-in paper_card remains available.
  }
}

export async function loadDetailExtraction(
  paperId: string,
  schemaId = extractionStore.get().activeSchemaId,
  opts: { reportError?: boolean } = {},
): Promise<ExtractionViewOut | null> {
  const seq = ++detailExtractionSeq;
  if (!paperId) return null;
  const effectiveSchema = schemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
  try {
    const view = await getOpClient().extraction.get({
      paper: { id: paperId },
      schemaId: effectiveSchema,
    });
    const curSchema = extractionStore.get().activeSchemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
    if (
      seq !== detailExtractionSeq ||
      libraryStore.get().selectedPaperId !== paperId ||
      curSchema !== effectiveSchema
    ) {
      return null;
    }
    if (view.extracted) {
      extractionStore.update((s) => ({
        ...s,
        errorByPaperId: withoutExtractionErrors(s.errorByPaperId, (k) => k === extractionErrorKey(paperId, effectiveSchema)),
      }));
    }
    libraryStore.update((s) => ({ ...s, detailExtraction: view }));
    return view;
  } catch (err) {
    if (opts.reportError && seq === detailExtractionSeq) {
      showOpError(err, "danger");
    }
    return null;
  }
}

export async function selectExtractionSchema(paperId: string, schemaId: string): Promise<void> {
  const nextSchema = schemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
  extractionStore.update((s) => ({ ...s, activeSchemaId: nextSchema }));
  if (!paperId) {
    detailExtractionSeq++;
    return;
  }
  await loadDetailExtraction(paperId, nextSchema, { reportError: true });
}

function summaryFromView(view: ExtractionViewOut): ExtractionSummaryView {
  const data = (view.data ?? {}) as Record<string, unknown>;
  const tldr = typeof data.tldr === "string" ? data.tldr.trim() : "";
  const paperType = typeof data.paperType === "string" ? data.paperType.trim() : "";
  let method = "";
  if (Array.isArray(data.methods) && data.methods.length > 0) {
    const names = data.methods
      .map((m) =>
        m && typeof m === "object" && typeof (m as Record<string, unknown>).name === "string"
          ? String((m as Record<string, unknown>).name).trim()
          : "",
      )
      .filter(Boolean)
      .slice(0, 2);
    method = names.join(", ");
  }
  let bestResult = "";
  if (Array.isArray(data.results) && data.results.length > 0) {
    const rows = data.results.filter(
      (r): r is Record<string, unknown> => Boolean(r && typeof r === "object"),
    );
    const isRowGrounded = (row: Record<string, unknown>): boolean => {
      const k = typeof row.k === "string" ? row.k.trim() : "";
      if (!k || !view.evidence || view.evidence.length === 0) return false;
      const itemPath = `results[k=${k}]`;
      const prefix = `${itemPath}.`;
      return view.evidence.some(
        (ev) => (ev.path === itemPath || ev.path.startsWith(prefix)) && ev.check !== "no_quote",
      );
    };
    let chosen = rows[0];
    let bestTier = -1;
    for (const r of rows) {
      const grounded = isRowGrounded(r);
      const tier =
        r.isProposed === true && grounded
          ? 3
          : grounded
            ? 2
            : r.isProposed === true
              ? 1
              : 0;
      if (tier > bestTier) {
        bestTier = tier;
        chosen = r;
        if (tier === 3) break;
      }
    }
    if (chosen) {
      const val = typeof chosen.value === "string" ? chosen.value.trim() : "";
      const unit = typeof chosen.unit === "string" ? chosen.unit.trim() : "";
      const metric = typeof chosen.metric === "string" ? chosen.metric.trim() : "";
      const dataset = typeof chosen.dataset === "string" ? chosen.dataset.trim() : "";
      const fullVal = unit && val && !val.endsWith(unit) ? `${val} ${unit}` : val;
      const head = metric ? (fullVal ? `${metric}: ${fullVal}` : metric) : fullVal;
      bestResult = dataset ? (head ? `${head} · ${dataset}` : dataset) : head;
    }
  }
  return {
    paperId: view.paperId,
    extracted: view.extracted,
    schemaId: view.schemaId,
    schemaVersion: view.schemaVersion,
    tldr: tldr || undefined,
    paperType: paperType || undefined,
    method: method || undefined,
    bestResult: bestResult || undefined,
  };
}

export async function runPaperExtraction(
  paperId: string,
  force = false,
  schemaId = extractionStore.get().activeSchemaId,
): Promise<boolean> {
  if (!paperId) return false;
  const effectiveSchema = schemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
  const seq = ++detailExtractionSeq;
  extractionStore.update((s) => ({
    ...s,
    runningPaperIds: { ...s.runningPaperIds, [paperId]: true },
    errorByPaperId: withoutExtractionErrors(s.errorByPaperId, (k) => k === extractionErrorKey(paperId, effectiveSchema)),
  }));
  try {
    const res = await getOpClient().extraction.run({
      paper: { id: paperId },
      schemaId: effectiveSchema,
      force,
    });
    if (isJobRefResult(res)) {
      const m = getActiveMessages();
      showToast(m.cardExtractRunning(), "info");
      return true;
    }
    const summary = summaryFromView(res);
    summaryGenById.set(paperId, (summaryGenById.get(paperId) ?? 0) + 1);
    extractionStore.update((s) => ({
      ...s,
      summariesByPaperId: { ...s.summariesByPaperId, [paperId]: summary },
      errorByPaperId: withoutExtractionErrors(s.errorByPaperId, (k) => k === extractionErrorKey(paperId, effectiveSchema)),
    }));
    const curSchema = extractionStore.get().activeSchemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
    if (
      seq === detailExtractionSeq &&
      libraryStore.get().selectedPaperId === paperId &&
      curSchema === effectiveSchema
    ) {
      libraryStore.update((s) => ({ ...s, detailExtraction: res }));
    }
    await reloadDetailIfSelected(paperId, { skipExtraction: true });
    return true;
  } catch (err) {
    // The skipped job surfaces as a generic "temporarily unavailable"; say what to configure instead.
    const raw = opErrorDetail(err) ?? (err instanceof Error ? err.message : "");
    const msg = /LLM provider not configured/i.test(raw)
      ? getActiveMessages().cardBatchNoLlmWarning()
      : formatOpError(err);
    extractionStore.update((s) => ({
      ...s,
      errorByPaperId: { ...s.errorByPaperId, [extractionErrorKey(paperId, effectiveSchema)]: msg },
    }));
    // The Card tab shows the failure inline (role=status); skip the toast there so it is announced once.
    const cardTabVisible = libraryStore.get().selectedPaperId === paperId;
    if (!cardTabVisible) showToast(msg, "danger");
    return false;
  } finally {
    extractionStore.update((s) => {
      const next = { ...s.runningPaperIds };
      delete next[paperId];
      return { ...s, runningPaperIds: next };
    });
  }
}

function triggerTextDownload(filename: string, content: string, mimeType: string): boolean {
  return triggerBlobDownload(new Blob([content], { type: mimeType }), filename);
}

export async function exportCard(
  paperId: string,
  format: "markdown" | "json",
  schemaId = extractionStore.get().activeSchemaId,
  fileStem?: string,
): Promise<string | null> {
  if (!paperId) return null;
  const m = getActiveMessages();
  try {
    const res = await getOpClient().extraction.export({
      paper: { id: paperId },
      schemaId: schemaId || DEFAULT_EXTRACTION_SCHEMA_ID,
      format,
    });
    const text = res.text ?? "";
    const copied = await copyToClipboard(text);
    const stem = (fileStem || paperId)
      .replace(/[^a-zA-Z0-9_-]+/g, "-")
      .replace(/^-|-$/g, "")
      .toLowerCase();
    const ext = format === "markdown" ? "md" : "json";
    const filename = `${stem || "paper-card"}-card.${ext}`;
    const mime =
      format === "markdown"
        ? "text/markdown;charset=utf-8"
        : "application/json;charset=utf-8";
    const downloaded = triggerTextDownload(filename, text, mime);
    if (copied) {
      showToast(m.filerefCopied(), "ok");
    } else if (downloaded) {
      showToast(m.cardExportDownloaded(filename), "ok");
    } else {
      showToast(m.cardExportFailed(), "danger");
    }
    return text;
  } catch (err) {
    showOpError(err, "danger");
    return null;
  }
}

export function toLocatorInput(loc?: LocatorView | null): LocatorInput | null {
  if (!loc || !loc.attachmentId) return null;
  return {
    attachmentId: loc.attachmentId,
    sha256: loc.sha256,
    page: loc.page > 0 ? loc.page : 1,
    pageLabel: loc.pageLabel,
    rects: loc.rects,
    quote: loc.quote,
  };
}

export function toReaderLocator(ev: ExtractionEvidenceView): Locator | null {
  const loc = ev.locator;
  if (!loc || !loc.attachmentId) return null;
  return {
    attachment_id: loc.attachmentId,
    sha256: loc.sha256 ?? "",
    page_index: Math.max(0, (loc.page || 1) - 1),
    page_label: loc.pageLabel,
    rects: loc.rects,
    quote: loc.quote ?? ev.quote,
  };
}

export function openEvidenceInReader(paperId: string, ev: ExtractionEvidenceView): boolean {
  const loc = ev.locator;
  if (!paperId || !loc || !loc.attachmentId) return false;
  const fullLocator = toReaderLocator(ev);
  const page = loc.page > 0 ? loc.page : 1;
  (openReader as (p: string, a?: string, pg?: number, l?: Locator | null) => void)(
    paperId,
    loc.attachmentId,
    page,
    fullLocator,
  );
  return true;
}

async function runExtractionMutation(
  paperId: string,
  schemaId: string,
  fn: () => Promise<void>,
): Promise<boolean> {
  if (!paperId) return false;
  const effectiveSchema = schemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
  extractionStore.update((s) => ({
    ...s,
    busyPaperIds: { ...s.busyPaperIds, [paperId]: true },
  }));
  try {
    await fn();
    const [, freshExt] = await Promise.all([
      reloadDetailIfSelected(paperId, { skipExtraction: true }),
      loadDetailExtraction(paperId, effectiveSchema),
    ]);
    if (freshExt && freshExt.paperId === paperId && libraryStore.get().selectedPaperId === paperId) {
      const summary = summaryFromView(freshExt);
      summaryGenById.set(paperId, (summaryGenById.get(paperId) ?? 0) + 1);
      extractionStore.update((s) => ({
        ...s,
        summariesByPaperId: { ...s.summariesByPaperId, [paperId]: summary },
      }));
    }
    return true;
  } catch (err) {
    if (isRevisionConflictError(err)) {
      await Promise.all([
        reloadDetailIfSelected(paperId, { skipExtraction: true }),
        loadDetailExtraction(paperId, effectiveSchema),
      ]);
    }
    showOpError(err, "danger");
    return false;
  } finally {
    extractionStore.update((s) => {
      const next = { ...s.busyPaperIds };
      delete next[paperId];
      return { ...s, busyPaperIds: next };
    });
  }
}

export async function confirmCardEvidence(
  paperId: string,
  expectedRevision: number,
  schemaVersion: number,
  path: string,
  locator?: LocatorView | null,
  schemaId = extractionStore.get().activeSchemaId,
): Promise<boolean> {
  const effectiveSchema = schemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
  return runExtractionMutation(paperId, effectiveSchema, async () => {
    await getOpClient().extraction.confirm({
      paper: { id: paperId },
      expectedRevision,
      schemaId: effectiveSchema,
      path,
      schemaVersion: schemaVersion > 0 ? schemaVersion : 1,
      locator: toLocatorInput(locator),
    });
  });
}

export async function setCardEdit(
  paperId: string,
  expectedRevision: number,
  schemaVersion: number,
  path: string,
  value: unknown,
  locator?: LocatorView | null,
  schemaId = extractionStore.get().activeSchemaId,
): Promise<boolean> {
  const effectiveSchema = schemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
  return runExtractionMutation(paperId, effectiveSchema, async () => {
    await getOpClient().extractionEdit.set({
      paper: { id: paperId },
      expectedRevision,
      schemaId: effectiveSchema,
      path,
      value,
      schemaVersion: schemaVersion > 0 ? schemaVersion : 1,
      locator: toLocatorInput(locator),
    });
  });
}

export async function addCardEdit(
  paperId: string,
  expectedRevision: number,
  schemaVersion: number,
  path: string,
  value: unknown,
  locator?: LocatorView | null,
  schemaId = extractionStore.get().activeSchemaId,
): Promise<boolean> {
  const effectiveSchema = schemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
  return runExtractionMutation(paperId, effectiveSchema, async () => {
    await getOpClient().extractionEdit.add({
      paper: { id: paperId },
      expectedRevision,
      schemaId: effectiveSchema,
      path,
      value,
      schemaVersion: schemaVersion > 0 ? schemaVersion : 1,
      locator: toLocatorInput(locator),
    });
  });
}

export async function removeCardEdit(
  paperId: string,
  expectedRevision: number,
  schemaVersion: number,
  path: string,
  schemaId = extractionStore.get().activeSchemaId,
  value?: unknown,
): Promise<boolean> {
  const effectiveSchema = schemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
  return runExtractionMutation(paperId, effectiveSchema, async () => {
    await getOpClient().extractionEdit.remove({
      paper: { id: paperId },
      expectedRevision,
      schemaId: effectiveSchema,
      path,
      ...(value !== undefined ? { value } : {}),
      schemaVersion: schemaVersion > 0 ? schemaVersion : 1,
    });
  });
}

export async function keepCardEdit(
  paperId: string,
  expectedRevision: number,
  currentSchemaVersion: number,
  path: string,
  schemaId = extractionStore.get().activeSchemaId,
): Promise<boolean> {
  const effectiveSchema = schemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
  return runExtractionMutation(paperId, effectiveSchema, async () => {
    await getOpClient().extractionEdit.keep({
      paper: { id: paperId },
      expectedRevision,
      schemaId: effectiveSchema,
      path,
      schemaVersion: currentSchemaVersion > 0 ? currentSchemaVersion : 1,
    });
  });
}

export async function discardCardEdit(
  paperId: string,
  expectedRevision: number,
  path: string,
  schemaId = extractionStore.get().activeSchemaId,
): Promise<boolean> {
  const effectiveSchema = schemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
  return runExtractionMutation(paperId, effectiveSchema, async () => {
    await getOpClient().extractionEdit.discard({
      paper: { id: paperId },
      expectedRevision,
      schemaId: effectiveSchema,
      path,
    });
  });
}

export async function convertKeywordsToAutoTags(
  paperId: string,
  expectedRevision: number,
  schemaId = extractionStore.get().activeSchemaId,
): Promise<boolean> {
  const m = getActiveMessages();
  const effectiveSchema = schemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
  return runExtractionMutation(paperId, effectiveSchema, async () => {
    await getOpClient().extraction.applyTags({
      selector: { id: paperId },
      expectedRevision,
      schemaId: effectiveSchema,
    });
    showToast(m.cardConvertedTags(), "ok");
    void loadLibrary(true, { preserveSelection: true });
  });
}

export async function ensureCardSummariesForPapers(
  paperIds: string[],
  schemaId = extractionStore.get().activeSchemaId,
): Promise<void> {
  const cur = extractionStore.get();
  const missing = Array.from(new Set(paperIds)).filter(
    (id) => id && !(id in cur.summariesByPaperId) && !inFlightSummaryIds.has(id),
  );
  if (missing.length === 0) return;

  const startEpoch = summariesEpoch;
  const startGen = new Map<string, number>();
  for (const id of missing) {
    inFlightSummaryIds.add(id);
    startGen.set(id, summaryGenById.get(id) ?? 0);
  }
  const effectiveSchema = schemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
  extractionStore.update((s) => ({ ...s, summariesLoading: true }));
  try {
    const nextMap: Record<string, ExtractionSummaryView> = {};
    for (let i = 0; i < missing.length; i += 200) {
      const chunk = missing.slice(i, i + 200);
      const res = await getOpClient().extraction.list({
        paperIds: chunk,
        schemaId: effectiveSchema,
      });
      const seen = new Set<string>();
      for (const item of res.items ?? []) {
        seen.add(item.paperId);
        nextMap[item.paperId] = item;
      }
      for (const id of chunk) {
        if (!seen.has(id)) {
          nextMap[id] = {
            paperId: id,
            extracted: false,
            schemaId: effectiveSchema,
          };
        }
      }
    }
    if (startEpoch !== summariesEpoch) {
      extractionStore.update((s) => ({ ...s, summariesLoading: false }));
      return;
    }
    extractionStore.update((s) => {
      const merged = { ...s.summariesByPaperId };
      for (const [id, item] of Object.entries(nextMap)) {
        if ((summaryGenById.get(id) ?? 0) === startGen.get(id)) {
          merged[id] = item;
        }
      }
      return {
        ...s,
        summariesByPaperId: merged,
        summariesLoading: false,
      };
    });
  } catch {
    extractionStore.update((s) => ({ ...s, summariesLoading: false }));
  } finally {
    for (const id of missing) {
      inFlightSummaryIds.delete(id);
    }
  }
}

export function invalidateCardSummaries(paperIds?: string[]): void {
  if (!paperIds || paperIds.length === 0) {
    summariesEpoch++;
    summaryGenById.clear();
    extractionStore.update((s) => ({ ...s, summariesByPaperId: {} }));
    return;
  }
  extractionStore.update((s) => {
    const next = { ...s.summariesByPaperId };
    for (const id of paperIds) {
      summaryGenById.set(id, (summaryGenById.get(id) ?? 0) + 1);
      delete next[id];
    }
    return { ...s, summariesByPaperId: next };
  });
}

export function buildScopeForLibrarySelection(
  sel: SidebarSelection,
  query = "",
): Scope {
  if (query.trim()) {
    return { filter: query.trim() };
  }
  switch (sel.kind) {
    case "bucket":
      if (sel.bucket === "unread") return { filter: "is:unread" };
      if (sel.bucket === "needs_review") return { filter: "is:needs_review" };
      return { all: true };
    case "collection":
      return { collection: { id: sel.collectionId }, recursive: true };
    case "tag": {
      const escaped = sel.tagName.includes(" ") ? `"${sel.tagName}"` : sel.tagName;
      return { filter: `tag:${escaped}` };
    }
    case "smartFilter":
      return { filter: sel.query };
  }
}

export function resolveActiveBatchScope(): Scope {
  const modal = extractionStore.get().batchModal;
  const lib = libraryStore.get();
  if (modal.scopeKind === "selectedPaper" && lib.selectedPaperId) {
    return { ids: [lib.selectedPaperId] };
  }
  return buildScopeForLibrarySelection(lib.selection, lib.query);
}

export function openBatchExtractDialog(
  defaultScopeKind: BatchScopeKind = "currentView",
): void {
  const lib = libraryStore.get();
  const effectiveKind: BatchScopeKind =
    defaultScopeKind === "selectedPaper" && lib.selectedPaperId
      ? "selectedPaper"
      : "currentView";
  extractionStore.update((s) => ({
    ...s,
    batchModal: {
      ...s.batchModal,
      open: true,
      scopeKind: effectiveKind,
      force: false,
      schemaId: s.activeSchemaId || DEFAULT_EXTRACTION_SCHEMA_ID,
      preview: null,
      previewError: null,
      submitting: false,
    },
  }));
  focusOpenDialog();
  void refreshBatchExtractPreview();
}

export function closeBatchExtractDialog(): void {
  if (!extractionStore.get().batchModal.open) return;
  batchPreviewEpoch++;
  extractionStore.update((s) => ({
    ...s,
    batchModal: initialBatchModal(),
  }));
}

export function setBatchExtractScopeKind(scopeKind: BatchScopeKind): void {
  extractionStore.update((s) => ({
    ...s,
    batchModal: { ...s.batchModal, scopeKind },
  }));
  void refreshBatchExtractPreview();
}

export function setBatchExtractForce(force: boolean): void {
  extractionStore.update((s) => ({
    ...s,
    batchModal: { ...s.batchModal, force },
  }));
  void refreshBatchExtractPreview();
}

export async function refreshBatchExtractPreview(): Promise<void> {
  const modal = extractionStore.get().batchModal;
  if (!modal.open) return;
  const epoch = ++batchPreviewEpoch;
  const scope = resolveActiveBatchScope();

  extractionStore.update((s) => ({
    ...s,
    batchModal: {
      ...s.batchModal,
      loadingPreview: true,
      previewError: null,
    },
  }));

  try {
    const preview = await getOpClient().extraction.batch({
      scope,
      schemaId: modal.schemaId || DEFAULT_EXTRACTION_SCHEMA_ID,
      force: modal.force,
      dryRun: true,
    });
    if (epoch !== batchPreviewEpoch) return;
    extractionStore.update((s) => ({
      ...s,
      batchModal: {
        ...s.batchModal,
        loadingPreview: false,
        preview,
        previewError: null,
      },
    }));
  } catch (err) {
    if (epoch !== batchPreviewEpoch) return;
    extractionStore.update((s) => ({
      ...s,
      batchModal: {
        ...s.batchModal,
        loadingPreview: false,
        preview: null,
        previewError: formatOpError(err),
      },
    }));
  }
}

export async function submitBatchExtract(): Promise<boolean> {
  const modal = extractionStore.get().batchModal;
  if (!modal.open || modal.submitting || modal.loadingPreview) return false;
  const preview = modal.preview;
  if (!preview || preview.eligiblePapers <= 0) return false;

  const m = getActiveMessages();
  const scope = resolveActiveBatchScope();

  extractionStore.update((s) => ({
    ...s,
    batchModal: { ...s.batchModal, submitting: true, previewError: null },
  }));

  try {
    const res = await getOpClient().extraction.batch({
      scope,
      schemaId: modal.schemaId || DEFAULT_EXTRACTION_SCHEMA_ID,
      force: modal.force,
      planToken: preview.planToken,
    });
    const batchSchema = modal.schemaId || DEFAULT_EXTRACTION_SCHEMA_ID;
    // Queued papers are being retried: drop stale failures for this schema (a reload that finds the card also clears them).
    extractionStore.update((s) => ({
      ...s,
      errorByPaperId: withoutExtractionErrors(s.errorByPaperId, (k) => k.endsWith(`:${batchSchema}`)),
    }));
    showToast(m.cardBatchQueuedToast(res.queuedCount), "ok");
    closeBatchExtractDialog();
    return true;
  } catch (err) {
    const msg = formatOpError(err);
    extractionStore.update((s) => ({
      ...s,
      batchModal: { ...s.batchModal, submitting: false, previewError: msg },
    }));
    showToast(msg, "danger");
    return false;
  }
}

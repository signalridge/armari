import { getOpClient } from "../../../api/client";
import type { AnnotationExportPDFOut, AnnotationImportPDFOut } from "../../../api/ops.gen";
import { buildSortIndex, normalizeRect, type PDFViewer } from "../engine";
import type {
  Annotation,
  AnnotationColor,
  CreateAnnotationInput,
  ExportMarkdownOptions,
  NormalizedRect,
  Note,
  SemanticAnnotationColor,
  UpdateAnnotationInput,
} from "../engine/types";
import { createStore } from "../../../ui/store";
import { registerLibraryScopedReset } from "../../../shell/libraryScope";
import {
  defaultAnnotationOpsBackend,
  type AnnotationOpsBackend,
  type AnnotationOpView,
  type NoteItemOpView,
} from "./annotationsClient";
import { semanticHighlightId } from "../../../ui/annotationColor";
import { renderAnnotationRegionPng } from "./regionCapture";

export interface SemanticHighlightSpec {
  id: SemanticAnnotationColor;
  bgVar: string;
  paperBgVar: string;
  inkVar: string;
  lineVar: string;
  lineStyle: "solid" | "dashed" | "double" | "dotted";
  glyph: string;
}

/**
 * UI v2 four semantic highlight colors with hue + L* + line-style redundant encoding
 * (`docs/design/ui-v2/tokens.css`, `docs/design/ui-v2/README.md` §4).
 */
export const SEMANTIC_HIGHLIGHTS: readonly SemanticHighlightSpec[] = [
  {
    id: "key",
    bgVar: "var(--hl-key-bg)",
    paperBgVar: "var(--paper-hl-key)",
    inkVar: "var(--hl-key-ink)",
    lineVar: "var(--hl-key-line)",
    lineStyle: "solid",
    glyph: "━",
  },
  {
    id: "method",
    bgVar: "var(--hl-method-bg)",
    paperBgVar: "var(--paper-hl-method)",
    inkVar: "var(--hl-method-ink)",
    lineVar: "var(--hl-method-line)",
    lineStyle: "dashed",
    glyph: "┅",
  },
  {
    id: "question",
    bgVar: "var(--hl-question-bg)",
    paperBgVar: "var(--paper-hl-question)",
    inkVar: "var(--hl-question-ink)",
    lineVar: "var(--hl-question-line)",
    lineStyle: "double",
    glyph: "═",
  },
  {
    id: "def",
    bgVar: "var(--hl-def-bg)",
    paperBgVar: "var(--paper-hl-def)",
    inkVar: "var(--hl-def-ink)",
    lineVar: "var(--hl-def-line)",
    lineStyle: "dotted",
    glyph: "┈",
  },
];

export function resolveSemanticHighlight(color: string | undefined): SemanticHighlightSpec {
  const id = semanticHighlightId(color);
  return SEMANTIC_HIGHLIGHTS.find((spec) => spec.id === id) ?? SEMANTIC_HIGHLIGHTS[0]!;
}

export function annotationColorVar(color: string | undefined): string {
  return resolveSemanticHighlight(color).lineVar;
}

export interface SemanticLabelMessages {
  readerSemanticKey(): string;
  readerSemanticMethod(): string;
  readerSemanticQuestion(): string;
  readerSemanticDef(): string;
}

export function semanticColorLabel(
  color: string | undefined,
  messages: SemanticLabelMessages,
): string {
  switch (resolveSemanticHighlight(color).id) {
    case "key":
      return messages.readerSemanticKey();
    case "method":
      return messages.readerSemanticMethod();
    case "question":
      return messages.readerSemanticQuestion();
    case "def":
      return messages.readerSemanticDef();
  }
}

function normalizeRects(raw: number[][] | undefined): NormalizedRect[] {
  if (!Array.isArray(raw)) return [];
  return raw
    .filter((r): r is number[] => Array.isArray(r) && r.length >= 4)
    .map((r) => normalizeRect([r[0] ?? 0, r[1] ?? 0, r[2] ?? 0, r[3] ?? 0]));
}

function normalizeColor(raw: string | undefined): AnnotationColor {
  switch (raw) {
    case "key":
    case "method":
    case "question":
    case "def":
    case "yellow":
    case "blue":
    case "green":
    case "pink":
    case "purple":
      return raw;
    default:
      return "key";
  }
}

function fromAnnotationOpView(v: AnnotationOpView): Annotation {
  const pageIndex = Math.max(0, Math.trunc(v.page - 1));
  const rects = normalizeRects(v.rects);
  return {
    id: v.id,
    attachmentId: v.attachmentId,
    type:
      v.type === "underline" || v.type === "note" || v.type === "image"
        ? v.type
        : "highlight",
    text: v.text ?? "",
    comment: v.comment ?? "",
    color: normalizeColor(v.color),
    pageIndex,
    pageLabel: v.pageLabel ?? null,
    rects,
    sortIndex: v.sortIndex || buildSortIndex(pageIndex, rects),
    revision: v.revision,
    createdAt: v.createdAt,
    updatedAt: v.updatedAt,
  };
}

function fromNoteOpView(v: NoteItemOpView): Note {
  return {
    id: v.id,
    paperId: v.paperId,
    bodyMd: v.bodyMd,
    revision: v.revision,
    createdAt: v.createdAt,
    updatedAt: v.updatedAt,
  };
}

export type NoteSaveStatus = "saved" | "saving" | "dirty" | "error";

export interface AnnotationsState {
  annotationsByAttachment: Record<string, Annotation[]>;
  notesByPaper: Record<string, Note[]>;
  exportTemplate: string;
  pendingNoteDrafts: Record<string, string>;
  noteSaveStatus: Record<string, NoteSaveStatus>;
  noteSaveError: Record<string, string>;
  pendingNewNoteDrafts: Record<string, string>;
  creatingNoteForPaper: Record<string, boolean>;
  newNoteCreateError: Record<string, string>;
  imagePreviews: Record<string, string>;
  lastError: string | null;
}

const initialState = (): AnnotationsState => ({
  annotationsByAttachment: {},
  notesByPaper: {},
  exportTemplate: "",
  pendingNoteDrafts: {},
  noteSaveStatus: {},
  noteSaveError: {},
  pendingNewNoteDrafts: {},
  creatingNoteForPaper: {},
  newNoteCreateError: {},
  imagePreviews: {},
  lastError: null,
});

export const annotationsStore = createStore<AnnotationsState>(initialState());

let backend: AnnotationOpsBackend = defaultAnnotationOpsBackend;
let annotationsScope = 0;
const noteSaveTimers = new Map<string, ReturnType<typeof setTimeout>>();
const noteInFlightSaves = new Map<string, Promise<void>>();
const noteInFlightCreates = new Map<string, Promise<Note | null>>();
const imageInFlightRenders = new Map<string, Promise<string | null>>();

export function setAnnotationOpsBackendForTests(custom: AnnotationOpsBackend | null): void {
  backend = custom ?? defaultAnnotationOpsBackend;
}

function revokePreviewObjectUrls(previews: Record<string, string>): void {
  if (typeof URL === "undefined" || typeof URL.revokeObjectURL !== "function") return;
  for (const url of Object.values(previews)) {
    if (url.startsWith("blob:")) {
      URL.revokeObjectURL(url);
    }
  }
}

export function resetAnnotationsForSwitch(): void {
  annotationsScope += 1;
  for (const t of noteSaveTimers.values()) clearTimeout(t);
  noteSaveTimers.clear();
  noteInFlightSaves.clear();
  noteInFlightCreates.clear();
  imageInFlightRenders.clear();
  revokePreviewObjectUrls(annotationsStore.get().imagePreviews);
  annotationsStore.set(initialState());
}

export function resetAnnotationsStateForTests(): void {
  resetAnnotationsForSwitch();
}

registerLibraryScopedReset(resetAnnotationsForSwitch);

export function getAnnotationsByAttachment(attachmentId: string): Annotation[] {
  const list = annotationsStore.get().annotationsByAttachment[attachmentId] ?? [];
  return [...list].sort((a, b) =>
    a.sortIndex !== b.sortIndex ? a.sortIndex.localeCompare(b.sortIndex) : a.createdAt - b.createdAt,
  );
}

export function getNotesByPaper(paperId: string): Note[] {
  const list = annotationsStore.get().notesByPaper[paperId] ?? [];
  return [...list].sort((a, b) => b.updatedAt - a.updatedAt);
}

export async function listAnnotations(attachmentId: string): Promise<Annotation[]> {
  if (!attachmentId) return [];
  const rows = await backend.listAnnotations(attachmentId);
  const items = rows.map(fromAnnotationOpView);
  annotationsStore.update((s) => ({
    ...s,
    annotationsByAttachment: {
      ...s.annotationsByAttachment,
      [attachmentId]: items,
    },
    lastError: null,
  }));
  return items;
}

export async function createAnnotation(input: CreateAnnotationInput): Promise<Annotation> {
  const rects = input.rects.map(normalizeRect);
  const sortIndex = buildSortIndex(input.pageIndex, rects);
  const createdView = await backend.createAnnotation({
    attachmentId: input.attachmentId,
    type: input.type,
    text: input.text,
    comment: input.comment,
    color: input.color ?? "key",
    page: Math.max(1, Math.trunc(input.pageIndex) + 1),
    pageLabel: input.pageLabel ?? undefined,
    rects,
    sortIndex,
  });
  const created = fromAnnotationOpView(createdView);
  annotationsStore.update((s) => {
    const prev = s.annotationsByAttachment[input.attachmentId] ?? [];
    return {
      ...s,
      annotationsByAttachment: {
        ...s.annotationsByAttachment,
        [input.attachmentId]: [...prev.filter((a) => a.id !== created.id), created],
      },
      lastError: null,
    };
  });
  return created;
}

function findAnnotationById(id: string): Annotation | null {
  const byAtt = annotationsStore.get().annotationsByAttachment;
  for (const list of Object.values(byAtt)) {
    const found = list.find((a) => a.id === id);
    if (found) return found;
  }
  return null;
}

export async function updateAnnotation(
  id: string,
  patch: UpdateAnnotationInput,
): Promise<Annotation> {
  const current = findAnnotationById(id);
  const expectedRevision = patch.expectedRevision ?? current?.revision ?? 1;
  const updatedView = await backend.updateAnnotation({
    id,
    expectedRevision,
    text: patch.text,
    comment: patch.comment,
    color: patch.color,
    rects: patch.rects?.map(normalizeRect),
  });
  const updated = fromAnnotationOpView(updatedView);
  annotationsStore.update((s) => {
    const attId = updated.attachmentId;
    const prev = s.annotationsByAttachment[attId] ?? [];
    return {
      ...s,
      annotationsByAttachment: {
        ...s.annotationsByAttachment,
        [attId]: prev.map((a) => (a.id === id ? updated : a)),
      },
      lastError: null,
    };
  });
  return updated;
}

export function setAnnotationImagePreview(annotationId: string, dataUrl: string): void {
  if (!annotationId || !dataUrl) return;
  annotationsStore.update((s) => ({
    ...s,
    imagePreviews: {
      ...s.imagePreviews,
      [annotationId]: dataUrl,
    },
  }));
}

export function ensureAnnotationImagePreview(
  ann: Annotation,
  viewer: PDFViewer | null | undefined,
  onLoaded?: () => void,
): Promise<string | null> {
  const existing = annotationsStore.get().imagePreviews[ann.id];
  if (existing) return Promise.resolve(existing);
  if (!viewer || ann.type !== "image") return Promise.resolve(null);

  const pending = imageInFlightRenders.get(ann.id);
  if (pending) return pending;

  const scope = annotationsScope;
  const job = renderAnnotationRegionPng(viewer, ann)
    .then((url) => {
      if (scope !== annotationsScope) return null;
      if (url) {
        setAnnotationImagePreview(ann.id, url);
        onLoaded?.();
      }
      return url;
    })
    .finally(() => {
      imageInFlightRenders.delete(ann.id);
    });
  imageInFlightRenders.set(ann.id, job);
  return job;
}

export async function deleteAnnotation(id: string): Promise<void> {
  await backend.deleteAnnotation(id);
  imageInFlightRenders.delete(id);
  annotationsStore.update((s) => {
    const nextMap: Record<string, Annotation[]> = {};
    for (const [attId, list] of Object.entries(s.annotationsByAttachment)) {
      nextMap[attId] = list.filter((a) => a.id !== id);
    }
    const nextPreviews = { ...s.imagePreviews };
    delete nextPreviews[id];
    return {
      ...s,
      annotationsByAttachment: nextMap,
      imagePreviews: nextPreviews,
      lastError: null,
    };
  });
}

export async function exportAnnotationsMarkdown(
  attachmentId: string,
  options?: ExportMarkdownOptions,
): Promise<string> {
  let md = await backend.exportMarkdown({
    attachmentId,
    title: options?.title,
    citationKey: options?.citationKey ?? undefined,
    template: options?.template,
  });
  if (options?.includeImages) {
    const viewer = (options.viewer as PDFViewer | null | undefined) ?? null;
    const imgAnns = getAnnotationsByAttachment(attachmentId).filter((a) => a.type === "image");
    const blocks: string[] = [];
    for (const a of imgAnns) {
      let dataUrl = annotationsStore.get().imagePreviews[a.id];
      if (!dataUrl && viewer) {
        dataUrl = (await ensureAnnotationImagePreview(a, viewer)) ?? undefined;
      }
      if (dataUrl) {
        const alt = (a.comment || `p.${a.pageIndex + 1}`).replace(/[\[\]]/g, "");
        blocks.push(`\n\n### p.${a.pageIndex + 1} — ${alt}\n\n![${alt}](${dataUrl})`);
      }
    }
    if (blocks.length > 0) {
      md = md.trimEnd() + blocks.join("") + "\n";
    }
  }
  return md;
}

export async function getExportTemplate(): Promise<string> {
  const tpl = await backend.getExportTemplate();
  annotationsStore.update((s) => ({ ...s, exportTemplate: tpl }));
  return tpl;
}

export async function setExportTemplate(template: string): Promise<string> {
  const saved = await backend.setExportTemplate(template);
  annotationsStore.update((s) => ({ ...s, exportTemplate: saved }));
  return saved;
}

export async function importPdfAnnotations(attachmentId: string): Promise<AnnotationImportPDFOut> {
  const res = await getOpClient().annotation.importPdf({ attachmentId });
  await listAnnotations(attachmentId);
  return res;
}

export async function exportPdfAnnotations(
  attachmentId: string,
  destPath: string,
  opts: { dryRun?: boolean; confirmOverwrite?: boolean; planToken?: string; author?: string } = {},
): Promise<AnnotationExportPDFOut> {
  return getOpClient().annotation.exportPdf({
    attachmentId,
    destPath,
    dryRun: opts.dryRun,
    confirmOverwrite: opts.confirmOverwrite,
    planToken: opts.planToken,
    author: opts.author,
  });
}

export async function listNotes(paperId: string): Promise<Note[]> {
  if (!paperId) return [];
  const rows = await backend.listNotes(paperId);
  const items = rows.map(fromNoteOpView);
  annotationsStore.update((s) => ({
    ...s,
    notesByPaper: {
      ...s.notesByPaper,
      [paperId]: items,
    },
  }));
  return items;
}

function findNoteById(noteId: string): Note | null {
  for (const list of Object.values(annotationsStore.get().notesByPaper)) {
    const found = list.find((n) => n.id === noteId);
    if (found) return found;
  }
  return null;
}

export async function createNote(paperId: string, bodyMd: string): Promise<Note> {
  const created = fromNoteOpView(await backend.createNote(paperId, bodyMd));
  annotationsStore.update((s) => {
    const prev = s.notesByPaper[paperId] ?? [];
    return {
      ...s,
      notesByPaper: {
        ...s.notesByPaper,
        [paperId]: [created, ...prev.filter((n) => n.id !== created.id)],
      },
    };
  });
  return created;
}

export async function saveOrCreateNewNote(paperId: string, bodyMd: string): Promise<Note | null> {
  annotationsStore.update((s) => ({
    ...s,
    pendingNewNoteDrafts: { ...s.pendingNewNoteDrafts, [paperId]: bodyMd },
    newNoteCreateError: omitKey(s.newNoteCreateError, paperId),
  }));

  const existingFlight = noteInFlightCreates.get(paperId);
  if (existingFlight) {
    return existingFlight;
  }

  const run = (async (): Promise<Note | null> => {
    annotationsStore.update((s) => ({
      ...s,
      creatingNoteForPaper: { ...s.creatingNoteForPaper, [paperId]: true },
    }));
    try {
      const initialBody = annotationsStore.get().pendingNewNoteDrafts[paperId] ?? bodyMd;
      const created = await createNote(paperId, initialBody);
      const latestDraft = annotationsStore.get().pendingNewNoteDrafts[paperId];
      annotationsStore.update((s) => ({
        ...s,
        pendingNewNoteDrafts: omitKey(s.pendingNewNoteDrafts, paperId),
        creatingNoteForPaper: omitKey(s.creatingNoteForPaper, paperId),
        newNoteCreateError: omitKey(s.newNoteCreateError, paperId),
      }));
      if (latestDraft !== undefined && latestDraft !== initialBody) {
        scheduleNoteSave(created.id, latestDraft);
      }
      return created;
    } catch (err) {
      const msg = err instanceof Error ? err.message : String(err);
      annotationsStore.update((s) => ({
        ...s,
        creatingNoteForPaper: omitKey(s.creatingNoteForPaper, paperId),
        newNoteCreateError: { ...s.newNoteCreateError, [paperId]: msg },
      }));
      return null;
    } finally {
      noteInFlightCreates.delete(paperId);
    }
  })();

  noteInFlightCreates.set(paperId, run);
  return run;
}

export async function retryNewNoteCreate(paperId: string): Promise<Note | null> {
  const draft = annotationsStore.get().pendingNewNoteDrafts[paperId];
  if (draft === undefined) return null;
  return saveOrCreateNewNote(paperId, draft);
}

export function scheduleNoteSave(noteId: string, bodyMd: string): void {
  const existingTimer = noteSaveTimers.get(noteId);
  if (existingTimer !== undefined) {
    clearTimeout(existingTimer);
  }
  annotationsStore.update((s) => ({
    ...s,
    pendingNoteDrafts: { ...s.pendingNoteDrafts, [noteId]: bodyMd },
    noteSaveStatus: { ...s.noteSaveStatus, [noteId]: "dirty" },
    noteSaveError: omitKey(s.noteSaveError, noteId),
  }));
  const timer = setTimeout(() => {
    noteSaveTimers.delete(noteId);
    void flushNoteSave(noteId);
  }, 220);
  noteSaveTimers.set(noteId, timer);
}

export async function flushNoteSave(noteId: string): Promise<void> {
  const timer = noteSaveTimers.get(noteId);
  if (timer !== undefined) {
    clearTimeout(timer);
    noteSaveTimers.delete(noteId);
  }

  const existingFlight = noteInFlightSaves.get(noteId);
  if (existingFlight) {
    await existingFlight;
    if (annotationsStore.get().pendingNoteDrafts[noteId] === undefined) {
      return;
    }
  }

  const run = (async () => {
    while (true) {
      const draft = annotationsStore.get().pendingNoteDrafts[noteId];
      if (draft === undefined) break;
      const cur = findNoteById(noteId);
      const rev = cur?.revision ?? 1;
      annotationsStore.update((s) => ({
        ...s,
        noteSaveStatus: { ...s.noteSaveStatus, [noteId]: "saving" },
        noteSaveError: omitKey(s.noteSaveError, noteId),
      }));
      try {
        const updated = fromNoteOpView(await backend.updateNote(noteId, draft, rev));
        annotationsStore.update((s) => {
          const prevList = s.notesByPaper[updated.paperId] ?? [];
          const nextNotes = prevList.map((n) => (n.id === noteId ? updated : n));
          const latestDraft = s.pendingNoteDrafts[noteId];
          const stillDirty = latestDraft !== undefined && latestDraft !== draft;
          return {
            ...s,
            notesByPaper: { ...s.notesByPaper, [updated.paperId]: nextNotes },
            pendingNoteDrafts: stillDirty
              ? s.pendingNoteDrafts
              : omitKey(s.pendingNoteDrafts, noteId),
            noteSaveStatus: {
              ...s.noteSaveStatus,
              [noteId]: stillDirty ? "dirty" : "saved",
            },
            noteSaveError: omitKey(s.noteSaveError, noteId),
          };
        });
        if (annotationsStore.get().pendingNoteDrafts[noteId] === undefined) {
          break;
        }
      } catch (err) {
        const msg = err instanceof Error ? err.message : String(err);
        annotationsStore.update((s) => ({
          ...s,
          noteSaveStatus: { ...s.noteSaveStatus, [noteId]: "error" },
          noteSaveError: { ...s.noteSaveError, [noteId]: msg },
        }));
        break;
      }
    }
  })().finally(() => {
    noteInFlightSaves.delete(noteId);
  });

  noteInFlightSaves.set(noteId, run);
  await run;
}

export async function flushAllPendingNoteSaves(): Promise<boolean> {
  if (noteInFlightCreates.size > 0) {
    await Promise.allSettled(noteInFlightCreates.values());
  }
  const stBeforeCreate = annotationsStore.get();
  const pendingCreates: Promise<Note | null>[] = [];
  for (const [paperId, body] of Object.entries(stBeforeCreate.pendingNewNoteDrafts)) {
    if (
      body.trim().length > 0 &&
      !(paperId in stBeforeCreate.newNoteCreateError) &&
      !noteInFlightCreates.has(paperId)
    ) {
      pendingCreates.push(saveOrCreateNewNote(paperId, body));
    }
  }
  if (pendingCreates.length > 0) {
    await Promise.allSettled(pendingCreates);
  }
  const ids = new Set<string>();
  for (const [noteId, timer] of noteSaveTimers.entries()) {
    clearTimeout(timer);
    noteSaveTimers.delete(noteId);
    ids.add(noteId);
  }
  for (const [noteId, status] of Object.entries(annotationsStore.get().noteSaveStatus)) {
    if (status === "dirty") {
      ids.add(noteId);
    }
  }
  for (const noteId of noteInFlightSaves.keys()) {
    ids.add(noteId);
  }
  if (ids.size > 0) {
    await Promise.allSettled(Array.from(ids, (noteId) => flushNoteSave(noteId)));
  }
  const after = annotationsStore.get();
  const hasUnsaved =
    Object.keys(after.pendingNoteDrafts).length > 0 ||
    Object.values(after.pendingNewNoteDrafts).some((body) => body.trim().length > 0) ||
    Object.values(after.noteSaveStatus).some(
      (status) => status === "error" || status === "dirty" || status === "saving",
    ) ||
    Object.keys(after.newNoteCreateError).length > 0;
  return !hasUnsaved;
}

export async function deleteNote(noteId: string): Promise<void> {
  const wasDirty = annotationsStore.get().noteSaveStatus[noteId] === "dirty";
  const timer = noteSaveTimers.get(noteId);
  if (timer !== undefined) {
    clearTimeout(timer);
    noteSaveTimers.delete(noteId);
  }
  const inFlight = noteInFlightSaves.get(noteId);
  if (inFlight) {
    await inFlight.catch(() => {});
  }
  try {
    await backend.deleteNote(noteId);
    annotationsStore.update((s) => {
      const nextNotes: Record<string, Note[]> = {};
      for (const [pid, list] of Object.entries(s.notesByPaper)) {
        nextNotes[pid] = list.filter((n) => n.id !== noteId);
      }
      return {
        ...s,
        notesByPaper: nextNotes,
        pendingNoteDrafts: omitKey(s.pendingNoteDrafts, noteId),
        noteSaveStatus: omitKey(s.noteSaveStatus, noteId),
        noteSaveError: omitKey(s.noteSaveError, noteId),
      };
    });
  } catch (err) {
    const msg = err instanceof Error ? err.message : String(err);
    if (wasDirty && annotationsStore.get().pendingNoteDrafts[noteId] !== undefined) {
      scheduleNoteSave(noteId, annotationsStore.get().pendingNoteDrafts[noteId]!);
    }
    annotationsStore.update((s) => ({
      ...s,
      lastError: msg,
      noteSaveError: { ...s.noteSaveError, [noteId]: msg },
    }));
    throw err;
  }
}

function omitKey<V>(obj: Record<string, V>, key: string): Record<string, V> {
  if (!(key in obj)) return obj;
  const copy = { ...obj };
  delete copy[key];
  return copy;
}

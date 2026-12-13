import { getOpClient } from "../../../api/client";
import type { AnnotationView, NoteItemView } from "../../../api/ops.gen";

/**
 * Alias matching Go `annotation.*` view contract (`src/api/ops.gen.ts`).
 */
export type AnnotationOpView = AnnotationView;

export type NoteItemOpView = NoteItemView;

export interface AnnotationOpsBackend {
  listAnnotations(attachmentId: string): Promise<AnnotationOpView[]>;
  createAnnotation(input: {
    attachmentId: string;
    type: string;
    text?: string;
    comment?: string;
    color?: string;
    page: number; // 1-based
    pageLabel?: string;
    rects: number[][];
    sortIndex?: string;
  }): Promise<AnnotationOpView>;
  updateAnnotation(input: {
    id: string;
    expectedRevision: number;
    text?: string | null;
    comment?: string | null;
    color?: string | null;
    page?: number | null;
    pageLabel?: string | null;
    rects?: number[][] | null;
  }): Promise<AnnotationOpView>;
  deleteAnnotation(id: string): Promise<void>;
  exportMarkdown(input: {
    attachmentId: string;
    title?: string;
    citationKey?: string;
    template?: string;
  }): Promise<string>;
  getExportTemplate(): Promise<string>;
  setExportTemplate(template: string): Promise<string>;
  listNotes(paperId: string): Promise<NoteItemOpView[]>;
  createNote(paperId: string, bodyMd: string): Promise<NoteItemOpView>;
  updateNote(id: string, bodyMd: string, expectedRevision: number): Promise<NoteItemOpView>;
  deleteNote(id: string): Promise<void>;
}

export const defaultAnnotationOpsBackend: AnnotationOpsBackend = {
  async listAnnotations(attachmentId) {
    const client = getOpClient();
    const all: AnnotationOpView[] = [];
    let cursor: string | undefined;
    for (let page = 0; page < 50; page += 1) {
      const res = await client.invoke("annotation.list", {
        attachmentId,
        paging: cursor ? { limit: 200, cursor } : { limit: 200 },
      });
      if (Array.isArray(res.data)) {
        all.push(...res.data);
      }
      if (!res.nextCursor) break;
      cursor = res.nextCursor;
    }
    return all;
  },

  createAnnotation(input) {
    return getOpClient().invoke("annotation.create", input);
  },

  updateAnnotation(input) {
    return getOpClient().invoke("annotation.update", input);
  },

  async deleteAnnotation(id) {
    await getOpClient().invoke("annotation.delete", { id });
  },

  async exportMarkdown(input) {
    const res = await getOpClient().invoke("annotation.export", input);
    return res.markdown ?? "";
  },

  async getExportTemplate() {
    const res = await getOpClient().invoke("annotation-template.get", {});
    return res.template ?? "";
  },

  async setExportTemplate(template) {
    const res = await getOpClient().invoke("annotation-template.set", { template });
    return res.template ?? template;
  },

  async listNotes(paperId) {
    const res = await getOpClient().invoke("note.list", {
      selector: { id: paperId },
    });
    return Array.isArray(res.notes) ? res.notes : [];
  },

  createNote(paperId, bodyMd) {
    return getOpClient().invoke("note.create", {
      selector: { id: paperId },
      bodyMd,
    });
  },

  updateNote(id, bodyMd, expectedRevision) {
    return getOpClient().invoke("note.update", {
      id,
      bodyMd,
      expectedRevision,
    });
  },

  async deleteNote(id) {
    await getOpClient().invoke("note.delete", { id });
  },
};

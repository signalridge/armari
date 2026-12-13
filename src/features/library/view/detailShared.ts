import { getOpClient } from "../../../api/client";
import type { AnnotationView, PaperGetOut, ReferenceView } from "../../../api/ops.gen";
import { libraryStore } from "../state/library";

interface DetailSideTabsCache {
  paperId: string | null;
  revision: number;
  annotationsLoaded: boolean;
  annotationsLoading: boolean;
  annotations: AnnotationView[];
  referencesLoaded: boolean;
  referencesLoading: boolean;
  references: ReferenceView[];
}

export const sideCache: DetailSideTabsCache = {
  paperId: null,
  revision: -1,
  annotationsLoaded: false,
  annotationsLoading: false,
  annotations: [],
  referencesLoaded: false,
  referencesLoading: false,
  references: [],
};

export function syncSideTabsCache(paper: PaperGetOut): void {
  if (sideCache.paperId !== paper.id || sideCache.revision !== paper.revision) {
    sideCache.paperId = paper.id;
    sideCache.revision = paper.revision;
    sideCache.annotationsLoaded = false;
    sideCache.annotationsLoading = false;
    sideCache.annotations = [];
    sideCache.referencesLoaded = false;
    sideCache.referencesLoading = false;
    sideCache.references = [];
  }
}

export function ensureAnnotationsLoaded(paper: PaperGetOut): void {
  syncSideTabsCache(paper);
  if (sideCache.annotationsLoaded || sideCache.annotationsLoading) return;
  sideCache.annotationsLoading = true;
  const targetId = paper.id;
  const targetRev = paper.revision;
  void (async () => {
    try {
      const client = getOpClient();
      if (typeof client.annotation?.list === "function") {
        const res = await client.annotation.list({ selector: { id: targetId }, paging: { limit: 100 } });
        if (sideCache.paperId === targetId && sideCache.revision === targetRev) {
          sideCache.annotations = Array.isArray(res?.data) ? res.data : [];
        }
      }
    } catch {
      // Keep empty fallback on local/mock errors.
    } finally {
      if (sideCache.paperId === targetId && sideCache.revision === targetRev) {
        sideCache.annotationsLoaded = true;
        sideCache.annotationsLoading = false;
        refreshDetailView();
      }
    }
  })();
}

export function ensureReferencesLoaded(paper: PaperGetOut): void {
  syncSideTabsCache(paper);
  if (sideCache.referencesLoaded || sideCache.referencesLoading) return;
  sideCache.referencesLoading = true;
  const targetId = paper.id;
  const targetRev = paper.revision;
  void (async () => {
    try {
      const client = getOpClient();
      if (typeof client.reference?.list === "function") {
        const res = await client.reference.list({ selector: { id: targetId }, page: { limit: 100 } });
        if (sideCache.paperId === targetId && sideCache.revision === targetRev) {
          sideCache.references = Array.isArray(res?.data) ? res.data : [];
        }
      }
    } catch {
      // Keep empty fallback on local/mock errors.
    } finally {
      if (sideCache.paperId === targetId && sideCache.revision === targetRev) {
        sideCache.referencesLoaded = true;
        sideCache.referencesLoading = false;
        refreshDetailView();
      }
    }
  })();
}

export function refreshDetailView(): void {
  libraryStore.update((s) => ({ ...s }));
}

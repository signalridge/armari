import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import {
  annotationsStore,
  resetAnnotationsStateForTests,
  setAnnotationOpsBackendForTests,
} from "./annotationsState";
import type { AnnotationOpsBackend, NoteItemOpView } from "./annotationsClient";
import {
  openDocument,
  refreshReaderOnPaperEvent,
  resetReaderStateForTests,
  setOpenPDFForTests,
} from "./readerState";
import { installFakeDom, flushMicrotasks } from "./dom.testkit";
import { createMockViewer } from "./readerState.testkit";

describe("reader live refresh on paper events", () => {
  let domCleanup: (() => void) | null = null;
  beforeEach(async () => {
    domCleanup = installFakeDom().cleanup;
    await resetReaderStateForTests();
    resetAnnotationsStateForTests();
  });
  afterEach(async () => {
    setOpenPDFForTests(null);
    setAnnotationOpsBackendForTests(null);
    await resetReaderStateForTests();
    resetAnnotationsStateForTests();
    domCleanup?.();
  });

  test("a paper event for the open paper re-reads its notes; other papers are ignored", async () => {
    const server: NoteItemOpView[] = [];
    let listCalls = 0;
    const backend: Partial<AnnotationOpsBackend> = {
      async listAnnotations() {
        return [];
      },
      async listNotes(paperId) {
        listCalls += 1;
        return server.filter((n) => n.paperId === paperId);
      },
    };
    setAnnotationOpsBackendForTests(backend as AnnotationOpsBackend);
    setOpenPDFForTests(async () => createMockViewer({}));
    await openDocument({ paperId: "p1", attachmentId: "att-1", title: "Doc", url: "https://mock/att-1" });
    await flushMicrotasks();
    expect(annotationsStore.get().notesByPaper["p1"] ?? []).toHaveLength(0);

    // A note arrives from the CLI.
    server.push({ id: "n1", paperId: "p1", bodyMd: "from cli", revision: 1, createdAt: 1, updatedAt: 1 });
    const before = listCalls;
    await refreshReaderOnPaperEvent(["other-paper"]);
    expect(listCalls).toBe(before);

    await refreshReaderOnPaperEvent(["p1"]);
    expect(annotationsStore.get().notesByPaper["p1"]?.map((n) => n.bodyMd)).toEqual(["from cli"]);
  });
});

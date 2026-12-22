import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { patchProperties } from "../../../testGlobals";
import { configureOpClient, resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient } from "../../../api/ops.gen";
import {
  annotationsStore,
  deleteNote,
  exportAnnotationsMarkdown,
  flushNoteSave,
  listNotes,
  resetAnnotationsStateForTests,
  resolveSemanticHighlight,
  retryNewNoteCreate,
  saveOrCreateNewNote,
  scheduleNoteSave,
  SEMANTIC_HIGHLIGHTS,
  setAnnotationOpsBackendForTests,
} from "./annotationsState";
import type { AnnotationOpsBackend, NoteItemOpView } from "./annotationsClient";
import { renderReaderToolbar } from "./ReaderToolbar";
import { renderReaderViewShell } from "./ReaderView";
import { renderReaderViewport } from "./ReaderViewport";
import {
  clearSearch,
  closeTab,
  dismissFontWarning,
  dismissLocatorBanner,
  openDocument,
  rangeStatsStore,
  readerStore,
  reportActionError,
  dismissActionError,
  resetReaderStateForTests,
  runSearch,
  setOpenPDFForTests,
  setScale,
  setPaperSurface,
} from "./readerState";
import {
  computeBoundedRasterDpr,
  MAX_PAGE_CANVAS_PIXELS,
  type PDFViewer,
} from "../engine/embedpdf";
import {
  FakeElement,
  FakeKeyboardEvent,
  flattenTemplate,
  flushMicrotasks,
  installFakeDom,
} from "./dom.testkit";
import { createMockViewer } from "./readerState.testkit";

describe("Reader state lifecycle, race guards, and UI v2 reader features", () => {
  let domCleanup: (() => void) | null = null;

  beforeEach(async () => {
    const installed = installFakeDom();
    domCleanup = installed.cleanup;
    await resetReaderStateForTests();
    resetAnnotationsStateForTests();
  });

  afterEach(async () => {
    setOpenPDFForTests(null);
    await resetReaderStateForTests();
    resetAnnotationsStateForTests();
    domCleanup?.();
    domCleanup = null;
  });
  test("K-07 & R2: slow close + rapid open keeps latest viewer alive and closes superseded opens", async () => {
    const viewers = new Map<string, PDFViewer & { isClosed: boolean }>();
    setOpenPDFForTests(async (_container, url: string) => {
      const id = url.split("/").pop() ?? url;
      if (id === "att-b") {
        await new Promise((r) => setTimeout(r, 30));
      }
      const v = createMockViewer({ closeDelayMs: id === "att-a" ? 40 : 0 });
      viewers.set(id, v);
      return v;
    });

    await openDocument({
      paperId: "p1",
      attachmentId: "att-a",
      title: "Doc A",
      url: "https://mock/att-a",
    });

    const openB = openDocument({
      paperId: "p2",
      attachmentId: "att-b",
      title: "Doc B",
      url: "https://mock/att-b",
    });
    const openC = openDocument({
      paperId: "p3",
      attachmentId: "att-c",
      title: "Doc C",
      url: "https://mock/att-c",
    });
    await Promise.all([openB, openC]);
    await flushMicrotasks();

    expect(readerStore.get().activeTabId).toBe("tab-att-c");
    expect(viewers.get("att-a")?.isClosed).toBe(true);
    expect(viewers.has("att-b") ? viewers.get("att-b")?.isClosed : true).toBe(true);
    expect(viewers.get("att-c")?.isClosed).toBe(false);

    const openC2 = openDocument({
      paperId: "p3",
      attachmentId: "att-c",
      title: "Doc C2",
      url: "https://mock/att-c",
    });
    const closingA = closeTab("tab-att-a");
    await Promise.all([closingA, openC2]);
    expect(readerStore.get().activeTabId).toBe("tab-att-c");
  });

  test("I-44 & R3: missing sha256 clears stale hash and relocates by quote instead of claiming exact", async () => {
    setOpenPDFForTests(async () => createMockViewer({ page1Text: "SCARF target phrase in shifted PDF" }));

    await openDocument({
      paperId: "p1",
      attachmentId: "att-r3",
      title: "With Hash",
      url: "https://mock/att-r3",
      sha256: "known-sha",
    });

    await openDocument({
      paperId: "p1",
      attachmentId: "att-r3",
      title: "Missing Hash",
      url: "https://mock/att-r3",
      sha256: "",
      initialLocator: {
        attachment_id: "att-r3",
        sha256: "locator-sha-should-not-match",
        page_index: 0,
        rects: [[10, 10, 50, 20]],
        quote: "SCARF target phrase",
      },
    });

    expect(readerStore.get().locatorBanner?.status).toBe("relocated");
    dismissLocatorBanner();
    expect(readerStore.get().locatorBanner).toBeNull();
  });

  test("I-38: late search results are ignored after clearSearch", async () => {
    setOpenPDFForTests(async () => createMockViewer({ searchDelayMs: 25 }));
    await openDocument({
      paperId: "p1",
      attachmentId: "att-s",
      title: "Search Doc",
      url: "https://mock/att-s",
    });

    const p = runSearch("latent");
    clearSearch(true);
    await p;

    expect(readerStore.get().searchMatches).toEqual([]);
    expect(readerStore.get().searchOpen).toBe(false);
    expect(readerStore.get().searching).toBe(false);
  });

  test("R4: computeBoundedRasterDpr clamps oversized canvas buffers to MAX_PAGE_CANVAS_PIXELS", () => {
    const dpr = computeBoundedRasterDpr(10000, 10000, 2);
    const w = Math.floor(10000 * dpr);
    const h = Math.floor(10000 * dpr);
    expect(w * h).toBeLessThanOrEqual(MAX_PAGE_CANVAS_PIXELS);
  });

  test("notes preserve drafts and errors across failed creates/saves/deletes", async () => {
    let failCreate = true;
    let failDelete = true;
    const savedNotes = new Map<string, NoteItemOpView>();

    const mockBackend: AnnotationOpsBackend = {
      async listAnnotations() {
        return [];
      },
      async createAnnotation() {
        throw new Error("unused");
      },
      async updateAnnotation() {
        throw new Error("unused");
      },
      async deleteAnnotation() {},
      async exportMarkdown() {
        return "";
      },
      async getExportTemplate() {
        return "";
      },
      async setExportTemplate(t) {
        return t;
      },
      async listNotes(paperId) {
        return [...savedNotes.values()].filter((n) => n.paperId === paperId);
      },
      async createNote(paperId, bodyMd) {
        if (failCreate) throw new Error("network unavailable");
        const note: NoteItemOpView = {
          id: "n-1",
          paperId,
          bodyMd,
          revision: 1,
          createdAt: Date.now(),
          updatedAt: Date.now(),
        };
        savedNotes.set(note.id, note);
        return note;
      },
      async updateNote(id, bodyMd) {
        const cur = savedNotes.get(id)!;
        const next: NoteItemOpView = { ...cur, bodyMd, revision: cur.revision + 1, updatedAt: Date.now() };
        savedNotes.set(id, next);
        return next;
      },
      async deleteNote(id) {
        if (failDelete) throw new Error("delete conflict");
        savedNotes.delete(id);
      },
    };
    setAnnotationOpsBackendForTests(mockBackend);

    const firstTry = await saveOrCreateNewNote("paper-notes", "Unsaved draft body");
    expect(firstTry).toBeNull();
    expect(annotationsStore.get().pendingNewNoteDrafts["paper-notes"]).toBe("Unsaved draft body");
    expect(annotationsStore.get().newNoteCreateError["paper-notes"]).toContain("network unavailable");

    failCreate = false;
    const retried = await retryNewNoteCreate("paper-notes");
    expect(retried?.bodyMd).toBe("Unsaved draft body");
    expect(annotationsStore.get().pendingNewNoteDrafts["paper-notes"]).toBeUndefined();

    scheduleNoteSave("n-1", "Dirty edit before delete fail");
    await expect(deleteNote("n-1")).rejects.toThrow("delete conflict");
    expect(annotationsStore.get().pendingNoteDrafts["n-1"]).toBe("Dirty edit before delete fail");
    expect(annotationsStore.get().noteSaveError["n-1"]).toContain("delete conflict");

    await flushNoteSave("n-1");
    expect((await listNotes("paper-notes"))[0]!.bodyMd).toBe("Dirty edit before delete fail");

    failDelete = false;
    await deleteNote("n-1");
    expect(savedNotes.size).toBe(0);
  });

  test("semantic highlight tokens map legacy colors and expose redundant line styles", () => {
    expect(SEMANTIC_HIGHLIGHTS.map((s) => `${s.id}:${s.lineStyle}`)).toEqual([
      "key:solid",
      "method:dashed",
      "question:double",
      "def:dotted",
    ]);
    expect(resolveSemanticHighlight("yellow").id).toBe("key");
    expect(resolveSemanticHighlight("green").id).toBe("method");
    expect(resolveSemanticHighlight("pink").id).toBe("question");
    expect(resolveSemanticHighlight("blue").id).toBe("def");
    expect(resolveSemanticHighlight("purple").id).toBe("def");
  });

  test("paper surface switches between white and warm-dark (dim) with persistence & renders in toolbar/shell", () => {
    expect(readerStore.get().paperSurface).toBe("white");
    setPaperSurface("dim");
    expect(readerStore.get().paperSurface).toBe("dim");
    expect(localStorage.getItem("armari.reader.paperSurface.v1")).toBe("dim");

    const shell = flattenTemplate(renderReaderViewShell({ onChanged: () => {} }));
    expect(shell.markup).toContain("data-paper=dim");

    const toolbar = flattenTemplate(
      renderReaderToolbar({ onOpenExportModal: () => {} }),
    );
    expect(toolbar.markup).toContain("data-paper-toggle=dim");
    expect(toolbar.markup).toContain("data-semantic=key");
    expect(toolbar.markup).toContain("data-line=double");
  });

  test("fallback font warning banner renders when fonts missing and dismisses cleanly", async () => {
    setOpenPDFForTests(async () =>
      createMockViewer({
        fontStatus: {
          available: false,
          missingCharsets: ["GB1", "Japan1"],
          loadedFamilies: [],
        },
      }),
    );

    await openDocument({
      paperId: "p-font",
      attachmentId: "att-font",
      title: "No Font Doc",
      url: "https://mock/att-font",
    });

    const before = flattenTemplate(renderReaderViewShell({ onChanged: () => {} }));
    expect(before.markup).toContain("GB1, Japan1");
    dismissFontWarning();
    const after = flattenTemplate(renderReaderViewShell({ onChanged: () => {} }));
    expect(after.markup).not.toContain("GB1, Japan1");
  });

  test("mount hook renderReaderView exposes armari-reader-mount and tears down cleanly on ref(undefined)", async () => {
    const mockViewer = createMockViewer();
    setOpenPDFForTests(async () => mockViewer);
    setOpClientForTests({
      paper: {
        get: async () => ({
          id: "paper-m1",
          title: "Mounted PDF",
          attachments: [
            { id: "att-m1", role: "main", contentType: "application/pdf", sha256: "abc" },
          ],
        }),
      },
    } as unknown as OpClient);

    const { renderReaderView, setMountRenderForTests } = await import("./mount");
    let paintCount = 0;
    let lastPaintedTpl: unknown = null;
    const localDom = installFakeDom();
    const fakeHost = new FakeElement("div", localDom.document);
    const fakeRoot = new FakeElement("section", localDom.document);
    let mountedRef = false;
    let mountTpl: ReturnType<typeof renderReaderView> | null = null;

    const invokeRefCallback = (tpl: unknown, targetEl: Element | undefined) => {
      const vals = flattenTemplate(tpl).values;
      for (const val of vals) {
        if (typeof val === "function") {
          (val as (el?: Element) => void)(targetEl);
        } else if (val && typeof val === "object" && "values" in val) {
          const inner = (val as { values: unknown[] }).values;
          if (typeof inner?.[0] === "function") {
            (inner[0] as (el?: Element) => void)(targetEl);
          }
        }
      }
    };

    setMountRenderForTests((tpl) => {
      paintCount += 1;
      lastPaintedTpl = tpl;
    });

    try {
      mountTpl = renderReaderView({
        paperId: "paper-m1",
        attachmentId: "att-m1",
        page: 2,
        onClose: () => {},
      });
      const flat = flattenTemplate(mountTpl);
      expect(flat.markup).toContain('class="armari-reader-mount"');

      invokeRefCallback(mountTpl, fakeHost as unknown as Element);
      mountedRef = true;
      await flushMicrotasks(24);
      expect(paintCount).toBeGreaterThanOrEqual(1);
      expect(readerStore.get().viewer).toBe(mockViewer);

      // Attach ReaderView's global keyboard listener ref manually as lit-html does on mount.
      const shellVals = flattenTemplate(lastPaintedTpl).values;
      const shortcutDirective = shellVals.find(
        (v): v is { values: [(el?: Element) => void] } =>
          Boolean(v && typeof v === "object" && "values" in v && typeof (v as { values: unknown[] }).values?.[0] === "function"),
      );
      expect(shortcutDirective).toBeTruthy();
      shortcutDirective!.values[0](fakeRoot as unknown as Element);

      const pageBefore = readerStore.get().currentPage;
      (globalThis.window as unknown as { dispatchEvent: (e: FakeKeyboardEvent) => void }).dispatchEvent(
        new FakeKeyboardEvent("keydown", { key: "ArrowRight" }),
      );
      expect(readerStore.get().currentPage).toBe(pageBefore + 1);

      // Simulate navigation away (`ref(undefined)`): must unsubscribe, clear key listener, flush, and close viewer.
      const paintsBeforeUnmount = paintCount;
      invokeRefCallback(mountTpl, undefined);
      mountedRef = false;
      await flushMicrotasks(12);

      expect(mockViewer.isClosed).toBe(true);
      expect(readerStore.get().viewer).toBeNull();
      // Subsequent store updates must not schedule more paints on unmounted host, and keydown must be inactive.
      readerStore.update((s) => ({ ...s, scale: s.scale + 0.1 }));
      await flushMicrotasks(12);
      expect(paintCount).toBe(paintsBeforeUnmount + 1); // +1 only from renderImpl(nothing, el) during teardown
      const closedPage = readerStore.get().currentPage;
      (globalThis.window as unknown as { dispatchEvent: (e: FakeKeyboardEvent) => void }).dispatchEvent(
        new FakeKeyboardEvent("keydown", { key: "ArrowRight" }),
      );
      expect(readerStore.get().currentPage).toBe(closedPage);
    } finally {
      if (mountedRef && mountTpl) {
        invokeRefCallback(mountTpl, undefined);
        await flushMicrotasks(8);
      }
      setMountRenderForTests(null);
      resetOpClient();
      localDom.cleanup();
    }
  });

  test("Race + integration: leaving during pending paper.get cancels open, and ReaderMountView mounts renderReaderView", async () => {
    let resolvePaper!: (v: unknown) => void;
    const paperPromise = new Promise((r) => {
      resolvePaper = r;
    });
    let openCalls = 0;
    const mockViewer = createMockViewer();
    setOpenPDFForTests(async () => {
      openCalls += 1;
      return mockViewer;
    });
    setOpClientForTests({
      paper: {
        get: async () => paperPromise,
      },
    } as unknown as OpClient);

    const { setMountRenderForTests } = await import("./mount");
    const { renderReaderMountView } = await import("./ReaderMountView");
    const localDom = installFakeDom();
    const fakeHost = new FakeElement("div", localDom.document);
    setMountRenderForTests(() => {});

    const mountTpl = renderReaderMountView({
      name: "reader",
      paperId: "paper-race",
      attachmentId: "att-race",
      page: 1,
    });
    const invokeRefCallback = (tpl: unknown, targetEl: Element | undefined) => {
      const vals = flattenTemplate(tpl).values;
      for (const val of vals) {
        if (typeof val === "function") {
          (val as (el?: Element) => void)(targetEl);
        } else if (val && typeof val === "object" && "values" in val) {
          const inner = (val as { values: unknown[] }).values;
          if (typeof inner?.[0] === "function") {
            (inner[0] as (el?: Element) => void)(targetEl);
          }
        }
      }
    };

    try {
      expect(flattenTemplate(mountTpl).markup).toContain('class="armari-reader-mount"');
      invokeRefCallback(mountTpl, fakeHost as unknown as Element);
      await flushMicrotasks(4);

      // Navigate away BEFORE paper.get resolves.
      invokeRefCallback(mountTpl, undefined);
      await flushMicrotasks(4);

      // Late paper.get resolution must be discarded by bumped targetResolveSeq.
      resolvePaper({
        id: "paper-race",
        title: "Late Paper",
        attachments: [{ id: "att-race", role: "main", contentType: "application/pdf", sha256: "xyz" }],
      });
      await flushMicrotasks(16);

      expect(openCalls).toBe(0);
      expect(readerStore.get().viewer).toBeNull();
    } finally {
      setMountRenderForTests(null);
      resetOpClient();
      localDom.cleanup();
    }
  });

  test("auth headers, search abort, rangeStatsStore isolation, A4 default dims, actionError, and server export", async () => {
    // HTTP op client auth headers forwarded to openPDF options.headers.
    configureOpClient({ token: "reader-secret" });
    let seenHeaders: Record<string, string> | undefined;
    const signals: Array<{ query: string; signal?: AbortSignal }> = [];
    let emitChunk: ((c: { begin: number; end: number; bytes: number; total: number; durationMs: number }) => void) | undefined;

    setOpenPDFForTests(async (_container, _url, opts) => {
      seenHeaders = opts?.headers;
      emitChunk = opts?.onChunk;
      return createMockViewer({
        searchDelayMs: 20,
        pageDims: { width: 595, height: 842 },
        onSearchStart: (q, signal) => {
          signals.push({ query: q, signal });
        },
      });
    });

    await openDocument({
      paperId: "p-a4",
      attachmentId: "att-a4",
      title: "A4 Doc",
      url: "/api/v1/attachments/att-a4/pdf",
    });
    expect(seenHeaders).toEqual({ Authorization: "Bearer reader-secret" });

    // unrendered page frame defaults to page 1 dims (595x842), not 612x792.
    setScale(1.0);
    const vp = flattenTemplate(
      renderReaderViewport({ onSelectAnnotation: () => {}, onChanged: () => {} }),
    );
    expect(vp.markup).toContain("width:595px;height:842px;");
    expect(vp.markup).not.toContain("width:612px;height:792px;");

    // range chunk callbacks update rangeStatsStore WITHOUT notifying readerStore.
    let readerStoreNotifications = 0;
    const unsub = readerStore.subscribe(() => {
      readerStoreNotifications += 1;
    });
    emitChunk?.({ begin: 0, end: 1024, bytes: 1024, total: 8192, durationMs: 2 });
    unsub();
    expect(rangeStatsStore.get().fetchedBytes).toBe(3072);
    expect(rangeStatsStore.get().requestCount).toBe(3);
    expect(readerStoreNotifications).toBe(0);

    // rapid search cancels previous AbortSignal and completes latest query.
    readerStore.update((s) => ({ ...s, searchOpen: true }));
    const firstSearch = runSearch("first");
    const secondSearch = runSearch("second");
    await Promise.all([firstSearch, secondSearch]);
    expect(signals.length).toBe(2);
    expect(signals[0]!.signal?.aborted).toBe(true);
    expect(signals[1]!.signal?.aborted).toBe(false);
    expect(readerStore.get().searchMatches[0]?.id).toBe("hit-second");

    // actionError banner displays failure & dismisses; exportAnnotationsMarkdown does not silently fall back.
    reportActionError(new Error("permission denied"));
    const withErr = flattenTemplate(renderReaderViewShell({ onChanged: () => {} }));
    expect(withErr.markup).toContain("permission denied");
    dismissActionError();
    expect(readerStore.get().actionError).toBeNull();

    setAnnotationOpsBackendForTests({
      async listAnnotations() { return []; },
      async createAnnotation() { throw new Error("unused"); },
      async updateAnnotation() { throw new Error("unused"); },
      async deleteAnnotation() {},
      async exportMarkdown() { throw new Error("export rpc failed"); },
      async getExportTemplate() { return ""; },
      async setExportTemplate(t) { return t; },
      async listNotes() { return []; },
      async createNote() { throw new Error("unused"); },
      async updateNote() { throw new Error("unused"); },
      async deleteNote() {},
    });
    await expect(exportAnnotationsMarkdown("att-a4")).rejects.toThrow("export rpc failed");
    resetOpClient();
  });

  test("flushAllPendingNoteSaves awaits debounced note updates and switch resets clear reader/annotations/imagePreviews", async () => {
    const updatedCalls: Array<{ id: string; bodyMd: string }> = [];
    let releaseUpdate!: () => void;
    setAnnotationOpsBackendForTests({
      async listAnnotations() { return []; },
      async createAnnotation() { throw new Error("unused"); },
      async updateAnnotation() { throw new Error("unused"); },
      async deleteAnnotation() {},
      async exportMarkdown() { return ""; },
      async getExportTemplate() { return ""; },
      async setExportTemplate(t) { return t; },
      async listNotes() { return []; },
      async createNote() { throw new Error("unused"); },
      async updateNote(id, bodyMd, rev) {
        await new Promise<void>((resolve) => {
          releaseUpdate = resolve;
        });
        updatedCalls.push({ id, bodyMd });
        return { id, paperId: "p-1", bodyMd, revision: rev + 1, createdAt: 1, updatedAt: 2 };
      },
      async deleteNote() {},
    });

    annotationsStore.update((s) => ({
      ...s,
      notesByPaper: { "p-1": [{ id: "n-debounced", paperId: "p-1", bodyMd: "old", revision: 1, createdAt: 1, updatedAt: 1 }] },
      imagePreviews: { "ann-img": "blob:armari-preview-1" },
    }));

    scheduleNoteSave("n-debounced", "new unsaved body");
    expect(annotationsStore.get().noteSaveStatus["n-debounced"]).toBe("dirty");

    const { flushAllPendingNoteSaves, resetAnnotationsForSwitch } = await import("./annotationsState");
    const flushPromise = flushAllPendingNoteSaves();
    await flushMicrotasks(4);
    expect(updatedCalls).toEqual([]);
    releaseUpdate();
    await flushPromise;
    expect(updatedCalls).toEqual([{ id: "n-debounced", bodyMd: "new unsaved body" }]);
    expect(annotationsStore.get().noteSaveStatus["n-debounced"]).toBe("saved");

    const revoked: string[] = [];
    const restoreUrl = patchProperties(URL, {
      revokeObjectURL: (u: string) => {
        revoked.push(u);
      },
    });
    try {
      resetAnnotationsForSwitch();
      expect(revoked).toEqual(["blob:armari-preview-1"]);
      expect(annotationsStore.get().notesByPaper).toEqual({});
      expect(annotationsStore.get().imagePreviews).toEqual({});
    } finally {
      restoreUrl();
    }

    readerStore.update((s) => ({
      ...s,
      tabs: [{ id: "tab-old", paperId: "p-old", attachmentId: "att-old", title: "Old", citationKey: null, url: "", sha256: "" }],
      activeTabId: "tab-old",
      selectedAnnotationId: "ann-old",
      editingAnnotationId: "ann-old",
      notesPanelOpen: true,
      searchOpen: true,
      searchQuery: "stale",
    }));
    const { resetReaderForSwitch } = await import("./readerState");
    const { resetReaderUiForSwitch } = await import("./ReaderView");
    resetReaderUiForSwitch();
    await resetReaderForSwitch();
    expect(readerStore.get().tabs).toEqual([]);
    expect(readerStore.get().activeTabId).toBeNull();
    expect(readerStore.get().selectedAnnotationId).toBeNull();
    expect(readerStore.get().editingAnnotationId).toBeNull();
    expect(readerStore.get().notesPanelOpen).toBe(false);
    expect(readerStore.get().searchOpen).toBe(false);
    expect(readerStore.get().searchQuery).toBe("");
  });

  test("openReaderTarget localizes missing PDF attachment error when noAttachmentMessage is omitted", async () => {
    const { setActiveCatalogLocale } = await import("../../../i18n/localeState");
    const { openReaderTarget } = await import("./readerState");
    setOpClientForTests({
      paper: {
        get: async () => ({
          id: "paper-no-att",
          title: "No Attachment",
          attachments: [],
        }),
      },
    } as unknown as OpClient);
    try {
      setActiveCatalogLocale("zh-Hans");
      await openReaderTarget({ paperId: "paper-no-att" });
      expect(readerStore.get().loadError).toBe("未找到 PDF 附件");
    } finally {
      setActiveCatalogLocale("en");
      resetOpClient();
    }
  });

  test("flushAllPendingNoteSaves returns false when failed note save or create drafts remain, and true once saved", async () => {
    let failUpdate = true;
    let failCreate = true;
    setAnnotationOpsBackendForTests({
      async listAnnotations() { return []; },
      async createAnnotation() { throw new Error("unused"); },
      async updateAnnotation() { throw new Error("unused"); },
      async deleteAnnotation() {},
      async exportMarkdown() { return ""; },
      async getExportTemplate() { return ""; },
      async setExportTemplate(t) { return t; },
      async listNotes() { return []; },
      async createNote(paperId, bodyMd) {
        if (failCreate) throw new Error("create network error");
        return { id: "n-created", paperId, bodyMd, revision: 1, createdAt: 1, updatedAt: 1 };
      },
      async updateNote(id, bodyMd, rev) {
        if (failUpdate) throw new Error("revision conflict");
        return { id, paperId: "p-1", bodyMd, revision: rev + 1, createdAt: 1, updatedAt: 2 };
      },
      async deleteNote() {},
    });

    annotationsStore.update((s) => ({
      ...s,
      notesByPaper: { "p-1": [{ id: "n-err", paperId: "p-1", bodyMd: "orig", revision: 1, createdAt: 1, updatedAt: 1 }] },
    }));

    scheduleNoteSave("n-err", "unsaved edit");
    await flushNoteSave("n-err");
    expect(annotationsStore.get().noteSaveStatus["n-err"]).toBe("error");
    expect(annotationsStore.get().pendingNoteDrafts["n-err"]).toBe("unsaved edit");

    const { flushAllPendingNoteSaves } = await import("./annotationsState");
    expect(await flushAllPendingNoteSaves()).toBe(false);
    expect(annotationsStore.get().pendingNoteDrafts["n-err"]).toBe("unsaved edit");

    // Once resolved and saved, flushAllPendingNoteSaves returns true.
    failUpdate = false;
    await flushNoteSave("n-err");
    expect(await flushAllPendingNoteSaves()).toBe(true);

    // Failed create also blocks flushAllPendingNoteSaves until resolved.
    expect(await saveOrCreateNewNote("p-2", "unsaved new note")).toBeNull();
    expect(annotationsStore.get().pendingNewNoteDrafts["p-2"]).toBe("unsaved new note");
    expect(await flushAllPendingNoteSaves()).toBe(false);
    expect(annotationsStore.get().pendingNewNoteDrafts["p-2"]).toBe("unsaved new note");

    failCreate = false;
    expect(await retryNewNoteCreate("p-2")).not.toBeNull();
    expect(await flushAllPendingNoteSaves()).toBe(true);
  });
});

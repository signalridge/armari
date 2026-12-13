import { beforeEach, describe, expect, test } from "bun:test";
import {
  annotationsStore,
  createAnnotation,
  deleteAnnotation,
  deleteNote,
  exportAnnotationsMarkdown,
  listAnnotations,
  resetAnnotationsStateForTests,
  setAnnotationOpsBackendForTests,
  updateAnnotation,
} from "../view/annotationsState";
import type {
  AnnotationOpsBackend,
  AnnotationOpView,
  NoteItemOpView,
} from "../view/annotationsClient";
import {
  buildSortIndex,
  mergeLineRects,
  normalizeRect,
  pdfRectToViewport,
  viewportRectToPdf,
} from "./coords";
import { buildCandidatePageOrder, resolveLocator, searchQuoteInPageItems } from "./locator";
import { renderSafeMarkdown } from "./markdown";
import type { PageTextItemBox } from "./types";
import type { Locator } from "../../../api/locator";

describe("§5.6 page coordinate conversions", () => {
  test("round-trips viewport <-> PDF coordinates across scales", () => {
    const pdfRect: [number, number, number, number] = [72, 410, 540, 468];
    const vpRect = pdfRectToViewport(pdfRect, 1.5);
    expect(vpRect).toEqual([108, 615, 810, 702]);
    expect(viewportRectToPdf(vpRect, 1.5)).toEqual(pdfRect);
  });

  test("rejects non-positive scale", () => {
    expect(() => viewportRectToPdf([0, 0, 10, 10], 0)).toThrow();
    expect(() => viewportRectToPdf([0, 0, 10, 10], -1)).toThrow();
  });

  test("normalizes inverted drag rects and merges line boxes", () => {
    expect(normalizeRect([300, 200, 100, 50])).toEqual([100, 50, 300, 200]);

    const merged = mergeLineRects([
      [72, 100, 120, 114],
      [123, 101, 200, 114],
      [72, 130, 160, 144],
    ]);
    expect(merged).toEqual([
      [72, 100, 200, 114],
      [72, 130, 160, 144],
    ]);
  });

  test("builds lexicographic sortIndex", () => {
    const s1 = buildSortIndex(0, [[72, 100, 200, 120]]);
    const s2 = buildSortIndex(0, [[72, 300, 200, 320]]);
    const s3 = buildSortIndex(1, [[72, 50, 200, 70]]);
    expect(s1 < s2).toBe(true);
    expect(s2 < s3).toBe(true);
  });
});

describe("§5.6 Locator resolution & quote relocation", () => {
  const pages: Record<number, PageTextItemBox[]> = {
    0: [
      { str: "Introduction", rect: [72, 100, 150, 116] },
      { str: "to contrastive learning.", rect: [154, 100, 320, 116] },
    ],
    1: [
      { str: "SCARF corrupts a random", rect: [72, 240, 260, 256] },
      { str: "subset of features.", rect: [264, 240, 410, 256] },
    ],
    2: [
      { str: "Experimental evaluation on tabular benchmarks.", rect: [72, 180, 390, 196] },
    ],
  };

  const getPageItems = async (pageIndex: number) => pages[pageIndex] ?? [];

  test("uses exact rects when sha256 matches", async () => {
    const locator: Locator = {
      attachment_id: "att1",
      sha256: "abc123",
      page_index: 1,
      rects: [[72, 240, 260, 256]],
      quote: "SCARF corrupts",
    };
    const res = await resolveLocator(locator, "abc123", 3, getPageItems);
    expect(res.status).toBe("exact");
    expect(res.pageIndex).toBe(1);
    expect(res.rects).toEqual([[72, 240, 260, 256]]);
    expect(res.warningKey).toBeNull();
  });

  test("ignores null or malformed rects entries instead of throwing", async () => {
    const locator: Locator = {
      attachment_id: "att1",
      sha256: "abc123",
      page_index: 1,
      rects: [null as never, [1, 2] as never, [260, 256, 72, 240]],
      quote: "SCARF corrupts",
    };
    const res = await resolveLocator(locator, "abc123", 3, getPageItems);
    expect(res.status).toBe("exact");
    expect(res.rects).toEqual([[72, 240, 260, 256]]);
  });

  test("relocates by quote on adjacent page when sha256 mismatches", async () => {
    const locator: Locator = {
      attachment_id: "att1",
      sha256: "oldhash",
      page_index: 0,
      rects: [[72, 100, 200, 120]],
      quote: "SCARF corrupts a random subset",
    };
    const res = await resolveLocator(locator, "newhash", 3, getPageItems);
    expect(res.status).toBe("relocated");
    expect(res.pageIndex).toBe(1);
    expect(res.rects.length).toBeGreaterThan(0);
    expect(res.warningKey).toBe("reader.locatorRelocated");
  });

  test("falls back to pageIndex with warning when sha256 mismatches and quote is not found", async () => {
    const locator: Locator = {
      attachment_id: "att1",
      sha256: "oldhash",
      page_index: 2,
      rects: [[72, 180, 300, 200]],
      quote: "text that no longer exists anywhere",
    };
    const res = await resolveLocator(locator, "newhash", 3, getPageItems);
    expect(res.status).toBe("fallback");
    expect(res.pageIndex).toBe(2);
    expect(res.warningKey).toBe("reader.locatorMoved");
  });

  test("candidate page order radiates outwards within bounds", () => {
    expect(buildCandidatePageOrder(2, 5)).toEqual([2, 1, 3, 0, 4]);
    expect(buildCandidatePageOrder(0, 3)).toEqual([0, 1, 2]);
  });

  test("searchQuoteInPageItems handles whitespace differences", () => {
    const rects = searchQuoteInPageItems("SCARF corrupts   a\nrandom", pages[1]!);
    expect(rects.length).toBeGreaterThan(0);
  });

  test("searchQuoteInPageItems matches a rejoined word across a pdf.js line-end hyphen", () => {
    const items: PageTextItemBox[] = [
      { str: "attention for sequence transduc-", rect: [72, 100, 300, 114] },
      { str: "tion models and position-", rect: [72, 116, 300, 130] },
      { str: "wise layers", rect: [72, 132, 200, 146] },
    ];
    expect(searchQuoteInPageItems("for sequence transduction models", items).length).toBeGreaterThan(0);
    expect(searchQuoteInPageItems("models and position-wise layers", items).length).toBeGreaterThan(0);
    expect(searchQuoteInPageItems("models and positionwise layers", items).length).toBeGreaterThan(0);
    expect(searchQuoteInPageItems("unrelated sentence entirely", items)).toEqual([]);
  });
});

describe("Safe Markdown rendering", () => {
  test("renderSafeMarkdown neutralizes XSS and blocks remote images", () => {
    const out = renderSafeMarkdown(
      "# Title\n\n<script>alert(1)</script>\n\n[bad](javascript:alert(1)) ![ext](https://evil.test/x.png) [good](https://example.org)",
    );
    expect(out).not.toContain("<script>");
    expect(out).not.toContain("href=\"javascript:");
    expect(out).not.toContain("<img");
    expect(out).toContain('href="https://example.org"');
    expect(out).toContain("&lt;script&gt;alert(1)&lt;/script&gt;");
  });

  test("renderSafeMarkdown keeps inline code and emphasis out of link hrefs and adds target=_blank to external links", () => {
    const ext = renderSafeMarkdown("[ext](https://example.org)");
    expect(ext).toContain('href="https://example.org"');
    expect(ext).toContain('target="_blank"');
    expect(ext).toContain('rel="noopener noreferrer"');

    const internal = renderSafeMarkdown("[app](armari://paper/1)");
    expect(internal).toContain('href="armari://paper/1"');
    expect(internal).not.toContain('target="_blank"');

    const codeInUrl = renderSafeMarkdown("[x](https://a`b`)");
    expect(codeInUrl).not.toContain("<a ");
    expect(codeInUrl).toContain('<code class="armari-md-code">b</code>');

    const starInUrl = renderSafeMarkdown("[x](https://example.org/*a*)");
    expect(starInUrl).toContain('href="https://example.org/*a*"');
    expect(starInUrl).not.toContain("<em>");

    const codeInLinkText = renderSafeMarkdown("[`foo`](https://example.org)");
    expect(codeInLinkText).toContain('<a href="https://example.org" target="_blank" rel="noopener noreferrer" class="armari-md-link"><code class="armari-md-code">foo</code></a>');

    const linkInCode = renderSafeMarkdown("`[x](https://example.org)`");
    expect(linkInCode).toBe('<p><code class="armari-md-code">[x](https://example.org)</code></p>');
  });
});

describe("Annotations store op client & expectedRevision CRUD", () => {
  beforeEach(() => {
    resetAnnotationsStateForTests();
  });

  test("creates, updates, lists, exports, and deletes annotations and notes", async () => {
    const anns = new Map<string, AnnotationOpView>();
    const notes = new Map<string, NoteItemOpView>();
    let seq = 1;

    const mockBackend: AnnotationOpsBackend = {
      async listAnnotations(attachmentId: string) {
        return [...anns.values()].filter((a) => a.attachmentId === attachmentId);
      },
      async createAnnotation(input) {
        const id = `ann-${seq++}`;
        const item: AnnotationOpView = {
          id,
          paperId: "paper-1",
          attachmentId: input.attachmentId,
          type: input.type,
          text: input.text,
          comment: input.comment,
          color: input.color ?? "key",
          page: input.page,
          pageLabel: input.pageLabel,
          sortIndex: input.sortIndex ?? "00000|000000",
          rects: input.rects,
          locator: {
            attachmentId: input.attachmentId,
            sha256: "",
            page: input.page,
          },
          revision: 1,
          createdAt: Date.now(),
          updatedAt: Date.now(),
        };
        anns.set(id, item);
        return item;
      },
      async updateAnnotation(input) {
        const cur = anns.get(input.id)!;
        expect(input.expectedRevision).toBe(cur.revision);
        const next: AnnotationOpView = {
          ...cur,
          comment: input.comment ?? cur.comment,
          color: input.color ?? cur.color,
          revision: cur.revision + 1,
          updatedAt: Date.now(),
        };
        anns.set(input.id, next);
        return next;
      },
      async deleteAnnotation(id: string) {
        anns.delete(id);
      },
      async exportMarkdown() {
        return "exported";
      },
      async getExportTemplate() {
        return "";
      },
      async setExportTemplate(t: string) {
        return t;
      },
      async listNotes(paperId: string) {
        return [...notes.values()].filter((n) => n.paperId === paperId);
      },
      async createNote(paperId: string, bodyMd: string) {
        const id = `note-${seq++}`;
        const item: NoteItemOpView = {
          id,
          paperId,
          bodyMd,
          revision: 1,
          createdAt: Date.now(),
          updatedAt: Date.now(),
        };
        notes.set(id, item);
        return item;
      },
      async updateNote(id: string, bodyMd: string, expectedRevision: number) {
        const cur = notes.get(id)!;
        expect(expectedRevision).toBe(cur.revision);
        const next: NoteItemOpView = {
          ...cur,
          bodyMd,
          revision: cur.revision + 1,
          updatedAt: Date.now(),
        };
        notes.set(id, next);
        return next;
      },
      async deleteNote(id: string) {
        notes.delete(id);
      },
    };
    setAnnotationOpsBackendForTests(mockBackend);

    const created = await createAnnotation({
      attachmentId: "att-1",
      type: "highlight",
      text: "Contrastive objective",
      color: "key",
      pageIndex: 0,
      rects: [[72, 100, 220, 118]],
    });
    expect(created.id).toBeTruthy();

    await updateAnnotation(created.id, { comment: "Key claim", color: "method" });
    const loaded = await listAnnotations("att-1");
    expect(loaded[0]!.comment).toBe("Key claim");
    expect(loaded[0]!.color).toBe("method");
    expect(loaded[0]!.revision).toBe(2);

    const md = await exportAnnotationsMarkdown("att-1");
    expect(md).toBe("exported");

    await deleteAnnotation(created.id);
    expect(annotationsStore.get().annotationsByAttachment["att-1"]).toEqual([]);

    const note = await mockBackend.createNote("paper-1", "# Note");
    notes.set(note.id, note);
    annotationsStore.update((s) => ({
      ...s,
      notesByPaper: { "paper-1": [note] },
    }));
    await deleteNote(note.id);
    expect(notes.size).toBe(0);
  });
});

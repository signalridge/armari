import { goToPage, setScale } from "./readerState";
import type { PDFViewer, SearchDocumentOptions } from "../engine/embedpdf";
import { FakeElement, type FakeDocument } from "./dom.testkit";

export function createMockViewer(opts?: {
  closeDelayMs?: number;
  searchDelayMs?: number;
  page1Text?: string;
  pageDims?: { width: number; height: number };
  fontStatus?: {
    available: boolean;
    missingCharsets: string[];
    loadedFamilies: string[];
  };
  onSearchStart?: (query: string, signal?: AbortSignal) => void;
}): PDFViewer & { isClosed: boolean } {
  let closed = false;
  return {
    numPages: 3,
    currentPage: 1,
    scale: 1,
    totalBytes: 8192,
    fetchedBytes: 2048,
    rangeRequestCount: 2,
    fontStatus: opts?.fontStatus ?? {
      available: true,
      missingCharsets: [],
      loadedFamilies: ["PingFang SC"],
    },
    async getOutline() {
      return [];
    },
    async getPageLabels() {
      return ["i", "1", "2"];
    },
    async getPageDimensions() {
      return opts?.pageDims ?? { width: 612, height: 792 };
    },
    async getPageTextData(pageIndex: number) {
      return {
        pageIndex,
        fullText: opts?.page1Text ?? "Contrastive learning on tabular data",
        items: [
          {
            str: opts?.page1Text ?? "Contrastive learning on tabular data",
            rect: [72, 100, 320, 120],
          },
        ],
      };
    },
    async renderPageInto(pageNum, canvas, _textLayer, scale) {
      canvas.width = Math.round(612 * scale);
      canvas.height = Math.round(792 * scale);
      return { page: pageNum, widthPoints: 612, heightPoints: 792, scale, durationMs: 1 };
    },
    async renderTextLayerInto() {
      return;
    },
    async renderThumbnail(_pageNum, canvas) {
      canvas.width = 150;
      canvas.height = 194;
    },
    async goToPage() {},
    async setScale() {},
    async searchDocument(query: string, _caseSensitive?: boolean, searchOpts?: SearchDocumentOptions) {
      opts?.onSearchStart?.(query, searchOpts?.signal);
      if (opts?.searchDelayMs) {
        await new Promise((r) => setTimeout(r, opts.searchDelayMs));
      }
      if (searchOpts?.signal?.aborted) {
        throw new DOMException("Aborted", "AbortError");
      }
      const hits = [
        {
          id: `hit-${query}`,
          pageIndex: 0,
          rects: [[72, 100, 180, 118] as [number, number, number, number]],
          excerpt: `...${query}...`,
        },
      ];
      searchOpts?.onProgress?.(hits, 1, 3);
      return hits;
    },
    async close() {
      if (opts?.closeDelayMs) {
        await new Promise((r) => setTimeout(r, opts.closeDelayMs));
      }
      closed = true;
    },
    get isClosed() {
      return closed;
    },
  };
}

/** Fake viewport element tree (3 page frames) recording which page scrollIntoView targeted. */
export function createNavHarness(doc: FakeDocument, scrolledPages: number[], pageCount = 3) {
  class MockNavEl extends FakeElement {
    isConnected = true;
    clientWidth = 900;
    width = 0;
    height = 0;
    get dataset(): Record<string, string> {
      return { page: this.getAttribute("data-page") ?? "" };
    }
    scrollIntoView() {
      const p = Number(this.getAttribute("data-page") ?? "0");
      if (p > 0) scrolledPages.push(p);
    }
    querySelectorAll(selector: string): MockNavEl[] {
      const out: MockNavEl[] = [];
      const walk = (node: FakeElement) => {
        for (const ch of node.childNodes) {
          if (ch instanceof MockNavEl) {
            if (selector === ".reader-page-frame[data-page]" && ch.getAttribute("data-page")) {
              out.push(ch);
            }
            walk(ch);
          }
        }
      };
      walk(this);
      return out;
    }
    querySelector(selector: string): MockNavEl | null {
      const mPage = /^\.reader-page-frame\[data-page="(\d+)"\]$/.exec(selector);
      const walk = (node: FakeElement): MockNavEl | null => {
        for (const ch of node.childNodes) {
          if (ch instanceof MockNavEl) {
            if (mPage && ch.getAttribute("data-page") === mPage[1]) {
              return ch;
            }
            if (selector === "canvas.reader-page-canvas" && ch.tagName === "CANVAS") {
              return ch;
            }
            const nested = walk(ch);
            if (nested) return nested;
          }
        }
        return null;
      };
      return walk(this);
    }
  }

  const fakeViewport = new MockNavEl("main", doc);
  for (let p = 1; p <= pageCount; p += 1) {
    const frame = new MockNavEl("div", doc);
    frame.setAttribute("class", "reader-page-frame");
    frame.setAttribute("data-page", String(p));
    const canvas = new MockNavEl("canvas", doc);
    canvas.setAttribute("class", "reader-page-canvas");
    frame.appendChild(canvas);
    fakeViewport.appendChild(frame);
  }
  return { fakeViewport };
}

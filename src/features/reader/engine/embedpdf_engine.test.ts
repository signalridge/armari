import { describe, expect, test } from "bun:test";
import fs from "node:fs";
import path from "node:path";
import { deflateSync } from "node:zlib";
import {
  EmbedPDFSession,
  MAX_WORKER_CACHED_BYTES,
  type FontFetcher,
  type RangeFetcher,
} from "./embedpdf-core";
import { openEmbedPDF } from "./embedpdf";
import type { FontManifest } from "./types";
import { getEmbedPDFWasmUrl, resolveOwnOriginURL } from "./worker";
import { patchProperties } from "../../../testGlobals";

const WASM_PATH = path.resolve(
  import.meta.dir,
  "../../../../node_modules/@embedpdf/pdfium/dist/pdfium.wasm",
);

function buildRawPdf(objects: string[], rootObj = 1): Uint8Array {
  let pdf = "%PDF-1.4\n";
  const offsets: number[] = [0];
  for (const obj of objects) {
    offsets.push(pdf.length);
    pdf += obj;
  }
  const xrefPos = pdf.length;
  pdf += `xref\n0 ${objects.length + 1}\n0000000000 65535 f \n`;
  for (let i = 1; i < offsets.length; i += 1) {
    pdf += `${String(offsets[i]).padStart(10, "0")} 00000 n \n`;
  }
  pdf += `trailer\n<< /Size ${objects.length + 1} /Root ${rootObj} 0 R >>\nstartxref\n${xrefPos}\n%%EOF\n`;
  return new TextEncoder().encode(pdf);
}

function toUtf16BeHex(text: string): string {
  let hex = "";
  for (let i = 0; i < text.length; i += 1) {
    hex += text.charCodeAt(i).toString(16).padStart(4, "0").toUpperCase();
  }
  return hex;
}

/** Generates a minimal valid PDF with non-embedded CIDFont (requires system fallbackFonts). */
function makeNonEmbeddedCJKPdf(params: {
  text: string;
  baseFont: string;
  cmap: string;
  registry: string;
  ordering: string;
  supplement: number;
}): Uint8Array {
  const hex = toUtf16BeHex(params.text);
  const stream = `BT /F1 24 Tf 30 120 Td <${hex}> Tj ET\n`;
  return buildRawPdf([
    "1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
    "2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
    "3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 320 200] /Resources << /Font << /F1 4 0 R >> >> /Contents 7 0 R >>\nendobj\n",
    `4 0 obj\n<< /Type /Font /Subtype /Type0 /BaseFont /${params.baseFont} /Encoding /${params.cmap} /DescendantFonts [5 0 R] >>\nendobj\n`,
    `5 0 obj\n<< /Type /Font /Subtype /CIDFontType2 /BaseFont /${params.baseFont} /CIDSystemInfo << /Registry (${params.registry}) /Ordering (${params.ordering}) /Supplement ${params.supplement} >> /FontDescriptor 6 0 R /DW 1000 >>\nendobj\n`,
    `6 0 obj\n<< /Type /FontDescriptor /FontName /${params.baseFont} /Flags 4 /FontBBox [-100 -200 1000 900] /ItalicAngle 0 /Ascent 850 /Descent -150 /CapHeight 700 /StemV 80 >>\nendobj\n`,
    `7 0 obj\n<< /Length ${stream.length} >>\nstream\n${stream}endstream\nendobj\n`,
  ]);
}

function makeRichFeaturePdf(): Uint8Array {
  // 2-page PDF with rotated CropBox on page 2, outline bookmarks, and page labels.
  const stream1 = "BT /F1 18 Tf 72 700 Td (Alpha Beta Gamma) Tj 0 -30 Td (Second Line Armari) Tj ET\n";
  const stream2 = "BT /F1 18 Tf 120 600 Td (Rotated CropBox Target) Tj ET\n";
  return buildRawPdf([
    "1 0 obj\n<< /Type /Catalog /Pages 2 0 R /Outlines 8 0 R /PageLabels << /Nums [0 << /S /r >> 1 << /S /D /St 10 >>] >> >>\nendobj\n",
    "2 0 obj\n<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>\nendobj\n",
    "3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 7 0 R >> >> /Contents 5 0 R >>\nendobj\n",
    "4 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /CropBox [80 100 500 700] /Rotate 90 /Resources << /Font << /F1 7 0 R >> >> /Contents 6 0 R >>\nendobj\n",
    `5 0 obj\n<< /Length ${stream1.length} >>\nstream\n${stream1}endstream\nendobj\n`,
    `6 0 obj\n<< /Length ${stream2.length} >>\nstream\n${stream2}endstream\nendobj\n`,
    "7 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
    "8 0 obj\n<< /Type /Outlines /First 9 0 R /Last 10 0 R /Count 2 >>\nendobj\n",
    "9 0 obj\n<< /Title (Introduction) /Parent 8 0 R /Next 10 0 R /Dest [3 0 R /Fit] >>\nendobj\n",
    "10 0 obj\n<< /Title (Rotated Appendix) /Parent 8 0 R /Prev 9 0 R /Dest [4 0 R /Fit] >>\nendobj\n",
  ]);
}

function countNonWhitePixels(rgba: Uint8ClampedArray): number {
  let count = 0;
  for (let i = 0; i < rgba.length; i += 4) {
    if ((rgba[i] ?? 255) < 250 || (rgba[i + 1] ?? 255) < 250 || (rgba[i + 2] ?? 255) < 250) {
      count += 1;
    }
  }
  return count;
}

describe("EmbedPDF WASM engine", () => {
  test("resolves explicit own-origin wasmUrl without CDN", () => {
    const wasm = getEmbedPDFWasmUrl();
    expect(wasm).toBeTruthy();
    expect(wasm).not.toMatch(/cdn\.|jsdelivr|unpkg/i);

    const restoreLocation = patchProperties(globalThis, {
      location: { origin: "mygo://localhost", href: "mygo://localhost/" },
    });
    try {
      expect(resolveOwnOriginURL("/assets/pdfium.wasm")).toBe("mygo://localhost/assets/pdfium.wasm");
    } finally {
      restoreLocation();
    }
  });

  test("loads via FPDFAvail incremental range requests, extracts rotated §5.6 coords, outline, labels, and search", async () => {
    const wasmBytes = fs.readFileSync(WASM_PATH);
    const session = await EmbedPDFSession.create({ wasmBinary: wasmBytes });
    try {
      const pdfBytes = makeRichFeaturePdf();
      // Pad PDF comments so it spans multiple 256-byte chunks and tests true partial range fetches.
      const chunkSize = 256;
      const fetchedRanges: Array<[number, number]> = [];
      const fetcher: RangeFetcher = {
        async fetchRange(begin, end) {
          const clampedEnd = Math.min(pdfBytes.byteLength, end);
          fetchedRanges.push([begin, clampedEnd]);
          return pdfBytes.slice(begin, clampedEnd);
        },
      };

      const opened = await session.openDocument({
        docId: 1,
        totalBytes: pdfBytes.byteLength,
        chunkSize,
        initialChunk: pdfBytes.slice(0, chunkSize),
        fetcher,
      });
      expect(opened.numPages).toBe(2);
      expect(fetchedRanges.length).toBeGreaterThan(0);

      // Page 2 has CropBox [80, 100, 500, 700] rotated 90 -> width 600, height 420.
      const dims2 = await session.getPageDimensions(1, 2 - 1);
      expect(dims2.width).toBeCloseTo(600, 1);
      expect(dims2.height).toBeCloseTo(420, 1);

      // Outline & PageLabels
      const outline = await session.getOutline(1);
      expect(outline).toEqual([
        { id: "outline-0", title: "Introduction", pageIndex: 0, items: [] },
        { id: "outline-1", title: "Rotated Appendix", pageIndex: 1, items: [] },
      ]);
      const labels = await session.getPageLabels(1);
      expect(labels).toEqual(["i", "10"]);

      // Text extraction in §5.6 coordinates
      const p1Text = await session.getPageTextData(1, 0);
      expect(p1Text.fullText).toContain("Alpha Beta Gamma");
      expect(p1Text.items.length).toBeGreaterThanOrEqual(1);
      const p2Text = await session.getPageTextData(1, 1);
      expect(p2Text.fullText).toContain("Rotated CropBox Target");
      const p2Rect = p2Text.items[0]!.rect;
      expect(p2Rect[0]).toBeGreaterThan(400);
      expect(p2Rect[2]).toBeLessThanOrEqual(600);
      expect(p2Rect[1]).toBeGreaterThan(0);
      expect(p2Rect[3]).toBeLessThan(250);

      // Case-insensitive and case-sensitive search with hit highlights
      const hitsInsensitive = await session.searchPage(1, 0, "armari", false);
      expect(hitsInsensitive.length).toBe(1);
      expect(hitsInsensitive[0]!.pageIndex).toBe(0);
      expect(hitsInsensitive[0]!.rects.length).toBeGreaterThan(0);
      expect(hitsInsensitive[0]!.excerpt).toContain("Armari");

      const hitsSensitive = await session.searchPage(1, 0, "armari", true);
      expect(hitsSensitive.length).toBe(0);

      session.closeDocument(1);
    } finally {
      session.destroy();
    }
  });

  test("renders non-embedded Chinese and Japanese PDFs with system fallbackFonts and reports missing fonts clearly", async () => {
    const scFontCandidates = [
      "/System/Library/Fonts/Hiragino Sans GB.ttc",
      "/System/Library/Fonts/PingFang.ttc",
      "/System/Library/Fonts/STHeiti Light.ttc",
      "/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc",
    ];
    const jpFontCandidates = [
      "/System/Library/Fonts/ヒラギノ角ゴシック W3.ttc",
      "/System/Library/Fonts/Hiragino Sans GB.ttc",
      "/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc",
    ];
    const scFontPath = scFontCandidates.find((p) => fs.existsSync(p));
    const jpFontPath = jpFontCandidates.find((p) => fs.existsSync(p));
    if (!scFontPath || !jpFontPath) {
      throw new Error("Expected macOS/Linux system CJK fonts to be present for verification");
    }

    const scPdf = makeNonEmbeddedCJKPdf({
      text: "中文测试内容",
      baseFont: "SimSun",
      cmap: "UniGB-UCS2-H",
      registry: "Adobe",
      ordering: "GB1",
      supplement: 4,
    });
    const jpPdf = makeNonEmbeddedCJKPdf({
      text: "日本語テスト",
      baseFont: "MS-Mincho",
      cmap: "UniJIS-UCS2-H",
      registry: "Adobe",
      ordering: "Japan1",
      supplement: 6,
    });

    const wasmBytes = fs.readFileSync(WASM_PATH);

    // 1. Non-embedded SC PDF without fallbackFonts -> missing charset reported, glyphs blank.
    //    Meanwhile a Latin-only PDF does not trigger a false font warning.
    const noFontSession = await EmbedPDFSession.create({ wasmBinary: wasmBytes });
    try {
      const missingManifest: FontManifest = {
        available: false,
        fonts: [],
        missingCharsets: ["gb2312", "shiftjis"],
      };
      noFontSession.configureFonts(missingManifest, null);

      const latinPdf = makeRichFeaturePdf();
      await noFontSession.openDocument({
        docId: 9,
        totalBytes: latinPdf.byteLength,
        initialChunk: latinPdf,
        fetcher: { async fetchRange(b, e) { return latinPdf.slice(b, e); } },
      });
      await noFontSession.renderPage(9, 0, 320, 200);
      expect(noFontSession.getFontStatus()).toEqual({
        available: true,
        missingCharsets: [],
        loadedFamilies: [],
      });
      noFontSession.closeDocument(9);

      await noFontSession.openDocument({
        docId: 10,
        totalBytes: scPdf.byteLength,
        initialChunk: scPdf,
        fetcher: { async fetchRange(b, e) { return scPdf.slice(b, e); } },
      });
      const blankRender = await noFontSession.renderPage(10, 0, 320, 200);
      expect(countNonWhitePixels(blankRender.buffer)).toBe(0);
      const scMissingStatus = noFontSession.getFontStatus();
      expect(scMissingStatus.available).toBe(false);
      expect(scMissingStatus.missingCharsets).toContain("gb2312");
      noFontSession.closeDocument(10);
    } finally {
      noFontSession.destroy();
    }

    // 2. With Go-served fallbackFonts -> renders both Simplified Chinese and Japanese glyphs,
    //    and non-CJK fonts like "Century Gothic" do NOT hijack JP Gothic fallback.
    const fontSession = await EmbedPDFSession.create({ wasmBinary: wasmBytes });
    try {
      const scBytes = new Uint8Array(fs.readFileSync(scFontPath));
      const jpBytes = new Uint8Array(fs.readFileSync(jpFontPath));
      const manifest: FontManifest = {
        available: true,
        missingCharsets: [],
        fonts: [
          {
            id: "gb2312",
            family: path.basename(scFontPath),
            charset: 134,
            charsetName: "gb2312",
            format: "ttc",
            size: scBytes.byteLength,
            url: "/gb2312",
          },
          {
            id: "shiftjis",
            family: path.basename(jpFontPath),
            charset: 128,
            charsetName: "shiftjis",
            format: "ttc",
            size: jpBytes.byteLength,
            url: "/shiftjis",
          },
        ],
      };
      const requestedFontIds: string[] = [];
      const fontFetcher: FontFetcher = {
        async fetchFont(fontId) {
          requestedFontIds.push(fontId);
          if (fontId === "gb2312") return scBytes;
          if (fontId === "shiftjis") return jpBytes;
          return null;
        },
      };
      fontSession.configureFonts(manifest, fontFetcher);

      // Latin Century Gothic must NOT trigger shiftjis font load or report Japanese loaded.
      const centuryGothicPdf = buildRawPdf([
        "1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
        "2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
        "3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 320 200] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj\n",
        "4 0 obj\n<< /Type /Font /Subtype /TrueType /BaseFont /CenturyGothic >>\nendobj\n",
        "5 0 obj\n<< /Length 44 >>\nstream\nBT /F1 18 Tf 30 120 Td (Century Test) Tj ET\nendstream\nendobj\n",
      ]);
      await fontSession.openDocument({
        docId: 13,
        totalBytes: centuryGothicPdf.byteLength,
        initialChunk: centuryGothicPdf,
        fetcher: { async fetchRange(b, e) { return centuryGothicPdf.slice(b, e); } },
      });
      await fontSession.renderPage(13, 0, 320, 200);
      expect(requestedFontIds).toEqual([]);
      expect(fontSession.getFontStatus().available).toBe(true);
      fontSession.closeDocument(13);

      await fontSession.openDocument({
        docId: 11,
        totalBytes: scPdf.byteLength,
        initialChunk: scPdf,
        fetcher: { async fetchRange(b, e) { return scPdf.slice(b, e); } },
      });
      const scRendered = await fontSession.renderPage(11, 0, 320, 200);
      expect(countNonWhitePixels(scRendered.buffer)).toBeGreaterThan(500);
      const scSearch = await fontSession.searchPage(11, 0, "中文", false);
      expect(scSearch.length).toBe(1);
      fontSession.closeDocument(11);

      await fontSession.openDocument({
        docId: 12,
        totalBytes: jpPdf.byteLength,
        initialChunk: jpPdf,
        fetcher: { async fetchRange(b, e) { return jpPdf.slice(b, e); } },
      });
      const jpRendered = await fontSession.renderPage(12, 0, 320, 200);
      expect(countNonWhitePixels(jpRendered.buffer)).toBeGreaterThan(500);
      const jpSearch = await fontSession.searchPage(12, 0, "日本語", false);
      expect(jpSearch.length).toBe(1);
      fontSession.closeDocument(12);
    } finally {
      fontSession.destroy();
    }
  });

  test("opens broken-xref multi-page PDF spanning > 4 MiB without thrashing and renders every page cleanly", async () => {
    const wasmBytes = fs.readFileSync(WASM_PATH);
    const session = await EmbedPDFSession.create({ wasmBinary: wasmBytes });
    try {
      // Build 6 pages spread across > 6 MiB (> 4 MiB cache cap) with a broken startxref.
      const pageCount = 6;
      const padLine = "%" + "P".repeat(126) + "\n";
      const pagePad = padLine.repeat(8200); // ~1.05 MiB between each page's objects
      const parts: string[] = ["%PDF-1.4\n"];
      const kidRefs = Array.from({ length: pageCount }, (_, i) => `${3 + i * 2} 0 R`).join(" ");
      parts.push("1 0 obj\n<< /Type /Catalog /Pages 2 0 R /Outlines 100 0 R >>\nendobj\n");
      parts.push(`2 0 obj\n<< /Type /Pages /Kids [${kidRefs}] /Count ${pageCount} >>\nendobj\n`);
      for (let i = 0; i < pageCount; i += 1) {
        const pageId = 3 + i * 2;
        const contentId = pageId + 1;
        const stream = `BT /F1 18 Tf 72 700 Td (Broken Xref Page ${i + 1}) Tj ET\n`;
        parts.push(
          `${pageId} 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 99 0 R >> >> /Contents ${contentId} 0 R >>\nendobj\n`,
        );
        parts.push(`${contentId} 0 obj\n<< /Length ${stream.length} >>\nstream\n${stream}endstream\nendobj\n`);
        parts.push(pagePad);
      }
      parts.push("99 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n");
      parts.push("100 0 obj\n<< /Type /Outlines /First 101 0 R /Last 101 0 R /Count 1 >>\nendobj\n");
      parts.push("101 0 obj\n<< /Title (Recovered Outline) /Parent 100 0 R /Dest [3 0 R /Fit] >>\nendobj\n");
      parts.push("xref\n0 1\n0000000000 65535 f \ntrailer\n<< /Size 102 /Root 1 0 R >>\nstartxref\n999999999\n%%EOF\n");

      const pdfBytes = new TextEncoder().encode(parts.join(""));
      expect(pdfBytes.byteLength).toBeGreaterThan(MAX_WORKER_CACHED_BYTES);

      const chunkSize = 262144; // 256 KiB
      let rangeCalls = 0;
      const opened = await session.openDocument({
        docId: 21,
        totalBytes: pdfBytes.byteLength,
        chunkSize,
        initialChunk: pdfBytes.slice(0, chunkSize),
        fetcher: {
          async fetchRange(begin, end) {
            rangeCalls += 1;
            return pdfBytes.slice(begin, Math.min(pdfBytes.byteLength, end));
          },
        },
      });
      expect(opened.numPages).toBe(pageCount);
      // Should go straight to recovery after IsDocAvail gives up (no 32-retry thrash).
      expect(rangeCalls).toBeLessThanOrEqual(Math.ceil(pdfBytes.byteLength / chunkSize) + 4);
      expect(session.getCachedBytes(21)).toBeGreaterThanOrEqual(pdfBytes.byteLength);

      // Every page across the > 6 MiB file renders + extracts text without trapping, and re-renders cleanly.
      for (let p = 0; p < pageCount; p += 1) {
        const rendered = await session.renderPage(21, p, 306, 396);
        expect(countNonWhitePixels(rendered.buffer)).toBeGreaterThan(50);
        const txt = await session.getPageTextData(21, p);
        expect(txt.fullText).toContain(`Broken Xref Page ${p + 1}`);
      }
      const rerendered0 = await session.renderPage(21, 0, 306, 396);
      expect(countNonWhitePixels(rerendered0.buffer)).toBeGreaterThan(50);
      const outline = await session.getOutline(21);
      expect(outline[0]?.title).toBe("Recovered Outline");
      session.closeDocument(21);
    } finally {
      session.destroy();
    }
  });

  test("returns mid-file outline and page labels on first call across large multi-chunk PDF", async () => {
    const wasmBytes = fs.readFileSync(WASM_PATH);
    const session = await EmbedPDFSession.create({ wasmBinary: wasmBytes });
    try {
      const padLine = "%" + "P".repeat(126) + "\n";
      const padBlock = padLine.repeat(2400); // ~307 KiB putting Outlines mid-file
      const stream = "BT /F1 18 Tf 72 700 Td (Outline First Try) Tj ET\n";
      const parts = [
        "1 0 obj\n<< /Type /Catalog /Pages 2 0 R /Outlines 6 0 R /PageLabels << /Nums [0 << /S /R >>] >> >>\nendobj\n",
        "2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
        "3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>\nendobj\n",
        `4 0 obj\n<< /Length ${stream.length} >>\nstream\n${stream}endstream\nendobj\n`,
        `5 0 obj\n${padBlock}<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n`,
        "6 0 obj\n<< /Type /Outlines /First 7 0 R /Last 7 0 R /Count 1 >>\nendobj\n",
        "7 0 obj\n<< /Title (MidFile Section) /Parent 6 0 R /Dest [3 0 R /Fit] >>\nendobj\n",
      ];
      const pdfBytes = buildRawPdf(parts);
      const chunkSize = 16384; // 16 KiB chunks so catalog + Outlines span separate fetches

      await session.openDocument({
        docId: 22,
        totalBytes: pdfBytes.byteLength,
        chunkSize,
        initialChunk: pdfBytes.slice(0, chunkSize),
        fetcher: {
          async fetchRange(begin, end) {
            return pdfBytes.slice(begin, Math.min(pdfBytes.byteLength, end));
          },
        },
      });

      // Must return complete outline and page labels on the VERY FIRST call.
      const outline = await session.getOutline(22);
      expect(outline).toEqual([
        { id: "outline-0", title: "MidFile Section", pageIndex: 0, items: [] },
      ]);
      const labels = await session.getPageLabels(22);
      expect(labels).toEqual(["I"]);
      session.closeDocument(22);
    } finally {
      session.destroy();
    }
  });

  test("§7.1: jumping to the last page of a large non-linearized PDF fetches only needed byte ranges under the bounded LRU cache", async () => {
    const wasmBytes = fs.readFileSync(WASM_PATH);
    const session = await EmbedPDFSession.create({ wasmBinary: wasmBytes });
    try {
      // Build a valid non-linearized 50-page PDF (> 8 MiB, > 2x MAX_WORKER_CACHED_BYTES)
      // with a balanced /Pages tree (matching eval/v1 structure): valid xref at EOF,
      // no linearization dict, large streams per page so jumping to page 50 must NOT
      // download intermediate pages.
      const pageCount = 50;
      const chunkSize = 65_536; // 64 KiB
      const filler = "%" + "X".repeat(126) + "\n";
      const pageFiller = filler.repeat(1400); // ~179 KiB per page -> ~9.0 MiB total
      // Object numbering:
      // 1 = Catalog, 2 = Root /Pages, 3 = Font
      // 4..(4+groupCount-1) = Intermediate /Pages nodes (branching factor 8)
      // remaining pairs = (Page, ContentStream)
      const branch = 8;
      const groupCount = Math.ceil(pageCount / branch);
      const firstGroupObj = 4;
      const firstPageObj = firstGroupObj + groupCount;
      const firstContentObj = firstPageObj + pageCount;

      const objects: string[] = [];
      const rootKids = Array.from({ length: groupCount }, (_, g) => `${firstGroupObj + g} 0 R`).join(" ");
      objects.push("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n");
      objects.push(`2 0 obj\n<< /Type /Pages /Kids [${rootKids}] /Count ${pageCount} >>\nendobj\n`);
      objects.push("3 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n");
      for (let g = 0; g < groupCount; g += 1) {
        const start = g * branch;
        const end = Math.min(pageCount, start + branch);
        const kids: string[] = [];
        for (let i = start; i < end; i += 1) {
          kids.push(`${firstPageObj + i} 0 R`);
        }
        objects.push(
          `${firstGroupObj + g} 0 obj\n<< /Type /Pages /Parent 2 0 R /Kids [${kids.join(" ")}] /Count ${end - start} >>\nendobj\n`,
        );
      }
      for (let i = 0; i < pageCount; i += 1) {
        const parentObj = firstGroupObj + Math.floor(i / branch);
        const pageObj = firstPageObj + i;
        const contentObj = firstContentObj + i;
        objects.push(
          `${pageObj} 0 obj\n<< /Type /Page /Parent ${parentObj} 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R >> >> /Contents ${contentObj} 0 R >>\nendobj\n`,
        );
      }
      for (let i = 0; i < pageCount; i += 1) {
        const contentObj = firstContentObj + i;
        const stream = `BT /F1 18 Tf 72 700 Td (Jump Target Page ${i + 1}) Tj ET\n${pageFiller}`;
        objects.push(`${contentObj} 0 obj\n<< /Length ${stream.length} >>\nstream\n${stream}endstream\nendobj\n`);
      }
      const pdfBytes = buildRawPdf(objects);
      expect(pdfBytes.byteLength).toBeGreaterThan(MAX_WORKER_CACHED_BYTES * 2);

      let fetchedBytes = chunkSize; // initialChunk
      let fetchCalls = 0;
      const fetcher: RangeFetcher = {
        async fetchRange(begin, end) {
          fetchCalls += 1;
          const clampedEnd = Math.min(pdfBytes.byteLength, end);
          const slice = pdfBytes.slice(begin, clampedEnd);
          fetchedBytes += slice.byteLength;
          return slice;
        },
      };

      const opened = await session.openDocument({
        docId: 23,
        totalBytes: pdfBytes.byteLength,
        chunkSize,
        initialChunk: pdfBytes.slice(0, chunkSize),
        fetcher,
      });
      expect(opened.numPages).toBe(pageCount);

      // Render first page.
      const p1 = await session.renderPage(23, 0, 306, 396);
      expect(countNonWhitePixels(p1.buffer)).toBeGreaterThan(50);

      // Jump directly to the last page (page 50) without touching pages 2..49.
      const lastIdx = pageCount - 1;
      const pLast = await session.renderPage(23, lastIdx, 306, 396);
      expect(countNonWhitePixels(pLast.buffer)).toBeGreaterThan(50);
      const lastText = await session.getPageTextData(23, lastIdx);
      expect(lastText.fullText).toContain(`Jump Target Page ${pageCount}`);

      // Must transfer only a small fraction of the > 8 MiB file (never the whole file)
      // and must keep the worker LRU cache strictly bounded.
      expect(fetchedBytes).toBeLessThan(pdfBytes.byteLength * 0.15);
      expect(fetchCalls).toBeLessThan(16);
      expect(session.getCachedBytes(23)).toBeLessThanOrEqual(MAX_WORKER_CACHED_BYTES);

      session.closeDocument(23);
    } finally {
      session.destroy();
    }
  });

  test("§7.1: single page exceeding 4 MiB cache cap renders without thrashing and prunes back to resting cap", async () => {
    const wasmBytes = fs.readFileSync(WASM_PATH);
    const session = await EmbedPDFSession.create({ wasmBinary: wasmBytes });
    try {
      const enc = new TextEncoder();
      const imgW = 1500;
      const imgH = 1050;
      const imgBytes = new Uint8Array(imgW * imgH * 3);
      imgBytes.fill(0x22);
      const padComment = "%" + "P".repeat(4 * 1024 * 1024) + "\n";

      const imgHeader = enc.encode(
        `6 0 obj\n<< /Type /XObject /Subtype /Image /Width ${imgW} /Height ${imgH} /ColorSpace /DeviceRGB /BitsPerComponent 8 /Length ${imgBytes.byteLength} >>\nstream\n`,
      );
      const imgFooter = enc.encode("\nendstream\nendobj\n");
      const imgObj = new Uint8Array(imgHeader.byteLength + imgBytes.byteLength + imgFooter.byteLength);
      imgObj.set(imgHeader, 0);
      imgObj.set(imgBytes, imgHeader.byteLength);
      imgObj.set(imgFooter, imgHeader.byteLength + imgBytes.byteLength);

      const p1Stream = "BT /F1 18 Tf 72 700 Td (Page 1 Small) Tj ET\n";
      const p2Stream = "q 400 0 0 300 72 300 cm /Im1 Do Q BT /F1 18 Tf 72 700 Td (Page 2 Big Image) Tj ET\n";

      const parts: Array<string | Uint8Array> = [
        "1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
        "2 0 obj\n<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>\nendobj\n",
        "3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 7 0 R >>\nendobj\n",
        "4 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> /XObject << /Im1 6 0 R >> >> /Contents 8 0 R >>\nendobj\n",
        `5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n${padComment}`,
        imgObj,
        `7 0 obj\n<< /Length ${p1Stream.length} >>\nstream\n${p1Stream}endstream\nendobj\n`,
        `8 0 obj\n<< /Length ${p2Stream.length} >>\nstream\n${p2Stream}endstream\nendobj\n`,
      ];
      const header = enc.encode("%PDF-1.4\n");
      const chunks: Uint8Array[] = [header];
      let offset = header.byteLength;
      const offsets: number[] = [0];
      for (const p of parts) {
        offsets.push(offset);
        const b = typeof p === "string" ? enc.encode(p) : p;
        chunks.push(b);
        offset += b.byteLength;
      }
      const xrefPos = offset;
      let trailer = `xref\n0 ${offsets.length}\n0000000000 65535 f \n`;
      for (let i = 1; i < offsets.length; i += 1) {
        trailer += `${String(offsets[i]).padStart(10, "0")} 00000 n \n`;
      }
      trailer += `trailer\n<< /Size ${offsets.length} /Root 1 0 R >>\nstartxref\n${xrefPos}\n%%EOF\n`;
      const trailerBytes = enc.encode(trailer);
      chunks.push(trailerBytes);
      offset += trailerBytes.byteLength;
      const pdfBytes = new Uint8Array(offset);
      let pos = 0;
      for (const c of chunks) {
        pdfBytes.set(c, pos);
        pos += c.byteLength;
      }

      const chunkSize = 65_536;
      let fetchCalls = 0;
      let fetchedBytes = chunkSize;
      const fetcher: RangeFetcher = {
        async fetchRange(begin, end) {
          fetchCalls += 1;
          const slice = pdfBytes.slice(begin, Math.min(pdfBytes.byteLength, end));
          fetchedBytes += slice.byteLength;
          return slice;
        },
      };

      const opened = await session.openDocument({
        docId: 24,
        totalBytes: pdfBytes.byteLength,
        chunkSize,
        initialChunk: pdfBytes.slice(0, chunkSize),
        fetcher,
      });
      expect(opened.numPages).toBe(2);

      const rendered = await session.renderPage(24, 1, 200, 260);
      expect(countNonWhitePixels(rendered.buffer)).toBeGreaterThan(100);
      // Must fetch each chunk of the 4.5 MiB image at most once (no intra-page thrashing)
      // and immediately prune back to the 4 MiB resting cap when the op finishes.
      expect(fetchCalls).toBeLessThan(100);
      expect(fetchedBytes).toBeLessThan(6 * 1024 * 1024);
      expect(session.getCachedBytes(24)).toBeLessThanOrEqual(MAX_WORKER_CACHED_BYTES);

      session.closeDocument(24);
    } finally {
      session.destroy();
    }
  });

  test("§7.1: empty range response surfaces an error immediately without retry spin", async () => {
    const wasmBytes = fs.readFileSync(WASM_PATH);
    const session = await EmbedPDFSession.create({ wasmBinary: wasmBytes });
    try {
      const p1 = "BT /F1 18 Tf 72 700 Td (Page 1) Tj ET\n";
      const p2 = "BT /F1 18 Tf 72 700 Td (Page 2) Tj ET\n";
      const pad = "%" + "X".repeat(300_000) + "\n";
      const pdfBytes = buildRawPdf([
        "1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
        "2 0 obj\n<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>\nendobj\n",
        "3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 6 0 R >>\nendobj\n",
        `${pad}4 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 7 0 R >>\nendobj\n`,
        "5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
        `6 0 obj\n<< /Length ${p1.length} >>\nstream\n${p1}endstream\nendobj\n`,
        `7 0 obj\n<< /Length ${p2.length} >>\nstream\n${p2}endstream\nendobj\n`,
      ]);

      const chunkSize = 65_536;
      let allowBody = true;
      let fetchCalls = 0;
      const fetcher: RangeFetcher = {
        async fetchRange(begin, end) {
          fetchCalls += 1;
          const clamped = Math.min(pdfBytes.byteLength, end);
          if (!allowBody && begin > 0 && clamped < pdfBytes.byteLength) {
            return new Uint8Array(0);
          }
          return pdfBytes.slice(begin, clamped);
        },
      };

      await session.openDocument({
        docId: 25,
        totalBytes: pdfBytes.byteLength,
        chunkSize,
        initialChunk: pdfBytes.slice(0, chunkSize),
        fetcher,
      });

      allowBody = false;
      fetchCalls = 0;
      await expect(session.getPageDimensions(25, 1)).rejects.toThrow(/Empty range response/);
      expect(fetchCalls).toBe(1);

      fetchCalls = 0;
      await expect(session.renderPage(25, 1, 100, 100)).rejects.toThrow(/Empty range response/);
      expect(fetchCalls).toBe(1);

      session.closeDocument(25);
    } finally {
      session.destroy();
    }
  });

  test("openEmbedPDF forwards auth headers, terminates worker on close, aborts failed open, and isolates thumbnail cache", async () => {
    let terminatedCount = 0;
    const renderCalls: Array<{ pageIndex: number; widthPx: number; heightPx: number }> = [];
    const searchPagesCalled: number[] = [];
    const seenFontAuth: string[] = [];
    const seenWorkerOpenHeaders: Array<Record<string, string> | undefined> = [];
    const seenPdfAuth: string[] = [];

    class MockWorker {
      onmessage: ((ev: MessageEvent) => void) | null = null;
      onerror: ((ev: ErrorEvent) => void) | null = null;

      postMessage(msg: Record<string, unknown>) {
        const id = msg.id as number;
        const type = msg.type as string;
        if (type === "rangeResponse") return;
        queueMicrotask(() => {
          if (type === "open") {
            seenWorkerOpenHeaders.push(msg.headers as Record<string, string> | undefined);
            const totalBytes = Number(msg.totalBytes);
            if (totalBytes === 123) {
              this.onmessage?.({
                data: { id, ok: false, error: "corrupt pdf" },
              } as MessageEvent);
              return;
            }
            this.onmessage?.({
              data: {
                id,
                ok: true,
                numPages: 20,
                fontStatus: { available: true, missingCharsets: [], loadedFamilies: [] },
              },
            } as MessageEvent);
            return;
          }
          if (type === "searchPage") {
            const pIdx = Number(msg.pageIndex);
            searchPagesCalled.push(pIdx);
            this.onmessage?.({
              data: {
                id,
                ok: true,
                matches: [
                  {
                    id: `m-${pIdx}`,
                    pageIndex: pIdx,
                    rects: [[10, 20, 50, 30]],
                    excerpt: `match on page ${pIdx + 1}`,
                  },
                ],
              },
            } as MessageEvent);
            return;
          }
          if (type === "renderPage") {
            const widthPx = Number(msg.widthPx);
            const heightPx = Number(msg.heightPx);
            renderCalls.push({ pageIndex: Number(msg.pageIndex), widthPx, heightPx });
            const buf = new Uint8ClampedArray(widthPx * heightPx * 4);
            this.onmessage?.({
              data: {
                id,
                ok: true,
                widthPoints: 612,
                heightPoints: 792,
                widthPx,
                heightPx,
                buffer: buf.buffer,
                fontStatus: { available: true, missingCharsets: [], loadedFamilies: [] },
              },
            } as MessageEvent);
            return;
          }
          if (type === "getPageDimensions") {
            this.onmessage?.({
              data: { id, ok: true, width: 612, height: 792 },
            } as MessageEvent);
            return;
          }
          this.onmessage?.({
            data: { id, ok: true },
          } as MessageEvent);
        });
      }

      terminate() {
        terminatedCount += 1;
      }
    }

    const pdfPayload = buildRawPdf([
      "1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
      "2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
      "3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>\nendobj\n",
    ]);

    const createCanvas = () => {
      const ctx = {
        putImageData() {},
        drawImage() {},
        createImageData: (w: number, h: number) => ({ width: w, height: h, data: new Uint8ClampedArray(w * h * 4) }),
      };
      return {
        width: 0,
        height: 0,
        style: {},
        getContext: () => ctx,
      } as unknown as HTMLCanvasElement;
    };

    const restoreWasm = patchProperties(WebAssembly, {
      compile: async () => ({} as WebAssembly.Module),
    });
    const restoreGlobals = patchProperties(globalThis, {
      window: { devicePixelRatio: 1 },
      ImageData: class FakeImageData {
        data: Uint8ClampedArray;
        width: number;
        height: number;
        constructor(data: Uint8ClampedArray, width: number, height: number) {
          this.data = data;
          this.width = width;
          this.height = height;
        }
      },
      Worker: MockWorker,
      fetch: async (input: string | URL | Request, init?: RequestInit) => {
        const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
        const headers = new Headers(init?.headers);
        const auth = headers.get("Authorization") ?? "";
        if (url.includes("/fonts/")) {
          seenFontAuth.push(auth);
          return new Response(JSON.stringify({ available: true, fonts: [], missingCharsets: [] }), {
            status: 200,
          });
        }
        if (url.includes("pdfium.wasm")) {
          return new Response(new Uint8Array([0, 97, 115, 109]), { status: 200 });
        }
        seenPdfAuth.push(auth);
        if (url.includes("/fail-open")) {
          const tiny = new Uint8Array(123);
          return new Response(tiny.buffer as ArrayBuffer, {
            status: 206,
            headers: {
              "Content-Range": "bytes 0-122/123",
              "Content-Length": "123",
            },
          });
        }
        return new Response(pdfPayload.buffer as ArrayBuffer, {
          status: 206,
          headers: {
            "Content-Range": `bytes 0-${pdfPayload.byteLength - 1}/${pdfPayload.byteLength}`,
            "Content-Length": String(pdfPayload.byteLength),
          },
        });
      },
      document: {
        documentElement: { dataset: { platform: "mac" } },
        createElement: (tag: string) =>
          tag === "canvas" ? createCanvas() : { style: {}, replaceChildren() {} },
      },
    });

    try {
      // Failed open cleans up worker & transport without leaking active doc or worker.
      await expect(
        openEmbedPDF(null, "https://localhost:7777/api/v1/attachments/fail-open/pdf", {
          renderMode: "managed",
          platform: "mac",
          fontManifestUrl: "https://localhost:7777/api/v1/fonts/manifest",
          headers: { Authorization: "Bearer test-token-42" },
        }),
      ).rejects.toThrow(/corrupt pdf/);
      expect(terminatedCount).toBe(1);

      const viewer = await openEmbedPDF(null, "https://localhost:7777/api/v1/attachments/a1/pdf", {
        renderMode: "managed",
        platform: "mac",
        fontManifestUrl: "https://localhost:7777/api/v1/fonts/manifest",
        headers: { Authorization: "Bearer test-token-42" },
      });
      expect(seenPdfAuth).toContain("Bearer test-token-42");
      expect(seenFontAuth).toContain("Bearer test-token-42");
      expect(seenWorkerOpenHeaders).toContainEqual({ Authorization: "Bearer test-token-42" });

      const pageCanvas = createCanvas();
      await viewer.renderPageInto(1, pageCanvas, null, 1.0, { skipTextLayer: true });
      const beforeThumbRenders = renderCalls.length;
      const thumbCanvas = createCanvas();
      await viewer.renderThumbnail(1, thumbCanvas, 120);
      expect(renderCalls.length).toBe(beforeThumbRenders + 1);

      // Cached page bitmap must STILL hit cache after thumbnail renders.
      await viewer.renderPageInto(1, pageCanvas, null, 1.0, { skipTextLayer: true });
      expect(renderCalls.length).toBe(beforeThumbRenders + 1);

      // Page-by-page search aborts between worker searchPage calls and reports partial progress.
      const searchAc = new AbortController();
      const progressCounts: number[] = [];
      const partialHits = await viewer.searchDocument("match", false, {
        signal: searchAc.signal,
        onProgress: (matchesSoFar, scannedPages) => {
          progressCounts.push(matchesSoFar.length);
          if (scannedPages >= 3) {
            searchAc.abort();
          }
        },
      });
      expect(searchPagesCalled).toEqual([0, 1, 2]);
      expect(progressCounts).toEqual([1, 2, 3]);
      expect(partialHits.length).toBe(3);

      // Terminates worker when last open document closes.
      expect(terminatedCount).toBe(1);
      await viewer.close();
      expect(terminatedCount).toBe(2);
    } finally {
      restoreGlobals();
      restoreWasm();
    }
  });

  test("whole-file FPDFAvail_IsDocAvail (> 4 MiB) keeps chunks resident so rendering early streams never traps with WASM unreachable", async () => {
    const enc = new TextEncoder();
    const header = enc.encode("%PDF-1.5\n");
    const raw = new Uint8Array(900_000);
    let seed = 12345;
    for (let i = 0; i < raw.length; i += 1) {
      seed = (seed * 1664525 + 1013904223) >>> 0;
      raw[i] = seed >>> 24;
    }
    const zdata = new Uint8Array(deflateSync(raw));
    const padLine = "% " + "A".repeat(98) + "\n";
    const spacerPre = padLine.repeat(11_000); // ~1.1 MiB before image
    const spacerPost = padLine.repeat(42_000); // ~4.2 MiB after image so 4 MiB LRU would evict image chunks
    const spacerTail = padLine.repeat(3_000); // ~300 KiB separating obj 1 from xref (triggers whole-file IsDocAvail)
    const p1Content = "q 300 0 0 250 72 300 cm /Im1 Do Q BT /F1 18 Tf 72 700 Td (WholeFile Avail) Tj ET\n";

    const chunks: Uint8Array[] = [header];
    let pos = header.byteLength;
    const offsets: number[] = new Array(11).fill(0);
    const pushObj = (id: number, body: string | Uint8Array[]) => {
      offsets[id] = pos;
      const pre = enc.encode(`${id} 0 obj\n`);
      const post = enc.encode(`\nendobj\n`);
      chunks.push(pre);
      pos += pre.byteLength;
      if (typeof body === "string") {
        const b = enc.encode(body);
        chunks.push(b);
        pos += b.byteLength;
      } else {
        for (const part of body) {
          chunks.push(part);
          pos += part.byteLength;
        }
      }
      chunks.push(post);
      pos += post.byteLength;
    };

    pushObj(10, `<< /Length ${spacerPre.length} >>\nstream\n${spacerPre}endstream`);
    pushObj(9, [
      enc.encode(
        `<< /Type /XObject /Subtype /Image /Width 600 /Height 500 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter /FlateDecode /Length ${zdata.byteLength} >>\nstream\n`,
      ),
      zdata,
      enc.encode("endstream"),
    ]);
    pushObj(4, `<< /Length ${p1Content.length} >>\nstream\n${p1Content}endstream`);
    pushObj(7, `<< /Length ${spacerPost.length} >>\nstream\n${spacerPost}endstream`);
    pushObj(1, "<< >>");
    pushObj(8, `<< /Length ${spacerTail.length} >>\nstream\n${spacerTail}endstream`);
    pushObj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>");
    pushObj(
      3,
      "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 6 0 R >> /XObject << /Im1 9 0 R >> >> /Contents 4 0 R >>",
    );
    pushObj(5, "<< /Type /Catalog /Pages 2 0 R >>");
    pushObj(6, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>");

    const xrefPos = pos;
    let trailer = `xref\n0 11\n0000000000 65535 f \n`;
    for (let i = 1; i <= 10; i += 1) {
      trailer += `${String(offsets[i]).padStart(10, "0")} 00000 n \n`;
    }
    trailer += `trailer\n<< /Size 11 /Root 5 0 R >>\nstartxref\n${xrefPos}\n%%EOF\n`;
    const tb = enc.encode(trailer);
    chunks.push(tb);
    pos += tb.byteLength;
    const pdfBytes = new Uint8Array(pos);
    let cur = 0;
    for (const c of chunks) {
      pdfBytes.set(c, cur);
      cur += c.byteLength;
    }
    expect(pdfBytes.byteLength).toBeGreaterThan(MAX_WORKER_CACHED_BYTES);

    const wasmBytes = fs.readFileSync(WASM_PATH);
    const session = await EmbedPDFSession.create({ wasmBinary: wasmBytes });
    try {
      const chunkSize = 262_144;
      const opened = await session.openDocument({
        docId: 31,
        totalBytes: pdfBytes.byteLength,
        chunkSize,
        initialChunk: pdfBytes.slice(0, chunkSize),
        fetcher: {
          async fetchRange(begin, end) {
            return pdfBytes.slice(begin, Math.min(pdfBytes.byteLength, end));
          },
        },
      });
      expect(opened.numPages).toBe(1);
      // Must render cleanly without triggering PDFium CPDF_ReadValidator WASM unreachable trap.
      const rendered = await session.renderPage(31, 0, 306, 396);
      expect(countNonWhitePixels(rendered.buffer)).toBeGreaterThan(100);
      const txt = await session.getPageTextData(31, 0);
      expect(txt.fullText).toContain("WholeFile Avail");
      session.closeDocument(31);
    } finally {
      session.destroy();
    }
  });
  test("closing a document while its open is awaiting a range fetch frees every native resource exactly once", async () => {
    const wasmBytes = fs.readFileSync(WASM_PATH);
    const session = await EmbedPDFSession.create({ wasmBinary: wasmBytes });
    try {
      const padLine = "%" + "P".repeat(126) + "\n";
      const parts: string[] = ["%PDF-1.4\n"];
      parts.push("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n");
      parts.push("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n");
      parts.push("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>\nendobj\n");
      parts.push(padLine.repeat(20_000));
      parts.push("xref\n0 1\n0000000000 65535 f \ntrailer\n<< /Size 4 /Root 1 0 R >>\nstartxref\n999999999\n%%EOF\n");
      const pdfBytes = new TextEncoder().encode(parts.join(""));
      const chunkSize = 262144;

      const freed = new Map<number, number>();
      const removed = new Map<number, number>();
      // The wasm exports object is read-only, so interpose on the session's module handle instead.
      const holder = session as unknown as { mod: object };
      const realMod = holder.mod as { pdfium: { wasmExports: object; removeFunction: (ptr: number) => void } };
      const countingExports = Object.create(realMod.pdfium.wasmExports, {
        free: {
          value: (ptr: number) => {
            freed.set(ptr, (freed.get(ptr) ?? 0) + 1);
            (realMod.pdfium.wasmExports as { free: (p: number) => void }).free(ptr);
          },
        },
      });
      const countingPdfium = Object.create(realMod.pdfium, {
        wasmExports: { value: countingExports },
        removeFunction: {
          value: (ptr: number) => {
            removed.set(ptr, (removed.get(ptr) ?? 0) + 1);
            realMod.pdfium.removeFunction(ptr);
          },
        },
      });
      holder.mod = Object.create(realMod, { pdfium: { value: countingPdfium } });

      const gate: { release: () => void; stalled: () => void } = { release: () => {}, stalled: () => {} };
      const stalledSeen = new Promise<void>((resolve) => {
        gate.stalled = resolve;
      });
      const opening = session.openDocument({
        docId: 77,
        totalBytes: pdfBytes.byteLength,
        chunkSize,
        initialChunk: pdfBytes.slice(0, chunkSize),
        fetcher: {
          async fetchRange(begin, end) {
            gate.stalled();
            await new Promise<void>((resolve) => {
              gate.release = resolve;
            });
            return pdfBytes.slice(begin, Math.min(pdfBytes.byteLength, end));
          },
        },
      });
      const outcome = opening.then(
        () => "opened",
        (err: unknown) => (err instanceof Error ? err.message : String(err)),
      );
      await stalledSeen;
      session.closeDocument(77);
      gate.release();
      expect(await outcome).toBe("document is closed");

      for (const [ptr, count] of freed) {
        expect(`free ${ptr} x${count}`).toBe(`free ${ptr} x1`);
      }
      for (const [ptr, count] of removed) {
        expect(`removeFunction ${ptr} x${count}`).toBe(`removeFunction ${ptr} x1`);
      }
      expect(freed.size).toBeGreaterThanOrEqual(3);
      expect(removed.size).toBe(3);

      // The session stays usable and a mid-open document is not addressable.
      holder.mod = realMod;
      await expect(session.renderPage(77, 0, 100, 100)).rejects.toThrow("document is closed");
    } finally {
      session.destroy();
    }
  });

  test("extracts internal GoTo/named-destination links with Y offsets and safe external URIs while dropping colored link borders", async () => {
    const wasmBytes = fs.readFileSync(WASM_PATH);
    const session = await EmbedPDFSession.create({ wasmBinary: wasmBytes });
    try {
      const pdfBytes = buildRawPdf([
        "1 0 obj\n<< /Type /Catalog /Pages 2 0 R /Names << /Dests 10 0 R >> >>\nendobj\n",
        "2 0 obj\n<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>\nendobj\n",
        "3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Annots [5 0 R 6 0 R 7 0 R 8 0 R] /Resources << /Font << /F1 9 0 R >> >> /Contents 11 0 R >>\nendobj\n",
        "4 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Resources << /Font << /F1 9 0 R >> >> /Contents 12 0 R >>\nendobj\n",
        // Direct GoTo to page 2 at Y=600 (top-left Y = 800 - 600 = 200)
        "5 0 obj\n<< /Type /Annot /Subtype /Link /Rect [50 700 150 730] /Border [0 0 2] /C [1 0 0] /Dest [4 0 R /XYZ 0 600 0] >>\nendobj\n",
        // Named destination GoTo to "sec-two" -> page 2 at Y=500 (top-left Y = 300)
        "6 0 obj\n<< /Type /Annot /Subtype /Link /Rect [50 650 180 680] /Border [0 0 2] /C [0 1 0] /A << /S /GoTo /D (sec-two) >> >>\nendobj\n",
        // External HTTPS URI link
        "7 0 obj\n<< /Type /Annot /Subtype /Link /Rect [50 600 220 630] /A << /S /URI /URI (https://arxiv.org/abs/1706.03762) >> >>\nendobj\n",
        // Dangerous javascript: URI link must be rejected
        "8 0 obj\n<< /Type /Annot /Subtype /Link /Rect [50 550 200 580] /A << /S /URI /URI (javascript:alert\\(1\\)) >> >>\nendobj\n",
        "9 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
        "10 0 obj\n<< /Names [(sec-two) [4 0 R /XYZ 0 500 0]] >>\nendobj\n",
        "11 0 obj\n<< /Length 25 >>\nstream\nBT /F1 12 Tf 60 710 Td ( ) Tj ET\nendstream\nendobj\n",
        "12 0 obj\n<< /Length 25 >>\nstream\nBT /F1 12 Tf 60 600 Td ( ) Tj ET\nendstream\nendobj\n",
      ]);

      await session.openDocument({
        docId: 91,
        totalBytes: pdfBytes.byteLength,
        chunkSize: pdfBytes.byteLength,
        initialChunk: pdfBytes,
        fetcher: { async fetchRange(b, e) { return pdfBytes.slice(b, e); } },
      });

      // Render page 0 first (drops visual /Border boxes) and verify links remain intact in cache.
      const rendered = await session.renderPage(91, 0, 300, 400);
      expect(countNonWhitePixels(rendered.buffer)).toBe(0);

      const links = await session.getPageLinks(91, 0);
      expect(links).toHaveLength(3);

      const internalDirect = links.find((l) => l.kind === "internal" && Math.abs((l.destYPoints ?? 0) - 200) < 2);
      expect(internalDirect).toBeDefined();
      expect(internalDirect?.kind).toBe("internal");
      if (internalDirect?.kind === "internal") {
        expect(internalDirect.destPageIndex).toBe(1);
      }

      const internalNamed = links.find((l) => l.kind === "internal" && Math.abs((l.destYPoints ?? 0) - 300) < 2);
      expect(internalNamed).toBeDefined();
      if (internalNamed?.kind === "internal") {
        expect(internalNamed.destPageIndex).toBe(1);
      }

      const externalHttps = links.find((l) => l.kind === "external");
      expect(externalHttps).toBeDefined();
      if (externalHttps?.kind === "external") {
        expect(externalHttps.url).toBe("https://arxiv.org/abs/1706.03762");
      }

      // Clean up document clears cache cleanly without errors.
      session.closeDocument(91);
    } finally {
      session.destroy();
    }
  });
});

import type { WrappedPdfiumModule } from "@embedpdf/pdfium";
import type { FontManifest } from "./types";

const FXFONT_DEFAULT_CHARSET = 1;
const FXFONT_SHIFTJIS_CHARSET = 128;
const FXFONT_HANGEUL_CHARSET = 129;
const FXFONT_GB2312_CHARSET = 134;
const FXFONT_CHINESEBIG5_CHARSET = 136;

export interface FontFetcher {
  fetchFont(fontId: string, urlPath: string): Promise<Uint8Array | null>;
  fetchFontSync?: (fontId: string, urlPath: string) => Uint8Array | null;
}

interface FontHandle {
  id: number;
  charset: number;
  fontId: string;
}

export function getHeapU8(mod: WrappedPdfiumModule): Uint8Array {
  return (mod.pdfium as unknown as { HEAPU8: Uint8Array }).HEAPU8;
}

export function readUtf16FromWasm(
  mod: WrappedPdfiumModule,
  reader: (bufPtr: number, byteLen: number) => number,
): string {
  const needed = reader(0, 0);
  if (needed <= 2) {
    return "";
  }
  const ptr = mod.pdfium.wasmExports.malloc(needed);
  if (!ptr) {
    return "";
  }
  try {
    const written = reader(ptr, needed);
    if (written <= 2) {
      return "";
    }
    return mod.pdfium.UTF16ToString(ptr);
  } finally {
    mod.pdfium.wasmExports.free(ptr);
  }
}

function isCjkCharset(charset: number): boolean {
  return (
    charset === FXFONT_SHIFTJIS_CHARSET ||
    charset === FXFONT_HANGEUL_CHARSET ||
    charset === FXFONT_GB2312_CHARSET ||
    charset === FXFONT_CHINESEBIG5_CHARSET
  );
}

function charsetLabel(charset: number): string {
  switch (charset) {
    case FXFONT_SHIFTJIS_CHARSET:
      return "shiftjis";
    case FXFONT_HANGEUL_CHARSET:
      return "hangeul";
    case FXFONT_GB2312_CHARSET:
      return "gb2312";
    case FXFONT_CHINESEBIG5_CHARSET:
      return "chinesebig5";
    default:
      return String(charset);
  }
}

function guessCharsetFromFace(face: string): number | null {
  const lower = face.toLowerCase();
  if (!lower) return null;
  if (
    lower.includes("mincho") ||
    lower.includes("ms gothic") ||
    lower.includes("msgothic") ||
    lower.includes("ms pgothic") ||
    lower.includes("yu gothic") ||
    lower.includes("yugothic") ||
    lower.includes("yugoth") ||
    lower.includes("hiragino kaku") ||
    lower.includes("hiragino maru") ||
    lower.includes("ryumin") ||
    lower.includes("meiryo") ||
    lower.includes("takao") ||
    lower.includes("ipag") ||
    lower.includes("noto sans jp") ||
    lower.includes("notosansjp") ||
    lower.includes("notosanscjkjp") ||
    lower.includes("ヒラギノ")
  ) {
    return FXFONT_SHIFTJIS_CHARSET;
  }
  if (
    lower.includes("simsun") ||
    lower.includes("simhei") ||
    lower.includes("pingfang") ||
    lower.includes("songti") ||
    lower.includes("stsong") ||
    lower.includes("stheiti") ||
    lower.includes("yahei") ||
    lower.includes("msyh") ||
    lower.includes("fangsong") ||
    lower.includes("kaiti") ||
    lower.includes("noto sans sc") ||
    lower.includes("notosanssc") ||
    lower.includes("notosanscjksc")
  ) {
    return FXFONT_GB2312_CHARSET;
  }
  if (
    lower.includes("mingliu") ||
    lower.includes("jhenghei") ||
    lower.includes("msjh") ||
    lower.includes("notosanstc") ||
    lower.includes("notosanscjktc")
  ) {
    return FXFONT_CHINESEBIG5_CHARSET;
  }
  if (
    lower.includes("malgun") ||
    lower.includes("gulim") ||
    lower.includes("batang") ||
    lower.includes("applesd") ||
    lower.includes("notosanskr") ||
    lower.includes("notosanscjkkr")
  ) {
    return FXFONT_HANGEUL_CHARSET;
  }
  return null;
}


export class FallbackFontBridge {
  private readonly mod: WrappedPdfiumModule;
  private manifest: FontManifest | null = null;
  private fontFetcher: FontFetcher | null = null;
  private readonly fontBytes = new Map<string, Uint8Array>();
  private readonly handles = new Map<number, FontHandle>();
  private readonly neededFontIds = new Set<string>();
  private readonly loadedFamilies = new Set<string>();
  private readonly requestedMissingCharsets = new Set<string>();
  private nextHandleId = 1;
  private initialized = false;

  private structPtr = 0;
  private releaseFnPtr = 0;
  private enumFontsFnPtr = 0;
  private mapFontFnPtr = 0;
  private getFontFnPtr = 0;
  private getFontDataFnPtr = 0;
  private getFaceNameFnPtr = 0;
  private getFontCharsetFnPtr = 0;
  private deleteFontFnPtr = 0;

  constructor(mod: WrappedPdfiumModule) {
    this.mod = mod;
  }

  setConfig(manifest: FontManifest | null, fetcher: FontFetcher | null): void {
    this.manifest = manifest;
    this.fontFetcher = fetcher;
  }

  resetDocumentWarnings(): void {
    this.requestedMissingCharsets.clear();
  }

  getStatus(): {
    available: boolean;
    missingCharsets: string[];
    loadedFamilies: string[];
  } {
    const missing = Array.from(this.requestedMissingCharsets);
    return {
      available: missing.length === 0,
      missingCharsets: missing,
      loadedFamilies: Array.from(this.loadedFamilies),
    };
  }

  install(): void {
    if (this.initialized) return;
    const pdfium = this.mod.pdfium;
    if (typeof pdfium.addFunction !== "function") {
      return;
    }

    this.structPtr = pdfium.wasmExports.malloc(36);
    if (!this.structPtr) return;
    for (let i = 0; i < 36; i += 1) {
      pdfium.setValue(this.structPtr + i, 0, "i8");
    }

    this.releaseFnPtr = pdfium.addFunction(() => {}, "vi");
    this.enumFontsFnPtr = pdfium.addFunction(() => {}, "vii");
    this.mapFontFnPtr = pdfium.addFunction(
      (
        _pThis: number,
        _weight: number,
        _bItalic: number,
        charset: number,
        _pitchFamily: number,
        facePtr: number,
        bExactPtr: number,
      ) => {
        const face = facePtr ? pdfium.UTF8ToString(facePtr) : "";
        if (bExactPtr) {
          pdfium.setValue(bExactPtr, 0, "i32");
        }
        return this.mapFont(charset, face);
      },
      "iiiiiiii",
    );
    this.getFontFnPtr = pdfium.addFunction((_pThis: number, facePtr: number) => {
      const face = facePtr ? pdfium.UTF8ToString(facePtr) : "";
      return this.mapFont(FXFONT_DEFAULT_CHARSET, face);
    }, "iii");
    this.getFontDataFnPtr = pdfium.addFunction(
      (_pThis: number, hFont: number, table: number, bufferPtr: number, bufSize: number) => {
        return this.getFontData(hFont, table, bufferPtr, bufSize);
      },
      "iiiiii",
    );
    this.getFaceNameFnPtr = pdfium.addFunction(() => 0, "iiiii");
    this.getFontCharsetFnPtr = pdfium.addFunction((_pThis: number, hFont: number) => {
      return this.handles.get(hFont)?.charset ?? FXFONT_DEFAULT_CHARSET;
    }, "iii");
    this.deleteFontFnPtr = pdfium.addFunction((_pThis: number, hFont: number) => {
      this.handles.delete(hFont);
    }, "vii");

    pdfium.setValue(this.structPtr + 0, 1, "i32");
    pdfium.setValue(this.structPtr + 4, this.releaseFnPtr, "i32");
    pdfium.setValue(this.structPtr + 8, this.enumFontsFnPtr, "i32");
    pdfium.setValue(this.structPtr + 12, this.mapFontFnPtr, "i32");
    pdfium.setValue(this.structPtr + 16, this.getFontFnPtr, "i32");
    pdfium.setValue(this.structPtr + 20, this.getFontDataFnPtr, "i32");
    pdfium.setValue(this.structPtr + 24, this.getFaceNameFnPtr, "i32");
    pdfium.setValue(this.structPtr + 28, this.getFontCharsetFnPtr, "i32");
    pdfium.setValue(this.structPtr + 32, this.deleteFontFnPtr, "i32");

    this.mod.FPDF_SetSystemFontInfo(this.structPtr);
    this.initialized = true;
  }

  private resolveEntry(targetCharset: number) {
    const fonts = this.manifest?.fonts ?? [];
    if (fonts.length === 0) return null;

    const exact = fonts.find((f) => f.charset === targetCharset);
    if (exact) return exact;

    if (targetCharset === FXFONT_CHINESEBIG5_CHARSET) {
      const sc = fonts.find((f) => f.charset === FXFONT_GB2312_CHARSET);
      if (sc) return sc;
    }
    if (targetCharset === FXFONT_GB2312_CHARSET) {
      const tc = fonts.find((f) => f.charset === FXFONT_CHINESEBIG5_CHARSET);
      if (tc) return tc;
    }
    return null;
  }

  private mapFont(charset: number, face: string): number {
    let targetCharset = charset;
    if (!isCjkCharset(targetCharset)) {
      const guessed = guessCharsetFromFace(face);
      if (guessed === null) {
        // Non-CJK request: let PDFium use its built-in Standard-14 substitutes.
        return 0;
      }
      targetCharset = guessed;
    }

    const entry = this.resolveEntry(targetCharset);
    if (!entry) {
      this.requestedMissingCharsets.add(charsetLabel(targetCharset));
      return 0;
    }

    if (!this.fontBytes.has(entry.id)) {
      const syncBytes = this.fontFetcher?.fetchFontSync?.(entry.id, entry.url);
      if (syncBytes && syncBytes.byteLength > 0) {
        this.fontBytes.set(entry.id, syncBytes);
        this.loadedFamilies.add(entry.family);
      } else {
        this.neededFontIds.add(entry.id);
        return 0;
      }
    }

    const handleId = this.nextHandleId++;
    this.handles.set(handleId, {
      id: handleId,
      charset: entry.charset,
      fontId: entry.id,
    });
    this.loadedFamilies.add(entry.family);
    return handleId;
  }

  private getFontData(
    hFont: number,
    table: number,
    bufferPtr: number,
    bufSize: number,
  ): number {
    const handle = this.handles.get(hFont);
    if (!handle) return 0;
    const data = this.fontBytes.get(handle.fontId);
    if (!data || data.byteLength === 0) return 0;
    if (table !== 0) {
      return 0;
    }
    if (bufferPtr === 0 || bufSize < data.byteLength) {
      return data.byteLength;
    }
    getHeapU8(this.mod).set(data, bufferPtr);
    return data.byteLength;
  }

  drainNeededFontIds(): string[] {
    if (this.neededFontIds.size === 0) return [];
    const list = Array.from(this.neededFontIds);
    this.neededFontIds.clear();
    return list;
  }

  async resolvePendingFonts(): Promise<boolean> {
    const ids = this.drainNeededFontIds();
    if (ids.length === 0 || !this.fontFetcher || !this.manifest) {
      return false;
    }
    let loadedAny = false;
    for (const id of ids) {
      if (this.fontBytes.has(id)) continue;
      const entry = this.manifest.fonts.find((f) => f.id === id);
      if (!entry) continue;
      const bytes = await this.fontFetcher.fetchFont(entry.id, entry.url);
      if (bytes && bytes.byteLength > 0) {
        this.fontBytes.set(entry.id, bytes);
        this.loadedFamilies.add(entry.family);
        loadedAny = true;
      }
    }
    return loadedAny;
  }

  destroy(): void {
    if (!this.initialized) return;
    this.mod.FPDF_SetSystemFontInfo(0);
    if (this.structPtr) {
      this.mod.pdfium.wasmExports.free(this.structPtr);
      this.structPtr = 0;
    }
    const rm = (ptr: number) => {
      if (ptr && typeof this.mod.pdfium.removeFunction === "function") {
        try {
          this.mod.pdfium.removeFunction(ptr);
        } catch {
          // Ignore cleanup failure on teardown.
        }
      }
    };
    rm(this.releaseFnPtr);
    rm(this.enumFontsFnPtr);
    rm(this.mapFontFnPtr);
    rm(this.getFontFnPtr);
    rm(this.getFontDataFnPtr);
    rm(this.getFaceNameFnPtr);
    rm(this.getFontCharsetFnPtr);
    rm(this.deleteFontFnPtr);
    this.handles.clear();
    this.initialized = false;
  }
}

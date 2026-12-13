import {
  computeBoundedRasterDpr,
  MAX_PAGE_CANVAS_PIXELS,
  MAX_RASTER_DPR,
  openEmbedPDF,
  type OpenPDFOptions,
  type PageRenderOptions,
  type PageRenderResult,
  type PDFViewer,
} from "./embedpdf";

export {
  computeBoundedRasterDpr,
  MAX_PAGE_CANVAS_PIXELS,
  MAX_RASTER_DPR,
  type OpenPDFOptions,
  type PageRenderOptions,
  type PageRenderResult,
  type PDFViewer,
};

/**
 * Opens a PDF via EmbedPDF (`@embedpdf/pdfium`) single-threaded WASM worker
 * with incremental `FPDFAvail_*` / `ArmariRangeTransport` byte-range loading
 * and Go-served OS `fallbackFonts`.
 */
export async function openPDF(
  container: HTMLElement | null,
  url: string,
  options?: OpenPDFOptions,
): Promise<PDFViewer> {
  return openEmbedPDF(container, url, options);
}

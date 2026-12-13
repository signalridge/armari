import type { PDFViewer } from "../engine";
import { pdfRectToViewport } from "../engine/coords";
import type { Annotation, NormalizedRect } from "../engine/types";

/**
 * Crops the selected viewport rectangle from a rendered page frame's canvas
 * into a PNG data URL (`data:image/png;base64,...`). Returns null when running
 * without a canvas context (e.g., unit tests).
 */
export function captureRegionFromPageFrame(
  frame: HTMLElement | null,
  vpRect: NormalizedRect,
  pageW: number,
  pageH: number,
): string | null {
  if (!frame || pageW <= 0 || pageH <= 0) return null;
  const srcCanvas = frame.querySelector<HTMLCanvasElement>("canvas.reader-page-canvas");
  if (!srcCanvas || srcCanvas.width <= 0 || srcCanvas.height <= 0) return null;

  const scaleX = srcCanvas.width / pageW;
  const scaleY = srcCanvas.height / pageH;
  const sx = Math.max(0, Math.floor(vpRect[0] * scaleX));
  const sy = Math.max(0, Math.floor(vpRect[1] * scaleY));
  const sw = Math.max(1, Math.min(srcCanvas.width - sx, Math.ceil((vpRect[2] - vpRect[0]) * scaleX)));
  const sh = Math.max(1, Math.min(srcCanvas.height - sy, Math.ceil((vpRect[3] - vpRect[1]) * scaleY)));

  return cropCanvasRegion(srcCanvas, sx, sy, sw, sh);
}

/**
 * Renders a PDF page via `viewer.renderPageInto` into an offscreen canvas and
 * crops `ann.rects[0]` (PDF point coordinates) into a PNG data URL.
 */
export async function renderAnnotationRegionPng(
  viewer: PDFViewer | null,
  ann: Annotation,
  scale = 2,
): Promise<string | null> {
  if (!viewer || typeof document === "undefined" || ann.rects.length === 0) {
    return null;
  }
  const rect = ann.rects[0]!;
  const offscreen = document.createElement("canvas");
  let res: { widthPoints: number; heightPoints: number };
  try {
    res = await viewer.renderPageInto(ann.pageIndex + 1, offscreen, null, scale);
  } catch {
    return null;
  }
  if (offscreen.width <= 0 || offscreen.height <= 0) return null;

  const vp = pdfRectToViewport(rect, scale);
  const logicalW = res.widthPoints > 0 ? res.widthPoints * scale : offscreen.width;
  const logicalH = res.heightPoints > 0 ? res.heightPoints * scale : offscreen.height;
  const scaleX = offscreen.width / Math.max(1, logicalW);
  const scaleY = offscreen.height / Math.max(1, logicalH);
  const sx = Math.max(0, Math.floor(vp[0] * scaleX));
  const sy = Math.max(0, Math.floor(vp[1] * scaleY));
  const sw = Math.max(1, Math.min(offscreen.width - sx, Math.ceil((vp[2] - vp[0]) * scaleX)));
  const sh = Math.max(1, Math.min(offscreen.height - sy, Math.ceil((vp[3] - vp[1]) * scaleY)));
  return cropCanvasRegion(offscreen, sx, sy, sw, sh);
}

function cropCanvasRegion(
  src: HTMLCanvasElement,
  sx: number,
  sy: number,
  sw: number,
  sh: number,
): string | null {
  if (typeof document === "undefined") return null;
  const dst = document.createElement("canvas");
  dst.width = sw;
  dst.height = sh;
  const ctx = dst.getContext("2d");
  if (!ctx) return null;
  try {
    ctx.drawImage(src, sx, sy, sw, sh, 0, 0, sw, sh);
    return dst.toDataURL("image/png");
  } catch {
    return null;
  }
}

export function downloadDataUrlPng(dataUrl: string, filename: string): void {
  if (typeof document === "undefined" || !dataUrl) return;
  const a = document.createElement("a");
  a.href = dataUrl;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
}

export async function copyDataUrlImage(dataUrl: string): Promise<boolean> {
  if (!dataUrl || typeof navigator === "undefined" || !navigator.clipboard) return false;
  try {
    const resp = await fetch(dataUrl);
    const blob = await resp.blob();
    if (typeof ClipboardItem !== "undefined" && navigator.clipboard.write) {
      await navigator.clipboard.write([new ClipboardItem({ [blob.type || "image/png"]: blob })]);
      return true;
    }
  } catch {
    // Fall back to text clipboard below if image ClipboardItem is unavailable.
  }
  try {
    await navigator.clipboard.writeText(dataUrl);
    return true;
  } catch {
    return false;
  }
}

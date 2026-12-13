import type { NormalizedRect } from "./types";

export type { NormalizedRect };

/** Converts a §5.6 normalized PDF-point rect to viewport CSS pixel coordinates. */
export function pdfRectToViewport(rect: NormalizedRect, scale: number): NormalizedRect {
  return [rect[0] * scale, rect[1] * scale, rect[2] * scale, rect[3] * scale];
}

/** Converts a viewport CSS pixel rect back to §5.6 normalized PDF-point coordinates. */
export function viewportRectToPdf(rect: NormalizedRect, scale: number): NormalizedRect {
  if (scale <= 0 || !Number.isFinite(scale)) {
    throw new Error(`scale must be positive, got ${scale}`);
  }
  return [rect[0] / scale, rect[1] / scale, rect[2] / scale, rect[3] / scale];
}

/** Normalizes rectangle corners to [minX, minY, maxX, maxY], rounded to 2 decimal places. */
export function normalizeRect(rect: NormalizedRect): NormalizedRect {
  const x1 = round2(Math.min(rect[0], rect[2]));
  const y1 = round2(Math.min(rect[1], rect[3]));
  const x2 = round2(Math.max(rect[0], rect[2]));
  const y2 = round2(Math.max(rect[1], rect[3]));
  return [x1, y1, x2, y2];
}

/** Merges adjacent rects on the same horizontal text line into cleaner highlight boxes. */
export function mergeLineRects(
  rects: NormalizedRect[],
  yTolerance = 3,
  xGapTolerance = 6,
): NormalizedRect[] {
  const cleaned = rects
    .map(normalizeRect)
    .filter(([x1, y1, x2, y2]) => x2 - x1 > 0.5 && y2 - y1 > 0.5);
  if (cleaned.length <= 1) {
    return cleaned;
  }

  cleaned.sort((a, b) => (Math.abs(a[1] - b[1]) <= yTolerance ? a[0] - b[0] : a[1] - b[1]));

  const merged: NormalizedRect[] = [];
  for (const r of cleaned) {
    const prev = merged[merged.length - 1];
    if (!prev) {
      merged.push(r);
      continue;
    }
    const sameLine =
      Math.abs(prev[1] - r[1]) <= yTolerance && Math.abs(prev[3] - r[3]) <= yTolerance;
    const closeX = r[0] <= prev[2] + xGapTolerance;
    if (sameLine && closeX) {
      prev[0] = Math.min(prev[0], r[0]);
      prev[1] = Math.min(prev[1], r[1]);
      prev[2] = Math.max(prev[2], r[2]);
      prev[3] = Math.max(prev[3], r[3]);
    } else {
      merged.push(r);
    }
  }
  return merged;
}

/**
 * Generates a lexicographically sortable `sort_index` string (`pageIndex.y.x`)
 * matching `annotations.sort_index` in spec.md §5.2.
 */
export function buildSortIndex(pageIndex: number, rects: NormalizedRect[]): string {
  const page = String(Math.max(0, Math.trunc(pageIndex))).padStart(5, "0");
  const first = rects[0];
  if (!first) {
    return `${page}.00000.00000`;
  }
  const y = String(Math.max(0, Math.round(first[1] * 10))).padStart(6, "0");
  const x = String(Math.max(0, Math.round(first[0] * 10))).padStart(6, "0");
  return `${page}.${y}.${x}`;
}

function round2(n: number): number {
  return Math.round(n * 100) / 100;
}

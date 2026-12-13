import type { Locator } from "../../../api/locator";
import { mergeLineRects, normalizeRect } from "./coords";
import type { LocatorResolution, NormalizedRect, PageTextItemBox } from "./types";

const COMPACT_STRIP = /[\s\-\u00ad\ufffe]+/g;

function normalizeForMatch(input: string): string {
  return input.replace(/\s+/g, " ").trim().toLowerCase();
}

/**
 * Finds §5.6 rects matching `quote` within a single page's extracted text boxes.
 * Falls back to space-stripped matching when PDF line wraps split tokens.
 */
export function searchQuoteInPageItems(
  quote: string,
  items: readonly PageTextItemBox[],
): NormalizedRect[] {
  const needle = normalizeForMatch(quote);
  if (!needle || items.length === 0) {
    return [];
  }

  // Build normalized concatenated string and track each character's item index.
  let joined = "";
  const charToItem: number[] = [];

  for (let i = 0; i < items.length; i++) {
    const raw = items[i]!.str;
    const part = raw.replace(/\s+/g, " ").trim().toLowerCase();
    if (!part) continue;

    if (joined.length > 0) {
      joined += " ";
      charToItem.push(i);
    }
    for (let c = 0; c < part.length; c++) {
      joined += part[c]!;
      charToItem.push(i);
    }
  }

  const matchIdx = joined.indexOf(needle);
  if (matchIdx !== -1) {
    const startItem = charToItem[matchIdx]!;
    const endItem = charToItem[Math.min(charToItem.length - 1, matchIdx + needle.length - 1)]!;
    const matchedRects: NormalizedRect[] = [];
    for (let idx = startItem; idx <= endItem; idx++) {
      const box = items[idx]!;
      if (box.str.trim()) {
        matchedRects.push(box.rect);
      }
    }
    return mergeLineRects(matchedRects);
  }

  // Secondary match ignoring whitespace and hyphens (handles line breaks in PDFs,
  // including line-end hyphens that the indexed text has already rejoined).
  const compactNeedle = needle.replace(COMPACT_STRIP, "");
  if (compactNeedle.length < 4) {
    return [];
  }
  let compact = "";
  const compactToItem: number[] = [];
  for (let i = 0; i < items.length; i++) {
    const part = items[i]!.str.replace(COMPACT_STRIP, "").toLowerCase();
    for (let c = 0; c < part.length; c++) {
      compact += part[c]!;
      compactToItem.push(i);
    }
  }

  const compactIdx = compact.indexOf(compactNeedle);
  if (compactIdx === -1) {
    return [];
  }
  const startItem = compactToItem[compactIdx]!;
  const endItem = compactToItem[Math.min(compactToItem.length - 1, compactIdx + compactNeedle.length - 1)]!;
  const matchedRects: NormalizedRect[] = [];
  for (let idx = startItem; idx <= endItem; idx++) {
    const box = items[idx]!;
    if (box.str.trim()) {
      matchedRects.push(box.rect);
    }
  }
  return mergeLineRects(matchedRects);
}

/**
 * Returns 0-based candidate page indices starting at `targetPageIndex`,
 * then alternating `-1, +1, -2, +2, ...` up to `radius`.
 */
export function buildCandidatePageOrder(
  targetPageIndex: number,
  numPages: number,
  radius = 3,
): number[] {
  if (numPages <= 0) return [];
  const clamped = clampPageIndex(targetPageIndex, numPages);
  const order: number[] = [clamped];
  for (let d = 1; d <= radius; d++) {
    if (clamped - d >= 0) order.push(clamped - d);
    if (clamped + d < numPages) order.push(clamped + d);
  }
  return order;
}

/**
 * Resolves a §5.6 Locator against the currently loaded PDF attachment:
 * - Only when both `currentSha256` and `locator.sha256` are known and equal,
 *   jumps to `pageIndex` and uses `rects` (or searches `quote` on that page) as `"exact"`.
 * - When `currentSha256` is unknown or differs from `locator.sha256`, searches `quote`
 *   on `pageIndex` and adjacent pages (`"relocated"`); if not found, falls back to
 *   jumping to `pageIndex` with a warning (`spec.md §5.6`).
 */
export async function resolveLocator(
  locator: Locator,
  currentSha256: string,
  numPages: number,
  getPageItems: (pageIndex: number) => Promise<readonly PageTextItemBox[]>,
): Promise<LocatorResolution> {
  const targetPage = clampPageIndex(locator.page_index, numPages);
  const current = currentSha256.trim().toLowerCase();
  const expected = locator.sha256?.trim().toLowerCase() ?? "";
  const shaMatches = Boolean(current && expected && current === expected);

  if (shaMatches) {
    const validRects = Array.isArray(locator.rects)
      ? locator.rects
          .filter(
            (r): r is NormalizedRect =>
              Array.isArray(r) &&
              r.length >= 4 &&
              r.slice(0, 4).every((n) => typeof n === "number" && Number.isFinite(n)),
          )
          .map((r) => normalizeRect([r[0], r[1], r[2], r[3]]))
      : [];
    if (validRects.length > 0) {
      return {
        locator,
        pageIndex: targetPage,
        rects: validRects,
        status: "exact",
        warningKey: null,
      };
    }
    if (locator.quote && locator.quote.trim().length > 0) {
      const items = await getPageItems(targetPage);
      const rects = searchQuoteInPageItems(locator.quote, items);
      return {
        locator,
        pageIndex: targetPage,
        rects,
        status: "exact",
        warningKey: null,
      };
    }
    return {
      locator,
      pageIndex: targetPage,
      rects: [],
      status: "exact",
      warningKey: null,
    };
  }

  // SHA-256 mismatch: attempt quote relocation on target and adjacent pages.
  if (locator.quote && locator.quote.trim().length > 0) {
    const candidates = buildCandidatePageOrder(targetPage, numPages, 3);
    for (const candidatePage of candidates) {
      const items = await getPageItems(candidatePage);
      const rects = searchQuoteInPageItems(locator.quote, items);
      if (rects.length > 0) {
        return {
          locator,
          pageIndex: candidatePage,
          rects,
          status: "relocated",
          warningKey: "reader.locatorRelocated",
        };
      }
    }
  }

  return {
    locator,
    pageIndex: targetPage,
    rects: [],
    status: "fallback",
    warningKey: "reader.locatorMoved",
  };
}

function clampPageIndex(pageIndex: number, numPages: number): number {
  if (numPages <= 0 || !Number.isFinite(pageIndex)) return 0;
  return Math.max(0, Math.min(numPages - 1, Math.trunc(pageIndex)));
}

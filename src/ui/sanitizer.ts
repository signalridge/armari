/**
 * Strips only well-formed inline JATS/HTML markup tags while preserving ordinary
 * mathematical inequality comparisons (`n<k`, `0<p<1 and q>2`, `a<b and c>d`,
 * `Map<string, int>`) and rendering via lit-html text bindings (no innerHTML).
 */
const ALLOWED_STRIP_TAG_RE =
  /<\/?(?:jats:[a-zA-Z0-9:_-]+|i|b|u|em|strong|sub|sup|p|br|span)(?:\s+[a-zA-Z_:][a-zA-Z0-9:._-]*\s*=\s*(?:"[^"]*"|'[^']*'))*\s*\/?>/gi;

const PDF_CONTROL_OR_SOFT_HYPHEN_RE = /[\u0000-\u0008\u000B\u000C\u000E-\u001F\u007F-\u009F\u00AD\uFFFE\uFFFF]/g;

export function sanitizePaperText(raw: string | null | undefined): string {
  if (!raw) return "";
  return raw
    .replace(PDF_CONTROL_OR_SOFT_HYPHEN_RE, "")
    .replace(/<script[\s\S]*?>[\s\S]*?<\/script>/gi, "")
    .replace(/<style[\s\S]*?>[\s\S]*?<\/style>/gi, "")
    .replace(ALLOWED_STRIP_TAG_RE, "");
}

export interface HighlightSlice {
  text: string;
  mark: boolean;
}

/**
 * Splits raw snippet text by rune offsets (`[[start, end], ...]`) into
 * sanitized plain-text and marked segments without using innerHTML.
 */
export function buildHighlightSlices(
  rawText: string,
  highlights?: number[][],
): HighlightSlice[] {
  if (!rawText) return [];
  if (!highlights || highlights.length === 0) {
    return [{ text: sanitizePaperText(rawText), mark: false }];
  }
  const runes = Array.from(rawText);
  const ranges = highlights
    .filter((r) => r.length >= 2 && (r[1] ?? 0) > (r[0] ?? 0))
    .map((r) => [
      Math.max(0, r[0] ?? 0),
      Math.min(runes.length, r[1] ?? 0),
    ] as const)
    .sort((a, b) => a[0] - b[0]);

  if (ranges.length === 0) {
    return [{ text: sanitizePaperText(rawText), mark: false }];
  }

  const out: HighlightSlice[] = [];
  let cursor = 0;
  for (const [s, e] of ranges) {
    if (e <= cursor) continue;
    const start = Math.max(cursor, s);
    if (start > cursor) {
      out.push({ text: sanitizePaperText(runes.slice(cursor, start).join("")), mark: false });
    }
    out.push({ text: sanitizePaperText(runes.slice(start, e).join("")), mark: true });
    cursor = e;
  }
  if (cursor < runes.length) {
    out.push({ text: sanitizePaperText(runes.slice(cursor).join("")), mark: false });
  }
  return out;
}

/**
 * Shortens a snippet for a one-line display so the first match stays visible: the text starts
 * `lead` characters before the first highlight (with a leading ellipsis) and the highlight
 * ranges are shifted to match. Offsets are rune offsets of the original text, as the backend
 * sends them, so highlights keep covering the original characters (CJK layout gaps included).
 */
export function windowSnippetAroundHit(
  rawText: string,
  highlights: number[][] | undefined,
  lead = 24,
): { text: string; highlights: number[][] | undefined } {
  const valid = (highlights ?? []).filter((r) => r.length >= 2 && (r[1] ?? 0) > (r[0] ?? 0));
  if (valid.length === 0) return { text: rawText, highlights };
  const first = Math.min(...valid.map((r) => r[0] ?? 0));
  if (first <= lead) return { text: rawText, highlights };
  const cut = first - lead;
  const runes = Array.from(rawText);
  return {
    text: `\u2026${runes.slice(cut).join("")}`,
    highlights: valid.map((r) => [(r[0] ?? 0) - cut + 1, (r[1] ?? 0) - cut + 1]),
  };
}

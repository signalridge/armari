import type { Node } from "../../../api/ops.gen";
import { sanitizePaperText } from "../../../ui/sanitizer";
import { formatCreatorName } from "../../../ui/creators";

const CJK_WIDE_CHAR_RE = /[\p{Script=Han}\p{Script=Hiragana}\p{Script=Katakana}\p{Script=Hangul}　-〿＀-￯]/u;

/** Truncates to a visual-width budget (CJK counts as ~1.85 Latin units) without trailing separators. */
export function truncateVisualUnits(text: string, maxUnits: number): string {
  const clean = text.replace(/\s+/g, " ").trim();
  let total = 0;
  for (const ch of clean) {
    total += CJK_WIDE_CHAR_RE.test(ch) ? 1.85 : 1;
  }
  if (total <= maxUnits) return clean;
  let used = 0;
  let out = "";
  const budget = Math.max(2, maxUnits - 1.2);
  for (const ch of clean) {
    const w = CJK_WIDE_CHAR_RE.test(ch) ? 1.85 : 1;
    if (used + w > budget) break;
    out += ch;
    used += w;
  }
  return `${out.trimEnd().replace(/[\s.…·]+$/u, "")}…`;
}

/** "Vaswani et al." / "Hu & Shen" / "Hu" for the first authors of a node (empty when unknown). */
export function authorsShort(node: Pick<Node, "authors">): string {
  const names = (node.authors ?? [])
    .map((raw) => formatCreatorName({ literal: raw }))
    .filter(Boolean);
  if (names.length === 0) return "";
  const family = (full: string): string => {
    const t = full.trim();
    if (t.includes(",")) return t.split(",")[0]!.trim();
    const parts = t.split(/\s+/);
    return parts[parts.length - 1] ?? t;
  };
  if (names.length === 1) return family(names[0]!);
  if (names.length === 2) return `${family(names[0]!)} & ${family(names[1]!)}`;
  return `${family(names[0]!)} et al.`;
}

/** Family name of the first author ("" when unknown). */
export function firstAuthorFamily(node: Pick<Node, "authors">): string {
  const first = (node.authors ?? []).map((raw) => formatCreatorName({ literal: raw })).find(Boolean);
  if (!first) return "";
  const t = first.trim();
  if (t.includes(",")) return t.split(",")[0]!.trim();
  const parts = t.split(/\s+/);
  return parts[parts.length - 1] ?? t;
}

const VANCOUVER_AUTHORS = /^((?:\p{Lu}[\p{L}'’-]+ \p{Lu}{1,3}(?:, | and |,? and )?)+)\.\s+(.+)$/u;
const YEAR_ONLY = /^\(?(?:19|20)\d\d[a-z]?\)?[.,;:]?$/u;

/**
 * Best-effort title for a bibliography entry whose "title" is the raw reference string. Handles
 * "A. Author, B. Author. Title. Venue, 2019.", "Authors. 2018. Title. Venue." and the Vancouver form
 * "Vaswani A, Shazeer N. Title.": drops the leading author list (and a bare year) and the trailing
 * venue/year. Returns the input unchanged when it does not look like one.
 */
export function cleanReferenceTitle(raw: string): string {
  const text = raw.replace(/\s+/g, " ").trim();
  // A period after a lone capital letter is an initial ("Noah A. Smith"), not a sentence end.
  const split = (t: string): string[] =>
    t.split(/(?<![\s.][A-Z])(?<!^[A-Z])\.\s+(?=[A-Z0-9"“(])/u).map((p) => p.trim()).filter(Boolean);
  const looksLikeAuthors = (p: string): boolean =>
    (p.match(/,/g)?.length ?? 0) >= 1 || / and /.test(p) || /\bet al$/.test(p) || /^\p{Lu}[\p{L}'-]+ \p{Lu}\.?$/u.test(p);
  let rest: string[];
  const vancouver = VANCOUVER_AUTHORS.exec(text);
  if (vancouver) {
    rest = split(vancouver[2]!);
  } else {
    const parts = split(text);
    if (parts.length < 2 || !looksLikeAuthors(parts[0]!)) return text;
    rest = parts.slice(1);
  }
  while (rest.length > 1 && YEAR_ONLY.test(rest[0]!)) rest = rest.slice(1);
  const title = (rest[0] ?? "").replace(/,?\s*\(?(19|20)\d\d\)?[.,;:\s]*$/u, "").replace(/[.,;:\s]+$/u, "");
  return title.length >= 8 ? title : text;
}

/** True for graph nodes created from an unmatched bibliography entry (their title is the raw reference string). */
export function isUnmatchedReference(node: Pick<Node, "id">): boolean {
  return node.id.startsWith("ref:");
}

/** Title to display for a node: cleaned for unmatched references only, sanitized, with the raw string kept for tooltips. */
export function displayTitle(node: Pick<Node, "title" | "id">): { text: string; raw: string } {
  const raw = sanitizePaperText(node.title);
  if (!isUnmatchedReference(node)) return { text: raw, raw };
  return { text: cleanReferenceTitle(raw), raw };
}

/** Compact on-canvas label: "Mikolov 2013" (first-author family name + year), else a truncated title. */
export function nodeLabel(node: Pick<Node, "authors" | "year" | "title" | "id">): string {
  const who = firstAuthorFamily(node);
  if (who) return node.year ? `${who} ${node.year}` : who;
  return truncateVisualUnits(displayTitle(node).text, 24);
}

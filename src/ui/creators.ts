export interface CreatorLike {
  family?: string | null;
  given?: string | null;
  literal?: string | null;
}

const CJK_SCRIPT_OR_MARK_RE =
  /[\p{Script=Han}\p{Script=Hiragana}\p{Script=Katakana}\p{Script=Hangul}\u3005\u30FC\u309D\u309E\u30FD\u30FE]/u;
const CJK_ALLOWED_SEP_RE = /[\s·・-]/u;
const ROMAN_NUMERAL_RE = /^(?:II|III|IV|VI|VII|VIII|IX)$/;
const ALL_UPPER_WORD_RE = /^\p{Lu}{2,}$/u;

function isPureCJK(value: string): boolean {
  let hasCJK = false;
  for (const ch of value) {
    if (CJK_ALLOWED_SEP_RE.test(ch)) continue;
    if (CJK_SCRIPT_OR_MARK_RE.test(ch)) {
      hasCJK = true;
      continue;
    }
    return false;
  }
  return hasCJK;
}

function normalizeNameToken(part: string): string {
  return part
    .split(/([\s'’-]+)/u)
    .map((seg) => {
      if (ALL_UPPER_WORD_RE.test(seg) && !ROMAN_NUMERAL_RE.test(seg)) {
        const chars = Array.from(seg);
        return (chars[0] ?? "") + chars.slice(1).join("").toLowerCase();
      }
      return seg;
    })
    .join("");
}

/**
 * Formats a creator name identically to the Go formatter (internal/domain/model/creator.go):
 * - `literal` (corporate/collaboration author) is preserved verbatim.
 * - Pure CJK names (`Han`, `Hiragana`, `Katakana`, `Hangul`, iteration/prolonged marks,
 *   and optional `·`/`・`/`-` separators) render `family + given` with no space (`林知远`, `加藤メアリー`).
 * - Western and mixed-script names render `Given Family`, normalizing shouting ALL-CAPS tokens (`BEN GREEN` -> `Ben Green`).
 */
export function formatCreatorName(creator: CreatorLike): string {
  const literal = (creator.literal ?? "").trim();
  if (literal) return literal;

  const family = (creator.family ?? "").trim();
  const given = (creator.given ?? "").trim();
  if (!family && !given) return "";
  if (!given) return normalizeNameToken(family);
  if (!family) return normalizeNameToken(given);

  if (isPureCJK(family) && isPureCJK(given)) {
    return `${family}${given}`;
  }
  return `${normalizeNameToken(given)} ${normalizeNameToken(family)}`;
}

/**
 * Formats a list of creators into a comma-separated display string.
 */
export function formatCreatorList(creators: readonly CreatorLike[] | null | undefined): string {
  if (!creators || creators.length === 0) return "";
  return creators
    .map(formatCreatorName)
    .filter(Boolean)
    .join(", ");
}

/**
 * Converts shouting ALL-CAPS or title-cased academic paper titles into clean sentence case,
 * capitalizing the leading letter and the first word following `: ` or `— `.
 */
export function toSentenceCaseTitle(raw: string): string {
  const trimmed = raw.trim().replace(/\s+/g, " ");
  if (!trimmed) return "";
  const lowered = trimmed.toLowerCase();
  return lowered.replace(/(^\p{Ll}|[:—]\s+\p{Ll})/gu, (m) => m.toUpperCase());
}

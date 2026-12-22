/** How a copied citation key is written, so it can be pasted straight into a manuscript. */
export type CitationKeyFormat = "plain" | "latex" | "pandoc";

export const CITATION_KEY_FORMATS: readonly CitationKeyFormat[] = ["plain", "latex", "pandoc"];

const STORAGE_KEY = "armari.cite.keyFormat";

export function readStoredKeyFormat(): CitationKeyFormat {
  try {
    const saved = localStorage.getItem(STORAGE_KEY);
    return CITATION_KEY_FORMATS.find((f) => f === saved) ?? "plain";
  } catch {
    return "plain";
  }
}

export function writeStoredKeyFormat(format: CitationKeyFormat): void {
  try {
    localStorage.setItem(STORAGE_KEY, format);
  } catch {
    // Storage is unavailable in restricted contexts; the choice then lasts for this window only.
  }
}

export function formatCitationKey(key: string, format: CitationKeyFormat): string {
  if (format === "latex") return `\\cite{${key}}`;
  if (format === "pandoc") return `[@${key}]`;
  return key;
}

/** A quote followed by its source: the LaTeX or Pandoc citation with the page it is on. */
export function formatQuote(text: string, key: string, page: string, format: CitationKeyFormat): string {
  const quote = text.replace(/\s+/g, " ").trim();
  if (format === "latex") return `\`\`${quote}'' \\cite[p.~${page}]{${key}}`;
  return `“${quote}” [@${key}, p. ${page}]`;
}

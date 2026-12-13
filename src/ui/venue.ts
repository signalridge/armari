export interface VenueBadgeDisplay {
  text: string;
  tooltip: string;
}

const ARXIV_BOILERPLATE_RE = /^(?:arXiv\s+preprint(?:\s+arXiv:\S+)?|arXiv:\S+|CoRR)$/i;

export function cleanVenueName(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return "";
  if (ARXIV_BOILERPLATE_RE.test(trimmed)) {
    return "arXiv";
  }
  return trimmed;
}

/**
 * Formats a concise UI-font venue + year badge while preserving the full raw venue in `tooltip`.
 */
export function formatVenueBadge(
  venue?: string | null,
  venueShort?: string | null,
  year?: number | null,
): VenueBadgeDisplay {
  const rawVenue = (venue ?? "").trim();
  const shortVenue = (venueShort ?? "").trim();
  const preferred = cleanVenueName(shortVenue || rawVenue);
  const yearStr = typeof year === "number" && year > 0 ? String(year) : "";
  const embedsYear = (s: string): boolean =>
    Boolean(yearStr && s && new RegExp(`(?:^|\\D)${yearStr}(?:$|\\D)`).test(s));
  const text = [preferred, embedsYear(preferred) ? "" : yearStr].filter(Boolean).join(" ");
  const fullVenue = rawVenue || shortVenue;
  const tooltip = [fullVenue, embedsYear(fullVenue) ? "" : yearStr].filter(Boolean).join(" · ");
  return { text, tooltip: tooltip || text };
}

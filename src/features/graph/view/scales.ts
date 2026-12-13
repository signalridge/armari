/** Pure visual scales for the citation graph: node radius, year colour ramp, log citation axis. */

export const RADIUS_MAX = 17;

/** Smallest radius of an in-library paper and of a seed, so hubs always outrank leaf references. */
export const HUB_RADIUS_MIN = 8;
export const SEED_RADIUS_MIN = 10;
/** Radius of an external reference with a single link and no metadata worth showing. */
export const LEAF_RADIUS = 3.5;

export interface RadiusInput {
  citations: number;
  /** Links to other nodes inside the current graph. */
  degree: number;
  inLibrary: boolean;
  isSeed: boolean;
}

/** Importance score: the larger of provider citations and local degree. */
export function importanceOf(n: Pick<RadiusInput, "citations" | "degree">): number {
  return Math.max(0, n.citations, n.degree);
}

/** External leaf: a single link, no meaningful citation data, not a seed. */
export function isLeaf(n: RadiusInput): boolean {
  return !n.inLibrary && !n.isSeed && n.degree <= 1 && n.citations <= 1;
}

/**
 * Radius from importance: in-library papers and seeds are always the largest tier,
 * degree-1 externals are tiny, everything else scales with sqrt(importance).
 */
export function nodeRadius(n: RadiusInput, refMax: number): number {
  if (isLeaf(n)) return LEAF_RADIUS;
  const t = Math.min(1, Math.sqrt(importanceOf(n) / Math.max(1, refMax)));
  const r = 5 + (RADIUS_MAX - 5) * t;
  if (n.isSeed) return Math.max(SEED_RADIUS_MIN, r);
  if (n.inLibrary) return Math.max(HUB_RADIUS_MIN, r);
  return r;
}

/** Local degree per node id (distinct undirected links inside the given edge list). */
export function localDegrees(edges: ReadonlyArray<{ citingId: string; citedId: string }>): Map<string, number> {
  const seen = new Set<string>();
  const deg = new Map<string, number>();
  for (const e of edges) {
    if (e.citingId === e.citedId) continue;
    const key = e.citingId < e.citedId ? `${e.citingId}|${e.citedId}` : `${e.citedId}|${e.citingId}`;
    if (seen.has(key)) continue;
    seen.add(key);
    deg.set(e.citingId, (deg.get(e.citingId) ?? 0) + 1);
    deg.set(e.citedId, (deg.get(e.citedId) ?? 0) + 1);
  }
  return deg;
}

/**
 * Colour range of the year ramp: a lone ancient reference must not wash every other node to one end,
 * so the lower bound is the 10th percentile minus a 3-year margin (older years clamp to the first stop).
 */
export function yearRange(years: readonly number[]): { minYear: number; maxYear: number } {
  if (years.length === 0) return { minYear: 0, maxYear: 0 };
  const sorted = [...years].sort((a, b) => a - b);
  const q10 = sorted[Math.floor((sorted.length - 1) * 0.1)]!;
  return { minYear: Math.max(sorted[0]!, q10 - 3), maxYear: sorted[sorted.length - 1]! };
}

export interface YearScale {
  minYear: number;
  maxYear: number;
  /** True when some years lie below `minYear` and share the first ramp stop. */
  clampedBelow: boolean;
  /** Ramp position (0..1) of a year; null when the year is unknown. */
  t(year: number | null | undefined): number | null;
}

/**
 * Year -> ramp position. Half linear over the robust range, half rank-based (mid-rank of the year's
 * share of all dated nodes), so papers clustered in a few recent years still spread across the ramp.
 */
export function yearScale(years: readonly number[]): YearScale {
  const { minYear, maxYear } = yearRange(years);
  const sorted = [...years].sort((a, b) => a - b);
  const n = sorted.length;
  const rank = (year: number): number => {
    let below = 0;
    let equal = 0;
    for (const y of sorted) {
      if (y < year) below++;
      else if (y === year) equal++;
    }
    return n === 0 ? 1 : (below + equal / 2) / n;
  };
  const cache = new Map<number, number>();
  return {
    minYear,
    maxYear,
    clampedBelow: n > 0 && sorted[0]! < minYear,
    t(year) {
      const lin = yearT(year, minYear, maxYear);
      if (lin === null || typeof year !== "number") return null;
      if (maxYear <= minYear) return 1;
      let r = cache.get(year);
      if (r === undefined) {
        r = rank(year);
        cache.set(year, r);
      }
      return 0.5 * lin + 0.5 * r;
    },
  };
}

/** Position of `year` inside [minYear, maxYear] as 0..1 (0 = oldest, 1 = newest); unknown years map to null. */
export function yearT(year: number | null | undefined, minYear: number, maxYear: number): number | null {
  if (typeof year !== "number" || !Number.isFinite(year)) return null;
  if (maxYear <= minYear) return 1;
  return Math.min(1, Math.max(0, (year - minYear) / (maxYear - minYear)));
}

export interface Rgb {
  r: number;
  g: number;
  b: number;
}

/** Parses `#rgb` / `#rrggbb` into 0..255 channels; returns null for anything else. */
export function parseHex(hex: string): Rgb | null {
  const h = hex.trim().replace(/^#/, "");
  const full = h.length === 3 ? [...h].map((c) => c + c).join("") : h;
  if (!/^[0-9a-fA-F]{6}$/.test(full)) return null;
  return {
    r: Number.parseInt(full.slice(0, 2), 16),
    g: Number.parseInt(full.slice(2, 4), 16),
    b: Number.parseInt(full.slice(4, 6), 16),
  };
}

function toHex(v: number): string {
  return Math.round(Math.min(255, Math.max(0, v))).toString(16).padStart(2, "0");
}

/** Linear interpolation across ramp stops (t in 0..1); stops must contain at least one valid colour. */
export function rampColor(stops: readonly string[], t: number): string {
  const parsed = stops.map(parseHex).filter((x): x is Rgb => x !== null);
  if (parsed.length === 0) return "#808080";
  if (parsed.length === 1) return `#${toHex(parsed[0]!.r)}${toHex(parsed[0]!.g)}${toHex(parsed[0]!.b)}`;
  const clamped = Math.min(1, Math.max(0, t));
  const pos = clamped * (parsed.length - 1);
  const i = Math.min(parsed.length - 2, Math.floor(pos));
  const f = pos - i;
  const a = parsed[i]!;
  const b = parsed[i + 1]!;
  return `#${toHex(a.r + (b.r - a.r) * f)}${toHex(a.g + (b.g - a.g) * f)}${toHex(a.b + (b.b - a.b) * f)}`;
}

/** log10(1 + citations): zero citations sit on the baseline, and the axis never takes log(0). */
export function logCitations(citationCount: number | null | undefined): number {
  return Math.log10(1 + Math.max(0, citationCount ?? 0));
}

/** Round "nice" year gridline ticks covering [minYear, maxYear] with at most `maxTicks` entries. */
export function yearTicks(minYear: number, maxYear: number, maxTicks = 8): number[] {
  const span = Math.max(1, maxYear - minYear);
  const steps = [1, 2, 5, 10, 20, 25, 50];
  const step = steps.find((s) => span / s <= maxTicks) ?? 100;
  const first = Math.ceil(minYear / step) * step;
  const out: number[] = [];
  for (let y = first; y <= maxYear; y += step) out.push(y);
  return out;
}

/** 1-3-10-30 value ticks (0 first) up to just above the maximum, as raw counts. */
export function citationTicks(maxValue: number): number[] {
  const out = [0];
  const limit = Math.max(3, maxValue * 1.05);
  for (let decade = 1; decade <= limit * 10; decade *= 10) {
    for (const m of [1, 3]) {
      const v = decade * m;
      if (v <= limit) out.push(v);
    }
  }
  return out;
}

/** Edge stroke width from the available relation strength (influential flag + citation contexts). */
export function edgeWidth(edge: { isInfluential?: boolean; contexts?: string[] }): number {
  const ctx = Math.min(3, edge.contexts?.length ?? 0);
  return 0.7 + ctx * 0.25 + (edge.isInfluential ? 0.6 : 0);
}

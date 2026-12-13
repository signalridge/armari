import { rampColor } from "./scales";

/** Resolved design-token colours the canvas needs (canvas cannot use CSS variables directly). */
export interface GraphTheme {
  /** Year ramp stops, oldest first. */
  ramp: string[];
  bg: string;
  surface: string;
  ink: string;
  inkSecondary: string;
  inkMuted: string;
  line: string;
  lineStrong: string;
  accent: string;
  accentSoft: string;
  warn: string;
  fontFamily: string;
  /** Cache key: changes whenever the theme or locale typography could have changed. */
  key: string;
}

const FALLBACK: GraphTheme = {
  ramp: ["#009D9E", "#008BB9", "#4573C0", "#6F5FB4", "#894D97", "#973F6E"],
  bg: "#FFFFFF",
  surface: "#FFFFFF",
  ink: "#312F2A",
  inkSecondary: "#5B5851",
  inkMuted: "#625F58",
  line: "#E5E2DB",
  lineStrong: "#C9C5BB",
  accent: "#6E1F36",
  accentSoft: "rgba(110, 31, 54, 0.1)",
  warn: "#785E00",
  fontFamily: "system-ui, sans-serif",
  key: "fallback",
};

/** Reads the current theme tokens from `el`'s computed style. */
export function readGraphTheme(el: Element | null = typeof document === "undefined" ? null : document.documentElement): GraphTheme {
  if (!el || typeof getComputedStyle !== "function") return FALLBACK;
  const cs = getComputedStyle(el);
  const v = (name: string, fb: string): string => cs.getPropertyValue(name).trim() || fb;
  const ramp = [1, 2, 3, 4, 5, 6].map((i) => v(`--graph-year-${i}`, FALLBACK.ramp[i - 1]!));
  return {
    ramp,
    bg: v("--bg-stage", FALLBACK.bg),
    surface: v("--bg-surface", FALLBACK.surface),
    ink: v("--ink-primary", FALLBACK.ink),
    inkSecondary: v("--ink-secondary", FALLBACK.inkSecondary),
    inkMuted: v("--ink-muted", FALLBACK.inkMuted),
    line: v("--line-subtle", FALLBACK.line),
    lineStrong: v("--line-strong", FALLBACK.lineStrong),
    accent: v("--accent", FALLBACK.accent),
    accentSoft: v("--accent-soft", FALLBACK.accentSoft),
    warn: v("--warn", FALLBACK.warn),
    fontFamily: cs.fontFamily || FALLBACK.fontFamily,
    key: `${document.documentElement.dataset.appearance ?? ""}|${document.documentElement.lang}|${ramp[0]}|${ramp[5]}|${cs.fontFamily}`,
  };
}

/** Ramp colour for a node's normalised year (null = unknown year, neutral). */
export function yearColor(theme: GraphTheme, t: number | null): string {
  return t === null ? theme.inkMuted : rampColor(theme.ramp, t);
}

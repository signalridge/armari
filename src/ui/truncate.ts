import { html, nothing, type TemplateResult } from "lit-html";

export type TruncateLines = 1 | 2 | 3;
export type TruncateMode = "end" | "middle";

export interface TruncateProps {
  /** Text content to display and truncate if it exceeds available space. */
  text: string;
  /** Number of visible lines before clipping with an ellipsis (default 1, applies to "end" mode). */
  lines?: TruncateLines;
  /** Truncation strategy: "end" (CSS ellipsis) or "middle" (JS head…tail, never RTL hack). */
  mode?: TruncateMode;
  /** Maximum character budget when `mode === "middle"` (default 32). */
  maxChars?: number;
  /** Tooltip text exposed on hover; defaults to full `text` when omitted. */
  title?: string;
  /** HTML element tag to render (default "span"). */
  as?: "span" | "div" | "p";
  /** Render in monospace font with tabular numerals. */
  mono?: boolean;
  /** Optional text direction attribute (e.g. "auto"). */
  dir?: "auto" | "ltr";
  /** Additional CSS class names. */
  className?: string;
}

/**
 * Truncates long paths, hashes, or similarly prefixed folder names in the middle
 * while preserving both leading context and trailing disambiguating tokens.
 * Never uses CSS `direction: rtl` so BiDi ordering stays intact.
 */
export function formatMiddleEllipsis(text: string, maxChars = 32): string {
  const chars = Array.from(text);
  const limit = Math.max(5, Math.trunc(maxChars));
  if (chars.length <= limit) return text;
  const keep = limit - 1;
  const headLen = Math.ceil(keep * 0.55);
  const tailLen = keep - headLen;
  return `${chars.slice(0, headLen).join("")}…${chars.slice(chars.length - tailLen).join("")}`;
}

/**
 * Renders text that clips cleanly with an ellipsis (end or middle) and always
 * preserves a full-text `title` tooltip so truncated strings remain discoverable.
 */
export function truncate(props: TruncateProps): TemplateResult {
  const mode = props.mode ?? "end";
  const lines = mode === "middle" ? 1 : (props.lines ?? 1);
  const display = mode === "middle" ? formatMiddleEllipsis(props.text, props.maxChars ?? 32) : props.text;
  const tooltip = props.title ?? props.text;
  const clampClass = lines === 1 ? "ui-truncate-1" : `ui-truncate-clamp ui-truncate-${lines}`;
  const monoClass = props.mono ? "mono" : "";
  const cls = `ui-truncate ${clampClass} ${monoClass} ${props.className ?? ""}`.trim();

  if (props.as === "div") {
    return html`<div class=${cls} dir=${props.dir ?? nothing} title=${tooltip || nothing}>${display}</div>`;
  }
  if (props.as === "p") {
    return html`<p class=${cls} dir=${props.dir ?? nothing} title=${tooltip || nothing}>${display}</p>`;
  }
  return html`<span class=${cls} dir=${props.dir ?? nothing} title=${tooltip || nothing}>${display}</span>`;
}

/** Alias matching `components.md` §3.1 (`truncateText`). */
export const truncateText = truncate;

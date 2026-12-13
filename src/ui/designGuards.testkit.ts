import { readdirSync, readFileSync, statSync } from "node:fs";
import { relative, resolve } from "node:path";

export interface CssAllowlistRule {
  id: string;
  reason: string;
  matches: (relPath: string, property: string, value: string, rawLine: string) => boolean;
}

export interface CssViolation {
  file: string;
  line: number;
  kind: "raw-color" | "raw-spacing-px" | "raw-radius-px";
  property: string;
  value: string;
}

export interface ViewMarkupViolation {
  file: string;
  line: number;
  className: string;
}

/**
 * Explicitly justified exceptions to the CSS token guard.
 * Every exception must document a concrete technical reason.
 */
export const CSS_TOKEN_ALLOWLIST: readonly CssAllowlistRule[] = [
  {
    id: "os-titlebar-inset-fallback",
    reason: "macOS traffic lights and Windows caption buttons require a physical pixel minimum inside max(..., var(--mygo-titlebar-inset-*))",
    matches: (_file, _prop, value) => value.includes("--mygo-titlebar-inset-"),
  },
  {
    id: "zero-px-length",
    reason: "0px is equivalent to unitless 0 and does not encode a magic spacing or radius size",
    matches: (_file, _prop, value) => {
      const pxMatches = value.match(/-?\d+(?:\.\d+)?px\b/g);
      return Boolean(pxMatches && pxMatches.every((m) => Number.parseFloat(m) === 0));
    },
  },
];

const SPACING_PROPS = new Set([
  "margin",
  "margin-top",
  "margin-bottom",
  "margin-left",
  "margin-right",
  "margin-block",
  "margin-block-start",
  "margin-block-end",
  "margin-inline",
  "margin-inline-start",
  "margin-inline-end",
  "padding",
  "padding-top",
  "padding-bottom",
  "padding-left",
  "padding-right",
  "padding-block",
  "padding-block-start",
  "padding-block-end",
  "padding-inline",
  "padding-inline-start",
  "padding-inline-end",
  "gap",
  "row-gap",
  "column-gap",
]);

const RADIUS_PROPS = new Set([
  "border-radius",
  "border-top-left-radius",
  "border-top-right-radius",
  "border-bottom-left-radius",
  "border-bottom-right-radius",
  "border-start-start-radius",
  "border-start-end-radius",
  "border-end-start-radius",
  "border-end-end-radius",
]);

const RAW_COLOR_RE = /#[0-9a-fA-F]{3,8}\b|\b(?:rgba?|hsla?)\s*\(/;
const NON_ZERO_PX_RE = /-?(?:0?\.[1-9]\d*|[1-9]\d*(?:\.\d+)?)px\b/;

/** Strips CSS block comments while preserving line count so line numbers stay accurate. */
function stripCssCommentsPreserveLines(css: string): string {
  return css.replace(/\/\*[\s\S]*?\*\//g, (match) => match.replace(/[^\n]/g, " "));
}

/**
 * Scans a CSS file outside `tokens.css` for raw px/hex violations on spacing,
 * color, and border-radius declarations. Parses declarations across newlines,
 * brace boundaries, and nested `@layer` / `@media` / `@container` rules so
 * multi-line and single-line `@`-prefixed declarations cannot bypass the guard.
 */
export function scanCssTokenViolations(css: string, relPath: string): CssViolation[] {
  const cleaned = stripCssCommentsPreserveLines(css);
  const violations: CssViolation[] = [];

  // Precompute 1-based line numbers for each character offset via newline indices.
  const lineStarts: number[] = [0];
  for (let i = 0; i < cleaned.length; i++) {
    if (cleaned.charCodeAt(i) === 10) {
      lineStarts.push(i + 1);
    }
  }
  const lineOfOffset = (offset: number): number => {
    let lo = 0;
    let hi = lineStarts.length - 1;
    while (lo < hi) {
      const mid = (lo + hi + 1) >> 1;
      if (lineStarts[mid]! <= offset) lo = mid;
      else hi = mid - 1;
    }
    return lo + 1;
  };

  const inspectStatement = (start: number, end: number): void => {
    let lead = start;
    while (lead < end && /\s/.test(cleaned[lead]!)) lead++;
    if (lead >= end) return;
    const rawStmt = cleaned.slice(lead, end).trim();
    if (!rawStmt || rawStmt.startsWith("@")) return;

    const m = /^([a-z-]+)\s*:\s*([\s\S]+)$/i.exec(rawStmt);
    if (!m) return;

    const prop = (m[1] ?? "").toLowerCase();
    const val = (m[2] ?? "").replace(/\s+/g, " ").trim();
    if (!prop || !val || prop.startsWith("--")) return;

    const allowlisted = CSS_TOKEN_ALLOWLIST.some((rule) =>
      rule.matches(relPath, prop, val, rawStmt),
    );
    if (allowlisted) return;

    const line = lineOfOffset(lead);

    if (RAW_COLOR_RE.test(val)) {
      violations.push({
        file: relPath,
        line,
        kind: "raw-color",
        property: prop,
        value: val,
      });
    }

    if (SPACING_PROPS.has(prop) && NON_ZERO_PX_RE.test(val)) {
      violations.push({
        file: relPath,
        line,
        kind: "raw-spacing-px",
        property: prop,
        value: val,
      });
    }

    if (RADIUS_PROPS.has(prop) && NON_ZERO_PX_RE.test(val)) {
      violations.push({
        file: relPath,
        line,
        kind: "raw-radius-px",
        property: prop,
        value: val,
      });
    }
  };

  let stmtStart = 0;
  let parenDepth = 0;
  let quote: string | null = null;

  for (let i = 0; i < cleaned.length; i++) {
    const ch = cleaned[i]!;
    if (quote) {
      if (ch === "\\") {
        i += 1; // skip escaped char
      } else if (ch === quote) {
        quote = null;
      }
      continue;
    }
    if (ch === '"' || ch === "'") {
      quote = ch;
      continue;
    }
    if (ch === "(") {
      parenDepth += 1;
      continue;
    }
    if (ch === ")") {
      if (parenDepth > 0) parenDepth -= 1;
      continue;
    }
    if (parenDepth > 0) continue;

    if (ch === "{") {
      // Everything before `{` is a selector or at-rule prelude, never a declaration.
      stmtStart = i + 1;
    } else if (ch === ";" || ch === "}") {
      inspectStatement(stmtStart, i);
      stmtStart = i + 1;
    }
  }

  return violations;
}

const AD_HOC_ROW_CLASS_RE =
  /^(?:sg-|prop-|[a-z0-9-]*?(?:^|-)(?:row|rows|list|item|items|entry|entries|card|cards|slot|slots|field|fields|prop|props|group|groups|tab|tabs)(?:-|$))/i;

/** Extracts all `.ui-*` class tokens referenced or declared in a CSS source string. */
export function extractUiClassesFromCss(css: string): Set<string> {
  const cleaned = stripCssCommentsPreserveLines(css);
  const classes = new Set<string>();
  const re = /\.(ui-[a-zA-Z0-9_-]+)/g;
  let m: RegExpExecArray | null;
  while ((m = re.exec(cleaned)) !== null) {
    if (m[1]) classes.add(m[1]);
  }
  return classes;
}

/**
 * Scans a TypeScript view file for ad-hoc list/row/entry/card/slot/field/prop/group/tab
 * CSS classes outside the `ui-*` design-system namespace (and flags any fake `ui-*`
 * class not declared in `primitives*.css` when `knownUiClasses` is supplied).
 */
export function scanViewAdHocRowClasses(
  tsSource: string,
  relPath: string,
  knownUiClasses?: ReadonlySet<string>,
): ViewMarkupViolation[] {
  const lines = tsSource.split("\n");
  const violations: ViewMarkupViolation[] = [];

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i] ?? "";
    // Match class="..." attributes in lit-html templates.
    const classAttrRe = /\bclass="([^"]*)"/g;
    let attrMatch: RegExpExecArray | null;
    while ((attrMatch = classAttrRe.exec(line)) !== null) {
      const rawAttr = attrMatch[1] ?? "";
      // Strip template interpolation expressions `${...}` before splitting static class names.
      const withoutExpr = rawAttr.replace(/\$\{[^}]*\}/g, " ");
      const tokens = withoutExpr.split(/\s+/).filter(Boolean);
      for (const token of tokens) {
        if (token.startsWith("ui-")) {
          if (knownUiClasses && !knownUiClasses.has(token)) {
            violations.push({
              file: relPath,
              line: i + 1,
              className: token,
            });
          }
          continue;
        }
        if (AD_HOC_ROW_CLASS_RE.test(token)) {
          violations.push({
            file: relPath,
            line: i + 1,
            className: token,
          });
        }
      }
    }
  }

  return violations;
}

/** Recursively lists files matching a predicate under `dir`, returning repo-relative POSIX paths. */
export function walkFiles(
  rootDir: string,
  subDir: string,
  predicate: (relPath: string) => boolean,
): string[] {
  const absDir = resolve(rootDir, subDir);
  const results: string[] = [];

  function visit(dir: string): void {
    for (const entry of readdirSync(dir)) {
      const abs = resolve(dir, entry);
      const st = statSync(abs);
      if (st.isDirectory()) {
        visit(abs);
      } else {
        const rel = relative(rootDir, abs).replace(/\\/g, "/");
        if (predicate(rel)) {
          results.push(rel);
        }
      }
    }
  }

  visit(absDir);
  return results.sort();
}

/** Computes WCAG 2.1 relative luminance for a 6-digit `#RRGGBB` hex color. */
export function relativeLuminance(hex: string): number {
  const m = /^#([0-9a-fA-F]{6})$/.exec(hex.trim());
  if (!m) {
    throw new Error(`Expected #RRGGBB hex color, got: ${hex}`);
  }
  const n = Number.parseInt(m[1]!, 16);
  const channels = [(n >> 16) & 0xff, (n >> 8) & 0xff, n & 0xff].map((c) => {
    const s = c / 255;
    return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * channels[0]! + 0.7152 * channels[1]! + 0.0722 * channels[2]!;
}

/** Computes WCAG 2.1 contrast ratio between two `#RRGGBB` hex colors. */
export function contrastRatio(hexA: string, hexB: string): number {
  const l1 = relativeLuminance(hexA);
  const l2 = relativeLuminance(hexB);
  const lighter = Math.max(l1, l2);
  const darker = Math.min(l1, l2);
  return (lighter + 0.05) / (darker + 0.05);
}

/** Extracts all custom property names (`--foo`) declared in a CSS source string. */
export function extractDefinedCssVars(css: string): Set<string> {
  const cleaned = stripCssCommentsPreserveLines(css);
  const defined = new Set<string>();
  const re = /(--[a-zA-Z0-9_-]+)\s*:/g;
  let m: RegExpExecArray | null;
  while ((m = re.exec(cleaned)) !== null) {
    if (m[1]) defined.add(m[1]);
  }
  return defined;
}

export interface UndefinedCssVarViolation {
  file: string;
  line: number;
  varName: string;
}

/**
 * Scans CSS for `var(--name)` references lacking a fallback whose `--name` is
 * neither defined in `knownVars` nor in `allowlistedPrefixes`.
 */
export function scanUndefinedCssVars(
  css: string,
  relPath: string,
  knownVars: ReadonlySet<string>,
  allowlistedPrefixes: readonly string[] = ["--mygo-"],
): UndefinedCssVarViolation[] {
  const cleaned = stripCssCommentsPreserveLines(css);
  const localDefs = extractDefinedCssVars(cleaned);
  const lines = cleaned.split("\n");
  const violations: UndefinedCssVarViolation[] = [];
  const varRe = /var\(\s*(--[a-zA-Z0-9_-]+)\s*(,)?/g;

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i] ?? "";
    let m: RegExpExecArray | null;
    while ((m = varRe.exec(line)) !== null) {
      const name = m[1] ?? "";
      const hasFallback = Boolean(m[2]);
      if (!name || hasFallback) continue;
      if (knownVars.has(name) || localDefs.has(name)) continue;
      if (allowlistedPrefixes.some((p) => name.startsWith(p))) continue;
      violations.push({ file: relPath, line: i + 1, varName: name });
    }
  }
  return violations;
}

/** Helper to read UTF-8 text relative to repo root. */
export function readRepoFile(rootDir: string, relPath: string): string {
  return readFileSync(resolve(rootDir, relPath), "utf8");
}

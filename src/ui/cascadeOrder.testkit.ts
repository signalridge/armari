import { existsSync, readFileSync, statSync } from "node:fs";
import path from "node:path";

/**
 * Cascade-order analysis for the bundled stylesheets.
 *
 * Every stylesheet shares the `features` layer, so equal-specificity rules in different files are
 * ordered by bundle order, which is module evaluation order (post-order walk of the static import
 * graph from main.ts; Vite emits one CSS chunk). A responsive override (`@media` / `@container`) that
 * lands before its base rule silently loses to it, so `findOverrideBeforeBase` reports those pairs.
 */

export interface CssDecl {
  file: string;
  /** Position in bundle order (file order, then source order). */
  pos: number;
  layer: string;
  /** Enclosing @media / @container / @supports preludes (empty = base context). */
  ctx: string[];
  selector: string;
  prop: string;
  line: number;
}

export interface OrderViolation {
  selector: string;
  prop: string;
  override: string;
  base: string;
}

const IMPORT_RE =
  /(?:^|\n)\s*(?:import|export)\b(?!\s+type\b)[^"';]*?\bfrom\s*["'](\.[^"']*)["']|(?:^|\n)\s*import\s*["'](\.[^"']*)["']/g;

function resolveModule(from: string, spec: string): string | null {
  const target = path.join(path.dirname(from), spec);
  for (const c of [target, target + ".ts", path.join(target, "index.ts")]) {
    if (existsSync(c) && statSync(c).isFile()) return c;
  }
  return null;
}

/** CSS files in the order the bundler emits them for the production entry (src/main.ts). */
export function cssBundleOrder(srcRoot: string, entry = "main.ts"): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  const visit = (file: string) => {
    if (seen.has(file)) return;
    seen.add(file);
    if (file.endsWith(".css")) {
      out.push(file);
      return;
    }
    const text = readFileSync(file, "utf8");
    for (const m of text.matchAll(IMPORT_RE)) {
      const dep = resolveModule(file, (m[1] ?? m[2])!);
      if (dep) visit(dep);
    }
  };
  visit(path.join(srcRoot, entry));
  return out;
}

/** Splits `text` on `sep` outside parentheses and quotes. */
function splitTop(text: string, sep: string): string[] {
  const parts: string[] = [];
  let depth = 0;
  let quote = "";
  let cur = "";
  for (const ch of text) {
    if (quote) {
      if (ch === quote) quote = "";
    } else if (ch === '"' || ch === "'") quote = ch;
    else if (ch === "(") depth++;
    else if (ch === ")") depth--;
    else if (ch === sep && depth === 0) {
      parts.push(cur);
      cur = "";
      continue;
    }
    cur += ch;
  }
  parts.push(cur);
  return parts;
}

/** Flattens one stylesheet into (layer, context, selector, property) declarations. */
export function parseCssDecls(css: string, file: string, startPos: number): CssDecl[] {
  const text = css.replace(/\/\*[\s\S]*?\*\//g, (c) => c.replace(/[^\n]/g, " "));
  const decls: CssDecl[] = [];
  type Frame = { kind: "layer" | "ctx" | "rule" | "skip"; prelude: string };
  const stack: Frame[] = [];
  let buf = "";
  let line = 1;
  let pos = startPos;
  const emit = (declText: string) => {
    const idx = declText.indexOf(":");
    if (idx < 0) return;
    const prop = declText.slice(0, idx).trim();
    if (!prop || prop.startsWith("--")) return;
    const rule = stack[stack.length - 1];
    if (!rule || rule.kind !== "rule" || stack.some((f) => f.kind === "skip")) return;
    const layer = stack.find((f) => f.kind === "layer")?.prelude ?? "";
    const ctx = stack.filter((f) => f.kind === "ctx").map((f) => f.prelude);
    for (const sel of splitTop(rule.prelude, ",")) {
      decls.push({ file, pos: pos++, layer, ctx, selector: sel.trim().replace(/\s+/g, " "), prop, line });
    }
  };
  for (const ch of text) {
    if (ch === "\n") line++;
    if (ch === "{") {
      const prelude = buf.trim().replace(/\s+/g, " ");
      buf = "";
      if (prelude.startsWith("@layer")) stack.push({ kind: "layer", prelude: prelude.slice(6).trim() });
      else if (/^@(media|container|supports)\b/.test(prelude)) stack.push({ kind: "ctx", prelude });
      else if (prelude.startsWith("@")) stack.push({ kind: "skip", prelude });
      else stack.push({ kind: "rule", prelude });
    } else if (ch === "}") {
      if (buf.trim()) emit(buf);
      buf = "";
      stack.pop();
    } else if (ch === ";") {
      emit(buf);
      buf = "";
    } else buf += ch;
  }
  return decls;
}

const conflicts = (a: string, b: string) => a === b || a.startsWith(b + "-") || b.startsWith(a + "-");

/**
 * Pairs where a responsive override (inside @media / @container) of selector S is emitted BEFORE a
 * base declaration of S in the same layer that touches the same property (shorthand included).
 */
export function findOverrideBeforeBase(srcRoot: string, entry = "main.ts"): OrderViolation[] {
  let pos = 0;
  const all: CssDecl[] = [];
  for (const file of cssBundleOrder(srcRoot, entry)) {
    const decls = parseCssDecls(readFileSync(file, "utf8"), path.relative(srcRoot, file).split(path.sep).join("/"), pos);
    pos += decls.length;
    all.push(...decls);
  }
  const bySelector = new Map<string, CssDecl[]>();
  for (const d of all) {
    const k = `${d.layer}\u0000${d.selector}`;
    if (!bySelector.has(k)) bySelector.set(k, []);
    bySelector.get(k)!.push(d);
  }
  const found = new Map<string, OrderViolation>();
  for (const group of bySelector.values()) {
    for (const o of group) {
      if (o.ctx.length === 0) continue;
      for (const b of group) {
        if (b.ctx.length !== 0 || b.pos < o.pos || !conflicts(o.prop, b.prop)) continue;
        const key = `${o.selector}|${o.prop}|${b.prop}|${o.file}|${b.file}`;
        found.set(key, {
          selector: o.selector,
          prop: o.prop,
          override: `${o.file}:${o.line} ${o.ctx.join(" ")}`,
          base: `${b.file}:${b.line} (${b.prop})`,
        });
      }
    }
  }
  return [...found.values()];
}

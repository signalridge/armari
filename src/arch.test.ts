import { describe, expect, test } from "bun:test";
import { existsSync, readdirSync, readFileSync, statSync } from "node:fs";
import path from "node:path";

/**
 * Frontend dependency direction (docs/architecture.md §4):
 *
 *   api, i18n, ui  <-  shell  <-  features/*  <-  main
 *
 * - api, i18n and ui are foundations and import neither shell, features nor main.
 * - shell imports foundations; it reaches into a feature only through that feature's entry points
 *   and only for the pairs listed in SHELL_FEATURE_DEBT (frozen; remove entries, never add).
 * - a feature imports foundations, shell and its own modules; another feature only through that
 *   feature's entry points, never its internals. Entry points are `index.ts` and `state/index.ts`;
 *   state modules import the state-only entry so that a state import never evaluates a view module
 *   (views register reset hooks on shell/app at load time, which would hit an import cycle).
 * - nothing imports main.ts. Tests (*.test.ts) and testkits (*.testkit.ts) are exempt from production layer checks,
 *   and production modules may never import *.testkit.ts or *.test.ts.
 * - src/app/ holds the main-layer action handlers (docs/architecture.md §4); layerOf() classes it with
 *   main.ts, so it may import everything below.
 */

const SRC = path.resolve(import.meta.dir);
const REPO = path.resolve(SRC, "..");

/**
 * shell module -> feature indexes it may import. The shell frame composes the feature views, so
 * these edges exist today; removing them needs a view registry (a behaviour change, not a move).
 */
const SHELL_FEATURE_DEBT: Record<string, string[]> = {
  "shell/CommandPalette.ts": ["library"],
  "shell/Shell.ts": ["cite", "discover", "graph", "import", "jobs", "library", "reader", "settings", "subscriptions"],
  "shell/Sidebar.ts": ["library", "subscriptions"],
  "shell/StatusBar.ts": ["jobs", "library", "settings"],
};

function walk(dir: string, out: string[] = []): string[] {
  for (const entry of readdirSync(dir)) {
    const abs = path.join(dir, entry);
    if (statSync(abs).isDirectory()) walk(abs, out);
    else out.push(abs);
  }
  return out;
}

const rel = (abs: string) => path.relative(SRC, abs).split(path.sep).join("/");

const sourceFiles = walk(SRC)
  .filter((f) => f.endsWith(".ts") && !f.endsWith(".test.ts") && !f.endsWith(".testkit.ts"))
  .map(rel);

const importRe =
  /(?:import|export)\b[^"';]*?\bfrom\s*["'](\.[^"']*)["']|import\s*["'](\.[^"']*)["']|import\(\s*["'](\.[^"']*)["']\s*\)/g;

/** Relative specifiers that resolve to no file (e.g. a `.js` suffix); collected so they fail loudly. */
const unresolved: string[] = [];

function resolveImport(from: string, spec: string): string | null {
  const target = path.posix.normalize(path.posix.join(path.posix.dirname(from), spec));
  for (const candidate of [target + ".ts", target + "/index.ts", target]) {
    if (existsSync(path.join(SRC, candidate)) && statSync(path.join(SRC, candidate)).isFile()) return candidate;
  }
  return null;
}

function importsOf(file: string): string[] {
  const text = readFileSync(path.join(SRC, file), "utf8");
  const found: string[] = [];
  for (const m of text.matchAll(importRe)) {
    const resolved = resolveImport(file, (m[1] ?? m[2] ?? m[3])!);
    if (resolved) found.push(resolved);
    else unresolved.push(`${file}: ${(m[1] ?? m[2] ?? m[3])!}`);
  }
  return found;
}

type Layer = { kind: "api" | "i18n" | "ui" | "shell" | "feature" | "main" | "generated" | "unknown"; feature?: string };

/** The only top-level modules: the bootstrap, the generated bindings and the test globals. */
const GENERATED_TOP_LEVEL = new Set(["mygo.ts", "locales.ts", "testGlobals.ts"]);

function layerOf(file: string): Layer {
  const top = file.split("/")[0]!;
  if (top === "api") return { kind: "api" };
  if (top === "i18n") return { kind: "i18n" };
  if (top === "ui") return { kind: "ui" };
  if (top === "shell") return { kind: "shell" };
  if (top === "features") return { kind: "feature", feature: file.split("/")[1]! };
  if (file === "main.ts" || top === "app") return { kind: "main" }; // app/ = main-layer composition (action handlers)
  if (!file.includes("/") && GENERATED_TOP_LEVEL.has(file)) return { kind: "generated" };
  return { kind: "unknown" };
}

/** Public entry points of a feature: the full index, and the state-only index (never loads views). */
const isFeatureEntry = (file: string, feature: string) =>
  file === `features/${feature}/index.ts` || file === `features/${feature}/state/index.ts`;

describe("frontend dependency direction", () => {
  test("every source module sits in a known layer and every relative import resolves", () => {
    const unknown = sourceFiles.filter((f) => layerOf(f).kind === "unknown");
    expect(unknown).toEqual([]);
    for (const file of sourceFiles) importsOf(file);
    expect(unresolved).toEqual([]);
  });

  test("api never imports ui, shell, features or main; i18n and ui never import shell, features or main", () => {
    const violations: string[] = [];
    for (const file of sourceFiles) {
      const srcKind = layerOf(file).kind;
      if (srcKind !== "api" && srcKind !== "i18n" && srcKind !== "ui") continue;
      for (const dep of importsOf(file)) {
        const k = layerOf(dep).kind;
        if (srcKind === "api" && k === "ui") {
          violations.push(`${file} -> ${dep} (api must not depend on ui)`);
        }
        if (k === "shell" || k === "feature" || k === "main") {
          violations.push(`${file} -> ${dep}`);
        }
      }
    }
    expect(violations).toEqual([]);
  });

  test("production modules never import *.testkit.ts or *.test.ts", () => {
    const violations: string[] = [];
    for (const file of sourceFiles) {
      for (const dep of importsOf(file)) {
        if (dep.endsWith(".testkit.ts") || dep.endsWith(".test.ts")) {
          violations.push(`${file} -> ${dep}`);
        }
      }
    }
    expect(violations).toEqual([]);
  });

  test("shell reaches features only through index.ts and only for the frozen debt list", () => {
    const violations: string[] = [];
    const used = new Set<string>();
    for (const file of sourceFiles) {
      if (layerOf(file).kind !== "shell") continue;
      for (const dep of importsOf(file)) {
        const l = layerOf(dep);
        if (l.kind === "main") violations.push(`${file} -> ${dep} (main is never imported)`);
        if (l.kind !== "feature") continue;
        if (!isFeatureEntry(dep, l.feature!)) {
          violations.push(`${file} -> ${dep} (deep import; use features/${l.feature} or features/${l.feature}/state)`);
        } else if (!(SHELL_FEATURE_DEBT[file] ?? []).includes(l.feature!)) {
          violations.push(`${file} -> features/${l.feature} (shell must not depend on features)`);
        } else {
          used.add(`${file}:${l.feature}`);
        }
      }
    }
    expect(violations).toEqual([]);
    const stale = Object.entries(SHELL_FEATURE_DEBT).flatMap(([file, feats]) =>
      feats.filter((f) => !used.has(`${file}:${f}`)).map((f) => `${file} -> ${f}`),
    );
    expect(stale).toEqual([]);
  });

  test("a feature imports another feature only through its entry points, and never main", () => {
    const violations: string[] = [];
    for (const file of sourceFiles) {
      const l = layerOf(file);
      if (l.kind !== "feature") continue;
      for (const dep of importsOf(file)) {
        const d = layerOf(dep);
        if (d.kind === "main") violations.push(`${file} -> ${dep}`);
        if (d.kind === "feature" && d.feature !== l.feature && !isFeatureEntry(dep, d.feature!)) {
          violations.push(`${file} -> ${dep} (deep import into feature ${d.feature})`);
        }
        if (
          d.kind === "feature" &&
          d.feature !== l.feature &&
          file.split("/")[2] === "state" &&
          dep !== `features/${d.feature}/state/index.ts`
        ) {
          violations.push(`${file} -> ${dep} (state modules import other features via features/${d.feature}/state only)`);
        }
      }
    }
    expect(violations).toEqual([]);
  });

  test("feature CSS lives in its feature and is imported by that feature only; src/styles/*.css is imported by main.ts (and the dev gallery / reader dev harness)", () => {
    const violations: string[] = [];
    const imported = new Set<string>();
    for (const file of sourceFiles) {
      const l = layerOf(file);
      for (const dep of importsOf(file)) {
        if (!dep.endsWith(".css")) continue;
        imported.add(dep);
        if (dep.startsWith("styles/") && file !== "main.ts" && !file.startsWith("ui/gallery/") && !file.startsWith("features/reader/dev/")) {
          violations.push(`${file} -> ${dep} (global stylesheets are imported by main.ts)`);
        }
        if (dep.startsWith("features/") && !(l.kind === "feature" && layerOf(dep).feature === l.feature)) {
          violations.push(`${file} -> ${dep} (a feature stylesheet is imported only by its own feature)`);
        }
      }
    }
    const orphans = walk(SRC)
      .map(rel)
      .filter((f) => f.endsWith(".css") && f.startsWith("features/") && !imported.has(f));
    expect(violations).toEqual([]);
    expect(orphans).toEqual([]);
  });

  test("retired top-level folders and __tests__ directories do not come back", () => {
    for (const dir of ["views", "state", "components", "utils", "types", "reader"]) {
      expect(existsSync(path.join(SRC, dir))).toBe(false);
    }
    const nested = walk(SRC).filter((f) => f.includes(`${path.sep}__tests__${path.sep}`));
    expect(nested.map(rel)).toEqual([]);
  });

  test("reader-dev.html is not a build input unless ARMARI_READER_DEV=1", async () => {
    const saved = process.env.ARMARI_READER_DEV;
    delete process.env.ARMARI_READER_DEV;
    try {
      const viteConfigPath = "../vite.config.ts?default-env"; // variable specifier: not part of src, and bypasses module typing
      const mod = (await import(viteConfigPath)) as { default: unknown };
      const cfg = mod.default as { build?: { rollupOptions?: { input?: Record<string, string> } } };
      expect(Object.keys(cfg.build?.rollupOptions?.input ?? {})).toEqual(["main"]);
    } finally {
      if (saved !== undefined) process.env.ARMARI_READER_DEV = saved;
    }
  });
});

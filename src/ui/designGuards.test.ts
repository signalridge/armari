import { describe, expect, test } from "bun:test";
import { existsSync } from "node:fs";
import { resolve } from "node:path";
import cssRatchet from "./css-token-ratchet.json";
import viewRatchet from "./view-markup-ratchet.json";
import {
  CSS_TOKEN_ALLOWLIST,
  contrastRatio,
  extractDefinedCssVars,
  extractUiClassesFromCss,
  readRepoFile,
  scanCssTokenViolations,
  scanUndefinedCssVars,
  scanViewAdHocRowClasses,
  walkFiles,
} from "./designGuards.testkit";

const REPO_ROOT = resolve(import.meta.dir, "../..");

/**
 * View-layer TypeScript scanned by the markup and CSS-variable guards: every non-test module under the
 * view roots, excluding the reader engine, its dev harness and the DOM test harness (not views).
 */
function walkViewFiles(): string[] {
  return ["src/views", "src/shell", "src/features"]
    .filter((root) => existsSync(resolve(REPO_ROOT, root)))
    .flatMap((root) =>
      walkFiles(
        REPO_ROOT,
        root,
        (p) =>
          p.endsWith(".ts") &&
          !p.endsWith(".test.ts") &&
          !p.includes("/reader/engine/") &&
          !p.includes("/reader/dev/") &&
          !p.endsWith(".testkit.ts"),
      ),
    );
}

describe("design-system CSS token guard & ratchet", () => {
  test("every allowlist rule documents a non-empty technical reason", () => {
    expect(CSS_TOKEN_ALLOWLIST.length).toBeGreaterThan(0);
    for (const rule of CSS_TOKEN_ALLOWLIST) {
      expect(rule.id.trim().length).toBeGreaterThan(0);
      expect(rule.reason.trim().length).toBeGreaterThan(10);
    }
  });

  test("scanner catches raw px/hex violations and allows tokenized & allowlisted declarations", () => {
    const sample = `
      .good {
        padding: var(--space-3) var(--space-4);
        margin: 0px;
        border-radius: var(--radius-md);
        color: var(--ink-primary);
        padding-left: max(14px, var(--mygo-titlebar-inset-left, 0px));
      }
      .bad {
        padding: 12px 16px;
        gap: 8px;
        border-radius: 6px;
        color: #252420;
        background: rgba(0, 0, 0, 0.2);
      }
      .multiline {
        padding:
          13px;
      }
      @layer primitives { .inline-at-rule { margin: 14px } }
      @media (max-width: 600px) { .media-probe { gap: 11px; } }
    `;
    const found = scanCssTokenViolations(sample, "src/styles/example.css");
    expect(found.map((v) => `${v.kind}:${v.property}`)).toEqual([
      "raw-spacing-px:padding",
      "raw-spacing-px:gap",
      "raw-radius-px:border-radius",
      "raw-color:color",
      "raw-color:background",
      "raw-spacing-px:padding",
      "raw-spacing-px:margin",
      "raw-spacing-px:gap",
    ]);
  });

  test("CSS outside tokens.css stays within the ratchet (and new design-system CSS has 0 violations)", () => {
    const cssFiles = walkFiles(
      REPO_ROOT,
      "src",
      (p) => p.endsWith(".css") && p !== "src/styles/tokens.css" && p !== "src/styles/layers.css",
    );
    const ratchetMap = cssRatchet.files as Record<string, number>;
    const failures: string[] = [];

    for (const file of cssFiles) {
      const violations = scanCssTokenViolations(readRepoFile(REPO_ROOT, file), file);
      const allowed = ratchetMap[file] ?? 0;
      if (violations.length > allowed) {
        const preview = violations
          .slice(0, 5)
          .map((v) => `L${v.line} ${v.property}: ${v.value} (${v.kind})`)
          .join("; ");
        failures.push(
          `${file}: ${violations.length} raw token violation(s) exceeds ratchet ${allowed} [${preview}]`,
        );
      }
      if (file in ratchetMap && violations.length === 0) {
        failures.push(`${file}: reached 0 violations; remove it from src/ui/css-token-ratchet.json`);
      } else if (file in ratchetMap && violations.length < allowed) {
        failures.push(
          `${file}: actual violations (${violations.length}) is below ratchet (${allowed}); lower the ratchet in src/ui/css-token-ratchet.json to ${violations.length}`,
        );
      }
    }

    for (const key of Object.keys(ratchetMap)) {
      if (!cssFiles.includes(key)) {
        failures.push(`ratchet entry ${key} does not match any CSS file; remove it`);
      }
    }

    expect(failures).toEqual([]);
  });

  test("design-system CSS files use strictly logical RTL properties and :focus-visible only", () => {
    const dsFiles = [
      "src/styles/base.css",
      "src/styles/primitives.css",
      "src/styles/primitives-layout.css",
      "src/styles/gallery.css",
    ];
    const physicalRe =
      /\b(?:margin-left|margin-right|padding-left|padding-right|border-left|border-right|left|right)\s*:|text-align\s*:\s*(?:left|right)\b/;
    const bareFocusRe = /:focus(?![-\w]|(?:\s*\(\s*:focus-visible\s*\)))/;

    for (const file of dsFiles) {
      const lines = readRepoFile(REPO_ROOT, file).split("\n");
      const physicalHits = lines
        .map((line, i) => ({ file, line: i + 1, text: line.trim() }))
        .filter((item) => physicalRe.test(item.text));
      expect(physicalHits).toEqual([]);

      const bareFocusHits = lines
        .map((line, i) => ({ file, line: i + 1, text: line.trim() }))
        .filter((item) => bareFocusRe.test(item.text) && !item.text.includes(":focus:not(:focus-visible)"));
      expect(bareFocusHits).toEqual([]);

      // Research §3.6A #2 & P67: forbid bare numeric z-index, non-standard font-weight,
      // direction:rtl truncation hack, and scroll-driven animation timelines.
      const rawZIndexHits = lines
        .map((line, i) => ({ file, line: i + 1, text: line.trim() }))
        .filter((item) => /\bz-index\s*:\s*-?\d+\b/.test(item.text));
      expect(rawZIndexHits).toEqual([]);

      const badWeightHits = lines
        .map((line, i) => ({ file, line: i + 1, text: line.trim() }))
        .filter((item) => {
          const m = /\bfont-weight\s*:\s*(\d+)\b/.exec(item.text);
          return Boolean(m && !["400", "500", "600"].includes(m[1]!));
        });
      expect(badWeightHits).toEqual([]);

      const scrollAnimHits = lines
        .map((line, i) => ({ file, line: i + 1, text: line.trim() }))
        .filter((item) => /animation-timeline\s*:\s*scroll/i.test(item.text));
      expect(scrollAnimHits).toEqual([]);
    }

    // Disabled primitives must never dim via opacity 0.4-0.5 (use dedicated disabled color tokens).
    for (const file of ["src/styles/primitives.css", "src/styles/primitives-layout.css"]) {
      const css = readRepoFile(REPO_ROOT, file);
      expect(css).not.toMatch(/opacity\s*:\s*0\.[1-8]/);
    }

    // Form inputs, selects, and search fields must use >= 3:1 --line-control borders.
    const primitivesCss = readRepoFile(REPO_ROOT, "src/styles/primitives.css");
    for (const selector of [".ui-input {", ".ui-select-wrap {", ".ui-search {"]) {
      const block = primitivesCss.split(selector)[1]?.split("}")[0] ?? "";
      expect(block).toContain("var(--line-control)");
      expect(block).not.toContain("var(--line-strong)");
    }

    // Every CSS stylesheet under src/ (except layers.css) belongs to a declared @layer,
    // and src/ui/ primitives never emit dual legacy classes alongside ui-*.
    const allCss = walkFiles(REPO_ROOT, "src", (p) => p.endsWith(".css") && p !== "src/styles/layers.css");
    for (const file of allCss) {
      expect(readRepoFile(REPO_ROOT, file)).toMatch(/@layer\s+(?:tokens|base|primitives|shell|features)\s*\{/);
    }
    const uiFiles = walkFiles(
      REPO_ROOT,
      "src/ui",
      (p) => p.endsWith(".ts") && !p.endsWith(".test.ts") && !p.includes("/gallery/"),
    );
    const dualLegacyRe =
      /class="[^"]*(?<![-\w])(?:btn\s+ui-btn|icon-btn\s+ui-icon-btn|arm-input\s+ui-input|seg\s+ui-seg|switch\s+ui-toggle|popover-menu\s+ui-menu|menu-item\s+ui-menu-item|empty-stage\s+ui-empty|ui-dialog-panel\s+dialog-panel)(?![-\w])/;
    for (const file of uiFiles) {
      expect(readRepoFile(REPO_ROOT, file)).not.toMatch(dualLegacyRe);
    }

    // Feature/shell CSS outside primitives*.css must never mint bespoke .ui-* classes.
    const knownUiClasses = new Set([
      ...extractUiClassesFromCss(readRepoFile(REPO_ROOT, "src/styles/primitives.css")),
      ...extractUiClassesFromCss(readRepoFile(REPO_ROOT, "src/styles/primitives-layout.css")),
    ]);
    const nonPrimitiveCss = walkFiles(
      REPO_ROOT,
      "src",
      (p) =>
        p.endsWith(".css") &&
        p !== "src/styles/primitives.css" &&
        p !== "src/styles/primitives-layout.css",
    );
    const bespokeUiClasses: Array<{ file: string; className: string }> = [];
    for (const file of nonPrimitiveCss) {
      for (const cls of extractUiClassesFromCss(readRepoFile(REPO_ROOT, file))) {
        if (!knownUiClasses.has(cls)) {
          bespokeUiClasses.push({ file, className: cls });
        }
      }
    }
    expect(bespokeUiClasses).toEqual([]);
  });

  test("all var(--*) references in src/**/*.css and inline TS styles resolve to defined tokens (prevents S5 silent failures)", () => {
    const tokensCss = readRepoFile(REPO_ROOT, "src/styles/tokens.css");
    const knownVars = extractDefinedCssVars(tokensCss);
    const allCssFiles = walkFiles(REPO_ROOT, "src", (p) => p.endsWith(".css"));
    const allUndefined = allCssFiles.flatMap((file) =>
      scanUndefinedCssVars(readRepoFile(REPO_ROOT, file), file, knownVars),
    );
    expect(allUndefined).toEqual([]);

    // Also include local CSS vars declared in reader-layer.css (--ink-1/2/3) when checking TS inline styles.
    const readerVars = extractDefinedCssVars(readRepoFile(REPO_ROOT, "src/features/reader/view/reader-layer.css"));
    const tsKnown = new Set([...knownVars, ...readerVars]);
    const tsFiles = [
      ...walkViewFiles(),
      ...walkFiles(REPO_ROOT, "src/ui", (p) => p.endsWith(".ts") && !p.endsWith(".test.ts") && !p.endsWith(".testkit.ts")),
    ];
    const inlineUndefined = tsFiles.flatMap((file) =>
      scanUndefinedCssVars(readRepoFile(REPO_ROOT, file), file, tsKnown),
    );
    expect(inlineUndefined).toEqual([]);
  });

  test("tokens.css defines spacing scale, control heights, z-index layers, CJK regional stacks, accent focus ring, and >= 3:1 toggle contrast", () => {
    const tokensCss = readRepoFile(REPO_ROOT, "src/styles/tokens.css");
    for (let i = 1; i <= 10; i++) {
      expect(tokensCss).toContain(`--space-${i}: ${i * 4}px;`);
    }
    for (const required of [
      "--space-0-5: 2px;",
      "--space-2-5: 10px;",
      "--space-12: 48px;",
      "--bg-surface:",
      "--line-control:",
      "--switch-off-bg:",
      "--control-xs: 24px;",
      "--control-sm: 28px;",
      "--control-md: 32px;",
      "--control-lg: 36px;",
      "--ctrl-h-sm:",
      "--control-h-sm:",
      "--control-h-md:",
      "--control-h-lg:",
      "--radius-xs:",
      "--radius-pill:",
      "--leading-cjk:",
      "--fw-regular: 400;",
      "--fw-medium: 500;",
      "--fw-semibold: 600;",
      "font-synthesis: none;",
      "text-autospace: normal;",
      "PingFang TC",
      "Hiragino Sans",
      "hyphens: auto;",
      "--row-list-comfort: 76px;",
      "--list-row-h-compact:",
      "--list-row-h-comfortable:",
      "--list-row-h-spacious:",
      "--z-dropdown:",
      "--z-drawer-scrim:",
      "--z-drawer:",
      "--z-dialog-scrim:",
      "--z-modal:",
      "--z-toast:",
      "--focus-ring: var(--accent);",
      "--focus-ring-inset-offset: -2px;",
      "--focus-outline:",
      "--field-label-min-w:",
    ]) {
      expect(tokensCss).toContain(required);
    }

    // Must never define --mygo-titlebar-* on :root (clobbers MyGo startup injection, R1/R4).
    expect(tokensCss).not.toMatch(/--mygo-titlebar-(?:height|inset-(?:left|right|height)|controls-(?:bottom|left|right))\s*:/);

    // html[data-appearance="light"] must NOT declare --font-sans or --leading-body,
    // and html:lang(ja) / html:lang(zh-Hant) must override root typography cleanly.
    const lightAppearanceBlock =
      tokensCss.split('html[data-appearance="light"] {')[1]?.split("}")[0] ?? "";
    expect(lightAppearanceBlock).not.toContain("--font-sans:");
    expect(lightAppearanceBlock).not.toContain("--leading-body:");
    expect(tokensCss).toContain("html:lang(ja)");
    expect(tokensCss).toContain("html:lang(zh-Hant)");

    // Parse light and dark contrast tokens (toggle >= 3:1, control borders >= 3:1, disabled text >= 4.5:1).
    const lightBlock = tokensCss.split('html[data-appearance="dark"]')[0] ?? "";
    const darkBlock =
      tokensCss.split('html[data-appearance="dark"]')[1]?.split("@media (prefers-color-scheme: dark)")[0] ?? "";

    const extractHex = (block: string, varName: string): string => {
      const m = new RegExp(`${varName}\\s*:\\s*(#[0-9a-fA-F]{6})`).exec(block);
      expect(m).not.toBeNull();
      return m![1]!;
    };

    // Light theme
    const lightStage = extractHex(lightBlock, "--bg-stage");
    const lightChrome = extractHex(lightBlock, "--bg-chrome");
    const lightLineControl = extractHex(lightBlock, "--line-control");
    const lightBgDisabled = extractHex(lightBlock, "--bg-disabled");
    const lightFgDisabled = extractHex(lightBlock, "--fg-disabled");
    const lightTrackOff = extractHex(lightBlock, "--toggle-track-off");
    const lightBorderOff = extractHex(lightBlock, "--toggle-border-off");
    const lightKnobOff = extractHex(lightBlock, "--toggle-knob-off");
    const lightAccent = extractHex(lightBlock, "--accent");
    const lightAccentFg = extractHex(lightBlock, "--accent-fg");

    expect(contrastRatio(lightLineControl, lightStage)).toBeGreaterThanOrEqual(3);
    expect(contrastRatio(lightLineControl, lightChrome)).toBeGreaterThanOrEqual(3);
    // Control borders must also hold 3:1 on the tinted and raised surfaces they sit on.
    for (const surface of ["--bg-elevated", "--bg-subtle", "--bg-hover", "--bg-selected", "--bg-selected-strong"]) {
      expect(contrastRatio(lightLineControl, extractHex(lightBlock, surface))).toBeGreaterThanOrEqual(3);
    }
    expect(contrastRatio(lightFgDisabled, lightBgDisabled)).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(lightFgDisabled, lightStage)).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(lightBorderOff, lightStage)).toBeGreaterThanOrEqual(3);
    expect(contrastRatio(lightKnobOff, lightTrackOff)).toBeGreaterThanOrEqual(3);
    expect(contrastRatio(lightAccent, lightStage)).toBeGreaterThanOrEqual(3);
    expect(contrastRatio(lightAccentFg, lightAccent)).toBeGreaterThanOrEqual(4.5);

    // Dark theme
    const darkStage = extractHex(darkBlock, "--bg-stage");
    const darkChrome = extractHex(darkBlock, "--bg-chrome");
    const darkLineControl = extractHex(darkBlock, "--line-control");
    const darkBgDisabled = extractHex(darkBlock, "--bg-disabled");
    const darkFgDisabled = extractHex(darkBlock, "--fg-disabled");
    const darkTrackOff = extractHex(darkBlock, "--toggle-track-off");
    const darkBorderOff = extractHex(darkBlock, "--toggle-border-off");
    const darkKnobOff = extractHex(darkBlock, "--toggle-knob-off");
    const darkAccent = extractHex(darkBlock, "--accent");
    const darkAccentFg = extractHex(darkBlock, "--accent-fg");

    expect(contrastRatio(darkLineControl, darkStage)).toBeGreaterThanOrEqual(3);
    expect(contrastRatio(darkLineControl, darkChrome)).toBeGreaterThanOrEqual(3);
    // Control borders must also hold 3:1 on the tinted and raised surfaces they sit on.
    for (const surface of ["--bg-elevated", "--bg-subtle", "--bg-hover", "--bg-selected", "--bg-selected-strong"]) {
      expect(contrastRatio(darkLineControl, extractHex(darkBlock, surface))).toBeGreaterThanOrEqual(3);
    }
    expect(contrastRatio(darkFgDisabled, darkBgDisabled)).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(darkFgDisabled, darkStage)).toBeGreaterThanOrEqual(4.5);
    expect(contrastRatio(darkBorderOff, darkStage)).toBeGreaterThanOrEqual(3);
    expect(contrastRatio(darkKnobOff, darkTrackOff)).toBeGreaterThanOrEqual(3);
    expect(contrastRatio(darkAccent, darkStage)).toBeGreaterThanOrEqual(3);
    expect(contrastRatio(darkAccentFg, darkAccent)).toBeGreaterThanOrEqual(4.5);
  });
});

describe("view ad-hoc list/row/field markup guard & ratchet", () => {
  test("scanner catches ad-hoc row/entry/card/slot/field/list classes and fake ui-* classes", () => {
    const known = new Set(["ui-list-item", "ui-field-row", "ui-tabs"]);
    const sample = `
      const good = html\`<div class="ui-list-item ui-field-row ui-tabs"></div>\`;
      const bad = html\`<div class="custom-row sg-item prop-grid my-field-list set-entry subs-card dlg-slot ui-fake-row"></div>\`;
    `;
    const found = scanViewAdHocRowClasses(sample, "src/views/SampleView.ts", known);
    expect(found.map((v) => v.className)).toEqual([
      "custom-row",
      "sg-item",
      "prop-grid",
      "my-field-list",
      "set-entry",
      "subs-card",
      "dlg-slot",
      "ui-fake-row",
    ]);
  });

  test("ad-hoc row/list/field class count per view never exceeds the ratchet", () => {
    const knownUiClasses = new Set([
      ...extractUiClassesFromCss(readRepoFile(REPO_ROOT, "src/styles/primitives.css")),
      ...extractUiClassesFromCss(readRepoFile(REPO_ROOT, "src/styles/primitives-layout.css")),
    ]);
    const viewFiles = walkViewFiles();
    const ratchetMap = viewRatchet.files as Record<string, number>;
    const failures: string[] = [];

    for (const file of viewFiles) {
      const violations = scanViewAdHocRowClasses(
        readRepoFile(REPO_ROOT, file),
        file,
        knownUiClasses,
      );
      const allowed = ratchetMap[file] ?? 0;
      if (violations.length > allowed) {
        const sample = violations
          .slice(0, 5)
          .map((v) => `L${v.line}:${v.className}`)
          .join(", ");
        failures.push(
          `${file}: ${violations.length} ad-hoc row/list/field class(es) exceeds ratchet ${allowed} [${sample}]`,
        );
      }
      if (file in ratchetMap && violations.length === 0) {
        failures.push(`${file}: reached 0 ad-hoc classes; remove it from src/ui/view-markup-ratchet.json`);
      } else if (file in ratchetMap && violations.length < allowed) {
        failures.push(
          `${file}: actual ad-hoc classes (${violations.length}) is below ratchet (${allowed}); lower the ratchet in src/ui/view-markup-ratchet.json to ${violations.length}`,
        );
      }
    }

    for (const key of Object.keys(ratchetMap)) {
      if (!viewFiles.includes(key)) {
        failures.push(`ratchet entry ${key} does not match any view file; remove it`);
      }
    }

    expect(failures).toEqual([]);
  });
});

#!/usr/bin/env node
// Extract standalone dark/light SVGs from `docs/assets/diagrams/src/*.html`.
// Usage:
//   bun scripts/export-diagrams.mjs         # regenerate all SVGs
//   bun scripts/export-diagrams.mjs --check # fail if any SVG is out of date

import { promises as fs } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
const DIAGRAMS_DIR = path.resolve(SCRIPT_DIR, '../docs/assets/diagrams');
const SRC_DIR = path.join(DIAGRAMS_DIR, 'src');

function extractVars(html) {
  const m = html.match(/:root\s*\{([^}]+)\}/);
  if (!m) return '';
  return m[1].trim();
}

function buildSvg(name, html) {
  const svgMatch = html.match(/<svg\b[\s\S]*?<\/svg>/i);
  if (!svgMatch) {
    throw new Error(`${name}.html: missing <svg> element`);
  }
  let svg = svgMatch[0];
  const rootId = `${name}-root`;

  // Attach unique root id on <svg>.
  svg = svg.replace(/^<svg\b/, `<svg id="${rootId}"`);

  // Scope marker ids and url(#...) references so multiple diagrams in one document never collide.
  const markerIds = new Set();
  svg.replace(/<marker\b[^>]*\bid="([^"]+)"/g, (_m, id) => {
    markerIds.add(id);
    return _m;
  });
  for (const id of markerIds) {
    const scoped = `${name}-${id}`;
    svg = svg.replaceAll(`id="${id}"`, `id="${scoped}"`);
    svg = svg.replaceAll(`url(#${id})`, `url(#${scoped})`);
  }

  // Inject scoped <style> inside <defs> using :root tokens from the HTML wrapper.
  const vars = extractVars(html);
  const styleBlock = [
    `<style>#${rootId} { ${vars} }`,
    `      #${rootId} { font-family: -apple-system, BlinkMacSystemFont, "SF Pro Text", "Segoe UI", system-ui, sans-serif; color: var(--color-ink); }`,
    `      #${rootId} .diagram-container { width: 100%; overflow-x: auto; }`,
    `      @media print {`,
    `#${rootId} .diagram-container { overflow-x: visible; }`,
    `}</style>`,
  ].join('\n      ');

  if (/<defs>/i.test(svg)) {
    svg = svg.replace(/<defs>/i, `<defs>\n      ${styleBlock}`);
  } else {
    svg = svg.replace(/<svg\b[^>]*>/i, (m) => `${m}\n  <defs>\n    ${styleBlock}\n  </defs>`);
  }

  return `<?xml version="1.0" encoding="UTF-8"?>\n${svg}\n`;
}

async function main() {
  const checkOnly = process.argv.includes('--check');
  const entries = (await fs.readdir(SRC_DIR)).filter((f) => f.endsWith('.html')).sort();
  if (entries.length === 0) {
    throw new Error(`no diagram HTML sources found in ${SRC_DIR}`);
  }

  let stale = 0;
  for (const file of entries) {
    const name = file.replace(/\.html$/, '');
    const html = await fs.readFile(path.join(SRC_DIR, file), 'utf8');
    const outSvg = buildSvg(name, html);
    const outPath = path.join(DIAGRAMS_DIR, `${name}.svg`);

    if (checkOnly) {
      let existing = '';
      try {
        existing = await fs.readFile(outPath, 'utf8');
      } catch {
        // missing file treated as stale
      }
      if (existing !== outSvg) {
        console.error(`stale diagram SVG: ${path.relative(process.cwd(), outPath)}`);
        stale++;
      }
    } else {
      await fs.writeFile(outPath, outSvg, 'utf8');
    }
  }

  if (checkOnly) {
    if (stale > 0) {
      console.error(`export-diagrams: ${stale} SVG(s) out of date; run: bun scripts/export-diagrams.mjs`);
      process.exit(1);
    }
    console.log(`export-diagrams: ${entries.length} SVG(s) up to date`);
  } else {
    console.log(`export-diagrams: wrote ${entries.length} SVG(s)`);
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});

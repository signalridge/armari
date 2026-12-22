// Sync and transform localized user documentation (`docs/{en,zh,ja}/**/*.md`)
// into Starlight's generated content collection (`src/content/docs/{en,zh-cn,ja}/`).
// Contributor-only documentation (`docs/architecture.md`, `docs/subsystems/`, etc.)
// is excluded from the site and rewritten to GitHub repository links.

import { promises as fs } from 'node:fs';
import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
const REPOSITORY_ROOT = path.resolve(SCRIPT_DIR, '../..');
const execFileAsync = promisify(execFile);

const DOCS_DIR = path.resolve(REPOSITORY_ROOT, 'docs');
const OUT_DIR = path.resolve(SCRIPT_DIR, '../src/content/docs');
const PUBLIC_ASSETS = path.resolve(SCRIPT_DIR, '../public/assets');
const PUBLIC_RAW = path.resolve(SCRIPT_DIR, '../public/raw');
const PUBLIC_LLMS = path.resolve(SCRIPT_DIR, '../public/llms.txt');
const PUBLIC_LLMS_FULL = path.resolve(SCRIPT_DIR, '../public/llms-full.txt');

// Must match `base` and `site` in astro.config.mjs.
const BASE = '/armari';
const SITE = 'https://signalridge.github.io';
const SITE_ROOT = `${SITE}${BASE}`;
const REPOSITORY_BLOB = 'https://github.com/signalridge/armari/blob/main';
const REPOSITORY_EDIT = 'https://github.com/signalridge/armari/edit/main/docs';

// Source folder in `docs/` -> Starlight locale slug.
const LOCALE_MAP = {
  en: 'en',
  zh: 'zh-cn',
  ja: 'ja',
};
const SOURCE_LOCALES = ['en', 'zh', 'ja'];
const LOCALE_LABELS = {
  en: 'English',
  'zh-cn': '简体中文',
  ja: '日本語',
};

const SECTION_ORDER = ['get-started', 'use', 'configure', 'integrate', 'reference'];
const SECTION_LABELS = {
  'get-started': 'Get started',
  use: 'Use armari',
  configure: 'Configure',
  integrate: 'Integrate',
  reference: 'Reference',
  '': 'Project',
};

const IMAGE_EXT = /\.(svg|png|jpe?g|gif|webp|avif)$/i;

async function walk(dir, rootRel = '') {
  const out = [];
  for (const entry of await fs.readdir(dir, { withFileTypes: true })) {
    const abs = path.join(dir, entry.name);
    const rel = path.posix.join(rootRel, entry.name);
    if (entry.isDirectory()) {
      out.push(...(await walk(abs, rel)));
    } else if (entry.isFile() && entry.name.endsWith('.md')) {
      out.push(rel);
    }
  }
  return out;
}

function mapRelToSite(docsRel) {
  const parts = docsRel.split('/');
  const mappedLocale = LOCALE_MAP[parts[0]] || parts[0];
  return [mappedLocale, ...parts.slice(1)].join('/');
}

function routeFor(siteRelNoExt, sitePrefix = '') {
  return `${sitePrefix}${BASE}/${siteRelNoExt}/`;
}

function rewriteTarget(target, currentDocsRelDir, sitePrefix = '', currentSiteRelNoExt = '') {
  const trimmed = target.trim();
  if (/^(https?:|mailto:|tel:|\/\/)/i.test(trimmed)) return null;
  if (trimmed.startsWith('#')) {
    return sitePrefix && currentSiteRelNoExt ? `${routeFor(currentSiteRelNoExt, sitePrefix)}${trimmed}` : null;
  }

  const hashIdx = trimmed.indexOf('#');
  const pathPart = hashIdx >= 0 ? trimmed.slice(0, hashIdx) : trimmed;
  const anchor = hashIdx >= 0 ? trimmed.slice(hashIdx + 1) : '';
  const suffix = anchor ? `#${anchor}` : '';

  if (pathPart.endsWith('.md')) {
    // Resolve relative to `docs/<currentDocsRelDir>`
    const resolvedFromDocs = path.posix.normalize(path.posix.join(currentDocsRelDir, pathPart));
    if (/^(en|zh|ja)\//.test(resolvedFromDocs)) {
      const siteRel = mapRelToSite(resolvedFromDocs).replace(/\.md$/, '');
      return routeFor(siteRel, sitePrefix) + suffix;
    }
    // Escapes user docs (e.g., docs/architecture.md, docs/subsystems/..., AGENTS.md)
    const resolvedFromRepo = path.posix.normalize(path.posix.join('docs', currentDocsRelDir, pathPart));
    if (resolvedFromRepo.startsWith('../')) {
      throw new Error(`documentation link escapes the repository: ${trimmed}`);
    }
    return `${REPOSITORY_BLOB}/${resolvedFromRepo}${suffix}`;
  }

  // Handle non-.md links that point to directories (e.g., ../subsystems/ or ../../LICENSE)
  if (!IMAGE_EXT.test(pathPart) && !pathPart.includes('assets/')) {
    const resolvedFromDocs = path.posix.normalize(path.posix.join(currentDocsRelDir, pathPart));
    if (!/^(en|zh|ja)\//.test(resolvedFromDocs)) {
      const resolvedFromRepo = path.posix.normalize(path.posix.join('docs', currentDocsRelDir, pathPart));
      if (!resolvedFromRepo.startsWith('../')) {
        return `${REPOSITORY_BLOB}/${resolvedFromRepo}${suffix}`;
      }
    }
  }

  if (IMAGE_EXT.test(pathPart) || pathPart.includes('assets/')) {
    const resolved = path.posix.normalize(path.posix.join(currentDocsRelDir, pathPart));
    const idx = resolved.indexOf('assets/');
    if (idx >= 0) {
      return `${sitePrefix}${BASE}/${resolved.slice(idx)}${suffix}`;
    }
  }

  return null;
}

function rewriteLinks(body, currentDocsRelDir, sitePrefix = '', currentSiteRelNoExt = '') {
  return body.replace(/(\]\()([^)]+)(\))/g, (whole, open, target, close) => {
    const next = rewriteTarget(target, currentDocsRelDir, sitePrefix, currentSiteRelNoExt);
    return next === null ? whole : `${open}${next}${close}`;
  });
}

function escapeAttr(value) {
  return String(value)
    .replace(/&/g, '&amp;')
    .replace(/"/g, '&quot;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;');
}

function resolveAssetUrl(rawSrc, currentDocsRelDir) {
  const cleanSrc = rawSrc.replace(/#gh-(dark|light)-mode-only$/i, '').trim();
  const modeMatch = rawSrc.match(/#gh-(dark|light)-mode-only$/i);
  const mode = modeMatch ? modeMatch[1].toLowerCase() : null;
  const resolved = path.posix.normalize(path.posix.join(currentDocsRelDir, cleanSrc));
  const idx = resolved.indexOf('assets/');
  const url = idx >= 0 ? `${BASE}/${resolved.slice(idx)}` : cleanSrc;
  return { url, mode };
}

function parseImgTag(tag) {
  const srcMatch = tag.match(/\bsrc=["']([^"']+)["']/i);
  const altMatch = tag.match(/\balt=["']([^"']*)["']/i);
  if (!srcMatch) return null;
  return {
    src: srcMatch[1],
    alt: altMatch ? altMatch[1] : '',
  };
}

function mediaFigureClass(url) {
  if (url.includes('/assets/diagrams/')) return 'armari-media armari-media--diagram';
  if (url.includes('/assets/screenshots/')) return 'armari-media armari-media--screenshot';
  return 'armari-media';
}

function transformMedia(body, currentDocsRelDir) {
  // 1. Pair consecutive <img ...#gh-dark-mode-only> + <img ...#gh-light-mode-only> (in either order)
  const pairRegex = /<img\b[^>]*#gh-(dark|light)-mode-only[^>]*>\s*\n?\s*<img\b[^>]*#gh-(dark|light)-mode-only[^>]*>/gi;
  let out = body.replace(pairRegex, (match) => {
    const imgs = match.match(/<img\b[^>]*>/gi);
    if (!imgs || imgs.length !== 2) return match;
    const first = parseImgTag(imgs[0]);
    const second = parseImgTag(imgs[1]);
    if (!first || !second) return match;

    const r1 = resolveAssetUrl(first.src, currentDocsRelDir);
    const r2 = resolveAssetUrl(second.src, currentDocsRelDir);
    if (!r1.mode || !r2.mode || r1.mode === r2.mode) return match;

    const light = r1.mode === 'light' ? { ...r1, alt: first.alt } : { ...r2, alt: second.alt };
    const dark = r1.mode === 'dark' ? { ...r1, alt: first.alt } : { ...r2, alt: second.alt };
    const alt = escapeAttr(light.alt || dark.alt || '');
    const cls = mediaFigureClass(light.url);

    return [
      `<figure class="${cls} not-content">`,
      `  <a class="armari-media-link" href="${escapeAttr(light.url)}" data-lightbox-link data-lightbox-alt="${alt}" aria-label="${alt}">`,
      `    <img class="armari-only-light" src="${escapeAttr(light.url)}" alt="${alt}" decoding="async" />`,
      `    <img class="armari-only-dark" src="${escapeAttr(dark.url)}" alt="${alt}" decoding="async" />`,
      `  </a>`,
      `</figure>`,
    ].join('\n');
  });

  // 2. Rewrite any remaining standalone <img> tags referencing assets/ or #gh-*-mode-only
  out = out.replace(/<img\b([^>]*)>/gi, (whole) => {
    if (/\barmari-only-(light|dark)\b/.test(whole)) return whole;
    const parsed = parseImgTag(whole);
    if (!parsed) return whole;
    if (!parsed.src.includes('assets/') && !/#gh-(dark|light)-mode-only$/i.test(parsed.src)) {
      return whole;
    }
    const { url, mode } = resolveAssetUrl(parsed.src, currentDocsRelDir);
    const alt = escapeAttr(parsed.alt);
    const modeClass = mode === 'dark' ? ' armari-only-dark' : mode === 'light' ? ' armari-only-light' : '';
    if (mode) {
      return `<img class="armari-single-img${modeClass}" src="${escapeAttr(url)}" alt="${alt}" loading="lazy" decoding="async" />`;
    }
    return `<img src="${escapeAttr(url)}" alt="${alt}" loading="lazy" decoding="async" />`;
  });

  // 3. Rewrite markdown images `![alt](...#gh-*-mode-only)` if any appear
  out = out.replace(/!\[([^\]]*)\]\(([^)\s]+#gh-(dark|light)-mode-only)\)/gi, (_m, altText, rawUrl) => {
    const { url, mode } = resolveAssetUrl(rawUrl, currentDocsRelDir);
    const alt = escapeAttr(altText);
    const modeClass = mode === 'dark' ? ' armari-only-dark' : ' armari-only-light';
    return `<img class="armari-single-img${modeClass}" src="${escapeAttr(url)}" alt="${alt}" loading="lazy" decoding="async" />`;
  });

  return out;
}

function deriveDescription(body) {
  const lines = body.split('\n');
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i].trim();
    if (!line) continue;
    if (/^[#>|`]|^!\[|^<|^-{3,}|^\d+\.\s|^[-*]\s/.test(line)) continue;
    const text = line
      .replace(/\[([^\]]+)\]\([^)]*\)/g, '$1')
      .replace(/[`*_]/g, '')
      .replace(/\s+/g, ' ')
      .trim();
    if (text.length < 12) continue;
    return text.length > 158 ? `${text.slice(0, 155).replace(/\s+\S*$/, '')}…` : text;
  }
  return undefined;
}

function yamlQuote(value) {
  return `"${value.replace(/\\/g, '\\\\').replace(/"/g, '\\"')}"`;
}

async function sourceLastUpdated(rel) {
  try {
    const { stdout } = await execFileAsync(
      'git',
      ['-C', REPOSITORY_ROOT, 'log', '-1', '--format=%cI', '--', path.posix.join('docs', rel)],
      { encoding: 'utf8' },
    );
    const value = stdout.trim();
    if (!value) return undefined;
    if (Number.isNaN(Date.parse(value))) {
      throw new Error(`git returned an invalid commit timestamp for docs/${rel}: ${value}`);
    }
    return value;
  } catch (error) {
    if (error?.code === 'ENOENT' || error?.code === 128) return undefined;
    throw error;
  }
}

function transform(raw, srcRel, siteRel, lastUpdated) {
  const currentDocsRelDir = path.posix.dirname(srcRel);
  const currentSiteRelNoExt = siteRel.replace(/\.md$/, '');
  let body = raw.replace(/\r\n/g, '\n');

  let title;
  body = body.replace(/^#\s+(.+?)\s*$/m, (_m, heading) => {
    if (title === undefined) {
      title = heading.trim();
      return '';
    }
    return _m;
  });
  if (!title) {
    title = path.posix
      .basename(srcRel, '.md')
      .replace(/[-_]/g, ' ')
      .replace(/\b\w/g, (c) => c.toUpperCase());
  }

  const description = deriveDescription(body);
  const rewrittenForSite = rewriteLinks(body, currentDocsRelDir);
  const pageBody = transformMedia(rewrittenForSite, currentDocsRelDir).replace(/^\n+/, '');

  const rewrittenForLlms = rewriteLinks(raw.replace(/\r\n/g, '\n'), currentDocsRelDir, SITE, currentSiteRelNoExt);

  const fm = ['---', `title: ${yamlQuote(title)}`];
  if (description) fm.push(`description: ${yamlQuote(description)}`);
  if (lastUpdated) fm.push(`lastUpdated: ${lastUpdated}`);
  fm.push(`editUrl: ${yamlQuote(`${REPOSITORY_EDIT}/${srcRel}`)}`, '---', '');

  return {
    title,
    description,
    content: `${fm.join('\n')}\n${pageBody.replace(/\n*$/, '\n')}`,
    llmsBody: rewrittenForLlms,
  };
}

function sortPages(a, b) {
  const secA = SECTION_ORDER.indexOf(a.section);
  const secB = SECTION_ORDER.indexOf(b.section);
  if (secA !== secB) return (secA === -1 ? 999 : secA) - (secB === -1 ? 999 : secB);
  return a.siteRel.localeCompare(b.siteRel);
}

function buildLlmsTxt(pages) {
  const lines = [
    '# armari',
    '',
    '> Local-first reference manager and PDF reader. A single pure-Go binary runs the macOS and Windows desktop apps, CLI, MCP server, and headless Linux server over SQLite.',
    '',
    '## Key Resources',
    '',
    `- [Full English Documentation (llms-full.txt)](${SITE_ROOT}/llms-full.txt): Concatenated English documentation in one file.`,
    '- [armari Repository](https://github.com/signalridge/armari): Source code, issue tracker, and release artifacts.',
    `- [Changelog](${SITE_ROOT}/en/changelog/): Release history and notable changes.`,
    '',
  ];

  for (const locale of ['en', 'zh-cn', 'ja']) {
    lines.push(`## Documentation (${LOCALE_LABELS[locale]})`, '');
    const localePages = pages.filter((p) => p.siteLocale === locale).sort(sortPages);
    for (const section of SECTION_ORDER) {
      const group = localePages.filter((p) => p.section === section);
      if (group.length === 0) continue;
      lines.push(`### ${SECTION_LABELS[section]}`, '');
      for (const page of group) {
        const htmlUrl = `${SITE_ROOT}/${page.siteRelNoExt}/`;
        const rawUrl = `${SITE_ROOT}/raw/${page.siteRel}`;
        const desc = page.description ? `: ${page.description}` : '';
        lines.push(`- [${page.title}](${htmlUrl}) ([raw](${rawUrl}))${desc}`);
      }
      lines.push('');
    }
  }

  return `${lines.join('\n').trimEnd()}\n`;
}

function buildLlmsFullTxt(pages) {
  const enPages = pages.filter((p) => p.siteLocale === 'en').sort(sortPages);
  const header = [
    '# armari: Complete English Documentation',
    '',
    `Source: ${SITE_ROOT}/en/`,
    `Pages: ${enPages.length}`,
    '',
  ].join('\n');

  const chunks = enPages.map((page) => {
    const htmlUrl = `${SITE_ROOT}/${page.siteRelNoExt}/`;
    const rawUrl = `${SITE_ROOT}/raw/${page.siteRel}`;
    const divider = '='.repeat(80);
    return [
      divider,
      `Title: ${page.title}`,
      `Section: ${SECTION_LABELS[page.section] || page.section}`,
      `URL: ${htmlUrl}`,
      `Markdown: ${rawUrl}`,
      `Source: docs/${page.srcRel}`,
      divider,
      '',
      page.llmsBody.trimEnd(),
      '',
    ].join('\n');
  });

  return `${header}\n${chunks.join('\n')}`;
}

async function cleanGenerated() {
  await fs.rm(OUT_DIR, { recursive: true, force: true });
  await fs.mkdir(OUT_DIR, { recursive: true });
  await fs.rm(PUBLIC_ASSETS, { recursive: true, force: true });
  await fs.rm(PUBLIC_RAW, { recursive: true, force: true });
  await fs.rm(PUBLIC_LLMS, { force: true });
  await fs.rm(PUBLIC_LLMS_FULL, { force: true });
}

async function main() {
  await cleanGenerated();

  const files = [];
  for (const loc of SOURCE_LOCALES) {
    const locDir = path.join(DOCS_DIR, loc);
    const found = await walk(locDir, loc);
    files.push(...found);
  }
  files.sort();

  const pages = [];
  for (const srcRel of files) {
    if (path.posix.basename(srcRel) === 'index.md') continue;
    const siteRel = mapRelToSite(srcRel);
    const raw = await fs.readFile(path.join(DOCS_DIR, srcRel), 'utf8');
    const lastUpdated = await sourceLastUpdated(srcRel);
    const outPath = path.join(OUT_DIR, siteRel);
    const rawOutPath = path.join(PUBLIC_RAW, siteRel);
    const { title, description, content, llmsBody } = transform(raw, srcRel, siteRel, lastUpdated);

    await fs.mkdir(path.dirname(outPath), { recursive: true });
    await fs.writeFile(outPath, content, 'utf8');

    await fs.mkdir(path.dirname(rawOutPath), { recursive: true });
    await fs.writeFile(rawOutPath, raw.replace(/\r\n/g, '\n'), 'utf8');

    const parts = siteRel.split('/');
    pages.push({
      srcRel,
      siteRel,
      siteRelNoExt: siteRel.replace(/\.md$/, ''),
      siteLocale: parts[0],
      section: parts[1] || '',
      title,
      description,
      llmsBody,
    });
  }

  // Sync root CHANGELOG.md into English Starlight content + public/raw.
  const changelogSrc = path.join(REPOSITORY_ROOT, 'CHANGELOG.md');
  if (await fs.stat(changelogSrc).then(() => true).catch(() => false)) {
    const rawChangelog = (await fs.readFile(changelogSrc, 'utf8')).replace(/\r\n/g, '\n');
    let body = rawChangelog.replace(/^#\s+Changelog\s*\n+/m, '');
    const changelogOut = path.join(OUT_DIR, 'en/changelog.md');
    const changelogRawOut = path.join(PUBLIC_RAW, 'en/changelog.md');
    const fm = [
      '---',
      'title: "Changelog"',
      'description: "Release history and notable changes for armari."',
      `editUrl: ${yamlQuote('https://github.com/signalridge/armari/edit/main/CHANGELOG.md')}`,
      '---',
      '',
    ];
    await fs.mkdir(path.dirname(changelogOut), { recursive: true });
    await fs.writeFile(changelogOut, `${fm.join('\n')}\n${body.replace(/\n*$/, '\n')}`, 'utf8');
    await fs.mkdir(path.dirname(changelogRawOut), { recursive: true });
    await fs.writeFile(changelogRawOut, rawChangelog, 'utf8');
  }

  await fs.writeFile(PUBLIC_LLMS, buildLlmsTxt(pages), 'utf8');
  await fs.writeFile(PUBLIC_LLMS_FULL, buildLlmsFullTxt(pages), 'utf8');

  // Copy docs/assets -> public/assets (served at `${BASE}/assets/**`).
  const assetsSrc = path.join(DOCS_DIR, 'assets');
  if (await fs.stat(assetsSrc).then(() => true).catch(() => false)) {
    await fs.cp(assetsSrc, PUBLIC_ASSETS, { recursive: true });
  }

  console.log(
    `sync-docs: ${pages.length} pages -> ${path.relative(process.cwd(), OUT_DIR)} (+ public/assets/, public/raw/, public/llms.txt)`,
  );
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});

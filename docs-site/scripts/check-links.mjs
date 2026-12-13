// Verify every internal `href` and `src` in `dist/**/*.html` resolves to a built file.

import { promises as fs } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
const DIST = path.resolve(SCRIPT_DIR, '../dist');
const BASE = '/armari';

async function walkHtml(dir) {
  const out = [];
  for (const entry of await fs.readdir(dir, { withFileTypes: true })) {
    const abs = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      out.push(...(await walkHtml(abs)));
    } else if (entry.isFile() && entry.name.endsWith('.html')) {
      out.push(abs);
    }
  }
  return out;
}

async function exists(filePath) {
  try {
    const st = await fs.stat(filePath);
    return st.isFile();
  } catch {
    return false;
  }
}

async function main() {
  const files = (await walkHtml(DIST)).sort();
  const broken = [];
  const attrRe = /\b(?:href|src)=["']([^"']+)["']/gi;

  for (const file of files) {
    const html = await fs.readFile(file, 'utf8');
    let match;
    while ((match = attrRe.exec(html)) !== null) {
      const val = match[1].trim();
      if (!val || /^(https?:|mailto:|tel:|data:|javascript:|#)/i.test(val)) continue;
      const pathPart = decodeURIComponent(val.split('#')[0].split('?')[0]);
      if (!pathPart) continue;

      let rel;
      if (pathPart.startsWith(`${BASE}/`)) {
        rel = pathPart.slice(BASE.length + 1);
      } else if (pathPart === BASE) {
        rel = '';
      } else if (pathPart.startsWith('/')) {
        broken.push(`${path.relative(DIST, file)}: missing ${BASE} base prefix on "${val}"`);
        continue;
      } else {
        rel = path.posix.normalize(path.posix.join(path.relative(DIST, path.dirname(file)), pathPart));
      }

      const cand1 = path.join(DIST, rel);
      const cand2 = path.join(DIST, rel, 'index.html');
      if (!(await exists(cand1)) && !(await exists(cand2))) {
        broken.push(`${path.relative(DIST, file)}: broken reference "${val}"`);
      }
    }
  }

  if (broken.length > 0) {
    console.error(`check-links: found ${broken.length} broken internal reference(s):`);
    for (const item of broken.slice(0, 50)) console.error(`  - ${item}`);
    process.exit(1);
  }
  console.log(`check-links: ${files.length} HTML files verified, 0 broken internal references`);
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});

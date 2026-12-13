#!/usr/bin/env bash
# Politely fetches and trims real scholarly webpage HTML fixtures for offline golden tests.
# Honors >=3s spacing between requests and never bypasses CAPTCHA or anti-bot challenges.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
# nature.html, springer_link.html and iop_real.html are tracked only as trimmed <head> metadata fixtures;
# re-fetching overwrites them with full publisher pages, so do not commit the result.
UA="armari/0.1 (local-reference-manager; polite-test-fixture-fetch)"

URLS=(
  "acl_q18_1001.html|https://aclanthology.org/Q18-1001/"
  "pubmed_real.html|https://pubmed.ncbi.nlm.nih.gov/20729678/"
  "pmc_real.html|https://pmc.ncbi.nlm.nih.gov/articles/PMC2377243/"
  "plos_real.html|https://journals.plos.org/plosbiology/article?id=10.1371/journal.pbio.1001090"
  "mdpi_real.html|https://www.mdpi.com/2076-3387/3/3/32"
  "frontiers_real.html|https://www.frontiersin.org/journals/psychology/articles/10.3389/fpsyg.2011.00326/full"
  "semanticscholar_real.html|https://www.semanticscholar.org/paper/dd1e49494be449af48cfb223e22766f805d1f216"
  "openreview_real.html|https://openreview.net/forum?id=H1l0N6A9FX"
  "iop_real.html|https://iopscience.iop.org/article/10.1088/0022-3727/34/10/311/meta"
  "oxford_real.html|https://academic.oup.com/isq/article-abstract/57/1/128/1796931"
  "ieee_real.html|https://ieeexplore.ieee.org/document/4607247"
  "acm_real.html|https://dl.acm.org/doi/abs/10.1145/1596655.1596682"
  "wiley_real.html|https://onlinelibrary.wiley.com/doi/10.1002/9781118269381.notes"
  "tandf_real.html|https://www.tandfonline.com/doi/full/10.1080/17487870802543480"
  "jstor_real.html|https://www.jstor.org/stable/1593514"
  "sciencedirect_real.html|https://www.sciencedirect.com/science/article/pii/S0896627311004430"
  "wanfang_real.html|https://d.wanfangdata.com.cn/periodical/hgxb2019z1002"
  "cnki_real.html|https://kns.cnki.net/kcms2/article/abstract?dbcode=CJFD&filename=ZGRK201901001"
)

trim_and_save() {
  local tmp_file="$1"
  local out_file="$2"
  python3 - "$tmp_file" "$out_file" <<'PY'
import re, sys

raw = open(sys.argv[1], 'r', encoding='utf-8', errors='replace').read()
low = raw.lower()
for marker in ('cf-challenge-running', 'cf_chl_opt', 'just a moment...', 'verify you are human', 'anubis_challenge', 'client challenge', 'verifying your browser'):
    if marker in low:
        print(f"SKIP anti-bot marker ({marker})", file=sys.stderr)
        sys.exit(2)
if len(raw.strip()) < 1500:
    print("SKIP thin/challenge shell response", file=sys.stderr)
    sys.exit(2)

# Keep essential metadata scripts (JSON-LD, __NEXT_DATA__, schema-data, xplGlobal, data-iso-key, analytics)
def filter_script(m):
    tag = m.group(0)
    tlow = tag.lower()
    if ('application/ld+json' in tlow or '__next_data__' in tlow or
        'schema-data' in tlow or 'xplglobal.document.metadata' in tlow or
        'data-iso-key' in tlow or 'data-analytics-provider' in tlow):
        return tag
    return ''

trimmed = raw
trimmed = re.sub(r'<svg\b[^>]*>[\s\S]*?</svg>', '', trimmed, flags=re.I)
trimmed = re.sub(r'<style\b[^>]*>[\s\S]*?</style>', '', trimmed, flags=re.I)
trimmed = re.sub(r'<script\b[^>]*>[\s\S]*?</script>', filter_script, trimmed, flags=re.I)
trimmed = re.sub(r'<nav\b[^>]*>[\s\S]*?</nav>', '', trimmed, flags=re.I)
trimmed = re.sub(r'<footer\b[^>]*>[\s\S]*?</footer>', '', trimmed, flags=re.I)
trimmed = re.sub(r'<!--[\s\S]*?-->', '', trimmed)
trimmed = re.sub(r'[ \t]{2,}', ' ', trimmed)
trimmed = re.sub(r'\n{3,}', '\n\n', trimmed)

data = trimmed.encode('utf-8')
if len(data) >= 200 * 1024:
    # Truncate trailing non-head body while closing body/html tags cleanly
    head_end = trimmed.lower().find('</head>')
    keep_limit = 185 * 1024
    if head_end != -1 and head_end < keep_limit:
        trimmed = trimmed[:keep_limit] + "\n</body></html>\n"
    else:
        print(f"SKIP trimmed size {len(data)} >= 200KB", file=sys.stderr)
        sys.exit(3)

with open(sys.argv[2], 'wb') as f:
    f.write(trimmed.encode('utf-8'))
print(f"SAVED {sys.argv[2]} ({len(trimmed.encode('utf-8'))} bytes)")
PY
}

tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT

for entry in "${URLS[@]}"; do
  name="${entry%%|*}"
  url="${entry#*|}"
  echo -n "Fetching $name ($url) ... "
  code="$(curl -sSL --max-time 15 -A "$UA" -o "$tmp" -w "%{http_code}" "$url" || echo "000")"
  if [[ "$code" -ge 200 && "$code" -lt 400 ]]; then
    if trim_and_save "$tmp" "$DIR/$name"; then
      :
    else
      echo "skipped ($name: HTTP $code)"
    fi
  else
    echo "HTTP $code (skipped without bypass)"
  fi
  sleep 3
done

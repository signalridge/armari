#!/usr/bin/env python3
"""Select ~1000 real arXiv distractor papers for the bilingual_arxiv retrieval eval.

The selection is metadata-only (id, title, primary category, year) and written to
distractors.json in the same shape as manifest.json, so fetch_pdfs.py can download
the PDFs unchanged:

    python3 select_distractors.py                       # query the arXiv API, write distractors.json
    python3 fetch_pdfs.py --manifest distractors.json --skip-errors
    # (--out-dir defaults to $ARMARI_EVAL_PDFS or <user cache>/armari-eval/pdfs-1k)

Selection mixes three sources, all deterministic for a fixed --seed and API state:

1. Hard negatives: for every gold paper, title keywords are searched inside the
   gold paper's primary category (relevance order) and the nearest non-gold
   neighbours are kept.
2. Stratified background: a seeded sample per (category, year) cell over
   2015-2025 across cs.CL, cs.CV, cs.LG, cs.IR, cs.AI, cs.CR, cs.RO, stat.ML,
   eess.AS and q-bio.QM.
3. Noise: about 5% physics/math papers, one per (category, year) cell.

Every arXiv API request goes through one throttle (>= 3 s apart, HTTPS only,
generic User-Agent). The download step is a separate process, so the combined
request rate stays below one request per 3 seconds.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import pathlib
import random
import re
import sys
import time
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET
from collections.abc import Callable
from typing import Any

MIN_POLITE_DELAY_S = 3.0
API_URL = "https://export.arxiv.org/api/query"
USER_AGENT = "python-urllib/3 armari-eval-corpus"
ATOM = "{http://www.w3.org/2005/Atom}"
ARXIV = "{http://arxiv.org/schemas/atom}"

CORE_CATEGORIES = [
    "cs.CL",
    "cs.CV",
    "cs.LG",
    "cs.IR",
    "cs.AI",
    "cs.CR",
    "cs.RO",
    "stat.ML",
    "eess.AS",
    "q-bio.QM",
]
NOISE_CATEGORIES = [
    "math.OC",
    "math.PR",
    "physics.optics",
    "cond-mat.mes-hall",
    "astro-ph.CO",
]
YEARS = list(range(2015, 2026))

NEW_STYLE_ID = re.compile(r"^\d{4}\.\d{4,5}$")
STOPWORDS = frozenset(
    ["a", "an", "and", "are", "as", "at", "be", "by", "for", "from", "in", "into", "is", "it", "its", "of", "on", "or", "that", "the", "their", "this", "to", "towards", "toward", "using", "via", "with", "within", "without", "we", "our", "can", "how", "what", "when", "why", "does", "do", "not", "learning", "model", "models", "based", "approach", "method", "methods", "paper", "study", "analysis"]
)


class Throttle:
    """Enforces a minimum gap between consecutive network requests."""

    def __init__(
        self,
        delay_s: float,
        clock: Callable[[], float] = time.monotonic,
        sleep: Callable[[float], None] = time.sleep,
    ) -> None:
        self.delay_s = max(delay_s, MIN_POLITE_DELAY_S)
        self._clock = clock
        self._sleep = sleep
        self._last: float | None = None

    def wait(self) -> None:
        if self._last is not None:
            gap = self.delay_s - (self._clock() - self._last)
            if gap > 0:
                self._sleep(gap)
        self._last = self._clock()


def normalize_id(raw: str) -> str:
    """Return the version-less arXiv id from an Atom <id> URL."""
    tail = raw.rsplit("/abs/", 1)[-1].strip()
    return re.sub(r"v\d+$", "", tail)


def parse_feed(xml_text: str) -> list[dict[str, Any]]:
    root = ET.fromstring(xml_text)
    out: list[dict[str, Any]] = []
    for e in root.findall(ATOM + "entry"):
        raw_id = (e.findtext(ATOM + "id") or "").strip()
        if "/abs/" not in raw_id:
            continue  # error entries carry an api/errors id
        title = " ".join((e.findtext(ATOM + "title") or "").split())
        published = (e.findtext(ATOM + "published") or "")[:4]
        prim = e.find(ARXIV + "primary_category")
        out.append(
            {
                "arxiv_id": normalize_id(raw_id),
                "title": title,
                "primary_category": prim.get("term", "") if prim is not None else "",
                "year": int(published) if published.isdigit() else 0,
            }
        )
    return out


def title_keywords(title: str, limit: int = 5) -> list[str]:
    seen: list[str] = []
    for tok in re.findall(r"[A-Za-z][A-Za-z0-9\-]{2,}", title.lower()):
        if tok in STOPWORDS or tok in seen:
            continue
        seen.append(tok)
    seen.sort(key=lambda t: (-len(t), t))
    return seen[:limit]


def api_url(
    search_query: str = "",
    id_list: str = "",
    start: int = 0,
    max_results: int = 100,
    sort_by: str = "relevance",
    sort_order: str = "descending",
) -> str:
    params: dict[str, str] = {"start": str(start), "max_results": str(max_results)}
    if search_query:
        params["search_query"] = search_query
        params["sortBy"] = sort_by
        params["sortOrder"] = sort_order
    if id_list:
        params["id_list"] = id_list
    return API_URL + "?" + urllib.parse.urlencode(params)


def http_get(url: str, timeout_s: float = 60.0) -> str:
    parsed = urllib.parse.urlsplit(url)
    if parsed.scheme.lower() != "https" or parsed.netloc != "export.arxiv.org":
        raise ValueError(f"refusing URL outside https://export.arxiv.org: {url!r}")
    req = urllib.request.Request(url, headers={"User-Agent": USER_AGENT})
    with urllib.request.urlopen(req, timeout=timeout_s) as resp:
        return resp.read().decode("utf-8")


class ApiClient:
    """Throttled arXiv API client with bounded retries."""

    def __init__(
        self,
        throttle: Throttle,
        fetch: Callable[[str], str] = http_get,
        retries: int = 6,
        log: Callable[[str], None] | None = None,
        cache_dir: pathlib.Path | None = None,
    ) -> None:
        self.cache_dir = cache_dir  # raw Atom responses by URL hash: reruns resume without new requests
        self.throttle = throttle
        self.fetch = fetch
        self.retries = retries
        self.log = log or (lambda m: print(m, file=sys.stderr, flush=True))
        self.requests = 0

    def query(self, **kw: Any) -> list[dict[str, Any]]:
        url = api_url(**kw)
        cached = self.cache_dir / (hashlib.sha256(url.encode()).hexdigest() + ".xml") if self.cache_dir else None
        if cached is not None and cached.is_file():
            return parse_feed(cached.read_text(encoding="utf-8"))
        last_err: Exception | None = None
        for attempt in range(self.retries):
            self.throttle.wait()
            self.requests += 1
            try:
                text = self.fetch(url)
                entries = parse_feed(text)
                if cached is not None:
                    cached.parent.mkdir(parents=True, exist_ok=True)
                    cached.write_text(text, encoding="utf-8")
                return entries
            except Exception as err:  # network, HTTP 429/503, XML
                last_err = err
                self.log(f"api attempt {attempt + 1}/{self.retries} failed: {err}")
                if attempt + 1 < self.retries:
                    self.throttle._sleep(30.0 * 2 ** attempt)  # 429: back off 30 s, 60 s, 120 s, ...
        raise RuntimeError(
            f"arXiv API query failed after {self.retries} attempts: {last_err}"
        )


def seeded_rng(seed: int, *parts: str) -> random.Random:
    h = hashlib.sha256((str(seed) + "|" + "|".join(parts)).encode()).digest()
    return random.Random(int.from_bytes(h[:8], "big"))


def usable(entry: dict[str, Any], exclude: set[str]) -> bool:
    return (
        NEW_STYLE_ID.match(entry["arxiv_id"]) is not None
        and entry["arxiv_id"] not in exclude
        and bool(entry["title"])
        and YEARS[0] <= entry["year"] <= YEARS[-1] + 1
    )


def select(
    client: ApiClient,
    gold: list[dict[str, Any]],
    seed: int = 1,
    hard_per_gold: int = 5,
    per_cell: int = 6,
    noise_per_cell: int = 1,
) -> list[dict[str, Any]]:
    gold_ids = {g["arxiv_id"] for g in gold}
    chosen: dict[str, dict[str, Any]] = {}

    def add(entry: dict[str, Any], source: str) -> None:
        if entry["arxiv_id"] not in chosen:
            chosen[entry["arxiv_id"]] = {**entry, "source": source}

    # 1. Hard negatives next to every gold paper (metadata from the API, not the manifest,
    # so native-language gold titles still yield English keywords).
    api_meta: dict[str, dict[str, Any]] = {}
    ids = [g["arxiv_id"] for g in gold]
    for i in range(0, len(ids), 50):
        for e in client.query(id_list=",".join(ids[i : i + 50]), max_results=50):
            api_meta[e["arxiv_id"]] = e
    for g in gold:
        meta = api_meta.get(g["arxiv_id"])
        if not meta or not meta["primary_category"]:
            continue
        kws = title_keywords(meta["title"])
        if not kws:
            continue
        q = (
            f"cat:{meta['primary_category']} AND ("
            + " OR ".join(f"ti:{k}" for k in kws)
            + ")"
        )
        taken = 0
        for e in client.query(search_query=q, max_results=hard_per_gold * 3):
            if taken >= hard_per_gold:
                break
            if usable(e, gold_ids) and e["arxiv_id"] not in chosen:
                add(e, f"hard:{g['arxiv_id']}")
                taken += 1

    # 2 and 3. Stratified background plus physics/math noise.
    for cats, quota, label in (
        (CORE_CATEGORIES, per_cell, "bg"),
        (NOISE_CATEGORIES, noise_per_cell, "noise"),
    ):
        for cat in cats:
            for year in YEARS:
                rng = seeded_rng(seed, cat, str(year))
                q = f"cat:{cat} AND submittedDate:[{year}01010000 TO {year}12312359]"
                offset = rng.randrange(0, 600)
                entries = client.query(
                    search_query=q,
                    start=offset,
                    max_results=60,
                    sort_by="submittedDate",
                    sort_order="ascending",
                )
                pool = [
                    e
                    for e in entries
                    if usable(e, gold_ids) and e["arxiv_id"] not in chosen
                ]
                rng.shuffle(pool)
                for e in pool[:quota]:
                    add(e, f"{label}:{cat}:{year}")

    return sorted(chosen.values(), key=lambda e: e["arxiv_id"])


def to_manifest(entries: list[dict[str, Any]], seed: int) -> dict[str, Any]:
    return {
        "version": "1.0",
        "description": (
            f"{len(entries)} real arXiv distractor papers (metadata only) for the bilingual_arxiv "
            "retrieval eval; fetch PDFs with fetch_pdfs.py --manifest distractors.json."
        ),
        "selection": {
            "script": "select_distractors.py",
            "seed": seed,
            "api": API_URL,
            "core_categories": CORE_CATEGORIES,
            "noise_categories": NOISE_CATEGORIES,
            "years": [YEARS[0], YEARS[-1]],
        },
        "papers": [
            {
                "id": f"arxiv-{e['arxiv_id']}",
                "arxiv_id": e["arxiv_id"],
                "pdf_url": f"https://arxiv.org/pdf/{e['arxiv_id']}.pdf",
                "title": e["title"],
                "primary_category": e["primary_category"],
                "year": e["year"],
                "source": e["source"],
            }
            for e in entries
        ],
    }


def main() -> int:
    here = pathlib.Path(__file__).resolve().parent
    ap = argparse.ArgumentParser(
        description="Select arXiv distractor papers (metadata only)."
    )
    ap.add_argument(
        "--gold-manifest", type=pathlib.Path, default=here / "manifest.json"
    )
    ap.add_argument("--out", type=pathlib.Path, default=here / "distractors.json")
    ap.add_argument("--seed", type=int, default=1)
    ap.add_argument(
        "--delay", type=float, default=3.2, help="seconds between API requests (>= 3.0)"
    )
    ap.add_argument("--cache-dir", type=pathlib.Path, default=None,
                    help="cache raw API responses here so an interrupted run resumes without repeating requests")
    ap.add_argument("--hard-per-gold", type=int, default=5)
    ap.add_argument("--per-cell", type=int, default=6)
    args = ap.parse_args()

    gold = json.loads(args.gold_manifest.read_text(encoding="utf-8"))["papers"]
    client = ApiClient(Throttle(args.delay), cache_dir=args.cache_dir)
    entries = select(
        client,
        gold,
        seed=args.seed,
        hard_per_gold=args.hard_per_gold,
        per_cell=args.per_cell,
    )
    args.out.write_text(
        json.dumps(to_manifest(entries, args.seed), indent=2, ensure_ascii=False)
        + "\n",
        encoding="utf-8",
    )
    print(
        f"selected {len(entries)} distractors with {client.requests} API requests -> {args.out}"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

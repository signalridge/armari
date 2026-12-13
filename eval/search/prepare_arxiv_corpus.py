#!/usr/bin/env python3
"""Prepare an ExternalDataset JSON for eval/search (§9.5, §9.6).

Supports two sources:
  1. Converting upstream `princeton-nlp/LitSearch` splits (`queries.jsonl` +
     `corpus_clean.jsonl` via `--litsearch-queries` and `--litsearch-corpus`).
  2. Fetching public arXiv abstracts via the official arXiv Atom API
     (`--arxiv-categories cs.CL,cs.LG,cs.IR,cs.DB --limit 10000`) to generate
     a §9.6-scale real-text arXiv corpus + §9.5 evaluation queries.
"""

from __future__ import annotations

import argparse
import json
import pathlib
import re
import sys
import time
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET
from typing import Any

ATOM_NS = "{http://www.w3.org/2005/Atom}"
ARXIV_API = "https://export.arxiv.org/api/query"

_QUERY_SYNTAX_PUNCT_RE = re.compile(r'[():"\[\]{}<>]+')


def clean_ws(text: str) -> str:
    return " ".join(text.split())


def sanitize_query_text(text: str) -> str:
    """Strip armari query-syntax operators/punctuation so free-text queries parse cleanly."""
    cleaned = _QUERY_SYNTAX_PUNCT_RE.sub(" ", text)
    tokens: list[str] = []
    for raw_tok in cleaned.split():
        # Strip leading '-' exclusion syntax and trailing/leading ':' field syntax.
        tok = raw_tok.lstrip("-").strip(":")
        if not tok:
            continue
        if ":" in tok:
            tok = tok.replace(":", " ")
        for sub in tok.split():
            sub_clean = sub.lstrip("-")
            if not sub_clean:
                continue
            if sub_clean == "OR":
                sub_clean = "or"
            tokens.append(sub_clean)
    return " ".join(tokens)


def split_chunks(text: str, target_words: int = 120) -> list[str]:
    words = text.split()
    if not words:
        return []
    return [" ".join(words[i : i + target_words]) for i in range(0, len(words), target_words)]


def load_litsearch_splits(
    queries_path: pathlib.Path,
    corpus_path: pathlib.Path,
    limit: int,
) -> dict[str, Any]:
    """Load upstream princeton-nlp/LitSearch (`query` + `corpus_clean`) JSONL splits."""
    corpus_by_id: dict[str, dict[str, Any]] = {}
    with corpus_path.open("r", encoding="utf-8") as cf:
        for raw in cf:
            raw = raw.strip()
            if not raw:
                continue
            row = json.loads(raw)
            cid = str(row.get("corpusid") or "").strip()
            if not cid:
                continue
            title = clean_ws(row.get("title") or "")
            abstract = clean_ws(row.get("abstract") or "")
            full_paper = clean_ws(row.get("full_paper") or "")
            body = full_paper or abstract or title
            authors = [clean_ws(str(a)) for a in (row.get("authors") or []) if clean_ws(str(a))]
            corpus_by_id[cid] = {
                "id": cid,
                "title": title or f"LitSearch {cid}",
                "abstract": abstract,
                "year": int(row.get("year") or 2024),
                "venue": clean_ws(row.get("venue") or "arXiv"),
                "authors": authors,
                "tags": ["litsearch"],
                "chunks": split_chunks(body) or [title or cid],
            }

    queries: list[dict[str, Any]] = []
    referenced_ids: list[str] = []
    referenced_seen: set[str] = set()

    with queries_path.open("r", encoding="utf-8") as qf:
        for idx, raw in enumerate(qf):
            raw = raw.strip()
            if not raw:
                continue
            row = json.loads(raw)
            qtext = sanitize_query_text(clean_ws(row.get("query") or ""))
            raw_cids = [str(x).strip() for x in (row.get("corpusids") or []) if str(x).strip()]
            rel_cids = [cid for cid in raw_cids if cid in corpus_by_id]
            if not qtext or not rel_cids:
                continue
            if limit > 0:
                needed_new = [cid for cid in rel_cids if cid not in referenced_seen]
                if len(referenced_seen) + len(needed_new) > limit:
                    continue
            for cid in rel_cids:
                if cid not in referenced_seen:
                    referenced_seen.add(cid)
                    referenced_ids.append(cid)
            queries.append(
                {
                    "id": f"ls-{idx+1}",
                    "category": "hybrid",
                    "query": qtext,
                    "relevant_papers": rel_cids,
                    "expected_quotes": [
                        clean_ws(q) for q in (row.get("expected_quotes") or []) if clean_ws(q)
                    ],
                }
            )

    selected_papers: list[dict[str, Any]] = [corpus_by_id[cid] for cid in referenced_ids]
    if limit <= 0 or len(selected_papers) < limit:
        for cid, paper in corpus_by_id.items():
            if cid in referenced_seen:
                continue
            selected_papers.append(paper)
            if limit > 0 and len(selected_papers) >= limit:
                break

    return {"papers": selected_papers, "queries": queries}


def parse_arxiv_atom(xml_bytes: bytes) -> list[dict[str, Any]]:
    root = ET.fromstring(xml_bytes)
    out: list[dict[str, Any]] = []
    for entry in root.findall(f"{ATOM_NS}entry"):
        raw_id = clean_ws(entry.findtext(f"{ATOM_NS}id", ""))
        arxiv_id = raw_id.rsplit("/", 1)[-1]
        title = clean_ws(entry.findtext(f"{ATOM_NS}title", ""))
        abstract = clean_ws(entry.findtext(f"{ATOM_NS}summary", ""))
        published = clean_ws(entry.findtext(f"{ATOM_NS}published", ""))
        year = int(published[:4]) if len(published) >= 4 and published[:4].isdigit() else 2024
        authors = [
            clean_ws(a.findtext(f"{ATOM_NS}name", ""))
            for a in entry.findall(f"{ATOM_NS}author")
        ]
        authors = [a for a in authors if a]
        if not arxiv_id or not title:
            continue
        out.append(
            {
                "id": f"arxiv-{arxiv_id}",
                "title": title,
                "abstract": abstract,
                "year": year,
                "venue": "arXiv",
                "authors": authors,
                "tags": ["arxiv"],
                "chunks": split_chunks(f"{title}. {abstract}"),
            }
        )
    return out


def fetch_arxiv_batch(search_query: str, start: int, max_results: int) -> list[dict[str, Any]]:
    params = urllib.parse.urlencode(
        {
            "search_query": search_query,
            "start": start,
            "max_results": max_results,
            "sortBy": "submittedDate",
            "sortOrder": "descending",
        }
    )
    url = f"{ARXIV_API}?{params}"
    req = urllib.request.Request(url, headers={"User-Agent": "armari-eval/0.6 (spec-9.5-corpus)"})
    with urllib.request.urlopen(req, timeout=30) as resp:
        xml_bytes = resp.read()
    return parse_arxiv_atom(xml_bytes)


def build_arxiv_dataset(papers: list[dict[str, Any]]) -> dict[str, Any]:
    queries: list[dict[str, Any]] = []
    for i, p in enumerate(papers[: min(50, len(papers))]):
        sents = [s.strip() for s in p["abstract"].split(".") if len(s.strip().split()) >= 6]
        quote = sents[0] if sents else p["title"]
        qtext = sanitize_query_text(f"{p['title']} {' '.join(quote.split()[:6])}")
        if not qtext:
            continue
        queries.append(
            {
                "id": f"arxiv-q-{i+1}",
                "category": "hybrid",
                "query": qtext,
                "relevant_papers": [p["id"]],
                "expected_quotes": [quote],
            }
        )
    return {"papers": papers, "queries": queries}


def fetch_arxiv_corpus(categories: list[str], limit: int, page_size: int, delay_s: float) -> dict[str, Any]:
    expr = " OR ".join(f"cat:{c.strip()}" for c in categories if c.strip())
    papers: list[dict[str, Any]] = []
    seen: set[str] = set()
    start = 0

    while len(papers) < limit:
        batch_n = min(page_size, limit - len(papers))
        batch = fetch_arxiv_batch(expr, start, batch_n)
        if not batch:
            break
        for p in batch:
            if p["id"] not in seen:
                seen.add(p["id"])
                papers.append(p)
        start += len(batch)
        if len(papers) < limit and delay_s > 0:
            time.sleep(delay_s)

    return build_arxiv_dataset(papers)


def main() -> int:
    ap = argparse.ArgumentParser(description="Build ExternalDataset JSON for eval/search (§9.5/§9.6).")
    ap.add_argument("--out", required=True, help="Output JSON path")
    ap.add_argument("--litsearch-queries", default="", help="Path to LitSearch query JSONL split")
    ap.add_argument("--litsearch-corpus", default="", help="Path to LitSearch corpus_clean JSONL split")
    ap.add_argument("--arxiv-categories", default="cs.CL,cs.LG,cs.IR,cs.DB", help="Comma-separated arXiv categories")
    ap.add_argument("--limit", type=int, default=200, help="Maximum papers to include")
    ap.add_argument("--page-size", type=int, default=100, help="arXiv API page size (<= 200)")
    ap.add_argument("--delay", type=float, default=3.1, help="Polite delay between arXiv API pages (seconds)")
    args = ap.parse_args()

    if bool(args.litsearch_queries) != bool(args.litsearch_corpus):
        ap.error("--litsearch-queries and --litsearch-corpus must be supplied together")

    if args.litsearch_queries:
        ds = load_litsearch_splits(
            pathlib.Path(args.litsearch_queries),
            pathlib.Path(args.litsearch_corpus),
            args.limit,
        )
    else:
        cats = [c.strip() for c in args.arxiv_categories.split(",") if c.strip()]
        ds = fetch_arxiv_corpus(cats, args.limit, min(args.page_size, 200), args.delay)

    out_path = pathlib.Path(args.out)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(json.dumps(ds, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    print(f"Wrote {len(ds['papers'])} papers and {len(ds['queries'])} queries to {out_path}", file=sys.stderr)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

#!/usr/bin/env python3
"""Download open-access arXiv PDFs listed in manifest.json to a local temp/output directory.

PDFs are never committed to git; this script fetches them on demand with a polite
>= 3s delay between arXiv requests and verifies the %PDF- magic header.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import pathlib
import sys
import tempfile
import time
import urllib.parse
import urllib.request
from typing import Any, Callable

MIN_POLITE_DELAY_S = 3.0


def load_manifest(path: pathlib.Path) -> list[dict[str, Any]]:
    data = json.loads(path.read_text(encoding="utf-8"))
    papers = data.get("papers") or []
    if not isinstance(papers, list) or not papers:
        raise ValueError(f"manifest {path} has no papers")
    return papers


def is_valid_pdf_file(path: pathlib.Path) -> bool:
    if not path.is_file() or path.stat().st_size < 1024:
        return False
    with path.open("rb") as f:
        head = f.read(5)
    return head == b"%PDF-"


def _validate_https_url(url: str) -> None:
    parsed = urllib.parse.urlsplit(url)
    if parsed.scheme.lower() != "https" or not parsed.netloc:
        raise ValueError(f"refusing non-HTTPS or empty-host URL: {url!r}")


def _safe_dest_path(out_dir: pathlib.Path, arxiv_id: str) -> pathlib.Path:
    if not arxiv_id or "/" in arxiv_id or "\\" in arxiv_id or ".." in arxiv_id:
        raise ValueError(f"invalid arxiv_id for output filename: {arxiv_id!r}")
    root = out_dir.resolve()
    dest = (out_dir / f"{arxiv_id}.pdf").resolve()
    if not dest.is_relative_to(root):
        raise ValueError(f"output path {dest} escapes directory {root}")
    return dest


def download_pdf(url: str, dest: pathlib.Path, timeout_s: float = 60.0) -> str:
    _validate_https_url(url)
    req = urllib.request.Request(
        url,
        headers={"User-Agent": "python-urllib/3 armari-eval-corpus"},
    )
    dest.parent.mkdir(parents=True, exist_ok=True)
    tmp = dest.with_suffix(".pdf.part")
    h = hashlib.sha256()
    with urllib.request.urlopen(req, timeout=timeout_s) as resp, tmp.open("wb") as out:
        first = resp.read(8192)
        if not first.startswith(b"%PDF-"):
            tmp.unlink(missing_ok=True)
            raise ValueError(f"response from {url} is not a PDF (head={first[:16]!r})")
        h.update(first)
        out.write(first)
        while True:
            chunk = resp.read(65536)
            if not chunk:
                break
            h.update(chunk)
            out.write(chunk)
    tmp.replace(dest)
    return h.hexdigest()


def fetch_all(
    manifest_path: pathlib.Path,
    out_dir: pathlib.Path,
    delay_s: float = 3.2,
    limit: int = 0,
    only_ids: set[str] | None = None,
    skip_errors: bool = False,
    downloader: Callable[[str, pathlib.Path], str] | None = None,
    sleep: Callable[[float], None] = time.sleep,
) -> list[dict[str, Any]]:
    """Download every manifest PDF that is not already cached.

    With skip_errors, a failed download is recorded as {"arxiv_id", "error"} and the loop
    continues (the next run retries it); the polite delay also applies after failures.
    """
    downloader = downloader or download_pdf
    if delay_s < MIN_POLITE_DELAY_S:
        delay_s = MIN_POLITE_DELAY_S
    papers = load_manifest(manifest_path)
    out_dir.mkdir(parents=True, exist_ok=True)

    selected: list[dict[str, Any]] = []
    for p in papers:
        aid = str(p.get("arxiv_id") or p.get("id") or "").strip()
        if only_ids and aid not in only_ids and p.get("id") not in only_ids:
            continue
        selected.append(p)
        if limit > 0 and len(selected) >= limit:
            break

    results: list[dict[str, Any]] = []
    downloaded_count = 0
    for idx, p in enumerate(selected):
        aid = str(p.get("arxiv_id") or "").strip()
        url = str(p.get("pdf_url") or "").strip()
        if not aid or not url:
            raise ValueError(f"paper[{idx}] missing arxiv_id or pdf_url")
        dest = _safe_dest_path(out_dir, aid)
        if is_valid_pdf_file(dest):
            sha = hashlib.sha256(dest.read_bytes()).hexdigest()
            results.append({"arxiv_id": aid, "path": str(dest), "sha256": sha, "cached": True})
            continue
        if downloaded_count > 0:
            sleep(delay_s)
        downloaded_count += 1
        try:
            sha = downloader(url, dest)
        except Exception as err:
            if not skip_errors:
                raise
            results.append({"arxiv_id": aid, "error": str(err)})
            print(f"[{idx+1}/{len(selected)}] FAILED {aid}: {err}", file=sys.stderr, flush=True)
            if any(code in str(err) for code in ("429", "503")):
                sleep(60.0)  # arXiv is rate limiting us: back off before the next request
            continue
        results.append({"arxiv_id": aid, "path": str(dest), "sha256": sha, "cached": False})
        print(f"[{idx+1}/{len(selected)}] fetched {aid}.pdf ({dest.stat().st_size} bytes)", file=sys.stderr, flush=True)

    return results


def eval_pdfs_dir() -> pathlib.Path:
    """Resolve the PDF corpus dir like internal/app/eval/evalpaths.PDFsDir.

    ARMARI_EVAL_PDFS wins; otherwise <user cache>/armari-eval/pdfs-1k.
    """
    env = os.environ.get("ARMARI_EVAL_PDFS", "").strip()
    if env:
        return pathlib.Path(env)
    if sys.platform == "darwin":
        base = pathlib.Path.home() / "Library" / "Caches"
    elif os.name == "nt":
        base = pathlib.Path(os.environ.get("LOCALAPPDATA", str(pathlib.Path.home())))
    else:
        base = pathlib.Path(os.environ.get("XDG_CACHE_HOME") or pathlib.Path.home() / ".cache")
    return base / "armari-eval" / "pdfs-1k"


def main() -> int:
    default_manifest = pathlib.Path(__file__).resolve().with_name("manifest.json")
    default_out = eval_pdfs_dir()
    ap = argparse.ArgumentParser(description="Fetch real arXiv PDFs for armari eval set (no PDFs committed).")
    ap.add_argument("--manifest", type=pathlib.Path, default=default_manifest, help="Path to manifest.json")
    ap.add_argument("--out-dir", type=pathlib.Path, default=default_out, help="Directory to store downloaded PDFs")
    ap.add_argument("--delay", type=float, default=3.2, help="Polite delay between requests in seconds (>= 3.0)")
    ap.add_argument("--limit", type=int, default=0, help="Optional maximum number of PDFs to fetch")
    ap.add_argument("--ids", default="", help="Optional comma-separated arXiv IDs to fetch")
    ap.add_argument("--skip-errors", action="store_true", help="record failed downloads and continue; rerun to retry")
    args = ap.parse_args()

    only_ids = {s.strip() for s in args.ids.split(",") if s.strip()} if args.ids else None
    results = fetch_all(args.manifest, args.out_dir, delay_s=args.delay, limit=args.limit, only_ids=only_ids,
                        skip_errors=args.skip_errors)
    failed = [r for r in results if "error" in r]
    print(json.dumps({"count": len(results), "failed": len(failed), "out_dir": str(args.out_dir), "files": results}, indent=2))
    return 1 if failed else 0


if __name__ == "__main__":
    raise SystemExit(main())

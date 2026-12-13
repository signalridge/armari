#!/usr/bin/env python3
"""Offline unit tests for select_distractors.py and fetch_pdfs.py --skip-errors (no network)."""

import json
import pathlib
import tempfile
import unittest

from eval.datasets.bilingual_arxiv import fetch_pdfs, select_distractors as sd


def feed(*entries: tuple[str, str, str, str]) -> str:
    body = ""
    for aid, title, cat, published in entries:
        body += (
            f"<entry><id>http://arxiv.org/abs/{aid}v2</id><published>{published}</published>"
            f"<title>{title}</title><arxiv:primary_category term=\"{cat}\"/></entry>"
        )
    return (
        '<feed xmlns="http://www.w3.org/2005/Atom" xmlns:arxiv="http://arxiv.org/schemas/atom">'
        + body + "</feed>"
    )


class FakeFetch:
    """Answers API URLs with canned feeds and records them."""

    def __init__(self) -> None:
        self.urls: list[str] = []

    def __call__(self, url: str) -> str:
        self.urls.append(url)
        if "id_list=" in url:
            return feed(("2402.03216", "M3 Embedding multilingual", "cs.CL", "2024-02-05T00:00:00Z"))
        if "submittedDate" in url:
            cat = "cs.CL" if "cs.CL" in url else "math.OC"
            base = len(self.urls) * 20  # distinct ids per request
            return feed(*[(f"2101.{base + n:05d}", f"Paper {base + n}", cat, "2021-01-02T00:00:00Z") for n in range(1, 12)])
        return feed(
            ("2402.03216", "the gold paper itself", "cs.CL", "2024-02-05T00:00:00Z"),
            ("2301.00001", "Neighbour one", "cs.CL", "2023-01-02T00:00:00Z"),
            ("hep-th/9901001", "old style id", "hep-th", "1999-01-02T00:00:00Z"),
            ("2301.00002", "Neighbour two", "cs.CL", "2023-01-03T00:00:00Z"),
        )


def client(fetch: FakeFetch) -> sd.ApiClient:
    sleeps: list[float] = []
    return sd.ApiClient(sd.Throttle(3.0, sleep=sleeps.append), fetch=fetch, log=lambda m: None)


class TestSelect(unittest.TestCase):
    def test_parse_feed_strips_version_and_whitespace(self) -> None:
        got = sd.parse_feed(feed(("2301.00001", "Two\n   lines", "cs.LG", "2023-05-01T00:00:00Z")))
        self.assertEqual(got, [{"arxiv_id": "2301.00001", "title": "Two lines", "primary_category": "cs.LG", "year": 2023}])

    def test_throttle_never_goes_below_three_seconds(self) -> None:
        now = [0.0]
        slept: list[float] = []

        def sleep(s: float) -> None:
            slept.append(s)
            now[0] += s

        t = sd.Throttle(0.1, clock=lambda: now[0], sleep=sleep)
        t.wait()
        t.wait()
        self.assertEqual(slept, [3.0])

    def test_api_rejects_non_arxiv_or_plain_http_urls(self) -> None:
        with self.assertRaises(ValueError):
            sd.http_get("http://export.arxiv.org/api/query")
        with self.assertRaises(ValueError):
            sd.http_get("https://example.com/api/query")

    def test_select_excludes_gold_and_old_ids_and_is_deterministic(self) -> None:
        gold = [{"arxiv_id": "2402.03216"}]
        a = sd.select(client(FakeFetch()), gold, seed=7, hard_per_gold=5, per_cell=2)
        b = sd.select(client(FakeFetch()), gold, seed=7, hard_per_gold=5, per_cell=2)
        self.assertEqual(a, b)
        ids = [e["arxiv_id"] for e in a]
        self.assertNotIn("2402.03216", ids)
        self.assertNotIn("hep-th/9901001", ids)
        self.assertEqual(len(ids), len(set(ids)))
        sources = {e["source"].split(":")[0] for e in a}
        self.assertEqual(sources, {"hard", "bg", "noise"})
        c = sd.select(client(FakeFetch()), gold, seed=8, hard_per_gold=5, per_cell=2)
        self.assertNotEqual(a, c)

    def test_cache_resumes_without_new_requests(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            fetch = FakeFetch()
            c = sd.ApiClient(sd.Throttle(3.0, sleep=lambda s: None), fetch=fetch, log=lambda m: None, cache_dir=pathlib.Path(td))
            first = c.query(search_query="cat:cs.CL", max_results=5)
            second = c.query(search_query="cat:cs.CL", max_results=5)
            self.assertEqual(first, second)
            self.assertEqual(len(fetch.urls), 1)

    def test_manifest_shape_is_fetchable(self) -> None:
        m = sd.to_manifest([{"arxiv_id": "2301.00001", "title": "T", "primary_category": "cs.CL", "year": 2023, "source": "bg"}], 1)
        with tempfile.TemporaryDirectory() as td:
            path = pathlib.Path(td) / "d.json"
            path.write_text(json.dumps(m))
            papers = fetch_pdfs.load_manifest(path)
        self.assertEqual(papers[0]["pdf_url"], "https://arxiv.org/pdf/2301.00001.pdf")
        self.assertNotIn("abstract", papers[0])

    def test_committed_distractors_are_clean(self) -> None:
        here = pathlib.Path(__file__).parent
        path = here / "distractors.json"
        if not path.exists():
            self.skipTest("distractors.json not generated yet")
        gold = {p["arxiv_id"] for p in fetch_pdfs.load_manifest(here / "manifest.json")}
        papers = fetch_pdfs.load_manifest(path)
        ids = [p["arxiv_id"] for p in papers]
        self.assertGreaterEqual(len(ids), 1000)
        self.assertEqual(len(ids), len(set(ids)))
        self.assertFalse(gold & set(ids))
        for p in papers:
            self.assertRegex(p["arxiv_id"], r"^\d{4}\.\d{4,5}$")
            self.assertTrue(p["pdf_url"].startswith("https://arxiv.org/pdf/"))
            self.assertTrue(p["title"])


class TestFetchSkipErrors(unittest.TestCase):
    def test_failures_recorded_and_delay_applies_after_failure(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            td_path = pathlib.Path(td)
            manifest = td_path / "m.json"
            manifest.write_text(json.dumps({"papers": [
                {"arxiv_id": f"2301.0000{i}", "pdf_url": f"https://arxiv.org/pdf/2301.0000{i}.pdf"} for i in range(1, 4)
            ]}))
            slept: list[float] = []

            def dl(url: str, dest: pathlib.Path) -> str:
                if url.endswith("00001.pdf"):
                    raise ValueError("HTTP Error 404")
                dest.write_bytes(b"%PDF-1.7\n" + b"0" * 2048)
                return "sha"

            res = fetch_pdfs.fetch_all(manifest, td_path / "out", delay_s=1.0, skip_errors=True,
                                       downloader=dl, sleep=slept.append)
            self.assertEqual([("error" in r) for r in res], [True, False, False])
            self.assertEqual(slept, [3.0, 3.0])
            with self.assertRaises(ValueError):
                fetch_pdfs.fetch_all(manifest, td_path / "out2", skip_errors=False, downloader=dl, sleep=slept.append)

            # A rerun retries only what is missing: the two good files are cached.
            res2 = fetch_pdfs.fetch_all(manifest, td_path / "out", skip_errors=True, downloader=dl, sleep=slept.append)
            self.assertEqual([r.get("cached", False) for r in res2], [False, True, True])


if __name__ == "__main__":
    unittest.main()

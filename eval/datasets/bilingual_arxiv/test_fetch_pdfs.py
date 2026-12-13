#!/usr/bin/env python3
"""Unit tests for eval/datasets/bilingual_arxiv/fetch_pdfs.py."""

import pathlib
import tempfile
import unittest

from eval.datasets.bilingual_arxiv import fetch_pdfs


class TestFetchPDFs(unittest.TestCase):
    def test_manifest_has_40_real_arxiv_papers(self) -> None:
        manifest_path = pathlib.Path(__file__).with_name("manifest.json")
        papers = fetch_pdfs.load_manifest(manifest_path)
        self.assertGreaterEqual(len(papers), 40)
        seen_ids = set()
        for p in papers:
            aid = p["arxiv_id"]
            self.assertNotIn(aid, seen_ids)
            seen_ids.add(aid)
            self.assertTrue(p["pdf_url"].startswith("https://arxiv.org/pdf/"))
            self.assertTrue(p["title"])

    def test_is_valid_pdf_file_checks_magic_and_size(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            td_path = pathlib.Path(td)
            bad = td_path / "bad.pdf"
            bad.write_bytes(b"<html>not a pdf</html>" * 100)
            self.assertFalse(fetch_pdfs.is_valid_pdf_file(bad))

            small = td_path / "small.pdf"
            small.write_bytes(b"%PDF-1.7\n")
            self.assertFalse(fetch_pdfs.is_valid_pdf_file(small))

            good = td_path / "good.pdf"
            good.write_bytes(b"%PDF-1.7\n" + b"0" * 2048)
            self.assertTrue(fetch_pdfs.is_valid_pdf_file(good))

    def test_rejects_non_https_urls_and_path_traversal(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            out_dir = pathlib.Path(td)
            for bad_url in ("file:///etc/passwd", "http://arxiv.org/pdf/2402.03216.pdf", "ftp://example.com/a.pdf"):
                with self.assertRaises(ValueError):
                    fetch_pdfs.download_pdf(bad_url, out_dir / "x.pdf")

            for bad_id in ("../escape", "sub/dir", "back\\slash", "..", ""):
                with self.assertRaises(ValueError):
                    fetch_pdfs._safe_dest_path(out_dir, bad_id)

            safe = fetch_pdfs._safe_dest_path(out_dir, "2402.03216")
            self.assertEqual(safe.parent, out_dir.resolve())


if __name__ == "__main__":
    unittest.main()

#!/usr/bin/env python3
"""Tests for eval/search/prepare_arxiv_corpus.py (§9.5, §9.6)."""

import json
import pathlib
import subprocess
import tempfile
import unittest

from eval.search import prepare_arxiv_corpus as prep


SAMPLE_ARXIV_ATOM = b"""<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>http://arxiv.org/abs/2106.09685v2</id>
    <published>2021-06-17T18:00:00Z</published>
    <title>LoRA: Low-Rank Adaptation of Large Language Models (ICLR)</title>
    <summary>Fine-tuning large models is expensive: "full" updates require -O(N) memory. We inject trainable rank-decomposition matrices into Transformer layers for efficient adaptation.</summary>
    <author><name>Edward J. Hu</name></author>
  </entry>
</feed>
"""


class TestPrepareArxivCorpus(unittest.TestCase):
    def test_sanitize_query_text_removes_parser_operators(self) -> None:
        raw = 'LoRA: Low-Rank Adaptation (ICLR) "quoted" -excluded OR test'
        got = prep.sanitize_query_text(raw)
        for bad in (":", "(", ")", '"', " -", " OR "):
            self.assertNotIn(bad, f" {got} ")
        self.assertIn("LoRA", got)
        self.assertIn("or", got.split())

    def test_arxiv_atom_parses_and_passes_eval_search(self) -> None:
        papers = prep.parse_arxiv_atom(SAMPLE_ARXIV_ATOM)
        self.assertEqual(len(papers), 1)
        ds = prep.build_arxiv_dataset(papers)
        self.assertEqual(len(ds["queries"]), 1)

        repo_root = pathlib.Path(__file__).resolve().parents[2]
        with tempfile.TemporaryDirectory() as td:
            ds_path = pathlib.Path(td) / "arxiv.json"
            ds_path.write_text(json.dumps(ds), encoding="utf-8")
            proc = subprocess.run(
                ["go", "run", "./eval/search", "-mode=quality", "-dataset", str(ds_path), "-json"],
                cwd=repo_root,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, msg=f"stderr={proc.stderr}\nstdout={proc.stdout}")
            rep = json.loads(proc.stdout)
            self.assertGreaterEqual(len(rep["quality"]["modes"]), 4)

    def test_load_litsearch_splits_upstream_schema(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            td_path = pathlib.Path(td)
            queries_jsonl = td_path / "queries.jsonl"
            corpus_jsonl = td_path / "corpus_clean.jsonl"

            queries_jsonl.write_text(
                json.dumps(
                    {
                        "query_set": "inline",
                        "query": "Which method reduces KV-cache memory: (H2O) OR alternatives?",
                        "specificity": 1,
                        "quality": 1,
                        "corpusids": [260112, 999999],
                    }
                )
                + "\n",
                encoding="utf-8",
            )
            corpus_jsonl.write_text(
                "\n".join(
                    [
                        json.dumps(
                            {
                                "corpusid": 260112,
                                "title": "H2O: Heavy-Hitter Oracle",
                                "abstract": "Heavy-hitter eviction reduces KV-cache memory.",
                                "full_paper": "Section 1. Heavy-hitter eviction keeps important KV-cache tokens in memory.",
                            }
                        ),
                        json.dumps(
                            {
                                "corpusid": 111111,
                                "title": "Unreferenced Background Paper",
                                "abstract": "Background topic.",
                                "full_paper": "Background paper full text.",
                            }
                        ),
                    ]
                )
                + "\n",
                encoding="utf-8",
            )

            ds = prep.load_litsearch_splits(queries_jsonl, corpus_jsonl, limit=2)
            self.assertEqual(len(ds["papers"]), 2)
            self.assertEqual(len(ds["queries"]), 1)
            self.assertEqual(ds["queries"][0]["relevant_papers"], ["260112"])
            self.assertNotIn(":", ds["queries"][0]["query"])
            self.assertNotIn("(", ds["queries"][0]["query"])


if __name__ == "__main__":
    unittest.main()

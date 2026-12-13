# bilingual_arxiv

Real arXiv papers (`manifest.json`; the parsed texts in `papers/` are local-only, see below), 141 labelled queries (`queries.json`), and distractor metadata (`distractors.json`) for the search eval (`eval/search`).

## queries_heldout.json

121 held-out Chinese and Japanese queries (61 zh, 60 ja) with gold paper ids from `manifest.json`, written to check that the `+lc2` language-centering offsets are not tuned to `queries.json`.

Provenance: written by Claude Sonnet 5.5 from the paper titles and abstracts in `manifest.json`, without reading the zh/ja items of `queries.json`. Categories: `keyword` (2-4 terms), `question`, `native_term` (technical term in native script) and `mixed_script` (Latin technical term inside CJK text). Languages: `zh`/`ja` are queries about English papers, `zh-native`/`ja-native` about the Chinese or Japanese papers. Several queries paraphrase instead of translating the title words, but the author saw the English titles, so some overlap is unavoidable. `gen_queries_heldout.py` regenerates the JSON.

Run it by pointing `-dataset` at a directory whose `queries.json` is this file (the loader reads `queries.json`, with `manifest.json` and `papers/` next to it).

## queries_single_term.json

117 single-term queries (39 terms x ja / zh / en, `s-<lang>-<n>`), written to measure short bare-term queries ("強化学習", "扩散模型", "reinforcement learning"). Gold for a term is every paper in the manifest and the distractor list whose title matches the English term (regexes in `gen_queries_single_term.py`, which regenerates the JSON), so gold is incomplete and R@10 is a lower bound: also use hit@10 and precision@10 from the per-query `top10` that `evalsearch -json-out` records. The ja/zh terms were chosen for common arXiv usage; the glossary used by the search rewrite (`internal/domain/search/cjkterms.tsv`) was written after this term list and covers all 39, so results on this set are an upper bound for in-glossary terms.

## Local-only paper texts

`papers/*.json` (parsed full text of the manifest papers) is gitignored: the papers are third-party works under the arXiv non-exclusive licence and are not redistributed. Tests that need it (`eval/search`, `eval/extract` bilingual tests) skip when it is absent. To rebuild: `python3 fetch_pdfs.py` downloads the PDFs listed in `manifest.json` into the PDF cache directory below, then `go run ./parse_pdfs.go` (from this directory) parses them into `papers/`. `eval/extract/testdata/papers_real*` (the 20-paper extraction dataset) is local-only for the same reason; its `paper_file` chunks are produced by the same parser from the arXiv ids listed in `papers_real.json`.

## Eval asset locations

The PDFs and offline models are large and never committed. They default to a per-user cache directory (resolved by `internal/app/eval/evalpaths`; `fetch_pdfs.py` mirrors the same rules):

| Asset | Env override | Default |
|---|---|---|
| PDF corpus (`<arxiv_id>.pdf`) | `ARMARI_EVAL_PDFS` | `<os.UserCacheDir()>/armari-eval/pdfs-1k` |
| Offline model vault (`cache/<org>--<name>/`) | `ARMARI_EVAL_MODELS` | `<os.UserCacheDir()>/armari-eval/models` |

On macOS `<os.UserCacheDir()>` is `~/Library/Caches`. `evalsearch -vault-root` (or `ARMARI_MODELS_DIR`) still wins over `ARMARI_EVAL_MODELS`. Tests that need the potion model (`internal/app/wire` `TestBuiltinModelImportedOfflineStartsEmbeddings`) skip with a message when it is absent.

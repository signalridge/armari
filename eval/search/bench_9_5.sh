#!/usr/bin/env bash
# Reproducible §9.5 retrieval quality + §9.6 10k-paper benchmark runner.
# Usage:
#   eval/search/bench_9_5.sh [--dataset path.json] [--with-perf] [--ollama-url http://127.0.0.1:11434] [--out-dir build/eval-search]
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT_DIR"

export CGO_ENABLED=0

DATASET="eval/search/testdata/litsearch_arxiv_subset.json"
WITH_PERF=0
OLLAMA_URL=""
OLLAMA_MODEL="qwen3-embedding:0.6b"
OUT_DIR="build/eval-search"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --dataset)
      DATASET="$2"; shift 2 ;;
    --with-perf)
      WITH_PERF=1; shift ;;
    --ollama-url)
      OLLAMA_URL="$2"; shift 2 ;;
    --ollama-model)
      OLLAMA_MODEL="$2"; shift 2 ;;
    --out-dir)
      OUT_DIR="$2"; shift 2 ;;
    -h|--help)
      sed -n '2,4p' "$0"; exit 0 ;;
    *)
      echo "unknown flag: $1" >&2; exit 2 ;;
  esac
done

mkdir -p "$OUT_DIR"

echo "=== 1. §9.5 Retrieval Quality (Bundled / External Dataset: $DATASET) ==="
quality_args=(-mode=quality -dataset "$DATASET" -json-out "$OUT_DIR/quality-dataset.json")
if [ -n "$OLLAMA_URL" ]; then
  quality_args+=(-ollama-url "$OLLAMA_URL" -ollama-model "$OLLAMA_MODEL")
fi
go run ./eval/search "${quality_args[@]}"

echo
echo "=== 2. §9.5 Retrieval Quality (Synthetic Multi-Category Corpus w/ CJK) ==="
go run ./eval/search -mode=quality -papers=500 -fulltext=300 -chunks-per-paper=12 -json-out "$OUT_DIR/quality-synthetic.json"

if [ "$WITH_PERF" = "1" ] || [ -n "$OLLAMA_URL" ]; then
  echo
  if [ "$WITH_PERF" = "1" ]; then
    echo "=== 3. §9.6 10k-Paper / 400k-Chunk Scale Latency Benchmark ==="
    perf_args=(-mode=perf -papers=10000 -fulltext=5000 -chunks-per-paper=80 -iters=40 -json-out "$OUT_DIR/perf-10k.json")
  else
    echo "=== 3. §9.6 End-to-End Ollama Latency Benchmark (500-paper sample) ==="
    perf_args=(-mode=perf -papers=500 -fulltext=300 -chunks-per-paper=12 -iters=20 -json-out "$OUT_DIR/perf-ollama.json")
  fi
  if [ -n "$OLLAMA_URL" ]; then
    perf_args+=(-ollama-url "$OLLAMA_URL" -ollama-model "$OLLAMA_MODEL")
  fi
  go run ./eval/search "${perf_args[@]}"
fi

echo
echo "Reports written to $OUT_DIR/"

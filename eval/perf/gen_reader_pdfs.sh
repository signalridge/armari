#!/usr/bin/env bash
# Generate §7.1 reader test PDFs (50 MB / 300-page text and 500 MB / 3,000-page)
# into a temporary directory outside the repository.
set -euo pipefail

OUT_DIR="${1:-/tmp/armari-reader-check}"
mkdir -p "$OUT_DIR"

CGO_ENABLED=0 go run ./eval/perf/genpdf -out "$OUT_DIR/test-50mb-300p.pdf" -pages 300 -mb 50
CGO_ENABLED=0 go run ./eval/perf/genpdf -out "$OUT_DIR/test-500mb-3000p.pdf" -pages 3000 -mb 500

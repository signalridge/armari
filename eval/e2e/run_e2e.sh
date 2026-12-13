#!/usr/bin/env bash
# Reproducible E2E verification driver for the packaged armari desktop app.
# Must be run on macOS with Accessibility permission granted to the terminal.
# Strictly follows AGENTS.md desktop testing rules:
#   - Every `scripts/desktop-test.sh run` only performs short UI actions/screenshots.
#   - Waiting for jobs, reading RSS (`ps -o rss= -p`), DB checks, and MCP run outside `run`.
#
# Usage:
#   eval/e2e/run_e2e.sh [--out-dir <dir>]
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT_DIR"

OUT_DIR="${TMPDIR:-/tmp}/armari-e2e-out"
if [ "${1:-}" = "--out-dir" ] && [ -n "${2:-}" ]; then
  OUT_DIR="$2"
fi
mkdir -p "$OUT_DIR"

APP_BIN="build/darwin-arm64/armari.app/Contents/MacOS/armari"
if [ ! -x "$APP_BIN" ]; then
  echo "Building packaged app via make build..."
  make build
fi

AXCTL="/tmp/armari-e2e-axctl"
swiftc -O eval/e2e/axctl.swift -o "$AXCTL"
"$AXCTL" check-trust

RUN_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/armari-e2e.XXXX")"
DATA_DIR="$RUN_ROOT/data"
LIB_DIR="$RUN_ROOT/lib"
BACKUP_DIR="$RUN_ROOT/backup"
RESTORE_DATA="$RUN_ROOT/restored-data"
RESTORE_LIB="$RUN_ROOT/restored-lib"
BAD_DIR="$RUN_ROOT/badfiles"
mkdir -p "$DATA_DIR" "$LIB_DIR" "$BACKUP_DIR" "$RESTORE_DATA" "$RESTORE_LIB" "$BAD_DIR"
printf 'hello plain text\n' >"$BAD_DIR/not_a_pdf.txt"
printf '<html><body>not a pdf</body></html>\n' >"$BAD_DIR/fake_html.pdf"

cleanup() {
  scripts/desktop-test.sh stop >/dev/null 2>&1 || true
  rm -rf "$RUN_ROOT"
}
trap cleanup EXIT

read_rss() {
  local pid
  pid="$(cat "${TMPDIR:-/tmp}/armari-desktop-test/app.pid" 2>/dev/null || true)"
  if [ -n "$pid" ]; then
    local kb
    kb="$(ps -o rss= -p "$pid" 2>/dev/null | tr -d ' ')"
    echo "pid=$pid rss_kb=${kb:-0}"
  fi
}

wait_jobs_idle() {
  for _ in $(seq 1 40); do
    local active
    active="$(sqlite3 "$DATA_DIR/armari.db" "SELECT count(*) FROM river_job WHERE state IN ('available','pending','running','retryable');" 2>/dev/null || echo 1)"
    [ "$active" = "0" ] && return 0
    sleep 0.25
  done
}

echo "=== 1. Cold start ==="
printf '[ui]\nlanguage = "en"\n' >"$DATA_DIR/config.toml"
printf '[ui]\nlanguage = "en"\n' >"$RESTORE_DATA/config.toml"
launch_info="$(ARMARI_DATA_DIR="$DATA_DIR" ARMARI_LIBRARY_DIR="$LIB_DIR" ARMARI_CONFIG="$DATA_DIR/config.toml" scripts/desktop-test.sh launch)"
echo "$launch_info"
scripts/desktop-test.sh run -- "$AXCTL" wait-interactive --timeout 15
sleep 0.6
echo "empty $(read_rss)"
scripts/desktop-test.sh run -- "$AXCTL" screenshot "$OUT_DIR/e2e-01-empty.png"
if scripts/desktop-test.sh run -- "$AXCTL" find-text "Continue to armari" >/dev/null 2>&1; then
  scripts/desktop-test.sh run -- "$AXCTL" press --role AXButton --match "Continue to armari"
  sleep 0.3
fi

echo "=== 2. Import via dialog & folder menu dedup ==="
PDF_PATH="$ROOT_DIR/testdata/pdf/sample_paper.pdf"
PDF_DIR="$ROOT_DIR/testdata/pdf"
scripts/desktop-test.sh run -- bash -c "
  $AXCTL press --role AXButton --match 'Import' --exact
  sleep 0.25
  $AXCTL press --role AXButton --match 'Choose PDF / Bib Files'
"
sleep 0.6
scripts/desktop-test.sh run -- bash -c "
  $AXCTL key g --cmd --shift
  sleep 0.4
  $AXCTL paste '$PDF_PATH'
  sleep 0.4
  $AXCTL key return
  sleep 0.4
  $AXCTL key return
"
sleep 1.0
scripts/desktop-test.sh run -- "$AXCTL" screenshot "$OUT_DIR/e2e-02-imported.png"
scripts/desktop-test.sh run -- "$AXCTL" press --role AXButton --match "item(s)"
wait_jobs_idle
echo "post-import $(read_rss)"
scripts/desktop-test.sh run -- "$AXCTL" screenshot "$OUT_DIR/e2e-03-library.png"
scripts/desktop-test.sh run -- "$AXCTL" press --role AXButton --match "Idle"
sleep 0.3
scripts/desktop-test.sh run -- "$AXCTL" screenshot "$OUT_DIR/e2e-03-jobs.png"
scripts/desktop-test.sh run -- bash -c "
  $AXCTL press --role AXButton --match 'Back to Library'
  sleep 0.25
  $AXCTL menu 'File' 'Import Folder'
"
sleep 0.6
scripts/desktop-test.sh run -- bash -c "
  $AXCTL key g --cmd --shift
  sleep 0.4
  $AXCTL paste '$PDF_DIR'
  sleep 0.4
  $AXCTL key return
  sleep 0.4
  $AXCTL key return
"
sleep 1.0
scripts/desktop-test.sh run -- "$AXCTL" press --role AXButton --match "item(s)"
wait_jobs_idle
scripts/desktop-test.sh run -- "$AXCTL" screenshot "$OUT_DIR/e2e-02-dedup.png"
sqlite3 "$DATA_DIR/armari.db" "SELECT count(*) AS active_papers FROM papers WHERE deleted_at IS NULL;"
# Duplicate-import feedback may keep the import dialog open; close it before searching.
scripts/desktop-test.sh run -- "$AXCTL" key escape
sleep 0.4

echo "=== 3. Search & jump to page 2 ==="
scripts/desktop-test.sh run -- bash -c "
  $AXCTL press --role AXButton --match 'Search library'
  sleep 0.25
  $AXCTL set-value --role AXTextField --match '' --value 'Page two body text'
  sleep 0.2
  $AXCTL key return --shift
"
sleep 0.5
scripts/desktop-test.sh run -- "$AXCTL" screenshot "$OUT_DIR/e2e-04-search-paper.png"
scripts/desktop-test.sh run -- "$AXCTL" press --match "By Passage"
sleep 0.5
scripts/desktop-test.sh run -- "$AXCTL" screenshot "$OUT_DIR/e2e-04-search-passage.png"
scripts/desktop-test.sh run -- "$AXCTL" click 400 190 --double
sleep 1.2
scripts/desktop-test.sh run -- "$AXCTL" screenshot "$OUT_DIR/e2e-04-search-jump.png"

echo "=== 4. Reader highlight & note ==="
# Derive click points from the on-screen frame of the page-2 text line, so
# layout changes (sidebar, toolbar) do not break the step.
line="$(scripts/desktop-test.sh run -- "$AXCTL" find-text "Page two body text with reference" | grep AXStaticText | grep -m1 -o 'frame=([0-9.,-]*)')"
read -r LX LY LW LH <<<"$(echo "$line" | tr -d 'frame=()' | tr ',' ' ')"
echo "page-2 line frame: $LX $LY $LW $LH"
NOTE_X=$(( LX + LW / 2 )); NOTE_Y=$(( LY + LH + 90 ))
HL_Y=$(( LY + LH / 2 )); HL_X1=$(( LX + 2 )); HL_X2=$(( LX + LW * 2 / 5 ))
# Clear the search-jump selection first: a live text selection turns a note
# click into a text note instead of a pin.
scripts/desktop-test.sh run -- bash -c "
  $AXCTL press --role AXCheckBox --match 'Select'
  sleep 0.2
  $AXCTL click $NOTE_X $NOTE_Y
  sleep 0.2
  $AXCTL press --role AXCheckBox --match 'Note'
  sleep 0.2
  $AXCTL click $NOTE_X $NOTE_Y
"
sleep 0.4
scripts/desktop-test.sh run -- "$AXCTL" screenshot "$OUT_DIR/e2e-05-note-click.png"
scripts/desktop-test.sh run -- bash -c "
  $AXCTL set-value --role AXTextArea --match '' --value 'E2E test note on page 2'
  sleep 0.2
  $AXCTL press --role AXButton --match 'Save'
"
sleep 0.3
scripts/desktop-test.sh run -- bash -c "
  $AXCTL press --role AXCheckBox --match 'Highlight'
  sleep 0.2
  $AXCTL drag $HL_X1 $HL_Y $HL_X2 $HL_Y
"
sleep 0.4
scripts/desktop-test.sh run -- "$AXCTL" press --role AXRadioButton --match "Annotations"
sleep 0.3
scripts/desktop-test.sh run -- "$AXCTL" screenshot "$OUT_DIR/e2e-05-reader-annotations.png"

echo "=== 5. Restart persistence ==="
scripts/desktop-test.sh stop
ARMARI_DATA_DIR="$DATA_DIR" ARMARI_LIBRARY_DIR="$LIB_DIR" ARMARI_CONFIG="$DATA_DIR/config.toml" scripts/desktop-test.sh launch
scripts/desktop-test.sh run -- "$AXCTL" wait-interactive --timeout 15
echo "restarted $(read_rss)"
scripts/desktop-test.sh run -- bash -c "
  $AXCTL press --match 'Efficient Pure-Go Extraction'
  sleep 0.25
  $AXCTL press --role AXButton --match 'Read'
  sleep 0.5
  $AXCTL press --role AXRadioButton --match 'Annotations'
"
sleep 0.3
scripts/desktop-test.sh run -- "$AXCTL" screenshot "$OUT_DIR/e2e-06-restarted.png"

echo "=== 6. MCP stdio & deep link ==="
python3 eval/e2e/mcp_check.py --bin "$APP_BIN" --data "$DATA_DIR" --library-dir "$LIB_DIR" --query "Page two body text" | tee "$RUN_ROOT/mcp.json"
ATT_ID="$(sqlite3 "$DATA_DIR/armari.db" "SELECT id FROM attachments LIMIT 1;")"
SHA="$(sqlite3 "$DATA_DIR/armari.db" "SELECT sha256 FROM attachments LIMIT 1;")"
ARMARI_DATA_DIR="$DATA_DIR" ARMARI_LIBRARY_DIR="$LIB_DIR" ARMARI_CONFIG="$DATA_DIR/config.toml" ARMARI_SECRET_STORE=memory \
  "$APP_BIN" "armari://open?attachment_id=${ATT_ID}&page=1&quote=Page+two+body+text&sha256=${SHA}"
sleep 1.5
scripts/desktop-test.sh run -- "$AXCTL" screenshot "$OUT_DIR/e2e-08-deeplink.png"

echo "=== 7. CLI backup & restore verification ==="
scripts/desktop-test.sh stop
"$APP_BIN" backup --data "$DATA_DIR" --library-dir "$LIB_DIR" "$BACKUP_DIR"
"$APP_BIN" restore --data "$RUN_ROOT/restore-host" --library-dir "$RESTORE_LIB" "$BACKUP_DIR" "$RESTORE_DATA"
sqlite3 "$RESTORE_DATA/armari.db" "SELECT count(*) AS restored_papers FROM papers WHERE deleted_at IS NULL; SELECT count(*) AS restored_annotations FROM annotations; SELECT count(*) AS restored_chunks FROM chunks;"

# e2e issue 2: opening the restored library must rebuild the index at once,
# not on the scheduler's next period.
ARMARI_DATA_DIR="$RESTORE_DATA" ARMARI_LIBRARY_DIR="$RESTORE_LIB" ARMARI_CONFIG="$RESTORE_DATA/config.toml" scripts/desktop-test.sh launch
chunks=0
for _ in $(seq 1 30); do
  chunks="$(sqlite3 "$RESTORE_DATA/armari.db" "SELECT count(*) FROM chunks;" 2>/dev/null || echo 0)"
  [ "$chunks" -gt 0 ] && break
  sleep 1
done
echo "restored_chunks_after_launch=$chunks"
scripts/desktop-test.sh run -- bash -c "
  $AXCTL press --role AXButton --match 'Search library'
  sleep 0.25
  $AXCTL set-value --role AXTextField --match '' --value 'Page two body text'
  sleep 0.2
  $AXCTL key return --shift
"
sleep 0.8
scripts/desktop-test.sh run -- "$AXCTL" screenshot "$OUT_DIR/e2e-07-restored-search.png"
scripts/desktop-test.sh stop
[ "$chunks" -gt 0 ] || { echo "FAIL: restored library has no chunks 30s after launch" >&2; exit 1; }

echo "E2E run finished; artifacts in $OUT_DIR"

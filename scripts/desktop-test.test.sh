#!/usr/bin/env bash
# Stub-based test of `desktop-test.sh launch` fail-fast behaviour. It never starts
# the real app: ARMARI_TEST_INSTANCE_PATTERN points the instance guard at stubs
# and a fake `aerospace` on PATH reports (or hides) windows.
set -u
here="$(cd "$(dirname "$0")" && pwd)"
work="$(mktemp -d)"
trap 'for f in "$work"/state/armari-desktop-test/*.pid; do [ -f "$f" ] && kill "$(cat "$f")" 2>/dev/null; done; rm -rf "$work"' EXIT
mkdir -p "$work/bin" "$work/state"
fail=0
check() { if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1 (got '$2', want '$3')"; fail=1; fi; }

cat >"$work/bin/aerospace" <<'S'
#!/usr/bin/env bash
case "$1" in
  list-workspaces) echo W ;;
  list-windows)
    echo "list-windows parker=$([ -f "$TMPDIR/armari-desktop-test/parker.pid" ] && echo yes || echo no)" >>"$TMPDIR/aerospace.log"
    [ -n "${FAKE_WINDOWS:-}" ] && echo 101
    # Windows that only appear once the launched app has a pid file.
    [ -n "${FAKE_WINDOWS_AFTER_LAUNCH:-}" ] && [ -f "$TMPDIR/armari-desktop-test/app.pid" ] && echo 101 ;;
  move-node-to-workspace) echo "move $*" >>"$TMPDIR/aerospace.log" ;;
esac
exit 0
S
chmod +x "$work/bin/aerospace"
printf '#!/bin/sh\nexit 0\n' >"$work/stub-exit"
printf '#!/bin/sh\nexec sleep 30\n' >"$work/stub-sleep"
chmod +x "$work/stub-exit" "$work/stub-sleep"

run_launch() { # stub, extra env...
  local stub="$1"; shift
  env PATH="$work/bin:$PATH" TMPDIR="$work/state" ARMARI_TEST_INSTANCE_PATTERN="$work/never-matches-$$" \
    ARMARI_TEST_DAEMON_PATTERN="${DAEMON_PATTERN:-$work/never-daemon-$$}" \
    ARMARI_TEST_WIZARD=1 ARMARI_SECRET_STORE=memory "$@" "$here/desktop-test.sh" launch "$stub" >"$work/out" 2>&1
}

# 1. the app exits at startup (lock held): non-zero, clear message
run_launch "$work/stub-exit"; check "exits at startup -> exit 1" "$?" 1
grep -q "single-instance lock" "$work/out"; check "exits at startup -> message" "$?" 0
[ -z "$(ls -d "$work"/state/armari-desktop-test/data.* "$work"/state/armari-desktop-test/lib.* 2>/dev/null)" ]; check "exits at startup -> temp dirs removed" "$?" 0

# 2. app stays alive but never opens a window: fails after the timeout, kills only its own child
start=$SECONDS
run_launch "$work/stub-sleep" ARMARI_TEST_LAUNCH_TIMEOUT=3; check "no window -> exit 1" "$?" 1
elapsed=$((SECONDS - start))
[ "$elapsed" -lt 15 ]; check "no window -> returned within 15s (took ${elapsed}s)" "$?" 0
grep -q "did not open a window within 3s" "$work/out"; check "no window -> message" "$?" 0
grep -q "parker=yes" "$work/state/aerospace.log"; check "no window -> window parking already running during the wait" "$?" 0
[ -z "$(ls -d "$work"/state/armari-desktop-test/data.* "$work"/state/armari-desktop-test/lib.* 2>/dev/null)" ]; check "no window -> temp dirs removed" "$?" 0
[ ! -f "$work/state/armari-desktop-test/app.pid" ]; check "no window -> pid file removed" "$?" 0

# 3. a window of the bundle already exists (another instance): refuse without launching
run_launch "$work/stub-sleep" FAKE_WINDOWS=1; check "foreign window -> exit 1" "$?" 1
grep -q "not stopping it" "$work/out"; check "foreign window -> message" "$?" 0
[ -z "$(ls -d "$work"/state/armari-desktop-test/data.* "$work"/state/armari-desktop-test/lib.* 2>/dev/null)" ]; check "foreign window -> no temp dirs created" "$?" 0

# 4. a successful launch parks the app's window on the test workspace
: >"$work/state/aerospace.log"
run_launch "$work/stub-sleep" FAKE_WINDOWS_AFTER_LAUNCH=1; check "window appears -> launch succeeds" "$?" 0
grep -q "move move-node-to-workspace --window-id 101 " "$work/state/aerospace.log"; check "window appears -> window parked on the test workspace" "$?" 0
if [ -f "$work/state/armari-desktop-test/app.pid" ]; then kill "$(cat "$work/state/armari-desktop-test/app.pid")" 2>/dev/null; fi

# 5. a headless `serve --auto` daemon: foreign one is refused, one on our data dir is stopped
rm -f "$work/state/armari-desktop-test/app.pid"
dd="$work/daemon-data"; mkdir -p "$dd" "${dd}2" "$dd/sub"
DAEMON_PATTERN="armari-stub-daemon-$$ serve --auto"
# 5a. daemons on a prefix/sibling/sub path, or a missing or short data dir, are never stopped
for other in "${dd}2" "$dd/sub"; do
  ( exec -a "armari-stub-daemon-$$ serve --auto --data $other" sleep 30 ) </dev/null >/dev/null 2>&1 &
  dpid=$!
  sleep 0.5
  name="$(basename "$other")"
  run_launch "$work/stub-sleep" ARMARI_DATA_DIR="$dd"; check "daemon on $name -> refused" "$?" 1
  kill -0 "$dpid" 2>/dev/null; check "daemon on $name -> left running" "$?" 0
  kill "$dpid" 2>/dev/null
done
( exec -a "armari-stub-daemon-$$ serve --auto --data /x" sleep 30 ) </dev/null >/dev/null 2>&1 &
dpid=$!
sleep 0.5
for short in data /x "$work/missing"; do
  run_launch "$work/stub-sleep" ARMARI_DATA_DIR="$short"; check "short/missing dir '$short' -> refused" "$?" 1
  kill -0 "$dpid" 2>/dev/null; check "short/missing dir '$short' -> daemon left running" "$?" 0
done
kill "$dpid" 2>/dev/null
# 5b. a daemon spawned with exactly our data dir is stopped
( exec -a "armari-stub-daemon-$$ serve --auto --data $dd" sleep 30 ) </dev/null >/dev/null 2>&1 &
dpid=$!
sleep 0.5
run_launch "$work/stub-sleep" ARMARI_DATA_DIR="$dd" FAKE_WINDOWS_AFTER_LAUNCH=1; check "own-dir daemon -> launch succeeds" "$?" 0
grep -q "stopping headless" "$work/out"; check "own-dir daemon -> stop message" "$?" 0
kill -0 "$dpid" 2>/dev/null; check "own-dir daemon -> stopped" "$?" 1
[ -f "$work/state/armari-desktop-test/app.pid" ] && kill "$(cat "$work/state/armari-desktop-test/app.pid")" 2>/dev/null
rm -f "$work/state/armari-desktop-test/app.pid"
DAEMON_PATTERN=""

# 5c. a fresh launch seeds the test library through `library init` so the app opens on a library;
# ARMARI_TEST_WIZARD=1 leaves the wizard to the test
printf '#!/bin/sh\necho "$@" >>"$TMPDIR/seed-args.log"\n[ "$1" = library ] && exit 0\nexec sleep 30\n' >"$work/stub-seed"
chmod +x "$work/stub-seed"
rm -f "$work/state/seed-args.log"
run_launch "$work/stub-seed" ARMARI_TEST_WIZARD=0 FAKE_WINDOWS_AFTER_LAUNCH=1; check "seeding launch succeeds" "$?" 0
grep -qx "library init" "$work/state/seed-args.log"; check "default launch runs 'library init'" "$?" 0
[ -f "$work/state/armari-desktop-test/app.pid" ] && kill "$(cat "$work/state/armari-desktop-test/app.pid")" 2>/dev/null
rm -f "$work/state/armari-desktop-test/app.pid" "$work/state/seed-args.log"
run_launch "$work/stub-seed" FAKE_WINDOWS_AFTER_LAUNCH=1; check "wizard launch succeeds" "$?" 0
[ ! -s "$work/state/seed-args.log" ] || ! grep -qx "library init" "$work/state/seed-args.log"; check "ARMARI_TEST_WIZARD=1 does not seed" "$?" 0
[ -f "$work/state/armari-desktop-test/app.pid" ] && kill "$(cat "$work/state/armari-desktop-test/app.pid")" 2>/dev/null
rm -f "$work/state/armari-desktop-test/app.pid"
printf '#!/bin/sh\n[ "$1" = library ] && { echo boom >&2; exit 3; }\nexec sleep 30\n' >"$work/stub-seedfail"
chmod +x "$work/stub-seedfail"
run_launch "$work/stub-seedfail" ARMARI_TEST_WIZARD=0; check "failed seeding aborts the launch" "$?" 1

# 6. park pause/resume toggles the parker marker
TMPDIR="$work/state" "$here/desktop-test.sh" park pause; [ -f "$work/state/armari-desktop-test/park.paused" ]; check "park pause -> marker" "$?" 0
TMPDIR="$work/state" "$here/desktop-test.sh" park resume; [ ! -f "$work/state/armari-desktop-test/park.paused" ]; check "park resume -> marker removed" "$?" 0
TMPDIR="$work/state" "$here/desktop-test.sh" park bogus >/dev/null 2>&1; check "park bogus -> usage error" "$?" 2

exit "$fail"

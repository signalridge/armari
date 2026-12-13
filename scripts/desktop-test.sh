#!/usr/bin/env bash
# Run desktop (computer-use / screenshot) tests of the packaged app on a
# dedicated AeroSpace workspace so test windows never land on, or tile into,
# your own workspaces. Without AeroSpace it just runs the command.
#
#   scripts/desktop-test.sh launch [app-binary]  start the app with temp data dirs; windows go to the test workspace
#   scripts/desktop-test.sh run -- <cmd...>      show the test workspace, run cmd, then switch back
#   scripts/desktop-test.sh size <W>x<H>|tiled   float and resize test window(s), or return them to tiling
#   scripts/desktop-test.sh park pause|resume    pause/resume window parking (pause it for idle-CPU or perf measurements)
#   scripts/desktop-test.sh stop                 quit the app started by launch and switch back
#
# Env: ARMARI_TEST_WORKSPACE (default T), ARMARI_DATA_DIR / ARMARI_LIBRARY_DIR
# (default: fresh temp dirs, printed on launch), ARMARI_TEST_LAUNCH_TIMEOUT
# (seconds `launch` waits for the app to come up before failing, default 60).
# A fresh data dir shows the first-run wizard, so `launch` first runs
# `armari library init` on the test dirs and the app opens straight on a library.
# ARMARI_TEST_WIZARD=1 skips that and leaves the wizard to the test.
# `launch` never stops another instance: it exits non-zero instead.
# Idle-CPU and perf measurements must run after `park pause`: the parking loop's
# aerospace polling makes the app serve accessibility queries (about +0.5 % CPU).
# ARMARI_TEST_PARK_IDLE_INTERVAL (default 1.5 s) is the parking poll period after
# the first 15 s and outside `run`.
set -euo pipefail

WS="${ARMARI_TEST_WORKSPACE:-T}"
BUNDLE_ID="com.signalridge.armari"
# pgrep -f pattern identifying app instances (overridable so the test stubs never touch a real app).
INSTANCE_PATTERN="${ARMARI_TEST_INSTANCE_PATTERN:-armari.app/Contents/MacOS/armari}"
# pgrep -f pattern for the headless daemon the CLI auto-starts (`armari serve --auto`).
DAEMON_PATTERN="${ARMARI_TEST_DAEMON_PATTERN:-armari.* serve --auto}"
STATE_DIR="${TMPDIR:-/tmp}/armari-desktop-test"
mkdir -p "$STATE_DIR"
have_aerospace() { command -v aerospace >/dev/null 2>&1; }

# Remember the developer's workspace; while no `run` is active, pull focus back
# from the test workspace when the app activates itself (AeroSpace follows focus).
# A run is active only while the process that wrote run.active is alive; a
# run killed with SIGKILL leaves the file behind without holding focus rights.
run_active() {
  local p
  p="$(cat "$STATE_DIR/run.active" 2>/dev/null)" || return 1
  [ -n "$p" ] && kill -0 "$p" 2>/dev/null
}

guard_focus() {
  have_aerospace || return 0
  local cur
  cur="$(aerospace list-workspaces --focused 2>/dev/null)" || return 0
  if [ "$cur" != "$WS" ]; then
    echo "$cur" >"$STATE_DIR/prev.ws"
  elif ! run_active && [ -s "$STATE_DIR/prev.ws" ]; then
    aerospace workspace "$(cat "$STATE_DIR/prev.ws")" >/dev/null 2>&1 || true
  fi
}

# Move every window of the app to the test workspace without moving focus.
park_windows() {
  have_aerospace || return 0
  local id
  for id in $(aerospace list-windows --monitor all --app-bundle-id "$BUNDLE_ID" --format '%{window-id}' 2>/dev/null); do
    aerospace move-node-to-workspace --window-id "$id" "$WS" >/dev/null 2>&1 || true
  done
}

cmd="${1:-}"; shift || true
case "$cmd" in
  launch)
    bin="${1:-build/darwin-arm64/armari.app/Contents/MacOS/armari}"
    # The app is single-instance: a second launch hands its arguments to the
    # running one and exits, so an old instance would silently take over.
    if pgrep -f "$INSTANCE_PATTERN" >/dev/null; then
      echo "desktop-test: an armari instance is already running (pids: $(pgrep -f "$INSTANCE_PATTERN" | tr '\n' ' ')); run '$0 stop' first" >&2
      exit 1
    fi
    # The CLI auto-starts a headless `serve --auto` daemon when no app runs; it
    # holds the single-instance lock too. One serving this launch's own data dir
    # (caller-supplied ARMARI_DATA_DIR) is ours and is stopped; any other is refused.
    for dpid in $(pgrep -f "$DAEMON_PATTERN" || true); do
      # Match only an exact `--data <dir>` argument (the CLI always spawns the
      # daemon that way); never the environment and never a path prefix.
      dargs=" $(ps -ww -o args= -p "$dpid" 2>/dev/null) "
      ours=0
      if [ -n "${ARMARI_DATA_DIR:-}" ] && want_p="$(cd "$ARMARI_DATA_DIR" 2>/dev/null && pwd -P)" && [ -n "$want_p" ]; then
        case "$dargs" in
          *" --data $ARMARI_DATA_DIR "*|*" --data $want_p "*) ours=1 ;;
        esac
      fi
      if [ "$ours" = 1 ]; then
        echo "desktop-test: stopping headless 'serve --auto' daemon $dpid on $ARMARI_DATA_DIR (auto-started by the CLI)" >&2
        kill "$dpid" 2>/dev/null || true
        for _ in $(seq 1 50); do kill -0 "$dpid" 2>/dev/null || break; sleep 0.2; done
        if kill -0 "$dpid" 2>/dev/null; then
          echo "desktop-test: daemon $dpid did not exit after SIGTERM; not launching" >&2
          exit 1
        fi
      else
        echo "desktop-test: a headless 'armari serve --auto' daemon (pid $dpid, auto-started by the CLI) is running and holds the single-instance lock; not launching and not stopping it" >&2
        exit 1
      fi
    done
    # Any window of the bundle that this script did not launch means another
    # instance holds the single-instance lock (its binary path may differ).
    if have_aerospace && [ -n "$(aerospace list-windows --monitor all --app-bundle-id "$BUNDLE_ID" --format '%{window-id}' 2>/dev/null)" ]; then
      echo "desktop-test: another $BUNDLE_ID instance already has windows open (single-instance lock is held); not launching and not stopping it" >&2
      exit 1
    fi
    # Temp dirs this script creates are removed again when launch fails, so a
    # refused or failed launch leaves nothing behind. Caller-supplied dirs are never touched.
    created_dirs=()
    if [ -z "${ARMARI_DATA_DIR:-}" ]; then
      ARMARI_DATA_DIR="$(mktemp -d "$STATE_DIR/data.XXXX")"; created_dirs+=("$ARMARI_DATA_DIR")
    fi
    if [ -z "${ARMARI_LIBRARY_DIR:-}" ]; then
      ARMARI_LIBRARY_DIR="$(mktemp -d "$STATE_DIR/lib.XXXX")"; created_dirs+=("$ARMARI_LIBRARY_DIR")
    fi
    export ARMARI_DATA_DIR ARMARI_LIBRARY_DIR
    cleanup_created() { local d; for d in ${created_dirs[@]+"${created_dirs[@]}"}; do rm -rf "$d"; done; }
    if [ -z "${ARMARI_CONFIG:-}" ]; then
      export ARMARI_CONFIG="$ARMARI_DATA_DIR/config.toml"
      if [ ! -f "$ARMARI_CONFIG" ]; then
        mkdir -p "$ARMARI_DATA_DIR"
        printf 'config_version = 1\n' >"$ARMARI_CONFIG"
      fi
    fi
    # Keep test instances out of the developer's login keychain: every
    # re-signed build would otherwise queue a keychain password prompt that
    # floats above all workspaces.
    export ARMARI_SECRET_STORE="${ARMARI_SECRET_STORE:-memory}"
    if [ "${ARMARI_TEST_WIZARD:-0}" != 1 ]; then
      # Same path the wizard uses (resident.InitLibrary). An existing library in
      # caller-supplied dirs is fine; anything else is a failed launch.
      if ! "$bin" library init >"$STATE_DIR/seed.log" 2>&1 && ! grep -qi "already" "$STATE_DIR/seed.log"; then
        echo "desktop-test: seeding the test library failed (set ARMARI_TEST_WIZARD=1 to start on the wizard instead); see $STATE_DIR/seed.log" >&2
        cleanup_created; exit 1
      fi
    fi
    start_app() {
      # Own session: wrappers such as BSD timeout signal their whole process group on exit.
      perl -MPOSIX -e 'POSIX::setsid(); exec @ARGV or die "exec: $!"' "$bin" </dev/null >"$STATE_DIR/app.log" 2>&1 &
      echo $! >"$STATE_DIR/app.pid"
    }
    launch_timeout="${ARMARI_TEST_LAUNCH_TIMEOUT:-60}"
    # Right after a previous instance quits, its single-instance lock can
    # linger briefly; the new process then forwards to it and exits. Retry.
    for attempt in 1 2 3; do
      start_app
      sleep 2
      kill -0 "$(cat "$STATE_DIR/app.pid")" 2>/dev/null && break
      [ "$attempt" = 3 ] && { echo "desktop-test: app exited at startup (the single-instance lock may be held by another instance); see $STATE_DIR/app.log" >&2; cleanup_created; exit 1; }
      sleep 1.5
    done
    # Wait for readiness, bounded: the process must stay alive and, where
    # AeroSpace can see windows, open one. A forwarded second instance can
    # linger without ever showing a window; fail instead of waiting forever.
    # Only the process started above is ever killed here.
    launch_deadline=$((SECONDS + launch_timeout))
    launch_fail() {
      echo "desktop-test: $1; see $STATE_DIR/app.log" >&2
      kill "$(cat "$STATE_DIR/app.pid")" 2>/dev/null || true
      kill "$(cat "$STATE_DIR/parker.pid" 2>/dev/null)" 2>/dev/null || true
      rm -f "$STATE_DIR/app.pid" "$STATE_DIR/parker.pid"
      cleanup_created
      exit 1
    }
    # Start parking before the readiness wait so a window that appears early
    # (or a dialog) never lands on the developer's workspace in the meantime.
    rm -f "$STATE_DIR/run.active"
    have_aerospace && aerospace list-workspaces --focused >"$STATE_DIR/prev.ws"
    # Fast polling (0.2 s) for the first 15 s and while a `run` is active; slower
    # otherwise (ARMARI_TEST_PARK_IDLE_INTERVAL, default 1.5 s) because every poll
    # makes the app serve AppKit accessibility queries. `park pause` stops it.
    rm -f "$STATE_DIR/park.paused"
    parker_start=$SECONDS
    ( set +e; while pgrep -f "$INSTANCE_PATTERN" >/dev/null; do
        if [ ! -f "$STATE_DIR/park.paused" ]; then park_windows; guard_focus; fi
        if [ $((SECONDS - parker_start)) -lt 15 ] || run_active; then sleep 0.2; else sleep "${ARMARI_TEST_PARK_IDLE_INTERVAL:-1.5}"; fi
      done ) </dev/null >/dev/null 2>&1 &
    echo $! >"$STATE_DIR/parker.pid"
    while :; do
      kill -0 "$(cat "$STATE_DIR/app.pid")" 2>/dev/null || launch_fail "app exited during startup (the single-instance lock may be held by another instance)"
      have_aerospace || break
      [ -n "$(aerospace list-windows --monitor all --app-bundle-id "$BUNDLE_ID" --format '%{window-id}' 2>/dev/null)" ] && break
      [ "$SECONDS" -ge "$launch_deadline" ] && launch_fail "app did not open a window within ${launch_timeout}s (ARMARI_TEST_LAUNCH_TIMEOUT); another instance may hold the single-instance lock"
      sleep 0.5
    done
    park_windows
    echo "pid=$(cat "$STATE_DIR/app.pid") workspace=$WS data=$ARMARI_DATA_DIR library=$ARMARI_LIBRARY_DIR log=$STATE_DIR/app.log"
    ;;
  run)
    [ "${1:-}" = "--" ] && shift
    if have_aerospace; then
      prev="$(aerospace list-workspaces --focused)"
      [ "$prev" = "$WS" ] && [ -s "$STATE_DIR/prev.ws" ] && prev="$(cat "$STATE_DIR/prev.ws")"
      echo $$ >"$STATE_DIR/run.active"
      trap 'rm -f "$STATE_DIR/run.active"; aerospace workspace "$prev" >/dev/null 2>&1 || true' EXIT
      park_windows
      aerospace workspace "$WS"
    fi
    # A hung command must not hold the developer's screen on the test
    # workspace: cap each run (ARMARI_TEST_RUN_TIMEOUT seconds, default 90).
    rc=0
    timeout -k 5 "${ARMARI_TEST_RUN_TIMEOUT:-90}" "$@" || rc=$?
    if [ "$rc" = 124 ]; then
      echo "desktop-test: run timed out after ${ARMARI_TEST_RUN_TIMEOUT:-90}s; split it into shorter runs" >&2
    fi
    exit "$rc"
    ;;
  park)
    # Pause or resume the window-parking loop. Idle CPU/perf measurements must
    # run with it paused: its aerospace polling alone adds about 0.5 % CPU.
    case "${1:-}" in
      pause) : >"$STATE_DIR/park.paused" ;;
      resume) rm -f "$STATE_DIR/park.paused" ;;
      *) echo "usage: $0 park pause|resume" >&2; exit 2 ;;
    esac
    ;;
  size)
    spec="${1:-}"
    if [ -z "$spec" ]; then
      echo "usage: $0 size <W>x<H>|tiled" >&2
      exit 2
    fi
    park_windows
    if have_aerospace; then
      wids="$(aerospace list-windows --workspace "$WS" --app-bundle-id "$BUNDLE_ID" --format '%{window-id}' 2>/dev/null || true)"
    else
      wids=""
    fi
    if [ "$spec" = "tiled" ]; then
      if have_aerospace; then
        for id in $wids; do
          aerospace layout tiling --window-id "$id" >/dev/null 2>&1 || true
        done
      fi
    elif [[ "$spec" =~ ^([1-9][0-9]*)x([1-9][0-9]*)$ ]]; then
      w="${BASH_REMATCH[1]}"
      h="${BASH_REMATCH[2]}"
      if have_aerospace; then
        for id in $wids; do
          aerospace layout floating --window-id "$id" >/dev/null 2>&1 || true
        done
        sleep 0.2
      fi
      app_pid="$(cat "$STATE_DIR/app.pid" 2>/dev/null || true)"
      osascript - "$BUNDLE_ID" "$app_pid" "$w" "$h" <<'APPLESCRIPT'
on run argv
  set bundleId to item 1 of argv
  set appPidStr to item 2 of argv
  set reqW to (item 3 of argv) as integer
  set reqH to (item 4 of argv) as integer
  set scrRight to 1440
  set scrBottom to 900
  try
    tell application "Finder"
      set b to bounds of window of desktop
      set scrRight to item 3 of b
      set scrBottom to item 4 of b
    end tell
  end try
  set posX to ((scrRight - reqW) div 2)
  if posX < 0 then set posX to 0
  set posY to 38 + ((scrBottom - 38 - reqH) div 2)
  if posY < 38 then set posY to 38
  tell application "System Events"
    if appPidStr is not "" then
      set appPid to appPidStr as integer
      set proc to first process whose unix id is appPid
    else
      set proc to first process whose bundle identifier is bundleId
    end if
    tell window 1 of proc
      set position to {posX, posY}
      set size to {reqW, reqH}
      set actualSize to size
    end tell
  end tell
  return (item 1 of actualSize as text) & "x" & (item 2 of actualSize as text)
end run
APPLESCRIPT
    else
      echo "usage: $0 size <W>x<H>|tiled" >&2
      exit 2
    fi
    ;;
  stop)
    app_pid="$(cat "$STATE_DIR/app.pid" 2>/dev/null || true)"
    if [ -z "$app_pid" ]; then
      echo "desktop-test: no instance launched by this script is recorded; not stopping anything" >&2
    fi
    for f in parker app; do
      [ -f "$STATE_DIR/$f.pid" ] && kill "$(cat "$STATE_DIR/$f.pid")" 2>/dev/null || true
      rm -f "$STATE_DIR/$f.pid"
    done

    # Only the instance this script launched (launch refuses to start over another).
    if [ -n "$app_pid" ]; then
      for _ in $(seq 1 50); do kill -0 "$app_pid" 2>/dev/null || break; sleep 0.2; done
      kill -KILL "$app_pid" 2>/dev/null || true
    fi
    rm -f "$STATE_DIR/run.active"
    if have_aerospace && [ "$(aerospace list-workspaces --focused)" = "$WS" ] && [ -s "$STATE_DIR/prev.ws" ]; then
      aerospace workspace "$(cat "$STATE_DIR/prev.ws")" >/dev/null 2>&1 || true
    fi
    ;;
  *) sed -n '2,12p' "$0"; exit 2 ;;
esac

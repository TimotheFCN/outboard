#!/usr/bin/env bash
# Launch a macOS app, wait for its window, capture that window, check the
# capture isn't blank, quit the app. Only macOS built-ins (osascript JXA,
# screencapture). Run it in the gui lane through outboard; it is not part of
# outboard itself:
#
#   outboard run --lane gui --wait 3m --env APP=target/debug/myapp \
#     --sh -- "$(cat <this skill>/app-shot.sh)"
#
# Env: APP (required): an executable, or a .app bundle. Both run directly,
#        as children of the job, so macOS checks Outboard's permissions
#        (Screen Recording, Accessibility, Local Network) instead of asking for
#        the app's own. Sandboxed bundles, and LAUNCH=open, go through
#        LaunchServices like a user's double-click: the app's own permissions.
#      ARGS: arguments, word-split · OUT=shots/app.png · TIMEOUT=30 (s, for
#      the window) · SETTLE=1 (s after the window appears, for the first
#      frames) · KEEP=0 (1: leave the app running when the job ends)
#      WINDOW=0: an app without a window at launch (menu bar extra, agent):
#      wait SETTLE, check it is still running, print {pid,launch_s} and leave
#      it running for agent-device to open its menu

# Prints one JSON line {pid,window,title,bounds,screenshot,launch_s}. Exit 1
# if the app exits early, shows no window, or every capture is blank.
set -euo pipefail
: "${APP:?set APP}"
OUT=${OUT:-shots/app.png} TIMEOUT=${TIMEOUT:-30} SETTLE=${SETTLE:-1}
mkdir -p "$(dirname "$OUT")"
LOG=${OUT%.png}.log
T0=$(date +%s.%N)
if [ -d "$APP" ]; then
  APP=$(cd "$APP" && pwd -P)
  BIN="$APP/Contents/MacOS/$(/usr/libexec/PlistBuddy -c 'Print :CFBundleExecutable' "$APP/Contents/Info.plist")"
  # Sandboxed apps refuse to run their executable directly.
  codesign -d --entitlements - "$APP" 2>/dev/null | grep -q 'com.apple.security.app-sandbox' && LAUNCH=${LAUNCH:-open}
fi
if [ -d "$APP" ] && [ "${LAUNCH:-exec}" = exec ]; then
  # shellcheck disable=SC2086
  "$BIN" ${ARGS:-} >"$LOG" 2>&1 &
  PID=$!
elif [ -d "$APP" ]; then
  # Through LaunchServices; the pid is the newest process of its binary.
  # shellcheck disable=SC2086
  open -n -a "$APP" --stdout "$PWD/$LOG" --stderr "$PWD/$LOG" ${ARGS:+--args $ARGS}
  PID=
  for _ in $(seq 50); do PID=$(pgrep -n -f "^$BIN" || true); [ -n "$PID" ] && break; sleep 0.1; done
  [ -n "$PID" ] || { echo "$APP did not start" >&2; exit 1; }
else
  [ -x "$APP" ] || { echo "not executable: $APP" >&2; exit 1; }
  # shellcheck disable=SC2086
  "$APP" ${ARGS:-} >"$LOG" 2>&1 &
  PID=$!
fi
if [ "${WINDOW:-1}" = 0 ]; then
  sleep "$SETTLE"
  kill -0 "$PID" 2>/dev/null || { echo "app exited during launch; its output:" >&2; tail -20 "$LOG" >&2; exit 1; }
  jq -nc --argjson pid "$PID" --arg l "$(echo "$(date +%s.%N) - $T0" | bc)" '{pid:$pid, launch_s:($l|tonumber*10|round/10), running:true}'
  exit 0
fi
[ "${KEEP:-0}" = 1 ] || trap 'kill $PID 2>/dev/null; sleep 0.5; kill -9 $PID 2>/dev/null || true' EXIT

# window PID -> "id<TAB>title<TAB>x,y,w,h" of its largest normal-layer window
window() {
  osascript -l JavaScript - "$1" <<'JS'
ObjC.import('CoreGraphics');
function run(argv) {
  const pid = Number(argv[0]);
  const all = ObjC.deepUnwrap(ObjC.castRefToObject(
    $.CGWindowListCopyWindowInfo($.kCGWindowListOptionOnScreenOnly | $.kCGWindowListExcludeDesktopElements, 0)));
  const ws = all.filter(w => w.kCGWindowOwnerPID === pid && w.kCGWindowLayer === 0 && w.kCGWindowBounds.Height > 50)
    .sort((a, b) => b.kCGWindowBounds.Width * b.kCGWindowBounds.Height - a.kCGWindowBounds.Width * a.kCGWindowBounds.Height);
  if (!ws.length) return '';
  const b = ws[0].kCGWindowBounds;
  return [ws[0].kCGWindowNumber, ws[0].kCGWindowName || '', [b.X, b.Y, b.Width, b.Height].join(',')].join('\t');
}
JS
}

# blank PNG -> "blank" or "ok": samples a 24x24 grid; blank means almost all
# black, or (nearly) one flat colour, which is what a capture without a
# rendered frame, a lost Screen Recording grant or a dead display looks like.
blank() {
  osascript -l JavaScript - "$1" <<'JS'
ObjC.import('AppKit');
function run(argv) {
  const rep = $.NSBitmapImageRep.imageRepWithData($.NSData.dataWithContentsOfFile(argv[0]));
  if (!rep || rep.isNil()) return 'blank';
  const w = rep.pixelsWide, h = rep.pixelsHigh, seen = {};
  let dark = 0, n = 0;
  for (let y = 0; y < h; y += Math.max(1, Math.floor(h / 24)))
    for (let x = 0; x < w; x += Math.max(1, Math.floor(w / 24))) {
      const c = rep.colorAtXY(x, y), r = c.redComponent, g = c.greenComponent, b = c.blueComponent;
      seen[[r, g, b].map(v => Math.round(v * 15)).join()] = 1;
      if (r < 0.03 && g < 0.03 && b < 0.03) dark++;
      n++;
    }
  return (dark / n > 0.97 || Object.keys(seen).length < 3) ? 'blank' : 'ok';
}
JS
}

W=
while :; do
  kill -0 "$PID" 2>/dev/null || { echo "app exited before showing a window; its output:" >&2; tail -20 "$LOG" >&2; exit 1; }
  W=$(window "$PID")
  [ -n "$W" ] && break
  (( $(echo "$(date +%s.%N) - $T0 > $TIMEOUT" | bc) )) && { echo "no window after ${TIMEOUT}s" >&2; tail -20 "$LOG" >&2; exit 1; }
  sleep 0.2
done
LAUNCH=$(echo "$(date +%s.%N) - $T0" | bc)
IFS=$'\t' read -r WID TITLE BOUNDS <<<"$W"
sleep "$SETTLE"
STATE=blank
for _ in 1 2 3 4 5; do
  screencapture -x -o -l"$WID" "$OUT"
  STATE=$(blank "$OUT")
  [ "$STATE" = ok ] && break
  sleep 1
done
jq -nc --argjson pid "$PID" --argjson w "$WID" --arg t "$TITLE" --arg b "$BOUNDS" --arg o "$OUT" --arg l "$LAUNCH" --arg s "$STATE" \
  '{pid:$pid, window:$w, title:$t, bounds:($b|split(",")|map(tonumber)), screenshot:$o, launch_s:($l|tonumber*10|round/10)}
   + if $s == "blank" then {error:"capture is blank (no frame rendered, or Screen Recording/display broken: outboard doctor)"} else {} end'
[ "$STATE" = ok ]

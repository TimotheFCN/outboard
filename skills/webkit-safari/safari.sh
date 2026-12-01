#!/usr/bin/env bash
# Real Safari check over WebDriver (safaridriver), using only curl and jq.
# Run it in the gui lane through outboard; it is not part of outboard itself:
#
#   outboard run --lane gui --wait 3m --env URL=http://localhost:5173 \
#     --sh -- "$(cat <this skill>/safari.sh)"
#
# Env: URL (required; several space-separated URLs share one Safari session)
#      OUT=shots/safari.png (with several URLs: shots/safari-1.png, -2, ...)
#      WIDTH=1280 HEIGHT=900 (window) · WAIT_FOR=<css selector> (up to 15 s)
#      JS=<function body, e.g. "return document.title"> · PORT=4444
# Prints one JSON line per page: {url,title,safari,result,screenshot[,error]}.
# Exits 1 if any page failed: WebDriver error (on stderr), Safari's own error
# page (server down, tunnel missing), or WAIT_FOR not found.
set -euo pipefail
: "${URL:?set URL}"
OUT=${OUT:-shots/safari.png} PORT=${PORT:-4444}
D="http://127.0.0.1:$PORT"
safaridriver -p "$PORT" &
DRIVER=$!
SID=
cleanup() { [ -n "$SID" ] && curl -s -X DELETE "$D/session/$SID" >/dev/null; kill "$DRIVER" 2>/dev/null || true; }
trap cleanup EXIT
for _ in $(seq 50); do curl -sf "$D/status" >/dev/null && break; sleep 0.1; done

wd() { # wd METHOD PATH [JSON] -> .value, or exit with the WebDriver error
  local r
  r=$(curl -s -m 60 -X "$1" -H 'Content-Type: application/json' ${3:+-d "$3"} "$D$2")
  if jq -e '.value.error? // empty' <<<"$r" >/dev/null 2>&1; then
    jq -r '"webdriver: \(.value.error): \(.value.message)"' <<<"$r" >&2
    return 1
  fi
  jq -c '.value' <<<"$r"
}
info() { wd POST "$S/execute/sync" '{"script":"return [location.href, document.title, navigator.userAgent]","args":[]}'; }
errpage() { [[ $(jq -r '.[0]' <<<"$1") == safari-resource:* ]]; }

# A new safaridriver within ~10 s of the previous one exiting waits out
# Safari's cooldown (session creation takes ~10 s instead of ~0.4 s).
# Quit a Safari that WebDriver didn't start (macOS reopens Safari at login
# after a reboot): it refuses automation ("Safari was not launched for
# automation") and session creation only fails after a long timeout.
for p in $(pgrep -x Safari); do
  ps -o command= -p "$p" | grep -q -- '--automation' && continue
  kill "$p"; for _ in $(seq 50); do kill -0 "$p" 2>/dev/null || break; sleep 0.1; done; sleep 1
done
CAPS='{"capabilities":{"alwaysMatch":{"browserName":"safari"}}}'
# A Safari that WebDriver didn't start (macOS reopens it at login after a
# reboot) blocks new sessions ("timed out while connecting to a Safari
# instance") until it quits: quit it and retry once.
if ! SID=$(wd POST /session "$CAPS" 2>/tmp/safari-session.$$ | jq -r .sessionId) || [ -z "$SID" ]; then
  if grep -qE 'timed out while connecting to a Safari instance|never became ready' /tmp/safari-session.$$; then
    pkill -x Safari || true; sleep 2
    SID=$(wd POST /session "$CAPS" | jq -r .sessionId)
  else
    cat /tmp/safari-session.$$ >&2; rm -f /tmp/safari-session.$$; exit 1
  fi
fi
rm -f /tmp/safari-session.$$
S=/session/$SID
wd POST "$S/window/rect" "{\"x\":0,\"y\":0,\"width\":${WIDTH:-1280},\"height\":${HEIGHT:-900}}" >/dev/null

read -r -a URLS <<<"$URL"
FAILED=0 N=0
for u in "${URLS[@]}"; do
  N=$((N + 1))
  out=$OUT; [ "${#URLS[@]}" -gt 1 ] && out="${OUT%.png}-$N.png"
  err=
  wd POST "$S/url" "$(jq -nc --arg u "$u" '{url:$u}')" >/dev/null
  INFO=$(info)
  if errpage "$INFO"; then
    err="page failed to load (Safari error page)"
  elif [ -n "${WAIT_FOR:-}" ]; then
    q=$(jq -nc --arg s "$WAIT_FOR" '{using:"css selector",value:$s}')
    for i in $(seq 30); do
      wd POST "$S/element" "$q" >/dev/null 2>&1 && break
      [ "$i" = 30 ] && err="WAIT_FOR $WAIT_FOR: not found after 15 s"
      sleep 0.5
    done
    INFO=$(info)
  fi
  RESULT=null
  [ -z "$err" ] && [ -n "${JS:-}" ] && RESULT=$(wd POST "$S/execute/sync" "$(jq -nc --arg s "$JS" '{script:$s,args:[]}')")
  mkdir -p "$(dirname "$out")"
  wd GET "$S/screenshot" | jq -r . | base64 -d >"$out"
  jq -nc --argjson i "$INFO" --argjson r "$RESULT" --arg o "$out" --arg e "$err" \
    '{url:$i[0], title:$i[1], safari:($i[2] | capture("Version/(?<v>[0-9.]+)").v), result:$r, screenshot:$o}
     + if $e != "" then {error:$e} else {} end'
  [ -n "$err" ] && FAILED=1
done
exit "$FAILED"

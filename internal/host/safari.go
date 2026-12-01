package host

import (
	"context"
	"fmt"
	"strings"
	"time"

	"outboard/internal/mac"
	"outboard/internal/proto"
)

// Real Safari is driven through safaridriver (WebDriver), serialized by the
// gui lane: Safari allows one automation session per user. Automation needs
// `safaridriver --enable` once (admin auth, so sudo), which also ticks
// Develop → Allow Remote Automation. That setting lives in Safari's
// sandboxed container, which nothing outside Safari can read, so the only
// honest check is a real session, started from the gui lane like real jobs.

const safaridriverBin = "/usr/bin/safaridriver"

// safariProbePort stays clear of the 4444 the webkit-safari skill uses; the
// gui lane serializes them anyway.
const safariProbeScript = `set -u
P=4719
` + safaridriverBin + ` -p $P & D=$!
trap 'kill $D 2>/dev/null' EXIT
for _ in $(seq 50); do curl -sf http://127.0.0.1:$P/status >/dev/null && break; sleep 0.1; done
# Quit a Safari that WebDriver didn't start (macOS reopens Safari at login
# after a reboot): it refuses automation ("Safari was not launched for
# automation") and session creation only fails after a long timeout.
for p in $(pgrep -x Safari); do
  ps -o command= -p "$p" | grep -q -- '--automation' && continue
  kill "$p"; for _ in $(seq 50); do kill -0 "$p" 2>/dev/null || break; sleep 0.1; done; sleep 1
done
new() { S=$(curl -s -m 60 -d '{"capabilities":{"alwaysMatch":{"browserName":"safari"}}}' http://127.0.0.1:$P/session)
  SID=$(printf '%s' "$S" | /opt/homebrew/bin/jq -r '.value.sessionId // empty'); }
new
# A Safari that WebDriver didn't start (macOS reopens it at login after a
# reboot) blocks new automation sessions until it quits.
if [ -z "$SID" ] && printf '%s' "$S" | grep -qE 'timed out while connecting to a Safari instance|never became ready'; then
  pkill -x Safari; sleep 2; new
fi
if [ -z "$SID" ]; then printf '%s\n' "$S" | /opt/homebrew/bin/jq -r '.value.message // .' ; exit 1; fi
V=$(curl -s -d '{"script":"return navigator.userAgent","args":[]}' http://127.0.0.1:$P/session/$SID/execute/sync | /opt/homebrew/bin/jq -r .value)
curl -s -X DELETE http://127.0.0.1:$P/session/$SID >/dev/null
V=${V#*Version/}; printf '%s\n' "${V%% *}"
`

// safariProbe opens and closes one WebDriver session through the gui lane.
func safariProbe(ctx context.Context, root mac.Root) (bool, string) {
	ok, out := guiJob(ctx, root, "safari probe", []string{BrewBash, "-c", safariProbeScript}, 90*time.Second)
	if ok {
		return true, "WebDriver session from the gui lane works (Safari " + out + ")"
	}
	return false, out
}

// guiJob runs argv as a host-level job in the gui lane and returns whether
// it succeeded and the last lines of its output.
func guiJob(ctx context.Context, root mac.Root, label string, argv []string, timeout time.Duration) (bool, string) {
	j, err := root.Submit(ctx, proto.JobSpec{Lane: proto.LaneGUI, Argv: argv, Label: label, NoWorkspace: true}, nil, nil)
	if err != nil {
		return false, err.Error()
	}
	info, err := root.Wait(ctx, j.ID, timeout)
	logs, _ := root.Pueue().Log(ctx, j.Task, 5)
	logs = strings.TrimSpace(stripWrapperLines(logs))
	if err != nil || info.State != proto.StateSucceeded {
		if info.State == proto.StateQueued || info.State == proto.StateRunning {
			return false, fmt.Sprintf("%s job %s still %s after %s (gui lane busy?)", label, j.ID, info.State, timeout)
		}
		return false, fmt.Sprintf("%s job %s ended %s: %s", label, j.ID, info.State, logs)
	}
	return true, lastLineOf(logs)
}

// stripWrapperLines drops the exec wrapper's own "[outboard] ..." lines.
func stripWrapperLines(s string) string {
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		if !strings.HasPrefix(l, "[outboard]") {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n")
}

func safariFix(detail string) string {
	if strings.Contains(detail, "Remote Automation") || strings.Contains(detail, "authenticat") {
		return "`outboard setup` (runs `sudo safaridriver --enable`)"
	}
	return "check that the session is unlocked and the display renders (`outboard doctor`), then retry; `sudo safaridriver --enable` if it persists"
}

func safariStep(ctx context.Context, root mac.Root) step {
	return step{
		name: "safari-automation",
		check: func() (bool, string) {
			if !managesDisplay(root) {
				return true, "host-wide; managed by the default root"
			}
			return safariProbe(ctx, root)
		},
		apply: func() (string, error) {
			if out, err := sudo(time.Minute, safaridriverBin, "--enable"); err != nil {
				return "", fmt.Errorf("safaridriver --enable (needs sudo): %s", out)
			}
			return "Allow Remote Automation on; one session at a time, serialized by the gui lane", nil
		},
	}
}

func safariCheck(ctx context.Context, root mac.Root) Check {
	ok, detail := safariProbe(ctx, root)
	if !ok {
		return Check{Name: "safari", Status: Fail, Detail: detail, Fix: safariFix(detail)}
	}
	return Check{Name: "safari", Status: OK, Detail: detail}
}

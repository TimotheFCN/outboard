package host

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"outboard/internal/mac"
	"outboard/manifests"
)

// Simlock owns the simulators (docs/phase0.md, spike 1). setup installs the
// pinned npm packages and its worker; the token and `tailscale serve` stay
// documented human steps.

const simlockLabel = "com.callstack.simlock.worker"

func shim(name string) string { return filepath.Join(home(), ".local/share/mise/shims", name) }

// npmGlobals returns installed global npm package versions (mise's Node).
func npmGlobals() map[string]string {
	out, _ := run(30*time.Second, shim("npm"), "ls", "-g", "--depth=0", "--json")
	var v struct {
		Dependencies map[string]struct{ Version string } `json:"dependencies"`
	}
	json.Unmarshal([]byte(out), &v)
	m := map[string]string{}
	for k, d := range v.Dependencies {
		m[k] = d.Version
	}
	return m
}

func simlockRunning() bool {
	out, err := run(5*time.Second, "/bin/launchctl", "print", "gui/"+uid()+"/"+simlockLabel)
	return err == nil && strings.Contains(out, "state = running")
}

// missingNPM lists pinned packages that are absent. A different installed
// version is drift for doctor to report, never something setup upgrades.
func missingNPM(have map[string]string, pinned manifests.Pinned) []string {
	var miss []string
	for name, want := range pinned.NPM {
		if _, ok := have[name]; !ok {
			miss = append(miss, name+"@"+want)
		}
	}
	sort.Strings(miss)
	return miss
}

func simlockStep(root mac.Root) step {
	return step{
		name: "simlock",
		check: func() (bool, string) {
			if miss := missingNPM(npmGlobals(), pins(root)); len(miss) > 0 {
				return false, "missing " + strings.Join(miss, ", ")
			}
			if !fileExists(launchAgentPath(simlockLabel)) || !simlockRunning() {
				return false, "worker " + simlockLabel + " not running"
			}
			return true, "worker running; simlock and agent-device installed"
		},
		apply: func() (string, error) {
			miss := missingNPM(npmGlobals(), pins(root))
			if len(miss) > 0 {
				args := append([]string{"i", "-g"}, miss...)
				if out, err := run(10*time.Minute, shim("npm"), args...); err != nil {
					return "", fmt.Errorf("npm i -g: %s", lastLineOf(out))
				}
				run(time.Minute, "/opt/homebrew/bin/mise", "reshim")
			}
			if !fileExists(launchAgentPath(simlockLabel)) {
				if out, err := run(2*time.Minute, shim("simlock"), "daemon", "install"); err != nil {
					return "", fmt.Errorf("simlock daemon install: %s", lastLineOf(out))
				}
			} else {
				// The worker resolves agent-device at start: restart it to pick up new installs.
				run(15*time.Second, "/bin/launchctl", "kickstart", "-k", "gui/"+uid()+"/"+simlockLabel)
			}
			time.Sleep(3 * time.Second)
			return "installed " + strings.Join(miss, ", ") + "; then: capacity maxRunning 2, warm pool off, an agent token per Linux host, and `tailscale serve` (docs/phase0.md)", nil
		},
	}
}

func simlockChecks(pinned manifests.Pinned) []Check {
	have := npmGlobals()
	var out []Check
	for name, want := range pinned.NPM {
		switch got, ok := have[name]; {
		case !ok:
			out = append(out, Check{Name: "npm:" + name, Status: Fail, Detail: "not installed (pinned " + want + ")", Fix: "`outboard setup`"})
		case got != want:
			out = append(out, Check{Name: "npm:" + name, Status: Warn, Detail: got + " installed, validated with " + want,
				Fix: "agent-device must match T3 on the Linux hosts; `outboard upgrade " + name + "` smoke-tests and pins"})
		default:
			out = append(out, Check{Name: "npm:" + name, Status: OK, Detail: got})
		}
	}
	if simlockRunning() {
		out = append(out, Check{Name: "simlock", Status: OK, Detail: "worker running (simulator owner)"})
	} else {
		out = append(out, Check{Name: "simlock", Status: Fail, Detail: simlockLabel + " not running", Fix: "`outboard setup`"})
	}
	return out
}

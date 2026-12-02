package host

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"outboard/internal/mac"
)

// Setup for agents working on the Mac itself, in a T3 Code session there,
// and for the human who checks on it remotely. See docs/architecture.md
// ("Working on the Mac itself").

// devSigningStep creates the identity `outboard mac sign` uses, so apps built
// on this Mac keep their privacy grants across rebuilds.
func devSigningStep(root mac.Root) step {
	return step{
		name: "dev-signing",
		check: func() (bool, string) {
			if !managesDisplay(root) {
				return true, "dev root: the default root owns " + devKeys.keychain()
			}
			id, err := devKeys.identity(false)
			if err != nil {
				return false, err.Error()
			}
			return true, "`outboard mac sign APP` signs with \"" + devKeys.cn + "\" " + id[:8] + "; grants survive rebuilds"
		},
		apply: func() (string, error) {
			_, err := devKeys.identity(true)
			return "created", err
		},
	}
}

// T3 Code runs as a LaunchAgent, so every agent session on this Mac, and
// every tool it starts, is attributed to its "t3" binary by macOS privacy
// checks. Its grants survive T3 updates: the binary is Developer ID signed.
const t3ServicePlist = "com.t3tools.t3code.service.plist"

func t3Installed() bool {
	return fileExists(filepath.Join(home(), "Library", "LaunchAgents", t3ServicePlist))
}

// underT3 reports this process runs in a T3 session on this Mac (then t3 is
// its responsible process, and probing a protected path tests t3's grant).
func underT3() bool { return os.Getenv("T3CODE_HOME") != "" }

// fullDiskAccess probes folders only Full Disk Access opens. ok is false
// when none exists to probe.
func fullDiskAccess() (granted, ok bool) {
	for _, d := range []string{"Library/Mail", "Library/Messages", "Library/Safari"} {
		p := filepath.Join(home(), d)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		_, err := os.ReadDir(p)
		if err == nil {
			return true, true
		}
		if errors.Is(err, os.ErrPermission) {
			return false, true
		}
	}
	return false, false
}

// t3AccessStep: without Full Disk Access, an agent session that reads
// Downloads, Documents or another app's data puts a "“t3” would like to
// access…" dialog on screen, which nobody can click remotely.
func t3AccessStep() step {
	return step{
		name: "t3-access",
		check: func() (bool, string) {
			if !t3Installed() {
				return true, "T3 Code doesn't run on this Mac"
			}
			if !underT3() {
				return true, "checked only from a T3 session on this Mac (t3 is then the process macOS asks about)"
			}
			granted, ok := fullDiskAccess()
			switch {
			case !ok:
				return true, "nothing to probe Full Disk Access with"
			case granted:
				return true, "t3 has Full Disk Access: agent sessions here read files without dialogs"
			}
			return false, "t3 has no Full Disk Access"
		},
		manual: func() string {
			return "human step, at the Mac or over Screen Sharing: System Settings → Privacy & Security → Full Disk Access → switch on t3 " +
				"(if it isn't listed: \"+\", Cmd-Shift-G, " + filepath.Join(home(), ".t3", "runtime", "versions") + "/<version>/t3). " +
				"Agent sessions on this Mac run as t3; without it, each new folder they touch puts a dialog on screen that can't be clicked remotely. " +
				"Screen, UI and network work goes through the gui lane instead, which runs as Outboard."
		},
	}
}

// screenSharingStep: the way a human sees and fixes the Mac remotely. Only
// System Settings can switch it on with control (the command line gives
// view-only access, or none, on recent macOS), so it is a human step.
func screenSharingStep(root mac.Root) step {
	return step{
		name: "screen-sharing",
		check: func() (bool, string) {
			if !managesDisplay(root) {
				return true, "dev root: not checked"
			}
			if screenSharingOn() {
				return true, "on (port 5900). Dialogs on screen can't be clicked remotely: `outboard prompts` names the System Settings switch instead"
			}
			return false, "off"
		},
		manual: func() string {
			return "human step, at the Mac: System Settings → General → Sharing → Screen Sharing on, for " + os.Getenv("USER") +
				" (the command line can't enable control on macOS 27). Connect with Screen Sharing in Standard mode, not High Performance: " +
				"High Performance adds a display and rescales the screen, which moves everything agents target. " +
				"Remotely you can flip System Settings switches and type passwords, but not click permission dialogs (`outboard prompts`)."
		},
	}
}

func screenSharingOn() bool {
	out, _ := run(10*time.Second, "/bin/launchctl", "print-disabled", "system")
	if !strings.Contains(out, `"com.apple.screensharing" => enabled`) {
		return false
	}
	c, err := net.DialTimeout("tcp", "127.0.0.1:5900", 2*time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

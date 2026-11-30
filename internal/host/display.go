package host

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"outboard/internal/mac"
)

// A headless Mac (lid closed, no monitor) renders nothing, so GUI jobs and
// screenshots come back black. outboard-display creates a virtual display
// instead of requiring a dummy plug; see assets/vdisplay.m.

//go:embed assets/vdisplay.m
var vdisplaySrc []byte

const displayLabel = "dev.outboard.display"

func displaySrcHash() string {
	h := sha256.Sum256(vdisplaySrc)
	return hex.EncodeToString(h[:8])
}

// displayBin lives outside bin/<version> so pruning old versions never pulls
// it from under the LaunchAgent; a stamp records which source built it.
func displayBin(root mac.Root) string { return root.Path("libexec", "outboard-display") }

func displayStamp(root mac.Root) string { return displayBin(root) + ".src" }

// The display is host-wide, so only the default root manages it; a dev root
// (OUTBOARD_HOME elsewhere) must not add a second one.
func managesDisplay(root mac.Root) bool { return labelSuffix(root) == "" }

func displayAgentRunning() bool {
	out, err := run(5*time.Second, "/bin/launchctl", "print", "gui/"+uid()+"/"+displayLabel)
	return err == nil && strings.Contains(out, "state = running")
}

// virtualDisplayOnline reports whether WindowServer sees the virtual display.
func virtualDisplayOnline() bool {
	out, _ := run(20*time.Second, "/usr/sbin/system_profiler", "SPDisplaysDataType")
	return strings.Contains(out, "outboard virtual display:")
}

// sessionLocked reports the console session's lock screen: GUI jobs would
// only see (and capture) the lock screen.
func sessionLocked() bool {
	out, _ := run(5*time.Second, "/usr/sbin/ioreg", "-n", "Root", "-d1")
	return strings.Contains(out, `"CGSSessionScreenIsLocked"=Yes`)
}

func screenLockOff() (bool, string) {
	out, _ := run(5*time.Second, "/usr/sbin/sysadminctl", "-screenLock", "status")
	line := lastLineOf(out)
	if i := strings.Index(line, "screenLock"); i >= 0 {
		line = line[i:]
	}
	return strings.Contains(line, "screenLock is off"), line
}

func displayStep(root mac.Root) step {
	return step{
		name: "virtual-display",
		check: func() (bool, string) {
			if !managesDisplay(root) {
				return true, "host-wide; managed by the default root"
			}
			stamp, _ := os.ReadFile(displayStamp(root))
			plist, err := os.ReadFile(launchAgentPath(displayLabel))
			switch {
			case string(stamp) != displaySrcHash() || !fileExists(displayBin(root)):
				return false, "outboard-display not built"
			case err != nil || !strings.Contains(string(plist), displayBin(root)):
				return false, "no " + displayLabel + " LaunchAgent"
			case !displayAgentRunning():
				return false, displayLabel + " not running"
			}
			return true, "1920x1080 virtual display; kept awake while the lid is closed"
		},
		apply: func() (string, error) {
			bin := displayBin(root)
			os.MkdirAll(filepath.Dir(bin), 0o755)
			src := bin + ".m"
			if err := os.WriteFile(src, vdisplaySrc, 0o644); err != nil {
				return "", err
			}
			if out, err := run(180*time.Second, "/usr/bin/xcrun", "clang", "-fobjc-arc", "-O2", "-o", bin+".tmp", src,
				"-framework", "Foundation", "-framework", "CoreGraphics", "-framework", "IOKit"); err != nil {
				return "", fmt.Errorf("building outboard-display (needs Xcode): %s", out)
			}
			if err := os.Rename(bin+".tmp", bin); err != nil {
				return "", err
			}
			if err := os.WriteFile(displayStamp(root), []byte(displaySrcHash()), 0o644); err != nil {
				return "", err
			}
			plist := launchAgentPlist(displayLabel, []string{bin}, root.Path("display.log"),
				map[string]any{"KeepAlive": true, "LimitLoadToSessionType": "Aqua", "ProcessType": "Interactive"})
			if err := installAgent(displayLabel, plist); err != nil {
				return "", err
			}
			time.Sleep(2 * time.Second) // let launchd start it before the re-check
			return "no dummy plug needed", nil
		},
	}
}

func screenLockStep() step {
	return step{
		name:  "screen-lock",
		check: screenLockOff,
		manual: func() string {
			return "human step: `sysadminctl -screenLock off -password -` (asks for " + os.Getenv("USER") + "'s password). " +
				"A locked session shows GUI jobs only the lock screen, and nothing can unlock it remotely. " +
				"With auto-login already on, the lock adds no protection against someone at the machine."
		},
	}
}

// displayChecks are doctor's read-only view of the same thing.
func displayChecks() []Check {
	var out []Check
	switch {
	case displayAgentRunning() && virtualDisplayOnline():
		out = append(out, Check{Name: "display", Status: OK, Detail: "virtual display online (" + displayLabel + ")"})
	case lidClosed():
		out = append(out, Check{Name: "display", Status: Fail, Detail: "lid closed and no virtual display: nothing renders",
			Fix: "`outboard setup` installs " + displayLabel + " (or attach a dummy display plug)"})
	default:
		out = append(out, Check{Name: "display", Status: Warn, Detail: "no virtual display; GUI jobs depend on the built-in panel staying awake",
			Fix: "`outboard setup`"})
	}
	if sessionLocked() {
		off, detail := screenLockOff()
		fix := "unlock the session once at the Mac (or over Screen Sharing)"
		if !off {
			fix += ", then `sysadminctl -screenLock off -password -` so it cannot lock again"
		}
		out = append(out, Check{Name: "session-lock", Status: Fail, Detail: "the console session is locked (" + detail + "): GUI jobs only see the lock screen", Fix: fix})
	} else if off, detail := screenLockOff(); !off {
		out = append(out, Check{Name: "session-lock", Status: Warn, Detail: "unlocked now, but " + detail,
			Fix: "`sysadminctl -screenLock off -password -`: once the display sleeps with the lid open, the session locks and GUI jobs stop working"})
	} else {
		out = append(out, Check{Name: "session-lock", Status: OK, Detail: "unlocked; screen lock off"})
	}
	return out
}

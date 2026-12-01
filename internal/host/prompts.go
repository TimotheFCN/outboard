package host

import (
	"fmt"
	"strings"
	"time"
)

// Settings that make macOS ask a human at the worst moment (mid-job, with
// nobody at the Mac), but that sudo can settle once. See docs/architecture.md
// ("macOS permissions").

// devToolsStep: without developer mode, attaching a debugger or running a
// test host (lldb, xctest, Instruments) asks for an admin password in a
// dialog on the Mac's screen, and the job hangs on it.
func devToolsStep() step {
	return step{
		name: "developer-mode",
		check: func() (bool, string) {
			out, _ := run(10*time.Second, "/usr/sbin/DevToolsSecurity", "-status")
			return strings.Contains(out, "currently enabled"), lastLineOf(out)
		},
		apply: func() (string, error) {
			if out, err := sudo(30*time.Second, "/usr/sbin/DevToolsSecurity", "-enable"); err != nil {
				return "", fmt.Errorf("DevToolsSecurity -enable (needs sudo): %s", lastLineOf(out))
			}
			return "debuggers and test hosts attach without a password dialog", nil
		},
	}
}

// automationModeStep: macOS UI tests (XCUITest on a Mac app) switch on
// Automation Mode, which asks for a password in a dialog unless this is set.
func automationModeStep() step {
	return step{
		name: "automation-mode",
		check: func() (bool, string) {
			out, _ := run(10*time.Second, "/usr/bin/automationmodetool")
			return strings.Contains(out, "DOES NOT REQUIRE"), lastLineOf(out)
		},
		apply: func() (string, error) {
			if out, err := sudo(30*time.Second, "/usr/bin/automationmodetool", "enable-automationmode-without-authentication"); err != nil {
				return "", fmt.Errorf("automationmodetool (needs sudo): %s", lastLineOf(out))
			}
			return "UI tests start without a password dialog", nil
		},
	}
}

// windowRestoreStep: after a reboot, loginwindow reopens the apps that were
// open, Safari included. A Safari that WebDriver didn't start blocks every
// new automation session (seen after the 2026-12-01 reboot test), and other
// reopened apps would sit on the gui lane's screen.
//
// On macOS 27 the classic switch (TALLogoutSavesState, the "Reopen windows"
// checkbox) isn't enough: loginwindow snapshots running apps on a timer into
// its persistent-apps container and relaunches them when "persistentAppsEnabled",
// which ignored it (second reboot test). loginwindow reads these once per
// login; TALBlockSavingAndLaunch is logged there as _blockTALSavingAndLaunch,
// and ApplePersistence is the global Resume switch it also references.
var windowRestorePrefs = []struct{ domain, key string }{
	{"com.apple.loginwindow", "TALLogoutSavesState"},             // false
	{"com.apple.loginwindow", "LoginwindowLaunchesRelaunchApps"}, // false
	{"com.apple.loginwindow", "TALBlockSavingAndLaunch"},         // true
	{"-g", "ApplePersistence"},                                   // false
}

func windowRestoreWant(key string) string {
	if key == "TALBlockSavingAndLaunch" {
		return "1"
	}
	return "0"
}

func windowRestoreStep() step {
	return step{
		name: "window-restore",
		check: func() (bool, string) {
			for _, p := range windowRestorePrefs {
				if v := readDefault(p.domain, p.key); v != windowRestoreWant(p.key) {
					return false, "reopen apps at login: on (" + p.key + "=" + quoteOrNone(v) + ")"
				}
			}
			return true, "reopen apps at login: off"
		},
		apply: func() (string, error) {
			for _, p := range windowRestorePrefs {
				val := map[string]string{"1": "true", "0": "false"}[windowRestoreWant(p.key)]
				if out, err := run(10*time.Second, "/usr/bin/defaults", "write", p.domain, p.key, "-bool", val); err != nil {
					return "", fmt.Errorf("defaults write %s %s: %s", p.domain, p.key, out)
				}
			}
			return "apps open at shutdown (Safari) don't come back at login; takes effect from the next login", nil
		},
	}
}

// quietPref is one user default that keeps dialogs and overlays off the gui
// lane's screen.
type quietPref struct {
	currentHost      bool
	domain, key, typ string // typ: defaults write type flag (-bool, -int, -string)
	value, want, why string // value as written; want as `defaults read` prints it
}

var quietPrefs = []quietPref{
	{true, "com.apple.screensaver", "idleTime", "-int", "0", "0",
		"no screen saver: the display helper keeps the display awake, but a screen saver would still cover captures"},
	{false, "com.apple.CrashReporter", "DialogType", "-string", "none", "none",
		"no \"quit unexpectedly\" dialogs left on screen by crashing apps under test; reports still land in ~/Library/Logs/DiagnosticReports"},
	{false, "-g", "NSQuitAlwaysKeepsWindows", "-bool", "false", "0",
		"apps don't restore last run's windows when relaunched, so each launch starts the same way"},
}

func (p quietPref) args(verb string) []string {
	a := []string{}
	if p.currentHost {
		a = append(a, "-currentHost")
	}
	return append(a, verb, p.domain, p.key)
}

// quietUIStep sets quietPrefs for the agent account (no sudo).
func quietUIStep() step {
	return step{
		name: "quiet-ui",
		check: func() (bool, string) {
			var off []string
			for _, p := range quietPrefs {
				v, _ := run(5*time.Second, "/usr/bin/defaults", p.args("read")...)
				if strings.TrimSpace(v) != p.want {
					off = append(off, p.domain+" "+p.key)
				}
			}
			if len(off) > 0 {
				return false, "not set: " + strings.Join(off, ", ")
			}
			return true, "no screen saver, no crash dialogs, no window restoration on relaunch"
		},
		apply: func() (string, error) {
			for _, p := range quietPrefs {
				args := append(p.args("write"), p.typ, p.value)
				if out, err := run(10*time.Second, "/usr/bin/defaults", args...); err != nil {
					return "", fmt.Errorf("defaults %s: %s", strings.Join(args, " "), out)
				}
			}
			return "keeps dialogs and overlays off the gui lane's screen", nil
		},
	}
}

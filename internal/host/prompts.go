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
func windowRestoreStep() step {
	return step{
		name: "window-restore",
		check: func() (bool, string) {
			v := readDefault("com.apple.loginwindow", "TALLogoutSavesState")
			return v == "0", "reopen windows at login: " + map[bool]string{true: "off", false: "on"}[v == "0"]
		},
		apply: func() (string, error) {
			for _, k := range []string{"TALLogoutSavesState", "LoginwindowLaunchesRelaunchApps"} {
				if out, err := run(10*time.Second, "/usr/bin/defaults", "write", "com.apple.loginwindow", k, "-bool", "false"); err != nil {
					return "", fmt.Errorf("defaults write com.apple.loginwindow %s: %s", k, out)
				}
			}
			return "apps open at shutdown (Safari) don't come back at login", nil
		},
	}
}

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

package host

import (
	"strings"
	"testing"

	"outboard/internal/mac"
)

// The agent's plist and services file are compared byte for byte: a plist
// that differs is reinstalled, which macOS announces as a new background
// item, and a changed service is restarted.
func TestAgentFilesStable(t *testing.T) {
	root := mac.Root{Dir: "/tmp/obtest"}
	p := agentPlist(root)
	for i := 0; i < 20; i++ {
		if agentPlist(root) != p {
			t.Fatal("agent plist is not deterministic")
		}
		if string(servicesJSON(wantServices(root, true))) != string(servicesJSON(wantServices(root, true))) {
			t.Fatal("services.json is not deterministic")
		}
	}
	if !strings.Contains(p, "/tmp/obtest/Outboard.app/Contents/MacOS/Outboard") || !strings.Contains(p, "<key>AssociatedBundleIdentifiers</key><string>dev.outboard.agent.") {
		t.Fatalf("unexpected plist:\n%s", p)
	}
	with, without := string(servicesJSON(wantServices(root, true))), string(servicesJSON(wantServices(root, false)))
	if !strings.Contains(with, `"name": "pueued"`) || strings.Contains(without, `"name": "pueued"`) {
		t.Fatalf("pueued service:\n%s\n%s", with, without)
	}
	if strings.Contains(with, `"name": "display"`) {
		t.Fatal("a dev root must not run the host-wide display")
	}
}

package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		owner, text, app, kind, anchor string
	}{
		{"UserNotificationCenter", "Allow “t3” to access your music, video activity, and media library in Apple Music?", "t3", "Media & Apple Music", "Privacy_Media"},
		{"UserNotificationCenter", "Allow “KEFbar” to find devices on local networks?", "KEFbar", "Local Network", "Privacy_LocalNetwork"},
		{"UserNotificationCenter", "Something unforeseen happened.", "", "", ""},
		{"UserNotificationCenter", "“KEFbar” would like to find and connect to devices on your local network.", "KEFbar", "Local Network", "Privacy_LocalNetwork"},
		{"UserNotificationCenter", "“t3” would like to access files in your Downloads folder.", "t3", "Files & Folders", "Privacy_FilesAndFolders"},
		{"universalAccessAuthWarn", "“agent-device” would like to control this computer using accessibility features.", "agent-device", "Accessibility (Device Control and Data Access)", "Privacy_Accessibility"},
		{"SecurityAgent", "System Settings is trying to unlock Privacy & Security settings.", "", "password", ""},
		{"CoreServicesUIAgent", "“Foo” is an app downloaded from the Internet.", "Foo", "Gatekeeper", ""},
	}
	for _, c := range cases {
		d := Dialog{Owner: c.owner, Texts: []string{c.text}}
		classify(&d)
		if c.kind == "" { // a generic dialog
			if d.Fix == "" {
				t.Errorf("%q: no fix", c.text)
			}
			continue
		}
		if d.App != c.app || d.Kind != c.kind || (c.anchor != "" && !strings.HasSuffix(d.Settings, c.anchor)) {
			t.Errorf("%q: got app=%q kind=%q settings=%q", c.text, d.App, d.Kind, d.Settings)
		}
		if d.Fix == "" {
			t.Errorf("%q: no fix", c.text)
		}
	}
	d := Dialog{Owner: "UserNotificationCenter", Texts: []string{"“t3” would like to access files in your Downloads folder."}}
	classify(&d)
	if !strings.Contains(d.Fix, "gui lane") {
		t.Errorf("a t3 prompt should point at the gui lane: %s", d.Fix)
	}
}

func TestNestedCodeOrder(t *testing.T) {
	app := filepath.Join(t.TempDir(), "A.app")
	macho := []byte{0xcf, 0xfa, 0xed, 0xfe, 0, 0, 0, 0}
	for _, f := range []string{
		"Contents/MacOS/A",
		"Contents/MacOS/helper",
		"Contents/Frameworks/F.framework/Versions/A/F",
		"Contents/Frameworks/libx.dylib",
		"Contents/PlugIns/P.appex/Contents/MacOS/P",
	} {
		p := filepath.Join(app, f)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, macho, 0o755)
	}
	os.WriteFile(filepath.Join(app, "Contents/Resources.txt"), []byte("not code"), 0o644)
	os.WriteFile(filepath.Join(app, "Contents/Info.plist"), []byte(`<?xml version="1.0"?><plist version="1.0"><dict><key>CFBundleExecutable</key><string>A</string></dict></plist>`), 0o644)
	got, err := nestedCode(app)
	if err != nil {
		t.Fatal(err)
	}
	rel := func(p string) string { return strings.TrimPrefix(p, app+"/") }
	idx := map[string]int{}
	for i, p := range got {
		idx[rel(p)] = i
	}
	if _, ok := idx["Contents/MacOS/A"]; ok {
		t.Errorf("main executable listed as nested: %v", got)
	}
	for _, want := range []string{"Contents/MacOS/helper", "Contents/Frameworks/libx.dylib", "Contents/Frameworks/F.framework", "Contents/PlugIns/P.appex"} {
		if _, ok := idx[want]; !ok {
			t.Errorf("missing %s in %v", want, got)
		}
	}
	// Code inside a bundle is signed before the bundle.
	if idx["Contents/PlugIns/P.appex/Contents/MacOS/P"] > idx["Contents/PlugIns/P.appex"] {
		t.Errorf("appex signed before its executable: %v", got)
	}
}

package mac

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"outboard/internal/proto"
)

func TestCopyOfRejects(t *testing.T) {
	r := Root{Dir: t.TempDir()}
	for _, o := range []proto.Origin{
		{Client: "../x", Path: "/a"}, {Client: "c", Path: "a"}, {Client: "c", Path: "/a/../b"}, {Client: "c", Path: "/"},
		{Client: "c", Path: "/a", Head: "--upload-pack=x"}, {Client: "c", Path: "/a", Repo: "../../x"},
	} {
		if _, err := r.copyOf(o); err == nil {
			t.Errorf("accepted %+v", o)
		}
	}
	for _, p := range []string{"", "/etc/passwd", "../x", "a/../../x", ".git/config", "sub/.GIT/hooks/x", "a//b", "./a"} {
		if validPath(p) == nil {
			t.Errorf("accepted path %q", p)
		}
	}
}

func TestWrapT3(t *testing.T) {
	plist := `<dict>
  <key>ProgramArguments</key>
  <array>
    <string>/Users/agent/.t3/runtime/versions/0.1.17/t3</string>
    <string>__service-launcher</string>
  </array>
</dict>`
	got := wrapT3(plist, "/A/Outboard")
	want := `<string>/A/Outboard</string>
    <string>run</string>
    <string>/Users/agent/.t3/runtime/versions/0.1.17/t3</string>
    <string>__service-launcher</string>`
	if !strings.Contains(got, want) {
		t.Fatalf("got %s", got)
	}
	if wrapT3("<dict/>", "/A") != "<dict/>" {
		t.Fatal("changed a definition it doesn't know")
	}
}

func TestDialogFix(t *testing.T) {
	for _, c := range []struct {
		d    Dialog
		want string
	}{
		{Dialog{Owner: "UserNotificationCenter", Texts: []string{"“t3” would like to access files on a network volume."}}, "t3 on in System Settings → Privacy & Security → Files & Folders"},
		{Dialog{Owner: "UserNotificationCenter", Texts: []string{"“Demo” would like to find devices on local networks", "…local network…"}}, "Demo on in System Settings → Privacy & Security → Local Network"},
		{Dialog{Owner: "SecurityAgent", Texts: []string{"OrbStack wants to make changes."}}, "password"},
		{Dialog{Owner: "Something"}, "answer it at the Mac"},
	} {
		if got := dialogFix(c.d); !strings.Contains(got, c.want) {
			t.Errorf("%v: %q", c.d.Texts, got)
		}
	}
}

func TestDrives(t *testing.T) {
	const id = "FED86C45-F9AB-4B9D-81F1-1D2B48EE25B7"
	if drives("launchd_sim /x/CoreSimulator/Devices/"+id+"/data/launchd\n/x/CoreSimulator/Devices/"+id+"/App", id) {
		t.Error("the simulator's own processes count as use")
	}
	if !drives("xcodebuild test -destination id="+id, id) {
		t.Error("a test run doesn't")
	}
}

func TestRemoveGone(t *testing.T) {
	dir := t.TempDir()
	c := (Root{Dir: dir}).openCopy(filepath.Join(dir, "copies", "client", "1"))
	outside := filepath.Join(dir, "outside")
	for _, f := range []string{
		outside + "/keep", c.Tree() + "/gone/deep/x", c.Tree() + "/some/x", c.Tree() + "/some/made-here", c.Tree() + "/still",
	} {
		os.MkdirAll(filepath.Dir(f), 0o755)
		os.WriteFile(f, nil, 0o644)
	}
	os.Symlink(outside, c.Tree()+"/link")
	c.removeGone([]string{"gone/deep/x", "some/x", "still", "link/keep", "../../outside/keep"}, []string{"still"})
	for f, want := range map[string]bool{
		outside + "/keep": true, c.Tree() + "/gone": false, c.Tree() + "/some/x": false,
		c.Tree() + "/some/made-here": true, c.Tree() + "/still": true, c.Tree() + "/link": true,
	} {
		if Exists(f) != want {
			t.Errorf("%s: exists %v, want %v", f, !want, want)
		}
	}
}

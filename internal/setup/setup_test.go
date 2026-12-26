package setup

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"outboard/internal/mac"
)

// A shell that sets PATH up again must not undo what a project's environment
// put first; a login shell must undo what macOS put first.
func TestBashrc(t *testing.T) {
	t.Setenv("HOME", "/Users/x y")
	r := mac.Root{Dir: "/Users/x y/.outboard"}
	rc := filepath.Join(t.TempDir(), "rc")
	if err := write(rc, bashrc(r)); err != nil {
		t.Fatal(err)
	}
	ours := strings.Join(r.ToolPath(), ":")
	path := func(before string, args ...string) string {
		c := exec.Command("bash", append(append([]string{"--norc", "--noprofile"}, args...), "-c", `PATH="$1"; . "$0"; echo "$PATH"`, rc, before)...)
		out, err := c.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	for _, x := range []struct{ name, got, want string }{
		{"a first shell", path("/usr/bin:/bin"), strings.TrimSuffix(ours, ":/usr/bin:/bin:/usr/sbin:/sbin") + ":/usr/sbin:/sbin:/usr/bin:/bin"},
		{"inside a virtual environment", path("/venv/bin:" + ours), "/venv/bin:" + ours},
		{"a login shell", path("/usr/local/bin:/usr/bin:/bin:/opt/x:"+ours, "-l"), ours + ":/opt/x"},
	} {
		if x.got != x.want {
			t.Errorf("%s:\n got %s\nwant %s", x.name, x.got, x.want)
		}
	}
}

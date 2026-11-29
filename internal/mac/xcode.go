package mac

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"outboard/internal/proto"
)

// Xcode is one side-by-side install (xcodes names them Xcode-26.1.0.app).
type Xcode struct {
	Version   string `json:"version"`
	Build     string `json:"build,omitempty"`
	Path      string `json:"path"`
	Developer string `json:"developer_dir"`
}

// XcodeSearchDirs can be overridden in tests.
var XcodeSearchDirs = []string{"/Applications"}

func ListXcodes() []Xcode {
	var out []Xcode
	for _, d := range XcodeSearchDirs {
		apps, _ := filepath.Glob(filepath.Join(d, "Xcode*.app"))
		for _, app := range apps {
			v := plistValue(filepath.Join(app, "Contents", "version.plist"), "CFBundleShortVersionString")
			if v == "" {
				continue
			}
			out = append(out, Xcode{
				Version:   v,
				Build:     plistValue(filepath.Join(app, "Contents", "version.plist"), "ProductBuildVersion"),
				Path:      app,
				Developer: filepath.Join(app, "Contents", "Developer"),
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return versionLess(out[j].Version, out[i].Version) })
	return out
}

// ResolveXcode maps a project's pinned version ("26", "26.1", "26.1.1") to
// the newest installed Xcode whose version has that prefix.
func ResolveXcode(want string) (Xcode, error) {
	all := ListXcodes()
	for _, x := range all {
		if x.Version == want || strings.HasPrefix(x.Version, want+".") {
			return x, nil
		}
	}
	var have []string
	for _, x := range all {
		have = append(have, x.Version)
	}
	return Xcode{}, &proto.Error{Code: proto.ErrXcodeMissing,
		Message: "Xcode " + want + " is not installed on the Mac",
		Hint:    "installed: [" + strings.Join(have, ", ") + "]; Xcode installs are a human step (admin account + Apple ID): `xcodes install " + want + "`",
		Details: map[string]any{"installed": have}}
}

// plistValue reads a top-level string key. plutil ships with macOS; avoid
// a plist dependency for two strings.
func plistValue(path, key string) string {
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	out, err := exec.Command("/usr/bin/plutil", "-extract", key, "raw", "-o", "-", path).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func versionLess(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) || i < len(bs); i++ {
		var x, y int
		if i < len(as) {
			x = atoi(as[i])
		}
		if i < len(bs) {
			y = atoi(bs[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

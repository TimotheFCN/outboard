package host

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// `outboard mac sign APP...`: re-sign an app built on this Mac with a stable
// local identity ("outboard dev signing"), for apps a human tries outside the
// gui lane. macOS keys privacy grants (Accessibility, Input Monitoring, Local
// Network...) to the app's designated requirement. An ad-hoc signature, what
// Xcode makes without an Apple ID, pins the exact build, so every rebuild
// asks again; with this identity the requirement is "this bundle id, this
// certificate", which rebuilds keep. Apps tested in the gui lane don't need
// it: launched by their executable there, they run with Outboard's grants.

// SignResult is what `outboard mac sign` prints for each app.
type SignResult struct {
	Path        string   `json:"path"`
	Identity    string   `json:"identity"`
	Requirement string   `json:"designated_requirement"`
	Nested      []string `json:"nested,omitempty"`
	Added       []string `json:"added_entitlements,omitempty"`
}

var nestedBundleExt = map[string]bool{
	".app": true, ".framework": true, ".appex": true, ".xpc": true, ".bundle": true,
	".plugin": true, ".systemextension": true, ".loginitem": true,
}

// SignApp signs nested code inside-out, then the app itself, keeping each
// item's identifier, entitlements and flags (hardened runtime).
func SignApp(app string) (*SignResult, error) {
	app, err := filepath.Abs(app)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(filepath.Join(app, "Contents", "Info.plist")); err != nil || st.IsDir() {
		return nil, fmt.Errorf("%s: not an app bundle (no Contents/Info.plist)", app)
	}
	id, err := devKeys.identity(true)
	if err != nil {
		return nil, err
	}
	nested, err := nestedCode(app)
	if err != nil {
		return nil, err
	}
	r := &SignResult{Path: app, Identity: devKeys.cn + " " + id[:8]}
	// Hardened runtime enforces library validation: frameworks must share
	// the app's Team ID, and a local certificate has none, so dyld would
	// refuse every embedded framework. Dev builds signed here opt out.
	var appEnt string
	if len(nested) > 0 && hardenedRuntime(app) {
		if appEnt, err = withEntitlement(app, "com.apple.security.cs.disable-library-validation"); err != nil {
			return nil, err
		}
		defer os.Remove(appEnt)
		r.Added = append(r.Added, "com.apple.security.cs.disable-library-validation")
	}
	for _, p := range append(nested, app) {
		args := []string{"--force", "--sign", id, "--keychain", devKeys.keychain(), "--timestamp=none"}
		if p == app && appEnt != "" {
			args = append(args, "--preserve-metadata=identifier,flags,runtime", "--entitlements", appEnt)
		} else {
			args = append(args, "--preserve-metadata=identifier,entitlements,flags,runtime")
		}
		if out, err := run(2*time.Minute, "/usr/bin/codesign", append(args, p)...); err != nil {
			return nil, fmt.Errorf("codesign %s: %s", p, lastLineOf(out))
		}
		if p != app {
			r.Nested = append(r.Nested, strings.TrimPrefix(p, app+"/"))
		}
	}
	if out, err := run(time.Minute, "/usr/bin/codesign", "--verify", "--deep", "--strict", app); err != nil {
		return nil, fmt.Errorf("signed, but it doesn't verify: %s", lastLineOf(out))
	}
	out, _ := run(30*time.Second, "/usr/bin/codesign", "-d", "-r-", app)
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "designated => ") {
			r.Requirement = strings.TrimPrefix(l, "designated => ")
		}
	}
	return r, nil
}

// nestedCode lists what must be signed before the app, deepest first: loose
// Mach-O files (helpers, dylibs), then nested bundles.
func nestedCode(app string) ([]string, error) {
	var files, bundles []string
	contents := filepath.Join(app, "Contents")
	mainExec := mainExecutable(app)
	err := filepath.WalkDir(contents, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if nestedBundleExt[filepath.Ext(p)] {
				bundles = append(bundles, p)
			}
			return nil
		}
		if p != mainExec && isMachO(p) {
			files = append(files, p)
		}
		return nil
	})
	depth := func(p string) int { return strings.Count(p, "/") }
	byDepth := func(l []string) {
		sort.SliceStable(l, func(i, j int) bool { return depth(l[i]) > depth(l[j]) })
	}
	byDepth(files)
	byDepth(bundles)
	return append(files, bundles...), err
}

func mainExecutable(app string) string {
	out, _ := run(10*time.Second, "/usr/libexec/PlistBuddy", "-c", "Print :CFBundleExecutable", filepath.Join(app, "Contents", "Info.plist"))
	return filepath.Join(app, "Contents", "MacOS", strings.TrimSpace(out))
}

func isMachO(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	var b [4]byte
	if _, err := io.ReadFull(f, b[:]); err != nil {
		return false
	}
	switch binary.BigEndian.Uint32(b[:]) {
	case 0xfeedface, 0xfeedfacf, 0xcefaedfe, 0xcffaedfe, 0xcafebabe, 0xbebafeca:
		return !bytes.Equal(b[:], []byte{0xca, 0xfe, 0xba, 0xbe}) || isFatMachO(f)
	}
	return false
}

// isFatMachO tells a universal binary from a Java class file (same magic):
// a fat header's arch count is small.
func isFatMachO(f *os.File) bool {
	var n [4]byte
	if _, err := io.ReadFull(f, n[:]); err != nil {
		return false
	}
	return binary.BigEndian.Uint32(n[:]) < 20
}

func hardenedRuntime(p string) bool {
	out, _ := run(30*time.Second, "/usr/bin/codesign", "-dv", p)
	return strings.Contains(out, "(runtime)")
}

// withEntitlement writes the app's current entitlements plus key (true) to a
// temporary plist.
func withEntitlement(app, key string) (string, error) {
	f, err := os.CreateTemp("", "outboard-ent-*.plist")
	if err != nil {
		return "", err
	}
	f.Close()
	out, _ := run(30*time.Second, "/usr/bin/codesign", "-d", "--entitlements", "-", "--xml", app)
	if i := strings.Index(out, "<?xml"); i >= 0 {
		os.WriteFile(f.Name(), []byte(out[i:]), 0o600)
	} else {
		os.WriteFile(f.Name(), []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict/></plist>
`), 0o600)
	}
	run(10*time.Second, "/usr/libexec/PlistBuddy", "-c", "Delete :"+key, f.Name())
	if o, err := run(10*time.Second, "/usr/libexec/PlistBuddy", "-c", "Add :"+key+" bool true", f.Name()); err != nil {
		os.Remove(f.Name())
		return "", fmt.Errorf("entitlements for %s: %s", app, o)
	}
	return f.Name(), nil
}

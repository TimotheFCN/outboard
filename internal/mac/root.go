// Package mac is the Mac-side half of outboard: it runs as
// `outboard mac <op>` over SSH (or under pueue for `exec`) and owns the
// on-disk state root. It never wraps Apple tools; it only manages
// workspaces, locks, job records and the pueue seam.
package mac

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"outboard/internal/jobs"
	"outboard/internal/proto"
)

// Root is the Mac state directory (default ~/.outboard, override with
// OUTBOARD_HOME to keep a dev instance away from the live one).
//
//	bin/<version>/outboard     side-by-side Mac binaries
//	state/layout               on-disk layout version
//	repos/<root-commit>.git    bare common repo per repository (shared by its copies)
//	ws/<client>/<key>/         one workspace: src/ (a linked worktree), manifest, meta.json, lock.json
//	jobs/<id>.json             job records (0600)
//	secrets/<id>               per-job secrets, unlinked by the wrapper on read
//	pueue/pueue.yml, data/     outboard's own pueued profile
//	run/pueue.sock             (short path: macOS caps sun_path at 104 bytes)
type Root struct {
	Dir string
}

func DefaultRootDir() string {
	if d := os.Getenv("OUTBOARD_HOME"); d != "" {
		return d
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".outboard")
}

func (r Root) Path(parts ...string) string {
	return filepath.Join(append([]string{r.Dir}, parts...)...)
}

// Open validates (or initialises) the layout version.
func Open(dir string) (Root, error) {
	r := Root{Dir: dir}
	for _, d := range []string{"state", "ws", "jobs", "secrets", "run", "pueue"} {
		if err := os.MkdirAll(r.Path(d), 0o700); err != nil {
			return r, err
		}
	}
	lp := r.Path("state", "layout")
	b, err := os.ReadFile(lp)
	if errors.Is(err, os.ErrNotExist) {
		return r, os.WriteFile(lp, []byte(strconv.Itoa(proto.LayoutVersion)+"\n"), 0o600)
	}
	if err != nil {
		return r, err
	}
	if v, _ := strconv.Atoi(strings.TrimSpace(string(b))); v != proto.LayoutVersion {
		return r, &proto.Error{Code: proto.ErrLayoutMismatch,
			Message: fmt.Sprintf("state at %s has layout %d, this binary (%s) supports %d", dir, v, proto.Version, proto.LayoutVersion),
			Hint:    "upgrade every Linux client to a release with the same layout, or run `outboard setup --migrate`"}
	}
	return r, nil
}

func (r Root) Hello() proto.Hello {
	return proto.Hello{
		Version:       proto.Version,
		Layout:        proto.LayoutVersion,
		Root:          r.Dir,
		CaseSensitive: caseSensitive(r.Path("ws")),
		BootSession:   BootSession(),
		Rsync:         RsyncBin(),
	}
}

func (r Root) Pueue() *jobs.Pueue {
	return &jobs.Pueue{Bin: findBin("pueue"), Config: r.Path("pueue", "pueue.yml")}
}

// SocketPath is where outboard's pueued listens.
func (r Root) SocketPath() string { return r.Path("run", "pueue.sock") }

// BootSession changes on every boot; locks from a previous boot are void.
func BootSession() string {
	if s := sysctlString("kern.bootsessionuuid"); s != "" {
		return s
	}
	if b, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		return strings.TrimSpace(string(b))
	}
	return "unknown-boot"
}

func caseSensitive(dir string) bool {
	f, err := os.CreateTemp(dir, ".case-probe-")
	if err != nil {
		return false
	}
	name := f.Name()
	f.Close()
	defer os.Remove(name)
	upper := filepath.Join(filepath.Dir(name), strings.ToUpper(filepath.Base(name)))
	_, err = os.Stat(upper)
	return err != nil
}

// binDirs is the curated search path. Non-interactive SSH sessions get a
// minimal PATH where /usr/bin/rsync is openrsync, so never rely on PATH.
var binDirs = []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin"}

func findBin(name string) string {
	for _, d := range binDirs {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return name
}

// RsyncBin returns Homebrew rsync; openrsync lacks options we depend on.
func RsyncBin() string {
	for _, p := range []string{"/opt/homebrew/bin/rsync", "/usr/local/bin/rsync"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return findBin("rsync")
}

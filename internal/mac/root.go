// Package mac is outboard's work on the Mac: the copies of worktrees, the
// jobs that run in them, the service that supervises both, and the small
// protections that let many agents share one machine.
package mac

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"outboard/internal/proto"
)

// Root is outboard's directory on the Mac: ~/.outboard, or OUTBOARD_HOME for
// a separate instance (development, tests).
//
//	bin/<version>/outboard      Mac binaries, one per client version in use
//	copies/<client>/<key>/      the copy of one worktree, and its bookkeeping
//	git/<root commit>.git       history shared by the copies of a repository
//	jobs/<id>.{json,log,live}   job records, output, liveness locks
//	run/                        the service's socket, the screen and Safari locks
//	shims/                      xcodebuild, swift, cargo behind the memory guard
//	Outboard.app, agent/        the app that holds macOS's permissions
type Root struct{ Dir string }

func Open() (Root, error) {
	dir := os.Getenv("OUTBOARD_HOME")
	if dir == "" {
		dir = filepath.Join(Home(), ".outboard")
	}
	r := Root{Dir: dir}
	for _, d := range []string{"copies", "git", "jobs", "run"} {
		if err := os.MkdirAll(r.Path(d), 0o700); err != nil {
			return r, err
		}
	}
	return r, nil
}

func (r Root) Path(parts ...string) string {
	return filepath.Join(append([]string{r.Dir}, parts...)...)
}

// Suffix tells a second instance apart from the live one: "" for ~/.outboard.
func (r Root) Suffix() string {
	if r.Dir == filepath.Join(Home(), ".outboard") {
		return ""
	}
	h := sha256.Sum256([]byte(r.Dir))
	return "." + hex.EncodeToString(h[:4])
}

func (r Root) hello() *proto.Hello {
	return &proto.Hello{
		Version:     proto.Version,
		Rsync:       Rsync(),
		ReceivePack: Bin("git-receive-pack"),
	}
}

func Home() string {
	h, _ := os.UserHomeDir()
	return h
}

// Bin finds a tool: Homebrew's first, because a plain SSH session finds
// macOS's own (openrsync, an old git) or nothing.
func Bin(name string) string {
	for _, d := range []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		if p := filepath.Join(d, name); executable(p) {
			return p
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return name
}

func Rsync() string { return Bin("rsync") }

// Shell is the shell jobs get: agents write bash, and macOS's own is from 2007.
func Shell() string { return Bin("bash") }

// ToolPath is the PATH of jobs and, through ~/.bashrc, of every shell on the
// Mac: the memory guard first, then per-project tool versions, then the rest.
func (r Root) ToolPath() []string {
	h := Home()
	return []string{
		r.Path("shims"),
		filepath.Join(h, ".local/share/mise/shims"),
		filepath.Join(h, ".local/bin"),
		filepath.Join(h, ".cargo/bin"),
		filepath.Join(h, ".bun/bin"),
		"/opt/homebrew/opt/rustup/bin",
		"/opt/homebrew/bin", "/opt/homebrew/sbin", "/usr/local/bin",
		"/usr/bin", "/bin", "/usr/sbin", "/sbin",
	}
}

func executable(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
}

func Exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func writeFile(path string, b []byte) error {
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Lock takes an exclusive lock on a file, released by unlock or by the
// process ending, however it ends. Without wait it returns nil when taken.
func Lock(path string, wait bool) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	for {
		err = syscall.Flock(int(f.Fd()), how)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, nil
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}

func FreeGB(dir string) float64 {
	var fs syscall.Statfs_t
	if syscall.Statfs(dir, &fs) != nil {
		return -1
	}
	return float64(fs.Bavail) * float64(fs.Bsize) / (1 << 30)
}

// output runs a command and returns its trimmed stdout.
func output(timeout time.Duration, name string, args ...string) (string, error) {
	c := exec.Command(name, args...)
	c.WaitDelay = time.Second
	t := time.AfterFunc(timeout, func() {
		if c.Process != nil {
			c.Process.Kill()
		}
	})
	defer t.Stop()
	b, err := c.Output()
	return strings.TrimSpace(string(b)), err
}

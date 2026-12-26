package mac

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"outboard/internal/proto"
)

const (
	copyAge    = 14 * 24 * time.Hour // unused copies and versions
	dormantAge = 3 * 24 * time.Hour  // unused copies that a new worktree may take over
	jobAge     = 7 * 24 * time.Hour  // records and logs of ended jobs
	minFreeGB  = 50                  // below, the least recently used copies go
	jobIdle    = 24 * time.Hour      // running jobs nobody looked at any more
	simIdle    = 3 * time.Hour       // simulators booted outside Simlock
	threadIdle = 30 * time.Minute    // after a T3 thread was settled
	dialogIdle = time.Hour           // dialogs nobody answered
)

// housekeeping keeps the Mac usable without anyone looking after it. It only
// removes what nothing uses any more and what can be made again.
func (r Root) housekeeping() {
	var dialogs time.Time // since when there have been some
	for time.Sleep(time.Minute); ; time.Sleep(10 * time.Minute) {
		r.cleanJobs()
		r.cleanCopies()
		if r.Suffix() != "" {
			continue // the rest belongs to the whole Mac, so to the live instance
		}
		r.cleanVersions()
		r.cleanThreads()
		r.cleanSimulators()
		r.cleanDerivedData()
		r.closeDialogs(&dialogs)
		if changed, err := r.WrapT3(); changed || err != nil {
			did("T3 Code's service runs behind Outboard again from its next start (%v)", err)
		}
	}
}

func did(format string, a ...any) {
	fmt.Printf("%s "+format+"\n", append([]any{time.Now().Format(time.RFC3339)}, a...)...)
}

func age(path string) time.Duration {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return time.Since(st.ModTime())
}

func (r Root) cleanJobs() {
	for _, j := range r.Jobs() {
		looked := age(r.jobFile(j.ID, "live"))
		switch {
		case j.Running && looked > jobIdle:
			did("stopped job %s, not looked at for %s: %s", j.ID, jobIdle, firstLine(j.Command))
			r.cancel(j)
		case !j.Running && looked > jobAge:
			for _, ext := range []string{"json", "log", "live", "spec"} {
				os.Remove(r.jobFile(j.ID, ext))
			}
		}
	}
}

func (r Root) cleanCopies() {
	busy := r.busyDirs()
	copies := r.Copies()
	for i := len(copies) - 1; i >= 0; i-- { // least recently used first
		c := copies[i]
		idle := time.Since(c.used())
		if within(c.Tree(), busy) || idle < time.Hour || (idle < copyAge && FreeGB(r.Dir) > minFreeGB) {
			continue
		}
		gitDir := c.gitDir()
		if err := c.remove(); err == nil {
			did("removed the copy of %s (%s), unused for %s", c.Meta.Path, c.Meta.Client, idle.Round(time.Hour))
			if strings.HasPrefix(gitDir, r.Path("git")+"/") {
				os.RemoveAll(gitDir)
			}
		}
	}
}

func (r Root) cleanVersions() {
	current, _ := filepath.EvalSymlinks(filepath.Join(Home(), ".local/bin/outboard"))
	self, _ := os.Executable()
	bins, _ := filepath.Glob(r.Path("bin", "*", "outboard"))
	for _, b := range bins {
		if b != current && b != self && age(b) > copyAge {
			did("removed version %s", filepath.Base(filepath.Dir(b)))
			os.RemoveAll(filepath.Dir(b))
		}
	}
}

// ---- T3 threads ----

var (
	threadVar = regexp.MustCompile(` T3CODE_THREAD_ID=(\S+)`)
	homeVar   = regexp.MustCompile(` T3CODE_HOME=(\S+)`)
	shared    = regexp.MustCompile(`agent-device|simlock|(^|/)tmux\b`)
)

// cleanThreads stops what ended T3 threads left running on this Mac. T3 stamps
// every process an agent starts with the thread's id; one whose parent is gone
// (ppid 1), in a directory of its own, is a dev server or watcher that nobody
// will come back for. Installed apps and services run from / and are left be,
// and so are the daemons that other threads use too.
func (r Root) cleanThreads() {
	out, err := output(30*time.Second, "/bin/ps", "-xEww", "-o", "pid=,ppid=,command=")
	if err != nil {
		return
	}
	over := map[string]bool{}
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		m := threadVar.FindStringSubmatch(l)
		if len(f) < 3 || f[1] != "1" || m == nil || strings.HasPrefix(f[2], "/Applications/") {
			continue
		}
		if h := homeVar.FindStringSubmatch(l); h != nil && h[1] != filepath.Join(Home(), ".t3") {
			continue // another T3 server's, which this one knows nothing about
		}
		pid, _ := strconv.Atoi(f[0])
		if cwd := workingDir(pid); pid < 2 || cwd == "" || cwd == "/" || cwd == Home() {
			continue
		}
		command, _ := output(5*time.Second, "/bin/ps", "-ww", "-o", "command=", "-p", f[0])
		if shared.MatchString(command) {
			continue
		}
		if _, known := over[m[1]]; !known {
			over[m[1]] = threadOver(m[1])
		}
		if over[m[1]] {
			did("stopped %d, left by the ended thread %s: %s", pid, m[1], firstLine(command))
			for _, p := range descendants(pid) {
				syscall.Kill(p, syscall.SIGTERM)
			}
		}
	}
}

func workingDir(pid int) string {
	out, _ := output(10*time.Second, "/usr/sbin/lsof", "-a", "-d", "cwd", "-Fn", "-p", strconv.Itoa(pid))
	for _, l := range strings.Split(out, "\n") {
		if d, ok := strings.CutPrefix(l, "n"); ok {
			return d
		}
	}
	return ""
}

func descendants(root int) []int {
	out, _ := output(10*time.Second, "/bin/ps", "-axo", "pid=,ppid=")
	children := map[int][]int{}
	for _, l := range strings.Split(out, "\n") {
		var pid, ppid int
		if n, _ := fmt.Sscan(l, &pid, &ppid); n == 2 {
			children[ppid] = append(children[ppid], pid)
		}
	}
	all := []int{root}
	for i := 0; i < len(all); i++ {
		all = append(all, children[all[i]]...)
	}
	return all
}

type t3Thread struct {
	Title             string
	Settled, Archived bool
	ActiveRunID       *string
	UpdatedAt         time.Time
	gone              bool
}

// showThread asks T3 about a thread; nil when it can't tell.
func showThread(id string) *t3Thread {
	out, _ := output(20*time.Second, filepath.Join(Home(), ".local/bin/t3"), "thread", "show", id, "--json")
	var v struct{ Thread *t3Thread }
	if json.Unmarshal([]byte(out), &v) == nil && v.Thread != nil {
		return v.Thread
	}
	if strings.HasPrefix(out, "Thread ") && strings.Contains(out, "is no longer available") {
		return &t3Thread{gone: true}
	}
	return nil
}

// threadOver reports a thread that was deleted, or settled or archived a while
// ago. When in doubt, it isn't.
func threadOver(id string) bool {
	t := showThread(id)
	return t != nil && (t.gone || (t.Settled || t.Archived) && t.ActiveRunID == nil && time.Since(t.UpdatedAt) > threadIdle)
}

// ---- simulators, Xcode's caches ----

// cleanSimulators shuts down simulators that were booted by hand and forgotten:
// each holds 2 to 4 GB. Simlock's own live in another device set, and it looks
// after them itself.
func (r Root) cleanSimulators() {
	out, err := output(30*time.Second, "/usr/bin/xcrun", "simctl", "list", "devices", "booted", "-j")
	if err != nil {
		return
	}
	var v struct {
		Devices map[string][]struct {
			UDID, Name string
			LastUsedAt time.Time
		}
	}
	json.Unmarshal([]byte(out), &v)
	claimed := map[string]time.Time{} // by agent-device sessions
	files, _ := filepath.Glob(filepath.Join(Home(), ".agent-device/device-claims/*.json"))
	for _, f := range files {
		var c struct {
			Device      struct{ ID string }
			UpdatedAtMs int64
		}
		b, _ := os.ReadFile(f)
		json.Unmarshal(b, &c)
		claimed[c.Device.ID] = time.UnixMilli(c.UpdatedAtMs)
	}
	procs, _ := output(10*time.Second, "/bin/ps", "-axww", "-o", "command=")
	for _, ds := range v.Devices {
		for _, d := range ds {
			if d.LastUsedAt.IsZero() || time.Since(d.LastUsedAt) < simIdle || time.Since(claimed[d.UDID]) < simIdle || drives(procs, d.UDID) {
				continue
			}
			did("shut down simulator %s (%s), unused for %s", d.Name, d.UDID, time.Since(d.LastUsedAt).Round(time.Minute))
			output(time.Minute, "/usr/bin/xcrun", "simctl", "shutdown", d.UDID)
		}
	}
}

// drives reports a tool working with a simulator: a test run, a log stream.
// The simulator's own processes name it too, by its files.
func drives(procs, udid string) bool {
	for _, l := range strings.Split(procs, "\n") {
		if strings.Contains(l, udid) && !strings.Contains(l, "/CoreSimulator/") && !strings.HasPrefix(l, "launchd_sim") {
			return true
		}
	}
	return false
}

// cleanDerivedData removes Xcode's build products of projects that no longer
// exist, a gigabyte or more for each deleted worktree.
func (r Root) cleanDerivedData() {
	dirs, _ := filepath.Glob(filepath.Join(Home(), "Library/Developer/Xcode/DerivedData/*/info.plist"))
	for _, p := range dirs {
		project, err := output(5*time.Second, "/usr/bin/plutil", "-extract", "WorkspacePath", "raw", "-o", "-", p)
		if err == nil && filepath.IsAbs(project) && !Exists(project) && age(filepath.Dir(p)) > time.Hour {
			did("removed the build products of %s, which is gone", project)
			os.RemoveAll(filepath.Dir(p))
		}
	}
}

// ---- dialogs ----

// closeDialogs closes system dialogs that nobody answers. They sit in the
// middle of the screen, where they cover the apps agents look at and catch
// their clicks. Nothing is granted; what asked may ask again.
func (r Root) closeDialogs(since *time.Time) {
	ds, err := r.Dialogs()
	if err != nil || len(ds) == 0 {
		*since = time.Time{}
		return
	}
	if since.IsZero() {
		*since = time.Now()
	}
	if time.Since(*since) < dialogIdle {
		return
	}
	for i := 0; i < 20 && len(ds) > 0; i++ { // closing one shows the next
		*since = time.Time{}
		did("closed a dialog nobody answered: %s: %s", ds[0].Owner, strings.Join(ds[0].Texts, " "))
		output(5*time.Second, "/usr/bin/sudo", "-n", "/bin/kill", "-9", strconv.Itoa(ds[0].PID))
		time.Sleep(2 * time.Second)
		ds, _ = r.Dialogs()
	}
}

// ---- T3 Code's service ----

const T3Label = "com.t3tools.t3code.service"

func T3Plist() string { return filepath.Join(Home(), "Library/LaunchAgents", T3Label+".plist") }

var t3Args = regexp.MustCompile(`(<key>ProgramArguments</key>\s*<array>\s*)(<string>[^<]+</string>\s*<string>__service-launcher</string>)`)

// wrapT3 makes a T3 service definition start T3 through Outboard.app.
func wrapT3(plist, app string) string {
	return t3Args.ReplaceAllString(plist, "${1}<string>"+app+"</string>\n    <string>run</string>\n    ${2}")
}

// WrapT3 has T3 Code's service start behind Outboard.app, so that agents on
// the Mac have its permissions: macOS asks about whatever launchd started.
// T3's own updates keep this; `t3 service install` writes the file anew, so
// the service looks again now and then. It counts from T3's next start.
func (r Root) WrapT3() (changed bool, err error) {
	b, err := os.ReadFile(T3Plist())
	if err != nil {
		return false, nil // no T3 here
	}
	if !Exists(r.AppExec()) || strings.Contains(string(b), "<string>"+r.AppExec()+"</string>") {
		return false, nil
	}
	w := wrapT3(string(b), r.AppExec())
	if w == string(b) {
		return false, proto.Errorf(proto.Internal, "%s has a form outboard doesn't know", T3Plist())
	}
	tmp := T3Plist() + ".outboard"
	if err := os.WriteFile(tmp, []byte(w), 0o644); err != nil {
		return false, err
	}
	return true, os.Rename(tmp, T3Plist())
}

// T3Wrapped reports whether the T3 Code that runs now is behind Outboard.
func (r Root) T3Wrapped() bool {
	out, _ := output(5*time.Second, "/bin/launchctl", "print", fmt.Sprintf("gui/%d/%s", os.Getuid(), T3Label))
	return strings.Contains(out, "program = "+r.AppExec())
}

// T3Working lists the T3 threads whose agents are doing something right now.
func (r Root) T3Working() []string {
	out, _ := output(30*time.Second, "/bin/ps", "-xEww", "-o", "command=")
	seen := map[string]bool{}
	var busy []string
	for _, m := range threadVar.FindAllStringSubmatch(out, -1) {
		if seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		if t := showThread(m[1]); t != nil && t.ActiveRunID != nil {
			busy = append(busy, t.Title)
		}
	}
	return busy
}

package mac

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"syscall"
	"time"
)

// CuratedPath is the only PATH jobs see. pueue captures the caller's
// (minimal SSH) environment, so nothing is inherited.
var CuratedPath = []string{
	"/opt/homebrew/bin", "/opt/homebrew/sbin", "/usr/local/bin",
	"/usr/bin", "/bin", "/usr/sbin", "/sbin",
}

// JobShell is the shell jobs and `--sh` scripts use: Homebrew bash 5.
// Agents write bash; macOS's /bin/bash is 3.2 (2007) and its default login
// shell is zsh, both of which make agent-written commands fail.
func JobShell() string {
	if _, err := os.Stat("/opt/homebrew/bin/bash"); err == nil {
		return "/opt/homebrew/bin/bash"
	}
	return "/bin/bash"
}

// BuildEnv assembles a job's environment from scratch.
//
// It must be identical from one job to the next: Xcode hashes the whole
// environment into its build plan, so any per-job value (job id, a per-job
// TMPDIR, the workspace path) would force a re-plan of several seconds on
// every warm build in a shared xcslot slot. Per-job facts live in the job
// record instead ($OUTBOARD_ROOT/jobs/<id>.json); the job runs in its copy.
func (r Root) BuildEnv(j *JobRecord, secrets map[string]string) ([]string, error) {
	home := os.Getenv("HOME")
	user := os.Getenv("USER")
	if user == "" {
		user = filepath.Base(home)
	}
	path := append([]string{}, CuratedPath...)
	// rustup's proxies (cargo, rustc) honour rust-toolchain.toml per project.
	// Homebrew's rustup keeps them out of /opt/homebrew/bin.
	for _, d := range []string{filepath.Join(home, ".cargo", "bin"), "/opt/homebrew/opt/rustup/bin"} {
		if dirExists(d) {
			path = append([]string{d}, path...)
		}
	}
	// mise shims resolve per-project tool versions (.node-version, pnpm via
	// corepack + packageManager) from the job's working directory.
	if shims := filepath.Join(home, ".local", "share", "mise", "shims"); dirExists(shims) {
		path = append([]string{shims}, path...)
	}
	tmp := r.Path("tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return nil, err
	}
	env := map[string]string{
		"HOME":    home,
		"USER":    user,
		"LOGNAME": user,
		"SHELL":   JobShell(),
		"LANG":    "en_US.UTF-8",
		"LC_ALL":  "en_US.UTF-8",
		"TMPDIR":  tmp + "/",
		"TERM":    "dumb",

		"OUTBOARD_ROOT": r.Dir,
		"OUTBOARD_LANE": j.Spec.Lane,
		// Simlock (the simulator owner) keeps leased simulators in its own
		// device set; plain `xcrun simctl` cannot see them without
		// `--set "$OUTBOARD_SIM_SET"`.
		"OUTBOARD_SIM_SET": filepath.Join(home, ".simlock", "devices", "ios"),
		"NO_COLOR":         "1",
		// Jobs have no terminal: tell tools not to prompt (pnpm, expo,
		// corepack) instead of hanging until cancelled.
		"CI":                              "1",
		"COREPACK_ENABLE_DOWNLOAD_PROMPT": "0",
	}
	if j.WSDir != "" {
		ws := Workspace{Root: r, Dir: j.WSDir}
		// A persistent per-repository cache dir shared by all worktrees of
		// the repo, e.g. CARGO_TARGET_DIR=$OUTBOARD_REPO_CACHE/cargo-target
		// (Cargo locks it itself). Stable per repo, like xcslot's slots.
		if m, err := ws.ReadMeta(); err == nil {
			if c := r.RepoCache(m.RepoID); c != "" {
				env["OUTBOARD_REPO_CACHE"] = c
			}
		}
	}
	if j.Spec.Xcode != "" {
		x, err := ResolveXcode(j.Spec.Xcode)
		if err != nil {
			return nil, err
		}
		env["DEVELOPER_DIR"] = x.Developer
	}
	for k, v := range j.Spec.Env {
		env[k] = v
	}
	if p, ok := j.Spec.Env["PATH_PREPEND"]; ok {
		path = append(filepath.SplitList(p), path...)
		delete(env, "PATH_PREPEND")
	}
	env["PATH"] = joinPath(path)
	for k, v := range secrets {
		env[k] = v
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		if v != "" {
			out = append(out, k+"="+v)
		}
	}
	sort.Strings(out)
	return out, nil
}

func envName(k string) string {
	b := []byte(k)
	for i, c := range b {
		switch {
		case c >= 'a' && c <= 'z':
			b[i] = c - 32
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		default:
			b[i] = '_'
		}
	}
	return string(b)
}

func joinPath(p []string) string {
	s := ""
	for i, d := range p {
		if i > 0 {
			s += ":"
		}
		s += d
	}
	return s
}

// takeSecrets reads and immediately unlinks the per-job secret file.
func (r Root) takeSecrets(id string) (map[string]string, error) {
	p := r.Path("secrets", id)
	b, err := os.ReadFile(p)
	os.Remove(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m map[string]string
	return m, json.Unmarshal(b, &m)
}

// Exec is the wrapper pueue runs. It stays in pueue's per-task process
// group (pueue kills the whole group), records that group for cancel,
// runs the command with a curated environment, and releases the workspace
// lock however the command ends. It returns the command's exit code.
func (r Root) Exec(id string) int {
	j, err := r.ReadJob(id)
	if err != nil {
		fmt.Fprintln(os.Stderr, "outboard exec:", err)
		return 127
	}
	release := func() {
		if j.WSDir != "" {
			ws := Workspace{Root: r, Dir: j.WSDir}
			ws.Lock().ReleaseJob(j.ID)
			ws.Touch()
		}
	}
	defer release()

	finish := func(o WrapperOutcome) int {
		o.Ended = time.Now().UTC()
		r.updateJob(id, func(x *JobRecord) { x.Wrapper = &o })
		return o.ExitCode
	}
	if j.Cancelled {
		return finish(WrapperOutcome{ExitCode: 130, Error: "cancelled before start"})
	}

	secrets, err := r.takeSecrets(id)
	if err != nil {
		fmt.Fprintln(os.Stderr, "outboard exec: secrets:", err)
		return finish(WrapperOutcome{ExitCode: 127, Error: err.Error()})
	}
	env, err := r.BuildEnv(j, secrets)
	if err != nil {
		fmt.Fprintln(os.Stderr, "outboard exec:", err)
		return finish(WrapperOutcome{ExitCode: 127, Error: err.Error()})
	}

	pgid, _ := syscall.Getpgid(0)
	// Only record a group pueue created for this task (our pid or our sh
	// parent's pid); never one shared with pueued.
	if pgid == os.Getpid() || pgid == os.Getppid() {
		r.updateJob(id, func(x *JobRecord) { x.PGID = pgid })
	}

	argv := j.Spec.Argv
	if j.Spec.Shell {
		argv = []string{JobShell(), "-c", j.Spec.Argv[0]}
	}
	bin := argv[0]
	if filepath.Base(bin) == bin {
		if p := lookIn(bin, env); p != "" {
			bin = p
		}
	}
	if j.Dir != "" {
		if _, err := os.Stat(j.Dir); err != nil {
			fmt.Fprintf(os.Stderr, "outboard exec: working directory %s: %v\n", j.Dir, err)
			return finish(WrapperOutcome{ExitCode: 127, Error: err.Error()})
		}
	}
	fmt.Fprintf(os.Stderr, "[outboard] job %s lane=%s dir=%s\n", j.ID, j.Spec.Lane, j.Dir)

	cmd := exec.Command(bin, argv[1:]...)
	cmd.Args[0] = argv[0]
	cmd.Env, cmd.Dir = env, j.Dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, os.Stdout, os.Stderr

	// The child shares our process group, so group signals reach it
	// directly; we only need to survive them long enough to record the
	// outcome and release the lock.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(sigs)
	go func() {
		for range sigs {
		}
	}()

	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "outboard exec:", err)
		return finish(WrapperOutcome{ExitCode: 127, Error: err.Error()})
	}
	err = cmd.Wait()
	o := WrapperOutcome{}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			o.Signal = ws.Signal().String()
			o.ExitCode = 128 + int(ws.Signal())
		} else {
			o.ExitCode = ee.ExitCode()
		}
	default:
		o.ExitCode, o.Error = 127, err.Error()
	}
	return finish(o)
}

func lookIn(name string, env []string) string {
	for _, kv := range env {
		if len(kv) > 5 && kv[:5] == "PATH=" {
			for _, d := range filepath.SplitList(kv[5:]) {
				p := filepath.Join(d, name)
				if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
					return p
				}
			}
		}
	}
	return ""
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// RepoCache returns (and creates) the per-repository cache dir, or "" for
// repositories without commits.
func (r Root) RepoCache(repoID string) string {
	if repoID == "" {
		return ""
	}
	c := r.Path("cache", "repo", repoID)
	if os.MkdirAll(c, 0o700) != nil {
		return ""
	}
	return c
}

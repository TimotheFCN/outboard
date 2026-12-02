// Package cli implements the agent-facing command surface. It stays small
// on purpose: transport, workspaces, lanes, job lifecycle, retrieval. It
// never mirrors flags of the tools it runs (xcodebuild, simctl, peekaboo...).
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"outboard/internal/client"
	"outboard/internal/host"
	"outboard/internal/locks"
	"outboard/internal/mac"
	"outboard/internal/proto"
	"outboard/internal/pull"
)

// Exit codes agents can branch on (details are always in --json output).
const (
	ExitOK          = 0
	ExitFailed      = 1  // command error, or the job failed
	ExitUsage       = 2  // bad invocation
	ExitStillActive = 3  // wait timed out; job still queued/running
	ExitUnreachable = 69 // Mac offline: do not retry
	ExitBusy        = 75 // worktree locked by another job
	ExitInterrupted = 130
)

const usage = `outboard: run Mac work from Linux (transport, lanes, job lifecycle)

Workspace & execution
  sync                         mirror this worktree to its copy on the Mac
  run [flags] -- CMD [ARGS]    sync, then queue CMD in a lane; prints the job
Jobs
  jobs                         list jobs (this client by default; --all)
  logs JOB [--tail N|--full|--follow]
  wait JOB [--timeout 10m]     exit 0 succeeded, 1 failed, 3 still running
  cancel JOB                   stop the job (process group) and free the lock
  forward PORT[:MACPORT]...     keep Mac localhost:MACPORT -> this machine's PORT (Metro, dev servers), reconnecting
Retrieval
  pull PATH [DEST]             fetch a build output from this worktree's copy
  pull --patch [--from DIR]    3-way apply Mac-side source changes; refuses on conflict
Host
  status                       lanes, locks, disk, memory, Xcodes
  doctor [--no-screenshot]     read-only health check (real gui-lane screenshot for TCC)
  setup [--check]              bring the Mac to the documented state; lists human-only steps
  prompts [--shots] [--open] [--dismiss]
                               permission/password dialogs on the Mac's screen, and the
                               System Settings switch that settles each (they can't be clicked remotely)
  upgrade TOOL [--check] [--keep] [--rollback] [--manifest FILE]
                               upgrade one pinned tool, smoke-test, pin it or roll back
                               (FILE: outboard's manifests/versions.json, patched on success)
  prune [--dry-run]            evict idle/deleted-worktree copies, old jobs and binaries
  install-remote               upload the Mac binary matching this version
  mac sign APP.app...          on the Mac: re-sign an app with the stable local dev identity,
                               so its permissions survive rebuilds
  version

Global flags: --json (or OUTBOARD_JSON=1) for machine-readable output.
Lanes: heavy (1: builds, VMs later), light (4: quick tasks), gui (1: Safari, desktop apps, screenshots).
`

type app struct {
	json   bool
	out    io.Writer
	cfg    *client.Config
	t      client.Transport
	client string
}

// Main runs the CLI and returns the process exit code.
func Main(args []string) int {
	if len(args) > 0 && args[0] == "mac" {
		return macMain(args[1:])
	}
	a := &app{out: os.Stdout, json: os.Getenv("OUTBOARD_JSON") == "1"}
	var rest []string
	for i, x := range args {
		if x == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		if x == "--json" {
			a.json = true
			continue
		}
		rest = append(rest, x)
	}
	if len(rest) == 0 || rest[0] == "help" || rest[0] == "-h" || rest[0] == "--help" {
		fmt.Fprint(os.Stderr, usage)
		if len(rest) == 0 {
			return ExitUsage
		}
		return ExitOK
	}
	cmd, rest := rest[0], rest[1:]
	if cmd == "version" || cmd == "--version" || cmd == "-V" {
		return a.emit(map[string]any{"version": proto.Version, "layout": proto.LayoutVersion}, nil)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	if a.cfg, err = client.LoadConfig(); err != nil {
		return a.fail(proto.Errorf(proto.ErrBadRequest, "%v", err))
	}
	a.t = client.NewTransport(a.cfg)
	if a.client, err = a.cfg.ClientID(); err != nil {
		return a.fail(err)
	}
	switch cmd {
	case "sync":
		return a.cmdSync(ctx, rest)
	case "run":
		return a.cmdRun(ctx, rest)
	case "jobs":
		return a.cmdJobs(ctx, rest)
	case "logs":
		return a.cmdLogs(ctx, rest)
	case "wait":
		return a.cmdWait(ctx, rest)
	case "cancel":
		return a.cmdCancel(ctx, rest)
	case "pull":
		return a.cmdPull(ctx, rest)
	case "status":
		return a.cmdStatus(ctx, rest)
	case "forward":
		return a.cmdForward(ctx, rest)
	case "install-remote":
		if err := client.AutoInstall(ctx, a.t); err != nil {
			return a.fail(err)
		}
		var h proto.Hello
		c, err := client.Dial(ctx, a.t, "hello")
		if err != nil {
			return a.fail(err)
		}
		h = c.Hello
		c.Close()
		return a.emit(h, func() { fmt.Fprintf(a.out, "installed outboard %s on %s (%s)\n", h.Version, a.t.Describe(), h.Root) })
	case "setup", "doctor":
		return a.cmdHost(ctx, cmd, rest)
	case "prompts":
		return a.cmdPrompts(ctx, rest)
	case "upgrade":
		return a.cmdUpgrade(ctx, rest)
	case "prune":
		return a.cmdPrune(ctx, rest)
	}
	fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
	return ExitUsage
}

func macMain(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: outboard mac <op>")
		return ExitUsage
	}
	if args[0] == "exec" {
		fs := flag.NewFlagSet("exec", flag.ContinueOnError)
		job := fs.String("job", "", "job id")
		if fs.Parse(args[1:]) != nil || *job == "" {
			return ExitUsage
		}
		root, err := mac.Open(mac.DefaultRootDir())
		if err != nil {
			fmt.Fprintln(os.Stderr, "outboard exec:", err)
			return 127
		}
		return root.Exec(*job)
	}
	if args[0] == "init-dev" {
		return initDev(args[1:])
	}
	if args[0] == "prune-auto" {
		return mac.AutoPrune()
	}
	if args[0] == "prune-loop" { // a service of the outboard agent
		for {
			mac.AutoPrune()
			time.Sleep(6 * time.Hour)
		}
	}
	if args[0] == "sign" {
		return signMain(args[1:])
	}
	if args[0] == "setup" || args[0] == "doctor" || args[0] == "upgrade" || args[0] == "prompts" {
		return host.Serve(args[0], os.Stdin, os.Stdout)
	}
	return mac.Serve(args[0], os.Stdin, os.Stdout)
}

// signMain is `outboard mac sign [--json] APP...`, run on the Mac itself
// (a T3 session there, or a job): see host.SignApp.
func signMain(args []string) int {
	asJSON := os.Getenv("OUTBOARD_JSON") == "1"
	var apps []string
	for _, x := range args {
		if x == "--json" {
			asJSON = true
			continue
		}
		apps = append(apps, x)
	}
	if len(apps) == 0 {
		fmt.Fprintln(os.Stderr, "usage: outboard mac sign [--json] APP.app...")
		return ExitUsage
	}
	var res []*host.SignResult
	for _, p := range apps {
		r, err := host.SignApp(p)
		if err != nil {
			fmt.Fprintln(os.Stderr, "outboard mac sign:", err)
			return ExitFailed
		}
		res = append(res, r)
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.Encode(res)
		return ExitOK
	}
	for _, r := range res {
		fmt.Printf("signed %s (%d nested) with %s\n  requirement: %s\n", r.Path, len(r.Nested), r.Identity, r.Requirement)
		if len(r.Added) > 0 {
			fmt.Printf("  added entitlements: %s (embedded frameworks under hardened runtime)\n", strings.Join(r.Added, ", "))
		}
	}
	return ExitOK
}

// emit prints v as JSON, or calls human for text output.
func (a *app) emit(v any, human func()) int {
	if a.json || human == nil {
		enc := json.NewEncoder(a.out)
		enc.SetIndent("", "  ")
		enc.Encode(v)
	} else {
		human()
	}
	return ExitOK
}

func (a *app) fail(err error) int {
	var pe *proto.Error
	if !errors.As(err, &pe) {
		var be *locks.BusyError
		if errors.As(err, &be) {
			pe = &proto.Error{Code: proto.ErrWorkspaceBusy, Message: be.Error(), Retry: true}
		} else {
			pe = &proto.Error{Code: proto.ErrInternal, Message: err.Error()}
		}
	}
	if a.json {
		json.NewEncoder(a.out).Encode(map[string]any{"error": pe})
	} else {
		fmt.Fprintln(os.Stderr, "outboard:", pe.Error())
	}
	switch pe.Code {
	case proto.ErrUnreachable:
		return ExitUnreachable
	case proto.ErrWorkspaceBusy:
		return ExitBusy
	case proto.ErrBadRequest:
		return ExitUsage
	case proto.ErrInterrupted:
		return ExitInterrupted
	}
	return ExitFailed
}

func (a *app) worktree(path string) (*client.Worktree, *client.RepoConfig, error) {
	if path == "" {
		path, _ = os.Getwd()
	}
	wt, err := client.FindWorktree(path)
	if err != nil {
		return nil, nil, proto.Errorf(proto.ErrBadRequest, "%v", err)
	}
	rc, err := client.LoadRepoConfig(wt.Root)
	if err != nil {
		return nil, nil, proto.Errorf(proto.ErrBadRequest, "%v", err)
	}
	return wt, rc, nil
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}

func (a *app) cmdSync(ctx context.Context, args []string) int {
	fs := newFlags("sync")
	path := fs.String("C", "", "worktree (default: current directory)")
	if fs.Parse(args) != nil {
		return ExitUsage
	}
	wt, rc, err := a.worktree(*path)
	if err != nil {
		return a.fail(err)
	}
	res, err := client.Sync(ctx, a.t, a.client, wt, rc, client.SyncOptions{})
	if err != nil {
		return a.fail(err)
	}
	return a.emit(res, func() { a.printSync(res) })
}

func (a *app) printSync(r *client.SyncOutcome) {
	seed := ""
	if r.Seeded != "" {
		seed = ", seeded from " + r.Seeded
	}
	files := "files"
	if r.Files == 1 {
		files = "file"
	}
	fmt.Fprintf(a.out, "synced %d %s (%d transferred, %d deleted%s) in %dms -> %s\n",
		r.Files, files, r.Transferred, r.Deleted, seed, r.Timing.Total, r.Dir)
	for _, s := range r.Skipped {
		fmt.Fprintf(a.out, "  skipped %s: %s\n", s.Path, s.Reason)
	}
}

func (a *app) cmdRun(ctx context.Context, args []string) int {
	fs := newFlags("run")
	lane := fs.String("lane", "", "heavy | light | gui (default: repo config, else light)")
	path := fs.String("C", "", "worktree (default: current directory)")
	noSync := fs.Bool("no-sync", false, "do not transfer; run against the copy as last synced")
	host := fs.Bool("host", false, "host-level command: no worktree, no lock, runs in the Mac home")
	xcode := fs.String("xcode", "", "Xcode version for DEVELOPER_DIR (default: repo config)")
	cwd := fs.String("cwd", "", "working directory relative to the worktree root")
	label := fs.String("label", "", "free-form label")
	sh := fs.Bool("sh", false, "treat the command as one bash script (bash -c; Homebrew bash 5 on the Mac)")
	wait := fs.Duration("wait", 0, "wait up to this long, then print the log tail and exit with the job's code")
	follow := fs.Bool("follow", false, "stream output until the job ends and exit with its code")
	var envs, secretEnvs, metas multi
	fs.Var(&envs, "env", "K=V for the job (repeatable; not for secrets)")
	fs.Var(&secretEnvs, "secret-env", "NAME: pass $NAME from this environment as a secret (repeatable)")
	fs.Var(&metas, "meta", "k=v metadata recorded with the job (not exported: the env stays identical across jobs so warm Xcode builds do not re-plan)")
	if fs.Parse(args) != nil {
		return ExitUsage
	}
	argv := fs.Args()
	if len(argv) > 0 && argv[0] == "--" {
		argv = argv[1:]
	}
	if len(argv) == 0 {
		fmt.Fprintln(os.Stderr, "usage: outboard run [flags] -- CMD [ARGS...]")
		return ExitUsage
	}
	if *sh && len(argv) > 1 {
		argv = []string{strings.Join(argv, " ")}
	}
	spec := &proto.JobSpec{Lane: *lane, Argv: argv, Shell: *sh, Cwd: *cwd, Xcode: *xcode, Label: *label}
	var err error
	if spec.Env, err = kv(envs); err != nil {
		return a.fail(err)
	}
	if spec.Meta, err = kv(metas); err != nil {
		return a.fail(err)
	}
	for _, name := range secretEnvs {
		v, ok := os.LookupEnv(name)
		if !ok {
			return a.fail(proto.Errorf(proto.ErrBadRequest, "--secret-env %s: not set in this environment", name))
		}
		if spec.Secrets == nil {
			spec.Secrets = map[string]string{}
		}
		spec.Secrets[name] = v
	}

	var job proto.JobInfo
	var syncRes *client.SyncOutcome
	if *host {
		if spec.Lane == "" {
			spec.Lane = proto.LaneLight
		}
		if _, err := client.Call(ctx, a.t, "run", proto.Request{Spec: spec}, &job); err != nil {
			return a.fail(err)
		}
	} else {
		wt, rc, err := a.worktree(*path)
		if err != nil {
			return a.fail(err)
		}
		if spec.Lane == "" {
			spec.Lane = rc.Lane
		}
		if spec.Lane == "" {
			spec.Lane = proto.LaneLight
		}
		if spec.Xcode == "" {
			spec.Xcode = rc.Xcode
		}
		opts := client.SyncOptions{Job: spec, SkipSync: *noSync}
		syncRes, err = a.syncWaitingForLock(ctx, wt, rc, opts, *wait)
		if err != nil {
			return a.fail(err)
		}
		job = *syncRes.Job
		syncRes.Job = nil // reported once, as "job"
	}
	if (*follow || *wait > 0) && !a.json {
		// The result comes much later; say what was queued right away.
		fmt.Fprintf(os.Stderr, "outboard: job %s queued in lane %s\n", job.ID, job.Lane)
	}

	if *follow {
		return a.follow(ctx, job)
	}
	if *wait > 0 {
		return a.waitAndReport(ctx, job.ID, *wait, syncRes, true)
	}
	out := map[string]any{"job": job}
	if syncRes != nil {
		out["sync"] = syncRes
	}
	return a.emit(out, func() {
		if syncRes != nil {
			a.printSync(syncRes)
		}
		fmt.Fprintf(a.out, "job %s queued in lane %s (%s)\n  outboard wait %s   outboard logs %s\n", job.ID, job.Lane, job.State, job.ID, job.ID)
	})
}

func kv(list []string) (map[string]string, error) {
	if len(list) == 0 {
		return nil, nil
	}
	m := map[string]string{}
	for _, e := range list {
		k, v, ok := strings.Cut(e, "=")
		if !ok || k == "" {
			return nil, proto.Errorf(proto.ErrBadRequest, "expected K=V, got %q", e)
		}
		m[k] = v
	}
	return m, nil
}

// jobExit maps a terminal job onto the CLI exit code.
func jobExit(j proto.JobInfo) int {
	switch {
	case j.State == proto.StateSucceeded:
		return ExitOK
	case !j.State.Terminal():
		return ExitStillActive
	}
	return ExitFailed
}

func (a *app) waitAndReport(ctx context.Context, id string, timeout time.Duration, syncRes *client.SyncOutcome, showLog bool) int {
	var job proto.JobInfo
	if _, err := client.Call(ctx, a.t, "wait", proto.Request{Job: id, Timeout: int(timeout.Seconds())}, &job); err != nil {
		return a.fail(err)
	}
	var logs mac.LogResult
	client.Call(ctx, a.t, "logs", proto.Request{Job: id, Lines: 80}, &logs)
	out := map[string]any{"job": job, "log_tail": logs.Output}
	if syncRes != nil {
		out["sync"] = syncRes
	}
	a.emit(out, func() {
		if !showLog {
			logs.Output = ""
		}
		fmt.Fprint(a.out, logs.Output)
		if !strings.HasSuffix(logs.Output, "\n") && logs.Output != "" {
			fmt.Fprintln(a.out)
		}
		fmt.Fprintf(a.out, "job %s: %s%s\n", job.ID, job.State, exitSuffix(job))
	})
	return jobExit(job)
}

func exitSuffix(j proto.JobInfo) string {
	if j.ExitCode != nil {
		return fmt.Sprintf(" (exit %d)", *j.ExitCode)
	}
	return ""
}

func (a *app) follow(ctx context.Context, job proto.JobInfo) int {
	c, err := client.Dial(ctx, a.t, "follow")
	if err != nil {
		return a.fail(err)
	}
	c.Send(proto.Request{Op: "follow", Job: job.ID})
	c.Stream(os.Stdout)
	c.Close()
	return a.waitAndReport(ctx, job.ID, 30*time.Second, nil, false)
}

func (a *app) cmdJobs(ctx context.Context, args []string) int {
	fs := newFlags("jobs")
	all := fs.Bool("all", false, "include jobs from other Linux clients")
	limit := fs.Int("limit", 20, "max jobs")
	if fs.Parse(args) != nil {
		return ExitUsage
	}
	req := proto.Request{Limit: *limit, ClientID: a.client}
	if *all {
		req.ClientID = ""
	}
	var list []proto.JobInfo
	if _, err := client.Call(ctx, a.t, "jobs", req, &list); err != nil {
		return a.fail(err)
	}
	if list == nil {
		list = []proto.JobInfo{}
	}
	return a.emit(list, func() {
		for _, j := range list {
			fmt.Fprintf(a.out, "%s  %-6s %-10s%s  %s\n", j.ID, j.Lane, j.State, exitSuffix(j), j.Command)
		}
	})
}

// parseJobArgs accepts flags before or after the job id.
func parseJobArgs(fs *flag.FlagSet, args []string) (string, bool) {
	var id string
	var flags []string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") && id == "" && (len(flags) == 0 || !needsValue(fs, flags[len(flags)-1])) {
			id = a
			continue
		}
		flags = append(flags, a)
	}
	if fs.Parse(flags) != nil || id == "" {
		fmt.Fprintf(os.Stderr, "usage: outboard %s JOB [flags]\n", fs.Name())
		return "", false
	}
	return id, true
}

func needsValue(fs *flag.FlagSet, f string) bool {
	if strings.Contains(f, "=") {
		return false
	}
	fl := fs.Lookup(strings.TrimLeft(f, "-"))
	if fl == nil {
		return false
	}
	_, isBool := fl.Value.(interface{ IsBoolFlag() bool })
	return !isBool
}

func (a *app) cmdLogs(ctx context.Context, args []string) int {
	fs := newFlags("logs")
	tail := fs.Int("tail", 200, "last N lines")
	full := fs.Bool("full", false, "entire log")
	follow := fs.Bool("follow", false, "stream until the job ends")
	id, ok := parseJobArgs(fs, args)
	if !ok {
		return ExitUsage
	}
	if *follow {
		return a.follow(ctx, proto.JobInfo{ID: id})
	}
	lines := *tail
	if *full {
		lines = 0
	}
	var r mac.LogResult
	if _, err := client.Call(ctx, a.t, "logs", proto.Request{Job: id, Lines: lines}, &r); err != nil {
		return a.fail(err)
	}
	return a.emit(r, func() {
		fmt.Fprint(a.out, r.Output)
		if r.Output != "" && !strings.HasSuffix(r.Output, "\n") {
			fmt.Fprintln(a.out)
		}
	})
}

func (a *app) cmdWait(ctx context.Context, args []string) int {
	fs := newFlags("wait")
	timeout := fs.Duration("timeout", 10*time.Minute, "give up after this long (max 30m); exit 3 if still active")
	id, ok := parseJobArgs(fs, args)
	if !ok {
		return ExitUsage
	}
	var job proto.JobInfo
	if _, err := client.Call(ctx, a.t, "wait", proto.Request{Job: id, Timeout: int(timeout.Seconds())}, &job); err != nil {
		return a.fail(err)
	}
	a.emit(job, func() { fmt.Fprintf(a.out, "job %s: %s%s\n", job.ID, job.State, exitSuffix(job)) })
	return jobExit(job)
}

func (a *app) cmdCancel(ctx context.Context, args []string) int {
	fs := newFlags("cancel")
	id, ok := parseJobArgs(fs, args)
	if !ok {
		return ExitUsage
	}
	var job proto.JobInfo
	if _, err := client.Call(ctx, a.t, "cancel", proto.Request{Job: id}, &job); err != nil {
		return a.fail(err)
	}
	return a.emit(job, func() { fmt.Fprintf(a.out, "job %s: %s\n", job.ID, job.State) })
}

func (a *app) cmdPull(ctx context.Context, args []string) int {
	fs := newFlags("pull")
	patch := fs.Bool("patch", false, "apply Mac-side source changes to this worktree")
	from := fs.String("from", "", "with --patch: directory where the build ran (default: the synced copy)")
	check := fs.Bool("check", false, "with --patch: report what would change, write nothing")
	showDiff := fs.Bool("diff", false, "with --patch: print the unified diff")
	path := fs.String("C", "", "worktree (default: current directory)")
	jobID := fs.String("job", "", "use the workspace of this job")
	if fs.Parse(reorder(fs, args)) != nil {
		return ExitUsage
	}
	wt, _, err := a.worktree(*path)
	if err != nil && (*patch || *jobID == "") {
		return a.fail(err)
	}
	key := ""
	if wt != nil {
		key = client.WorkspaceKey(a.client, wt)
	}
	if *jobID != "" {
		var j proto.JobInfo
		if _, err := client.Call(ctx, a.t, "job", proto.Request{Job: *jobID}, &j); err != nil {
			return a.fail(err)
		}
		key = j.Workspace
	}
	if *patch {
		var b mac.PatchBundle
		if _, err := client.Call(ctx, a.t, "patch", proto.Request{Workspace: key, From: *from}, &b); err != nil {
			return a.fail(err)
		}
		res, err := pull.Apply(wt.Root, &b, *check)
		if err != nil {
			return a.fail(err)
		}
		out := map[string]any{"result": res, "base_tree": b.BaseTree, "new_tree": b.NewTree}
		if *showDiff {
			out["diff"] = b.Diff
		}
		a.emit(out, func() {
			if *showDiff {
				fmt.Fprint(a.out, b.Diff)
			}
			for _, c := range res.Changes {
				fmt.Fprintf(a.out, "%-7s %s\n", c.Action, c.Path)
			}
			for _, c := range res.Conflicts {
				fmt.Fprintf(a.out, "CONFLICT %s: %s\n", c.Path, c.Reason)
			}
			switch {
			case len(b.Files) == 0:
				fmt.Fprintln(a.out, "no Mac-side changes")
			case len(res.Conflicts) > 0:
				fmt.Fprintln(a.out, "refused: nothing was written")
			case *check:
				fmt.Fprintln(a.out, "check only: nothing was written")
			}
		})
		if len(res.Conflicts) > 0 {
			return ExitFailed
		}
		return ExitOK
	}
	rest := fs.Args()
	if len(rest) < 1 || len(rest) > 2 {
		fmt.Fprintln(os.Stderr, "usage: outboard pull PATH [DEST] | outboard pull --patch")
		return ExitUsage
	}
	dest := ""
	if len(rest) == 2 {
		dest = rest[1]
	}
	got, err := client.PullArtifact(ctx, a.t, key, rest[0], dest)
	if err != nil {
		return a.fail(err)
	}
	return a.emit(map[string]string{"path": got}, func() { fmt.Fprintln(a.out, got) })
}

// reorder moves flags ahead of positionals so `pull build/x.app --job J` works.
func reorder(fs *flag.FlagSet, args []string) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flags = append(flags, args[i])
			if needsValue(fs, args[i]) && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		pos = append(pos, args[i])
	}
	return append(flags, pos...)
}

func (a *app) cmdStatus(ctx context.Context, args []string) int {
	var st mac.HostStatus
	h, err := client.Call(ctx, a.t, "status", proto.Request{}, &st)
	if err != nil {
		return a.fail(err)
	}
	return a.emit(map[string]any{"host": a.t.Describe(), "client_id": a.client, "hello": h, "status": st}, func() {
		fmt.Fprintf(a.out, "mac %s  outboard %s  root %s\n", a.t.Describe(), h.Version, h.Root)
		fmt.Fprintf(a.out, "queue %s", st.Queue)
		if st.QueueError != "" {
			fmt.Fprintf(a.out, " (%s)", st.QueueError)
		}
		fmt.Fprintln(a.out)
		names := make([]string, 0, len(st.Lanes))
		for n := range st.Lanes {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			l := st.Lanes[n]
			fmt.Fprintf(a.out, "  lane %-8s %d/%d running, %d queued\n", n, l.Running, l.Capacity, l.Queued)
		}
		fmt.Fprintf(a.out, "workspaces %d (%d locked)  disk free %.0f GB  memory free %d%%\n", st.Workspaces, st.Locked, st.DiskFreeGB, st.MemFreePct)
		for _, x := range st.Xcodes {
			fmt.Fprintf(a.out, "  xcode %s (%s)\n", x.Version, x.Path)
		}
		if len(st.Xcodes) == 0 {
			fmt.Fprintln(a.out, "  no Xcode installed")
		}
	})
}

// syncWaitingForLock retries a sync+submit while another job of the same
// worktree holds the lock, for up to `wait` (0: fail at once with
// workspace_busy). It waits on the holding job rather than polling blindly.
func (a *app) syncWaitingForLock(ctx context.Context, wt *client.Worktree, rc *client.RepoConfig, opts client.SyncOptions, wait time.Duration) (*client.SyncOutcome, error) {
	deadline := time.Now().Add(wait)
	announced := false
	for {
		res, err := client.Sync(ctx, a.t, a.client, wt, rc, opts)
		var pe *proto.Error
		if err == nil || wait <= 0 || !errors.As(err, &pe) || pe.Code != proto.ErrWorkspaceBusy {
			return res, err
		}
		left := time.Until(deadline)
		if left <= 0 {
			return nil, err
		}
		holder := ""
		if h, ok := pe.Details["holder"].(map[string]any); ok {
			holder, _ = h["job_id"].(string)
		}
		if !announced {
			fmt.Fprintf(os.Stderr, "outboard: worktree busy (job %s); waiting up to %s\n", holder, left.Round(time.Second))
			announced = true
		}
		if holder != "" {
			var j proto.JobInfo
			if _, werr := client.Call(ctx, a.t, "wait", proto.Request{Job: holder, Timeout: int(left.Seconds()) + 1}, &j); werr != nil {
				return nil, werr
			}
		} else {
			select { // a sync is in progress; it holds the lock for seconds
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
			}
		}
	}
}

func (a *app) cmdForward(ctx context.Context, args []string) int {
	fs := newFlags("forward")
	if fs.Parse(args) != nil || fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: outboard forward PORT[:MACPORT]...   (e.g. outboard forward 8081 8082)")
		return ExitUsage
	}
	var fwds []client.Forward
	for _, spec := range fs.Args() {
		l, m, _ := strings.Cut(spec, ":")
		lp, err1 := strconv.Atoi(l)
		mp := lp
		var err2 error
		if m != "" {
			mp, err2 = strconv.Atoi(m)
		}
		if err1 != nil || err2 != nil || lp < 1 || lp > 65535 || mp < 1024 || mp > 65535 {
			return a.fail(proto.Errorf(proto.ErrBadRequest, "bad forward %q: want PORT or PORT:MACPORT (Mac port >= 1024)", spec))
		}
		fwds = append(fwds, client.Forward{LocalPort: lp, MacPort: mp})
	}
	emit := func(w io.Writer, e client.ForwardEvent) {
		if a.json {
			json.NewEncoder(w).Encode(e)
			return
		}
		ports := make([]string, len(e.Forwards))
		for i, f := range e.Forwards {
			ports[i] = fmt.Sprintf("mac:%d->:%d", f.MacPort, f.LocalPort)
		}
		line := fmt.Sprintf("%s forward %s %s", e.Time.Format("15:04:05"), e.Event, strings.Join(ports, " "))
		if e.Error != "" {
			line += " (" + e.Error + ")"
		}
		fmt.Fprintln(w, line)
	}
	if err := client.RunForward(ctx, a.t, fwds, a.out, emit); err != nil {
		return a.fail(err)
	}
	return ExitOK
}

func (a *app) cmdHost(ctx context.Context, cmd string, args []string) int {
	fs := newFlags(cmd)
	check := fs.Bool("check", false, "setup: report what would change, change nothing")
	noShot := fs.Bool("no-screenshot", false, "doctor: skip the gui-lane screenshot")
	perms := fs.Bool("permissions", false, "setup: open System Settings and wait (up to 10 min) for a human to switch on Outboard's permissions")
	if fs.Parse(args) != nil {
		return ExitUsage
	}
	opts, _ := json.Marshal(host.Options{DryRun: *check, Screenshot: !*noShot, Permissions: *perms})
	var rep host.Report
	if _, err := client.Call(ctx, a.t, cmd, proto.Request{Options: opts}, &rep); err != nil {
		return a.fail(err)
	}
	a.emit(rep, func() {
		icons := map[string]string{host.OK: "ok  ", host.Changed: "set ", host.WouldChange: "todo", host.Warn: "WARN", host.Manual: "YOU ", host.Fail: "FAIL"}
		for _, c := range rep.Checks {
			fmt.Fprintf(a.out, "%s %-18s %s\n", icons[c.Status], c.Name, c.Detail)
			if c.Fix != "" && c.Status != host.OK && c.Status != host.Changed {
				fmt.Fprintf(a.out, "     %-18s -> %s\n", "", c.Fix)
			}
		}
		fmt.Fprintf(a.out, "%s: %s\n", cmd, rep.Summary)
	})
	if !rep.Healthy {
		return ExitFailed
	}
	return ExitOK
}

func (a *app) cmdPrompts(ctx context.Context, args []string) int {
	fs := newFlags("prompts")
	shots := fs.Bool("shots", false, "capture each dialog (on the Mac; `outboard pull` the path)")
	open := fs.Bool("open", false, "open the System Settings pane that settles the first dialog, on the Mac's screen")
	dismiss := fs.Bool("dismiss", false, "close the dialogs, unanswered")
	if fs.Parse(args) != nil {
		return ExitUsage
	}
	opts, _ := json.Marshal(host.PromptsOptions{Shots: *shots, Open: *open, Dismiss: *dismiss})
	var rep host.PromptsReport
	if _, err := client.Call(ctx, a.t, "prompts", proto.Request{Options: opts}, &rep); err != nil {
		return a.fail(err)
	}
	return a.emit(rep, func() {
		if len(rep.Dialogs) == 0 {
			fmt.Fprintln(a.out, "no permission or password dialogs on screen")
		}
		for _, d := range rep.Dialogs {
			who := ""
			if d.App != "" {
				who = " for " + d.App
			}
			fmt.Fprintf(a.out, "%s%s (%s, pid %d)\n", d.Kind, who, d.Owner, d.PID)
			for _, t := range d.Texts {
				fmt.Fprintf(a.out, "  %q\n", t)
			}
			if len(d.Buttons) > 0 {
				fmt.Fprintf(a.out, "  buttons: %s\n", strings.Join(d.Buttons, " | "))
			}
			if d.Screenshot != "" {
				fmt.Fprintf(a.out, "  capture: %s\n", d.Screenshot)
			}
			fmt.Fprintf(a.out, "  -> %s\n", d.Fix)
		}
		if rep.Opened != "" {
			fmt.Fprintf(a.out, "opened %s\n", rep.Opened)
		}
		for _, x := range rep.Dismissed {
			fmt.Fprintf(a.out, "dismissed %s\n", x)
		}
		if rep.Note != "" {
			fmt.Fprintln(a.out, rep.Note)
		}
	})
}

func (a *app) cmdUpgrade(ctx context.Context, args []string) int {
	fs := newFlags("upgrade")
	check := fs.Bool("check", false, "report what would happen, change nothing")
	rollback := fs.Bool("rollback", false, "go back to the version before the last upgrade")
	keep := fs.Bool("keep", false, "keep the new version even if the smoke test fails (default: roll back)")
	manifest := fs.String("manifest", "", "after a pinned upgrade, update this versions.json (outboard's manifests/versions.json)")
	var tool string
	var flags []string
	for _, x := range args { // the tool may come before or after the flags
		if tool == "" && !strings.HasPrefix(x, "-") && (len(flags) == 0 || !strings.HasPrefix(flags[len(flags)-1], "--manifest") || strings.Contains(flags[len(flags)-1], "=")) {
			tool = x
			continue
		}
		flags = append(flags, x)
	}
	if fs.Parse(flags) != nil || tool == "" || fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "usage: outboard upgrade TOOL [--check] [--keep] [--rollback] [--manifest FILE]")
		return ExitUsage
	}
	opts, _ := json.Marshal(host.UpgradeOptions{Tool: tool, Check: *check, Rollback: *rollback, Keep: *keep})
	var res host.UpgradeResult
	if _, err := client.Call(ctx, a.t, "upgrade", proto.Request{Options: opts}, &res); err != nil {
		return a.fail(err)
	}
	var merr error
	if *manifest != "" && res.Pinned {
		merr = patchManifest(*manifest, tool, res.Replaces, res.To)
		if merr == nil {
			res.Checks = append(res.Checks, host.Check{Name: "manifest", Status: host.Changed, Detail: fmt.Sprintf("%s: %s %s -> %s", *manifest, tool, res.Replaces, res.To)})
		} else {
			res.Checks = append(res.Checks, host.Check{Name: "manifest", Status: host.Fail, Detail: merr.Error()})
			res.Healthy = false
		}
	}
	a.emit(res, func() {
		icons := map[string]string{host.OK: "ok  ", host.Changed: "set ", host.WouldChange: "todo", host.Warn: "WARN", host.Manual: "YOU ", host.Fail: "FAIL"}
		for _, c := range res.Checks {
			fmt.Fprintf(a.out, "%s %-18s %s\n", icons[c.Status], c.Name, c.Detail)
			if c.Fix != "" && c.Status != host.OK && c.Status != host.Changed {
				fmt.Fprintf(a.out, "     %-18s -> %s\n", "", c.Fix)
			}
		}
		fmt.Fprintf(a.out, "upgrade %s: %s\n", tool, res.Summary)
	})
	if !res.Healthy {
		return ExitFailed
	}
	return ExitOK
}

// patchManifest rewrites the one `"tool": "from"` pin in versions.json,
// leaving the rest of the file (comments, order) untouched.
func patchManifest(path, tool, from, to string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	re := regexp.MustCompile(`("` + regexp.QuoteMeta(tool) + `"\s*:\s*")` + regexp.QuoteMeta(from) + `"`)
	if n := len(re.FindAllIndex(b, -1)); n != 1 {
		return fmt.Errorf("expected one \"%s\": \"%s\" in %s, found %d", tool, from, path, n)
	}
	return os.WriteFile(path, re.ReplaceAll(b, []byte("${1}"+to+`"`)), 0o644)
}

func (a *app) cmdPrune(ctx context.Context, args []string) int {
	fs := newFlags("prune")
	dry := fs.Bool("dry-run", false, "report, delete nothing")
	maxAge := fs.Int("max-age", 14, "evict copies unused for this many days")
	minFree := fs.Int("min-free-gb", 50, "then evict least recently used copies until this much disk is free")
	if fs.Parse(args) != nil {
		return ExitUsage
	}
	// The Mac cannot see deleted Linux worktrees; this client can.
	var mine []mac.WorkspaceInfo
	if _, err := client.Call(ctx, a.t, "workspaces", proto.Request{ClientID: a.client}, &mine); err != nil {
		return a.fail(err)
	}
	o := mac.PruneOptions{DryRun: *dry, MaxAge: *maxAge, MinFreeGB: *minFree}
	for _, w := range mine {
		if _, err := os.Stat(w.Path); os.IsNotExist(err) {
			o.Evict = append(o.Evict, w.Key)
		}
	}
	opts, _ := json.Marshal(o)
	var res mac.PruneResult
	if _, err := client.Call(ctx, a.t, "prune", proto.Request{Options: opts}, &res); err != nil {
		return a.fail(err)
	}
	return a.emit(res, func() {
		verb := "pruned"
		if res.DryRun {
			verb = "would prune"
		}
		for _, x := range res.Actions {
			fmt.Fprintf(a.out, "%s %-9s %s (%s)\n", verb, x.Kind, x.Target, x.Reason)
		}
		if len(res.Kept) > 0 {
			fmt.Fprintf(a.out, "kept %d locked workspace(s)\n", len(res.Kept))
		}
		fmt.Fprintf(a.out, "free: %.0f GB -> %.0f GB\n", res.FreeGBStart, res.FreeGBEnd)
	})
}

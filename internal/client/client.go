package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"outboard/internal/mac"
	"outboard/internal/proto"
)

// Client runs commands for the directory it was started in.
type Client struct {
	Mac    *Mac
	Stdout io.Writer
	Stderr io.Writer

	dir   string // canonical working directory
	from  proto.Origin
	tree  *Worktree // nil outside git, and on the Mac
	quiet bool      // don't name the job
}

func New(cfg *Config) (*Client, error) {
	id, err := clientID()
	if err != nil {
		return nil, err
	}
	dir, err := os.Getwd()
	if err == nil {
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return nil, err
	}
	c := &Client{Mac: &Mac{Host: cfg.Host, Root: cfg.Root}, Stdout: os.Stdout, Stderr: os.Stderr, dir: dir}
	c.from = proto.Origin{Client: id, Path: dir}
	if c.Mac.Local() {
		return c, nil
	}
	if c.tree, err = FindWorktree(dir); err != nil {
		return nil, err
	}
	if t := c.tree; t != nil {
		c.from.Path, c.from.Repo, c.from.Head = t.Root, t.RepoID, t.Head
	}
	return c, nil
}

func (c *Client) say(format string, a ...any) { fmt.Fprintf(c.Stderr, "outboard: "+format+"\n", a...) }

// RunOptions are the flags of `outboard run`.
type RunOptions struct {
	Argv   []string
	Env    map[string]string
	Stdin  []byte
	Screen bool
	Detach bool
	NoSync bool
}

// Run runs a command on the Mac, in the copy of this worktree, and returns its
// exit code. On the Mac itself it runs right here.
func (c *Client) Run(ctx context.Context, o RunOptions) (int, error) {
	job := &proto.Job{Argv: o.Argv, Env: o.Env, Stdin: o.Stdin, Screen: o.Screen, Detach: o.Detach}
	q := proto.Request{From: c.from, Job: job}
	if c.Mac.Local() {
		job.Cwd, job.Clean = c.dir, true
		job.Env = map[string]string{}
		for _, kv := range os.Environ() {
			k, v, _ := strings.Cut(kv, "=")
			job.Env[k] = v
		}
		for k, v := range o.Env {
			job.Env[k] = v
		}
	} else if c.tree != nil && c.dir != c.tree.Root {
		job.Cwd, _ = filepath.Rel(c.tree.Root, c.dir)
	}
	return c.start(ctx, q, !o.NoSync && c.tree != nil)
}

func (c *Client) start(ctx context.Context, q proto.Request, sync bool, forwards ...Forward) (int, error) {
	// Connect and list the files at the same time.
	type listed struct {
		l   *Listing
		err error
	}
	list := make(chan listed, 1)
	if sync {
		q.Sync = true
		go func() {
			rc, err := loadRepoConfig(c.tree.Root)
			if err != nil {
				list <- listed{nil, err}
				return
			}
			l, err := ListFiles(c.tree.Root, rc)
			list <- listed{l, err}
		}()
	}
	conn, err := c.Mac.Dial(ctx, "run", forwards...)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if sync {
		r := <-list
		if r.err != nil {
			return 0, r.err
		}
		if len(r.l.CaseDups) > 0 {
			return 0, &proto.Error{Code: proto.Usage, Message: "files whose names differ only by case can't both exist on the Mac: " + strings.Join(r.l.CaseDups, ", "),
				Hint: "rename them, or list one under \"exclude\" in .outboard.json"}
		}
		if n := len(r.l.Skipped); n > 0 {
			var few []string
			for _, s := range r.l.Skipped[:min(n, 3)] {
				few = append(few, s.Path+" ("+s.Reason+")")
			}
			if n > 3 {
				few = append(few, fmt.Sprintf("and %d more", n-3))
			}
			c.say("not copied: %s", strings.Join(few, ", "))
		}
		q.Files = r.l.Files
	}
	if err := conn.Send(q); err != nil {
		return 0, err
	}
	if sync {
		l, err := conn.Next()
		if err == nil && l.Which != nil {
			var there proto.Exist
			for _, p := range l.Which {
				if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
					there.Paths = append(there.Paths, p)
				}
			}
			if err := conn.Send(there); err != nil {
				return 0, err
			}
			l, err = conn.Next()
		}
		if err != nil {
			return 0, err
		}
		if l.Ready == nil {
			return 0, proto.Errorf(proto.Internal, "the Mac is not ready for the files")
		}
		if err := c.transfer(ctx, conn, l.Ready, q.Files); err != nil {
			conn.Send(proto.Synced{})
			return 0, err
		}
		if err := conn.Send(proto.Synced{OK: true}); err != nil {
			return 0, err
		}
	}
	return c.watch(ctx, conn, true)
}

// Logs prints a job's output from the start and waits for its end, or prints
// its last lines so far.
func (c *Client) Logs(ctx context.Context, id string, tail int) (int, error) {
	conn, err := c.Mac.Dial(ctx, "logs")
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if err := conn.Send(proto.Request{From: c.from, ID: id, Tail: tail}); err != nil {
		return 0, err
	}
	return c.watch(ctx, conn, false)
}

// watch copies a job's output here until the job ends. The job doesn't depend
// on it: when the connection breaks, watch picks up where it was.
func (c *Client) watch(ctx context.Context, conn *Conn, started bool) (int, error) {
	var job *proto.Info
	var pos int64
	// A command that takes long enough for its caller to give up on it gets
	// its id shown; for a quick one that is noise.
	named := make(chan struct{})
	defer close(named)
	name := func(id string) {
		select {
		case <-named:
		case <-time.After(2 * time.Second):
			c.say("job %s", id)
		}
	}
	for {
		l, err := conn.Next()
		if err != nil {
			if job == nil || !errors.Is(err, errLost) && ctx.Err() == nil {
				return 0, err
			}
			if ctx.Err() != nil {
				c.say("job %s keeps running on the Mac; `outboard logs %s` follows it, `outboard cancel %s` stops it", job.ID, job.ID, job.ID)
				return 130, nil
			}
			next, rerr := c.resume(ctx, job.ID, pos)
			if rerr != nil {
				c.say("job %s keeps running on the Mac; `outboard logs %s` follows it", job.ID, job.ID)
				return 0, err
			}
			defer next.Close()
			conn = next
			continue
		}
		pos = max(pos, l.Pos)
		switch {
		case l.Job != nil:
			if job == nil && started && !c.quiet {
				go name(l.Job.ID)
			}
			job = l.Job
		case l.Out != nil:
			if _, err := c.Stdout.Write(l.Out); err != nil { // `outboard run … | head`
				if job != nil && started {
					c.Mac.Call(ctx, "cancel", proto.Request{From: c.from, ID: job.ID}, new(any))
				}
				return 141, nil
			}
		case l.Err != nil:
			c.Stderr.Write(l.Err)
		case l.Note != "":
			c.say("%s", l.Note)
		case l.Done != nil:
			return c.outcome(l.Done, started)
		}
	}
}

func (c *Client) outcome(j *proto.Info, started bool) (int, error) {
	switch {
	case j.Exit != nil:
		return *j.Exit, nil
	case j.Running && started: // run -d
		fmt.Fprintln(c.Stdout, j.ID)
		return 0, nil
	case j.Running:
		c.say("job %s is still running", j.ID)
		return 0, nil
	}
	return 0, proto.Errorf(proto.Internal, "job %s was cut off: the Mac restarted, or its process was killed", j.ID)
}

func (c *Client) resume(ctx context.Context, id string, pos int64) (*Conn, error) {
	c.say("lost the Mac, reconnecting")
	var err error
	for wait := time.Second; wait < time.Minute; wait *= 2 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		var conn *Conn
		if conn, err = c.Mac.Dial(ctx, "logs"); err == nil {
			if err = conn.Send(proto.Request{From: c.from, ID: id, Pos: pos}); err == nil {
				return conn, nil
			}
		}
	}
	return nil, err
}

func (c *Client) Cancel(ctx context.Context, id string) error {
	conn, err := c.Mac.Dial(ctx, "cancel")
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.Send(proto.Request{From: c.from, ID: id}); err != nil {
		return err
	}
	l, err := conn.Next()
	if err == nil {
		c.say("%s", l.Note)
	}
	return err
}

// Status asks the Mac how it is.
func (c *Client) Status(ctx context.Context) (*mac.Status, error) {
	var s mac.Status
	_, err := c.Mac.Call(ctx, "status", proto.Request{From: c.from}, &s)
	return &s, err
}

// Pull brings files the Mac made back to the same place in this worktree, or
// into dest.
func (c *Client) Pull(ctx context.Context, paths []string, dest string) error {
	if c.Mac.Local() {
		return proto.Errorf(proto.Usage, "this is the Mac: the files are already here")
	}
	q := proto.Request{From: c.from}
	var into []string
	for _, p := range paths {
		dir := dest
		if !filepath.IsAbs(p) && !strings.HasPrefix(p, "~/") {
			rel, err := filepath.Rel(c.from.Path, filepath.Join(c.dir, p))
			if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
				return proto.Errorf(proto.Usage, "%s is outside this worktree", p)
			}
			if dir == "" {
				dir = filepath.Dir(filepath.Join(c.dir, p))
			}
			p = rel
		}
		if dir == "" {
			dir = c.dir
		}
		q.Paths, into = append(q.Paths, p), append(into, dir)
	}
	var found []string
	hello, err := c.Mac.Call(ctx, "find", q, &found)
	if err != nil {
		return err
	}
	for i, src := range found {
		if err := os.MkdirAll(into[i], 0o755); err != nil {
			return err
		}
		args := append(c.rsyncArgs(hello), "--archive", c.Mac.Host+":"+src, into[i]+"/")
		if out, err := exec.CommandContext(ctx, "rsync", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("rsync: %v: %s", err, lastLine(string(out)))
		}
		c.say("%s", filepath.Join(into[i], filepath.Base(src)))
	}
	return nil
}

func (c *Client) rsyncArgs(h *proto.Hello) []string {
	ssh := "ssh"
	for _, a := range SSHArgs() {
		ssh += " " + quote(a)
	}
	return []string{"-e", ssh, "--rsync-path=" + h.Rsync, "--protect-args", "--timeout=120"}
}

// transfer sends the files that changed and, if the Mac lacks it, the commit.
func (c *Client) transfer(ctx context.Context, conn *Conn, r *proto.Ready, files []string) error {
	pushed := make(chan error, 1)
	go func() {
		if r.Push == "" {
			pushed <- nil
			return
		}
		ssh := "ssh"
		for _, a := range SSHArgs() {
			ssh += " " + quote(a)
		}
		push := func() error {
			p := exec.CommandContext(ctx, "git", "-C", c.tree.Root, "-c", "core.hooksPath=/dev/null", "push", "-q", "--no-verify", "--force", "--follow-tags",
				"--recurse-submodules=no", "--receive-pack="+conn.Hello.ReceivePack, c.Mac.Host+":"+r.Push, c.from.Head+":"+r.Ref)
			p.Env = append(os.Environ(), "GIT_SSH_COMMAND="+ssh)
			out, err := p.CombinedOutput()
			if err != nil {
				err = fmt.Errorf("sending the commit: %v: %s", err, lastLine(string(out)))
			}
			return err
		}
		err := push()
		if err != nil { // another agent may just have pushed the same tag
			err = push()
		}
		pushed <- err
	}()
	// Compared by content, not by date: a file that didn't change keeps its
	// date on the Mac, so builds there stay incremental even in a worktree
	// that was just created.
	args := append(c.rsyncArgs(&conn.Hello), "--checksum", "--links", "--perms", "--chmod=u+rw", "--safe-links",
		"--files-from=-", "--from0", "--delete-missing-args", "--force", c.tree.Root+"/", c.Mac.Host+":"+r.Dir+"/")
	rs := exec.CommandContext(ctx, "rsync", args...)
	rs.Stdin = strings.NewReader("./" + strings.Join(files, "\x00./")) // rsync takes a name that starts with # for a comment
	var stderr bytes.Buffer
	rs.Stderr = &stderr
	err := rs.Run()
	if err != nil {
		err = fmt.Errorf("sending the files: %v: %s", err, lastLine(stderr.String()))
	}
	return errors.Join(err, <-pushed)
}

// ---- ports and pages ----

// Forward makes the Mac's localhost:Mac reach this machine's localhost:Here.
type Forward struct{ Mac, Here int }

// Forward keeps ports of this machine reachable on the Mac until ctx ends.
func (c *Client) Forward(ctx context.Context, fs []Forward) error {
	if c.Mac.Local() {
		return proto.Errorf(proto.Usage, "this is the Mac: localhost is already the same")
	}
	if err := c.portsFree(ctx, fs); err != nil {
		return err
	}
	up := false
	for wait := time.Second; ; wait = min(2*wait, 30*time.Second) {
		// The remote command starts once every port is open, and ends when
		// this connection does.
		s := exec.CommandContext(ctx, "ssh", append(ownSSHArgs(fs), c.Mac.Host, "echo up; exec cat >/dev/null")...)
		stdin, _ := s.StdinPipe()
		out, _ := s.StdoutPipe()
		var stderr bytes.Buffer
		s.Stderr = &stderr
		if err := s.Start(); err != nil {
			return err
		}
		if n, _ := io.ReadFull(out, make([]byte, 3)); n == 3 {
			for _, f := range fs {
				c.say("localhost:%d on the Mac is localhost:%d here", f.Mac, f.Here)
			}
			up, wait = true, time.Second
		}
		io.Copy(io.Discard, out)
		stdin.Close()
		err := s.Wait()
		if ctx.Err() != nil {
			return nil
		}
		if !up {
			return sshError(err, stderr.Bytes())
		}
		c.say("lost the Mac, reconnecting")
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

var errPortTaken = errors.New("port taken")

// portsFree looks before forwarding: sshd would also share a port with a
// server that is already there, and answer some of its clients.
func (c *Client) portsFree(ctx context.Context, fs []Forward) error {
	for _, f := range fs {
		if f.Mac < 1024 {
			return fmt.Errorf("%w: ports below 1024 are macOS's own; choose another one there: `outboard forward %d:<port on the Mac>`", errPortTaken, f.Here)
		}
		script := fmt.Sprintf("nc -z -G 1 127.0.0.1 %d || nc -z -G 1 ::1 %d", f.Mac, f.Mac)
		out, err := exec.CommandContext(ctx, "ssh", append(SSHArgs(), c.Mac.Host, script)...).CombinedOutput()
		if err == nil {
			return fmt.Errorf("%w: something on the Mac already uses port %d; choose another one there: `outboard forward %d:<port on the Mac>`", errPortTaken, f.Mac, f.Here)
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 255 {
			return sshError(err, out)
		}
	}
	return nil
}

// Safari opens a page in the Mac's Safari and saves a screenshot to out. A
// localhost page may be served here: its port is forwarded for the time.
func (c *Client) Safari(ctx context.Context, q mac.SafariRequest, out string) (*mac.SafariPage, error) {
	u, err := url.Parse(q.URL)
	if err != nil || u.Host == "" {
		return nil, proto.Errorf(proto.Usage, "not a full URL: %s", q.URL)
	}
	var forwards []Forward
	if h := u.Hostname(); !c.Mac.Local() && (h == "localhost" || h == "127.0.0.1" || h == "::1") {
		port, _ := strconv.Atoi(u.Port())
		if port == 0 {
			port = map[string]int{"http": 80, "https": 443}[u.Scheme]
		}
		forwards = []Forward{{Mac: port, Here: port}}
	}
	asked := u.Host
	for errors.Is(c.portsFree(ctx, forwards), errPortTaken) { // use another one there
		forwards[0].Mac = 20000 + rand.IntN(40000)
		u.Host = "localhost:" + strconv.Itoa(forwards[0].Mac)
		q.URL = u.String()
	}
	stdin, _ := json.Marshal(q)
	var stdout, stderr bytes.Buffer
	quiet := *c
	quiet.Stdout, quiet.Stderr, quiet.quiet = &stdout, &stderr, true
	// Not a job of this directory: `logs` and `cancel` are about the agent's own.
	from := proto.Origin{Client: c.from.Client, Path: "/safari"}
	code, err := quiet.start(ctx, proto.Request{From: from, Job: &proto.Job{Argv: []string{mac.Self, "mac", "safari"}, Stdin: stdin}}, false, forwards...)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, proto.Errorf(proto.Internal, "%s", strings.TrimSpace(stderr.String()))
	}
	var p mac.SafariPage
	if err := json.Unmarshal(stdout.Bytes(), &p); err != nil {
		return nil, err
	}
	p.URL = strings.Replace(p.URL, "://"+u.Host, "://"+asked, 1)
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return nil, err
	}
	return &p, os.WriteFile(out, p.Screenshot, 0o644)
}

// Interruptible is a context that ends when the user or an agent's tool stops
// this process.
func Interruptible() (context.Context, context.CancelFunc) {
	signal.Ignore(syscall.SIGPIPE) // reported as a write error instead
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

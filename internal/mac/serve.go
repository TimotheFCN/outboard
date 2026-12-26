package mac

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"outboard/internal/proto"
)

// SetupFunc is set by package setup, which builds on this one.
var SetupFunc func(Root, proto.Setup, func(proto.Line)) error

// Serve is `outboard mac <op>`: the Mac's end of a client's command.
func Serve(op string, stdin io.Reader, stdout io.Writer) int {
	in := bufio.NewReaderSize(stdin, 1<<20)
	out := json.NewEncoder(stdout)
	var mu sync.Mutex
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	send := func(l proto.Line) {
		mu.Lock()
		defer mu.Unlock()
		if out.Encode(l) != nil {
			cancel() // the client is gone
		}
	}
	fail := func(err error) int {
		send(proto.Line{Error: proto.AsError(err)})
		return 1
	}
	r, err := Open()
	if err != nil {
		return fail(err)
	}
	send(proto.Line{Hello: r.hello()})
	read := func(v any) error {
		b, err := in.ReadBytes('\n')
		if err != nil {
			return err
		}
		return json.Unmarshal(b, v)
	}
	var q proto.Request
	if err := read(&q); err != nil {
		return fail(proto.Errorf(proto.Usage, "bad request: %v", err))
	}
	// The client's end closing means it went away. Jobs don't mind.
	hangup := func() { go func() { io.Copy(io.Discard, in); cancel() }() }

	watch := func(j *proto.Info, pos int64) int {
		send(proto.Line{Job: j})
		done, err := r.follow(ctx, j, pos, send)
		if ctx.Err() != nil {
			return 1
		}
		if err != nil {
			return fail(err)
		}
		send(proto.Line{Done: done})
		return 0
	}

	switch op {
	case "run":
		if q.Job == nil {
			return fail(proto.Errorf(proto.Usage, "no job"))
		}
		exist := func(paths []string) ([]string, error) {
			send(proto.Line{Which: paths})
			var a proto.Exist
			err := read(&a)
			return a.Paths, err
		}
		say := func(note string) { send(proto.Line{Note: note}) }
		dir, err := r.prepare(&q, say, exist, func(ready *proto.Ready) error {
			send(proto.Line{Ready: ready})
			var s proto.Synced
			if err := read(&s); err != nil || !s.OK {
				return proto.Errorf(proto.Internal, "the transfer was interrupted")
			}
			return nil
		})
		if err != nil {
			return fail(err)
		}
		hangup()
		j, err := r.startJob(q.From, dir, *q.Job)
		if err != nil {
			return fail(err)
		}
		if q.Job.Detach {
			send(proto.Line{Done: j})
			return 0
		}
		return watch(j, 0)
	case "logs":
		hangup()
		j, err := r.findJob(q.ID, q.From)
		if err != nil {
			return fail(err)
		}
		if q.Tail > 0 {
			if err := r.tail(j, q.Tail, send); err != nil {
				return fail(err)
			}
			send(proto.Line{Done: j})
			return 0
		}
		return watch(j, q.Pos)
	case "cancel":
		j, err := r.findJob(q.ID, q.From)
		if err != nil {
			return fail(err)
		}
		note := "job " + j.ID + " had already ended"
		if j.Running {
			note = "stopped job " + j.ID
		}
		if j, err = r.cancel(j); err != nil {
			return fail(err)
		}
		send(proto.Line{Note: note, Done: j})
	case "find":
		paths, err := r.find(&q)
		if err != nil {
			return fail(err)
		}
		send(proto.Line{Result: paths})
	case "status":
		send(proto.Line{Result: r.Status()})
	case "setup":
		if q.Setup == nil {
			q.Setup = &proto.Setup{}
		}
		if err := SetupFunc(r, *q.Setup, send); err != nil {
			return fail(err)
		}
		send(proto.Line{Result: true})
	default:
		return fail(proto.Errorf(proto.Usage, "unknown operation %q", op))
	}
	return 0
}

// prepare returns the directory a job runs in, after bringing the copy of the
// client's worktree up to date if asked.
func (r Root) prepare(q *proto.Request, say func(string), exist func([]string) ([]string, error), transfer func(*proto.Ready) error) (string, error) {
	cwd := q.Job.Cwd
	if filepath.IsAbs(cwd) {
		return cwd, nil
	}
	if cwd != "" && validPath(cwd) != nil {
		return "", validPath(cwd)
	}
	for {
		c, err := r.copyOf(q.From)
		if err == nil && c == nil && q.Sync {
			c, err = r.newCopy(q.From, exist)
		}
		if err != nil {
			return "", err
		}
		if c == nil {
			say("nothing of " + q.From.Path + " is on the Mac: running in /tmp")
			return "/tmp", nil
		}
		if q.Sync {
			if err := c.sync(q.From, q.Files, transfer); err == errMoved {
				continue
			} else if err != nil {
				return "", err
			}
		}
		c.touch()
		dir := filepath.Join(c.Tree(), cwd)
		return dir, os.MkdirAll(dir, 0o755) // git doesn't know empty directories
	}
}

// find resolves paths to pull: relative ones in the client's copy.
func (r Root) find(q *proto.Request) ([]string, error) {
	c, err := r.copyOf(q.From)
	if err != nil {
		return nil, err
	}
	if c != nil {
		c.touch()
	}
	var out []string
	for _, p := range q.Paths {
		if rest, ok := strings.CutPrefix(p, "~/"); ok {
			p = filepath.Join(Home(), rest)
		}
		if !filepath.IsAbs(p) {
			if c == nil {
				return nil, proto.Errorf(proto.NotFound, "nothing ran on the Mac from %s yet", q.From.Path)
			}
			p = filepath.Join(c.Tree(), p)
		}
		if !Exists(p) {
			return nil, proto.Errorf(proto.NotFound, "%s does not exist on the Mac", p)
		}
		out = append(out, p)
	}
	return out, nil
}

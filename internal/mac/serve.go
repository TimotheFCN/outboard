package mac

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"outboard/internal/locks"
	"outboard/internal/proto"
)

var repoIDRe = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

type server struct {
	root Root
	in   *bufio.Reader
	out  *json.Encoder
}

func (s *server) send(e proto.Envelope) { s.out.Encode(e) }

func (s *server) fail(err error) int {
	var pe *proto.Error
	var be *locks.BusyError
	switch {
	case errors.As(err, &pe):
	case errors.As(err, &be):
		pe = &proto.Error{Code: proto.ErrWorkspaceBusy, Message: be.Error(), Retry: true,
			Hint:    "wait for the holding job (`outboard wait <job>`) or cancel it; a worktree has a single writer",
			Details: map[string]any{"holder": be.Holder}}
	default:
		pe = &proto.Error{Code: proto.ErrInternal, Message: err.Error()}
	}
	s.send(proto.Envelope{Error: pe})
	return 1
}

// Serve handles `outboard mac <op>`: one JSON request on stdin, a hello line
// then result/error lines on stdout. It returns the process exit code.
func Serve(op string, stdin io.Reader, stdout io.Writer) int {
	s := &server{in: bufio.NewReaderSize(stdin, 1<<20), out: json.NewEncoder(stdout)}
	root, err := Open(DefaultRootDir())
	if err != nil {
		return s.fail(err)
	}
	s.root = root
	s.send(proto.Envelope{Hello: ptr(root.Hello())})
	if op == "hello" {
		return 0
	}

	var req proto.Request
	line, err := s.in.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return s.fail(proto.Errorf(proto.ErrBadRequest, "no request on stdin"))
	}
	if err := json.Unmarshal(line, &req); err != nil {
		return s.fail(proto.Errorf(proto.ErrBadRequest, "bad request: %v", err))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if op != "sync" {
		// The client sent its only line; EOF on stdin means it went away
		// (Ctrl-C, agent timeout). Stop waiting/following on its behalf.
		go func() { io.Copy(io.Discard, s.in); cancel() }()
	}
	var result any
	switch op {
	case "sync":
		result, err = s.sync(ctx, req.Sync)
	case "run": // no workspace: host-level command, no lock
		if req.Spec == nil {
			return s.fail(proto.Errorf(proto.ErrBadRequest, "missing spec"))
		}
		req.Spec.NoWorkspace = true
		var j *JobRecord
		if j, err = root.Submit(ctx, *req.Spec, nil, nil); err == nil {
			result, err = s.info(ctx, j)
		}
	case "job":
		var j *JobRecord
		if j, err = root.ReadJob(req.Job); err == nil {
			result, err = s.info(ctx, j)
		}
	case "wait":
		t := time.Duration(req.Timeout) * time.Second
		if t <= 0 || t > 30*time.Minute {
			t = 10 * time.Minute
		}
		result, err = root.Wait(ctx, req.Job, t)
	case "cancel":
		result, err = root.Cancel(ctx, req.Job, 10*time.Second)
	case "jobs":
		result, err = root.List(ctx, req.ClientID, req.Limit)
		if result == nil {
			result = []proto.JobInfo{}
		}
	case "logs":
		result, err = s.logs(ctx, req)
	case "follow":
		return s.follow(ctx, req)
	case "patch":
		var ws *Workspace
		if ws, err = root.WorkspaceByKey(req.Workspace); err == nil {
			result, err = ws.Patch(ctx, req.From)
		}
	case "resolve":
		result, err = s.resolve(req)
	case "status":
		result, err = root.Status(ctx)
	case "workspaces":
		result = root.Workspaces(req.ClientID)
	case "prune":
		var o PruneOptions
		if len(req.Options) > 0 {
			if err = json.Unmarshal(req.Options, &o); err != nil {
				break
			}
		}
		result, err = root.Prune(ctx, o)
	default:
		err = proto.Errorf(proto.ErrBadRequest, "unknown op %q", op)
	}
	if err != nil {
		return s.fail(err)
	}
	s.send(proto.Envelope{Result: result})
	return 0
}

func ptr[T any](v T) *T { return &v }

func (s *server) info(ctx context.Context, j *JobRecord) (proto.JobInfo, error) {
	st, err := s.root.Pueue().Status(ctx)
	if err != nil {
		return proto.JobInfo{}, err
	}
	return s.root.Info(j, st), nil
}

func (s *server) sync(ctx context.Context, req *proto.SyncRequest) (*proto.SyncResult, error) {
	if req == nil {
		return nil, proto.Errorf(proto.ErrBadRequest, "missing sync request")
	}
	if req.Workspace.RepoID != "" && !repoIDRe.MatchString(req.Workspace.RepoID) {
		return nil, proto.Errorf(proto.ErrBadRequest, "invalid repo id")
	}
	for _, f := range req.Files {
		if err := ValidatePath(f); err != nil {
			return nil, proto.Errorf(proto.ErrBadRequest, "%v", err)
		}
	}
	ws, err := s.root.Workspace(req.Workspace)
	if err != nil {
		return nil, err
	}
	res := &proto.SyncResult{Workspace: ws.Key, Dir: ws.Src(), Files: len(req.Files),
		RepoCache: s.root.RepoCache(req.Workspace.RepoID)}
	t0 := time.Now()
	sess, err := ws.Lock().Acquire(ws.ClientID)
	if err != nil {
		return nil, err
	}
	defer sess.Close()
	res.Timing.Lock = since(t0)

	if req.SkipSync {
		meta, err := ws.ReadMeta()
		if err != nil || meta.BaseTree == "" {
			return nil, proto.Errorf(proto.ErrNotFound, "this worktree was never synced; run without --no-sync first")
		}
		res.Dir, res.BaseTree, res.Files = ws.Src(), meta.BaseTree, 0
		return s.submit(ctx, ws, sess, req.Job, res)
	}

	t1 := time.Now()
	ready := proto.SyncReady{Dest: ws.Src() + "/", Rsync: RsyncBin()}
	if ws.GitDir() == "" {
		ready.Fresh = true
		if err := ws.ensureWorktree(ctx, RepoKey(req.Workspace.RepoID, ws.Key)); err != nil {
			return nil, err
		}
		ready.Seeded = ws.seed(req.Workspace.RepoID)
	}
	meta, err := ws.ReadMeta()
	if err != nil {
		meta = &Meta{Key: ws.Key, ClientID: ws.ClientID, Path: req.Workspace.Path, SeededFrom: ready.Seeded}
	}
	meta.RepoID = req.Workspace.RepoID
	meta.Incomplete = true
	meta.LastUsed = time.Now().UTC()
	if err := ws.WriteMeta(meta); err != nil {
		return nil, err
	}
	old, err := ws.readManifest()
	if err != nil {
		return nil, err
	}
	removed, err := ws.applyDeletions(old, req.Files)
	if err != nil {
		return nil, err
	}
	res.Deleted = len(removed)
	// Until rsync confirms, remember the union so files from an
	// interrupted transfer are still cleaned up later.
	union := append([]string{}, req.Files...)
	for p := range old {
		union = append(union, p)
	}
	if err := ws.writeManifest(dedupe(union)); err != nil {
		return nil, err
	}
	res.Timing.Prepare = since(t1)
	s.send(proto.Envelope{Ready: &ready})

	line, err := s.in.ReadBytes('\n')
	var commit proto.SyncCommit
	if len(line) == 0 || json.Unmarshal(line, &commit) != nil || !commit.OK {
		msg := "client went away during transfer"
		if commit.Error != "" {
			msg = "transfer failed: " + commit.Error
		}
		return nil, proto.Errorf(proto.ErrInternal, "%s", msg)
	}

	t2 := time.Now()
	tree, err := ws.Snapshot(ctx, req.Files, req.OptIn, removed, req.Workspace.Head)
	if err != nil {
		return nil, err
	}
	res.BaseTree = tree
	res.Timing.Snapshot = since(t2)
	if err := ws.writeManifest(req.Files); err != nil {
		return nil, err
	}
	meta.BaseTree, meta.Incomplete = tree, false
	meta.LastSync = time.Now().UTC()
	if err := ws.WriteMeta(meta); err != nil {
		return nil, err
	}

	return s.submit(ctx, ws, sess, req.Job, res)
}

// submit enqueues the job and hands it the workspace lock. The lock record
// names the job before pueue sees it; the session flock covers the gap.
func (s *server) submit(ctx context.Context, ws *Workspace, sess *locks.Session, spec *proto.JobSpec, res *proto.SyncResult) (*proto.SyncResult, error) {
	if spec == nil {
		return res, nil
	}
	t3 := time.Now()
	j, err := s.root.Submit(ctx, *spec, ws, func(id string) error { return sess.HandToJob(id, 0) })
	if err != nil {
		return nil, err
	}
	if err := sess.HandToJob(j.ID, j.Task); err != nil {
		return nil, err
	}
	info, err := s.info(ctx, j)
	if err != nil {
		return nil, err
	}
	res.Job = &info
	res.Timing.Submit = since(t3)
	ws.Touch()
	return res, nil
}

func since(t time.Time) int64 { return time.Since(t).Milliseconds() }

func dedupe(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := in[:0]
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

type LogResult struct {
	Job    string `json:"job"`
	Output string `json:"output"`
}

func (s *server) logs(ctx context.Context, req proto.Request) (*LogResult, error) {
	j, err := s.root.ReadJob(req.Job)
	if err != nil {
		return nil, err
	}
	out, err := s.root.JobLog(ctx, j, req.Lines)
	if err != nil {
		return nil, err
	}
	return &LogResult{Job: j.ID, Output: out}, nil
}

func (s *server) follow(ctx context.Context, req proto.Request) int {
	j, err := s.root.ReadJob(req.Job)
	if err != nil {
		return s.fail(err)
	}
	if st, err := s.root.Pueue().Status(ctx); err != nil {
		return s.fail(err)
	} else if _, ok := st.Find(j.Task, "ob:"+j.ID); !ok {
		// Finished and cleaned (or its task number reused): print what's kept.
		out, err := s.root.JobLog(ctx, j, 0)
		if err != nil {
			return s.fail(err)
		}
		os.Stdout.WriteString(out)
		return 0
	}
	if err := s.root.Pueue().Follow(ctx, j.Task, os.Stdout, os.Stderr); err != nil {
		return 1
	}
	return 0
}

type Resolved struct {
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
}

// resolve turns an artifact path (relative to a workspace copy, or absolute
// under the agent's home) into an absolute path the client can rsync from.
func (s *server) resolve(req proto.Request) (*Resolved, error) {
	p := req.Path
	if !filepath.IsAbs(p) {
		ws, err := s.root.WorkspaceByKey(req.Workspace)
		if err != nil {
			return nil, err
		}
		p = filepath.Join(ws.Src(), p)
	}
	p = filepath.Clean(p)
	home, _ := os.UserHomeDir()
	if !strings.HasPrefix(p, home+"/") && !strings.HasPrefix(p, s.root.Dir+"/") {
		return nil, proto.Errorf(proto.ErrBadRequest, "artifact path %s is outside the agent home", p)
	}
	st, err := os.Stat(p)
	if err != nil {
		return nil, proto.Errorf(proto.ErrNotFound, "artifact %s does not exist", p)
	}
	return &Resolved{Path: p, IsDir: st.IsDir(), Size: st.Size()}, nil
}

// HostStatus is a cheap, read-only snapshot for `outboard status`. The full
// health check lives in doctor.
type HostStatus struct {
	Version    string               `json:"version"`
	Installed  []string             `json:"installed_versions"`
	Queue      string               `json:"queue"` // up | down
	QueueError string               `json:"queue_error,omitempty"`
	Lanes      map[string]LaneState `json:"lanes,omitempty"`
	Workspaces int                  `json:"workspaces"`
	Locked     int                  `json:"locked_workspaces"`
	DiskFreeGB float64              `json:"disk_free_gb"`
	MemFreePct int                  `json:"memory_free_pct"`
	Xcodes     []Xcode              `json:"xcodes"`
}

type LaneState struct {
	Capacity int `json:"capacity"`
	Running  int `json:"running"`
	Queued   int `json:"queued"`
}

func (r Root) Status(ctx context.Context) (*HostStatus, error) {
	h := &HostStatus{Version: proto.Version, Queue: "up", Xcodes: ListXcodes()}
	vs, _ := filepath.Glob(r.Path("bin", "*", "outboard"))
	for _, v := range vs {
		h.Installed = append(h.Installed, filepath.Base(filepath.Dir(v)))
	}
	if st, err := r.Pueue().Status(ctx); err != nil {
		h.Queue, h.QueueError = "down", err.Error()
	} else {
		h.Lanes = map[string]LaneState{}
		for name, g := range st.Groups {
			if name != "default" { // pueue's built-in group; not an outboard lane
				h.Lanes[name] = LaneState{Capacity: g.Parallel}
			}
		}
		for _, t := range st.Tasks {
			ts, err := t.Decode()
			if err != nil {
				continue
			}
			l, ok := h.Lanes[t.Group]
			if !ok {
				continue
			}
			switch ts.State {
			case proto.StateRunning:
				l.Running++
			case proto.StateQueued:
				l.Queued++
			}
			h.Lanes[t.Group] = l
		}
	}
	metas, _ := filepath.Glob(r.Path("ws", "*", "*", "meta.json"))
	h.Workspaces = len(metas)
	for _, m := range metas {
		ws := Workspace{Root: r, Dir: filepath.Dir(m)}
		if hd, err := ws.Lock().Current(); err == nil && hd != nil {
			h.Locked++
		}
	}
	var fs syscall.Statfs_t
	if syscall.Statfs(r.Dir, &fs) == nil {
		h.DiskFreeGB = float64(fs.Bavail) * float64(fs.Bsize) / (1 << 30)
	}
	h.MemFreePct = memFreePct()
	return h, nil
}

// Fatal is used by main for wrapper-level failures.
func Fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "outboard: "+format+"\n", a...)
	os.Exit(1)
}

package mac

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"outboard/internal/jobs"
	"outboard/internal/proto"
)

// JobRecord is outboard's metadata for a pueue task. Secrets are never
// stored here; they live in secrets/<id> until the wrapper unlinks them.
type JobRecord struct {
	ID        string            `json:"id"`
	Task      int               `json:"task"`
	Spec      proto.JobSpec     `json:"spec"`
	Workspace string            `json:"workspace,omitempty"`
	WSDir     string            `json:"ws_dir,omitempty"`
	Dir       string            `json:"dir"` // cwd of the command
	ClientID  string            `json:"client_id,omitempty"`
	Created   time.Time         `json:"created"`
	PGID      int               `json:"pgid,omitempty"`
	Cancelled bool              `json:"cancelled,omitempty"`
	Wrapper   *WrapperOutcome   `json:"wrapper,omitempty"`
	Extra     map[string]string `json:"extra,omitempty"`
}

// WrapperOutcome is written by the exec wrapper when the command ends.
type WrapperOutcome struct {
	ExitCode int       `json:"exit_code"`
	Signal   string    `json:"signal,omitempty"`
	Error    string    `json:"error,omitempty"`
	Ended    time.Time `json:"ended"`
}

var jobIDRe = regexp.MustCompile(`^j[0-9]{12}[0-9a-f]{6}$`)

func newJobID() string {
	b := make([]byte, 3)
	rand.Read(b)
	return "j" + time.Now().UTC().Format("060102150405") + hex.EncodeToString(b)
}

func (r Root) jobPath(id string) string { return r.Path("jobs", id+".json") }

func (r Root) ReadJob(id string) (*JobRecord, error) {
	if !jobIDRe.MatchString(id) {
		return nil, proto.Errorf(proto.ErrBadRequest, "invalid job id %q", id)
	}
	b, err := os.ReadFile(r.jobPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, proto.Errorf(proto.ErrNotFound, "no job %s", id)
	}
	if err != nil {
		return nil, err
	}
	var j JobRecord
	return &j, json.Unmarshal(b, &j)
}

func (r Root) WriteJob(j *JobRecord) error {
	b, _ := json.MarshalIndent(j, "", "  ")
	return atomicWrite(r.jobPath(j.ID), b, 0o600)
}

// updateJob applies fn to the freshest copy of the record. Writers are the
// session (once), the wrapper, and cancel; they touch disjoint fields.
func (r Root) updateJob(id string, fn func(*JobRecord)) error {
	j, err := r.ReadJob(id)
	if err != nil {
		return err
	}
	fn(j)
	return r.WriteJob(j)
}

// jobAlive is the lock liveness check: a job owns its workspace while pueue
// reports it queued or running.
func (r Root) jobAlive(jobID string, task int) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := r.Pueue().Status(ctx)
	if err != nil {
		// pueued unreachable: be conservative and keep the lock. doctor
		// reports the queue down; a reboot clears locks anyway.
		return true
	}
	t, ok := st.Find(task, "ob:"+jobID)
	if !ok {
		return false
	}
	ts, err := t.Decode()
	return err == nil && !ts.State.Terminal()
}

// Submit records a job and enqueues `outboard mac exec --job <id>` in the
// job's lane. The command string pueue persists contains only our binary
// path and the job id.
func (r Root) Submit(ctx context.Context, spec proto.JobSpec, ws *Workspace, onID func(id string) error) (*JobRecord, error) {
	if spec.Lane == "" {
		spec.Lane = proto.LaneLight
	}
	if len(spec.Argv) == 0 {
		return nil, proto.Errorf(proto.ErrBadRequest, "empty command")
	}
	p := r.Pueue()
	st, err := p.Status(ctx)
	if err != nil {
		return nil, err
	}
	if _, ok := st.Groups[spec.Lane]; !ok || spec.Lane == "default" {
		return nil, &proto.Error{Code: proto.ErrLaneUnknown, Message: fmt.Sprintf("lane %q does not exist", spec.Lane),
			Hint: "lanes are heavy, light and gui; run `outboard setup` if they are missing"}
	}
	if spec.Xcode != "" {
		if _, err := ResolveXcode(spec.Xcode); err != nil {
			return nil, err
		}
	}
	j := &JobRecord{ID: newJobID(), Spec: spec, Created: time.Now().UTC()}
	j.Dir = os.Getenv("HOME")
	if ws != nil {
		j.Workspace, j.WSDir, j.ClientID = ws.Key, ws.Dir, ws.ClientID
		j.Dir = ws.Src()
		if spec.Cwd != "" {
			if err := ValidatePath(spec.Cwd); err != nil {
				return nil, proto.Errorf(proto.ErrBadRequest, "cwd: %v", err)
			}
			j.Dir = filepath.Join(ws.Src(), spec.Cwd)
		}
	}
	secrets := j.Spec.Secrets
	j.Spec.Secrets = nil
	if len(secrets) > 0 {
		b, _ := json.Marshal(secrets)
		f, err := os.OpenFile(r.Path("secrets", j.ID), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		_, err = f.Write(b)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, err
		}
	}
	if err := r.WriteJob(j); err != nil {
		return nil, err
	}
	if onID != nil {
		if err := onID(j.ID); err != nil {
			return nil, err
		}
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := shellQuote(self) + " mac exec --job " + j.ID
	if os.Getenv("OUTBOARD_HOME") != "" {
		// The wrapper must find the same root; HOME is the only env pueue
		// gets from us, so pass the root explicitly.
		cmd = "OUTBOARD_HOME=" + shellQuote(r.Dir) + " " + cmd
	}
	task, err := p.Add(ctx, spec.Lane, "ob:"+j.ID, os.Getenv("HOME"), cmd)
	if err != nil {
		os.Remove(r.Path("secrets", j.ID))
		os.Remove(r.jobPath(j.ID))
		return nil, err
	}
	j.Task = task
	return j, r.updateJob(j.ID, func(x *JobRecord) { x.Task = task })
}

// Info joins the job record with pueue's view of the task.
func (r Root) Info(j *JobRecord, st *jobs.Status) proto.JobInfo {
	info := proto.JobInfo{
		ID: j.ID, Task: j.Task, Lane: j.Spec.Lane, Workspace: j.Workspace, Dir: j.Dir,
		ClientID: j.ClientID, Command: summarize(j.Spec), Label: j.Spec.Label, Meta: j.Spec.Meta,
		Created: j.Created, State: proto.StateLost,
	}
	if t, ok := st.Find(j.Task, "ob:"+j.ID); ok {
		if ts, err := t.Decode(); err == nil {
			info.State, info.ExitCode, info.Started, info.Ended = ts.State, ts.ExitCode, ts.Start, ts.End
		}
	}
	if j.Wrapper != nil && info.State.Terminal() {
		code := j.Wrapper.ExitCode
		info.ExitCode = &code
	}
	if j.Cancelled && (info.State.Terminal() || info.State == proto.StateLost) {
		info.State = proto.StateCancelled
	}
	if info.State == proto.StateLost && j.Wrapper != nil {
		// pueue state was cleaned; the wrapper outcome is still authoritative.
		code := j.Wrapper.ExitCode
		info.ExitCode, info.Ended = &code, &j.Wrapper.Ended
		info.State = proto.StateFailed
		if code == 0 {
			info.State = proto.StateSucceeded
		}
	}
	return info
}

// summarize renders the command the way a shell would need it typed.
func summarize(s proto.JobSpec) string {
	if s.Shell {
		return s.Argv[0]
	}
	q := make([]string, len(s.Argv))
	for i, a := range s.Argv {
		q[i] = shellQuote(a)
	}
	c := strings.Join(q, " ")
	if len(c) > 200 {
		c = c[:197] + "..."
	}
	return c
}

// Wait polls until the job is terminal or the timeout elapses. A timeout is
// not an error: the returned state tells the agent to wait again.
func (r Root) Wait(ctx context.Context, id string, timeout time.Duration) (proto.JobInfo, error) {
	deadline := time.Now().Add(timeout)
	for {
		j, err := r.ReadJob(id)
		if err != nil {
			return proto.JobInfo{}, err
		}
		st, err := r.Pueue().Status(ctx)
		if err != nil {
			return proto.JobInfo{}, err
		}
		info := r.Info(j, st)
		if info.State.Terminal() || time.Now().After(deadline) {
			return info, nil
		}
		select {
		case <-ctx.Done():
			return info, nil
		case <-time.After(time.Second):
		}
	}
}

// Cancel stops a job: queued jobs are removed; running ones get SIGTERM on
// their process group, then pueue's kill (SIGKILL to the group) after a
// grace period. The workspace lock is released either way.
func (r Root) Cancel(ctx context.Context, id string, grace time.Duration) (proto.JobInfo, error) {
	j, err := r.ReadJob(id)
	if err != nil {
		return proto.JobInfo{}, err
	}
	p := r.Pueue()
	r.updateJob(id, func(x *JobRecord) { x.Cancelled = true })
	j.Cancelled = true
	st, err := p.Status(ctx)
	if err != nil {
		return proto.JobInfo{}, err
	}
	info := r.Info(j, st)
	if info.State == proto.StateQueued {
		if p.Remove(ctx, j.Task) == nil {
			os.Remove(r.Path("secrets", id))
		}
		if st, err = p.Status(ctx); err == nil {
			info = r.Info(j, st)
		}
	}
	if info.State == proto.StateRunning {
		if fresh, err := r.ReadJob(id); err == nil && fresh.PGID > 1 {
			j = fresh
			syscall.Kill(-j.PGID, syscall.SIGTERM)
		}
		info, _ = r.Wait(ctx, id, grace)
		if !info.State.Terminal() {
			p.Kill(ctx, j.Task)
			info, _ = r.Wait(ctx, id, 10*time.Second)
		}
	}
	if j.WSDir != "" {
		ws := Workspace{Root: r, Dir: j.WSDir}
		ws.Lock().ReleaseJob(id)
	}
	if !info.State.Terminal() {
		info.State = proto.StateCancelled
	}
	return info, nil
}

// List returns outboard jobs known to pueue plus recent records, newest first.
func (r Root) List(ctx context.Context, clientID string, limit int) ([]proto.JobInfo, error) {
	st, err := r.Pueue().Status(ctx)
	if err != nil {
		return nil, err
	}
	paths, _ := filepath.Glob(r.Path("jobs", "j*.json"))
	sort.Sort(sort.Reverse(sort.StringSlice(paths))) // ids sort by time
	var out []proto.JobInfo
	for _, p := range paths {
		if limit > 0 && len(out) >= limit {
			break
		}
		j, err := r.ReadJob(strings.TrimSuffix(filepath.Base(p), ".json"))
		if err != nil || (clientID != "" && j.ClientID != clientID) {
			continue
		}
		out = append(out, r.Info(j, st))
	}
	return out, nil
}

func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-+=:") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Logs live in pueue until prune cleans finished tasks, after which pueue
// reuses task numbers: a job's task number then names another job's task.
// So logs are only read from pueue when the task's label is still the job's,
// and prune saves each finished job's log first (capped).
const savedLogLines = 20000

func (r Root) jobLogPath(id string) string { return r.Path("jobs", id+".log") }

func (r Root) saveLogs(ctx context.Context, st *jobs.Status) {
	for _, t := range st.Tasks {
		ts, err := t.Decode()
		if err != nil || !ts.State.Terminal() || t.Label == nil || !strings.HasPrefix(*t.Label, "ob:") {
			continue
		}
		id := strings.TrimPrefix(*t.Label, "ob:")
		if out, err := r.Pueue().Log(ctx, t.ID, savedLogLines); err == nil {
			atomicWrite(r.jobLogPath(id), []byte(out), 0o600)
		}
	}
}

// JobLog returns the last lines of a job's output (all of it when lines <= 0).
func (r Root) JobLog(ctx context.Context, j *JobRecord, lines int) (string, error) {
	st, err := r.Pueue().Status(ctx)
	if err != nil {
		return "", err
	}
	if _, ok := st.Find(j.Task, "ob:"+j.ID); ok {
		return r.Pueue().Log(ctx, j.Task, lines)
	}
	b, err := os.ReadFile(r.jobLogPath(j.ID))
	if err != nil {
		return "", proto.Errorf(proto.ErrNotFound, "the output of job %s is no longer kept", j.ID)
	}
	out := string(b)
	if lines > 0 {
		ls := strings.SplitAfter(out, "\n")
		if n := len(ls); n > lines+1 {
			out = strings.Join(ls[n-lines-1:], "")
		}
	}
	return out, nil
}

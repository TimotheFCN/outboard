// Package jobs is the thin seam around pueue. outboard never reimplements
// queueing, persistence, logs or lanes; it only shells out to the pinned
// pueue CLI against outboard's own pueued profile.
package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"outboard/internal/proto"
)

// Pueue runs the pueue CLI with an explicit config file and a scrubbed
// environment: pueue persists the caller's environment into its state file,
// so nothing but the bare minimum may be present when we call `pueue add`.
type Pueue struct {
	Bin    string // absolute path; non-interactive SSH has a minimal PATH
	Config string // pueue.yml written by setup
}

func (p *Pueue) cmd(ctx context.Context, args ...string) *exec.Cmd {
	full := append([]string{"--color", "never", "-c", p.Config}, args...)
	c := exec.CommandContext(ctx, p.Bin, full...)
	c.Env = []string{
		"HOME=" + os.Getenv("HOME"),
		"PATH=/usr/bin:/bin",
		"LANG=C",
	}
	return c
}

func (p *Pueue) run(ctx context.Context, args ...string) ([]byte, error) {
	c := p.cmd(ctx, args...)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if strings.Contains(msg, "connecting to daemon") || strings.Contains(msg, "Failed to initialize client") {
			return nil, &proto.Error{Code: proto.ErrQueueDown, Message: "pueued is not reachable: " + firstLine(msg),
				Hint: "run `outboard doctor`; pueued must run as a LaunchAgent in the GUI session"}
		}
		return nil, fmt.Errorf("pueue %s: %w: %s", args[0], err, firstLine(msg))
	}
	return out, nil
}

func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		// pueue's color-eyre output starts with "Error:" then numbered lines.
		if l != "" && l != "Error:" {
			return l
		}
	}
	return s
}

// Add enqueues `command` (already shell-safe; we only ever pass our own exec
// wrapper invocation) in the given group, labelled with the outboard job ID.
func (p *Pueue) Add(ctx context.Context, group, label, cwd, command string) (int, error) {
	out, err := p.run(ctx, "add", "--print-task-id", "--group", group, "--label", label,
		"--working-directory", cwd, "--", command)
	if err != nil {
		return 0, err
	}
	id, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("pueue add returned %q", out)
	}
	return id, nil
}

// Remove drops a queued task. Kill signals a running one.
func (p *Pueue) Remove(ctx context.Context, id int) error {
	_, err := p.run(ctx, "remove", strconv.Itoa(id))
	return err
}

func (p *Pueue) Kill(ctx context.Context, id int) error {
	_, err := p.run(ctx, "kill", strconv.Itoa(id))
	return err
}

// Clean drops finished tasks from pueue's state file.
func (p *Pueue) Clean(ctx context.Context) error {
	_, err := p.run(ctx, "clean")
	return err
}

// Log returns the tail (lines>0) or the full output of a task.
func (p *Pueue) Log(ctx context.Context, id int, lines int) (string, error) {
	args := []string{"log", "--json"}
	if lines > 0 {
		args = append(args, "--lines", strconv.Itoa(lines))
	} else {
		args = append(args, "--full")
	}
	out, err := p.run(ctx, append(args, strconv.Itoa(id))...)
	if err != nil {
		return "", err
	}
	var m map[string]struct {
		Output string `json:"output"`
	}
	if err := json.Unmarshal(out, &m); err != nil {
		return "", fmt.Errorf("parse pueue log: %w", err)
	}
	t, ok := m[strconv.Itoa(id)]
	if !ok {
		return "", proto.Errorf(proto.ErrNotFound, "pueue task %d has no log", id)
	}
	return t.Output, nil
}

// Follow streams a running task's output to w until it ends.
func (p *Pueue) Follow(ctx context.Context, id int, stdout, stderr *os.File) error {
	c := p.cmd(ctx, "follow", strconv.Itoa(id))
	c.Stdout, c.Stderr = stdout, stderr
	return c.Run()
}

// GroupAdd creates or resizes a lane.
func (p *Pueue) GroupAdd(ctx context.Context, name string, parallel int) error {
	st, err := p.Status(ctx)
	if err != nil {
		return err
	}
	if _, ok := st.Groups[name]; !ok {
		if _, err := p.run(ctx, "group", "add", name, "--parallel", strconv.Itoa(parallel)); err != nil {
			return err
		}
	}
	_, err = p.run(ctx, "parallel", "--group", name, strconv.Itoa(parallel))
	return err
}

// Status is the subset of `pueue status --json` outboard relies on.
type Status struct {
	Tasks  map[string]Task  `json:"tasks"`
	Groups map[string]Group `json:"groups"`
}

type Group struct {
	Status   string `json:"status"`
	Parallel int    `json:"parallel_tasks"`
}

type Task struct {
	ID     int             `json:"id"`
	Group  string          `json:"group"`
	Label  *string         `json:"label"`
	Path   string          `json:"path"`
	Status json.RawMessage `json:"status"`
}

func (p *Pueue) Status(ctx context.Context) (*Status, error) {
	out, err := p.run(ctx, "status", "--json")
	if err != nil {
		return nil, err
	}
	return ParseStatus(out)
}

func ParseStatus(b []byte) (*Status, error) {
	var s Status
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("parse pueue status: %w", err)
	}
	return &s, nil
}

// Find returns the task with this id if its label matches; pueue ids are
// reused after `pueue clean`, so the label (our job ID) guards against
// mistaking a new task for an old one.
func (s *Status) Find(id int, label string) (Task, bool) {
	t, ok := s.Tasks[strconv.Itoa(id)]
	if !ok || t.Label == nil || *t.Label != label {
		return Task{}, false
	}
	return t, true
}

// TaskState is a decoded pueue task status.
type TaskState struct {
	State    proto.JobState
	ExitCode *int
	Enqueued *time.Time
	Start    *time.Time
	End      *time.Time
}

// Decode maps pueue 4.x status variants onto outboard job states. Observed
// shapes (pueue 4.0.5):
//
//	{"Queued":{"enqueued_at":...}}
//	{"Running":{"enqueued_at":...,"start":...}}
//	{"Done":{"enqueued_at","start","end","result":"Success"|"Killed"|{"Failed":3}|...}}
//	"Locked" / {"Stashed":{...}} / {"Paused":{...}}
func (t Task) Decode() (TaskState, error) {
	var bare string
	if json.Unmarshal(t.Status, &bare) == nil {
		return TaskState{State: proto.StateQueued}, nil // Locked: about to start
	}
	var v map[string]struct {
		Enqueued *time.Time      `json:"enqueued_at"`
		Start    *time.Time      `json:"start"`
		End      *time.Time      `json:"end"`
		Result   json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(t.Status, &v); err != nil || len(v) != 1 {
		return TaskState{}, fmt.Errorf("unknown pueue status %s", t.Status)
	}
	for kind, d := range v {
		ts := TaskState{Enqueued: utc(d.Enqueued), Start: utc(d.Start), End: utc(d.End)}
		switch kind {
		case "Queued", "Stashed", "Locked":
			ts.State = proto.StateQueued
		case "Running", "Paused":
			ts.State = proto.StateRunning
		case "Done":
			ts.State, ts.ExitCode = decodeResult(d.Result)
		default:
			return TaskState{}, fmt.Errorf("unknown pueue status kind %q", kind)
		}
		return ts, nil
	}
	return TaskState{}, errors.New("unreachable")
}

func decodeResult(r json.RawMessage) (proto.JobState, *int) {
	zero, one := 0, 1
	var s string
	if json.Unmarshal(r, &s) == nil {
		switch s {
		case "Success":
			return proto.StateSucceeded, &zero
		case "Killed":
			return proto.StateCancelled, nil
		default: // Errored, DependencyFailed, ...
			return proto.StateFailed, &one
		}
	}
	var f map[string]json.RawMessage
	if json.Unmarshal(r, &f) == nil {
		if raw, ok := f["Failed"]; ok {
			var code int
			if json.Unmarshal(raw, &code) == nil {
				return proto.StateFailed, &code
			}
		}
	}
	return proto.StateFailed, &one
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

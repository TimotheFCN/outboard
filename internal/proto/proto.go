// Package proto is what the client and the Mac say to each other. The client
// starts `outboard mac <op>` (over SSH, or directly on the Mac itself), sends
// one JSON request on stdin and reads JSON lines. It always runs a Mac binary
// of its own version, kept side by side under ~/.outboard/bin/<version>, so
// both ends agree by construction.
package proto

import (
	"errors"
	"fmt"
	"time"
)

// Version is set at build time.
var Version = "v0.0.0-dev"

// Origin is where a request comes from: a directory on a client. For a git
// worktree, Path is its root, and the Mac keeps one copy of it.
type Origin struct {
	Client string `json:"client"`
	Path   string `json:"path"`
	Repo   string `json:"repo,omitempty"` // root commit: copies of a repo share its history
	Head   string `json:"head,omitempty"` // the worktree's commit
}

// Job is a command to run.
type Job struct {
	Argv   []string          `json:"argv"`          // one element: a bash script
	Cwd    string            `json:"cwd,omitempty"` // relative to the copy, or absolute
	Env    map[string]string `json:"env,omitempty"`
	Clean  bool              `json:"clean,omitempty"` // Env is the whole environment
	Stdin  []byte            `json:"stdin,omitempty"`
	Screen bool              `json:"screen,omitempty"` // needs the screen to itself
	Detach bool              `json:"detach,omitempty"` // nobody waits for it
}

// Request is the one line a client sends; each op reads its own fields.
type Request struct {
	From  Origin   `json:"from"`
	Sync  bool     `json:"sync,omitempty"`  // run: update the copy first
	Files []string `json:"files,omitempty"` // run: everything the copy should hold
	Job   *Job     `json:"job,omitempty"`
	ID    string   `json:"id,omitempty"`   // logs, cancel: "" is the origin's latest job
	Pos   int64    `json:"pos,omitempty"`  // logs: continue from here
	Tail  int      `json:"tail,omitempty"` // logs: the last lines only, without waiting
	Paths []string `json:"paths,omitempty"`
	Setup *Setup   `json:"setup,omitempty"`
}

// Setup options.
type Setup struct {
	Check    bool   `json:"check,omitempty"`    // change nothing
	Password string `json:"password,omitempty"` // the Mac account's, for auto login
}

// Line is one line of an op's output.
type Line struct {
	Hello *Hello   `json:"hello,omitempty"` // always first
	Which []string `json:"which,omitempty"` // run: which of these worktrees still exist? Answer with Exist
	Ready *Ready   `json:"ready,omitempty"` // run: transfer now, then send Synced
	Job   *Info    `json:"job,omitempty"`   // run, logs: what follows is this job's

	Out  []byte `json:"out,omitempty"`  // the job's stdout
	Err  []byte `json:"err,omitempty"`  // the job's stderr
	Note string `json:"note,omitempty"` // outboard's own messages
	Pos  int64  `json:"pos,omitempty"`  // position in the log after this line
	Done *Info  `json:"done,omitempty"` // the job as it stands: the last line

	Result any    `json:"result,omitempty"` // other ops
	Error  *Error `json:"error,omitempty"`
}

type Hello struct {
	Version     string `json:"version"`
	Rsync       string `json:"rsync"`
	ReceivePack string `json:"receive_pack"`
}

// Ready says where the copy is.
type Ready struct {
	Dir  string `json:"dir"`
	Push string `json:"push,omitempty"` // git repository that lacks Origin.Head
	Ref  string `json:"ref,omitempty"`  // where to push it
}

// Exist answers Which.
type Exist struct {
	Paths []string `json:"paths"`
}

// Synced ends the transfer.
type Synced struct {
	OK bool `json:"ok"`
}

// Info describes a job.
type Info struct {
	ID      string     `json:"id"`
	Command string     `json:"command"`
	Client  string     `json:"client"`
	Path    string     `json:"path"` // the directory it was started from, on Client
	Dir     string     `json:"dir"`  // where it runs, on the Mac
	Screen  bool       `json:"screen,omitempty"`
	Started time.Time  `json:"started"`
	Ended   *time.Time `json:"ended,omitempty"`
	Exit    *int       `json:"exit,omitempty"` // nil: running, or killed with the Mac
	Running bool       `json:"running,omitempty"`
	PID     int        `json:"pid,omitempty"`
}

// Error codes.
const (
	Unreachable = "mac_unreachable"
	Missing     = "not_installed" // this version isn't on the Mac yet
	Usage       = "usage"
	NotFound    = "not_found"
	Internal    = "internal"
)

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

func (e *Error) Error() string {
	if e.Hint != "" {
		return e.Message + "\n  " + e.Hint
	}
	return e.Message
}

func Errorf(code, format string, a ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, a...)}
}

// AsError turns any error into one with a code.
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return Errorf(Internal, "%v", err)
}

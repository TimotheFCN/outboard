// Package proto defines the wire contract between the Linux client and the
// Mac-side helper (the same binary, invoked as `outboard mac <op>` over SSH).
//
// Compatibility model:
//   - Version: the client always invokes a Mac binary of exactly its own
//     version (installed side by side under <root>/bin/<version>/), so the
//     request/response shapes only need to agree within one release.
//   - Layout: on-disk Mac state (workspaces, locks, job records) is shared by
//     every installed version. A Mac binary refuses to touch state whose
//     layout number differs from LayoutVersion, so mismatched lock or sync
//     logic can never corrupt workspaces.
package proto

import (
	"encoding/json"
	"fmt"
	"time"
)

// Version is the release version, overridden at build time with
// -ldflags "-X outboard/internal/proto.Version=v0.1.0".
var Version = "v0.0.0-dev"

// LayoutVersion must be bumped whenever the meaning of anything under the
// Mac state root changes (lock format, workspace layout, job records).
const LayoutVersion = 2 // 2: copies are linked worktrees of repos/<repo>.git

// Lanes are pueue groups. Their capacities are owned by setup; the client
// only names them.
const (
	LaneHeavy = "heavy"
	LaneLight = "light"
	LaneGUI   = "gui"
)

// DefaultLaneCapacity is what setup creates. heavy must match xcslot's cap.
var DefaultLaneCapacity = map[string]int{LaneHeavy: 1, LaneLight: 4, LaneGUI: 1}

// Job states exposed to agents. Keep these stable: skills depend on them.
type JobState string

const (
	StateQueued         JobState = "queued"
	StateQueuedBehindVM JobState = "queued_behind_vm" // reserved for post-v1 VMs
	StateRunning        JobState = "running"
	StateSucceeded      JobState = "succeeded"
	StateFailed         JobState = "failed"
	StateCancelled      JobState = "cancelled"
	StateLost           JobState = "lost" // pueue no longer knows the task
)

// Terminal reports whether a job in this state will never change again.
func (s JobState) Terminal() bool {
	switch s {
	case StateSucceeded, StateFailed, StateCancelled, StateLost:
		return true
	}
	return false
}

// Error codes. Agents branch on these, not on messages.
const (
	ErrUnreachable     = "mac_unreachable"  // do not retry; tell the human
	ErrVersionMismatch = "version_mismatch" // install the matching Mac binary
	ErrRemoteMissing   = "remote_binary_missing"
	ErrLayoutMismatch  = "layout_mismatch"
	ErrWorkspaceBusy   = "workspace_busy" // another job holds the worktree lock
	ErrNotFound        = "not_found"
	ErrBadRequest      = "bad_request"
	ErrLaneUnknown     = "lane_unknown"
	ErrXcodeMissing    = "xcode_not_installed"
	ErrQueueDown       = "queue_unavailable" // pueued not running
	ErrConflict        = "patch_conflict"
	ErrCaseCollision   = "case_collision"
	ErrTimeout         = "timeout"
	ErrInterrupted     = "interrupted" // the client gave up; Mac-side jobs keep running
	ErrInternal        = "internal"
)

// Error is the structured error every command emits in --json mode.
type Error struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Hint    string         `json:"hint,omitempty"`
	Retry   bool           `json:"retry"`
	Details map[string]any `json:"details,omitempty"`
}

func (e *Error) Error() string {
	if e.Hint != "" {
		return fmt.Sprintf("%s: %s (%s)", e.Code, e.Message, e.Hint)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Errorf builds a non-retryable structured error.
func Errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Hello is the first line every Mac-side op writes.
type Hello struct {
	Version       string `json:"version"`
	Layout        int    `json:"layout"`
	Root          string `json:"root"`
	CaseSensitive bool   `json:"case_sensitive"` // of the workspace volume
	BootSession   string `json:"boot_session"`
	Rsync         string `json:"rsync"` // absolute path; never openrsync
}

// WorkspaceRef identifies a per-worktree copy on the Mac. The key is derived
// from (persistent client ID, canonical worktree path), never remote+branch.
type WorkspaceRef struct {
	ClientID string `json:"client_id"`
	Path     string `json:"path"`              // canonical Linux worktree path
	RepoID   string `json:"repo_id,omitempty"` // root commit hash; copies of a repo share one git common dir
	Head     string `json:"head,omitempty"`    // Linux HEAD commit, recorded in the snapshot message
}

// Request is the single JSON line a client writes to `outboard mac <op>`.
// Arguments travel on stdin rather than argv so nothing needs shell quoting
// and nothing sensitive shows up in process listings.
type Request struct {
	Op        string       `json:"op"`
	Sync      *SyncRequest `json:"sync,omitempty"`
	Spec      *JobSpec     `json:"spec,omitempty"` // run without a workspace
	Job       string       `json:"job,omitempty"`
	Timeout   int          `json:"timeout_s,omitempty"`
	Lines     int          `json:"lines,omitempty"`
	Workspace string       `json:"workspace,omitempty"` // key
	From      string       `json:"from,omitempty"`
	Path      string       `json:"path,omitempty"`
	ClientID  string       `json:"client_id,omitempty"`
	Limit     int          `json:"limit,omitempty"`
	// Options carries op-specific settings (prune, setup, doctor).
	Options json.RawMessage `json:"options,omitempty"`
}

// Envelope is one line of Mac-side output.
type Envelope struct {
	Hello  *Hello     `json:"hello,omitempty"`
	Ready  *SyncReady `json:"ready,omitempty"`
	Result any        `json:"result,omitempty"`
	Error  *Error     `json:"error,omitempty"`
}

// SyncRequest opens a sync session. Files is the complete set of paths that
// should exist in the copy (git-tracked + unignored untracked + opt-ins).
// OptIn lists the ignored files the project explicitly opted in (typically
// secrets): they are synced but never snapshotted, so never patched back.
type SyncRequest struct {
	Workspace WorkspaceRef `json:"workspace"`
	Files     []string     `json:"files"`
	OptIn     []string     `json:"opt_in,omitempty"`
	Job       *JobSpec     `json:"job,omitempty"` // submit under the same lock
	// SkipSync takes the lock and submits Job against the copy as it is.
	SkipSync bool `json:"skip_sync,omitempty"`
}

// SyncReady tells the client where to rsync to.
type SyncReady struct {
	Dest   string `json:"dest"`
	Rsync  string `json:"rsync"` // absolute remote rsync path (never openrsync)
	Seeded string `json:"seeded_from,omitempty"`
	Fresh  bool   `json:"fresh"`
}

// SyncCommit is sent by the client after rsync finishes.
type SyncCommit struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// SyncResult is the final line of a sync session.
type SyncResult struct {
	Workspace string `json:"workspace"` // key
	// RepoCache is a persistent per-repository directory on the Mac, shared
	// by every worktree of the repo (e.g. cached Expo dev clients). Jobs see
	// it as $OUTBOARD_REPO_CACHE.
	RepoCache string    `json:"repo_cache,omitempty"`
	Dir       string    `json:"dir"` // absolute copy path on the Mac
	BaseTree  string    `json:"base_tree"`
	Deleted   int       `json:"deleted"`
	Files     int       `json:"files"`
	Job       *JobInfo  `json:"job,omitempty"`
	Timing    SyncTimes `json:"timing_ms"`
}

type SyncTimes struct {
	List     int64 `json:"list"`  // client: git listing
	Rsync    int64 `json:"rsync"` // client: transfer
	Total    int64 `json:"total"` // client: end to end
	Lock     int64 `json:"lock"`
	Prepare  int64 `json:"prepare"`
	Snapshot int64 `json:"snapshot"`
	Submit   int64 `json:"submit,omitempty"`
}

// JobSpec is everything needed to run a command. It is written to a 0600
// file on the Mac; pueue only ever sees `outboard mac exec --job <id>`, so
// neither argv nor env reaches pueue's persisted state.
type JobSpec struct {
	Lane    string            `json:"lane"`
	Argv    []string          `json:"argv"`
	Shell   bool              `json:"shell,omitempty"` // run argv[0] as a bash script (Homebrew bash 5)
	Env     map[string]string `json:"env,omitempty"`   // non-secret extras
	Cwd     string            `json:"cwd,omitempty"`   // relative to the workspace copy
	Xcode   string            `json:"xcode,omitempty"` // e.g. "26.1"; resolved to DEVELOPER_DIR
	Label   string            `json:"label,omitempty"`
	Meta    map[string]string `json:"meta,omitempty"` // e.g. expo cache key
	Secrets map[string]string `json:"secrets,omitempty"`
	// NoWorkspace runs in $HOME without a lock (host-level commands).
	NoWorkspace bool `json:"no_workspace,omitempty"`
}

// JobInfo describes a job to agents.
type JobInfo struct {
	ID        string            `json:"id"`
	Task      int               `json:"pueue_task"`
	Lane      string            `json:"lane"`
	State     JobState          `json:"state"`
	ExitCode  *int              `json:"exit_code,omitempty"`
	Workspace string            `json:"workspace,omitempty"`
	Dir       string            `json:"dir,omitempty"`
	ClientID  string            `json:"client_id,omitempty"`
	Command   string            `json:"command"`
	Label     string            `json:"label,omitempty"`
	Meta      map[string]string `json:"meta,omitempty"`
	Created   time.Time         `json:"created"`
	Started   *time.Time        `json:"started,omitempty"`
	Ended     *time.Time        `json:"ended,omitempty"`
}

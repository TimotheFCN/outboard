package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"outboard/internal/mac"
	"outboard/internal/proto"
)

// SyncOutcome is printed by `sync` and embedded in `run`.
type SyncOutcome struct {
	proto.SyncResult
	Worktree    string   `json:"worktree"`
	Transferred int      `json:"transferred"`
	Seeded      string   `json:"seeded_from,omitempty"`
	Skipped     []Skip   `json:"skipped"`
	OptIn       []string `json:"opt_in"`
}

// SyncOptions controls a sync session.
type SyncOptions struct {
	Job      *proto.JobSpec
	SkipSync bool // take the lock and submit, but transfer nothing
}

// Sync mirrors a worktree into its per-worktree copy on the Mac under the
// workspace lock, optionally submitting a job under the same lock.
func Sync(ctx context.Context, t Transport, clientID string, wt *Worktree, rc *RepoConfig, opt SyncOptions) (*SyncOutcome, error) {
	start := time.Now()
	out := &SyncOutcome{Worktree: wt.Root, Skipped: []Skip{}, OptIn: []string{}}
	var listMS int64
	req := &proto.SyncRequest{
		Workspace: proto.WorkspaceRef{ClientID: clientID, Path: wt.Root, RepoID: wt.RepoID, Head: wt.Head},
		Job:       opt.Job,
		SkipSync:  opt.SkipSync,
	}
	if !opt.SkipSync {
		l, err := ListFiles(wt.Root, rc)
		if err != nil {
			return nil, err
		}
		req.Files, req.OptIn = l.Files, l.OptIn
		if l.Skipped != nil {
			out.Skipped = l.Skipped
		}
		if l.OptIn != nil {
			out.OptIn = l.OptIn
		}
		listMS = time.Since(start).Milliseconds()
		if len(l.CaseDups) > 0 {
			// Checked against the Mac volume after hello, below.
			out.Skipped = append(out.Skipped, Skip{Path: strings.Join(l.CaseDups, ", "), Reason: "case collision"})
		}
		c, err := Dial(ctx, t, "sync")
		if err != nil {
			return nil, err
		}
		defer c.Close()
		if len(l.CaseDups) > 0 && !c.Hello.CaseSensitive {
			return nil, &proto.Error{Code: proto.ErrCaseCollision,
				Message: "paths differ only by case and would collide on the Mac's case-insensitive volume",
				Hint:    "rename them, exclude one in .outboard.json, or put Mac workspaces on a case-sensitive APFS volume",
				Details: map[string]any{"collisions": l.CaseDups}}
		}
		return finishSync(ctx, c, t, wt, req, out, start, listMS)
	}
	c, err := Dial(ctx, t, "sync")
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return finishSync(ctx, c, t, wt, req, out, start, listMS)
}

func finishSync(ctx context.Context, c *Conn, t Transport, wt *Worktree, req *proto.SyncRequest, out *SyncOutcome, start time.Time, listMS int64) (*SyncOutcome, error) {
	var rsyncMS int64
	if err := c.Send(proto.Request{Op: "sync", Sync: req}); err != nil {
		return nil, err
	}
	env, err := c.Next()
	if err != nil {
		return nil, err
	}
	if !req.SkipSync {
		if env.Ready == nil {
			return nil, proto.Errorf(proto.ErrInternal, "expected ready from Mac")
		}
		out.Seeded = env.Ready.Seeded
		r0 := time.Now()
		n, rerr := rsyncTo(ctx, t, wt.Root, req.Files, env.Ready)
		rsyncMS = time.Since(r0).Milliseconds()
		out.Transferred = n
		commit := proto.SyncCommit{OK: rerr == nil}
		if rerr != nil {
			commit.Error = rerr.Error()
		}
		if err := c.Send(commit); err != nil {
			return nil, err
		}
		if rerr != nil {
			c.Next() // let the Mac side release the lock
			return nil, rerr
		}
		if env, err = c.Next(); err != nil {
			return nil, err
		}
	}
	if err := decode(env.Result, &out.SyncResult); err != nil {
		return nil, err
	}
	out.Timing.List, out.Timing.Rsync = listMS, rsyncMS
	out.Timing.Total = time.Since(start).Milliseconds()
	return out, nil
}

var transferredRe = regexp.MustCompile(`Number of regular files transferred: ([0-9,]+)`)

// rsyncTo pushes exactly the listed files. --files-from keeps git's view of
// the tree authoritative; deletions are handled by the Mac from manifests.
// Mtimes are preserved so rsync's quick check and Xcode's incremental
// builds both stay cheap without checksumming the repo.
func rsyncTo(ctx context.Context, t Transport, root string, files []string, ready *proto.SyncReady) (int, error) {
	dest, extra := t.RsyncTarget(ready.Dest, ready.Rsync)
	args := append([]string{
		"--recursive", "--links", "--perms", "--times",
		"--files-from=-", "--from0",
		"--safe-links",
		"--delete-missing-args", // vanished since listing: drop it on the Mac too
		"--protect-args",
		"--timeout=120",
		"--stats",
		"--chmod=u+rw",
	}, extra...)
	args = append(args, root+"/", dest)
	cmd := exec.CommandContext(ctx, LocalRsync(), args...)
	cmd.Stdin = strings.NewReader(strings.Join(files, "\x00"))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if strings.Contains(stderr.String(), "connection unexpectedly closed") || strings.Contains(stderr.String(), "timed out") {
			return 0, &proto.Error{Code: proto.ErrUnreachable, Message: "rsync lost the Mac: " + lastLine(stderr.String()),
				Hint: "the Mac went offline during sync; do not retry blindly"}
		}
		return 0, fmt.Errorf("rsync: %v: %s", err, lastLine(stderr.String()))
	}
	n := 0
	if m := transferredRe.FindStringSubmatch(stdout.String()); m != nil {
		n, _ = strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
	}
	return n, nil
}

// LocalRsync prefers a real rsync over macOS's openrsync.
func LocalRsync() string {
	if runtime.GOOS == "darwin" {
		return mac.RsyncBin()
	}
	return "rsync"
}

func decode(in any, v any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// WorkspaceKey is the key of the current worktree's copy, computable locally.
func WorkspaceKey(clientID string, wt *Worktree) string {
	return mac.WorkspaceKey(clientID, wt.Root)
}

// PullArtifact fetches a file or directory from the Mac. Artifacts stay on
// the Mac unless an agent explicitly asks for them.
func PullArtifact(ctx context.Context, t Transport, workspace, path, dest string) (string, error) {
	var r struct {
		Path  string `json:"path"`
		IsDir bool   `json:"is_dir"`
	}
	hello, err := Call(ctx, t, "resolve", proto.Request{Workspace: workspace, Path: path}, &r)
	if err != nil {
		return "", err
	}
	if dest == "" {
		dest = "."
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return "", err
	}
	src, extra := t.RsyncTarget(r.Path, hello.Rsync)
	args := append([]string{"--archive", "--protect-args", "--timeout=120", "--delete"}, extra...)
	args = append(args, src, dest+"/")
	cmd := exec.CommandContext(ctx, LocalRsync(), args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("rsync: %v: %s", err, lastLine(stderr.String()))
	}
	return filepath.Join(dest, filepath.Base(r.Path)), nil
}

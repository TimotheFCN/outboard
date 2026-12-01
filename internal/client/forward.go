package client

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"outboard/internal/proto"
)

// Forward is one reverse tunnel: the Mac's localhost:MacPort reaches this
// machine's localhost:LocalPort (e.g. Metro or a web dev server for one worktree).
type Forward struct {
	LocalPort int `json:"local_port"`
	MacPort   int `json:"mac_port"`
}

// ForwardEvent is printed as one JSON line per state change, so an agent
// running `outboard forward` in the background can tail it.
type ForwardEvent struct {
	Time     time.Time `json:"time"`
	Event    string    `json:"event"` // up, down, retry, stopped
	Forwards []Forward `json:"forwards"`
	Error    string    `json:"error,omitempty"`
	Hint     string    `json:"hint,omitempty"`
}

// forwardArgs builds a dedicated (non-multiplexed) ssh for reverse tunnels:
// a mux master shared with short commands would tie the tunnel's lifetime
// to ControlPersist and make failures harder to see.
func (s *SSH) forwardArgs(fwds []Forward) []string {
	args := []string{
		"-N",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=5",
		"-o", "ServerAliveInterval=10",
		"-o", "ServerAliveCountMax=2",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
	}
	for _, f := range fwds {
		args = append(args, "-R", fmt.Sprintf("%d:localhost:%d", f.MacPort, f.LocalPort))
	}
	args = append(args, s.Extra...)
	return append(args, s.Host)
}

// RunForward keeps the tunnels up until ctx ends, reconnecting with backoff.
// The first connection failing for reachability reasons is fatal (fail fast:
// the Mac is offline); later drops are retried forever.
func RunForward(ctx context.Context, t Transport, fwds []Forward, events io.Writer, emit func(io.Writer, ForwardEvent)) error {
	s, ok := t.(*SSH)
	if !ok {
		emit(events, ForwardEvent{Time: time.Now().UTC(), Event: "up", Forwards: fwds,
			Hint: "local transport: the Mac side runs on this machine, no tunnel needed"})
		<-ctx.Done()
		return nil
	}
	backoff := time.Second
	everUp := false
	for {
		cmd := exec.CommandContext(ctx, "ssh", s.forwardArgs(fwds)...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		start := time.Now()
		if err := cmd.Start(); err != nil {
			return err
		}
		// ssh -N gives no "connected" signal; treat surviving the connect
		// timeout plus forward setup as up.
		upTimer := time.AfterFunc(6*time.Second, func() {
			emit(events, ForwardEvent{Time: time.Now().UTC(), Event: "up", Forwards: fwds,
				Hint: "Mac localhost ports now reach this machine; after a reconnect, clients holding a connection (an Expo dev client on Metro) must reconnect or be relaunched"})
		})
		err := cmd.Wait()
		wasUp := !upTimer.Stop()
		if ctx.Err() != nil {
			emit(events, ForwardEvent{Time: time.Now().UTC(), Event: "stopped", Forwards: fwds})
			return nil
		}
		msg := lastLine(stderr.String())
		if msg == "" && err != nil {
			msg = err.Error()
		}
		if strings.Contains(msg, "remote port forwarding failed") {
			return &proto.Error{Code: proto.ErrBadRequest, Message: "a Mac port is already in use: " + msg,
				Hint: "another worktree (or a stale tunnel) holds that port; pick another port per worktree"}
		}
		if !everUp && !wasUp {
			return classifySSH(err, stderr.Bytes())
		}
		everUp = true
		if wasUp && time.Since(start) > time.Minute {
			backoff = time.Second
		}
		emit(events, ForwardEvent{Time: time.Now().UTC(), Event: "down", Forwards: fwds, Error: msg})
		select {
		case <-ctx.Done():
			emit(events, ForwardEvent{Time: time.Now().UTC(), Event: "stopped", Forwards: fwds})
			return nil
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
		emit(events, ForwardEvent{Time: time.Now().UTC(), Event: "retry", Forwards: fwds})
	}
}

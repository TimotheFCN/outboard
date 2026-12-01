package mac

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"

	"outboard/internal/proto"
)

// WritePueueConfig writes outboard's own pueue profile. It never touches
// the user's default pueue config, so a personal pueued can coexist.
func (r Root) WritePueueConfig() error {
	if n := len(r.SocketPath()); n > 100 {
		// macOS limits sun_path to 104 bytes (found in spike 2).
		return fmt.Errorf("pueue socket path is %d bytes (max ~100): %s; use a shorter OUTBOARD_HOME", n, r.SocketPath())
	}
	cfg := fmt.Sprintf(`# Managed by outboard. Edit lanes with outboard setup, not by hand.
shared:
  pueue_directory: %q
  runtime_directory: %q
  use_unix_socket: true
  unix_socket_path: %q
daemon:
  default_parallel_tasks: 1
  pause_group_on_failure: false
  pause_all_on_failure: false
client:
  restart_in_place: false
`, r.Path("pueue", "data"), r.Path("run"), r.SocketPath())
	if err := os.MkdirAll(r.Path("pueue", "data"), 0o700); err != nil {
		return err
	}
	return atomicWrite(r.Path("pueue", "pueue.yml"), []byte(cfg), 0o600)
}

// EnsureLanes creates the heavy/light/gui groups with their capacities.
func (r Root) EnsureLanes(ctx context.Context, caps map[string]int) error {
	p := r.Pueue()
	for name, n := range caps {
		if err := p.GroupAdd(ctx, name, n); err != nil {
			return err
		}
	}
	return nil
}

// StartPueuedDev starts a daemonized pueued for development and tests. In
// production pueued is a LaunchAgent in the Aqua session (setup, Phase 2),
// which is what gives jobs GUI and TCC access.
func (r Root) StartPueuedDev(ctx context.Context) error {
	if _, err := r.Pueue().Status(ctx); err == nil {
		return nil
	}
	c := exec.CommandContext(ctx, findBin("pueued"), "--config", r.Path("pueue", "pueue.yml"), "--daemonize")
	c.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=/usr/bin:/bin"}
	// The daemonized child inherits stdio; a pipe here would never close.
	logf, err := os.OpenFile(r.Path("pueue", "pueued.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	c.Stdout, c.Stderr = logf, logf
	if err := c.Run(); err != nil {
		return fmt.Errorf("pueued: %v (see %s)", err, logf.Name())
	}
	for i := 0; i < 50; i++ {
		if _, err := r.Pueue().Status(ctx); err == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return proto.Errorf(proto.ErrQueueDown, "pueued did not come up")
}

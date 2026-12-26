// Package setup prepares a Mac for agents: from the client's side (client.go)
// and on the Mac (this file and mac.go).
package setup

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"outboard/internal/mac"
	"outboard/internal/proto"
)

func init() { mac.SetupFunc = OnMac }

// A step looks whether something is right, and makes it right. Setup is a list
// of them, so running it again repairs whatever drifted and nothing else.
type step struct {
	name  string
	right func() bool
	fix   func() error
}

// OnMac runs setup on the Mac, reporting each step as it goes.
func OnMac(r mac.Root, o proto.Setup, send func(proto.Line)) error {
	say := func(format string, a ...any) { send(proto.Line{Note: fmt.Sprintf(format, a...)}) }
	if !o.Check {
		unlock, err := mac.Lock(r.Path("run", "setup.lock"), false)
		if err != nil {
			return err
		}
		if unlock == nil {
			return proto.Errorf(proto.Internal, "another setup is running on this Mac")
		}
		defer unlock()
	}
	s := &onMac{root: r, password: o.Password, say: say}
	steps := s.steps()

	// Looking changes nothing, so look at everything at once.
	right := make([]bool, len(steps))
	var wg sync.WaitGroup
	for i, st := range steps {
		wg.Add(1)
		go func() { defer wg.Done(); right[i] = st.right() }()
	}
	wg.Wait()
	var failed, todo []string
	good, changed := 0, false
	for i, st := range steps {
		if changed { // a fix can settle, or undo, what a later step looks at
			right[i] = st.right()
		}
		if right[i] {
			good++
			continue
		}
		if o.Check {
			say("  ✗ %s", st.name)
			failed = append(failed, st.name)
			continue
		}
		say("  … %s", st.name)
		changed = true
		err := st.fix()
		if err == nil && !st.right() {
			err = fmt.Errorf("it still isn't right")
		}
		var hand byHand
		switch {
		case errors.As(err, &hand):
			say("  ✋ %s: see below", st.name)
			if !slices.Contains(todo, string(hand)) {
				todo = append(todo, string(hand))
			}
		case err != nil:
			say("  ✗ %s: %v", st.name, err)
			failed = append(failed, st.name)
		default:
			say("  ✓ %s", st.name)
			good++
		}
		if err != nil && (st.name == sudoStep || st.name == brewStep) {
			say("The rest needs this first.")
			break
		}
	}
	say("%d of %d things are right", good, len(steps))
	if len(todo) > 0 {
		say("")
		say("Only a person can do these, at the Mac or over Screen Sharing:")
		for i, t := range todo {
			say("  %d. %s", i+1, t)
		}
		say("Then run `outboard setup` again.")
	} else if !o.Check && len(failed) == 0 {
		if failed = s.prove(); len(failed) == 0 {
			say("The Mac is ready.")
		}
	}
	if len(failed) > 0 {
		return proto.Errorf(proto.Internal, "not right yet: %s", strings.Join(failed, ", "))
	}
	return nil
}

type onMac struct {
	root     mac.Root
	password string // of the Mac's user, when setup was given it
	say      func(string, ...any)
}

// ---- helpers ----

var toolPath = strings.Join(mac.Root{Dir: "/nowhere"}.ToolPath(), ":") // builds here needn't wait for memory

func env() []string {
	return []string{
		"HOME=" + mac.Home(), "USER=" + os.Getenv("USER"), "LANG=en_US.UTF-8", "TMPDIR=" + os.TempDir(),
		"PATH=" + toolPath,
		"NONINTERACTIVE=1", "HOMEBREW_NO_ENV_HINTS=1", "HOMEBREW_NO_AUTO_UPDATE=1", "COREPACK_ENABLE_DOWNLOAD_PROMPT=0",
		"HOMEBREW_NO_INSTALL_CLEANUP=1", // jobs may still run the old versions
	}
}

// run runs a command and returns what it printed; the error has its last line.
func run(limit time.Duration, name string, args ...string) (string, error) {
	return runIn(limit, "", name, args...)
}

func runIn(limit time.Duration, stdin, name string, args ...string) (string, error) {
	if !filepath.IsAbs(name) {
		for _, d := range filepath.SplitList(toolPath) {
			if mac.Exists(filepath.Join(d, name)) {
				name = filepath.Join(d, name)
				break
			}
		}
	}
	c := exec.Command(name, args...)
	c.Env, c.Dir, c.Stdin = env(), mac.Home(), strings.NewReader(stdin)
	c.WaitDelay = 2 * time.Second
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	t := time.AfterFunc(limit, func() {
		if c.Process != nil {
			c.Process.Kill()
		}
	})
	defer t.Stop()
	err := c.Run()
	s := strings.TrimSpace(out.String())
	if err != nil {
		err = fmt.Errorf("%s: %w: %.300s", filepath.Base(name), err, last(s))
	}
	return s, err
}

func ok(name string, args ...string) bool {
	_, err := run(time.Minute, name, args...)
	return err == nil
}

func says(want, name string, args ...string) bool {
	out, _ := run(time.Minute, name, args...)
	return strings.Contains(out, want)
}

func sudo(args ...string) error { return sudoFor(30*time.Minute, args...) }

func sudoFor(limit time.Duration, args ...string) error {
	_, err := run(limit, "/usr/bin/sudo", append([]string{"-n"}, args...)...)
	return err
}

// all runs commands until one fails.
func all(limit time.Duration, commands ...[]string) error {
	for _, c := range commands {
		if _, err := run(limit, c[0], c[1:]...); err != nil {
			return err
		}
	}
	return nil
}

func write(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path+".new", []byte(content), 0o644); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

func symlink(target, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	os.Remove(path + ".new")
	if err := os.Symlink(target, path+".new"); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// Package host turns a spare Mac into a predictable 24/7 build host: setup
// (idempotent, pauses for human-only steps), doctor (strictly read-only) and
// prune. It runs on the Mac as `outboard mac <setup|doctor|prune>`.
package host

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Check is one line of a setup or doctor report.
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"` // ok, warn, fail, manual, changed, would-change
	Detail string `json:"detail,omitempty"`
	Fix    string `json:"fix,omitempty"`
}

const (
	OK          = "ok"
	Warn        = "warn"
	Fail        = "fail"
	Manual      = "manual" // a human-only step (Apple ID, System Settings, TCC)
	Changed     = "changed"
	WouldChange = "would-change"
)

// Report is what setup and doctor return.
type Report struct {
	Checks  []Check `json:"checks"`
	Healthy bool    `json:"healthy"` // no fail (doctor) / nothing left to do but manual steps (setup)
	Summary string  `json:"summary"`
}

func (r *Report) add(c Check) {
	oneLine := func(s string) string { return strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", " | ")), " ") }
	c.Detail, c.Fix = oneLine(c.Detail), oneLine(c.Fix)
	r.Checks = append(r.Checks, c)
}

func (r *Report) finish() {
	counts := map[string]int{}
	for _, c := range r.Checks {
		counts[c.Status]++
	}
	r.Healthy = counts[Fail] == 0
	var parts []string
	for _, s := range []string{OK, Changed, WouldChange, Warn, Manual, Fail} {
		if counts[s] > 0 {
			parts = append(parts, strconv.Itoa(counts[s])+" "+s)
		}
	}
	r.Summary = strings.Join(parts, ", ")
}

// env is a predictable PATH for host tools (mise shims, Homebrew, system).
func env() []string {
	home, _ := os.UserHomeDir()
	return []string{
		"HOME=" + home,
		"USER=" + os.Getenv("USER"),
		"PATH=" + filepath.Join(home, ".local/share/mise/shims") + ":/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin",
		"LANG=en_US.UTF-8",
		"LC_ALL=en_US.UTF-8",
		"HOMEBREW_NO_AUTO_UPDATE=1",
		"HOMEBREW_NO_INSTALL_CLEANUP=1",
		"HOMEBREW_NO_ENV_HINTS=1",
		"COREPACK_ENABLE_DOWNLOAD_PROMPT=0",
	}
}

// run executes a command with the host env and returns trimmed stdout.
func run(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	c.Env = env()
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	s := strings.TrimSpace(out.String())
	if s == "" { // some tools (sysadminctl) report on stderr even on success
		s = strings.TrimSpace(errb.String())
	}
	return s, err
}

// sudo runs a command non-interactively; it fails instead of prompting.
func sudo(timeout time.Duration, args ...string) (string, error) {
	return run(timeout, "/usr/bin/sudo", append([]string{"-n"}, args...)...)
}

func canSudo() bool {
	_, err := sudo(5*time.Second, "/usr/bin/true")
	return err == nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func home() string {
	h, _ := os.UserHomeDir()
	return h
}

func readDefault(domain, key string) string {
	s, err := run(5*time.Second, "/usr/bin/defaults", "read", domain, key)
	if err != nil {
		return ""
	}
	return s
}

func uid() string { s, _ := run(2*time.Second, "/usr/bin/id", "-u"); return s }

// BrewBash is the agent account's login shell and the shell jobs use.
const BrewBash = "/opt/homebrew/bin/bash"

func loginShell() string {
	s, _ := run(5*time.Second, "/usr/bin/dscl", ".", "-read", home(), "UserShell")
	if s == "" {
		s, _ = run(5*time.Second, "/usr/bin/dscl", ".", "-read", "/Users/"+os.Getenv("USER"), "UserShell")
	}
	return strings.TrimSpace(strings.TrimPrefix(s, "UserShell:"))
}

func hasBattery() bool {
	s, _ := run(5*time.Second, "/usr/bin/pmset", "-g", "batt")
	return strings.Contains(s, "InternalBattery")
}

// pmsetValues parses `pmset -g` into key -> first value.
func pmsetValues() map[string]string {
	s, _ := run(5*time.Second, "/usr/bin/pmset", "-g")
	m := map[string]string{}
	for _, l := range strings.Split(s, "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 {
			m[f[0]] = f[1]
		}
	}
	return m
}

// Options are sent by the client for setup and doctor.
type Options struct {
	DryRun     bool `json:"dry_run,omitempty"`
	Screenshot bool `json:"screenshot,omitempty"`
	// Permissions (setup): ask macOS for Outboard's permissions again, open
	// System Settings, and wait up to 10 min for a human to switch them on.
	Permissions bool `json:"permissions,omitempty"`
}

// wantPower is the 24/7 pmset profile. Laptops have no autorestart setting
// (the battery rides through power cuts), so it is only required elsewhere.
func wantPower() map[string]string {
	w := map[string]string{"sleep": "0", "disksleep": "0", "womp": "1"}
	if !hasBattery() {
		w["autorestart"] = "1"
	}
	return w
}

// lidClosed reports a closed MacBook lid: the internal display stops
// rendering, so full-screen captures come back black.
func lidClosed() bool {
	s, _ := run(5*time.Second, "/usr/sbin/ioreg", "-r", "-k", "AppleClamshellState", "-d", "1")
	return strings.Contains(s, `"AppleClamshellState" = Yes`)
}

func tailscaleDaemon() bool {
	m, _ := filepath.Glob("/Library/LaunchDaemons/*tailscale*.plist")
	return len(m) > 0
}

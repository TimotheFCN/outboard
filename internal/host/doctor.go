package host

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"time"

	"outboard/internal/mac"
	"outboard/internal/proto"
)

// Doctor checks the host without changing anything. The one side effect is
// a throwaway screenshot taken through the gui lane, because the only
// trustworthy TCC check is a real capture from pueued (grants are tied to
// the exact binary and silently disappear on upgrade).
func Doctor(ctx context.Context, root mac.Root, screenshot bool) *Report {
	r := &Report{}
	pinned := pins(root) // embedded manifest + upgrades validated on this host

	// Account and session.
	if sh := loginShell(); sh == BrewBash {
		r.add(Check{Name: "login-shell", Status: OK, Detail: sh})
	} else {
		r.add(Check{Name: "login-shell", Status: Warn, Detail: sh, Fix: "`outboard setup` (agents write bash; zsh and bash 3.2 break their commands)"})
	}
	user := os.Getenv("USER")
	if al := readDefault("/Library/Preferences/com.apple.loginwindow", "autoLoginUser"); al == user {
		r.add(Check{Name: "auto-login", Status: OK, Detail: al})
	} else {
		r.add(Check{Name: "auto-login", Status: Warn, Detail: fmt.Sprintf("auto-login user is %q", al),
			Fix: "System Settings → Users & Groups → Automatically log in as " + user + " (needed to come back after a reboot)"})
	}
	if console, _ := run(5*time.Second, "/usr/bin/stat", "-f", "%Su", "/dev/console"); console == user {
		r.add(Check{Name: "gui-session", Status: OK, Detail: user + " owns the console (Aqua session)"})
	} else {
		r.add(Check{Name: "gui-session", Status: Fail, Detail: "console user is " + console,
			Fix: "log " + user + " in at the Mac (simulators, TCC and Safari need its GUI session)"})
	}
	if fv, _ := run(10*time.Second, "/usr/bin/fdesetup", "status"); strings.Contains(fv, "Off") {
		r.add(Check{Name: "filevault", Status: OK, Detail: "off (accepted: unattended reboot recovery)"})
	} else {
		r.add(Check{Name: "filevault", Status: Warn, Detail: fv, Fix: "FileVault blocks unattended recovery after a power cut (see docs/architecture.md)"})
	}

	// 24/7 power, battery and updates.
	pm := pmsetValues()
	var bad []string
	for k, want := range wantPower() {
		if pm[k] != want {
			bad = append(bad, fmt.Sprintf("%s=%s (want %s)", k, pm[k], want))
		}
	}
	if len(bad) == 0 {
		r.add(Check{Name: "power", Status: OK, Detail: "no sleep, restart after power loss, wake on network"})
	} else {
		r.add(Check{Name: "power", Status: Warn, Detail: strings.Join(bad, ", "), Fix: "`outboard setup`"})
	}
	if hasBattery() {
		st, err := run(10*time.Second, "/opt/homebrew/bin/batt", "status")
		switch {
		case err != nil:
			r.add(Check{Name: "battery", Status: Warn, Detail: "batt not running", Fix: "`outboard setup` (24/7 at 100% wears the battery)"})
		case strings.Contains(st, "Charge limit configured: ✔") || strings.Contains(st, "limit"):
			r.add(Check{Name: "battery", Status: OK, Detail: firstMatch(st, "Current charge", "Charge limit")})
		default:
			r.add(Check{Name: "battery", Status: Warn, Detail: "no charge limit", Fix: "`batt limit 80`"})
		}
	}
	upd := map[string]string{
		"App Store auto-update":    readDefault("/Library/Preferences/com.apple.commerce", "AutoUpdate"),
		"macOS automatic download": readDefault("/Library/Preferences/com.apple.SoftwareUpdate", "AutomaticDownload"),
		"macOS automatic install":  readDefault("/Library/Preferences/com.apple.SoftwareUpdate", "AutomaticallyInstallMacOSUpdates"),
	}
	var on []string
	for k, v := range upd {
		if v != "0" {
			on = append(on, k)
		}
	}
	if len(on) == 0 {
		r.add(Check{Name: "updates", Status: OK, Detail: "unattended macOS/App Store updates off"})
	} else {
		r.add(Check{Name: "updates", Status: Warn, Detail: "still on: " + strings.Join(on, ", "),
			Fix: "`outboard setup` (unattended updates reboot the host or replace Xcode mid-build)"})
	}

	// Network reachability.
	ts, _ := run(10*time.Second, "/opt/homebrew/bin/tailscale", "status", "--json")
	if strings.Contains(ts, `"BackendState": "Running"`) || strings.Contains(ts, `"BackendState":"Running"`) {
		if tailscaleDaemon() {
			r.add(Check{Name: "tailscale", Status: OK, Detail: "running as a system daemon (reachable before login)"})
		} else {
			r.add(Check{Name: "tailscale", Status: Warn, Detail: "running, but not as a system daemon", Fix: "install tailscaled as a LaunchDaemon so the Mac is reachable before login"})
		}
	} else {
		r.add(Check{Name: "tailscale", Status: Fail, Detail: "not running", Fix: "start tailscaled (admin step)"})
	}
	if _, err := run(5*time.Second, "/usr/bin/nc", "-z", "-G", "2", "127.0.0.1", "22"); err == nil {
		r.add(Check{Name: "sshd", Status: OK, Detail: "listening on 22"})
	} else {
		r.add(Check{Name: "sshd", Status: Fail, Detail: "port 22 closed", Fix: "System Settings → General → Sharing → Remote Login"})
	}

	// Pinned tools.
	installed := brewVersions()
	for name, want := range pinned.Brew {
		have, ok := installed[name]
		switch {
		case !ok:
			r.add(Check{Name: "brew:" + name, Status: Fail, Detail: "not installed (pinned " + want + ")", Fix: "`outboard setup`"})
		case strings.SplitN(have, "_", 2)[0] != want:
			r.add(Check{Name: "brew:" + name, Status: Warn, Detail: fmt.Sprintf("%s installed, validated with %s", have, want),
				Fix: "upgrades are explicit: `outboard upgrade " + name + "` smoke-tests and pins"})
		default:
			r.add(Check{Name: "brew:" + name, Status: OK, Detail: have})
		}
	}

	// Xcode.
	xs := mac.ListXcodes()
	sel, _ := run(5*time.Second, "/usr/bin/xcode-select", "-p")
	switch {
	case len(xs) == 0:
		r.add(Check{Name: "xcode", Status: Fail, Detail: "no Xcode installed", Fix: "human step: install Xcode (App Store or `xcodes install`), then `outboard setup`"})
	case !strings.HasSuffix(sel, ".app/Contents/Developer"):
		r.add(Check{Name: "xcode", Status: Warn, Detail: "selected developer dir is " + sel, Fix: "`outboard setup` selects the installed Xcode"})
	default:
		var vs []string
		for _, x := range xs {
			vs = append(vs, x.Version)
		}
		st := OK
		detail := "installed " + strings.Join(vs, ", ") + "; selected " + sel
		if _, err := run(60*time.Second, "/usr/bin/xcodebuild", "-checkFirstLaunchStatus"); err != nil {
			st, detail = Warn, detail+"; first-launch tasks pending"
		}
		r.add(Check{Name: "xcode", Status: st, Detail: detail, Fix: fixIf(st != OK, "`outboard setup` (license + first launch)")})
	}
	if c := xcslotMaxConcurrent(); c == 1 {
		r.add(Check{Name: "xcslot-cap", Status: OK, Detail: "maxConcurrent 1 (matches the heavy lane)"})
	} else {
		r.add(Check{Name: "xcslot-cap", Status: Warn, Detail: fmt.Sprintf("maxConcurrent %d", c), Fix: "`outboard setup` (keep xcslot's cap equal to heavy=1 on 24 GB)"})
	}

	// Queue and lanes.
	st, qerr := root.Pueue().Status(ctx)
	if qerr != nil {
		r.add(Check{Name: "queue", Status: Fail, Detail: qerr.Error(), Fix: "`outboard setup` runs pueued under the outboard agent, in the GUI session"})
	} else {
		var lanes []string
		ok := true
		for name, want := range proto.DefaultLaneCapacity {
			g, exists := st.Groups[name]
			lanes = append(lanes, fmt.Sprintf("%s=%d", name, g.Parallel))
			if !exists || g.Parallel != want {
				ok = false
			}
		}
		supervised, legacy := pueuedSupervised(root), fileExists(launchAgentPath(pueuedLabel(root)))
		switch {
		case !ok:
			r.add(Check{Name: "queue", Status: Warn, Detail: "lanes " + strings.Join(lanes, " "), Fix: "`outboard setup`"})
		case !supervised && !legacy:
			r.add(Check{Name: "queue", Status: Warn, Detail: "pueued is up but not under the outboard agent (will not survive a reboot)", Fix: "`outboard setup`"})
		case legacy:
			r.add(Check{Name: "queue", Status: OK, Detail: "pueued up (legacy " + pueuedLabel(root) + "); lanes " + strings.Join(lanes, " ")})
		default:
			r.add(Check{Name: "queue", Status: OK, Detail: "pueued up under " + agentLabel(root) + "; lanes " + strings.Join(lanes, " ")})
		}
	}
	for _, c := range simlockChecks(pinned) {
		r.add(c)
	}
	for _, c := range agentChecks(root) {
		r.add(c)
	}
	for _, c := range displayChecks(root) {
		r.add(c)
	}
	if managesDisplay(root) && agentRunning(root) {
		r.add(dialogsCheck(root))
	}
	if screenshot && qerr == nil {
		r.add(screenshotCheck(ctx, root))
		if managesDisplay(root) {
			r.add(safariCheck(ctx, root))
		}
	}

	// Resources.
	if hs, err := root.Status(ctx); err == nil {
		switch {
		case hs.DiskFreeGB < 20:
			r.add(Check{Name: "disk", Status: Fail, Detail: fmt.Sprintf("%.0f GB free", hs.DiskFreeGB), Fix: "`outboard prune`"})
		case hs.DiskFreeGB < 50:
			r.add(Check{Name: "disk", Status: Warn, Detail: fmt.Sprintf("%.0f GB free", hs.DiskFreeGB), Fix: "`outboard prune`"})
		default:
			r.add(Check{Name: "disk", Status: OK, Detail: fmt.Sprintf("%.0f GB free", hs.DiskFreeGB)})
		}
		switch {
		case hs.MemFreePct >= 0 && hs.MemFreePct < 15:
			r.add(Check{Name: "memory", Status: Fail, Detail: fmt.Sprintf("%d%% free (pressure)", hs.MemFreePct), Fix: "too many simulators/builds at once; check `outboard status`"})
		case hs.MemFreePct >= 0 && hs.MemFreePct < 30:
			r.add(Check{Name: "memory", Status: Warn, Detail: fmt.Sprintf("%d%% free", hs.MemFreePct)})
		default:
			r.add(Check{Name: "memory", Status: OK, Detail: fmt.Sprintf("%d%% free", hs.MemFreePct)})
		}
		r.add(Check{Name: "workspaces", Status: OK, Detail: fmt.Sprintf("%d (%d locked)", hs.Workspaces, hs.Locked)})
	}
	r.finish()
	return r
}

func fixIf(cond bool, s string) string {
	if cond {
		return s
	}
	return ""
}

func firstMatch(s string, keys ...string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		for _, k := range keys {
			if strings.Contains(l, k) {
				out = append(out, strings.TrimSpace(l))
			}
		}
	}
	return strings.Join(out, "; ")
}

func brewVersions() map[string]string {
	s, _ := run(60*time.Second, "/opt/homebrew/bin/brew", "list", "--versions")
	m := map[string]string{}
	for _, l := range strings.Split(s, "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		m[f[0]] = f[len(f)-1]
		// Several kegs (an upgrade keeps the old one for --rollback): the
		// version in use is the one opt/<name> points at.
		if t, err := os.Readlink(filepath.Join("/opt/homebrew/opt", f[0])); err == nil && len(f) > 2 {
			m[f[0]] = filepath.Base(t)
		}
	}
	return m
}

func xcslotConfigPath() string { return filepath.Join(home(), ".config", "xcslot", "config.json") }

func xcslotMaxConcurrent() int {
	b, err := os.ReadFile(xcslotConfigPath())
	if err != nil {
		return 3 // xcslot's default
	}
	var c struct {
		MaxConcurrent int `json:"maxConcurrent"`
	}
	if json.Unmarshal(b, &c) != nil || c.MaxConcurrent == 0 {
		return 3
	}
	return c.MaxConcurrent
}

// screenshotCheck captures the screen from a job in the gui lane: the same
// process tree (pueued) that real GUI jobs use, so it proves the TCC grant
// and that a lid-closed or headless display still renders.
func screenshotCheck(ctx context.Context, root mac.Root) Check {
	out := root.Path("tmp", fmt.Sprintf("doctor-%d.png", time.Now().UnixNano()))
	defer os.Remove(out)
	j, err := root.Submit(ctx, proto.JobSpec{Lane: proto.LaneGUI, Argv: []string{"/usr/sbin/screencapture", "-x", "-t", "png", out},
		Label: "doctor screenshot", NoWorkspace: true}, nil, nil)
	if err != nil {
		return Check{Name: "screenshot", Status: Fail, Detail: err.Error()}
	}
	info, err := root.Wait(ctx, j.ID, 60*time.Second)
	if err != nil || info.State != proto.StateSucceeded {
		detail := fmt.Sprintf("capture job %s ended %s", j.ID, info.State)
		if logs, lerr := root.Pueue().Log(ctx, j.Task, 5); lerr == nil {
			detail += ": " + strings.TrimSpace(logs)
		}
		return Check{Name: "screenshot", Status: Fail, Detail: detail,
			Fix: "see the permissions check: " + grantFix(root)}
	}
	f, err := os.Open(out)
	if err != nil {
		return Check{Name: "screenshot", Status: Fail, Detail: err.Error()}
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		return Check{Name: "screenshot", Status: Fail, Detail: "unreadable capture: " + err.Error()}
	}
	if blank, why := isBlank(img); blank {
		if lidClosed() {
			return Check{Name: "screenshot", Status: Fail, Detail: "capture is blank (" + why + ") and the lid is closed: no display is rendering",
				Fix: "GUI checks (Safari, desktop apps) need a rendering display: `outboard setup` runs a virtual one (outboard-display); a dummy plug or an open lid also work"}
		}
		return Check{Name: "screenshot", Status: Fail, Detail: "capture is blank (" + why + ")",
			Fix: "Screen Recording not granted (captures come back wallpaper-only/black; see the permissions check), or no display is rendering (lid closed without a dummy display)"}
	}
	b := img.Bounds()
	if sessionLocked() {
		return Check{Name: "screenshot", Status: Warn, Detail: fmt.Sprintf("%dx%d capture works, but it shows the lock screen", b.Dx(), b.Dy()),
			Fix: "see session-lock"}
	}
	return Check{Name: "screenshot", Status: OK, Detail: fmt.Sprintf("non-blank %dx%d capture from the gui lane", b.Dx(), b.Dy())}
}

// isBlank samples a grid of pixels: a capture without permission or without
// a rendering display is uniformly black (or one flat colour).
func isBlank(img image.Image) (bool, string) {
	b := img.Bounds()
	if b.Dx() < 16 || b.Dy() < 16 {
		return true, "tiny image"
	}
	seen := map[[3]uint32]bool{}
	var dark int
	n := 0
	for y := b.Min.Y; y < b.Max.Y; y += b.Dy() / 24 {
		for x := b.Min.X; x < b.Max.X; x += b.Dx() / 24 {
			r, g, bl, _ := img.At(x, y).RGBA()
			seen[[3]uint32{r >> 12, g >> 12, bl >> 12}] = true
			if r>>8 < 8 && g>>8 < 8 && bl>>8 < 8 {
				dark++
			}
			n++
		}
	}
	if dark*100/n > 97 {
		return true, "black"
	}
	if len(seen) < 3 {
		return true, "flat colour"
	}
	return false, ""
}

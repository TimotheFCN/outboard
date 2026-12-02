package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"outboard/internal/mac"
	"outboard/internal/proto"
	"outboard/manifests"
)

// step is one idempotent part of setup: check reports whether the host is
// already right; apply fixes it (or returns a manual instruction).
type step struct {
	name  string
	check func() (bool, string)
	apply func() (string, error) // returns detail; error -> fail
	// manual, when set, is a human-only instruction used instead of apply.
	manual func() string
}

// Setup brings the host to the documented state. With dryRun it only
// reports what would change. It never upgrades anything already installed.
func Setup(ctx context.Context, root mac.Root, o Options) *Report {
	r := &Report{}
	dryRun := o.DryRun
	if !canSudo() && !dryRun {
		r.add(Check{Name: "sudo", Status: Warn, Detail: "sudo needs a password; system-level steps will be listed as manual",
			Fix: "run `outboard setup` from a session where `sudo -n true` works, or apply the manual steps"})
	}
	for _, s := range steps(ctx, root, o) {
		ok, detail := s.check()
		switch {
		case ok:
			r.add(Check{Name: s.name, Status: OK, Detail: detail})
		case s.manual != nil:
			r.add(Check{Name: s.name, Status: Manual, Detail: detail, Fix: s.manual()})
		case dryRun:
			r.add(Check{Name: s.name, Status: WouldChange, Detail: detail})
		default:
			out, err := s.apply()
			if err != nil {
				r.add(Check{Name: s.name, Status: Fail, Detail: detail, Fix: err.Error()})
				continue
			}
			if ok2, d2 := s.check(); ok2 {
				r.add(Check{Name: s.name, Status: Changed, Detail: strings.TrimSpace(out + " " + d2)})
			} else {
				r.add(Check{Name: s.name, Status: Fail, Detail: "still not right after applying: " + d2, Fix: out})
			}
		}
	}
	r.finish()
	return r
}

func steps(ctx context.Context, root mac.Root, o Options) []step {
	brewfile := filepath.Join(os.TempDir(), "outboard-Brewfile")
	return []step{
		{
			name: "homebrew",
			check: func() (bool, string) {
				return fileExists("/opt/homebrew/bin/brew"), "/opt/homebrew/bin/brew"
			},
			manual: func() string {
				return "install Homebrew from the admin account: https://brew.sh, then rerun `outboard setup`"
			},
		},
		{
			name: "packages",
			check: func() (bool, string) {
				os.WriteFile(brewfile, manifests.Brewfile, 0o600)
				out, err := run(2*time.Minute, "/opt/homebrew/bin/brew", "bundle", "check", "--no-upgrade", "--file", brewfile)
				return err == nil, lastLineOf(out)
			},
			apply: func() (string, error) {
				out, err := run(45*time.Minute, "/opt/homebrew/bin/brew", "bundle", "install", "--no-upgrade", "--file", brewfile)
				if err != nil {
					return "", fmt.Errorf("brew bundle: %s", lastLineOf(out))
				}
				return "installed missing packages (pinned versions: manifests/versions.json)", nil
			},
		},
		{
			name: "login-shell",
			check: func() (bool, string) {
				sh := loginShell()
				return sh == BrewBash, "login shell " + sh
			},
			apply: func() (string, error) {
				if b, _ := os.ReadFile("/etc/shells"); !strings.Contains(string(b), BrewBash+"\n") {
					if _, err := sudo(10*time.Second, "/bin/sh", "-c", "echo "+BrewBash+" >> /etc/shells"); err != nil {
						return "", fmt.Errorf("add %s to /etc/shells (needs sudo): %v", BrewBash, err)
					}
				}
				if _, err := sudo(10*time.Second, "/usr/bin/chsh", "-s", BrewBash, os.Getenv("USER")); err != nil {
					return "", fmt.Errorf("chsh -s %s (needs sudo): %v", BrewBash, err)
				}
				return "agents write bash; zsh and /bin/bash 3.2 break their commands", nil
			},
		},
		dotfileStep(".bashrc", bashrc),
		dotfileStep(".bash_profile", bashProfile),
		{
			name: "mise-node",
			check: func() (bool, string) {
				set, _ := run(10*time.Second, "/opt/homebrew/bin/mise", "settings", "get", "idiomatic_version_file_enable_tools")
				pn := fileExists(filepath.Join(home(), ".local/share/mise/shims/pnpm"))
				node := fileExists(filepath.Join(home(), ".local/share/mise/shims/node"))
				return strings.Contains(set, "node") && pn && node, fmt.Sprintf("idiomatic=%s node-shim=%v pnpm-shim=%v", set, node, pn)
			},
			apply: func() (string, error) {
				mise := "/opt/homebrew/bin/mise"
				for _, args := range [][]string{
					{mise, "settings", "set", "idiomatic_version_file_enable_tools", "node"},
					{mise, "use", "-g", "node@24"},
				} {
					if out, err := run(10*time.Minute, args[0], args[1:]...); err != nil {
						return "", fmt.Errorf("%s: %s", strings.Join(args[1:], " "), lastLineOf(out))
					}
				}
				shims := filepath.Join(home(), ".local/share/mise/shims")
				if out, err := run(2*time.Minute, filepath.Join(shims, "corepack"), "enable", "pnpm"); err != nil {
					return "", fmt.Errorf("corepack enable pnpm: %s", lastLineOf(out))
				}
				run(time.Minute, mise, "reshim")
				return "node from .node-version, pnpm from packageManager", nil
			},
		},
		{
			name: "xcslot-cap",
			check: func() (bool, string) {
				c := xcslotMaxConcurrent()
				return c == 1, fmt.Sprintf("maxConcurrent %d", c)
			},
			apply: func() (string, error) {
				cfg := map[string]any{}
				if b, err := os.ReadFile(xcslotConfigPath()); err == nil {
					json.Unmarshal(b, &cfg)
				}
				cfg["maxConcurrent"] = proto.DefaultLaneCapacity[proto.LaneHeavy]
				b, _ := json.MarshalIndent(cfg, "", "  ")
				os.MkdirAll(filepath.Dir(xcslotConfigPath()), 0o755)
				return "matches heavy lane", os.WriteFile(xcslotConfigPath(), append(b, '\n'), 0o644)
			},
		},
		{
			name: "power",
			check: func() (bool, string) {
				pm := pmsetValues()
				var bad []string
				for k, v := range wantPower() {
					if pm[k] != v {
						bad = append(bad, k+"="+pm[k])
					}
				}
				if len(bad) == 0 {
					return true, "never sleeps; wake on network"
				}
				return false, "pmset " + strings.Join(bad, " ")
			},
			apply: func() (string, error) {
				args := []string{"/usr/bin/pmset", "-a"}
				for k, v := range wantPower() {
					args = append(args, k, v)
				}
				if out, err := sudo(30*time.Second, args...); err != nil {
					return "", fmt.Errorf("pmset (needs sudo): %s", out)
				}
				return "never sleep; restart after power loss", nil
			},
		},
		{
			name: "updates",
			check: func() (bool, string) {
				a := readDefault("/Library/Preferences/com.apple.commerce", "AutoUpdate")
				d := readDefault("/Library/Preferences/com.apple.SoftwareUpdate", "AutomaticDownload")
				i := readDefault("/Library/Preferences/com.apple.SoftwareUpdate", "AutomaticallyInstallMacOSUpdates")
				return a == "0" && d == "0" && i == "0", fmt.Sprintf("appstore-auto=%s download=%s install=%s", a, d, i)
			},
			apply: func() (string, error) {
				for _, kv := range [][2]string{
					{"/Library/Preferences/com.apple.commerce", "AutoUpdate"},
					{"/Library/Preferences/com.apple.SoftwareUpdate", "AutomaticDownload"},
					{"/Library/Preferences/com.apple.SoftwareUpdate", "AutomaticallyInstallMacOSUpdates"},
				} {
					if out, err := sudo(10*time.Second, "/usr/bin/defaults", "write", kv[0], kv[1], "-bool", "false"); err != nil {
						return "", fmt.Errorf("defaults write %s %s (needs sudo): %s", kv[0], kv[1], out)
					}
				}
				return "upgrades only through the explicit, smoke-tested update step", nil
			},
		},
		{
			name: "battery",
			check: func() (bool, string) {
				if !hasBattery() {
					return true, "no battery"
				}
				st, err := run(10*time.Second, "/opt/homebrew/bin/batt", "status")
				return err == nil && strings.Contains(st, "Charge limit configured: ✔"), firstMatch(st, "Charge limit", "Current charge")
			},
			apply: func() (string, error) {
				if out, err := sudo(time.Minute, "/opt/homebrew/bin/brew", "services", "start", "batt"); err != nil {
					return "", fmt.Errorf("start batt service (needs sudo): %s", lastLineOf(out))
				}
				time.Sleep(3 * time.Second)
				if out, err := run(30*time.Second, "/opt/homebrew/bin/batt", "limit", "80"); err != nil {
					return "", fmt.Errorf("batt limit 80: %s", lastLineOf(out))
				}
				return "charge limit 80%", nil
			},
		},
		{
			name: "xcode",
			check: func() (bool, string) {
				xs := mac.ListXcodes()
				if len(xs) == 0 {
					return false, "no Xcode installed"
				}
				sel, _ := run(5*time.Second, "/usr/bin/xcode-select", "-p")
				_, ferr := run(60*time.Second, "/usr/bin/xcodebuild", "-checkFirstLaunchStatus")
				return strings.HasSuffix(sel, ".app/Contents/Developer") && ferr == nil, fmt.Sprintf("Xcode %s, selected %s", xs[0].Version, sel)
			},
			apply: func() (string, error) {
				xs := mac.ListXcodes()
				if len(xs) == 0 {
					return "", fmt.Errorf("human step: install Xcode %s (App Store, or `xcodes install --path <xip>`), then rerun setup", manifests.Versions().Xcode)
				}
				for _, args := range [][]string{
					{"/usr/bin/xcode-select", "-s", xs[0].Path},
					{"/usr/bin/xcodebuild", "-license", "accept"},
					{"/usr/bin/xcodebuild", "-runFirstLaunch"},
				} {
					if out, err := sudo(15*time.Minute, args...); err != nil {
						return "", fmt.Errorf("%s (needs sudo): %s", strings.Join(args, " "), lastLineOf(out))
					}
				}
				return "selected, license accepted, first launch done", nil
			},
		},
		simlockStep(root),
		devToolsStep(),
		automationModeStep(),
		// Outboard.app before the agent that runs from it; permissions
		// before the agent step, which moves pueued once they're granted.
		cliLinkStep(root),
		appStep(ctx, root),
		displayStep(root),
		permissionsStep(root, o),
		agentStep(ctx, root),
		{
			name: "queue",
			check: func() (bool, string) {
				st, err := root.Pueue().Status(ctx)
				if err != nil {
					return false, "pueued not reachable"
				}
				for name, want := range proto.DefaultLaneCapacity {
					if g, ok := st.Groups[name]; !ok || g.Parallel != want {
						return false, "lanes not configured"
					}
				}
				where := "under " + agentLabel(root)
				if !pueuedSupervised(root) {
					where = "on the legacy " + pueuedLabel(root)
				}
				return true, "pueued " + where + "; lanes heavy=1 light=4 gui=1"
			},
			apply: func() (string, error) {
				if _, err := root.Pueue().Status(ctx); err != nil {
					return "", fmt.Errorf("pueued not reachable: see the agent step and %s", root.Path("pueue", "pueued.log"))
				}
				return "lanes", root.EnsureLanes(ctx, proto.DefaultLaneCapacity)
			},
		},
		{
			name: "auto-login",
			check: func() (bool, string) {
				al := readDefault("/Library/Preferences/com.apple.loginwindow", "autoLoginUser")
				return al == os.Getenv("USER"), "auto-login user " + quoteOrNone(al)
			},
			manual: func() string {
				return "System Settings → Users & Groups → Automatically log in as " + os.Getenv("USER") + " (needs its password; required to recover from a reboot unattended)"
			},
		},
		{
			name: "filevault",
			check: func() (bool, string) {
				fv, _ := run(10*time.Second, "/usr/bin/fdesetup", "status")
				return strings.Contains(fv, "Off"), strings.TrimSpace(fv)
			},
			manual: func() string {
				return "decision: FileVault must be off on the agent volume for unattended reboot recovery (no personal data or Apple ID on this account); see docs/architecture.md"
			},
		},
		windowRestoreStep(),
		quietUIStep(),
		screenLockStep(),
		devSigningStep(root),
		agentSkillsStep(root),
		t3AccessStep(),
		screenSharingStep(root),
		safariStep(ctx, root), // last: needs the queue, the display and an unlocked session
	}
}

func quoteOrNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

func lastLineOf(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// pueuedBin is the stable Homebrew opt path: TCC grants attach to the binary
// it resolves to, and a pueue upgrade changes that binary (re-grant needed).
func pueuedBin() string { return "/opt/homebrew/opt/pueue/bin/pueued" }

// Labels: the default root gets plain labels; other roots (dev instances)
// get a suffix so they can coexist with the live one.
func labelSuffix(root mac.Root) string {
	if root.Dir == filepath.Join(home(), ".outboard") {
		return ""
	}
	h := sha256.Sum256([]byte(root.Dir))
	return "." + hex.EncodeToString(h[:4])
}

func pueuedLabel(root mac.Root) string { return "dev.outboard.pueued" + labelSuffix(root) }
func pruneLabel(root mac.Root) string  { return "dev.outboard.prune" + labelSuffix(root) }

func launchAgentPath(label string) string {
	return filepath.Join(home(), "Library", "LaunchAgents", label+".plist")
}

// launchAgentPlist renders a minimal plist. Values are strings, ints, bools,
// or string maps, which is all outboard needs.
func launchAgentPlist(label string, args []string, logPath string, extra map[string]any) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>` + xmlEsc(label) + `</string>
  <key>ProgramArguments</key>
  <array>
`)
	for _, a := range args {
		b.WriteString("    <string>" + xmlEsc(a) + "</string>\n")
	}
	b.WriteString("  </array>\n  <key>RunAtLoad</key><true/>\n")
	b.WriteString("  <key>StandardOutPath</key><string>" + xmlEsc(logPath) + "</string>\n")
	b.WriteString("  <key>StandardErrorPath</key><string>" + xmlEsc(logPath) + "</string>\n")
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys) // stable content: a rewritten plist that differs is a new background item to macOS
	for _, k := range keys {
		v := extra[k]
		b.WriteString("  <key>" + xmlEsc(k) + "</key>")
		switch x := v.(type) {
		case bool:
			if x {
				b.WriteString("<true/>\n")
			} else {
				b.WriteString("<false/>\n")
			}
		case int:
			b.WriteString(fmt.Sprintf("<integer>%d</integer>\n", x))
		case string:
			b.WriteString("<string>" + xmlEsc(x) + "</string>\n")
		case map[string]string:
			b.WriteString("\n  <dict>\n")
			mks := make([]string, 0, len(x))
			for mk := range x {
				mks = append(mks, mk)
			}
			sort.Strings(mks)
			for _, mk := range mks {
				b.WriteString("    <key>" + xmlEsc(mk) + "</key><string>" + xmlEsc(x[mk]) + "</string>\n")
			}
			b.WriteString("  </dict>\n")
		}
	}
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

func xmlEsc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

// installAgent writes the plist and (re)loads it into the user's GUI domain.
func installAgent(label, plist string) error {
	p := launchAgentPath(label)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(plist), 0o644); err != nil {
		return err
	}
	domain := "gui/" + uid()
	run(15*time.Second, "/bin/launchctl", "bootout", domain+"/"+label) // ignore: may not be loaded
	// bootout returns before the old process has exited (outboard-display
	// takes half a second to remove its display); bootstrap fails with an
	// I/O error until then, so retry briefly.
	var out string
	var err error
	for i := 0; i < 10; i++ {
		if out, err = run(15*time.Second, "/bin/launchctl", "bootstrap", domain, p); err == nil {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("launchctl bootstrap %s %s: %s (is %s logged in at the Mac?)", domain, p, out, os.Getenv("USER"))
}

// dotfileStep keeps a managed dotfile; a pre-existing unmanaged file is
// backed up once before being replaced.
func dotfileStep(name, content string) step {
	path := filepath.Join(home(), name)
	return step{
		name: "dotfile:" + name,
		check: func() (bool, string) {
			b, err := os.ReadFile(path)
			return err == nil && string(b) == content, path
		},
		apply: func() (string, error) {
			if b, err := os.ReadFile(path); err == nil && !strings.Contains(string(b), "Managed by outboard") {
				if err := os.WriteFile(path+".pre-outboard", b, 0o644); err != nil {
					return "", err
				}
			}
			return "written", os.WriteFile(path, []byte(content), 0o644)
		},
	}
}

const bashrc = `# Managed by outboard setup. Read by every bash, including the non-interactive
# ` + "`ssh host cmd`" + ` sessions T3 Code and outboard use, so keep it quiet (no output).
[ -x /opt/homebrew/bin/brew ] && eval "$(/opt/homebrew/bin/brew shellenv)"
for d in /opt/homebrew/opt/rustup/bin "$HOME/.cargo/bin" "$HOME/.local/bin" "$HOME/.local/share/mise/shims"; do
  case ":$PATH:" in *":$d:"*) ;; *) PATH="$d:$PATH" ;; esac
done
export PATH
export SHELL=/opt/homebrew/bin/bash
export BASH_SILENCE_DEPRECATION_WARNING=1
export LANG=en_US.UTF-8 LC_ALL=en_US.UTF-8  # CocoaPods and Ruby tools need UTF-8

case $- in *i*) ;; *) return ;; esac
# Interactive only below.
HISTCONTROL=ignoreboth
shopt -s histappend checkwinsize
`

const bashProfile = `# Managed by outboard setup. Login shells read this instead of ~/.bashrc.
[ -f "$HOME/.bashrc" ] && . "$HOME/.bashrc"
`

// installedBin is where this version lives on the Mac (the same place the
// Linux client auto-installs it), so LaunchAgents never point at a build tree.
func installedBin(root mac.Root) string { return root.Path("bin", proto.Version, "outboard") }

func installSelf(root mac.Root) (string, error) {
	dst := installedBin(root)
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if self == dst {
		return dst, nil
	}
	b, err := os.ReadFile(self)
	if err != nil {
		return "", err
	}
	os.MkdirAll(filepath.Dir(dst), 0o755)
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, b, 0o755); err != nil {
		return "", err
	}
	return dst, os.Rename(tmp, dst)
}

// cliLink puts `outboard` on the agent account's PATH (~/.local/bin, from the
// managed ~/.bashrc), pointing at the installed version, so a human at the Mac
// can run `outboard setup --permissions` or `outboard doctor` as on Linux.
func cliLink() string { return filepath.Join(home(), ".local", "bin", "outboard") }

func cliLinkStep(root mac.Root) step {
	return step{
		name: "cli",
		check: func() (bool, string) {
			if !managesDisplay(root) {
				return true, "dev root: the default root owns " + cliLink()
			}
			t, err := os.Readlink(cliLink())
			return err == nil && t == installedBin(root) && fileExists(t), cliLink() + " -> " + t
		},
		apply: func() (string, error) {
			bin, err := installSelf(root)
			if err != nil {
				return "", err
			}
			os.MkdirAll(filepath.Dir(cliLink()), 0o755)
			tmp := cliLink() + ".tmp"
			os.Remove(tmp)
			if err := os.Symlink(bin, tmp); err != nil {
				return "", err
			}
			return "on the Mac, `outboard <cmd>` runs against this host", os.Rename(tmp, cliLink())
		},
	}
}

package setup

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"outboard/internal/mac"
	"outboard/internal/proto"
	"outboard/skills"
)

// byHand is what a fix returns when only a person can do it.
type byHand string

func (b byHand) Error() string { return string(b) }

const brew = "/opt/homebrew/bin/brew"

// The steps nothing else can do without.
const sudoStep, brewStep = "sudo without a password", "Homebrew"

// tools are what agents expect to find, installed and kept up to date.
var tools = []string{
	"bash", "git", "gh", "jq", "ripgrep", "fd", "rsync", "tmux",
	"mise", "rustup", "uv", "go", // languages; mise brings Node, pnpm and Bun
	"xcodes", "cocoapods", "xcodegen", "cliclick",
}

func (s *onMac) steps() []step {
	r, home := s.root, mac.Home()
	live := r.Suffix() == ""
	core := []step{
		{"outboard's own command and memory guard", func() bool { return mac.Exists(binary(r)) && (!live || linked(r)) }, func() error { return linkBinary(r) }},
		{"virtual display", func() bool { return !live || built(display(r), displayRev()) }, func() error { return buildDisplay(r) }},
		{"Outboard.app", func() bool { return appBuilt(r) }, func() error {
			if err := buildApp(r); err != nil {
				return err
			}
			if _, err := launchctl("print", domain(bundleID(r))); err != nil {
				return nil // not running yet: the service step starts it
			}
			return startAgent(r, true)
		}},
		{"service", func() bool { return agentRight(r) }, func() error { return startAgent(r, false) }},
	}
	if !live { // a second instance shares everything else with the live one
		return core
	}

	before := []step{
		{sudoStep, func() bool { return ok("/usr/bin/sudo", "-n", "true") }, s.allowSudo},
		{brewStep, func() bool { return mac.Exists(brew) }, func() error {
			_, err := run(30*time.Minute, "/bin/bash", "-c", `/bin/bash -c "$(curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)"`)
			return err
		}},
		{"command line tools", func() bool { return len(missingTools()) == 0 }, func() error {
			_, err := run(time.Hour, brew, append([]string{"install", "-q"}, missingTools()...)...)
			return err
		}},
		{"tools up to date", func() bool { return time.Since(modTime(r.Path("run", "tools-updated"))) < 7*24*time.Hour }, func() error {
			if err := all(30*time.Minute, []string{brew, "update", "-q"}, append([]string{brew, "upgrade", "-q"}, tools...)); err != nil {
				return err
			}
			return write(r.Path("run", "tools-updated"), "")
		}},
		{"bash as the shell", func() bool { return says("/opt/homebrew/bin/bash", "/usr/bin/dscl", ".", "-read", home, "UserShell") }, func() error {
			sh := "/opt/homebrew/bin/bash"
			if err := sudo("/bin/sh", "-c", "grep -qx "+sh+" /etc/shells || echo "+sh+" >> /etc/shells"); err != nil {
				return err
			}
			return sudo("/usr/bin/chsh", "-s", sh, os.Getenv("USER"))
		}},
		file("~/.bashrc", filepath.Join(home, ".bashrc"), bashrc(r)),
		file("~/.bash_profile", filepath.Join(home, ".bash_profile"), "# Managed by outboard setup.\n. \"$HOME/.bashrc\"\n"),
		{"SSH drops dead connections", func() bool { b, _ := os.ReadFile(sshdFile); return string(b) == sshdConfig }, func() error {
			return sudo("/bin/sh", "-c", "printf '"+strings.ReplaceAll(sshdConfig, "\n", `\n`)+"' > "+sshdFile)
		}},
		{"Xcode", func() bool { return hasXcode() && ok("/usr/bin/xcodebuild", "-checkFirstLaunchStatus") }, fixXcode},
	}
	after := []step{
		{"Outboard in Applications", func() bool { t, _ := os.Readlink(inApplications); return t == appDir(r) }, func() error { return symlink(appDir(r), inApplications) }},
		{"never sleeps", neverSleeps, func() error {
			args := []string{"/usr/bin/pmset", "-a"}
			for k, v := range power() {
				args = append(args, k, v)
			}
			return sudo(args...)
		}},
		{"no surprise updates", func() bool { return defaultsRight(updates) }, func() error { return setDefaults(updates) }},
		{"nothing pops up on the screen", func() bool { return defaultsRight(quiet) }, func() error { return setDefaults(quiet) }},
		{"logs in by itself", func() bool {
			return says(os.Getenv("USER"), "/usr/bin/defaults", "read", "/Library/Preferences/com.apple.loginwindow", "autoLoginUser") && mac.Exists("/etc/kcpassword")
		}, s.autoLogin},
		{"no screen lock", func() bool { return says("screenLock is off", "/usr/sbin/sysadminctl", "-screenLock", "status") }, s.screenLockOff},
		{"FileVault off", fileVaultOff, func() error { return turnFileVaultOff }},

		{"iOS simulators", iOSRight, func() error {
			if !hasXcode() {
				return installXcode
			}
			_, err := run(2*time.Hour, "/usr/bin/xcodebuild", "-downloadPlatform", "iOS")
			return err
		}},
		{"debuggers without a password", func() bool { return says("currently enabled", "/usr/sbin/DevToolsSecurity", "-status") }, func() error {
			return sudo("/usr/sbin/DevToolsSecurity", "-enable")
		}},
		{"UI tests without a password", func() bool { return says("DOES NOT REQUIRE", "/usr/bin/automationmodetool") }, func() error {
			if sudoFor(20*time.Second, "/usr/bin/automationmodetool", "enable-automationmode-without-authentication") != nil {
				return byHand("In Terminal on the Mac, run `sudo automationmodetool enable-automationmode-without-authentication` and confirm.")
			}
			return nil
		}},
		{"Safari automation", func() bool { return mac.Exists(r.Path("run", "safari-enabled")) }, func() error {
			run(10*time.Second, "/usr/bin/open", "-g", "-a", "Safari") // it needs to have been opened once
			time.Sleep(3 * time.Second)
			if err := sudo("/usr/bin/safaridriver", "--enable"); err != nil {
				return err
			}
			return write(r.Path("run", "safari-enabled"), "")
		}},

		{"Node, pnpm, Bun", func() bool { return ok("node", "-v") && ok("pnpm", "-v") && ok("bun", "-v") }, func() error {
			return all(20*time.Minute, []string{"mise", "settings", "set", "idiomatic_version_file_enable_tools", "node"},
				[]string{"mise", "use", "-g", "node@lts", "bun@latest"}, []string{"npm", "i", "-g", "corepack"},
				[]string{"corepack", "enable", "pnpm"}, []string{"mise", "reshim"})
		}},
		{"Rust", func() bool { return ok("cargo", "-V") }, func() error { return all(20*time.Minute, []string{"rustup", "default", "stable"}) }},
		{"Docker (OrbStack)", func() bool {
			return ok("docker", "info") && says("true", "orbctl", "config", "get", "app.start_at_login") && says("false", "orbctl", "config", "get", "setup.use_admin")
		}, fixOrbStack},
		{"shared simulators (Simlock)", simlockRight, fixSimlock},
		{"Tailscale", func() bool { return tailscale().BackendState == "Running" }, fixTailscale},

		{"T3 Code", func() bool { return mac.Exists(t3()) && mac.Exists(mac.T3Plist()) }, func() error {
			if !mac.Exists(t3()) {
				if _, err := run(10*time.Minute, "/bin/bash", "-c", "curl -fsSL https://t3.codes/install.sh | sh"); err != nil {
					return err
				}
			}
			_, err := run(5*time.Minute, t3(), "service", "install")
			return err
		}},
		{"Claude Code and Codex", func() bool {
			return mac.Exists(filepath.Join(home, ".local/bin/claude")) && mac.Exists(filepath.Join(home, ".local/bin/codex"))
		}, func() error {
			_, err := run(10*time.Minute, "/bin/bash", "-c", `set -e
[ -x ~/.local/bin/claude ] || curl -fsSL https://claude.ai/install.sh | bash
[ -x ~/.local/bin/codex ] || { npm i -g @openai/codex && mise reshim && ln -sf ~/.local/share/mise/shims/codex ~/.local/bin/codex; }`)
			return err
		}},
		{"the mac skill in every agent account", func() bool { return skills.Installed(r.Path("skill")) }, func() error { return skills.Install(r.Path("skill")) }},
		{"T3 Code has Outboard's permissions", func() bool { return !mac.Exists(mac.T3Plist()) || r.T3Wrapped() }, s.restartT3},

		{"permissions", func() bool { return len(s.permissionsOff()) == 0 }, s.askPermissions},
		{"Screen Sharing", screenSharing, func() error {
			return byHand("System Settings → General → Sharing → Screen Sharing: on. It lets you do the rest of this list from another Mac (Standard mode, not High Performance).")
		}},
		{"an agent signed in", s.agentSignedIn, func() error {
			return byHand("Sign in to the agents: on the Mac, run `claude auth login`, `codex login --device-auth` and `gh auth login` (or add the accounts in T3 Code's settings).")
		}},
	}
	return append(append(before, core...), after...)
}

// ---- steps ----

// file is a file that starts with content; installers may add lines below.
func file(name, path, content string) step {
	return step{name, func() bool {
		b, _ := os.ReadFile(path)
		return strings.HasPrefix(string(b), content)
	}, func() error {
		if b, err := os.ReadFile(path); err == nil && !strings.Contains(string(b), "Managed by outboard") {
			if err := os.WriteFile(path+".before-outboard", b, 0o644); err != nil {
				return err
			}
		}
		return write(path, content)
	}}
}

// bashrc is read by every bash, the ones agents start for each command too, so
// it runs no program and prints nothing.
func bashrc(r mac.Root) string {
	path := r.ToolPath()
	var b strings.Builder
	for i := len(path) - 1; i >= 0; i-- {
		fmt.Fprintf(&b, " \\\n  %s", strings.Replace(path[i], mac.Home(), `"$HOME"`, 1))
	}
	return `# Managed by outboard setup. Yours goes in ~/.bashrc.local.
for d in` + b.String() + `; do
  case ":$PATH:" in
    *":$d:"*) shopt -q login_shell || continue # macOS has just put its own folders first
      PATH=":$PATH:" PATH="${PATH//:$d:/:}" PATH="${PATH#:}" PATH="${PATH%:}" ;;
  esac
  PATH="$d:$PATH"
done
export PATH SHELL=/opt/homebrew/bin/bash LANG=en_US.UTF-8 LC_ALL=en_US.UTF-8
export HOMEBREW_PREFIX=/opt/homebrew HOMEBREW_CELLAR=/opt/homebrew/Cellar HOMEBREW_REPOSITORY=/opt/homebrew
export HOMEBREW_NO_AUTO_UPDATE=1 HOMEBREW_NO_ENV_HINTS=1 BASH_SILENCE_DEPRECATION_WARNING=1
export AGENT_DEVICE_MACOS_APP_BACKEND=native # Mac apps are controlled in the background, several at once
ulimit -n 65536 2>/dev/null # macOS allows 256 open files; builds and dev servers need more
[ -f ~/.bashrc.local ] && . ~/.bashrc.local
case $- in *i*) shopt -s histappend checkwinsize ;; esac
true
`
}

func modTime(path string) time.Time {
	st, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

func missingTools() []string {
	var missing []string
	for _, t := range tools {
		if !mac.Exists("/opt/homebrew/opt/" + t) {
			missing = append(missing, t)
		}
	}
	return missing
}

func (s *onMac) allowSudo() error {
	if s.password == "" {
		return needsPassword
	}
	_, err := runIn(20*time.Second, s.password+"\n", "/usr/bin/sudo", "-S", "-p", "", "/bin/sh", "-c",
		"umask 337; echo '"+os.Getenv("USER")+" ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/outboard")
	return err
}

const needsPassword = byHand("Setup needs the password of the Mac's user once: run `outboard setup --password-file FILE`.")

func (s *onMac) autoLogin() error {
	switch {
	case !fileVaultOff(): // macOS allows it only without
		return turnFileVaultOff
	case s.password == "":
		return needsPassword
	}
	user := os.Getenv("USER")
	// From the login session: over SSH it reports success and does nothing.
	err := sudoFor(time.Minute, "/bin/launchctl", "asuser", strconv.Itoa(os.Getuid()), "/usr/sbin/sysadminctl", "-autologin", "set", "-userName", user, "-password", s.password)
	if err != nil || !mac.Exists("/etc/kcpassword") {
		return byHand("System Settings → Users & Groups → Automatically log in as → " + user + ".")
	}
	return nil
}

func fileVaultOff() bool { return says("FileVault is Off", "/usr/bin/fdesetup", "status") }

const turnFileVaultOff = byHand("System Settings → Privacy & Security → FileVault → turn it off. With it, the Mac waits for a password after every restart.")

// Without it, sshd keeps the connection of a machine that went away, and with
// it the lock on the copy it was updating.
const sshdFile, sshdConfig = "/etc/ssh/sshd_config.d/100-outboard.conf", "ClientAliveInterval 15\nClientAliveCountMax 4\n"

func (s *onMac) screenLockOff() error {
	if s.password == "" {
		return needsPassword
	}
	_, err := run(20*time.Second, "/usr/sbin/sysadminctl", "-screenLock", "off", "-password", s.password)
	return err
}

func power() map[string]string {
	p := map[string]string{"sleep": "0", "displaysleep": "0", "disksleep": "0", "womp": "1"}
	if says("InternalBattery", "/usr/bin/pmset", "-g", "batt") {
		p["disablesleep"] = "1" // with the lid closed too
	} else {
		p["autorestart"] = "1" // after a power cut
	}
	return p
}

func neverSleeps() bool {
	out, _ := run(10*time.Second, "/usr/bin/pmset", "-g")
	for k, v := range power() {
		if k == "disablesleep" {
			k = "SleepDisabled"
		}
		now := regexp.MustCompile(`(?m)^\s*` + k + `\s+(\d+)`).FindStringSubmatch(out)
		if now == nil && k != "sleep" && k != "SleepDisabled" {
			continue // this Mac doesn't have that setting
		}
		if now == nil || now[1] != v {
			return false
		}
	}
	return true
}

// A preference is a value for `defaults write`; those under /Library need sudo.
type preference struct{ domain, key, kind, value string }

var updates = []preference{
	{"/Library/Preferences/com.apple.SoftwareUpdate", "AutomaticallyInstallMacOSUpdates", "-bool", "false"},
	{"/Library/Preferences/com.apple.SoftwareUpdate", "AutomaticDownload", "-bool", "false"},
	{"/Library/Preferences/com.apple.commerce", "AutoUpdate", "-bool", "false"},
}

var quiet = []preference{
	{"-currentHost com.apple.screensaver", "idleTime", "-int", "0"},
	{"com.apple.CrashReporter", "DialogType", "-string", "none"}, // reports still go to ~/Library/Logs
	{"-g", "NSQuitAlwaysKeepsWindows", "-bool", "false"},         // apps start the same way each time
	// Nothing reopens at login: a Safari that did would refuse automation.
	{"-g", "ApplePersistence", "-bool", "false"},
	{"com.apple.loginwindow", "TALLogoutSavesState", "-bool", "false"},
	{"com.apple.loginwindow", "LoginwindowLaunchesRelaunchApps", "-bool", "false"},
	{"com.apple.loginwindow", "TALBlockSavingAndLaunch", "-bool", "true"},
}

func (p preference) args(verb string) []string {
	d := strings.Fields(p.domain)
	var a []string
	if d[0] == "-currentHost" {
		a, d = d[:1], d[1:]
	}
	return append(append(append([]string{}, a...), verb), d[0], p.key)
}

func defaultsRight(ps []preference) bool {
	for _, p := range ps {
		want := map[string]string{"true": "1", "false": "0"}[p.value]
		if want == "" {
			want = p.value
		}
		if out, _ := run(10*time.Second, "/usr/bin/defaults", p.args("read")...); out != want {
			return false
		}
	}
	return true
}

func setDefaults(ps []preference) error {
	for _, p := range ps {
		args := append(p.args("write"), p.kind, p.value)
		var err error
		if strings.HasPrefix(p.domain, "/Library/") {
			err = sudo(append([]string{"/usr/bin/defaults"}, args...)...)
		} else {
			_, err = run(10*time.Second, "/usr/bin/defaults", args...)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// hasXcode comes before any use of xcrun or xcodebuild: without Xcode, those
// open a dialog that offers to install something.
func hasXcode() bool { return says(".app/", "/usr/bin/xcode-select", "-p") }

const installXcode = byHand("Install Xcode, which needs an Apple ID: on the Mac, run `xcodes install --latest --select`.")

// iOSRight wants the simulator that belongs to this Xcode: without it, Xcode
// builds nothing for iOS.
func iOSRight() bool {
	if !hasXcode() {
		return false
	}
	sdk, err := run(time.Minute, "/usr/bin/xcrun", "--sdk", "iphonesimulator", "--show-sdk-version")
	return err == nil && says("iOS "+sdk, "/usr/bin/xcrun", "simctl", "list", "runtimes", "available")
}

func fixXcode() error {
	apps, _ := filepath.Glob("/Applications/Xcode*.app")
	if len(apps) == 0 {
		return installXcode
	}
	return all(30*time.Minute, []string{"/usr/bin/sudo", "-n", "/usr/bin/xcode-select", "-s", apps[len(apps)-1]},
		[]string{"/usr/bin/sudo", "-n", "/usr/bin/xcodebuild", "-license", "accept"},
		[]string{"/usr/bin/sudo", "-n", "/usr/bin/xcodebuild", "-runFirstLaunch"})
}

func fixOrbStack() error {
	if !mac.Exists("/Applications/OrbStack.app") {
		if _, err := run(20*time.Minute, brew, "install", "-q", "--cask", "orbstack"); err != nil {
			return err
		}
	}
	return all(5*time.Minute, []string{"orbctl", "config", "set", "setup.use_admin", "false"}, // no password dialog
		[]string{"orbctl", "config", "set", "app.start_at_login", "true"}, []string{"orbctl", "start"})
}

// ---- Simlock ----

const simlockAgent = "com.callstack.simlock.worker"

func simlockConfig() string { return filepath.Join(mac.Home(), ".simlock/config.json") }

func simlockRight() bool {
	return ok("simlock", "--version") && ok("agent-device", "--version") && mac.Exists(simlockConfig()) && ok("/bin/launchctl", "print", domain(simlockAgent))
}

func fixSimlock() error {
	if !ok("simlock", "--version") || !ok("agent-device", "--version") {
		if err := all(10*time.Minute, []string{"npm", "i", "-g", "simlock", "agent-device"}, []string{"mise", "reshim"}); err != nil {
			return err
		}
	}
	if !mac.Exists(simlockConfig()) {
		out, _ := run(5*time.Second, "/usr/sbin/sysctl", "-n", "hw.memsize")
		bytes, _ := strconv.Atoi(out)
		n := max(2, (bytes>>30-16)/4) // each takes 3 to 4 GB; leave 16 for everything else
		c, _ := json.MarshalIndent(map[string]any{
			"capacity": map[string]any{"strategy": "fixed", "config": map[string]int{"maxRunning": n}},
			"warmPool": map[string]bool{"enabled": false}, // idle simulators would hold the memory builds need
		}, "", "  ")
		if err := write(simlockConfig(), string(c)+"\n"); err != nil {
			return err
		}
	}
	if !ok("/bin/launchctl", "print", domain(simlockAgent)) {
		_, err := run(5*time.Minute, "simlock", "daemon", "install")
		return err
	}
	return nil
}

// ---- Tailscale ----

type tailscaleStatus struct{ BackendState, AuthURL string }

func tailscale() (s tailscaleStatus) {
	out, _ := run(10*time.Second, "tailscale", "status", "--json")
	if i := strings.IndexByte(out, '{'); i >= 0 { // a warning may come first
		json.NewDecoder(strings.NewReader(out[i:])).Decode(&s)
	}
	return s
}

// fixTailscale puts the Mac on the tailnet, so it can be reached from anywhere
// without being on the internet.
func fixTailscale() error {
	if tailscale().BackendState == "" { // no service
		if err := all(10*time.Minute, []string{brew, "install", "-q", "tailscale"}, []string{"/usr/bin/sudo", "-n", brew, "services", "start", "tailscale"}); err != nil {
			return err
		}
		time.Sleep(3 * time.Second)
	}
	sudoFor(15*time.Second, "/opt/homebrew/bin/tailscale", "up") // waits for the login
	s := tailscale()
	if s.BackendState == "Running" {
		return nil
	}
	if s.AuthURL == "" {
		return fmt.Errorf("Tailscale is %q", s.BackendState)
	}
	return byHand("Add the Mac to your tailnet: open " + s.AuthURL + " in any browser. Setup then works with its Tailscale name too.")
}

// ---- T3 Code ----

func t3() string { return filepath.Join(mac.Home(), ".local/bin/t3") }

// restartT3 has T3 Code start again behind Outboard.app, which ends what its
// agents are doing: only when they do nothing.
func (s *onMac) restartT3() error {
	if _, err := s.root.WrapT3(); err != nil {
		return err
	}
	if busy := s.root.T3Working(); len(busy) > 0 {
		return byHand("T3 Code gets Outboard's permissions when it restarts, which would interrupt these threads: " + strings.Join(busy, "; ") +
			". Run `outboard setup` again when they are done.")
	}
	// From Outboard's service: setup itself may be running inside T3.
	plist := mac.T3Plist()
	_, _, err := s.root.RunJob(proto.Job{Argv: []string{fmt.Sprintf(
		"launchctl bootout %s; for i in $(seq 100); do launchctl bootstrap gui/%d '%s' && exit; sleep 1; done; exit 1", domain(mac.T3Label), os.Getuid(), plist)}})
	for i := 0; err == nil && i < 60; i++ { // it takes some seconds until it answers
		if _, e := run(20*time.Second, t3(), "thread", "show", "none"); e == nil || !strings.Contains(e.Error(), "No running T3 Code server") {
			break
		}
		time.Sleep(time.Second)
	}
	return err
}

// ---- permissions ----

func gateway() string {
	out, _ := run(5*time.Second, "/sbin/route", "-n", "get", "default")
	if m := regexp.MustCompile(`gateway: (\S+)`).FindStringSubmatch(out); m != nil {
		return m[1]
	}
	return ""
}

func (s *onMac) permissionsOff() []string {
	var p struct {
		mac.Permissions
		LocalNetwork string `json:"local_network"`
	}
	// The first look at the network ever makes macOS ask; askPermissions does
	// that when someone is there to answer.
	asked := mac.Exists(s.root.Path("run", "permissions-asked"))
	args := []string{"status"}
	if asked {
		args = []string{"netstatus", gateway()}
	}
	if s.root.App(&p, args...) != nil {
		return []string{"everything (Outboard's service is not running)"}
	}
	off := p.Missing()
	if p.LocalNetwork == "denied" || !asked {
		off = append(off, "Local Network")
	}
	return off
}

// inApplications is where a person finds Outboard in System Settings' file
// chooser, which doesn't show hidden folders.
const inApplications = "/Applications/Outboard.app"

// askPermissions makes macOS list Outboard.app under the permissions it can
// ask for, so what is left for a person is to allow it.
func (s *onMac) askPermissions() error {
	var x any
	s.root.App(&x, "request")
	s.root.App(&x, "request-net", gateway())
	sudo("/usr/sbin/spctl", "developer-mode", "enable-terminal") // or System Settings has no Developer Tools
	write(s.root.Path("run", "permissions-asked"), "")
	off := s.permissionsOff()
	if len(off) == 0 {
		return nil
	}
	run(10*time.Second, "/usr/bin/open", "x-apple.systempreferences:com.apple.settings.PrivacySecurity.extension")
	return byHand("System Settings → Privacy & Security (open on the Mac now): allow Outboard under " + strings.Join(append(off, "Developer Tools"), ", ") +
		". Switch it on where it is listed, else add it with +: it is in Applications." +
		" If macOS then offers to choose folders or apps, take the other button (Bypass or Override System Protections) and press OK on every line.")
}

func screenSharing() bool {
	c, err := net.DialTimeout("tcp", "127.0.0.1:5900", 2*time.Second)
	if err == nil {
		c.Close()
	}
	return err == nil
}

// agentSignedIn asks from Outboard's service: over SSH, the keychain that holds
// Claude Code's login is locked.
func (s *onMac) agentSignedIn() bool {
	for _, a := range skills.Accounts() {
		check := "~/.local/bin/claude auth status"
		if a.Codex {
			check = fmt.Sprintf("CODEX_HOME='%s' ~/.local/bin/codex login status", a.Home)
		} else if filepath.Base(a.Home) != ".claude" { // naming the default one makes it another
			check = fmt.Sprintf("CLAUDE_CONFIG_DIR='%s' %s", a.Home, check)
		}
		if out, err := s.job(check); err == nil && !strings.Contains(out, `"loggedIn": false`) {
			return true
		}
	}
	return false
}

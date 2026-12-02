package host

import (
	"bytes"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"outboard/internal/mac"
	"outboard/skills"
)

// Setup for agents working on the Mac itself, in a T3 Code session there,
// and for the human who checks on it remotely. See docs/architecture.md
// ("Working on the Mac itself").

// Agent skills. Sessions on this Mac find the outboard skills (mac-build,
// macos-app, ios-app...) the same way Linux sessions do: one folder per skill
// in the agent's skills directory. Setup writes the copy embedded in this
// binary to ~/.outboard/skills and links each skill into ~/.claude/skills,
// and ~/.codex/skills when Codex is set up.

func skillsDir(root mac.Root) string { return root.Path("skills") }

func agentSkillDirs() []string {
	dirs := []string{filepath.Join(home(), ".claude", "skills")}
	if fileExists(filepath.Join(home(), ".codex")) {
		dirs = append(dirs, filepath.Join(home(), ".codex", "skills"))
	}
	return dirs
}

// embeddedSkills lists the skill names in this binary.
func embeddedSkills() []string {
	es, _ := fs.ReadDir(skills.FS, ".")
	var names []string
	for _, e := range es {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

// skillsDrift says what differs from the embedded skills, "" when nothing.
func skillsDrift(root mac.Root) string {
	var bad []string
	fs.WalkDir(skills.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		want, _ := skills.FS.ReadFile(p)
		if got, err := os.ReadFile(filepath.Join(skillsDir(root), p)); err != nil || !bytes.Equal(got, want) {
			bad = append(bad, p+" out of date")
		}
		return nil
	})
	for _, dir := range agentSkillDirs() {
		for _, n := range embeddedSkills() {
			l := filepath.Join(dir, n)
			if t, err := os.Readlink(l); err != nil || t != filepath.Join(skillsDir(root), n) {
				if st, err := os.Lstat(l); err == nil && st.Mode()&fs.ModeSymlink == 0 {
					continue // the user's own folder of that name: left alone
				}
				bad = append(bad, l+" not linked")
			}
		}
		for _, l := range staleSkillLinks(root, dir) {
			bad = append(bad, l+" left from a removed skill")
		}
	}
	return strings.Join(bad, "; ")
}

// staleSkillLinks are links into skillsDir for skills this binary no longer has.
func staleSkillLinks(root mac.Root, dir string) []string {
	es, _ := os.ReadDir(dir)
	have := map[string]bool{}
	for _, n := range embeddedSkills() {
		have[n] = true
	}
	var stale []string
	for _, e := range es {
		l := filepath.Join(dir, e.Name())
		t, err := os.Readlink(l)
		if err == nil && strings.HasPrefix(t, skillsDir(root)+"/") && !have[e.Name()] {
			stale = append(stale, l)
		}
	}
	return stale
}

func installSkills(root mac.Root) error {
	tmp := skillsDir(root) + ".tmp"
	os.RemoveAll(tmp)
	err := fs.WalkDir(skills.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		dst := filepath.Join(tmp, p)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		b, err := skills.FS.ReadFile(p)
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(p, ".sh") {
			mode = 0o755
		}
		return os.WriteFile(dst, b, mode)
	})
	if err != nil {
		return err
	}
	os.RemoveAll(skillsDir(root))
	if err := os.Rename(tmp, skillsDir(root)); err != nil {
		return err
	}
	for _, dir := range agentSkillDirs() {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		for _, l := range staleSkillLinks(root, dir) {
			os.Remove(l)
		}
		for _, n := range embeddedSkills() {
			l := filepath.Join(dir, n)
			if st, err := os.Lstat(l); err == nil && st.Mode()&fs.ModeSymlink == 0 {
				continue
			}
			os.Remove(l)
			if err := os.Symlink(filepath.Join(skillsDir(root), n), l); err != nil {
				return err
			}
		}
	}
	return nil
}

func agentSkillsStep(root mac.Root) step {
	return step{
		name: "agent-skills",
		check: func() (bool, string) {
			if !managesDisplay(root) {
				return true, "dev root: the default root installs the skills"
			}
			if d := skillsDrift(root); d != "" {
				return false, d
			}
			return true, strings.Join(embeddedSkills(), ", ") + " in " + strings.Join(agentSkillDirs(), " and ") +
				": agent sessions on this Mac load them like Linux ones"
		},
		apply: func() (string, error) { return "installed", installSkills(root) },
	}
}

// devSigningStep creates the identity `outboard mac sign` uses, so apps built
// on this Mac keep their privacy grants across rebuilds.
func devSigningStep(root mac.Root) step {
	return step{
		name: "dev-signing",
		check: func() (bool, string) {
			if !managesDisplay(root) {
				return true, "dev root: the default root owns " + devKeys.keychain()
			}
			id, err := devKeys.identity(false)
			if err != nil {
				return false, err.Error()
			}
			return true, "`outboard mac sign APP` signs with \"" + devKeys.cn + "\" " + id[:8] + "; grants survive rebuilds"
		},
		apply: func() (string, error) {
			_, err := devKeys.identity(true)
			return "created", err
		},
	}
}

// T3 Code runs as a LaunchAgent, so every agent session on this Mac, and
// every tool it starts, is attributed to its "t3" binary by macOS privacy
// checks. Its grants survive T3 updates: the binary is Developer ID signed.
const t3ServicePlist = "com.t3tools.t3code.service.plist"

func t3Installed() bool {
	return fileExists(filepath.Join(home(), "Library", "LaunchAgents", t3ServicePlist))
}

// underT3 reports this process runs in a T3 session on this Mac (then t3 is
// its responsible process, and probing a protected path tests t3's grant).
func underT3() bool { return os.Getenv("T3CODE_HOME") != "" }

// fullDiskAccess probes folders only Full Disk Access opens. ok is false
// when none exists to probe.
func fullDiskAccess() (granted, ok bool) {
	for _, d := range []string{"Library/Mail", "Library/Messages", "Library/Safari"} {
		p := filepath.Join(home(), d)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		_, err := os.ReadDir(p)
		if err == nil {
			return true, true
		}
		if errors.Is(err, os.ErrPermission) {
			return false, true
		}
	}
	return false, false
}

// t3AccessStep: without Full Disk Access, an agent session that reads
// Downloads, Documents or another app's data puts a "“t3” would like to
// access…" dialog on screen, which nobody can click remotely.
func t3AccessStep() step {
	return step{
		name: "t3-access",
		check: func() (bool, string) {
			if !t3Installed() {
				return true, "T3 Code doesn't run on this Mac"
			}
			if !underT3() {
				return true, "checked only from a T3 session on this Mac (t3 is then the process macOS asks about)"
			}
			granted, ok := fullDiskAccess()
			switch {
			case !ok:
				return true, "nothing to probe Full Disk Access with"
			case granted:
				return true, "t3 has Full Disk Access: agent sessions here read files without dialogs"
			}
			return false, "t3 has no Full Disk Access"
		},
		manual: func() string {
			return "human step, at the Mac or over Screen Sharing: System Settings → Privacy & Security → Full Disk Access → switch on t3 " +
				"(if it isn't listed: \"+\", Cmd-Shift-G, " + filepath.Join(home(), ".t3", "runtime", "versions") + "/<version>/t3). " +
				"Agent sessions on this Mac run as t3; without it, each new folder they touch puts a dialog on screen that can't be clicked remotely. " +
				"Screen, UI and network work goes through the gui lane instead, which runs as Outboard."
		},
	}
}

// screenSharingStep: the way a human sees and fixes the Mac remotely. Only
// System Settings can switch it on with control (the command line gives
// view-only access, or none, on recent macOS), so it is a human step.
func screenSharingStep(root mac.Root) step {
	return step{
		name: "screen-sharing",
		check: func() (bool, string) {
			if !managesDisplay(root) {
				return true, "dev root: not checked"
			}
			if screenSharingOn() {
				return true, "on (port 5900). Dialogs on screen can't be clicked remotely: `outboard prompts` names the System Settings switch instead"
			}
			return false, "off"
		},
		manual: func() string {
			return "human step, at the Mac: System Settings → General → Sharing → Screen Sharing on, for " + os.Getenv("USER") +
				" (the command line can't enable control on macOS 27). Connect with Screen Sharing in Standard mode, not High Performance: " +
				"High Performance adds a display and rescales the screen, which moves everything agents target. " +
				"Remotely you can flip System Settings switches and type passwords, but not click permission dialogs (`outboard prompts`)."
		},
	}
}

func screenSharingOn() bool {
	out, _ := run(10*time.Second, "/bin/launchctl", "print-disabled", "system")
	if !strings.Contains(out, `"com.apple.screensharing" => enabled`) {
		return false
	}
	c, err := net.DialTimeout("tcp", "127.0.0.1:5900", 2*time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

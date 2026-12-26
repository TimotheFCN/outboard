// Package skills holds the skill that teaches agents to use the Mac, and puts
// it in every agent account of the machine it runs on.
package skills

import (
	_ "embed"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

//go:embed mac/SKILL.md
var Mac string

// Account is an agent's home directory: skills live in its skills folder.
type Account struct {
	Home  string
	Codex bool
}

// Accounts are the default ones of Claude Code and Codex, and those T3 Code
// was given.
func Accounts() []Account {
	home, _ := os.UserHomeDir()
	accounts := []Account{{Home: filepath.Join(home, ".claude")}, {Home: filepath.Join(home, ".codex"), Codex: true}}
	var t3 struct {
		ProviderInstances map[string]struct {
			Driver string
			Config struct{ HomePath string }
		}
	}
	b, _ := os.ReadFile(filepath.Join(home, ".t3/userdata/settings.json"))
	json.Unmarshal(b, &t3)
	for _, p := range t3.ProviderInstances {
		h := strings.Replace(p.Config.HomePath, "~", home, 1)
		if filepath.IsAbs(h) && (p.Driver == "claudeAgent" || p.Driver == "codex") {
			accounts = append(accounts, Account{Home: h, Codex: p.Driver == "codex"})
		}
	}
	return accounts
}

// Installed reports whether every account has this version of the skill, kept
// in dir.
func Installed(dir string) bool {
	b, _ := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if string(b) != Mac {
		return false
	}
	for _, a := range Accounts() {
		if t, _ := os.Readlink(filepath.Join(a.Home, "skills/mac")); t != dir {
			return false
		}
	}
	return true
}

func Install(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(Mac), 0o644); err != nil {
		return err
	}
	for _, a := range Accounts() {
		link := filepath.Join(a.Home, "skills/mac")
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			return err
		}
		if _, err := os.Readlink(link); err == nil {
			os.Remove(link)
		}
		if err := os.Symlink(dir, link); err != nil {
			return err // someone's own folder of that name: say so rather than replace it
		}
	}
	return nil
}

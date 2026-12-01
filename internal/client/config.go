// Package client is the Linux half of outboard: configuration, the SSH
// transport, git-aware file listing, rsync, and patch application.
package client

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// Config is ~/.config/outboard/config.json (override: OUTBOARD_CONFIG).
type Config struct {
	// Host is the SSH destination of the Mac agent account, e.g.
	// "agent@codebox-macbook". OUTBOARD_HOST overrides it.
	Host string `json:"host"`
	// RemoteRoot is the Mac state root; empty means $HOME/.outboard.
	RemoteRoot string `json:"remote_root,omitempty"`
	// SSHOptions are extra `ssh -o` style arguments, e.g. ["-p", "2222"].
	SSHOptions []string `json:"ssh_options,omitempty"`
	// Local runs the Mac side on this machine (developing on the Mac).
	Local bool `json:"local,omitempty"`

	dir string
}

func configDir() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "outboard")
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".config", "outboard")
}

func LoadConfig() (*Config, error) {
	path := os.Getenv("OUTBOARD_CONFIG")
	if path == "" {
		path = filepath.Join(configDir(), "config.json")
	}
	c := &Config{dir: filepath.Dir(path)}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal(b, c); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if h := os.Getenv("OUTBOARD_HOST"); h != "" {
		c.Host = h
	}
	if os.Getenv("OUTBOARD_LOCAL") == "1" {
		c.Local = true
	}
	// On the Mac itself (a human at the agent account running `outboard
	// setup --permissions`), the host is this machine.
	if c.Host == "" && !c.Local && runtime.GOOS == "darwin" {
		c.Local = true
	}
	if c.Host == "" && !c.Local {
		return nil, fmt.Errorf("no Mac configured: set \"host\" in %s or OUTBOARD_HOST", path)
	}
	return c, nil
}

var safeID = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// ClientID is a persistent random identity for this Linux machine (not its
// hostname: hostnames get reused and renamed). Workspaces are keyed by
// (client ID, canonical worktree path).
func (c *Config) ClientID() (string, error) {
	if id := os.Getenv("OUTBOARD_CLIENT_ID"); id != "" {
		return id, nil
	}
	p := filepath.Join(c.dir, "client-id")
	if b, err := os.ReadFile(p); err == nil {
		return strings.TrimSpace(string(b)), nil
	}
	host, _ := os.Hostname()
	host = safeID.ReplaceAllString(strings.Split(host, ".")[0], "-")
	if len(host) > 24 {
		host = host[:24]
	}
	host = strings.Trim(host, "-.")
	if host == "" {
		host = "client"
	}
	b := make([]byte, 4)
	rand.Read(b)
	id := host + "-" + hex.EncodeToString(b)
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return "", err
	}
	// O_EXCL: two concurrent first runs must agree on one id.
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		b, err := os.ReadFile(p)
		return strings.TrimSpace(string(b)), err
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	_, err = f.WriteString(id + "\n")
	return id, err
}

// RepoConfig is the optional .outboard.json at the worktree root.
type RepoConfig struct {
	// Xcode pins the Xcode version for jobs of this repo ("26.1").
	Xcode string `json:"xcode,omitempty"`
	// Include opts ignored files into sync (e.g. ".env.ios"). They are
	// synced but never snapshotted or patched back.
	Include []string `json:"include,omitempty"`
	// Exclude drops files from sync even if tracked (large assets).
	Exclude []string `json:"exclude,omitempty"`
	// Lane is the default lane for `run` in this repo.
	Lane string `json:"lane,omitempty"`
}

func LoadRepoConfig(worktree string) (*RepoConfig, error) {
	var rc RepoConfig
	b, err := os.ReadFile(filepath.Join(worktree, ".outboard.json"))
	if errors.Is(err, os.ErrNotExist) {
		return &rc, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &rc); err != nil {
		return nil, fmt.Errorf(".outboard.json: %w", err)
	}
	return &rc, nil
}

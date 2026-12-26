// Package client is the end of outboard that agents call, on Linux or on the
// Mac itself.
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

	"outboard/internal/proto"
)

// Config is ~/.config/outboard/config.json, written by `outboard setup HOST`.
type Config struct {
	Host string `json:"host"`           // an SSH destination; OUTBOARD_HOST overrides it
	Root string `json:"root,omitempty"` // OUTBOARD_HOME on the Mac, when not ~/.outboard
}

func configDir() string {
	if d := os.Getenv("OUTBOARD_CONFIG"); d != "" {
		return d
	}
	d, _ := os.UserHomeDir()
	return filepath.Join(d, ".config", "outboard")
}

func LoadConfig() (*Config, error) {
	c := &Config{}
	b, err := os.ReadFile(filepath.Join(configDir(), "config.json"))
	if err == nil {
		err = json.Unmarshal(b, c)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s/config.json: %w", configDir(), err)
	}
	if h := os.Getenv("OUTBOARD_HOST"); h != "" {
		c.Host = h
	}
	if c.Host == "" && runtime.GOOS != "darwin" {
		return nil, proto.Errorf(proto.Usage, "no Mac yet: run `outboard setup <user>@<mac>`")
	}
	return c, nil
}

func (c *Config) Save() error {
	b, _ := json.Marshal(Config{Host: c.Host, Root: c.Root})
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(configDir(), "config.json"), append(b, '\n'), 0o600)
}

// clientID names this machine on the Mac: its hostname, and a random part
// because hostnames get reused.
func clientID() (string, error) {
	p := filepath.Join(configDir(), "client-id")
	if b, err := os.ReadFile(p); err == nil {
		return strings.TrimSpace(string(b)), nil
	}
	host, _ := os.Hostname()
	host = regexp.MustCompile(`[^A-Za-z0-9-]+`).ReplaceAllString(strings.Split(host, ".")[0], "-")
	host = strings.Trim(host[:min(len(host), 24)], "-")
	if host == "" {
		host = "client"
	}
	b := make([]byte, 4)
	rand.Read(b)
	id := host + "-" + hex.EncodeToString(b)
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) { // two first runs at once must agree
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

// RepoConfig is the optional .outboard.json at a worktree's root.
type RepoConfig struct {
	Include []string `json:"include,omitempty"` // ignored files to copy anyway, e.g. ".env.ios"
	Exclude []string `json:"exclude,omitempty"` // files not to copy
}

func loadRepoConfig(root string) (*RepoConfig, error) {
	var rc RepoConfig
	b, err := os.ReadFile(filepath.Join(root, ".outboard.json"))
	if errors.Is(err, os.ErrNotExist) {
		return &rc, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &rc)
	}
	if err != nil {
		return nil, fmt.Errorf(".outboard.json: %w", err)
	}
	return &rc, nil
}

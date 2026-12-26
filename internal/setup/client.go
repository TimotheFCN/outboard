package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"outboard/internal/client"
	"outboard/internal/mac"
	"outboard/internal/proto"
	"outboard/skills"
)

// Client is `outboard setup [USER@MAC] [--check] [--password-file FILE]`.
func Client(ctx context.Context, args []string) error {
	var host, passwordFile string
	var o proto.Setup
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--check":
			o.Check = true
		case a == "--password-file" && i+1 < len(args):
			i++
			passwordFile = args[i]
		case strings.HasPrefix(a, "-") || host != "":
			return &proto.Error{Code: proto.Usage, Message: "setup: unexpected " + a, Hint: "outboard setup [USER@MAC] [--check] [--password-file FILE]"}
		default:
			host = a
		}
	}
	if passwordFile != "" {
		b, err := os.ReadFile(passwordFile)
		if err != nil {
			return err
		}
		o.Password = strings.TrimRight(string(b), "\r\n")
	}
	cfg := &client.Config{Host: host}
	if host == "" {
		var err error
		if cfg, err = client.LoadConfig(); err != nil {
			return err
		}
	}
	m := &client.Mac{Host: cfg.Host, Root: cfg.Root}
	if !m.Local() {
		if err := reach(ctx, m, passwordFile); err != nil {
			return err
		}
		if host != "" {
			if err := cfg.Save(); err != nil {
				return err
			}
		}
	}
	onMac := prepareMac(ctx, m, o)
	if m.Local() || o.Check {
		return onMac
	}
	fmt.Println("This machine:")
	return errors.Join(onMac, thisMachine(ctx, m))
}

func prepareMac(ctx context.Context, m *client.Mac, o proto.Setup) error {
	c, err := m.Dial(ctx, "setup")
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.Send(proto.Request{Setup: &o}); err != nil {
		return err
	}
	name := m.Host
	if m.Local() {
		name = "this Mac"
	}
	fmt.Printf("%s:\n", name)
	for {
		l, err := c.Next()
		if err != nil {
			return err
		}
		if l.Result != nil {
			return nil
		}
		fmt.Println(l.Note)
	}
}

// reach makes sure this machine can log in to the Mac with a key.
func reach(ctx context.Context, m *client.Mac, passwordFile string) error {
	try := func() error {
		out, err := exec.CommandContext(ctx, "ssh", append(client.SSHArgs(), "-o", "StrictHostKeyChecking=accept-new", m.Host, "uname")...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s", last(string(out)))
		}
		if last(string(out)) != "Darwin" {
			return proto.Errorf(proto.Usage, "%s is not a Mac", m.Host)
		}
		return nil
	}
	err := try()
	if err == nil {
		return nil
	}
	conf, _ := exec.CommandContext(ctx, "ssh", "-G", m.Host).Output() // what ~/.ssh/config makes of the name
	if strings.Contains(err.Error(), "Host key verification failed") {
		name := m.Host
		if f := regexp.MustCompile(`(?m)^hostname (\S+)$`).FindSubmatch(conf); f != nil {
			name = string(f[1])
		}
		return &proto.Error{Code: proto.Unreachable, Message: m.Host + " is not the machine it was: its SSH key changed",
			Hint: "if the Mac was reinstalled: `ssh-keygen -R " + name + "`, then again"}
	}
	if !strings.Contains(err.Error(), "Permission denied") {
		return &proto.Error{Code: proto.Unreachable, Message: "cannot reach " + m.Host + ": " + err.Error(),
			Hint: "on the Mac: System Settings → General → Sharing → Remote Login: on"}
	}
	home, _ := os.UserHomeDir()
	var keys []string
	for _, f := range regexp.MustCompile(`(?m)^identityfile (.+)$`).FindAllSubmatch(conf, -1) {
		key := strings.Replace(string(f[1]), "~", home, 1) + ".pub"
		if mac.Exists(key) {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		key := filepath.Join(home, ".ssh/id_ed25519")
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
			return fmt.Errorf("ssh-keygen: %s", last(string(out)))
		}
		keys = []string{key + ".pub"}
	}
	c := exec.CommandContext(ctx, "ssh-copy-id", "-i", keys[0], m.Host)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stderr, os.Stderr
	if passwordFile != "" { // answer ssh's question from the file
		abs, _ := filepath.Abs(passwordFile)
		ask, err := os.CreateTemp("", "outboard-ask-")
		if err != nil {
			return err
		}
		defer os.Remove(ask.Name())
		fmt.Fprintf(ask, "#!/bin/sh\ncat '%s'\n", strings.ReplaceAll(abs, "'", `'\''`))
		ask.Close()
		os.Chmod(ask.Name(), 0o700)
		c.Env = append(os.Environ(), "SSH_ASKPASS="+ask.Name(), "SSH_ASKPASS_REQUIRE=force")
	}
	if err := c.Run(); err != nil {
		return &proto.Error{Code: proto.Usage, Message: "could not install this machine's SSH key on " + m.Host,
			Hint: "give the password of the Mac's user: `outboard setup " + m.Host + " --password-file FILE`"}
	}
	return try()
}

// thisMachine readies the client: the skill for its agents, and the links
// between its T3 Code and the Mac's.
func thisMachine(ctx context.Context, m *client.Mac) error {
	home, _ := os.UserHomeDir()
	skill := filepath.Join(home, ".local/share/outboard/skill")
	if !skills.Installed(skill) {
		if err := skills.Install(skill); err != nil {
			return err
		}
	}
	fmt.Println("  ✓ the mac skill in every agent account")
	here := machine{name: "here"}
	there := machine{name: m.Host, ssh: append(client.SSHArgs(), m.Host)}
	for _, pair := range [][2]machine{{here, there}, {there, here}} {
		switch linked, err := linkT3(ctx, pair[0], pair[1]); {
		case err != nil:
			fmt.Printf("  ✗ T3 Code %s reaches %s: %v\n", pair[0].name, pair[1].name, err)
		case linked:
			fmt.Printf("  ✓ T3 Code %s reaches %s\n", pair[0].name, pair[1].name)
		}
	}
	return simlockHost(ctx, home, there)
}

// machine runs shell commands here or on the Mac.
type machine struct {
	name string
	ssh  []string
}

func (m machine) sh(ctx context.Context, script string) (string, error) {
	script = `PATH="$HOME/.local/bin:$HOME/.local/share/mise/shims:/opt/homebrew/bin:$PATH"; ` + script
	c := exec.CommandContext(ctx, "bash", "-c", script)
	if m.ssh != nil {
		c = exec.CommandContext(ctx, "ssh", append(append([]string{}, m.ssh...), script)...)
	}
	var errb bytes.Buffer
	c.Stderr = &errb
	out, err := c.Output()
	if err != nil {
		why := last(errb.String())
		if e := regexp.MustCompile(`\w*Error: .*`).FindString(errb.String()); e != "" { // before a stack trace
			why = e
		}
		err = fmt.Errorf("%w: %s", err, why)
	}
	return strings.TrimSpace(string(out)), err
}

var pairing = regexp.MustCompile(`Pairing URL: (https?://[^/\s]+)\S*?#token=([A-Za-z0-9-]+)`)

// linkT3 lets from's agents start and follow threads on to.
func linkT3(ctx context.Context, from, to machine) (bool, error) {
	id, err := to.sh(ctx, "cat ~/.t3/userdata/environment-id")
	if err != nil {
		return false, nil // no T3 Code there
	}
	links, err := from.sh(ctx, "t3 environment list --json")
	if err != nil {
		return false, nil // or here
	}
	if strings.Contains(links, id) {
		return true, nil
	}
	out, err := to.sh(ctx, "t3 pair --tailscale --ttl 5m --label outboard")
	if err != nil {
		return false, err
	}
	p := pairing.FindStringSubmatch(out)
	if p == nil {
		return false, errors.New("`t3 pair` printed no pairing URL")
	}
	_, err = from.sh(ctx, "t3 environment link '"+p[1]+"' --pairing-code '"+p[2]+"' --access full-access")
	return err == nil, err
}

// simlockHost gives T3 Code here a way to the Mac's simulators. T3 has no
// command to add one, so a person pastes the token into its settings.
func simlockHost(ctx context.Context, home string, there machine) error {
	b, err := os.ReadFile(filepath.Join(home, ".t3/userdata/settings.json"))
	if err != nil {
		return nil
	}
	name, err := there.sh(ctx, `tailscale status --json | jq -r '.Self.DNSName | rtrimstr(".")'`)
	if err != nil || name == "" {
		return nil
	}
	var t3 struct {
		SimlockDeviceHosts []struct{ GatewayURL string }
	}
	json.Unmarshal(b, &t3)
	url := "https://" + name + ":4701"
	added := false
	for _, h := range t3.SimlockDeviceHosts {
		added = added || h.GatewayURL == url
	}
	host, _ := os.Hostname()
	label := "t3-" + host
	tokens, err := there.sh(ctx, "tailscale serve --bg --https=4701 http://127.0.0.1:4701 >/dev/null && simlock token list")
	if err != nil {
		return err
	}
	known := strings.Contains(tokens, `"`+label+`"`) // not after the Mac was reset
	if added && known {
		fmt.Println("  ✓ T3 Code here has the Mac's simulators")
		return nil
	}
	file := filepath.Join(home, ".config/outboard/simlock-token")
	if !known || !mac.Exists(file) {
		token, err := there.sh(ctx, "simlock token create --role agent --label '"+label+"'")
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
			return err
		}
	}
	fmt.Printf("  ✋ For the Mac's simulators, in T3 Code's settings for this %s machine: search Simlock, and give the host %s (add it if it isn't there) the token in %s\n", runtime.GOOS, url, file)
	return nil
}

package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"outboard/internal/proto"
)

// Mac is how this machine reaches the Mac: over SSH, or directly when it is
// the Mac.
type Mac struct {
	Host string // "" on the Mac itself
	Root string
}

func (m *Mac) Local() bool { return m.Host == "" }

// SSHArgs are the options of every connection. Auth is whatever ssh is set up
// with; the connection is shared and kept for a while, so commands start in
// milliseconds.
func SSHArgs() []string {
	d, err := os.UserCacheDir()
	if err != nil {
		d = os.TempDir()
	}
	d = filepath.Join(d, "outboard")
	os.MkdirAll(d, 0o700)
	return []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=8",
		"-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=3",
		"-o", "ControlMaster=auto", "-o", "ControlPath=" + filepath.Join(d, "cm-%C"), "-o", "ControlPersist=10m",
	}
}

// ownSSHArgs are for a connection of its own, which port forwards need: they
// live and die with it.
func ownSSHArgs(forwards []Forward) []string {
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=8",
		"-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=3",
		"-o", "ControlPath=none", "-o", "ExitOnForwardFailure=yes",
	}
	for _, f := range forwards {
		args = append(args, "-R", fmt.Sprintf("%d:localhost:%d", f.Mac, f.Here))
	}
	return args
}

func (m *Mac) remoteDir() string {
	if m.Root == "" {
		return `"$HOME/.outboard"`
	}
	return quote(m.Root)
}

func (m *Mac) command(ctx context.Context, op string, forwards []Forward) *exec.Cmd {
	if m.Local() {
		self, _ := os.Executable()
		c := exec.CommandContext(ctx, self, "mac", op)
		if m.Root != "" {
			c.Env = append(os.Environ(), "OUTBOARD_HOME="+m.Root)
		}
		return c
	}
	args := SSHArgs()
	if len(forwards) > 0 {
		args = ownSSHArgs(forwards)
	}
	remote := "OUTBOARD_HOME=" + m.remoteDir() + " exec " + m.remoteDir() + "/bin/" + quote(proto.Version) + "/outboard mac " + op
	return exec.CommandContext(ctx, "ssh", append(args, m.Host, remote)...)
}

func quote(s string) string {
	if regexp.MustCompile(`^[A-Za-z0-9/._+=:,@-]+$`).MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// macBinary is the Mac's build of this version, shipped next to this one.
func macBinary() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return self, nil
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return "", err
	}
	p := filepath.Join(filepath.Dir(self), "outboard-darwin-arm64")
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("outboard-darwin-arm64 is missing next to %s", self)
	}
	return p, nil
}

// Install puts this version on the Mac, next to the others.
func (m *Mac) Install(ctx context.Context) error {
	p, err := macBinary()
	if err != nil {
		return err
	}
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	dir := m.remoteDir() + "/bin/" + quote(proto.Version)
	c := exec.CommandContext(ctx, "ssh", append(SSHArgs(), m.Host,
		"set -e; mkdir -p "+dir+"; t="+dir+"/.new.$$; cat > \"$t\"; chmod 755 \"$t\"; mv -f \"$t\" "+dir+"/outboard")...)
	c.Stdin = f
	out, err := c.CombinedOutput()
	return sshError(err, out)
}

var offline = regexp.MustCompile(`(?i)(timed out|timeout|no route to host|connection refused|could not resolve|host is down|network is unreachable|connection closed|broken pipe|kex_exchange)`)

// sshError says what a failed ssh means for the caller.
func sshError(err error, stderr []byte) error {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return err
	}
	msg := lastLine(string(stderr))
	switch {
	case ee.ExitCode() == 255 && offline.MatchString(msg):
		return &proto.Error{Code: proto.Unreachable, Message: "the Mac cannot be reached: " + msg,
			Hint: "it is off or disconnected: tell the user instead of retrying"}
	case ee.ExitCode() == 255:
		return &proto.Error{Code: proto.Unreachable, Message: "ssh: " + msg}
	case ee.ExitCode() == 127 || ee.ExitCode() == 126:
		return proto.Errorf(proto.Missing, "outboard %s is not on the Mac: %s", proto.Version, msg)
	}
	return fmt.Errorf("the Mac: %w: %s", err, msg)
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return s[strings.LastIndexByte(s, '\n')+1:]
}

// Conn is one `outboard mac <op>` in progress.
type Conn struct {
	Hello  proto.Hello
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	out    *bufio.Reader
	stderr bytes.Buffer
}

// Dial starts an op, putting this version on the Mac first if it isn't there.
func (m *Mac) Dial(ctx context.Context, op string, forwards ...Forward) (*Conn, error) {
	c, err := m.dial(ctx, op, forwards)
	var pe *proto.Error
	if errors.As(err, &pe) && pe.Code == proto.Missing && !m.Local() {
		if err := m.Install(ctx); err != nil {
			return nil, err
		}
		return m.dial(ctx, op, forwards)
	}
	return c, err
}

func (m *Mac) dial(ctx context.Context, op string, forwards []Forward) (*Conn, error) {
	c := &Conn{cmd: m.command(ctx, op, forwards)}
	c.cmd.Stderr = &c.stderr
	c.cmd.WaitDelay = 2 * time.Second // a shared connection keeps our pipes open past ssh's end
	var err error
	if c.stdin, err = c.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	stdout, err := c.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	c.out = bufio.NewReaderSize(stdout, 1<<20)
	if err := c.cmd.Start(); err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, func() { stdout.Close() })
	l, err := c.Next()
	if err != nil {
		return nil, err
	}
	if l.Hello == nil || l.Hello.Version != proto.Version {
		c.Close()
		return nil, proto.Errorf(proto.Internal, "the Mac's outboard doesn't match this one (%s)", proto.Version)
	}
	c.Hello = *l.Hello
	return c, nil
}

func (c *Conn) Send(v any) error {
	b, err := json.Marshal(v)
	if err == nil {
		_, err = c.stdin.Write(append(b, '\n'))
	}
	return err
}

// errLost is a connection that broke; what it was doing goes on on the Mac.
var errLost = errors.New("the connection to the Mac broke")

func (c *Conn) Next() (*proto.Line, error) {
	b, err := c.out.ReadBytes('\n')
	if err != nil {
		c.stdin.Close()
		err := sshError(c.cmd.Wait(), c.stderr.Bytes())
		if err == nil {
			err = fmt.Errorf("the Mac's outboard stopped: %s", lastLine(c.stderr.String()))
		}
		return nil, errors.Join(err, errLost)
	}
	var l proto.Line
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, err
	}
	if l.Error != nil {
		c.Close()
		return nil, l.Error
	}
	return &l, nil
}

func (c *Conn) Close() {
	c.stdin.Close()
	t := time.AfterFunc(3*time.Second, func() { c.cmd.Process.Kill() })
	c.cmd.Wait()
	t.Stop()
}

// Call performs an op that answers with one result.
func (m *Mac) Call(ctx context.Context, op string, q proto.Request, v any) (*proto.Hello, error) {
	c, err := m.Dial(ctx, op)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if err := c.Send(q); err != nil {
		return nil, err
	}
	l, err := c.Next()
	if err != nil {
		return nil, err
	}
	b, _ := json.Marshal(l.Result)
	return &c.Hello, json.Unmarshal(b, v)
}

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

// Transport starts Mac-side processes and tells rsync how to reach the Mac.
type Transport interface {
	// Command returns a not-yet-started `outboard mac <op>` invocation.
	Command(ctx context.Context, op string) *exec.Cmd
	// RsyncTarget maps an absolute Mac path to an rsync destination plus
	// the arguments needed to reach it.
	RsyncTarget(path, remoteRsync string) (dest string, args []string)
	// Install uploads a Mac binary for this exact version.
	Install(ctx context.Context, bin io.Reader) error
	Describe() string
}

func NewTransport(c *Config) Transport {
	if c.Local {
		return &Local{Root: c.RemoteRoot}
	}
	return &SSH{Host: c.Host, Root: c.RemoteRoot, Extra: c.SSHOptions}
}

// SSH uses the system OpenSSH client with connection multiplexing. Auth is
// whatever ssh is configured with (Tailscale SSH, keys); outboard adds none.
type SSH struct {
	Host  string
	Root  string
	Extra []string
}

func (s *SSH) Describe() string { return "ssh " + s.Host }

func (s *SSH) baseArgs() []string {
	cm := filepath.Join(cacheDir(), "cm-%C")
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=5", // offline Mac: fail fast
		"-o", "ServerAliveInterval=10",
		"-o", "ServerAliveCountMax=3",
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + cm,
		"-o", "ControlPersist=10m",
	}
	return append(args, s.Extra...)
}

// remoteRoot is a shell fragment: $HOME is expanded by the Mac's shell.
func (s *SSH) remoteRoot() string {
	if s.Root == "" {
		return `"$HOME/.outboard"`
	}
	return shq(s.Root)
}

func (s *SSH) remoteBin() string {
	return s.remoteRoot() + "/bin/" + shq(proto.Version) + "/outboard"
}

func (s *SSH) Command(ctx context.Context, op string) *exec.Cmd {
	remote := "OUTBOARD_HOME=" + s.remoteRoot() + " exec " + s.remoteBin() + " mac " + shq(op)
	args := append(s.baseArgs(), s.Host, remote)
	return exec.CommandContext(ctx, "ssh", args...)
}

func (s *SSH) RsyncTarget(path, remoteRsync string) (string, []string) {
	e := "ssh"
	for _, a := range s.baseArgs() {
		e += " " + shq(a)
	}
	args := []string{"-e", e}
	if remoteRsync != "" {
		args = append(args, "--rsync-path="+remoteRsync)
	}
	return s.Host + ":" + path, args
}

// rsync over ssh: the remote path goes through the Mac's shell once, and
// --protect-args (sent by callers) keeps it from being split.

func (s *SSH) Install(ctx context.Context, bin io.Reader) error {
	dir := s.remoteRoot() + "/bin/" + shq(proto.Version)
	script := "set -e; mkdir -p " + dir + "; t=" + dir + "/.outboard.$$; cat > \"$t\"; chmod 755 \"$t\"; " +
		"xattr -c \"$t\" 2>/dev/null || true; mv -f \"$t\" " + dir + "/outboard"
	c := exec.CommandContext(ctx, "ssh", append(s.baseArgs(), s.Host, script)...)
	c.Stdin = bin
	out, err := c.CombinedOutput()
	if err != nil {
		return classifySSH(err, out)
	}
	return nil
}

// Local runs the Mac side in-process-adjacent: same machine, same binary.
// Used when developing on the Mac and by integration tests.
type Local struct {
	Root string
	Bin  string // defaults to os.Executable()
}

func (l *Local) Describe() string { return "local" }

func (l *Local) Command(ctx context.Context, op string) *exec.Cmd {
	bin := l.Bin
	if bin == "" {
		bin, _ = os.Executable()
	}
	c := exec.CommandContext(ctx, bin, "mac", op)
	c.Env = os.Environ()
	if l.Root != "" {
		c.Env = append(c.Env, "OUTBOARD_HOME="+l.Root)
	}
	return c
}

func (l *Local) RsyncTarget(path, _ string) (string, []string) { return path, nil }

func (l *Local) Install(context.Context, io.Reader) error { return nil }

func cacheDir() string {
	if d := os.Getenv("XDG_CACHE_HOME"); d != "" {
		return filepath.Join(d, "outboard")
	}
	h, _ := os.UserHomeDir()
	d := filepath.Join(h, ".cache", "outboard")
	os.MkdirAll(d, 0o700)
	return d
}

func shq(s string) string {
	if s != "" && regexp.MustCompile(`^[A-Za-z0-9/._+=:,@-]+$`).MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var unreachableRe = regexp.MustCompile(`(?i)(timed out|no route to host|connection refused|could not resolve|host is down|network is unreachable|connection closed by|broken pipe|kex_exchange_identification)`)

// classifySSH turns ssh failures into the errors agents branch on.
func classifySSH(err error, stderr []byte) error {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return err
	}
	msg := strings.TrimSpace(string(stderr))
	switch {
	case ee.ExitCode() == 255 && unreachableRe.MatchString(msg):
		return &proto.Error{Code: proto.ErrUnreachable, Message: "the Mac is unreachable: " + lastLine(msg),
			Hint: "the Mac is offline or asleep; do not retry, tell the human"}
	case ee.ExitCode() == 255:
		return &proto.Error{Code: proto.ErrUnreachable, Message: "ssh failed: " + lastLine(msg),
			Hint: "check `ssh` access to the Mac agent account; do not retry blindly"}
	case ee.ExitCode() == 127 || strings.Contains(msg, "no such file or directory") || strings.Contains(msg, "not found"):
		return &proto.Error{Code: proto.ErrRemoteMissing, Message: "outboard " + proto.Version + " is not installed on the Mac",
			Hint: "run `outboard install-remote`"}
	}
	return fmt.Errorf("remote: %w: %s", err, lastLine(msg))
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// Conn is one Mac-side op in progress.
type Conn struct {
	Hello  proto.Hello
	ctx    context.Context
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	out    *bufio.Reader
	stderr *bytes.Buffer
	stop   func() bool
}

// interrupted is returned when the caller gave up (Ctrl-C, SIGTERM, agent
// tool timeout). The Mac-side job is unaffected.
func interrupted() error {
	return &proto.Error{Code: proto.ErrInterrupted, Message: "interrupted; anything queued on the Mac keeps running",
		Hint: "resume with `outboard wait <job>`", Retry: true}
}

// Dial starts `outboard mac <op>`, reads and verifies the hello line, and
// installs the matching Mac binary once if it is missing.
func Dial(ctx context.Context, t Transport, op string) (*Conn, error) {
	c, err := dial(ctx, t, op)
	var pe *proto.Error
	if errors.As(err, &pe) && pe.Code == proto.ErrRemoteMissing {
		if ierr := AutoInstall(ctx, t); ierr == nil {
			// stderr, so --json output on stdout stays one document.
			fmt.Fprintf(os.Stderr, "outboard: installed %s on %s\n", proto.Version, t.Describe())
			return dial(ctx, t, op)
		}
	}
	return c, err
}

func dial(ctx context.Context, t Transport, op string) (*Conn, error) {
	cmd := t.Command(ctx, op)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	// With SSH multiplexing the mux client hands its stdio to the master,
	// so our pipes only see EOF when the *remote* command ends, even after
	// the local ssh dies. Bound how long Wait waits for them, and close our
	// ends ourselves when the caller gives up.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &Conn{ctx: ctx, cmd: cmd, stdin: stdin, out: bufio.NewReaderSize(stdout, 1<<20), stderr: &stderr}
	c.stop = context.AfterFunc(ctx, func() { stdout.Close(); stdin.Close() })
	var env proto.Envelope
	if err := c.next(&env); err != nil {
		stdin.Close()
		werr := cmd.Wait()
		c.stop()
		if ctx.Err() != nil {
			return nil, interrupted()
		}
		if werr != nil {
			return nil, classifySSH(werr, stderr.Bytes())
		}
		return nil, err
	}
	if env.Error != nil {
		c.Close()
		return nil, env.Error
	}
	if env.Hello == nil {
		c.Close()
		return nil, proto.Errorf(proto.ErrInternal, "Mac side did not say hello")
	}
	c.Hello = *env.Hello
	if c.Hello.Version != proto.Version {
		c.Close()
		return nil, &proto.Error{Code: proto.ErrVersionMismatch,
			Message: fmt.Sprintf("client %s reached Mac binary %s", proto.Version, c.Hello.Version),
			Hint:    "run `outboard install-remote`"}
	}
	return c, nil
}

func (c *Conn) next(env *proto.Envelope) error {
	line, err := c.out.ReadBytes('\n')
	if len(line) == 0 && err != nil {
		return io.ErrUnexpectedEOF
	}
	return json.Unmarshal(line, env)
}

// Send writes one JSON line to the Mac side.
func (c *Conn) Send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

// Next reads the next envelope; Mac-side errors are returned as *proto.Error.
func (c *Conn) Next() (*proto.Envelope, error) {
	var env proto.Envelope
	if err := c.next(&env); err != nil {
		c.stdin.Close()
		werr := c.cmd.Wait()
		if c.ctx.Err() != nil {
			return nil, interrupted()
		}
		if werr != nil {
			return nil, classifySSH(werr, c.stderr.Bytes())
		}
		return nil, proto.Errorf(proto.ErrInternal, "Mac side ended unexpectedly: %s", lastLine(c.stderr.String()))
	}
	if env.Error != nil {
		return nil, env.Error
	}
	return &env, nil
}

// Result decodes the result of the next envelope into v.
func (c *Conn) Result(v any) error {
	env, err := c.Next()
	if err != nil {
		return err
	}
	b, _ := json.Marshal(env.Result)
	return json.Unmarshal(b, v)
}

// Stream copies the rest of the Mac side's stdout (used by follow).
func (c *Conn) Stream(w io.Writer) error {
	_, err := io.Copy(w, c.out)
	return err
}

func (c *Conn) Close() error {
	if c.stop != nil {
		defer c.stop()
	}
	c.stdin.Close()
	done := make(chan error, 1)
	go func() { done <- c.cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		c.cmd.Process.Kill()
		return <-done
	}
}

// Call performs a simple request/response op.
func Call(ctx context.Context, t Transport, op string, req proto.Request, v any) (*proto.Hello, error) {
	c, err := Dial(ctx, t, op)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	req.Op = op
	if err := c.Send(req); err != nil {
		return nil, err
	}
	if err := c.Result(v); err != nil {
		return nil, err
	}
	return &c.Hello, nil
}

// MacBinaryPath finds the darwin/arm64 binary shipped next to this one
// (release archives contain both), or OUTBOARD_MAC_BINARY.
func MacBinaryPath() (string, error) {
	if p := os.Getenv("OUTBOARD_MAC_BINARY"); p != "" {
		return p, nil
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		return os.Executable()
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	p := filepath.Join(filepath.Dir(self), "outboard-darwin-arm64")
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("no Mac binary next to %s (expected outboard-darwin-arm64); set OUTBOARD_MAC_BINARY", self)
	}
	return p, nil
}

func AutoInstall(ctx context.Context, t Transport) error {
	p, err := MacBinaryPath()
	if err != nil {
		return err
	}
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	return t.Install(ctx, f)
}

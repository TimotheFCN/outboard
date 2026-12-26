package mac

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"outboard/internal/proto"
)

// A job is a command run by Outboard's service, so it has Outboard's macOS
// permissions and outlives the client that started it. It leaves:
//
//	jobs/<id>.json  what it is, and its exit code once it ends
//	jobs/<id>.log   its output, both streams in order (see logWriter)
//	jobs/<id>.live  locked while it runs, however it ends; its mtime is when
//	                someone last looked at the job
//	jobs/<id>.spec  environment and stdin, deleted as soon as the job has them

// Self, as a job's command, is this version of outboard.
const Self = "@outboard"

func (r Root) jobFile(id, ext string) string { return r.Path("jobs", id+"."+ext) }

// startJob records the job and has the service run it.
func (r Root) startJob(from proto.Origin, dir string, job proto.Job) (*proto.Info, error) {
	if len(job.Argv) == 0 {
		return nil, proto.Errorf(proto.Usage, "no command")
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if job.Argv[0] == Self {
		job.Argv = append([]string{self}, job.Argv[1:]...)
	}
	b := make([]byte, 4)
	rand.Read(b)
	id := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))[:6]
	info := &proto.Info{
		ID: id, Command: strings.Join(job.Argv, " "), Client: from.Client, Path: from.Path,
		Dir: dir, Screen: job.Screen, Started: time.Now().UTC(),
	}
	spec, _ := json.Marshal(job)
	if err := os.WriteFile(r.jobFile(id, "spec"), spec, 0o600); err != nil {
		return nil, err
	}
	if err := r.saveJob(info); err != nil {
		return nil, err
	}
	if _, err := r.ask(serviceRequest{Exec: self, Job: id}); err != nil {
		os.Remove(r.jobFile(id, "spec"))
		os.Remove(r.jobFile(id, "json"))
		return nil, err
	}
	info.Running = true
	return info, nil
}

func (r Root) saveJob(j *proto.Info) error {
	c := *j
	c.Running = false // a fact about now, not about the job
	b, _ := json.Marshal(c)
	return writeFile(r.jobFile(j.ID, "json"), b)
}

// Job reads a job's record.
func (r Root) Job(id string) (*proto.Info, error) {
	b, err := os.ReadFile(r.jobFile(filepath.Base(id), "json"))
	if err != nil {
		return nil, proto.Errorf(proto.NotFound, "no job %q", id)
	}
	var j proto.Info
	if err := json.Unmarshal(b, &j); err != nil {
		return nil, err
	}
	if j.Ended == nil {
		if unlock, err := Lock(r.jobFile(id, "live"), false); err == nil && unlock == nil {
			j.Running = true
		} else if unlock != nil {
			unlock()
			// It may have ended between the two reads.
			if b, err := os.ReadFile(r.jobFile(id, "json")); err == nil {
				json.Unmarshal(b, &j)
			}
		}
	}
	return &j, nil
}

// Jobs lists the recorded jobs, newest first.
func (r Root) Jobs() []*proto.Info {
	files, _ := filepath.Glob(r.Path("jobs", "*.json"))
	var out []*proto.Info
	for _, f := range files {
		if j, err := r.Job(strings.TrimSuffix(filepath.Base(f), ".json")); err == nil {
			out = append(out, j)
		}
	}
	sortBy(out, func(a, b *proto.Info) bool { return a.Started.After(b.Started) })
	return out
}

func sortBy[T any](s []T, less func(a, b T) bool) {
	sort.SliceStable(s, func(i, j int) bool { return less(s[i], s[j]) })
}

// findJob resolves an id. Without one it is the job that runs from the same
// directory, or else the last one that did.
func (r Root) findJob(id string, from proto.Origin) (*proto.Info, error) {
	if id != "" {
		return r.Job(id)
	}
	var last *proto.Info
	var running []*proto.Info
	for _, j := range r.Jobs() {
		if j.Client != from.Client || j.Path != from.Path {
			continue
		}
		if last == nil {
			last = j
		}
		if j.Running {
			running = append(running, j)
		}
	}
	switch {
	case last == nil:
		return nil, proto.Errorf(proto.NotFound, "no job was started from %s", from.Path)
	case len(running) == 1:
		return running[0], nil
	case len(running) > 1:
		var list []string
		for _, j := range running {
			list = append(list, "\n  "+j.ID+"  "+firstLine(j.Command))
		}
		return nil, proto.Errorf(proto.Usage, "several jobs run from here, say which:%s", strings.Join(list, ""))
	}
	return last, nil
}

// ---- output ----

// The log is a sequence of frames: stream (o, e, or n for outboard's own
// notes), length, bytes. One file keeps both streams in the order they came.

const frameHeader = 5

type logWriter struct {
	mu sync.Mutex
	f  *os.File
}

func (w *logWriter) write(stream byte, b []byte) {
	if len(b) == 0 {
		return
	}
	frame := make([]byte, frameHeader, frameHeader+len(b))
	frame[0] = stream
	binary.BigEndian.PutUint32(frame[1:], uint32(len(b)))
	w.mu.Lock()
	defer w.mu.Unlock()
	w.f.Write(append(frame, b...))
}

func (w *logWriter) note(format string, a ...any) { w.write('n', []byte(fmt.Sprintf(format, a...))) }

func (w *logWriter) copy(stream byte, from io.Reader, done *sync.WaitGroup) {
	defer done.Done()
	buf := make([]byte, 32<<10)
	for {
		n, err := from.Read(buf)
		w.write(stream, buf[:n])
		if err != nil {
			return
		}
	}
}

// readFrame returns the frame at pos, or nil when it isn't there (yet).
func readFrame(f io.ReaderAt, pos int64) (stream byte, b []byte) {
	var h [frameHeader]byte
	if n, _ := f.ReadAt(h[:], pos); n < frameHeader {
		return 0, nil
	}
	b = make([]byte, binary.BigEndian.Uint32(h[1:]))
	if n, _ := f.ReadAt(b, pos+frameHeader); n < len(b) {
		return 0, nil
	}
	return h[0], b
}

func frameLine(stream byte, b []byte, pos int64) proto.Line {
	l := proto.Line{Pos: pos}
	switch stream {
	case 'o':
		l.Out = b
	case 'e':
		l.Err = b
	default:
		l.Note = string(b)
	}
	return l
}

// follow sends a job's output from pos on, until the job ends.
func (r Root) follow(ctx context.Context, j *proto.Info, pos int64, send func(proto.Line)) (*proto.Info, error) {
	looked := func() { os.Chtimes(r.jobFile(j.ID, "live"), time.Now(), time.Now()) }
	looked()
	watching := time.NewTicker(time.Minute)
	defer watching.Stop()
	f, err := os.OpenFile(r.jobFile(j.ID, "log"), os.O_RDONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ended := make(chan struct{})
	go func() { // the lock comes free the moment the job ends
		if unlock, _ := Lock(r.jobFile(j.ID, "live"), true); unlock != nil {
			unlock()
		}
		close(ended)
	}()
	for last := false; ; {
		for {
			stream, b := readFrame(f, pos)
			if b == nil {
				break
			}
			pos += frameHeader + int64(len(b))
			send(frameLine(stream, b, pos))
		}
		if last {
			return r.Job(j.ID)
		}
		select {
		case <-ended:
			last = true // read what it wrote on its way out
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-watching.C:
			looked()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// tail sends the last n lines of a job's output so far.
func (r Root) tail(j *proto.Info, n int, send func(proto.Line)) error {
	os.Chtimes(r.jobFile(j.ID, "live"), time.Now(), time.Now())
	f, err := os.Open(r.jobFile(j.ID, "log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	type piece struct { // a line, or part of one
		stream byte
		b      []byte
	}
	var ps []piece
	for pos := int64(0); ; {
		stream, b := readFrame(f, pos)
		if b == nil {
			break
		}
		pos += frameHeader + int64(len(b))
		for _, l := range bytes.SplitAfter(b, []byte("\n")) {
			if len(l) > 0 {
				ps = append(ps, piece{stream, l})
			}
		}
		if most := 4 * (n + 1000); len(ps) > 2*most {
			ps = append([]piece{}, ps[len(ps)-most:]...)
		}
	}
	from, seen := len(ps), 0
	for ; from > 0; from-- {
		if from < len(ps) && bytes.HasSuffix(ps[from-1].b, []byte("\n")) {
			if seen++; seen == n {
				break
			}
		}
	}
	for _, p := range ps[from:] {
		send(frameLine(p.stream, p.b, 0))
	}
	return nil
}

// RunJob runs a job to its end and returns all it printed. Setup uses it for
// what needs Outboard's permissions.
func (r Root) RunJob(job proto.Job) (out string, code int, err error) {
	j, err := r.startJob(proto.Origin{Client: "setup", Path: Home()}, Home(), job)
	if err != nil {
		return "", 0, err
	}
	var b bytes.Buffer
	j, err = r.follow(context.Background(), j, 0, func(l proto.Line) {
		b.Write(l.Out)
		b.Write(l.Err)
		b.WriteString(l.Note)
	})
	if err != nil || j.Exit == nil {
		return b.String(), 0, errors.Join(err, errors.New("the job was cut off"))
	}
	return b.String(), *j.Exit, nil
}

// ---- running ----

// ExecJob is `outboard mac exec <id>`: what the service starts for each job.
// Its fd 3 holds the lock on <id>.live. It leaves nothing of the job behind.
func ExecJob(id string) int {
	syscall.CloseOnExec(3)
	r, err := Open()
	if err != nil {
		return 1
	}
	j, err := r.Job(id)
	if err != nil {
		return 1
	}
	f, err := os.OpenFile(r.jobFile(id, "log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 1
	}
	w := &logWriter{f: f}
	j.PID = os.Getpid()
	r.saveJob(j)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)

	exit := r.execJob(j, w, stop)
	for _, c := range r.Copies() {
		if within(c.Tree(), map[string]bool{j.Dir: true}) {
			c.touch() // it was in use until now
		}
	}
	now := time.Now().UTC()
	j.Exit, j.Ended = &exit, &now
	r.saveJob(j)
	return exit
}

func (r Root) execJob(j *proto.Info, w *logWriter, stop <-chan os.Signal) int {
	var job proto.Job
	b, err := os.ReadFile(r.jobFile(j.ID, "spec"))
	os.Remove(r.jobFile(j.ID, "spec"))
	if err == nil {
		err = json.Unmarshal(b, &job)
	}
	if err != nil {
		w.note("cannot read the job: %v", err)
		return 255
	}
	overdue := make(<-chan struct{})
	if job.Screen {
		s, err := r.takeScreen(j, w, stop)
		if err != nil {
			w.note("%v", err)
			return 255
		}
		defer s.release()
		overdue = s.overdue
	}

	limitProcesses()
	argv := job.Argv
	env := r.jobEnv(&job)
	bin := lookPath(argv[0], j.Dir, env)
	if len(argv) == 1 && !executable(bin) {
		bin, argv = Shell(), []string{"bash", "-c", argv[0]}
	}
	c := exec.Command(bin, argv[1:]...)
	c.Args[0] = argv[0]
	c.Dir, c.Env = j.Dir, env
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if job.Stdin != nil {
		c.Stdin = strings.NewReader(string(job.Stdin))
	}
	stdout, _ := c.StdoutPipe()
	stderr, _ := c.StderrPipe()
	if err := c.Start(); err != nil {
		w.note("%v", err)
		if errors.Is(err, os.ErrPermission) {
			return 126
		}
		return 127
	}
	var output sync.WaitGroup
	output.Add(2)
	go w.copy('o', stdout, &output)
	go w.copy('e', stderr, &output)

	ended := make(chan *os.ProcessState, 1)
	go func() {
		st, _ := c.Process.Wait()
		ended <- st
	}()
	var st *os.ProcessState
	select {
	case st = <-ended:
	case <-stop:
		w.note("cancelled")
	case <-overdue:
		w.note("ended: it held the screen for %s and others are waiting", screenLimit)
	}
	stopped := st == nil
	if stopped {
		st = endGroup(c.Process.Pid, ended)
	}
	// Whatever the command left running in the background goes with it.
	syscall.Kill(-c.Process.Pid, syscall.SIGTERM)
	for i := 0; i < 100 && syscall.Kill(-c.Process.Pid, 0) == nil; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	drained := make(chan struct{})
	go func() { output.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(2 * time.Second): // something detached itself and still holds our pipe
	}
	if ws, ok := st.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	if stopped && st.ExitCode() == 0 { // it was told to stop, and did so cleanly: still no success
		return 128 + int(syscall.SIGTERM)
	}
	return st.ExitCode()
}

// endGroup asks a job's processes to stop, then makes them.
func endGroup(pgid int, ended <-chan *os.ProcessState) *os.ProcessState {
	syscall.Kill(-pgid, syscall.SIGTERM)
	select {
	case st := <-ended:
		return st
	case <-time.After(5 * time.Second):
		syscall.Kill(-pgid, syscall.SIGKILL)
		return <-ended
	}
}

// cancel stops a running job and waits until it is gone.
func (r Root) cancel(j *proto.Info) (*proto.Info, error) {
	for i := 0; j.Running && j.PID == 0 && i < 100; i++ { // just starting
		time.Sleep(20 * time.Millisecond)
		j, _ = r.Job(j.ID)
	}
	if !j.Running || j.PID == 0 {
		return j, nil
	}
	if err := syscall.Kill(j.PID, syscall.SIGTERM); err != nil && err != syscall.ESRCH {
		return nil, err
	}
	if unlock, _ := Lock(r.jobFile(j.ID, "live"), true); unlock != nil {
		unlock()
	}
	return r.Job(j.ID)
}

// ---- environment ----

// jobEnv is the same for every job on purpose: Xcode hashes the environment
// into its build plan, so a variable that changed each time would make every
// warm build plan again.
func (r Root) jobEnv(job *proto.Job) []string {
	env := map[string]string{}
	if job.Clean {
		env = job.Env
	} else {
		for _, k := range []string{"HOME", "USER", "LOGNAME", "TMPDIR"} {
			env[k] = os.Getenv(k)
		}
		for k, v := range map[string]string{
			"SHELL": Shell(), "LANG": "en_US.UTF-8", "LC_ALL": "en_US.UTF-8",
			"TERM": "dumb", "NO_COLOR": "1",
			"CI":                              "1", // there is no terminal: tools must not ask questions
			"COREPACK_ENABLE_DOWNLOAD_PROMPT": "0",
			"AGENT_DEVICE_MACOS_APP_BACKEND":  "native", // Mac apps are controlled in the background, several at once
			"NSUnbufferedIO":                  "YES",    // what a Swift program prints reaches the log at once
		} {
			env[k] = v
		}
		for k, v := range job.Env {
			env[k] = v
		}
		path := strings.Join(r.ToolPath(), ":")
		if p := job.Env["PATH"]; p != "" {
			path = p + ":" + path
		}
		env["PATH"] = path
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		if v != "" {
			out = append(out, k+"="+v)
		}
	}
	sort.Strings(out)
	return out
}

func lookPath(name, dir string, env []string) string {
	if strings.Contains(name, "/") {
		if !filepath.IsAbs(name) {
			return filepath.Join(dir, name)
		}
		return name
	}
	for _, kv := range env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			for _, d := range filepath.SplitList(p) {
				if f := filepath.Join(d, name); executable(f) {
					return f
				}
			}
		}
	}
	return name
}

// ---- the screen ----

// Apps can be driven in the background side by side, but there is one mouse
// focus and one frontmost app. `run --screen` jobs take turns for it.

const screenLimit = 10 * time.Minute

type screen struct {
	unlock  func()
	overdue chan struct{}
}

func (r Root) takeScreen(j *proto.Info, w *logWriter, stop <-chan os.Signal) (*screen, error) {
	path := r.Path("run", "screen.lock")
	unlock, err := Lock(path, false)
	if err != nil {
		return nil, err
	}
	if unlock == nil {
		if h, err := r.ScreenHolder(); err == nil {
			w.note("waiting for the screen, held by job %s since %s: %s", h.ID, h.Started.Local().Format("15:04"), firstLine(h.Command))
		}
		// A shared lock on .wait tells the holder that someone is waiting.
		wait, err := os.OpenFile(r.Path("run", "screen.wait"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		defer wait.Close()
		syscall.Flock(int(wait.Fd()), syscall.LOCK_SH)
		for unlock == nil {
			select {
			case <-stop:
				return nil, errors.New("cancelled while waiting for the screen")
			case <-time.After(200 * time.Millisecond):
			}
			if unlock, err = Lock(path, false); err != nil {
				return nil, err
			}
		}
	}
	os.WriteFile(path, []byte(j.ID), 0o600)
	s := &screen{unlock: unlock, overdue: make(chan struct{})}
	go func() {
		time.Sleep(screenLimit)
		for {
			if free, err := Lock(r.Path("run", "screen.wait"), false); err == nil && free == nil {
				close(s.overdue)
				return
			} else if free != nil {
				free()
			}
			time.Sleep(5 * time.Second)
		}
	}()
	return s, nil
}

func (s *screen) release() { s.unlock() }

// ScreenHolder is the job that has the screen, or an error.
func (r Root) ScreenHolder() (*proto.Info, error) {
	b, err := os.ReadFile(r.Path("run", "screen.lock"))
	if err != nil {
		return nil, err
	}
	j, err := r.Job(string(b))
	if err == nil && !j.Running {
		err = errors.New("free")
	}
	return j, err
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i] + " …"
	}
	if len(s) > 100 {
		s = s[:100] + "…"
	}
	return s
}

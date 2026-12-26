package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests run the real client against the real Mac side. On any machine:
// a stand-in for ssh runs the remote command here, in another home directory.

type world struct {
	t       *testing.T
	bin     string
	env     []string
	macHome string
	repo    string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	for _, tool := range []string{"rsync", "git", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("no " + tool)
		}
	}
	dir, err := os.MkdirTemp("/tmp", "ob") // short: a socket's path has a limit
	if err != nil {
		t.Fatal(err)
	}
	dir, _ = filepath.EvalSymlinks(dir)
	w := &world{t: t, bin: filepath.Join(dir, "bin/outboard"), macHome: filepath.Join(dir, "mac"), repo: filepath.Join(dir, "work/app")}
	t.Cleanup(func() { os.RemoveAll(dir) })
	home := filepath.Join(dir, "home")
	for _, d := range []string{filepath.Dir(w.bin), w.macHome, w.repo, home} {
		os.MkdirAll(d, 0o755)
	}
	if out, err := exec.Command("go", "build", "-o", w.bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	b, _ := os.ReadFile(w.bin)
	os.WriteFile(filepath.Join(filepath.Dir(w.bin), "outboard-darwin-arm64"), b, 0o755)
	// ssh [options] HOST COMMAND...
	os.WriteFile(filepath.Join(dir, "bin/ssh"), []byte(`#!/bin/bash
while [[ $1 == -* ]]; do case $1 in -o|-R|-e) shift 2 ;; *) shift ;; esac; done
shift
cd '`+w.macHome+`' && HOME='`+w.macHome+`' exec bash -c "$*"
`), 0o755)
	w.env = []string{
		"PATH=" + filepath.Join(dir, "bin") + ":" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + dir,
		"OUTBOARD_HOST=mac", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
	}
	w.write("hello.txt", "one\n")
	w.write(".gitignore", "build/\n.env\n")
	w.git("init", "-q", "-b", "main")
	w.git("add", ".")
	w.git("commit", "-qm", "first")

	s := exec.Command(w.bin, "mac", "service")
	s.Env = append(append([]string{}, w.env...), "HOME="+w.macHome)
	s.Stdout, s.Stderr = os.Stderr, os.Stderr
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Process.Kill(); s.Wait() })
	for i := 0; ; i++ {
		if _, err := os.Stat(filepath.Join(w.macHome, ".outboard/run/outboard.sock")); err == nil {
			break
		}
		if i == 100 {
			t.Fatal("the service did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return w
}

func (w *world) write(path, content string) {
	w.t.Helper()
	p := filepath.Join(w.repo, path)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) git(args ...string) string {
	w.t.Helper()
	c := exec.Command("git", args...)
	c.Dir, c.Env = w.repo, w.env
	out, err := c.CombinedOutput()
	if err != nil {
		w.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (w *world) cmd(args ...string) (*exec.Cmd, *bytes.Buffer, *bytes.Buffer) {
	c := exec.Command(w.bin, args...)
	c.Dir, c.Env = w.repo, w.env
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	return c, &out, &errb
}

func code(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

// run runs outboard and checks its exit code.
func (w *world) run(want int, args ...string) (stdout, stderr string) {
	w.t.Helper()
	c, out, errb := w.cmd(args...)
	if got := code(c.Run()); got != want {
		w.t.Fatalf("outboard %v: exit %d, want %d\nstdout: %s\nstderr: %s", args, got, want, out, errb)
	}
	return out.String(), errb.String()
}

func equal(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %q, want %q", what, got, want)
	}
}

func TestRun(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	out, errs := w.run(0, "run", "--", "cat", "hello.txt")
	equal(t, "stdout", out, "one\n")
	equal(t, "stderr of a quick command", errs, "")
	out, errs = w.run(7, "run", "--no-sync", "echo out; echo err >&2; exit 7")
	equal(t, "stdout", out, "out\n")
	equal(t, "stderr", errs, "err\n")
	w.run(143, "run", "--no-sync", "kill -TERM $$")
	w.run(127, "run", "--no-sync", "--", "no-such-command", "x")
	out, _ = w.run(0, "run", "--no-sync", "-e", "A=b c", "--", "printenv", "A")
	equal(t, "environment", out, "b c\n")
	out, _ = w.run(0, "run", "--no-sync", "--", "echo", "a  b", "$HOME", "'q'")
	equal(t, "arguments", out, "a  b $HOME 'q'\n")

	c, stdout, _ := w.cmd("run", "-i", "--no-sync", "--", "wc", "-c")
	c.Stdin = strings.NewReader("12345")
	c.Run()
	equal(t, "stdin", strings.TrimSpace(stdout.String()), "5")

	// A lot of output, whole and in order.
	out, _ = w.run(0, "run", "--no-sync", "seq 1 200000")
	if n := strings.Count(out, "\n"); n != 200000 || !strings.HasSuffix(out, "\n200000\n") {
		t.Fatalf("%d lines", n)
	}
	// Nothing on the Mac means outboard's own exit code.
	w.run(255, "logs", "nosuch")
	w.run(255, "run", "--nope", "--", "true")
}

func TestSync(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.write("sub/dir/a b.txt", "x")
	w.write(".env", "SECRET")
	w.write("new.txt", "untracked")
	out, _ := w.run(0, "run", "find . -type f -not -path './.git*' | sort; git rev-parse HEAD; git status --short; basename $PWD")
	equal(t, "the copy", out, "./hello.txt\n./new.txt\n./sub/dir/a b.txt\n"+w.git("rev-parse", "HEAD")+"\n?? new.txt\n?? sub/\napp\n")

	// Builds stay, deletions follow, unchanged files keep their date.
	w.run(0, "run", "mkdir build; echo product > build/out; touch -t 202001010000 hello.txt")
	os.RemoveAll(filepath.Join(w.repo, "sub"))
	now := time.Now().Add(time.Hour)
	os.Chtimes(filepath.Join(w.repo, "hello.txt"), now, now)
	w.write("new.txt", "changed")
	out, _ = w.run(0, "run", "cat build/out new.txt; ls; find hello.txt -newermt 2021-01-01")
	equal(t, "after changes", out, "product\nchangedbuild\nhello.txt\nnew.txt\n")

	// A commit moves the copy's HEAD with it.
	w.git("add", ".")
	w.git("commit", "-qm", "second")
	out, _ = w.run(0, "run", "git status --short; git log --format=%s")
	equal(t, "after a commit", out, "second\nfirst\n")

	// It runs in the same subdirectory, and pull brings files back to it.
	w.write("pkg/x", "")
	c, stdout, errb := w.cmd("run", "pwd; echo made > gen.txt")
	c.Dir = filepath.Join(w.repo, "pkg")
	if err := c.Run(); err != nil || !strings.HasSuffix(stdout.String(), "/app/pkg\n") {
		t.Fatalf("%v %s %s", err, stdout, errb)
	}
	c, _, errb = w.cmd("pull", "gen.txt", "../build/out")
	c.Dir = filepath.Join(w.repo, "pkg")
	if err := c.Run(); err != nil {
		t.Fatalf("%v %s", err, errb)
	}
	for p, want := range map[string]string{"pkg/gen.txt": "made\n", "build/out": "product\n"} {
		b, _ := os.ReadFile(filepath.Join(w.repo, p))
		equal(t, p, string(b), want)
	}
	w.run(255, "pull", "nothing")
	w.run(255, "pull", "../../etc")

	// A second worktree starts from the first one's copy, builds included.
	second := filepath.Join(filepath.Dir(w.repo), "second")
	w.git("worktree", "add", "-q", second, "HEAD~1")
	c, stdout, errb = w.cmd("run", "cat build/out; git log --format=%s; git status --short; ls; ls -a .git")
	c.Dir = second
	if err := c.Run(); err != nil {
		t.Fatalf("%v %s", err, errb)
	}
	equal(t, "the second copy", stdout.String(), "product\nfirst\nbuild\nhello.txt\n.git\n")
	out, _ = w.run(0, "run", "git log --format=%s; ls")
	equal(t, "the first, after it", out, "second\nfirst\nbuild\nhello.txt\nnew.txt\npkg\n")

	// Without a sync too, it runs where the caller is, even if git doesn't
	// know that directory; and a name that looks like a comment is a name.
	os.MkdirAll(filepath.Join(w.repo, "empty"), 0o755)
	w.write("#odd", "")
	c, stdout, _ = w.cmd("run", "pwd; ls ..")
	c.Dir = filepath.Join(w.repo, "empty")
	c.Run()
	if !strings.Contains(stdout.String(), "/app/empty\n#odd\n") {
		t.Fatalf("in an empty directory: %q", stdout)
	}
	c, stdout, _ = w.cmd("run", "--no-sync", "pwd")
	c.Dir = filepath.Join(w.repo, "pkg")
	c.Run()
	if !strings.HasSuffix(stdout.String(), "/app/pkg\n") {
		t.Fatalf("without a sync: %q", stdout)
	}

	// Once a worktree is gone, the next new one takes its copy over, at the
	// same path: builds stay incremental even in Xcode.
	in := func(dir, script string) string {
		c, stdout, errb := w.cmd("run", script)
		c.Dir = dir
		if err := c.Run(); err != nil {
			t.Fatalf("%v %s", err, errb)
		}
		return stdout.String()
	}
	place := in(second, "echo stray > stray.txt; git add stray.txt; echo more >> build/out; pwd")
	w.git("worktree", "remove", "--force", second)
	third, fourth := filepath.Join(filepath.Dir(w.repo), "third"), filepath.Join(filepath.Dir(w.repo), "fourth")
	w.git("worktree", "add", "-q", third, "HEAD")
	w.git("worktree", "add", "-q", fourth, "HEAD")
	equal(t, "the third copy", in(third, "pwd; cat build/out; git log --format=%s; git status --short; ls"), place+"product\nmore\nsecond\nfirst\nbuild\nhello.txt\nnew.txt\n")
	if p := in(fourth, "pwd"); p == place || !strings.HasSuffix(p, "/fourth\n") {
		t.Fatalf("the fourth copy is at %s", p)
	}
	equal(t, "the third copy, again", in(third, "pwd"), place)
}

func TestJobs(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	out, _ := w.run(0, "run", "-d", "--no-sync", "for i in 1 2 3 4 5; do echo $i; done; sleep 60 & sleep 60")
	id := strings.TrimSpace(out)
	time.Sleep(300 * time.Millisecond)
	w.run(0, "run", "--no-sync", "true") // doesn't come between
	out, errs := w.run(0, "logs", id, "--tail", "2")
	equal(t, "tail", out, "4\n5\n")
	if !strings.Contains(errs, "still running") {
		t.Fatalf("stderr: %q", errs)
	}
	start := time.Now()
	w.run(0, "cancel")
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("cancel took %s", d)
	}
	out, errs = w.run(143, "logs", id)
	equal(t, "log", out, "1\n2\n3\n4\n5\n")
	if !strings.Contains(errs, "cancelled") {
		t.Fatalf("stderr: %q", errs)
	}

	// What a job leaves in the background ends with it.
	mark := fmt.Sprintf("31%d", os.Getpid())
	w.run(0, "run", "--no-sync", "sleep "+mark+" & echo started")
	if exec.Command("pgrep", "-f", "sleep "+mark).Run() == nil {
		t.Fatal("a background process survived its job")
	}

	// A client that goes away leaves the job running.
	c, _, errb := w.cmd("run", "--no-sync", "echo begun; sleep 1; echo finished")
	c.Stdout = nil
	begun, _ := c.StdoutPipe()
	c.Start()
	begun.Read(make([]byte, 6))
	c.Process.Signal(os.Interrupt)
	if err := c.Wait(); code(err) != 130 || !strings.Contains(errb.String(), "keeps running") {
		t.Fatalf("%v %s", err, errb)
	}
	out, _ = w.run(0, "logs")
	equal(t, "after the interruption", out, "begun\nfinished\n")

	// One that goes away before the Mac answered says so.
	slow := filepath.Join(t.TempDir(), "ssh")
	os.WriteFile(slow, []byte("#!/bin/bash\ntouch $0.started; exec sleep 30\n"), 0o755)
	c, _, errb = w.cmd("run", "--no-sync", "true")
	c.Env = append(append([]string{}, w.env...), "PATH="+filepath.Dir(slow)+":"+os.Getenv("PATH"))
	c.Start()
	for i := 0; i < 500; i++ {
		if _, err := os.Stat(slow + ".started"); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	c.Process.Signal(os.Interrupt)
	if err := c.Wait(); code(err) != 130 || !strings.Contains(errb.String(), "interrupted") {
		t.Fatalf("%v %s", err, errb)
	}

	// `| head` ends it.
	pipe := exec.Command("bash", "-c", w.bin+" run --no-sync 'while :; do echo y; done' | head -1")
	pipe.Dir, pipe.Env = w.repo, w.env
	if out, _ := pipe.Output(); string(out) != "y\n" {
		t.Fatalf("%q", out)
	}
	for i := 0; ; i++ {
		out, _ = w.run(0, "status", "--json")
		if strings.Contains(out, `"jobs": []`) {
			break
		}
		if i == 40 {
			t.Fatal(out)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestScreen(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	first, _, _ := w.cmd("run", "--no-sync", "--screen", "echo; sleep 1; date +%s%N")
	first.Stdout = nil
	pipe, _ := first.StdoutPipe()
	first.Start()
	pipe.Read(make([]byte, 1)) // it has the screen now
	out, errs := w.run(0, "run", "--no-sync", "--screen", "date +%s%N")
	ended, _ := io.ReadAll(pipe)
	first.Wait()
	if len(ended) == 0 || out <= string(ended) {
		t.Fatalf("the second ran at %s, before the first ended at %s", out, ended)
	}
	if !strings.Contains(errs, "waiting for the screen, held by job ") {
		t.Fatalf("stderr: %q", errs)
	}
}

func TestGuard(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	dir := filepath.Dir(filepath.Dir(w.bin))
	os.MkdirAll(filepath.Join(dir, "shims"), 0o755)
	os.MkdirAll(filepath.Join(dir, "real"), 0o755)
	os.Symlink(w.bin, filepath.Join(dir, "shims/cargo"))
	os.WriteFile(filepath.Join(dir, "real/cargo"), []byte("#!/bin/bash\necho real \"$@\"\nexit 3\n"), 0o755)
	c := exec.Command("bash", "-c", "cargo build 'a b'")
	c.Env = []string{"PATH=" + dir + "/shims:" + dir + "/real:/usr/bin:/bin"}
	out, err := c.Output()
	if string(out) != "real build a b\n" || code(err) != 3 {
		t.Fatalf("%q %v", out, err)
	}
}

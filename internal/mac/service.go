package mac

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"

	"outboard/internal/proto"
)

// The service runs under Outboard.app (`outboard mac service`), and is the one
// thing that must be up on the Mac. Everything it starts has Outboard's macOS
// permissions: jobs, and the app's own questions about the screen. Jobs get
// their own session, so restarting the service (an upgrade) leaves them alone.

type serviceRequest struct {
	Exec string   `json:"exec,omitempty"` // the outboard binary that runs Job
	Job  string   `json:"job,omitempty"`
	App  []string `json:"app,omitempty"` // run Outboard.app with these arguments
}

type serviceReply struct {
	Out   []byte `json:"out,omitempty"`
	Error string `json:"error,omitempty"`
}

func (r Root) socket() string { return r.Path("run", "outboard.sock") }

func (r Root) AppExec() string { return r.Path("Outboard.app", "Contents", "MacOS", "Outboard") }

// ask sends the service one request.
func (r Root) ask(q serviceRequest) ([]byte, error) {
	c, err := net.DialTimeout("unix", r.socket(), 5*time.Second)
	if err != nil {
		return nil, &proto.Error{Code: proto.Internal, Message: "outboard's service is not running on the Mac: " + err.Error(),
			Hint: "`outboard setup` starts it; the Mac's user must be logged in"}
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(time.Minute))
	json.NewEncoder(c).Encode(q)
	var a serviceReply
	if err := json.NewDecoder(c).Decode(&a); err != nil {
		return nil, fmt.Errorf("outboard's service: %w", err)
	}
	if a.Error != "" {
		return a.Out, fmt.Errorf("%s", a.Error)
	}
	return a.Out, nil
}

// App runs Outboard.app with the permissions macOS gave it, and decodes the
// JSON it prints.
func (r Root) App(v any, args ...string) error {
	out, err := r.ask(serviceRequest{App: args})
	if err != nil {
		return err
	}
	return json.Unmarshal(out, v)
}

// Service serves until it is told to stop.
func (r Root) Service() error {
	unlock, err := Lock(r.Path("run", "service.lock"), true) // the old one may still be leaving
	if err != nil {
		return err
	}
	defer unlock()
	os.Remove(r.socket())
	l, err := net.Listen("unix", r.socket())
	if err != nil {
		return err
	}
	os.Chmod(r.socket(), 0o600)
	go func() { // without Outboard.app above it, it has no permissions to give
		for app := os.Getppid(); os.Getppid() == app; {
			time.Sleep(time.Second)
		}
		os.Exit(1)
	}()
	fmt.Printf("%s outboard %s serving %s\n", time.Now().Format(time.RFC3339), proto.Version, r.Dir)
	go r.housekeeping()
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		go r.answer(c)
	}
}

func (r Root) answer(c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(time.Minute))
	var q serviceRequest
	if json.NewDecoder(io.LimitReader(c, 1<<20)).Decode(&q) != nil {
		return
	}
	var a serviceReply
	var err error
	if q.Job != "" {
		err = r.spawn(q.Exec, q.Job)
	} else {
		cmd := exec.Command(r.AppExec(), q.App...)
		cmd.WaitDelay = time.Second
		t := time.AfterFunc(50*time.Second, func() { cmd.Process.Kill() })
		a.Out, err = cmd.Output()
		t.Stop()
	}
	if err != nil {
		a.Error = err.Error()
	}
	json.NewEncoder(c).Encode(a)
}

// spawn starts a job's process with the lock that says it is alive.
func (r Root) spawn(bin, id string) error {
	live, err := os.OpenFile(r.jobFile(id, "live"), os.O_CREATE|os.O_RDWR|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	defer live.Close()
	if err := syscall.Flock(int(live.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	c := exec.Command(bin, "mac", "exec", id)
	c.Dir = r.Dir
	c.ExtraFiles = []*os.File{live} // fd 3
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return err
	}
	go c.Wait()
	return nil
}

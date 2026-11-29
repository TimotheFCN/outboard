// Package locks implements the single-writer workspace lock.
//
// A workspace is held from the start of a sync until the job submitted with
// it finishes, is cancelled, or crashes, and every lock is void after a
// reboot. Liveness is never inferred from timestamps:
//
//   - during a sync, the holder is the live `outboard mac sync` process, which
//     keeps an flock on session.flock (the kernel drops it if the process or
//     its SSH connection dies);
//   - after submission, the holder is a job; it is alive while pueue still
//     reports the task as queued or running.
//
// All reads and writes of lock.json happen under a short flock on .mutex.
package locks

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	KindSession = "session"
	KindJob     = "job"
)

type Holder struct {
	Kind     string    `json:"kind"`
	Token    string    `json:"token"`
	Boot     string    `json:"boot"`
	PID      int       `json:"pid"`
	JobID    string    `json:"job_id,omitempty"`
	Task     int       `json:"task,omitempty"`
	ClientID string    `json:"client_id,omitempty"`
	Since    time.Time `json:"since"`
}

// JobAlive reports whether a job still owns its workspace (pueue task
// queued or running).
type JobAlive func(jobID string, task int) bool

// BusyError is returned when another live holder owns the workspace.
type BusyError struct{ Holder Holder }

func (e *BusyError) Error() string {
	if e.Holder.Kind == KindJob {
		return fmt.Sprintf("workspace locked by job %s", e.Holder.JobID)
	}
	return fmt.Sprintf("workspace locked by an in-progress sync (pid %d)", e.Holder.PID)
}

// Workspace is the lock directory of one workspace.
type Workspace struct {
	Dir  string
	Boot string
	Live JobAlive
}

func (w Workspace) path(n string) string { return filepath.Join(w.Dir, n) }

func (w Workspace) withMutex(fn func() error) error {
	f, err := os.OpenFile(w.path(".mutex"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

func (w Workspace) read() (*Holder, error) {
	b, err := os.ReadFile(w.path("lock.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var h Holder
	if err := json.Unmarshal(b, &h); err != nil {
		return nil, nil // torn/corrupt lock: treat as absent
	}
	return &h, nil
}

func (w Workspace) write(h *Holder) error {
	b, _ := json.Marshal(h)
	tmp := w.path("lock.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, w.path("lock.json"))
}

// sessionHeld reports whether some live process holds session.flock.
func (w Workspace) sessionHeld() bool {
	f, err := os.OpenFile(w.path("session.flock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// alive decides whether h still owns the workspace. Caller holds the mutex.
func (w Workspace) alive(h *Holder) bool {
	if h == nil || h.Boot != w.Boot {
		return false // cleared by reboot
	}
	if w.sessionHeld() {
		return true // a sync (or submission) is in progress
	}
	if h.Kind == KindJob && h.Task > 0 && w.Live != nil {
		return w.Live(h.JobID, h.Task)
	}
	return false
}

// Current returns the live holder, or nil when the workspace is free.
func (w Workspace) Current() (*Holder, error) {
	var out *Holder
	err := w.withMutex(func() error {
		h, err := w.read()
		if err != nil {
			return err
		}
		if w.alive(h) {
			out = h
		}
		return nil
	})
	return out, err
}

// Session is a lock held by the current process.
type Session struct {
	w     Workspace
	token string
	sess  *os.File
}

// Acquire takes the workspace for the current process or returns *BusyError.
func (w Workspace) Acquire(clientID string) (*Session, error) {
	if err := os.MkdirAll(w.Dir, 0o700); err != nil {
		return nil, err
	}
	var s *Session
	err := w.withMutex(func() error {
		h, err := w.read()
		if err != nil {
			return err
		}
		if w.alive(h) {
			return &BusyError{Holder: *h}
		}
		f, err := os.OpenFile(w.path("session.flock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
			return &BusyError{Holder: Holder{Kind: KindSession}}
		}
		tok := token()
		if err := w.write(&Holder{Kind: KindSession, Token: tok, Boot: w.Boot, PID: os.Getpid(),
			ClientID: clientID, Since: time.Now().UTC()}); err != nil {
			f.Close()
			return err
		}
		s = &Session{w: w, token: tok, sess: f}
		return nil
	})
	return s, err
}

// HandToJob records that jobID now owns the workspace. Call it before
// submitting to pueue (task 0) and again with the real task id; the session
// flock keeps the lock alive in between.
func (s *Session) HandToJob(jobID string, task int) error {
	return s.w.withMutex(func() error {
		h, err := s.w.read()
		if err != nil {
			return err
		}
		if h == nil || h.Token != s.token {
			return nil // job already finished and released it
		}
		h.Kind, h.JobID, h.Task = KindJob, jobID, task
		return s.w.write(h)
	})
}

// Close ends the session. If the lock was not handed to a job it is removed.
func (s *Session) Close() error {
	defer s.sess.Close()
	return s.w.withMutex(func() error {
		h, err := s.w.read()
		if err != nil {
			return err
		}
		if h != nil && h.Token == s.token && (h.Kind == KindSession || h.Task == 0) {
			return os.Remove(s.w.path("lock.json"))
		}
		return nil
	})
}

// ReleaseJob removes the lock if jobID holds it. Used by the exec wrapper on
// exit and by cancel.
func (w Workspace) ReleaseJob(jobID string) error {
	return w.withMutex(func() error {
		h, err := w.read()
		if err != nil || h == nil || h.Kind != KindJob || h.JobID != jobID {
			return err
		}
		return os.Remove(w.path("lock.json"))
	})
}

func token() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

package locks

import (
	"errors"
	"testing"
)

func TestAcquireBusyAndRelease(t *testing.T) {
	w := Workspace{Dir: t.TempDir(), Boot: "boot-1"}
	s, err := w.Acquire("c1")
	if err != nil {
		t.Fatal(err)
	}
	var be *BusyError
	if _, err := w.Acquire("c2"); !errors.As(err, &be) {
		t.Fatalf("second acquire: %v, want BusyError", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if h, _ := w.Current(); h != nil {
		t.Fatalf("lock should be free after Close, got %+v", h)
	}
}

func TestHandToJobKeepsLockUntilJobEnds(t *testing.T) {
	alive := true
	w := Workspace{Dir: t.TempDir(), Boot: "b", Live: func(id string, task int) bool { return alive && id == "j1" && task == 7 }}
	s, _ := w.Acquire("c")
	s.HandToJob("j1", 0)
	s.HandToJob("j1", 7)
	s.Close()
	h, _ := w.Current()
	if h == nil || h.JobID != "j1" {
		t.Fatalf("job should hold the lock, got %+v", h)
	}
	alive = false // pueue reports the task done (or the wrapper was SIGKILLed)
	if h, _ := w.Current(); h != nil {
		t.Fatal("lock of a finished job must be stale")
	}
	if _, err := w.Acquire("c"); err != nil {
		t.Fatal(err)
	}
}

func TestFailedSubmitReleases(t *testing.T) {
	w := Workspace{Dir: t.TempDir(), Boot: "b", Live: func(string, int) bool { return true }}
	s, _ := w.Acquire("c")
	s.HandToJob("j1", 0) // pueue add then fails
	s.Close()
	if h, _ := w.Current(); h != nil {
		t.Fatal("lock must be released when submission never completed")
	}
}

func TestRebootVoidsLocks(t *testing.T) {
	dir := t.TempDir()
	w := Workspace{Dir: dir, Boot: "before", Live: func(string, int) bool { return true }}
	s, _ := w.Acquire("c")
	s.HandToJob("j1", 3)
	s.Close()
	after := Workspace{Dir: dir, Boot: "after", Live: func(string, int) bool { return true }}
	if h, _ := after.Current(); h != nil {
		t.Fatal("locks from a previous boot must be void")
	}
}

func TestReleaseJobOnlyReleasesOwner(t *testing.T) {
	w := Workspace{Dir: t.TempDir(), Boot: "b", Live: func(string, int) bool { return true }}
	s, _ := w.Acquire("c")
	s.HandToJob("j1", 3)
	s.Close()
	w.ReleaseJob("j2")
	if h, _ := w.Current(); h == nil {
		t.Fatal("another job must not release the lock")
	}
	w.ReleaseJob("j1")
	if h, _ := w.Current(); h != nil {
		t.Fatal("owner release failed")
	}
}

func TestFastJobFinishingBeforeHandoff(t *testing.T) {
	w := Workspace{Dir: t.TempDir(), Boot: "b", Live: func(string, int) bool { return false }}
	s, _ := w.Acquire("c")
	s.HandToJob("j1", 0)
	w.ReleaseJob("j1") // wrapper finished before the session recorded the task id
	s.HandToJob("j1", 9)
	s.Close()
	if h, _ := w.Current(); h != nil {
		t.Fatal("lock must stay released")
	}
}

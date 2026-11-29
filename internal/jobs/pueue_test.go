package jobs

import (
	"testing"

	"outboard/internal/proto"
)

// Fixture captured from pueue 4.0.5 during Phase 0 spike 2.
const statusFixture = `{"tasks":{
 "2":{"id":2,"group":"heavy","label":"ob:j1","path":"/tmp","status":{"Done":{"enqueued_at":"2026-11-29T18:15:27.747814+01:00","start":"2026-11-29T18:15:28.011617+01:00","end":"2026-11-29T18:15:28.316124+01:00","result":{"Failed":3}}}},
 "3":{"id":3,"group":"heavy","label":"ob:j2","path":"/tmp","status":{"Running":{"enqueued_at":"2026-11-29T18:15:27.751977+01:00","start":"2026-11-29T18:15:28.323091+01:00"}}},
 "4":{"id":4,"group":"heavy","label":"ob:j3","path":"/tmp","status":{"Queued":{"enqueued_at":"2026-11-29T18:15:27.756133+01:00"}}},
 "5":{"id":5,"group":"light","label":"ob:j4","path":"/tmp","status":{"Done":{"enqueued_at":"2026-11-29T18:15:27.751977+01:00","start":"2026-11-29T18:15:28.323091+01:00","end":"2026-11-29T18:15:29.535603+01:00","result":"Killed"}}},
 "6":{"id":6,"group":"light","label":"ob:j5","path":"/tmp","status":{"Done":{"enqueued_at":"2026-11-29T18:15:27.751977+01:00","start":"2026-11-29T18:15:28.323091+01:00","end":"2026-11-29T18:15:29.535603+01:00","result":"Success"}}},
 "7":{"id":7,"group":"light","label":null,"path":"/tmp","status":"Locked"}
},"groups":{"default":{"status":"Running","parallel_tasks":1},"heavy":{"status":"Running","parallel_tasks":1}}}`

func TestDecode(t *testing.T) {
	st, err := ParseStatus([]byte(statusFixture))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		id    int
		label string
		state proto.JobState
		code  int // -1: nil
	}{
		{2, "ob:j1", proto.StateFailed, 3},
		{3, "ob:j2", proto.StateRunning, -1},
		{4, "ob:j3", proto.StateQueued, -1},
		{5, "ob:j4", proto.StateCancelled, -1},
		{6, "ob:j5", proto.StateSucceeded, 0},
	}
	for _, c := range cases {
		task, ok := st.Find(c.id, c.label)
		if !ok {
			t.Fatalf("task %d not found", c.id)
		}
		ts, err := task.Decode()
		if err != nil {
			t.Fatal(err)
		}
		if ts.State != c.state {
			t.Errorf("task %d: state %s, want %s", c.id, ts.State, c.state)
		}
		if (c.code == -1) != (ts.ExitCode == nil) || (ts.ExitCode != nil && *ts.ExitCode != c.code) {
			t.Errorf("task %d: exit code %v, want %d", c.id, ts.ExitCode, c.code)
		}
	}
	if st.Groups["heavy"].Parallel != 1 {
		t.Error("group parallelism not parsed")
	}
}

func TestFindRejectsReusedID(t *testing.T) {
	st, _ := ParseStatus([]byte(statusFixture))
	if _, ok := st.Find(2, "ob:other"); ok {
		t.Error("a reused pueue id with another label must not match")
	}
	if _, ok := st.Find(7, "ob:j7"); ok {
		t.Error("unlabelled task must not match")
	}
}

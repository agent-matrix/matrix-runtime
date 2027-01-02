package store

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

func workflowDB(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestWorkflowRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, other := workflowDB(t, path), workflowDB(t, path)
	run, err := s.CreateWorkflow("tenant", "trace", "p", "g")
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		r   WorkflowReceipt
		err error
	}
	finished := make(chan outcome, 2)
	start := make(chan struct{})
	for id, db := range map[string]*Store{"a": s, "b": other} {
		go func() {
			<-start
			receipt, err := db.TransitionWorkflow("tenant", run.ID, id, 1, WorkflowChange{Target: "running", EventType: "claimed", Checkpoint: id})
			finished <- outcome{receipt, err}
		}()
	}
	close(start)
	a, b := <-finished, <-finished
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil || !errors.Is(b.err, ErrWorkflowConflict) {
		t.Fatalf("race %v %v", a.err, b.err)
	}
	var n int
	if err := s.queryRow("SELECT COUNT(*) FROM wf_conflicts WHERE workspace_id=?", "tenant").Scan(&n); err != nil || n != 1 {
		t.Fatalf("conflicts %d %v", n, err)
	}
	e := a.r.Event
	duplicate, err := other.TransitionWorkflow("tenant", run.ID, e.ID, 1, e.WorkflowChange)
	if err != nil || !reflect.DeepEqual(a.r, duplicate) {
		t.Fatalf("duplicate %v %v", duplicate, err)
	}
	changed := e.WorkflowChange
	changed.Checkpoint = "changed"
	if _, err = s.TransitionWorkflow("tenant", run.ID, e.ID, 1, changed); !errors.Is(err, ErrWorkflowConflict) {
		t.Fatal(err)
	}
	if _, err = s.TransitionWorkflow("tenant", run.ID, "future", 3, WorkflowChange{Target: "paused", EventType: "pause"}); !errors.Is(err, ErrWorkflowConflict) {
		t.Fatal(err)
	}
	events, err := s.WorkflowEvents("tenant", run.ID, true)
	if err != nil || len(events) != 2 || events[1].Seq != 2 {
		t.Fatalf("outbox %v %v", events, err)
	}
	if err = s.AckWorkflowEvent("tenant", events[0].ID); err != nil {
		t.Fatal(err)
	}
	pending, err := s.WorkflowEvents("tenant", run.ID, true)
	if err != nil || len(pending) != 1 || pending[0].ID != e.ID {
		t.Fatal("outbox ack")
	}
}

func TestWorkflowRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s := workflowDB(t, path)
	run, err := s.CreateWorkflow("tenant", "trace", "p", "g")
	if err != nil {
		t.Fatal(err)
	}
	apply := func(event string, seq int, change WorkflowChange) WorkflowReceipt {
		t.Helper()
		r, err := s.TransitionWorkflow("tenant", run.ID, event, seq, change)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	apply("start", 1, WorkflowChange{Target: "running", EventType: "started"})
	apply("wait", 2, WorkflowChange{Target: "waiting_human", EventType: "approval", Checkpoint: "approval-1"})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = workflowDB(t, path)
	current, err := s.Workflow("tenant", run.ID)
	if err != nil || current.Seq != 3 || current.Status != "waiting_human" || current.Checkpoint != "approval-1" {
		t.Fatalf("recovery %#v %v", current, err)
	}
	accepted := WorkflowChange{Target: "running", EventType: "hive_submitted", Payload: map[string]any{"hive_run_id": "driver1"}, Checkpoint: "driver1"}
	receipt := apply("receipt", 3, accepted)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = workflowDB(t, path)
	if !reflect.DeepEqual(receipt, apply("receipt", 3, accepted)) {
		t.Fatal("receipt lost after restart")
	}
	apply("cancel", 4, WorkflowChange{Target: "cancelled", EventType: "cancelled"})
	if !reflect.DeepEqual(receipt, apply("receipt", 3, accepted)) {
		t.Fatal("stale replay changed receipt")
	}
	if _, err = s.TransitionWorkflow("tenant", run.ID, "late", 5, accepted); !errors.Is(err, ErrWorkflowConflict) {
		t.Fatal("cancelled workflow advanced")
	}
	original, err := s.CreateWorkflow("tenant", "trace", "p", "g")
	if err != nil || original != run {
		t.Fatal("duplicate creation")
	}
	if _, err = s.CreateWorkflow("tenant", "trace", "p", "another"); !errors.Is(err, ErrWorkflowConflict) {
		t.Fatal("changed trace binding")
	}
	current, err = s.Workflow("tenant", run.ID)
	if err != nil || current.Status != "cancelled" || current.Seq != 5 || current.Checkpoint != "driver1" {
		t.Fatalf("terminal state %v %v", current, err)
	}
	events, err := s.WorkflowEvents("tenant", run.ID, false)
	if err != nil || len(events) != 5 {
		t.Fatal("lost events")
	}
	for i, e := range events {
		if e.Seq != i+1 {
			t.Fatal("event gap")
		}
	}
	if events[3].Payload["hive_run_id"] != "driver1" {
		t.Fatal("missing driver ID")
	}
}

func TestWorkflowAtomicRollback(t *testing.T) {
	s := newTestStore(t)
	run, err := s.CreateWorkflow("tenant", "trace", "p", "g")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.exec(`CREATE TRIGGER broken_outbox BEFORE INSERT ON wf_outbox
 BEGIN SELECT RAISE(ABORT,'simulated failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.TransitionWorkflow("tenant", run.ID, "one", 1, WorkflowChange{Target: "running", EventType: "start", Checkpoint: "lost"}); err == nil {
		t.Fatal("ignored outbox failure")
	}
	got, err := s.Workflow("tenant", run.ID)
	if err != nil || got != run {
		t.Fatalf("partial snapshot %v %v", got, err)
	}
	events, err := s.WorkflowEvents("tenant", run.ID, false)
	if err != nil || len(events) != 1 {
		t.Fatal("partial event")
	}
}

func TestWorkflowTenantAndFence(t *testing.T) {
	s := newTestStore(t)
	a, err := s.CreateWorkflow("alpha", "trace", "p", "g")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.CreateWorkflow("beta", "trace", "p", "g")
	if err != nil || a.ID == b.ID {
		t.Fatal("scope collision")
	}
	if _, err = s.Workflow("beta", a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("leaked read")
	}
	if _, err = s.WorkflowEvents("beta", a.ID, true); !errors.Is(err, ErrNotFound) {
		t.Fatal("leaked outbox")
	}
	if _, err = s.CreateWorkflow("", "trace", "p", "g"); !errors.Is(err, ErrWorkflowInvalid) {
		t.Fatal("missing scope")
	}
	if err = s.FenceWorkflows("alpha"); err != nil {
		t.Fatal(err)
	}
	change := WorkflowChange{Target: "running", EventType: "start"}
	if _, err = s.TransitionWorkflow("alpha", a.ID, "event", 1, change); !errors.Is(err, ErrWorkflowPaused) {
		t.Fatal("writer not fenced")
	}
	if _, err = s.TransitionWorkflow("beta", b.ID, "event", 1, change); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Workflow("alpha", a.ID); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowPostgresQualification(t *testing.T) {
	s := &Store{pg: true, schema: "test", tblRe: compileTableRe()}
	for _, name := range []string{"wf_runs", "wf_events", "wf_outbox", "wf_conflicts", "wf_writers"} {
		if s.wf("SELECT * FROM "+name+" WHERE workspace_id=?") != "SELECT * FROM test."+name+" WHERE workspace_id=$1" {
			t.Fatal(name)
		}
	}
}

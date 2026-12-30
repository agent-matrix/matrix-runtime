package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/agent-matrix/matrix-runtime/internal/auth"
	"github.com/agent-matrix/matrix-runtime/internal/workflow"
)

var (
	ErrWorkflowConflict = errors.New("workflow event, sequence or transition conflict")
	ErrWorkflowInvalid  = errors.New("invalid workflow command")
	ErrWorkflowPaused   = errors.New("workflow writes paused")
)

type WorkflowRun struct {
	ID          string `json:"run_id"`
	WorkspaceID string `json:"workspace_id"`
	TraceID     string `json:"trace_id"`
	PlanID      string `json:"plan_id"`
	GraphID     string `json:"graph_id"`
	Status      string `json:"status"`
	Checkpoint  string `json:"checkpoint"`
	Seq         int    `json:"seq"`
}

type WorkflowChange struct {
	Target     string         `json:"target"`
	EventType  string         `json:"event_type"`
	Payload    map[string]any `json:"payload"`
	Checkpoint string         `json:"checkpoint"`
}

type WorkflowEvent struct {
	ID      string `json:"event_id"`
	RunID   string `json:"run_id"`
	Seq     int    `json:"seq"`
	From    string `json:"from_status"`
	Created string `json:"created_at"`
	WorkflowChange
}

type WorkflowReceipt struct {
	Run   WorkflowRun   `json:"run"`
	Event WorkflowEvent `json:"event"`
}

type command struct {
	Workspace, Run, Trace, Plan, Graph, Event string
	Expected                                  int
	Change                                    WorkflowChange
}

func (s *Store) wf(query string) string { return s.rb(s.qualify(query)) }

func (s *Store) CreateWorkflow(workspace, trace, plan, graph string) (WorkflowRun, error) {
	if strings.TrimSpace(trace) == "" || strings.TrimSpace(plan) == "" || strings.TrimSpace(graph) == "" {
		return WorkflowRun{}, ErrWorkflowInvalid
	}
	receipt, err := s.applyWorkflow(command{Workspace: workspace, Trace: trace, Plan: plan, Graph: graph,
		Event: "created:" + trace, Change: WorkflowChange{Target: "queued", EventType: "created"}})
	return receipt.Run, err
}

func (s *Store) TransitionWorkflow(workspace, run, event string, expected int, change WorkflowChange) (WorkflowReceipt, error) {
	if strings.TrimSpace(run) == "" || strings.TrimSpace(event) == "" || strings.HasPrefix(event, "created:") ||
		expected < 1 || strings.TrimSpace(change.EventType) == "" || strings.TrimSpace(change.Target) == "" {
		return WorkflowReceipt{}, ErrWorkflowInvalid
	}
	return s.applyWorkflow(command{Workspace: workspace, Run: run, Event: event, Expected: expected, Change: change})
}

func readRun(row *sql.Row) (WorkflowRun, error) {
	var run WorkflowRun
	var data string
	if err := row.Scan(&data); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return run, ErrNotFound
		}
		return run, err
	}
	err := json.Unmarshal([]byte(data), &run)
	return run, err
}

const readWorkflow = "SELECT snapshot FROM wf_runs WHERE workspace_id=? AND run_id=?"

func (s *Store) Workflow(workspace, id string) (WorkflowRun, error) {
	return readRun(s.queryRow(readWorkflow, workspace, id))
}

// applyWorkflow serializes a tenant's writes before reading. The upsert takes
// a row lock on PostgreSQL and starts a writer transaction on SQLite. Never
// hold this transaction while calling a worker or publishing an event.
func (s *Store) applyWorkflow(c command) (WorkflowReceipt, error) {
	var result WorkflowReceipt
	if strings.TrimSpace(c.Workspace) == "" {
		return result, ErrWorkflowInvalid
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return result, ErrWorkflowInvalid
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(raw))
	tx, err := s.db.Begin()
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	var paused int
	err = tx.QueryRow(s.wf(`INSERT INTO wf_writers(workspace_id) VALUES(?)
  ON CONFLICT(workspace_id) DO UPDATE SET workspace_id=excluded.workspace_id RETURNING paused`), c.Workspace).Scan(&paused)
	if err != nil {
		return result, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	conflict := func() (WorkflowReceipt, error) {
		_, err := tx.Exec(s.wf(`INSERT INTO wf_conflicts(workspace_id,event_id,fingerprint,recorded_at)
   VALUES(?,?,?,?) ON CONFLICT DO NOTHING`), c.Workspace, c.Event, fingerprint, now)
		if err != nil {
			return WorkflowReceipt{}, err
		}
		if err = tx.Commit(); err != nil {
			return WorkflowReceipt{}, err
		}
		return WorkflowReceipt{}, ErrWorkflowConflict
	}

	// Replay the original receipt even after later transitions or a write fence.
	var previous, data string
	err = tx.QueryRow(s.wf("SELECT fingerprint,receipt FROM wf_events WHERE workspace_id=? AND event_id=?"), c.Workspace, c.Event).Scan(&previous, &data)
	if err == nil {
		if previous != fingerprint {
			return conflict()
		}
		if err = decodeReceipt(data, &result); err != nil {
			return WorkflowReceipt{}, err
		}
		return result, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	if paused != 0 {
		return result, ErrWorkflowPaused
	}

	var run WorkflowRun
	if c.Run == "" {
		run = WorkflowRun{ID: auth.NewID("wf_"), WorkspaceID: c.Workspace, TraceID: c.Trace, PlanID: c.Plan, GraphID: c.Graph}
	} else {
		run, err = readRun(tx.QueryRow(s.wf(readWorkflow), c.Workspace, c.Run))
		if err != nil {
			return result, err
		}
		if c.Expected != run.Seq || workflow.ValidateTransition(run.Status, c.Change.Target) != nil {
			return conflict()
		}
	}
	event := WorkflowEvent{ID: c.Event, RunID: run.ID, Seq: run.Seq + 1, From: run.Status, Created: now, WorkflowChange: c.Change}
	run.Seq, run.Status = event.Seq, c.Change.Target
	if c.Change.Checkpoint != "" {
		run.Checkpoint = c.Change.Checkpoint
	}
	result = WorkflowReceipt{Run: run, Event: event}
	snapshot, err := json.Marshal(run)
	if err != nil {
		return WorkflowReceipt{}, err
	}
	receipt, err := json.Marshal(result)
	if err != nil {
		return WorkflowReceipt{}, err
	}
	if _, err = tx.Exec(s.wf(`INSERT INTO wf_runs(workspace_id,run_id,trace_id,snapshot) VALUES(?,?,?,?)
   ON CONFLICT(workspace_id,run_id) DO UPDATE SET snapshot=excluded.snapshot`),
		c.Workspace, run.ID, run.TraceID, string(snapshot)); err != nil {
		return WorkflowReceipt{}, err
	}
	if _, err = tx.Exec(s.wf(`INSERT INTO wf_events(workspace_id,run_id,event_id,seq,fingerprint,receipt)
  VALUES(?,?,?,?,?,?)`), c.Workspace, run.ID, c.Event, run.Seq, fingerprint, string(receipt)); err != nil {
		return WorkflowReceipt{}, err
	}
	if _, err = tx.Exec(s.wf("INSERT INTO wf_outbox(workspace_id,event_id) VALUES(?,?)"), c.Workspace, c.Event); err != nil {
		return WorkflowReceipt{}, err
	}
	if err = tx.Commit(); err != nil {
		return WorkflowReceipt{}, err
	}
	return result, nil
}

// WorkflowEvents returns ordered receipts. A publisher may request only
// outstanding events, then acknowledge by scoped event ID after delivery.
func (s *Store) WorkflowEvents(workspace, id string, pendingOnly bool) ([]WorkflowEvent, error) {
	if _, err := s.Workflow(workspace, id); err != nil {
		return nil, err
	}
	q := "SELECT e.receipt FROM wf_events e "
	if pendingOnly {
		q += "JOIN wf_outbox o ON o.workspace_id=e.workspace_id AND o.event_id=e.event_id "
	}
	rows, err := s.query(q+"WHERE e.workspace_id=? AND e.run_id=? ORDER BY e.seq", workspace, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := []WorkflowEvent{}
	for rows.Next() {
		var raw string
		var receipt WorkflowReceipt
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err = decodeReceipt(raw, &receipt); err != nil {
			return nil, err
		}
		events = append(events, receipt.Event)
	}
	return events, rows.Err()
}

func (s *Store) AckWorkflowEvent(workspace, event string) error {
	_, err := s.exec("DELETE FROM wf_outbox WHERE workspace_id=? AND event_id=?", workspace, event)
	return err
}

func (s *Store) FenceWorkflows(workspace string) error {
	_, err := s.exec(`INSERT INTO wf_writers(workspace_id,paused) VALUES(?,1)
 ON CONFLICT(workspace_id) DO UPDATE SET paused=1`, workspace)
	return err
}

func decodeReceipt(raw string, dest *WorkflowReceipt) error {
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	return d.Decode(dest)
}

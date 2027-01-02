package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/agent-matrix/matrix-runtime/internal/store"
)

type workflowCreateRequest struct {
	TraceID string `json:"trace_id"`
	PlanID  string `json:"plan_id"`
	GraphID string `json:"graph_id"`
}

// Workflows never inherit anonymous local-dev access. The explicitly configured
// operator token owns a separate namespace and cannot read a console tenant.
func (s *Server) workflowScope(w http.ResponseWriter, r *http.Request) (string, bool) {
	if s.store == nil {
		writeError(w, 503, "durable store unavailable")
		return "", false
	}
	if len(r.Header.Values("Authorization")) == 1 && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		if token := bearer(r); token != "" {
			if s.cfg.APIToken != "" && token == s.cfg.APIToken {
				return "operator", true
			}
			if user, err := s.store.UserBySession(token); err == nil && user.WorkspaceID != "" && user.Role == "Owner" {
				return user.WorkspaceID, true
			}
		}
	}
	writeError(w, 401, "workflow credentials required")
	return "", false
}

func decodeWorkflow(w http.ResponseWriter, r *http.Request, dest any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	d.UseNumber()
	if d.Decode(dest) != nil || d.Decode(new(any)) != io.EOF {
		writeError(w, 400, "invalid workflow body")
		return false
	}
	return true
}

func workflowResponse(w http.ResponseWriter, status int, value any, err error) {
	switch {
	case err == nil:
		writeJSON(w, status, value)
	case errors.Is(err, store.ErrNotFound):
		writeError(w, 404, "workflow not found")
	case errors.Is(err, store.ErrWorkflowConflict):
		writeError(w, 409, "workflow conflict")
	case errors.Is(err, store.ErrWorkflowInvalid):
		writeError(w, 422, "invalid workflow command")
	case errors.Is(err, store.ErrWorkflowPaused):
		writeError(w, 503, "workflow writes paused")
	default:
		writeError(w, 500, "workflow store error")
	}
}

func (s *Server) handleCreateWorkflow(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.workflowScope(w, r)
	var req workflowCreateRequest
	if !ok || !decodeWorkflow(w, r, &req) {
		return
	}
	run, err := s.store.CreateWorkflow(tenant, req.TraceID, req.PlanID, req.GraphID)
	workflowResponse(w, 201, run, err)
}

func (s *Server) handleGetWorkflow(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.workflowScope(w, r)
	if !ok {
		return
	}
	run, err := s.store.Workflow(tenant, r.PathValue("run_id"))
	workflowResponse(w, 200, run, err)
}

func (s *Server) handleWorkflowEvents(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.workflowScope(w, r)
	if !ok {
		return
	}
	events, err := s.store.WorkflowEvents(tenant, r.PathValue("run_id"), false)
	workflowResponse(w, 200, map[string]any{"events": events}, err)
}

func (s *Server) handleWorkflowTransition(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.workflowScope(w, r)
	if !ok {
		return
	}
	events := r.Header.Values("X-Matrix-Event-ID")
	sequences := r.Header.Values("X-Matrix-Expected-Seq")
	seq, err := strconv.Atoi(r.Header.Get("X-Matrix-Expected-Seq"))
	if len(events) != 1 || len(sequences) != 1 || err != nil || seq < 1 || len(events[0]) > 160 || strings.TrimSpace(events[0]) == "" {
		writeError(w, 400, "event ID and expected sequence required")
		return
	}
	var req store.WorkflowChange
	if !decodeWorkflow(w, r, &req) {
		return
	}
	receipt, err := s.store.TransitionWorkflow(tenant, r.PathValue("run_id"), events[0], seq, req)
	workflowResponse(w, 200, receipt, err)
}

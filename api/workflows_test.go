package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/agent-matrix/matrix-runtime/internal/auth"
	"github.com/agent-matrix/matrix-runtime/internal/config"
	"github.com/agent-matrix/matrix-runtime/internal/store"
)

func TestWorkflowSessionBoundary(t *testing.T) {
	srv := authServer(t)
	body := `{"trace_id":"tr","plan_id":"plan","graph_id":"graph"}`
	for _, token := range []string{"", "unknown"} {
		rec, _ := do(t, srv, "POST", "/v1/workflows", token, body)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unscoped creation returned %d", rec.Code)
		}
	}
	signup := func(name string) string {
		rec, reply := do(t, srv, "POST", "/v1/auth/signup", "", fmt.Sprintf(`{"name":"%s","email":"%s@fixture.invalid","password":"fixture-password"}`, name, name))
		if rec.Code != 201 {
			t.Fatalf("signup returned %d", rec.Code)
		}
		return reply["token"].(string)
	}
	a, b := signup("first"), signup("second")
	rec, first := do(t, srv, "POST", "/v1/workflows", a, body)
	if rec.Code != 201 || first["seq"] != float64(1) {
		t.Fatalf("creation: %d %#v", rec.Code, first)
	}
	_, again := do(t, srv, "POST", "/v1/workflows", a, body)
	if again["run_id"] != first["run_id"] {
		t.Fatal("creation replay changed ID")
	}
	path := "/v1/workflows/" + first["run_id"].(string)
	for _, suffix := range []string{"", "/events"} {
		rec, _ = do(t, srv, "GET", path+suffix, b, "")
		if rec.Code != 404 {
			t.Fatal("cross-tenant read")
		}
	}
	transition := `{"target":"running","event_type":"hive_submitted","payload":{"hive_run_id":"driver1"},"checkpoint":"check1"}`
	rec, _ = do(t, srv, "POST", path+"/transition", a, transition)
	if rec.Code != 400 {
		t.Fatal("unnegotiated transition")
	}
	send := func(token string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest("POST", path+"/transition", jsonBody(transition))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Matrix-Event-ID", "accepted")
		req.Header.Set("X-Matrix-Expected-Seq", "1")
		srv.Handler().ServeHTTP(rr, req)
		return rr
	}
	if send(b).Code != 404 {
		t.Fatal("cross-tenant write")
	}
	one, two := send(a), send(a)
	if one.Code != 200 || one.Body.String() != two.Body.String() {
		t.Fatalf("replayed transition %s %s", one.Body, two.Body)
	}
	rec, _ = do(t, srv, "GET", path+"/events", a, "")
	var result struct {
		Events []struct {
			Seq     int
			Payload map[string]any
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || len(result.Events) != 2 || result.Events[1].Payload["hive_run_id"] != "driver1" {
		t.Fatalf("events %s", rec.Body)
	}
}

// Run against an explicitly supplied local OS checkout. Each phase opens a
// new database connection and a fresh loopback server on the same ledger.
func TestWorkflowOSReplay(t *testing.T) {
	python := os.Getenv("MATRIX_OS_PYTHON")
	if python == "" {
		t.Skip("set MATRIX_OS_PYTHON and PYTHONPATH to test the OS client")
	}
	dir := t.TempDir()
	cfg := config.Defaults(config.ModeLocalDev)
	cfg.DataDir = dir
	cfg.APIToken = auth.NewID("fixture_")
	for _, phase := range []string{"approval", "receipt", "restart"} {
		t.Run(phase, func(t *testing.T) {
			db, err := store.Open(filepath.Join(dir, "os.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			server := httptest.NewServer(NewServer(cfg, nil, db).Handler())
			defer server.Close()
			cmd := exec.Command(python, "-c", `
import os,sys
from matrix_os.adapters import HttpRuntime

class Sequenced(HttpRuntime):
    def _headers(self):
        headers=super()._headers()
        if self.event:
            headers.update({"X-Matrix-Event-ID":self.event,"X-Matrix-Expected-Seq":str(self.seq)})
        return headers

runtime=Sequenced("runtime",sys.argv[1],token=os.environ["FIXTURE_AUTH"])
runtime.event=None
phase=sys.argv[2]
first=runtime.create_workflow(trace_id="trace",plan_id="p1",graph_id="g1")
run=first["run_id"]
assert first["seq"]==1 and run.startswith("wf_")
path="/v1/workflows/"+run
if phase=="approval":
    runtime.event,runtime.seq="start",1
    runtime.transition(run,"running",event_type="started")
    runtime.event,runtime.seq="approve",2
    runtime.transition(run,"waiting_human",event_type="approval",checkpoint="pending")
else:
    state=runtime.get(path)
    if phase=="receipt":
        assert state["status"]=="waiting_human" and state["checkpoint"]=="pending"
    else:
        assert state["seq"]==4 and state["checkpoint"]=="accepted"
    runtime.event,runtime.seq="job",3
    receipt=runtime.transition(run,"running",event_type="hive_submitted",
                               payload={"hive_run_id":"driver1"},checkpoint="accepted")
    assert receipt["run"]["seq"]==4 and receipt["event"]["payload"]["hive_run_id"]=="driver1"
    events=runtime.get(path+"/events")["events"]
    assert [event["seq"] for event in events]==[1,2,3,4]
    assert sum(e["event_type"]=="hive_submitted" for e in events)==1
`, server.URL, phase)
			cmd.Env = append(os.Environ(), "FIXTURE_AUTH="+cfg.APIToken, "NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("OS adapter: %v %s", err, out)
			}
		})
	}
}

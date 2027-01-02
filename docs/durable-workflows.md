# Sequenced workflow receipts

This implementation reconciles the execution states and API in [Runtime #4 at f862fde](https://github.com/agent-matrix/matrix-runtime/pull/4) with the current development branch. Use one transition route for pause, resume, cancellation and rollback. The original proposal and this implementation overlap. Review them together before merging either.

Matrix OS chooses each target. Runtime only validates the local transition and records the result. It never schedules a Hive job, issues permission or spends a reservation.

## Protocol

- Use an authenticated workspace owner session. An explicitly configured operator bearer token has a separate single-tenant namespace. Neither local-dev mode nor an invalid session grants access. The store is required. The request body cannot choose the workspace.
- Send `POST /v1/workflows` with `trace_id`, `plan_id` and `graph_id`. Keep one trace per logical workflow. A matching replay returns the original queued snapshot at sequence 1. A changed plan or graph under that trace conflicts. Persist the returned `wf_` ID separately from the OS run and driver IDs.
- Read `GET /v1/workflows/{run_id}` for the latest checkpoint. Read `GET /v1/workflows/{run_id}/events` for the ordered history. A checkpoint is a reference. Keep private artifacts and credentials out of payloads.
- Send `POST /v1/workflows/{run_id}/transition` with the existing OS fields `target`, `event_type`, `payload` and `checkpoint`. Supply `X-Matrix-Event-ID` unique within the workspace and `X-Matrix-Expected-Seq` equal to the current sequence. The prefix `created:` is reserved for creation. Missing headers fail. The unextended OS client can create and read workflows. Inject both headers on transitions as in `TestWorkflowOSReplay`.
- On a lost response, replay exactly the same event, sequence and body. A successful replay returns the original receipt without changing the latest snapshot. On HTTP 409, read the current state and reconcile. Never reissue a worker effect to recover a missing receipt.

## Persistence and rollback

The writer row serializes each workspace. The snapshot, event and pending outbox entry commit together. Conflicts record a request fingerprint. A dispatcher can read `WorkflowEvents(workspace, runID, true)` and call `AckWorkflowEvent` only after downstream acknowledgement. Consumers must deduplicate by workspace and event ID. The event history survives outbox acknowledgement.

Use `FenceWorkflows(workspace)` before removing a writer. Preserve the additive tables and recover pending deliveries using read access. Existing receipts remain readable after fencing. A cancelled workflow cannot advance.

## Reproduction

Run `go test -race ./internal/store ./api ./internal/workflow`. With [Matrix OS #15](https://github.com/agent-matrix/matrix-os/pull/15) at `02880eb2e4d20caffa37be8c1275608104854a6e`, set `MATRIX_OS_PYTHON` to its Python executable and `PYTHONPATH` to its checkout root. Run `go test -count=1 -v ./api -run TestWorkflowOSReplay`. The test uses three fresh loopback servers, the same private SQLite file and a synthetic driver ID. No worker runs. PostgreSQL execution and external outbox delivery require independent integration checks.

# AGENTS.md

## Cursor Cloud specific instructions

Hermes Scheduler is a single Go service (Go 1.22, CGO) — Web UI, REST API, cron scheduler, executor, and an embedded SQLite DB all live in one binary at `cmd/server`. There is no separate frontend, database, or queue process. Standard build/run details are in `README.md` and `Dockerfile`.

### Stack

- Go 1.22 (`go.mod`), built with CGO because of the `mattn/go-sqlite3` driver.
- `gorilla/mux` for HTTP routing, `robfig/cron/v3` for scheduling, `gorilla/securecookie` for session cookies.

### Layout

- `cmd/server/` — main entry point; wires config, DB, scheduler, runners, and the web + API handlers.
- `internal/api/` — REST API handlers (`/api/*`, HTTP Basic Auth).
- `internal/auth/` — session + Basic Auth middleware and login rate limiting.
- `internal/backup/` — restic backups: destination validation and AES-256-GCM secret sealing (`HERMES_BACKUP_KEY`), repo test/init, scheduled backup plans (sources, excludes/presets, pre-steps, window, bandwidth, retention), run history, run-log retention, Fleet peer destinations, and the store, scheduled check and prune for repositories received from Fleet peers.
- `internal/config/` — configuration loading from environment variables.
- `internal/database/` — SQLite persistence layer.
- `internal/executor/` — job execution engine.
- `internal/fleet/` — multi-node peer registry and heartbeat.
- `internal/models/` — data models.
- `internal/monitor/` — health checks and alerts on state change (failed and partial backup runs).
- `internal/notifier/` — Discord / SMTP notifications.
- `internal/runners/` — pluggable runner interface plus the Shell and Docker implementations.
- `internal/scheduler/` — cron scheduler.
- `internal/testutil/` — shared test helpers (excluded from the coverage gate).
- `internal/web/` — Web UI handlers and templates.
- `scripts/` — `check-coverage.sh` (the CI coverage gate) and `docker-cleanup.sh`.
- `docs/` — fleet, Discord, email, backups, monitoring, and branch-protection guides.

### Building / running the service (dev)

- Build/run require `CGO_ENABLED=1` because of the `mattn/go-sqlite3` driver. `gcc`, `sqlite`, and Go are already available on the VM.
- All runtime data lives under one base dir, default `/data` (jobs.db, `logs/`, and predefined-job scripts). Override with `HERMES_DATA_DIR` (must be an absolute path without spaces or special characters). Before running against the default, ensure `/data/logs` exists and is writable, e.g. `sudo mkdir -p /data/logs && sudo chown -R "$(id -u):$(id -g)" /data`. This directory lives outside the repo and does not persist to fresh VMs, so recreate it each session — or point `HERMES_DATA_DIR` at a temp dir to avoid touching `/data` entirely.
- Run in dev with: `CGO_ENABLED=1 HERMES_SESSION_SECRET=<32+ bytes> go run ./cmd/server`. It listens on port `4376` (override with `HERMES_PORT`). `HERMES_SESSION_SECRET` is required (min 32 bytes) — the server refuses to start without it.
- Auth is HTTP Basic Auth for the REST API; default credentials are `admin` / `admin` (override with `HERMES_USERNAME` / `HERMES_PASSWORD`). The Web UI uses a session cookie via the login page.
- The Docker runner (`docker` CLI + `/var/run/docker.sock`), Discord, SMTP notifications, and backup destinations are all optional and not needed to exercise the core product; the Shell runner works with no extra setup.
- Backups are enabled with `HERMES_BACKUP_KEY` (min 32 bytes, e.g. `openssl rand -base64 48`) plus the `restic` binary on PATH; unset key = create/update/test/init rejected (the API can still list/view/delete; the Web UI hides add/edit/test but keeps Delete). `HERMES_LOG_RETENTION_DAYS` (default `0` = keep forever) sweeps old `job_<id>_<timestamp>.log` files at boot and every 24h (negative/non-numeric values fail `config.Load`). `HERMES_BACKUP_RUN_RETENTION_DAYS` (default `90`, `0` = keep forever) sweeps old backup run records and their `backup-<planID>-<runID>.log` files at boot and every 24h. See `docs/backups.md`.

### Lint / test

- Lint with golangci-lint v1.61 (the version pinned in CI, `.golangci.yml` enables govet, staticcheck, unused, ineffassign, bodyclose, misspell). On newer Go (seen with 1.24 and 1.27) the v1.61 binary reports false `undefined: cron` typecheck errors, so run it pinned to Go 1.22:
  `GOTOOLCHAIN=go1.22.12 golangci-lint run ./...`
- Run the full test suite with the coverage gate (80%):
  `CGO_ENABLED=1 HERMES_SESSION_SECRET=test-secret-at-least-32-bytes-long ./scripts/check-coverage.sh`
  `HERMES_SESSION_SECRET` must be at least 32 bytes — the same check `config.Load` applies when the server starts. The gate excludes `cmd/server` and `internal/testutil`.
- Restic integration tests (`internal/backup/restic_integration_test.go`) run against a real restic from `HERMES_TEST_RESTIC_BIN` or PATH and skip without one; use the version pinned in the `Dockerfile`.
- Receive-server integration tests (`internal/backup/restserver_integration_test.go`) also need a real rest-server from `HERMES_TEST_RESTSERVER_BIN` or PATH and skip without one.
- `go vet ./...` and `go build ./...` are quick sanity checks.

### Rules

- Keep total coverage at or above the 80% gate enforced by `scripts/check-coverage.sh`; add or update tests with every code change.
- Tests must be deterministic: use `t.TempDir()` / `HERMES_DATA_DIR` for any filesystem work, never write to `/data`, and use `httptest` instead of real network calls.

### Quick end-to-end smoke test

With the server running, create + run a shell job and read its logs via the REST API (Basic Auth):

```
curl -u admin:admin -X POST localhost:4376/api/jobs -H 'Content-Type: application/json' \
  -d '{"name":"smoke","cron_expr":"0 0 0 * * *","runner_type":"shell","command":"echo hi"}'
curl -u admin:admin -X POST localhost:4376/api/jobs/1/run
curl -u admin:admin localhost:4376/api/jobs/1/executions
curl -u admin:admin localhost:4376/api/executions/1/logs
```

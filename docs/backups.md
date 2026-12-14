# Backup Guide

Hermes can store the configuration of [restic](https://restic.net) backup repositories ("destinations"), test that they are reachable, and initialise them. Backups are **optional**: without a backup key the rest of Hermes works exactly as before.

> **Not available yet:** Hermes does not schedule or run backups itself, and there is no restore or repository-browsing feature yet. It manages destination configuration and connectivity only — the actual backup runs are up to you (for example a restic command in a scheduled shell job, or restic run elsewhere against the same repository).

## Requirements

1. **restic 0.17.1 or newer** installed and on `PATH` where Hermes runs. Hermes executes the `restic` binary itself (`restic init`, `restic cat config`); for Docker deployments restic must be available inside the Hermes container.
2. **`HERMES_BACKUP_KEY`** set to a secret of at least 32 bytes. Without it, backups are disabled: destinations can still be listed, viewed and deleted, but creating, updating, testing and initialising are rejected (the Web UI shows an explanatory card; the API returns `503`).

## The backup key

Generate a key with:

```bash
openssl rand -base64 48
```

and set it as `HERMES_BACKUP_KEY` (for Docker Compose: `HERMES_BACKUP_KEY=...` in the `environment` section).

- Destination passwords and S3 keys are sealed with AES-256-GCM using a key derived from `HERMES_BACKUP_KEY` before they touch the database. Plaintext secrets are never stored, never returned by the API and never prefilled in the UI.
- **Losing the key means re-entering every destination secret.** The sealed values cannot be opened without it, and changing the key has the same effect. Never derive it from `HERMES_SESSION_SECRET`.
- Destination records live in `jobs.db`. Keep a copy of each repository password **outside Hermes** (for example in a password manager) so you can re-enter the secrets if the key or the database is ever lost.

## Destinations

| Field | Required | Notes |
|-------|----------|-------|
| `name` | yes | Unique; duplicates are rejected (`409`). |
| `type` | yes | `local` or `s3`. |
| `location` | yes | Local: absolute, clean path. S3: must start with `s3:`. |
| `password` | yes | The restic repository password. Sealed at rest. |
| `access_key`, `secret_key` | s3 only | Both required for S3 destinations; silently dropped for local ones. |
| `region` | no | Passed to restic as `AWS_DEFAULT_REGION`. Not a secret. |

**Local destinations.** The location is a directory on the machine running Hermes. In Docker it must be a path mounted into the Hermes container (a volume, or a NAS/network mount passed through as a volume), for example `/mnt/backups/hermes-repo`.

**S3 destinations.** The location is an S3 URL, for example:

```
s3:https://s3.<region>.amazonaws.com/<bucket>/<prefix>
```

S3-compatible backends (MinIO, Wasabi, Backblaze B2, ...) work the same way with their own endpoint URL. Access key and secret key are required; region is optional.

**Secrets at rest and in transit to restic.** Secrets are handed to the restic child process through environment variables only (`RESTIC_PASSWORD`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_DEFAULT_REGION`, `RESTIC_REPOSITORY`) — never through the command line. The child environment is an allowlist, so Hermes' own secrets are not inherited, and error messages and test results are scrubbed of secret values.

**Updating.** On update, leaving a secret field empty keeps the stored value; the API and UI never reveal stored secrets (they expose `has_password`, `has_access_key`, `has_secret_key` flags only). Changing type, location, region or any secret clears the stored test result, so a changed destination never shows a stale "ok".

## Test and Init

- **Test** runs `restic cat config` against the repository and records the outcome: `ok`, `not_initialised`, `wrong_password` or `unreachable` (anything else, including a timeout). Calls without a caller deadline are bounded by a 60-second default timeout.
- **Init** runs `restic init`. It fails if the repository already exists (the restic error is shown, scrubbed).
- **Delete** removes the destination configuration only; repository data is never touched.

## REST API

All endpoints are under `/api` and require HTTP Basic Auth:

| Method | Endpoint | Description |
|--------|----------|-------------|
| GET | `/api/backups/destinations` | List all destinations (ordered by name). |
| POST | `/api/backups/destinations` | Create a destination (`201`). |
| GET | `/api/backups/destinations/{id}` | Get one destination. |
| PUT | `/api/backups/destinations/{id}` | Update; empty secret fields keep stored values. |
| DELETE | `/api/backups/destinations/{id}` | Delete configuration only (`204`). |
| POST | `/api/backups/destinations/{id}/test` | Test repository connectivity. |
| POST | `/api/backups/destinations/{id}/init` | Initialise the repository. |

Status codes: `400` validation error, `404` unknown destination, `409` duplicate name, `503` backups disabled (no `HERMES_BACKUP_KEY`). Request bodies are limited to 16 KiB and unknown JSON fields are rejected.

Create a local destination:

```bash
curl -u admin:YOUR_PASSWORD -X POST http://localhost:4376/api/backups/destinations \
  -H 'Content-Type: application/json' \
  -d '{
    "name": "nas-backups",
    "type": "local",
    "location": "/mnt/backups/hermes-repo",
    "password": "REPOSITORY_PASSWORD"
  }'
```

Create an S3 destination:

```bash
curl -u admin:YOUR_PASSWORD -X POST http://localhost:4376/api/backups/destinations \
  -H 'Content-Type: application/json' \
  -d '{
    "name": "cloud-backups",
    "type": "s3",
    "location": "s3:https://s3.<region>.amazonaws.com/<bucket>/hermes",
    "password": "REPOSITORY_PASSWORD",
    "access_key": "ACCESS_KEY",
    "secret_key": "SECRET_KEY",
    "region": "<region>"
  }'
```

The JSON responses never contain secrets; they include `last_test_at`, `last_test_ok`, `last_test_message` and the `has_*` flags.

## Web UI

Open **Backups** in the navigation (`/backups`) to list destinations with their last-test badge, create and edit destinations, and run test/init/delete from the list. Without `HERMES_BACKUP_KEY` the page explains how to enable backups.

## Execution log retention

Related housekeeping setting: `HERMES_LOG_RETENTION_DAYS` (default `0` = keep forever) deletes execution log files older than the configured number of days. The sweep runs at startup and every 24 hours, removes only `job_<id>_<timestamp>.log` files directly in the logs directory, and never deletes the log of an execution that is still running. Execution records themselves are kept; the log view reports a missing log file gracefully.
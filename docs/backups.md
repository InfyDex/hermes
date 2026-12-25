# Backup Guide

Hermes stores the configuration of [restic](https://restic.net) backup repositories ("destinations"), tests that they are reachable and initialises them, and schedules backup **plans** that copy files into a destination on a cron schedule — with run history, snapshot retention and log retention. Backups are **optional**: without a backup key the rest of Hermes works exactly as before.

> Note that scheduled jobs do **not** receive Hermes' secrets — see [Secrets and scheduled jobs](#secrets-and-scheduled-jobs).

## Requirements

1. **restic** available where Hermes runs. The official Docker image bundles restic 0.20.0; for other deployments install restic 0.17.1 or newer on `PATH`. Hermes executes the `restic` binary itself (`restic init`, `restic cat config`).
2. **`HERMES_BACKUP_KEY`** set to a secret of at least 32 bytes. Without it, backups are disabled: creating, updating, testing and initialising are rejected (the API returns `503`). Destinations can still be listed, viewed and deleted **via the REST API**; the Web UI shows an explanatory card and hides the add, edit, test and init actions, keeping only the Delete button.

## The backup key

Generate a key with:

```bash
openssl rand -base64 48
```

and set it as `HERMES_BACKUP_KEY` (for Docker Compose: `HERMES_BACKUP_KEY=...` in the `environment` section).

- Destination passwords and S3 keys are sealed with AES-256-GCM using a key derived from `HERMES_BACKUP_KEY` before they touch the database. Plaintext secrets are never stored, never returned by the API and never prefilled in the UI.
- **Losing the key means re-entering every destination secret.** The sealed values cannot be opened without it, and changing the key has the same effect. Never derive it from `HERMES_SESSION_SECRET`.
- Destination records live in `jobs.db`. Keep a copy of each repository password **outside Hermes** (for example in a password manager) so you can re-enter the secrets if the key or the database is ever lost.

## Secrets and scheduled jobs

Hermes strips its own secrets from the environment of every job it runs: `HERMES_SESSION_SECRET`, `HERMES_BACKUP_KEY`, `HERMES_PASSWORD`, `HERMES_SMTP_PASS` and `HERMES_DISCORD_WEBHOOK_URL` never reach a job process — not through inheritance and not through the job's own `env_vars` (the job's variables are merged in first, then the secrets are dropped from the combined environment). A scheduled shell job that runs restic therefore cannot pick up the backup key or repository passwords from its environment; the job script must provide the repository credentials itself (for example by reading a file readable by the Hermes server user (any job can read it)).

Jobs run as the same user as the Hermes server, so in principle a job could read the server process' environment through `/proc/<server pid>/environ`. **Only trusted people should be able to create and edit jobs.**

## Destinations

| Field | Required | Notes |
|-------|----------|-------|
| `name` | yes | Unique; duplicates are rejected on create and on rename (`409`). |
| `type` | yes | `local`, `s3` or `fleet`. |
| `location` | local, s3 | Local: absolute, clean path. S3: must start with `s3:`. Fleet: set by the peer, input ignored. |
| `peer_id` | fleet only | ID of the paired Fleet peer. |
| `share_password` | no | Fleet only, default `false`; see below. |
| `prune` | no | Default `true`; a `PUT` that omits it keeps the current value. `false` makes retention only mark snapshots as forgotten (`restic forget` without `--prune`), for repositories Hermes must not delete from. Always `false` for Fleet destinations, where `true` is rejected (`400`). |
| `password` | yes | The restic repository password. Sealed at rest. |
| `access_key`, `secret_key` | s3 only | Both required for S3 destinations; silently dropped for local ones. |
| `region` | no | Passed to restic as `AWS_DEFAULT_REGION`. Not a secret. |

**Local destinations.** The location is a directory on the machine running Hermes. In Docker it must be a path mounted into the Hermes container (a volume, or a NAS/network mount passed through as a volume), for example `/mnt/backups/hermes-repo`.

**S3 destinations.** The location is an S3 URL, for example:

```
s3:https://s3.<region>.amazonaws.com/<bucket>/<prefix>
```

S3-compatible backends (MinIO, Wasabi, Backblaze B2, ...) work the same way with their own endpoint URL. Access key and secret key are required; region is optional.

**Fleet destinations.** Back up to a paired Fleet peer that has [receiving enabled](#receiving-backups-from-peers). On create, Hermes asks the peer for this node's repository and stores its URL (`rest:...`) and its rest-server user and password, sealed. Then use **Init** as usual. If the peer cannot be reached or refuses, nothing is saved (API: `502`).

- One destination per peer: the peer holds one repository per node.
- The peer is asked again when the peer or `share_password` changes, or a password is submitted. Re-enter the password to fetch new credentials, for example after the pairing was [secured or re-secured](fleet-setup.md#after-securing), or the peer removed and re-added this node. Other edits work while the peer is offline.
- `share_password` sends the repository password to the peer so it can prune and check the repository. **The peer can then read your backups.** Turning it off, changing the peer or type, or deleting the destination asks the peer to forget it. If the peer is unreachable during a delete or a change of peer or type, only a warning is logged and the peer keeps the password.
- The repository is append-only, so plans skip `forget` and `prune`: their retention settings have no effect here.
- A peer over its quota refuses new backups, including the lock file restic normally writes to read. Hermes therefore runs Test, snapshot listing, browsing, download, restore and restore tests with `--no-lock`. Do the same when using restic by hand: `restic --no-lock snapshots`.
- A backup refused for lack of room fails with, for example, `receiver quota exceeded (used 9.5 GiB of 10.0 GiB)`, in the run history, the run log and the alert. The figures come from the peer's [receive status](#receive-status); if it cannot be asked, or has no quota set, the message is just `receiver quota exceeded`. A `507 Insufficient Storage` from any other destination type is reported as restic gives it. The usage can be below the quota, because the upload that would have crossed it was refused.

**Secrets at rest and in transit to restic.** Secrets are handed to the restic child process through environment variables only (`RESTIC_PASSWORD`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_DEFAULT_REGION`, `RESTIC_REPOSITORY`; `RESTIC_REST_USERNAME`, `RESTIC_REST_PASSWORD` for fleet) — never through the command line. The child environment is an allowlist, so Hermes' own secrets are not inherited, and error messages and test results are scrubbed of secret values.

**Updating.** On update, leaving a secret field empty keeps the stored value; the API and UI never reveal stored secrets (they expose `has_password`, `has_access_key`, `has_secret_key` flags only). Changing type, location, region or any secret clears the stored test result, so a changed destination never shows a stale "ok".

## Test and Init

- **Test** runs `restic cat config` against the repository and records the outcome: `ok`, `not_initialised`, `wrong_password` or `unreachable` (anything else, including a timeout). Calls without a caller deadline give up after 15 seconds (**Init**, snapshot listing and browsing keep 60 seconds). A failed test reports one line, such as `connection refused: backup.example:8000`, `no response within 15s: backup.example:8000` or `wrong password or no key found`; restic's full output, with secrets and URL credentials redacted, goes to the server log.
- **Init** runs `restic init`. It fails if the repository already exists (the restic error is shown, scrubbed).
- **Delete** removes the destination configuration only; repository data is never touched.

## Backup plans

A plan is a scheduled backup: which paths (sources) to copy to which destination, on which schedule, with an optional daily time window, bandwidth limit, snapshot retention and database pre-steps. Plans are managed through the REST API; creating, updating or deleting a plan re-registers its schedule without a restart.

### Fields

| Field | Required | Notes |
|-------|----------|-------|
| `name` | yes | Unique; duplicates are rejected (`409`). |
| `destination_id` | yes | Must reference an existing destination (`400` otherwise). |
| `sources` | yes | One or more absolute paths. Cleaned and de-duplicated on save; a source nested inside another is accepted with a warning. |
| `excludes` | no | Custom restic exclude patterns, passed to restic verbatim. |
| `exclude_presets` | no | Names of built-in presets (below); each expands to restic exclude patterns. |
| `pre_steps` | no | Database dumps that run before the backup (below). |
| `cron_expr` | yes | Six-field cron expression, seconds first: `0 30 2 * * *` = daily at 02:30:00. |
| `enabled` | no | Defaults to `true` on create; `false` unschedules the plan. A `PUT` that omits it keeps the current value. |
| `bandwidth_up_kbps`, `bandwidth_down_kbps` | no | Passed to restic as `--limit-rate`; `0` = unlimited. |
| `window_start`, `window_end` | no | `"HH:MM"` daily window; both bounds or neither, both inclusive. A window whose end is earlier than its start crosses midnight (`22:00`–`06:00` covers 22:00 through 06:00 the next morning). |
| `restore_test` | no | `true` runs a [monthly restore test](#monthly-restore-test). |
| `retention` | no | `keep_last`, `keep_daily`, `keep_weekly`, `keep_monthly`, `keep_yearly`; applied with `restic forget` after a successful run. |

**Sources and mounting.** Source paths are read from the machine running Hermes. In Docker they must be paths mounted into the Hermes container — a Docker volume, a bind mount, or a NAS/network mount passed through as a volume. A source that is not visible inside the container cannot be backed up.

**Daily window.** A scheduled run outside the window is not executed; a `skipped` run is recorded with the reason instead. Manual runs (the run-now endpoint) ignore the window.

**Retention.** After a successful backup Hermes runs `restic forget` with the plan's keep counts. Space is only reclaimed when the destination has its `prune` flag set (`restic forget --prune`); with `prune` off, forget only drops snapshots from the index. A failed forget step does not fail the run — it is recorded as a warning on the run.

Every backup is tagged `hermes-plan-<plan id>-<plan creation time>`, and retention only looks at the plan's own tag (`--tag … --group-by tags`), so plans sharing a repository do not affect each other. Paths and host names do not matter, so snapshots from versions that used a new staging path per run, or the container id as host name, stay under retention.

**Snapshots without a plan tag** (made by earlier versions of Hermes or by hand) are never forgotten, by the sender or by a Fleet receiver: their plan cannot be told for certain. They do not count towards the keep counts and keep using space. The same applies to the snapshots of a deleted plan. To remove them, list them with `restic snapshots` and pass the IDs you no longer need to `restic forget <id> … --prune`.

**Unreadable files.** If some source files cannot be read, restic saves a snapshot without them and exits 3. The run is then `ok` with a warning naming the problem, and retention is applied as usual — so check warnings, or older complete snapshots may be rotated out in favour of incomplete ones. If restic exits 3 without reporting a snapshot, the run is `failed`.

### Exclude presets

`GET /api/backups/presets` lists the built-in presets and the patterns each expands to:

| Preset | Skips |
|--------|-------|
| `.git-objects` | `.git/objects` directories |
| `caches` | `.cache` / `Cache` directories |
| `docker-overlay` | `/var/lib/docker/overlay*` |
| `logs` | `*.log` files and `logs/` directories |
| `lost+found` | `lost+found` |
| `node_modules` | `node_modules` |
| `thumbnails` | `.thumbnails` / `Thumbnails` directories |
| `tmp` | `/tmp/*`, `/var/tmp/*` |

The `tmp` preset covers only the top-level `/tmp` and `/var/tmp`. Other directories named `tmp` (such as `/srv/app/tmp`) are backed up; earlier versions skipped them. To keep skipping them, add the custom exclude `*/tmp/*`.

Neither presets nor custom excludes apply to the pre-step dumps: Hermes re-includes the plan's staging directory, wherever it is.

### Pre-steps

Pre-steps dump databases before the backup, so live database files are captured in a consistent state. Each dump is written into the plan's staging directory, which is added to the plan's sources automatically. The directory is the same for every run and snapshots always carry the host name `hermes`, so restic uses the previous snapshot as parent and reports unchanged files as unchanged, also after the container is recreated. The dumps themselves are written anew and show as changed; unchanged content is not stored again. The first run after upgrading has no parent and reports all files as new.

| Type | Runs | Needs |
|------|------|-------|
| `pg_dumpall` | `docker exec <container> pg_dumpall` | `container` |
| `mysql` | `docker exec <container> mysqldump --all-databases` | `container` |
| `mongodump` | `docker exec <container> mongodump --archive` | `container` |
| `custom` | the `command` via `sh -c` | `command`; `container` optional — empty runs it directly on the host |

`output_file` is a plain file name inside the staging directory and must be unique across the plan's steps; `user` optionally sets the container user (`docker exec -u`).

> **Security:** the dump types run `docker exec`, which requires `/var/run/docker.sock` mounted into the Hermes container. Mounting the Docker socket gives Hermes root-equivalent control of the host, so only do this where the Hermes administrators are trusted, and give backup-plan editing rights only to trusted people. The `custom` pre-step type executes an arbitrary command — treat plan editing the same way you treat job editing.

### Run history and logs

Every plan execution writes a run record (`running` → `ok`, `failed` or `skipped`) and a log file `backup-<planID>-<runID>.log` in the logs directory. A plan never runs twice at the same time: a second run of a plan that is already running is refused and logged. On startup, runs a crashed process left marked `running` are marked `failed`. `GET /api/backups/runs/{id}` returns the run record plus the last 64 KiB of its log (`log_truncated` says whether more exists); a skipped run has no log file.

A run has no time limit: a first backup of a large source may take days. Pre-steps, `restic backup` and retention run until they finish, so a hung pre-step command keeps its plan busy until Hermes restarts. Progress (phase, step, counters) is saved to the run record about every 30 seconds and on each phase change. A run cut off by a restart is marked failed at startup.

The one exception is the check made before anything else: `restic cat --no-lock config` must get an answer from the destination within 2 minutes, otherwise the run fails with `destination unreachable` and no pre-step runs. It limits only that check. A repository that answers with an error (for example, locked or wrong password) is not treated as unreachable; the backup reports it as usual.

While restic retries a failing backend request, its retry messages are written to the run log, at most one every 30 seconds (the rest are counted), with secrets redacted.

### Live progress

While a run is `running`, `GET /api/backups/runs/{id}` and `GET /api/backups/plans/{id}/runs` include a `progress` object. `GET /api/backups/running` returns all running runs as a list of `run_id`, `plan_id`, `plan_name`, `started_at` and `progress` (`[]` when nothing is running). Finished runs have no `progress`, and it can be briefly absent just after a run starts.

```json
{
  "run_id": 12, "plan_id": 1,
  "phase": "backup", "step": "",
  "percent": 42.5,
  "bytes_done": 425000000, "bytes_total": 1000000000,
  "files_done": 120, "files_total": 300,
  "speed_bytes_per_sec": 5200000,
  "eta_seconds": 110,
  "current_files": ["/srv/data/big.iso"],
  "started_at": "2026-01-15T02:00:00Z",
  "updated_at": "2026-01-15T02:01:20Z"
}
```

- `phase` is `pre-steps`, `backup` or `retention`; `step` is a label such as `dumping postgres`, and may be empty.
- `percent` (0-100) can go down early in a run, while restic is still scanning the sources.
- `speed_bytes_per_sec` is `0` and `eta_seconds` is `null` when unknown.
- If there is no live state for a run, the last saved snapshot is returned; it has an empty `current_files` and may be about 30 seconds old.

### Staging and cache directories

- `HERMES_BACKUP_STAGING_DIR` — base directory for the per-plan staging directories (`plan-<id>`, mode 0700) that hold pre-step dumps (default: a `backup-staging` subdirectory of the data directory). A plan's staging directory is emptied before a run and removed after it whatever the outcome; leftovers from a crash are swept at startup.
- `HERMES_BACKUP_CACHE_DIR` — where restic keeps its on-disk cache (default: a `backup-cache` subdirectory of the data directory), so a run does not depend on `HOME` or `XDG_CACHE_HOME` being set in the server's environment.

Both must be absolute paths.

## REST API

All endpoints are under `/api` and require HTTP Basic Auth:

| Method | Endpoint | Description |
|--------|----------|-------------|
| GET | `/api/backups/destinations` | List all destinations (ordered by name). |
| POST | `/api/backups/destinations` | Create a destination (`201`). |
| GET | `/api/backups/destinations/{id}` | Get one destination. |
| PUT | `/api/backups/destinations/{id}` | Update; empty secret fields keep stored values; `409` when the new name is taken. |
| DELETE | `/api/backups/destinations/{id}` | Delete configuration only (`204`). |
| POST | `/api/backups/destinations/{id}/test` | Test repository connectivity. |
| POST | `/api/backups/destinations/{id}/init` | Initialise the repository. |
| GET | `/api/backups/plans` | List all plans. |
| POST | `/api/backups/plans` | Create a plan (`201`). |
| GET | `/api/backups/presets` | List the built-in exclude presets. |
| GET | `/api/backups/plans/{id}` | Get one plan. |
| PUT | `/api/backups/plans/{id}` | Update; re-registers the schedule. |
| DELETE | `/api/backups/plans/{id}` | Delete plan and schedule (`204`). |
| POST | `/api/backups/plans/{id}/run` | Run now in the background (`202`); ignores the daily window. |
| GET | `/api/backups/plans/{id}/runs` | The plan's run history (`?limit=`, default 50, max 200). |
| GET | `/api/backups/runs/{id}` | One run with the last 64 KiB of its log. |
| GET | `/api/backups/running` | All running runs with [live progress](#live-progress). |
| GET | `/api/backups/plans/{id}/restore-test` | The plan's latest restore test. |
| POST | `/api/backups/plans/{id}/restore-test` | [Run a restore test](#monthly-restore-test) now (`202`, background). |
| GET | `/api/backups/destinations/{id}/snapshots` | List snapshots (`?tag=`, `?host=`). |
| GET | `/api/backups/destinations/{id}/snapshots/{snap}/files` | List one directory (`?dir=`, default `/`). |
| POST | `/api/backups/destinations/{id}/snapshots/{snap}/restore` | [Restore](#restoring) below the restore root. |
| GET | `/api/backups/destinations/{id}/snapshots/{snap}/download` | Download `?path=`. |

Status codes: `400` validation error (including a plan whose `destination_id` does not exist), `404` unknown destination, plan or run, `409` duplicate name (destinations and plans, on create or rename), `503` backups disabled (no `HERMES_BACKUP_KEY`). Request bodies are limited to 16 KiB and unknown JSON fields are rejected.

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

Create a nightly backup plan:

```bash
curl -u admin:YOUR_PASSWORD -X POST http://localhost:4376/api/backups/plans \
  -H 'Content-Type: application/json' \
  -d '{
    "name": "nightly-home",
    "destination_id": 1,
    "sources": ["/srv/data"],
    "exclude_presets": ["caches", "tmp"],
    "cron_expr": "0 0 3 * * *",
    "window_start": "01:00",
    "window_end": "05:00",
    "retention": {"keep_daily": 7, "keep_weekly": 4}
  }'
```

## Web UI

Open **Backups** in the navigation (`/backups`) to list destinations with their last-test badge, create and edit destinations, and run test/init/delete from the list. The **Prune old data after retention** checkbox is the `prune` field of [Destinations](#destinations): on by default, and unavailable for fleet destinations. Without `HERMES_BACKUP_KEY` the page explains how to enable backups and keeps only the Delete button working (add, edit, test and init stay hidden).

**Backup plans** (`/backup-plans`, linked from the destinations page) lists each plan with its destination, schedule, enabled state, last run and next run. From there you can create, edit and delete plans, start a run with **Run now** (ignores the daily window), and open **History**: the last 50 runs, each with its statistics and the last 64 KiB of its log. **Run restore test now** on that page starts the same [restore test](#monthly-restore-test) as the API; while it runs, the page shows it as running with the previous result and reloads every 3 seconds. Without `HERMES_BACKUP_KEY` only history and Delete remain available.

While a backup is running, the plans list and the history show a progress bar with the current step (for example `dumping postgres`), percent, estimated time left, speed and up to three of the files being read. Both pages check every 3 seconds and update their table when a run starts or finishes, without reloading. Percent and ETA come from restic and apply only to the file backup itself: during pre-steps and retention the bar is indeterminate. restic keeps counting while it scans the sources, so early in a run the percent can go down and the ETA can be unknown.

**Snapshots** (from the destinations list) browses a repository; see [Restoring](#restoring).

## Restoring

### Restore root (`HERMES_RESTORE_DIR`)

Restoring to a path writes on the machine running Hermes, and only below the directory named by `HERMES_RESTORE_DIR`: an absolute path the Hermes process can write to (in Docker, a mounted volume). Without it, restore to path is rejected (the API returns `503`); browsing and downloading work without it. All restore features need `HERMES_BACKUP_KEY`, which opens the repository password.

### Web UI

Open **Snapshots** for a destination, pick a snapshot and browse to the files. Download a single file, or a directory as `.tar`. To restore, select entries (or none for the whole snapshot) and name a subdirectory of the restore root; existing files there are overwritten.

### API

```bash
# List snapshots (optional ?tag= and ?host=), then one directory of a snapshot
curl -u admin:YOUR_PASSWORD http://localhost:4376/api/backups/destinations/1/snapshots
curl -u admin:YOUR_PASSWORD "http://localhost:4376/api/backups/destinations/1/snapshots/SNAPSHOT_ID/files?dir=/srv/data"

# Restore into <restore root>/recovered; "includes": [] restores everything
curl -u admin:YOUR_PASSWORD -X POST http://localhost:4376/api/backups/destinations/1/snapshots/SNAPSHOT_ID/restore \
  -H 'Content-Type: application/json' \
  -d '{"includes": ["/srv/data/report.txt"], "target": "recovered"}'

# Download a file (a directory arrives as a tar archive)
curl -u admin:YOUR_PASSWORD -o report.txt \
  "http://localhost:4376/api/backups/destinations/1/snapshots/SNAPSHOT_ID/download?path=/srv/data/report.txt"
```

`target` is a relative subdirectory without `..`. The restore response reports the `files` and `bytes` restored.

### Monthly restore test

A plan can opt in to a restore test with **Restore test** in the plan form, or `"restore_test": true` in the API (default `false`; a `PUT` that omits it turns it off). It runs at 04:00 server time on the first day of each month while the plan is enabled. A month is not made up later if Hermes is not running at that time.

The test reads up to 5 files (at most 10 MiB each, 20 MiB in total) from the snapshot of the plan's latest run with status `ok`, checks their sizes and discards the data. Nothing is written to disk and `HERMES_RESTORE_DIR` is not needed. It is a sample, not a full verification of the repository.

The result is `ok`, `failed` or `skipped` (no snapshot, or no file small enough). The plan's **History** page and `GET /api/backups/plans/{id}/restore-test` show the latest one (`404` if the plan was never tested). A test interrupted by cancellation records nothing. While a test reads a repository, the retention step of any plan using the same destination waits for it.

To run a test now, `POST /api/backups/plans/{id}/restore-test`. It works for any plan, also one that did not opt in or is disabled, and records and alerts like a scheduled test. It answers `202` once the test has started; then poll the `GET` of the same path and compare `tested_at`. It answers `409` while a restore test or backup run of the plan is in progress, `404` for an unknown plan and `503` without `HERMES_BACKUP_KEY`. A test that ends before it can read the repository (for example, unreadable secrets) records nothing; see the server log.

## Receiving backups from peers

A node can hold append-only restic repositories for its Fleet peers. It is off until receiving is enabled, and needs `HERMES_BACKUP_KEY` and the `rest-server` binary on PATH (bundled in the Docker image). Changes to the settings or repositories are picked up within 10 seconds.

Below, the **receiver** stores the data and the **sender** backs up to it.

### Setup

1. **Both nodes:** set `HERMES_BACKUP_KEY` (each node has its own; they need not match).
2. **Receiver:** make the receive port reachable from the sender. It is separate from the Web UI port; in Docker publish it and keep the data on a volume:

   ```yaml
   services:
     hermes:
       ports:
         - "4376:4376"
         - "8000:8000"   # receive port
       environment:
         - HERMES_BACKUP_KEY=<at least 32 random bytes>
         - HERMES_DOMAIN_URL=https://hermes-b.example.com
         - HERMES_RECEIVE_URL=https://hermes-b.example.com:8000
         - HERMES_RECEIVE_TLS_CERT=/certs/fullchain.pem
         - HERMES_RECEIVE_TLS_KEY=/certs/privkey.pem
         - HERMES_RECEIVE_DATA_DIR=/mnt/receive
       volumes:
         - ./data:/data
         - ./certs:/certs:ro
         - /srv/hermes-receive:/mnt/receive
   ```

3. **Pair the nodes** as in the [Fleet Setup Guide](fleet-setup.md#step-by-step-pairing). Pairing registers both sides, so it does not matter which one adds the other. The pairing must be [**secured**](fleet-setup.md#securing-a-pairing): check that **Fleet Settings** shows it, and click **Secure** if it says legacy.
4. **Receiver:** open **Receive**, tick **Accept backups from Fleet peers** and save.
5. **Sender:** open **Backups** and add a destination of type **fleet peer**: choose the peer, enter a new repository password and decide whether to [share it](#sharing-the-repository-password). Then run **Init**, and create a [backup plan](#backup-plans) for it.
6. **Receiver:** optionally set a quota and retention for the peer on the **Receive** page.

Use a repository password that protects nothing else, and keep a copy outside Hermes.

### Settings

The **Receive** page of the Web UI turns receiving on and off, shows the listen address, and lists each peer's usage, quota, last snapshot and last check. A repository appears there once the peer has created it (by adding a fleet destination); its quota (in GiB, blank for no limit) and the retention the receiver applies can then be set.

| Variable | Default | Meaning |
|----------|---------|---------|
| `HERMES_RECEIVE_DATA_DIR` | `backup-receive` in the data directory | Where peers' data is stored (absolute path) |
| `HERMES_RECEIVE_LISTEN` | `:8000` | Address peers connect to. Publish this port in Docker. |
| `HERMES_RECEIVE_TLS_CERT`, `HERMES_RECEIVE_TLS_KEY` | unset | Serve HTTPS; set both. Restart Hermes after replacing the certificate. |
| `HERMES_RECEIVE_URL` | host of `HERMES_DOMAIN_URL` with the listen port | Base URL peers are told to back up to (`https` if the certificate is set, else `http`). Set it behind a proxy or port mapping. |

A sender stores the URL when it creates the destination. After changing it, re-enter the repository password on the destination to fetch the new one.

A paired peer gets its repository with `POST /api/fleet/backup/repo`, authenticated like a heartbeat with the pair key (`Authorization: Bearer <pair_key>`); a pairing that is not secured is refused (412). The body is `{}`, optionally with `node_id` and `repo_password`; the reply has `url`, `username` and `password`, and asking again returns the same ones. It is refused while receiving is off. Sending `repo_password` shares the restic password so this node can prune and check the repository (`""` withdraws it); use HTTPS for the Hermes API when doing so.

The repository is tied to the pair key. After the pairing is re-secured, the old rest-server password stops working; the sender's next request issues a new one for the same repository and data (see [After securing](fleet-setup.md#after-securing)). Regenerating a node's peer secret does not affect a secured pairing's backups.

### TLS or a trusted network

Two connections carry secrets:

- **The Hermes API** (pairing, securing, and requesting a repository) carries peer secrets, pair keys, the rest-server password and, if shared, the repository password. Put HTTPS in front of it, for example with a reverse proxy, and use `https://` peer URLs.
- **The receive port** carries the rest-server password with each request. Set `HERMES_RECEIVE_TLS_CERT` and `HERMES_RECEIVE_TLS_KEY`, or terminate TLS in a proxy.

Without TLS these cross the network in the clear (restic data itself stays encrypted), so only do that on a network you trust, such as a VPN between the nodes.

- A proxy in front of the receive port must pass large uploads and long requests. If `HERMES_RECEIVE_URL` has a path prefix, the proxy must strip it.
- For a private CA or self-signed certificate, set `SSL_CERT_FILE` on the sender to a PEM bundle that includes it (and any public CAs Hermes needs for other connections). Hermes passes it on to restic.

### Repositories, append-only and quotas

Each peer gets its own `rest-server` (`--append-only --private-repos`) with its own password, behind one Hermes proxy on the listen address. A peer cannot delete or overwrite its backups, or reach another peer's repository. The repository named `main` of user `alpha` is `rest:http://alpha:PASSWORD@host:8000/alpha/main/` and is stored in `<data dir>/alpha/alpha/main`.

The quota is per peer (`rest-server --max-size` limits a whole server instance, hence one each). It counts file and directory sizes, about 1 MB for an empty restic repository, and uploads beyond it are refused. Removing a repository stops its server but keeps the data. Removing a peer removes its repository with it. On Linux the `rest-server` processes are also killed if Hermes itself dies without stopping them.

### Sharing the repository password

Sharing is opt-in for each destination and off by default.

| | Not shared | Shared |
|---|---|---|
| Receiver can read your backups | No: it sees only encrypted files, their sizes and times | **Yes**: every snapshot, file name and file content, including database dumps, from every plan using the destination |
| Daily check | Checksums only | `restic check` |
| Receiver retention and prune | No | Yes |

The receiver stores the password sealed with its own `HERMES_BACKUP_KEY`, so its administrators can recover it. Turning sharing off makes the receiver forget it, but cannot take back anything already read or copied. If that matters, start a new repository with a new password.

Since the sender cannot prune an append-only repository, without sharing it only grows: watch the quota and the receiver's disk.

### Check and prune

Once a day (`HERMES_RECEIVE_CHECK_CRON`, six fields, default `0 0 12 * * *`) the receiving node runs `restic check` on each peer's repository and, if it is sound and the repository has a retention set, `restic forget --prune`. It needs `restic` on PATH. Nothing runs while receiving is off.

The retention counts apply to each of the sender's plans separately (by snapshot tag, see **Retention** above); snapshots without a plan tag are left alone.

- **Only repositories whose password is shared** can be checked with restic or pruned: restic cannot read them otherwise.
- **Without a shared password** the receiver verifies integrity only: restic names every file (except `config`) after the SHA-256 of its content, so Hermes re-reads the files, read-only, and compares. This catches corrupted and unreadable files, a missing `config` and a repository without any key, but **not** other missing files, and nothing is pruned. The result has `integrity_only` set. It is recorded as `locked` while a lock younger than 30 minutes exists, and as `skipped` until the repository is initialised.
- The result (`ok`, `failed`, `locked` or `skipped`) is stored per peer. A failed check, verification or prune raises a critical alert, cleared by the next `ok` result of either kind (so an integrity `ok` also clears an earlier full-check failure that it cannot detect, such as missing packs); a repository locked at every check for over a week raises a warning.
- restic locks keep a prune and a backup apart. The check waits up to 10 minutes for a running backup, and a Fleet backup waits up to 13 hours for the receiver (`--retry-lock`). Locks left by dead processes are removed with `restic unlock`.
- A compromised sender cannot delete snapshots, but it can add ones with false timestamps so that keep counts drop the real ones.

### Receive status

The sender asks about a fleet destination with `GET /api/backups/destinations/{id}/receive-status` (admin auth). Hermes fetches it from the peer's `GET /api/fleet/backup/status`, which is authenticated like the repository request and only ever describes the caller's own repository:

| Field | Meaning |
|-------|---------|
| `provisioned` | `false` if the peer holds no repository for this node. |
| `quota_bytes`, `used_bytes` | Quota (`0` = none) and the size of the files held. |
| `last_snapshot_at` | When the receiver last got a snapshot, by its own clock. |
| `check` | `null` before the first check, else `status`, `checked_at`, `last_ok_at`, `pruned_at` and `integrity_only` (the latest result only verified checksums; `last_ok_at` counts either kind). The message stays on the receiver. |

Times that never happened are `0001-01-01T00:00:00Z`. An unreachable peer, or one with receiving turned off, gives `502`.

### Restoring from a peer

While the sender is working, a fleet destination restores like any other: open **Snapshots** or use the [restore API](#restoring). This also works over quota and needs no shared password, because the sender has it.

#### After losing the sender

You need the repository password. Sharing it with the receiver is not required.

**On the receiver**, restore straight from disk (in Docker, run this inside the container). Each repository is in `<data dir>/<user>/<user>/main`, where `<user>` starts with `peer-`; the right one is the one your password opens. Run it as a user who can read the data directory:

```bash
export RESTIC_REPOSITORY=<data dir>/<user>/<user>/main
restic --no-lock snapshots        # asks for the password
restic --no-lock restore <snapshot id> --target /srv/restore
```

**From another machine**, copy that repository directory from the receiver (for example with `scp -r` or `rsync`) and point `RESTIC_REPOSITORY` at the copy. The network API cannot be used without the lost sender: it needs the pair key, which was in the sender's database and is never shown.

A rebuilt sender has no pair key, so the receiver must first remove the old peer before pairing again. That keeps the data on disk but gives the new sender an **empty** repository, so restore what you need as above.

## Execution log retention

Related housekeeping setting: `HERMES_LOG_RETENTION_DAYS` (default `0` = keep forever) deletes execution log files older than the configured number of days. The sweep runs at startup and every 24 hours, removes only `job_<id>_<timestamp>.log` files directly in the logs directory, and never deletes the log of an execution that is still running. Execution records themselves are kept; the log view reports a missing log file gracefully.

## Alerts

A failed backup run raises a critical alert, and a run with warnings (for example unreadable source files or a failed retention step) raises a warning. Alerts go to the web notifications and, when configured, to Discord and email. An alert is sent when the state of a plan changes, not on every run, and a recovery message follows the next clean run. If all external channels fail, delivery is retried at the next run in the same state. Messages name the plan and run ID only; details are in the run log.

A failed [restore test](#monthly-restore-test) raises its own critical alert, cleared by the next successful test; a skipped test changes nothing. A failed delivery is retried at the next test or server start.

Overdue backups, disks, RAID arrays and drive health are watched by the scheduled checks in the [Monitoring Guide](monitoring.md).

## Backup run retention

`HERMES_BACKUP_RUN_RETENTION_DAYS` (default `90`) deletes backup run records and their log files older than the configured number of days; `0` keeps them forever (negative or non-numeric values fail at startup). The sweep runs at startup and every 24 hours, never deletes a run that is still `running` or the newest successful run of each plan, and also removes orphan `backup-<planID>-<runID>.log` files whose run record no longer exists. Run history older than the cutoff disappears from the API and the run view reports a missing log file gracefully.
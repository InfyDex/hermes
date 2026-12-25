# ⚡ Hermes Scheduler

[![GitHub Tag](https://img.shields.io/github/v/tag/InfyDex/hermes?style=flat-square&label=version)](https://github.com/InfyDex/hermes/tags)
[![Docker Image Size](https://ghcr-badge.egpl.dev/infydex/hermes/size?color=%2344cc11&label=image+size&trim=)](https://github.com/InfyDex/hermes/pkgs/container/hermes)

A beautifully lightweight, self-hosted cron scheduler with a simple Web UI and direct Docker integration. Built perfectly for OpenMediaVault, Unraid, Raspberry Pis, and single-server homelab environments.

<img width="1319" height="371" alt="image" src="https://github.com/user-attachments/assets/f27a405b-7fc3-47db-8d76-547d351d2d47" /> <br>

Say goodbye to messy host-machine `crontab` files, and manage all your automated server tasks, backups, and container reboots from one clean dashboard.

## ✨ Features

- **No Database Overhead:** Completely self-contained embedding its own high-performance SQLite database.
- **Visual Schedule Builder:** No more struggling to remember cron syntax! Use the intuitive UI to map out hourly, daily, weekly, or specific interval schedules.
- **Docker Socket Integration:** Talk natively to your host's Docker daemon. Restart containers or trigger scripts *inside* other containers natively from the UI.
- **Live Output Logs:** Watch your jobs execute in real-time right from the browser. Logs are cleanly rotated to plaintext files on disk.
- **Overlap Prevention & Timeouts:** Prevent scripts from piling up by forcing single-threaded runs, or enforce hard time limits on hanging jobs.
- **Micro Footprint:** A statically compiled Go binary running inside a ~15MB Alpine Docker container. Drops memory usage to virtually 0 at idle.
- **Fleet (optional):** Connect multiple Hermes nodes to monitor each other's health, with web/Discord/email alerts on peer offline/online events. [Fleet Setup Guide](docs/fleet-setup.md)
- **Backups (optional):** Store restic repository destinations (local or S3), test connectivity and initialise repositories from the UI or API. [Backup Guide](docs/backups.md)
- **Monitoring:** Alerts for overdue backups, full or filling disks, degraded software RAID and failing drives. [Monitoring Guide](docs/monitoring.md)

---

## 🚀 Quick Start (Docker Compose)

The easiest way to run Hermes is via Docker Compose using the highly optimized multi-architecture image from the GitHub Container Registry.

**1. Create a `docker-compose.yml` file:**
```yaml
services:
  hermes:
    image: ghcr.io/infydex/hermes:latest
    container_name: hermes
    restart: unless-stopped
    ports:
      - "4376:4376"
    volumes:
      # Data storage (Jobs DB and log files)
      - /path/to/your/appdata/hermes:/data
      
      # [Optional] Allows Hermes to run commands on other containers!
      - /var/run/docker.sock:/var/run/docker.sock
    environment:
      - TZ=Asia/Kolkata
      
      # Optional: Base dir for jobs.db, logs/ and scripts/ (absolute path, no spaces; default /data)
      # If you change this, mount the volume at the same path (e.g. -v hermes-data:/srv/hermes with HERMES_DATA_DIR=/srv/hermes)
      # - HERMES_DATA_DIR=/data

      # Required: Session signing secret (generate with: openssl rand -hex 32)
      - HERMES_SESSION_SECRET=change-me-to-a-random-64-char-hex-string

      # Optional Override: Change the default 'admin' login credentials
      - HERMES_USERNAME=admin
      - HERMES_PASSWORD=admin
      
      # Optional: Identify which server this instance is running on (used in notification prefixes)
      - HERMES_SERVER_NAME=MyHomeServer

      # Optional: Fleet node ID (defaults to HERMES_SERVER_NAME or hostname)
      # - HERMES_NODE_ID=my-node
      
      # Optional: Enable clickable links within Discord/Email notifications
      # Required for multi-node fleet (set to this instance's public URL)
      # - HERMES_DOMAIN_URL=https://hermes.example.com
      
      # Optional: Discord webhook configuration
      # - HERMES_DISCORD_WEBHOOK_URL=https://discord.com/api/webhooks/...
      
      # Optional: SMTP Email configuration
      # - HERMES_SMTP_HOST=smtp.gmail.com
      # - HERMES_SMTP_PORT=587
      # - HERMES_SMTP_USER=your-email@gmail.com
      # - HERMES_SMTP_PASS=your-app-password
      # - HERMES_SMTP_FROM=your-email@gmail.com

      # Optional: Enable backups — seals backup destination secrets
      # (generate with: openssl rand -base64 48). Losing it = re-enter all secrets.
      # - HERMES_BACKUP_KEY=change-me-to-a-random-64-char-base64-string

      # Optional: Delete execution log files older than N days (0 = keep forever)
      # - HERMES_LOG_RETENTION_DAYS=30

      # Optional: Delete backup run records and logs older than N days (default 90; 0 = keep forever)
      # - HERMES_BACKUP_RUN_RETENTION_DAYS=90
```

**2. Start the server:**
```bash
docker compose up -d
```

**3. Open the UI:**
Navigate to `https://YOUR_SERVER_IP:4376` (or `http://` for local testing) and sign in via the Hermes login page.

> **Security:** Use HTTPS in production (reverse proxy recommended). Login passwords are sent in the request body and must be protected in transit. The REST API continues to use HTTP Basic Auth for automation clients.

---

## 🔐 Authentication

Hermes uses two authentication methods:

| Surface | Method | Notes |
|---------|--------|-------|
| **Web UI** | Session cookie | Branded login page at `/login` with logout, remember-me, and signed cookies |
| **REST API** (`/api/*`) | HTTP Basic Auth | Unchanged — use `curl -u user:pass` for scripts and integrations |

### Session environment variables

| Variable | Required | Default | Description |
|----------|----------|---------|-------------|
| `HERMES_SESSION_SECRET` | **Yes** | — | Signing key for session cookies (min 32 bytes). Generate: `openssl rand -hex 32` |
| `HERMES_SESSION_TTL` | No | `24h` | Normal session lifetime |
| `HERMES_SESSION_REMEMBER_TTL` | No | `720h` | Remember-me session lifetime (30 days) |
| `HERMES_SECURE_COOKIES` | No | `false` | Set to `true` when serving over HTTPS |
| `HERMES_TRUST_PROXY` | No | `false` | Trust `X-Forwarded-For` / `X-Real-IP` for login rate limiting (enable behind reverse proxy) |

### Storage environment variables

| Variable | Required | Default | Description |
|----------|----------|---------|-------------|
| `HERMES_DATA_DIR` | No | `/data` | Base dir for jobs.db, logs/ and scripts/. Must be an absolute path without spaces or special characters. |
| `HERMES_LOG_RETENTION_DAYS` | No | `0` | Delete execution log files older than N days (`0` = keep forever). Sweeps at startup and every 24h; execution records are kept and only `job_<id>_<timestamp>.log` files directly in the logs dir are removed (logs of running executions are never deleted). |

> **Volume mount:** mount the Docker volume at the same path as `HERMES_DATA_DIR` (e.g. `-v hermes-data:/srv/hermes` together with `HERMES_DATA_DIR=/srv/hermes`).
>
> **Moving data:** changing `HERMES_DATA_DIR` does not move existing data. Stop Hermes first, then copy `jobs.db` together with `jobs.db-wal` / `jobs.db-shm` if present (the DB runs in WAL mode), plus `logs/` and `scripts/`. Old executions store absolute log paths, so their logs won't show in the UI after a move.
>
> **Predefined job scripts:** back up `scripts/` first. In each predefined job, replace the editor contents with your script from `<new dir>/scripts/job_<id>_script.sh`, then save. The editor shows the DEFAULT script when the old path is gone, and saving that overwrites your copy; until re-saved, these jobs fail.

### Backup environment variables

| Variable | Required | Default | Description |
|----------|----------|---------|-------------|
| `HERMES_BACKUP_KEY` | No | — | Seals backup destination secrets (min 32 bytes). Generate: `openssl rand -base64 48`. Unset = backups disabled (the REST API can still list, view and delete; the Web UI hides add/edit/test/init but keeps Delete). Losing it = re-enter all destination secrets. Never derive it from `HERMES_SESSION_SECRET`. |
| `HERMES_BACKUP_STAGING_DIR` | No | `<data>/backup-staging` | Base directory for the per-plan backup staging directories that hold database pre-step dumps. Must be absolute. A plan's staging directory is removed after the run; crash leftovers are swept at startup. |
| `HERMES_BACKUP_CACHE_DIR` | No | `<data>/backup-cache` | Where restic keeps its on-disk cache, so runs do not depend on `HOME` / `XDG_CACHE_HOME`. Must be absolute. |
| `HERMES_BACKUP_RUN_RETENTION_DAYS` | No | `90` | Delete backup run records and their `backup-<planID>-<runID>.log` files older than N days (`0` = keep forever; negative/non-numeric fail at startup). Sweeps at startup and every 24h; a run that is still running is never deleted. |
| `HERMES_RESTORE_DIR` | No | — | Absolute directory that backup restores may write below. Unset = restore to path is rejected; browsing and downloads still work. See [Restoring](docs/backups.md#restoring). |

See [Backup Guide](docs/backups.md) for destination and backup plan setup (local and S3), the REST API and the Web UI.

> **Behavior change — job secrets:** Hermes no longer passes its own secrets (`HERMES_SESSION_SECRET`, `HERMES_BACKUP_KEY`, `HERMES_PASSWORD`, `HERMES_SMTP_PASS`, `HERMES_DISCORD_WEBHOOK_URL`) to executed jobs — even if a job's `env_vars` sets them. Jobs run as the server user and could in principle read the server's environment via `/proc/<server pid>/environ`, so only trusted people should create jobs. Details: [Secrets and scheduled jobs](docs/backups.md#secrets-and-scheduled-jobs).

### Fleet environment variables

| Variable | Required | Default | Description |
|----------|----------|---------|-------------|
| `HERMES_NODE_ID` | No | `HERMES_SERVER_NAME` or hostname | Stable identifier for this node in the fleet |
| `HERMES_DOMAIN_URL` | No | — | Public URL of this instance (required to add peers behind NAT/proxy) |
| `HERMES_SERVER_NAME` | No | — | Display name for this node in fleet UI and notifications |

See [Fleet Setup Guide](docs/fleet-setup.md) for pairing instructions and API details.

---

## � Notifications & Alerts

Hermes can alert you out-of-the-box whenever jobs fail, hang, or when the application restarts. It supports two main remote delivery methods:

- 🎮 **Discord Webhooks:** Get pinged instantly in your private server. [Read the Discord Setup Guide](docs/discord-setup.md).
- 📧 **SMTP Email:** Deliver logs natively to your inbox (e.g., Gmail). [Read the SMTP Email Setup Guide](docs/email-setup.md).

---

## �🛠️ Usage & Task Runners

When creating a new job, Hermes offers two distinct execution runners depending on your need:

### 1. The Docker Runner (Recommended)
Executes your given command directly by talking to the Docker Daemon securely through the mounted `docker.sock`. Bypasses any shells so stopping/"canceling" a task in Hermes instantly sends the SIGKILL precisely to the Docker process.

**Example Use Cases:**
- Restarting a container: `docker restart jellyfin`
- Running a backup script inside a specific container: `docker exec rclone-runner /scripts/backup.sh`

### 2. The Shell Runner
Throws your command inside an Alpine `sh -c` shell. Required if you need to use boolean operators, piping output, or local variables.

If your command explicitly uses bash syntax, run it with `bash your-script.sh` (the runtime image includes bash).

**Example Use Case:**
- Chaining updates: `docker restart nginx && echo "Ping successful" > /tmp/ping.txt`

---

## ⚙️ Advanced Configuration (API)

Hermes boasts a fully capable REST API to trigger jobs externally (from things like GitHub Actions, Uptime Kuma webhooks, or n8n).

| Method | Endpoint | Description |
|--------|----------|-------------|
| POST | `/api/jobs/{id}/run` | Remotely trigger a job to run right now |
| POST | `/api/executions/{id}/cancel` | Abort a running execution |
| GET | `/api/health` | Fleet health check (no auth) |
| GET | `/api/fleet/peers` | List connected peers and local node info |
| POST | `/api/fleet/peers` | Add and handshake with a remote peer |
| GET | `/api/jobs` | Dump list of all configured jobs |
| GET | `/api/executions/{id}/logs` | Fetch the raw log stream |
| GET/POST/PUT/DELETE | `/api/backups/destinations[/{id}]` | Manage restic backup destinations (+ `/test`, `/init`) — see [Backup Guide](docs/backups.md) |

*All API endpoints require HTTP Basic Auth using your configured username and password. The web UI uses a separate session cookie obtained via the login page.*

**Trigger a job remotely:**
```bash
curl -u admin:YOUR_PASSWORD -X POST http://SERVER_IP:4376/api/jobs/2/run
```

## Project Structure

```
cmd/server/          Main entry point
internal/
  api/               REST API handlers
  auth/              Session + Basic Auth middleware
  backup/            Restic destination management + secret sealing
  config/            Configuration loading
  database/          SQLite persistence layer
  executor/          Job execution engine
  fleet/             Multi-node peer registry and heartbeat
  models/            Data models
  runners/           Pluggable runner interface + implementations
  scheduler/         Cron scheduler
  web/               Web UI handler + templates
```

## Architecture

```
┌──────────────────────────────────┐
│          HTTP Server             │
│  ┌──────────┐  ┌──────────────┐ │
│  │  Web UI  │  │   REST API   │ │
│  └────┬─────┘  └──────┬───────┘ │
│       │               │         │
│  ┌────┴───────────────┴───────┐ │
│  │        Scheduler           │ │
│  └────────────┬───────────────┘ │
│               │                 │
│  ┌────────────┴───────────────┐ │
│  │        Executor            │ │
│  └────────────┬───────────────┘ │
│               │                 │
│  ┌────────────┴───────────────┐ │
│  │    Runner Registry         │ │
│  │  ┌───────┐  ┌──────────┐  │ │
│  │  │ Shell │  │  Docker  │  │ │
│  │  └───────┘  └──────────┘  │ │
│  └────────────────────────────┘ │
│               │                 │
│  ┌────────────┴───────────────┐ │
│  │     SQLite Database        │ │
│  └────────────────────────────┘ │
└──────────────────────────────────┘
```

## Adding New Runners

Implement the `Runner` interface:

```go
type Runner interface {
    Type() models.RunnerType
    Execute(ctx context.Context, job *models.Job, output io.Writer) (exitCode int, err error)
}
```

Register in `cmd/server/main.go`:

```go
registry.Register(myNewRunner)
```

## Changelog

Detailed changes for each release are documented in the [CHANGELOG.md](CHANGELOG.md) file.

## License

MIT

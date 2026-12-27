# Monitoring

Hermes can watch backups, disks, software RAID and drive health, and alert you
when something changes state. The scheduled checks are configured on the
**Monitors** page of the Web UI. There are no environment variables or REST
endpoints for them; the settings are stored in the database.

| Check | Enabled by default | Default schedule | Levels |
|-------|--------------------|------------------|--------|
| [Backup age](#backup-age) | yes | hourly, at :15 | critical |
| [Disk usage](#disk-usage) | yes | every 15 minutes | warning, critical |
| [Disk growth forecast](#disk-growth-forecast) | yes | every 6 hours, at :30 | warning |
| [RAID arrays](#raid-arrays) | yes | every 5 minutes | warning, critical |
| [Drive health (SMART)](#drive-health-smart) | **no** | every 6 hours, at :45 | warning, critical |

Failed backup runs and restore tests also raise alerts, as they happen. Those
need no configuration and are described in the
[Backup Guide](backups.md#alerts).

## Settings

Every check has these:

- **Enabled** — turns the schedule on or off.
- **Schedule** — a cron expression with six fields, seconds first
  (`0 */15 * * * *` is every 15 minutes).

Saving applies the new schedule at once. A blank threshold means the default.
Blanking a list of paths or devices does *not* restore the default: the check
then has nothing to look at.

**Run now** runs a check immediately, even a disabled one, and alerts exactly
like a scheduled run. The page shows the result of each check's latest run.
These results are kept in memory, so they are empty after a restart until the
check runs again. A scheduled run is skipped if the previous one of the same
check is still running.

## Alerts

Alerts appear in the web notifications and, when configured, are sent to
[Discord](discord-setup.md) and [email](email-setup.md). Their titles start with
`WARNING:`, `CRITICAL:` or `RECOVERED:`.

- An alert is sent when the level of a subject (a plan, path, array or drive)
  changes, not on every run. This includes a change between warning and
  critical, and the return to normal.
- The levels are stored in the database, so a restart does not repeat alerts.
- If every configured external channel fails, delivery is retried the next time
  the check finds the same level. If at least one channel works, there is no
  retry.
- A subject that is no longer checked sends no recovery: for example a path or
  device you removed, a disabled plan or check, an array that disappeared, or a
  drive that is skipped.

## Backup age

Raises a critical alert when an enabled backup plan has had no successful run
for longer than its maximum age. A plan that never succeeded is measured from
its creation. A run that finished with warnings counts as successful; failed
and skipped runs do not.

| Setting | Default |
|---------|---------|
| Max age in hours | 48 |
| Max age in hours of each plan | the value above |

Allow for the plan's schedule: a weekly plan needs more than 168 hours. The
maximum age may exceed the
[run history retention](backups.md#backup-run-retention): the newest successful
run of each plan is never deleted.

## Disk usage

Checks how full the filesystem holding each path is. The percentage is the one
`df` shows. A path that cannot be read, for example because it is not mounted,
is a warning.

| Setting | Default |
|---------|---------|
| Paths (absolute, one per line) | the Hermes data directory |
| Warning at percent used | 80 |
| Critical at percent used | 90 |

The warning threshold must be below the critical one.

## Disk growth forecast

Warns when a filesystem is estimated to be full soon. Each run stores a usage
sample per path. Nothing is forecast until the samples span at least **7 days**;
the last 14 days are kept and used.

The growth per day is the **median** change between samples about a day apart, so
a one-off burst, such as an image build or pull, does not raise an alert. The
other side of this is that growth on fewer than half of the days, such as a
weekly job, is not forecast; the [disk usage](#disk-usage) thresholds still
catch a filling disk. The alert states the growth per day and the number of days
of history behind it.

While the samples span less than a week, Hermes uses the data added by
successful backup runs into [local destinations](backups.md) on the same
filesystem, if those runs go back at least 7 days: again the median per day,
leaving out the oldest day, which usually holds the initial full backup. Without
enough of either, nothing is reported and the Monitors page shows "Nothing to
report".

| Setting | Default |
|---------|---------|
| Paths (absolute, one per line) | the Hermes data directory |
| Warn when full within days | 30 |

A path that cannot be read is skipped here; the disk usage check reports it.

## RAID arrays

Reads the Linux software RAID (md) state from an mdstat file.

| State | Level |
|-------|-------|
| Inactive, broken, or with a failed device | critical |
| Degraded with no rebuild running or queued | critical |
| Degraded while rebuilding | warning |
| Resync, recovery or reshape running or queued | warning |

The routine scrub (`check`) does not alert. ZFS, btrfs and hardware RAID are not
covered.

| Setting | Default |
|---------|---------|
| mdstat file | `/proc/mdstat` |

A file that does not exist, or lists no arrays, gives "Nothing to report" and no
alert. Check the path if you expected arrays.

## Drive health (SMART)

The drive health check reads `smartctl` (smartmontools, included in the
Docker image) for each configured device. It is off by default because it needs
device access: enable it and list the devices.

| Setting | Default |
|---------|---------|
| Devices (one per line, below `/dev`, such as `/dev/sda` or `/dev/nvme0`) | none |

A drive that reports failing is critical. Reallocated or pending sectors, NVMe
media errors and a device that cannot be found are warnings. If `smartctl` is
missing or may not access the device, or the drive reports no health status, the
drive is skipped with a reason in the server log and no alert is sent. Sleeping
disks are not woken up; they are skipped too.

## Running in a container

A container sees only what you give it. Paths and devices in the settings are
the ones **inside** the container.

**Disks.** Mount each filesystem you want watched; read-only is enough for the
disk usage and forecast checks. The data directory is already mounted.

**RAID.** `/proc/mdstat` in a container usually shows the host's arrays. If
yours does not, mount the host file and set **mdstat file** to the mounted path.

```yaml
services:
  hermes:
    volumes:
      - /mnt/storage:/host/storage:ro   # path setting: /host/storage
      - /proc/mdstat:/host/mdstat:ro    # only if /proc/mdstat is not usable
```

If the same volume is also a backup destination, it has to be writable.

**Drive health.** Reading SMART data needs raw device access. Outside Docker,
run Hermes as a user allowed to do that (usually root). A container needs each
device and a capability:

```yaml
services:
  hermes:
    devices:
      - /dev/sda:/dev/sda       # SATA / SAS
      - /dev/nvme0:/dev/nvme0   # NVMe: the controller, not nvme0n1
    cap_add:
      - SYS_RAWIO               # SATA / SAS
      - SYS_ADMIN               # NVMe only
```

`SYS_ADMIN` is a very broad capability; add it only if you want NVMe drives
checked. `--privileged` is not needed.

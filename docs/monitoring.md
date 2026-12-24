# Monitoring

## Drive health (SMART)

The drive health check reads `smartctl` (smartmontools, included in the
Docker image) for each configured device. A drive that reports failing is
critical; reallocated or pending sectors and NVMe media errors are
warnings. If `smartctl` is missing or may not access the device, the drive
is skipped with a reason and no alert is sent. Sleeping disks are not
woken up.

Reading SMART data needs raw device access. Outside Docker, run Hermes as
a user allowed to do that (usually root). A container needs each device
and a capability:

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

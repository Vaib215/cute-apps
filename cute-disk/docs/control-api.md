# Cute Disk control API (daemon ⇄ menu-bar app / CLI)

The daemon (`cutedisk serve`) listens on a unix socket, owner-only:

    ~/Library/Application Support/Cute Disk/control.sock

Protocol: HTTP/1.1 over the socket, every request is `POST /<name>` with an empty body,
response is JSON. Non-200 → `{"error": "message"}`. Connection refused / socket missing
→ the daemon isn't running.

## Endpoints

| Endpoint | Blocks? | Returns |
|---|---|---|
| `POST /status` | no (<50 ms) | `Status` |
| `POST /sync` | yes, until everything dirty is uploaded and an index snapshot is pinned (can take minutes) | `Status` |
| `POST /pause` | no | `Status` (uploads paused; writes still land locally) |
| `POST /resume` | no | `Status` |
| `POST /gc` | yes: repacks half-empty packs and deletes unreferenced ones | `Status` |
| `POST /quit` | no: replies, then unmounts, uploads what it can for up to 20 s and exits **0** (so launchd's `KeepAlive {SuccessfulExit=false}` does not restart it) | `Status` |

## Status

```json
{
  "version": "1.0.0",
  "state": "synced",            // "starting" | "synced" | "uploading" | "paused" | "offline" | "error"
  "mounted": true,
  "mountpoint": "/Users/vaib/Cute Disk",
  "used_bytes": 123456789,      // logical size of all files on the disk
  "dirty_bytes": 0,             // written locally, not yet uploaded
  "uploading_bytes": 0,         // in the pack currently being uploaded
  "upload_rate_bps": 0,         // bytes/s, smoothed over ~10 s
  "download_rate_bps": 0,
  "cache_bytes": 1048576,
  "cache_max_bytes": 21474836480,
  "packs": 12,
  "last_upload": "2026-12-13T02:10:00+05:30",   // RFC 3339 or null
  "last_snapshot": "2026-12-13T02:10:05+05:30", // RFC 3339 or null
  "last_error": "",             // "" when healthy; human-readable otherwise
  "error_at": null,             // RFC 3339: when last_error first appeared, or null
  "throttled": false,           // true while copies are slowed to upload speed
  "batch_done_bytes": 0,        // progress of the current upload batch (starts when something
  "batch_total_bytes": 0,       //   is waiting, ends when nothing is); total 0 = no batch
  "eta_seconds": null           // time left from the batch's average speed, or null
}
```

`state` rules: `error` if `last_error` appeared within the last 10 minutes (`error_at`); `paused` if paused; `uploading`
if `max(dirty_bytes, uploading_bytes) > 0` (the pack being uploaded is built from still-dirty blocks, so never add them); `offline` if Telegram is unreachable; else `synced`.

## CLI the app may call (binary bundled at `Cute Disk.app/Contents/Resources/cutedisk`)

| Command | Purpose |
|---|---|
| `cutedisk setup --app-id N --app-hash H --bot-token T --chat-id ID --password-stdin` | First-run: writes config, creates the master key (Keychain), verifies Telegram access. Password on stdin (one line). Exit 0 on success; on failure prints one line `error: …` to stderr. |
| `cutedisk restore --app-id N --app-hash H --bot-token T --chat-id ID --password-stdin` | Same, but restores an existing disk from the channel. `error: wrong password` on a bad password. |
| `cutedisk is-setup` | exit 0 if configured, 1 if not. |
| `cutedisk serve` | the daemon (run by launchd, not by the app directly). |
| `cutedisk unmount` / `stop` | `POST /quit`: unmount and exit 0. |
| `cutedisk status` / `sync` / `pause` / `resume` / `gc` | human-readable versions of the endpoints. |

Defaults: mountpoint `~/Cute Disk`, cache max 20 GB (`CACHE_MAX_GB` in config), at most
20 GB waiting to upload (`MAX_PENDING_GB`) and at least 5 GB kept free on the system disk (the read cache is also capped at half the space available beyond that, re-evaluated at each start);
past either limit, writes wait for uploads (copies slow down) and fail with "disk full" only
when uploads can't progress (paused/offline).

Logs: `serve` writes `~/Library/Logs/Cute Disk.log` itself (rotated to `.old` past 10 MB)
unless stderr is a terminal.

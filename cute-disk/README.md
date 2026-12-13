<p align="center">
  <img src="docs/icon.png" width="112" alt="Cute Disk icon">
</p>

<h1 align="center">Cute Disk</h1>

<p align="center">
  A folder on your Mac that lives in Telegram.<br>
  Encrypted on your Mac before anything leaves it.
</p>

<p align="center">
  <img src="https://img.shields.io/badge/macOS-13%2B-3B2F2C?logo=apple&logoColor=white" alt="macOS 13 or newer">
  <a href="https://github.com/sponsors/Vaib215"><img src="https://img.shields.io/badge/Sponsor-%E2%9D%A4-ea4aaa?logo=githubsponsors&logoColor=white" alt="Sponsor"></a>
</p>

<p align="center">
  <img src="docs/menu.png" width="320" alt="The menu-bar menu while uploading">
</p>

## What it is

Cute Disk mounts **Cute Disk** in Finder (put it in the sidebar next to Documents and Downloads). Use it
like any folder: drag files in, open them, edit them. In the background it encrypts what you save and
uploads it, as anonymous blobs, to a **private Telegram channel that only your own bot can post in**.

- **Fast to use:** saves land on your SSD first and upload in the background; recently used files stay
  cached, so they open instantly.
- **Private:** file contents, names, folders, sizes and dates are all encrypted (AES-256-GCM) on your
  Mac. Telegram only sees blobs called `pack` and `index`.
- **Recoverable:** the encrypted index is pinned in the channel with a password-protected copy of the
  key, so a new Mac gets everything back with just your password.
- **Native:** a real mounted volume (a local NFS server, no kernel extension, no admin password), a
  menu-bar icon that shows when everything is safely uploaded, and it starts at login.

> **Be sensible with it.** Telegram is a messenger, not a storage service: it can rate-limit or ban a
> bot and the files would be gone. Keep Cute Disk for **second copies** (archives, installers, backups
> of backups), not your only copy of anything. And keep your password safe: without it nobody,
> including you, can read the data.

## How it works

```
Finder ⇄ ~/Cute Disk (NFS, localhost only) ⇄ cutedisk engine ⇄ SQLite index + SSD cache
                                                    │ encrypt (AES-256-GCM) → 64 MB packs
                                                    ▼
                                   private Telegram channel (bot over MTProto)
```

- Files are split into 4 MB blocks. Each block is encrypted on its own, identical blocks are stored
  once, and blocks are bundled into packs of up to 64 MB, so a thousand small files are a handful of
  uploads. Editing part of a big file re-uploads only the blocks that changed.
- The bot talks to Telegram's full protocol (MTProto), which allows files up to 2 GB, rather than the
  HTTP Bot API (20 MB downloads).
- Data that isn't uploaded yet stays in `~/Library/Application Support/Cute Disk` and survives crashes
  and restarts. If uploads fall behind (more than 20 GB waiting, or less than 5 GB free on your Mac),
  copies slow down to upload speed instead of filling your disk.
- The master key is in your Keychain. Every index backup carries a copy wrapped with your password
  (Argon2id), so it's slow to guess.

Speed is whatever your internet allows: in testing it used about 90 % of the connection.

## Setup

**Easiest:** give your AI coding agent (Claude Code, Codex, Cursor, …) this prompt and it will guide
you through everything:

> Set up Cute Disk on my Mac by following
> https://github.com/Vaib215/cute-apps/blob/main/cute-disk/AGENT-SETUP.md. Guide me through the parts
> only I can do.

**By hand:** you need a free Telegram account. In Telegram:

1. Create a bot with [@BotFather](https://t.me/BotFather) (`/newbot`) and copy its token.
2. Create a **private channel**, add the bot as an **admin** that can post, edit and delete messages,
   and note the channel ID (`-100…`; post a message and read it from
   `https://api.telegram.org/bot<token>/getUpdates`, then delete the message).
3. Get an **API ID and hash** at [my.telegram.org](https://my.telegram.org) → API development tools
   (any app name; an existing app of yours works too).

Then open **Cute Disk.app**, fill those four fields in the setup window, choose a password (at least 8
characters; there is no reset), and click **Create Disk**. Allow it in **Login Items** if macOS asks.
On a new Mac, choose **Restore existing disk** with the same details and password.

## Command line

The engine is bundled at `Cute Disk.app/Contents/Resources/cutedisk`:

```sh
cutedisk status        # synced / uploading, sizes, speed
cutedisk sync          # upload everything now and wait
cutedisk pause|resume  # pause uploads (files still save locally)
cutedisk gc            # reclaim space in the channel from deleted files (also runs daily)
cutedisk stop          # unmount and stop until next login or "Start Disk"
```

Settings live in `~/Library/Application Support/Cute Disk/config.env` (`CACHE_MAX_GB`,
`MAX_PENDING_GB`, `THREADS`). Log: `~/Library/Logs/Cute Disk.log`. The app ⇄ engine protocol is in
[docs/control-api.md](docs/control-api.md).

## Build

Needs Go 1.26+ and the Xcode command line tools.

```sh
go test ./...                  # unit, model-based and crash tests (local stand-in for Telegram)
TG_LIVE=1 go test -run TestLive -v ./internal/tg/   # real Telegram round trip, reads ./.env
cd app
./tools/make-signing-cert.sh   # once: a local signing identity, so Keychain access survives rebuilds
./build.sh                     # builds the engine and the app, installs to /Applications, opens it
./build.sh release             # build/CuteDisk-<version>.dmg (ad-hoc signed)
```

`.env` (for the live test and the setup window's prefill) holds `TG_APP_ID`, `TG_APP_HASH`,
`TG_BOT_TOKEN` and `TG_CHAT_ID`. It's gitignored; never commit it.

Layout: `internal/crypt` (keys, sealing, Keychain), `internal/pack` (pack and snapshot formats),
`internal/tg` (Telegram client), `internal/vfs` (filesystem core: index, cache, uploader, restore),
`internal/nfsfs` (NFS server and mount), `cmd/cutedisk` (engine and CLI), `app/` (Swift menu-bar app).

## Limits

- One Mac at a time per channel. Two Macs writing to the same channel would overwrite each other's index.
- macOS keeps extended attributes and Finder tags in hidden `._name` files on this kind of volume.
- If the engine stops while the disk is mounted, apps touching it wait until it's back (or until you
  click Stop Disk).
- Not notarized by Apple (that needs a paid developer account).

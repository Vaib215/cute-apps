# Cute Disk: setup guide for AI agents

> **Humans:** give this file to your coding agent (Claude Code, Codex, Cursor, …) with a prompt like:
> *"Set up Cute Disk on my Mac by following
> https://github.com/Vaib215/cute-apps/blob/main/cute-disk/AGENT-SETUP.md. Guide me through the parts
> only I can do."* It takes about 15 minutes.

**Agent:** you are installing Cute Disk for the person you're working with. Cute Disk mounts a folder
called **Cute Disk** in Finder whose contents are encrypted on the Mac and stored in a private Telegram
channel through the person's own Telegram bot. Read this whole file before starting, then work through
the phases **in order, one step at a time**: say what you're about to do, do it (or tell the person
exactly what to do), check the result, then continue.

## Ground rules (follow all of them)

1. **Secrets never go into chat or logs.** The bot token, API hash and password must not be echoed,
   printed, pasted into commands you show, or committed. Have the person put values straight into a
   file (or the app's setup window), and read them from that file in your commands
   (`set -a; . FILE; set +a`). If the person pastes a secret into chat anyway, use it once to write the
   file, don't repeat it, and suggest they treat it as exposed if the chat is shared.
2. **The password is the person's alone.** They type it into the Cute Disk setup window themselves.
   Never ask for it, never choose it for them, never store it. Tell them clearly: *there is no reset;
   without the password the data is gone.* Suggest saving it in their password manager first.
3. **Set expectations honestly before installing:** Telegram is a messenger, not a storage provider. It
   can rate-limit or ban a bot, and the files would be lost. Cute Disk is for **second copies**
   (archives, installers, backups), never the only copy of anything. Speed is roughly the person's
   internet upload speed.
4. **One Mac per channel.** Never point a second Mac at a channel that's in use (use *Restore* only
   when moving to a new Mac).
5. **Ask before anything destructive or outward-facing**: deleting files, changing system settings,
   unmounting, publishing anything. Don't use `sudo`; nothing here needs it.
6. **Prefer the person's own Telegram account steps on their phone or desktop app**; don't log into
   their Telegram account in a browser you control unless they explicitly ask you to.

## Phase 0: check the Mac

Run and report:

```sh
sw_vers -productVersion        # needs 13.0 or newer
uname -m                       # arm64 or x86_64 both fine
df -h ~ | tail -1              # free space; under ~10 GB free works but the cache stays small
which go && go version         # needs Go 1.26+ (Go auto-downloads newer toolchains if 1.21+)
xcode-select -p                # command line tools; if missing: xcode-select --install (person clicks Install)
```

- No Go: `brew install go` if Homebrew exists, otherwise point them to https://go.dev/dl/.
- If `~/Cute Disk` already exists and isn't empty, stop and ask: Cute Disk mounts there and refuses
  to hide existing files.

## Phase 1: build and install the app

```sh
git clone https://github.com/Vaib215/cute-apps.git ~/cute-apps   # or `git -C ~/cute-apps pull` if present
cd ~/cute-apps/cute-disk/app
./tools/make-signing-cert.sh    # once: local code-signing identity so Keychain access survives updates
./build.sh install              # builds the Go engine + Swift app, installs /Applications/Cute Disk.app
```

- The first build compiles the Go engine from scratch and can take several minutes.
- `make-signing-cert.sh` may make macOS ask for the login keychain password: that's the person's
  Mac password, typed by them.
- Don't open the app yet; finish Phase 2 first.

Optional sanity check (no Telegram needed, ~1 min): `cd ~/cute-apps/cute-disk && go test ./...`

## Phase 2: Telegram (the person does the tapping; you guide)

They need any Telegram account (a separate one is a fine idea). Walk them through each step and wait.

**2a. Bot.** In Telegram, open **@BotFather** → send `/newbot` → a name (e.g. "Cute Disk") → a username
ending in `bot`. BotFather replies with a **token** (`123456789:AA…`).

**2b. Settings file.** Create it with placeholder lines and have the person paste the token in with an
editor (not into chat):

```sh
cd ~/cute-apps/cute-disk
printf 'TG_BOT_TOKEN=\nTG_CHAT_ID=\nTG_APP_ID=\nTG_APP_HASH=\n' > .env && chmod 600 .env
open -e .env     # TextEdit; they paste the token after TG_BOT_TOKEN= and save
```

`.env` in this folder is gitignored and the app pre-fills its setup window from it.

Verify without printing the token:
```sh
set -a; . ./.env; set +a; curl -s "https://api.telegram.org/bot$TG_BOT_TOKEN/getMe" | grep -o '"username":"[^"]*"'
```

**2c. Private channel.** In Telegram: New Channel → any name (e.g. "Cute Disk Storage") → **Private**.
Then channel → Administrators → Add Admin → search the bot's username → keep **Post, Edit and Delete
messages** on (pin permission if shown) → save.

**2d. Channel ID.** Ask them to post any message (e.g. `hi`) in the channel, then:

```sh
set -a; . ./.env; set +a
curl -s "https://api.telegram.org/bot$TG_BOT_TOKEN/getUpdates" | python3 -c '
import sys, json
seen = {}
for u in json.load(sys.stdin).get("result", []):
    c = (u.get("channel_post") or u.get("my_chat_member") or {}).get("chat") or {}
    if c.get("type") == "channel": seen[c["id"]] = c.get("title")
for i, t in seen.items(): print(i, t)'
```

Write the `-100…` number into `TG_CHAT_ID=` yourself (it isn't secret), then ask them to delete the
`hi` message. If nothing prints: the bot isn't an admin yet, or no message was posted after adding it;
fix and retry. If the bot has a webhook set (rare), `getUpdates` returns an error; then ask before
calling `deleteWebhook`.

Confirm the bot is an admin:
```sh
set -a; . ./.env; set +a
BOT_ID=${TG_BOT_TOKEN%%:*}
curl -s "https://api.telegram.org/bot$TG_BOT_TOKEN/getChatMember?chat_id=$TG_CHAT_ID&user_id=$BOT_ID" | grep -o '"status":"[a-z]*"\|"can_delete_messages":[a-z]*\|"can_post_messages":[a-z]*'
```
Expect `administrator`, `can_post_messages":true`, `can_delete_messages":true`.

**2e. API ID and hash.** Needed because Cute Disk talks Telegram's full protocol (MTProto), which
allows 2 GB files instead of the HTTP Bot API's 20 MB. The person opens https://my.telegram.org on any
device, logs in with their phone number (the code arrives inside Telegram), opens **API development
tools**, and creates an app (title e.g. "Cute Disk", short name 5-32 letters/digits, any platform).
They paste **App api_id** and **App api_hash** into `.env` (`TG_APP_ID=`, `TG_APP_HASH=`).

- If they already have an app there, its id/hash work fine; the credentials don't have to come from
  the account that owns the bot.
- **"Too many attempts. Please try again later"** is a Telegram cooldown: don't retry in a loop. Wait
  30–60 minutes, try from the phone on mobile data, or use an existing app.

## Phase 3: create the disk

```sh
open -a "/Applications/Cute Disk.app"
```

The **Set Up Cute Disk** window opens with the four Telegram fields pre-filled from `.env` (or use
**Import from .env…**). The person chooses **New disk**, types a password twice (8+ characters,
saved in their password manager first), and clicks **Create Disk**. Takes a few seconds.

If macOS shows "Cute Disk can run in the background" or asks to allow it in **System Settings → General
→ Login Items**, they allow it (otherwise it won't start at login).

## Phase 4: verify

```sh
CD="/Applications/Cute Disk.app/Contents/Resources/cutedisk"
"$CD" status                                    # expect "✅ All synced" and "(mounted)"
mount | grep "Cute Disk"                        # NFS mount on ~/Cute Disk
dd if=/dev/urandom of=/tmp/cd-check.bin bs=1m count=5 2>/dev/null
cp /tmp/cd-check.bin ~/"Cute Disk"/ && "$CD" sync && cmp /tmp/cd-check.bin ~/"Cute Disk"/cd-check.bin && echo OK
rm ~/"Cute Disk"/cd-check.bin /tmp/cd-check.bin; "$CD" sync
```

The channel briefly shows messages named `pack` / `index`; that's the encrypted data. Then show them
the menu-bar icon (a drive) and its menu: **All synced** means everything is safely in Telegram.

**Finder sidebar (optional, ask first):** to put Cute Disk next to Documents/Downloads, the person
drags **Cute Disk** from Finder's sidebar *Locations* up into *Favourites*. To hide the extra
"Cute Disk.localhost" entry: Finder → Settings → Sidebar → untick **Connected servers** (this hides
every connected server, mention that).

## Using it (tell the person)

- Drag files into **Cute Disk** like any folder; they upload in the background. Wait for **All synced**
  before deleting originals.
- Recently used files are cached locally (cache size in Settings; it shrinks automatically on a nearly
  full Mac).
- Very big copies slow down to upload speed once 20 GB is waiting, rather than filling the SSD.
- Moving to a new Mac: install, then **Restore existing disk** with the same bot, channel and password.
  Stop the old Mac's disk first (menu → Stop Disk).

## Troubleshooting

| Symptom | Check / fix |
|---|---|
| Menu says "isn't running" | `"$CD" status`. If that answers, quit and reopen the app. If not: menu → **Start Disk**, then read `~/Library/Logs/Cute Disk.log`. |
| Engine won't start | `launchctl print gui/$(id -u)/com.vaib215.cutedisk.engine` and the log. The engine runs from `~/Library/LaunchAgents/com.vaib215.cutedisk.engine.plist`; menu → **Start Disk** rewrites and reloads it. If launchd refuses to load it, check System Settings → General → Login Items that Cute Disk is allowed in the background. |
| "Offline: will retry" | Internet/VPN. Telegram may be blocked on the network; the disk still works from cache and uploads later. |
| Keychain prompt "cutedisk wants to access key 'Cute Disk'" | Expected **once after each app update** (the app is self-signed, so macOS asks again for each new build): the person clicks **Always Allow** and types their Mac password. If they cancel, the engine stops cleanly (no repeat prompts) and the menu says "needs Keychain permission"; **Start Disk** asks again. Never change the Keychain item's access control to silence this. |
| `cutedisk setup` says the channel already holds a Cute Disk | Use **Restore existing disk** with the original password, or a new channel. |
| "wrong password" on restore | There's no recovery; try other passwords they may have used. |
| Copies fail with "disk full" | Uploads paused or offline while over the limit: resume / reconnect, or free space. |
| Slow | Compare with the Mac's internet (`networkQuality -s`): Cute Disk uses ~90 % of the connection. VPNs can cap it. |
| `._something` files | Normal on this kind of volume; they hold Finder tags and extended attributes. |

Useful commands: `"$CD" status | sync | pause | resume | gc | stop`. Settings live in
`~/Library/Application Support/Cute Disk/config.env`; don't edit `master.wrapped` or `index.sqlite`.

## Uninstall (only if asked)

Wait for **All synced**, then menu → **Stop Disk**, quit the app, turn it off in Login Items, and drag
`/Applications/Cute Disk.app` to the Trash. Local data: `~/Library/Application Support/Cute Disk`,
`~/Library/Caches/Cute Disk`, `~/Library/Logs/Cute Disk.log`, and the Keychain item "Cute Disk".
The channel keeps the encrypted data; deleting the channel deletes the disk for good. **Ask before
removing any of these.**

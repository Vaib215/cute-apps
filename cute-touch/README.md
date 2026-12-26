<p align="center">
  <img src="docs/icon.png" width="112" alt="Cute Touch icon">
</p>

<h1 align="center">Cute Touch</h1>

<p align="center">
  Tap the bezel of a MacBook that has no touchscreen.<br>
  A little pet in the menu bar shows you where.<br>
  Talk to it, and it uses your Mac for you.
</p>

<p align="center">
  <a href="https://github.com/Vaib215/cute-apps/releases"><img src="https://img.shields.io/badge/Download-DMG-3B2F2C?logo=apple&logoColor=white" alt="Download DMG"></a>
  <img src="https://img.shields.io/badge/macOS-26%2B-3B2F2C?logo=apple&logoColor=white" alt="macOS 26 or newer">
  <a href="https://github.com/sponsors/Vaib215"><img src="https://img.shields.io/badge/Sponsor-%E2%9D%A4-ea4aaa?logo=githubsponsors&logoColor=white" alt="Sponsor"></a>
</p>

<p align="center">
  <img src="docs/panel_glass.png" width="420" alt="The panel in Liquid Glass, under the pet">
</p>
<p align="center">
  <img src="docs/panel_dark.png" width="420" alt="The panel in the dark style">
</p>

## How it works

A MacBook has an ambient light sensor in the bezel, just right of the camera, which macOS uses for
auto-brightness. Cute Touch reads it about ten times a second. When your fingertip covers it the light
drops, and the pattern of covers becomes a gesture. Gestures need nothing else: no camera, no microphone.

## Features

**Gestures on the sensor**
- **Tap**, **double tap**, **triple tap** and **hold**, each set to whatever you like.
- Actions: open the panel, switch to the last app (a one-tap Cmd-Tab), play/pause, next/previous track,
  mute, lock screen, screenshot (full screen or an area, to the clipboard), open an app, run a Shortcut,
  or any shell command.
- **Sensitivity** Low / Medium / High, so a hand passing by doesn't count.
- **Dark rooms:** when there's no light to block, gestures pause and the sensor slows right down until
  the light comes back. Switching the lights off never counts as a hold.

**The pet**
- A cat, dog, bunny, panda, fox or bear sits in the menu bar right under the sensor, so you can find it.
  Drag it sideways to line it up.
- It blinks, its eyes go wide when your hand comes near, it hops when a gesture fires and it sleeps in
  the dark.
- **Click**, **double click** and **hold click** on it are gestures too.

<p align="center">
  <img src="docs/pets.png" width="560" alt="The six pets, awake and asleep, on dark and light menu bars">
</p>

**The panel**
- Hangs under the pet: your pinned apps and recent apps, with a dot under the ones that are open.
- Hover the pet to peek at it; click to keep it open.
- Hover an open app for **live previews of its windows**, like the Windows taskbar. Click one to bring
  that window forward.
- **Dark** or native **Liquid Glass**.

**Voice commands** (optional)
- Set any gesture to **Voice command** (double-clicking the pet is a good one), then just say what you
  want: *"turn on dark mode"*, *"message Sam on WhatsApp that I'm running late"*, *"what's using my
  CPU?"*, *"show me where the Bluetooth settings are"*.
- **You keep your Mac.** It works in the background: clicks and keys go straight to the window they're meant for, so your
  pointer, your keyboard and the app you're in stay yours. Say "open…" or "show me…" and it brings the app forward.
- **It knows what you're looking at** when you start talking, so "reply to this" just works, and it can act right away.
- **Say it or type it.** ⇧ Caps Lock (or "Type a request…" in the pet's menu) opens a small field instead of the mic.
- **Every click is sent once.** If it can't tell whether something worked, it looks; it never presses Send, Pay or
  Generate again by itself.
- **It asks before what you didn't ask for.** Sending, deleting and generating need your words to have asked for it; paying always
  needs a separate yes. This is checked by the app, not left to the model. Password managers are off limits.
- **"Done" needs proof.** A result is only shown when a line on the screen backs it up.
- The pet shows whether it's listening, working or speaking, and answers are written in an empty spot on your screen. Only questions
  are spoken, and you answer them out loud.
- **Interrupt any time:** speak while it works to change the plan, or say *"stop"* (or press Esc
  twice) to stop it.
- **Several things at once** (Claude Code): start with *"also…"* or *"meanwhile…"* while a task is running and a
  second one runs alongside it, with its own cursor colour.
- Follow-ups keep the conversation going: *"yes, send it"*, *"the second one"*.
- **It draws to explain:** *"explain photosynthesis by drawing"*, *"circle the number that dropped"*, *"show me a real one"*. Claude draws
  live, on a board or straight over your screen, with a pen, a laser pointer that fades, labels and real pictures, while Gemini talks you
  through it. *"Make it simpler"* changes the drawing; *"clear the drawing"*, "stop" or Esc twice removes it. Needs Gemini and Claude Code.
- **Two minds:** Google's Gemini Live hears you in real time, talks, and does one-step things itself. Anything bigger goes to Claude
  Sonnet 5.6 through your own [Claude Code](https://claude.com/claude-code), which is better at using apps. Both work through
  [cute-desktop](https://github.com/Vaib215/skills/tree/main/cute-desktop) and the same checks in the app.
- Without Claude Code, Gemini does it all; without a Gemini key (`~/.config/cute-touch/gemini.key`), Claude Haiku does, and there the
  checks are instructions to the model. `defaults write com.vaib215.cutetouch WorkerModel <model|none>` changes or turns off the partner.

**Settings**
- **Open at login** (on by default; it shows up under Login Items in System Settings).
- Every timing (double-tap window, hold length, hover delays, and so on) is a slider.
- Reset everything to defaults in one click.

<p align="center">
  <img src="docs/settings.png" width="360" alt="Settings">
</p>

## Requirements

- A MacBook with an ambient light sensor. Built and tested on an M1 MacBook Air; other Apple
  Silicon MacBooks should work the same way.
- macOS 26 (Tahoe) or newer, and the Xcode 26 command line tools (Swift 6.2+) to build it.
- For voice commands: [Claude Code](https://claude.com/claude-code), signed in (run `claude` once in
  Terminal), and the Xcode command line tools (`xcode-select --install`, for `python3`). The Mac's
  system voice sets how it sounds: pick a Siri voice in System Settings → Accessibility → Read & Speak.

## Tests

```sh
swiftc -parse-as-library brain.swift tests/braintest.swift -o build/braintest && build/braintest   # the safety rules
swiftc -parse-as-library gemini.swift hands.swift brain.swift worker.swift drawing.swift voice/Voice.swift tests/drawtest.swift -o build/drawtest && build/drawtest   # the drawing board
tests/bench.py <folder with "Cute Fixture.app"> now=<folder with ask and Contents/Helpers/cute-desktop>   # real requests, against
                                                    # the fixture app from skills/cute-desktop/tests
```

## Permissions

- **Screen Recording:** for window previews, the full-screen screenshot action, and voice commands
  that need to look at the screen.
- **Accessibility:** for the media-key actions, raising one specific window from a preview, and voice
  commands (to read and use your apps).
- **Microphone and Speech Recognition:** only for voice commands, and only while a voice session is
  open. Speech is turned into text on your Mac.
- **With Gemini,** your voice goes to Google while the mic is on, along with the text of the window in front when you start, the
  text of the windows it works in, and a screenshot when it needs to see one. There is no video of your screen. Google's terms for
  your API key apply. Tasks handed to Claude Sonnet send the task and the windows it works in to Anthropic, through your Claude Code account. Drawings send your
  request, and a screenshot if it draws over your screen; for pictures in a drawing, the search words go to Wikipedia.
- Without voice commands there's no network access and nothing leaves your Mac. With Claude Code, what you
  say (as text) and what the agent reads on screen go to Anthropic through your own Claude Code
  account, like any Claude Code session. A log of each voice session stays on your Mac in
  `~/Library/Logs/Cute Touch/voice`.

The pet and the panel are hidden from screenshots and screen sharing, so they never end up in your
captures.

## Install

1. Download `CuteTouch-<version>.dmg` from [Releases](https://github.com/Vaib215/cute-apps/releases),
   open it and drag **Cute Touch** to Applications.
2. Open it. The app isn't notarized by Apple (that needs a paid developer account), so macOS says it
   can't verify it: go to **System Settings → Privacy & Security** and click **Open Anyway** (once).
3. A pet appears in the menu bar. Tap just right of your camera, or click the pet, to open the panel.
   Its gear opens Settings.

## Build

```sh
./tools/make-signing-cert.sh   # once: a local signing identity, so permissions survive rebuilds
./build.sh                     # builds, installs to /Applications and starts at login
./build.sh app                 # only builds build/Cute Touch.app
./build.sh release             # build/CuteTouch-<version>.dmg (ad-hoc signed, for Releases)
```

Voice commands bundle `agent/` (the runner Cute Touch talks to) and cute-desktop, which the build
compiles from a [Vaib215/skills](https://github.com/Vaib215/skills) clone next to `cute-apps`, from
`$CUTE_DESKTOP_SRC`, or from a fresh clone in `build/`.

Open **Cute Touch** from Launchpad or Spotlight to see the panel. Open Settings with the ⚙︎ in the panel,
by right-clicking the pet, or with `"/Applications/Cute Touch.app/Contents/MacOS/CuteTouch" --settings`.
To stop it starting at login, switch off **Open at login** in Settings.

The light sensor is read through a private part of IOKit (`IOHIDEventSystemClient`), the same way
apps like Lunar read it. It needs no entitlement, but Apple could change it in a future macOS.

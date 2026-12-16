#!/bin/zsh
# Build Cute Disk.app (menu-bar app + the bundled cutedisk daemon).
#   ./build.sh            build, install to /Applications and (re)start the menu-bar app
#   ./build.sh install    build and install, but don't launch it
#   ./build.sh app        only build build/Cute Disk.app
#   ./build.sh release    ad-hoc signed build/CuteDisk-<version>.dmg for GitHub Releases
# CUTEDISK_SKIP_GO=1 skips the Go build (the app then reports "engine missing").
set -e
cd "${0:A:h}"
REPO="${0:A:h:h}"
NAME="Cute Disk"
ID=com.vaib215.cutedisk
EXE=CuteDisk
VERSION=1.0
MIN_OS=13.0
DEST="/Applications/$NAME.app"
# A stable signing identity keeps the Login Items approval (and notification permission) across
# rebuilds; ad-hoc signatures change every build. Create one with tools/make-signing-cert.sh, or
# the sibling Cute Touch's identity is used if it exists.
SIGN_ID="${CUTE_DISK_SIGN_ID:-Cute Disk Local Signing}"
if ! security find-identity -p codesigning | grep -q "\"$SIGN_ID\"" && [[ -z "$CUTE_DISK_SIGN_ID" ]]; then
    SIGN_ID="Cute Touch Local Signing"
fi

# Stage and sign the bundle in build/, then swap it in while the app is stopped: re-signing or
# rewriting a running app's bundle gets it killed with OS_REASON_CODESIGNING.
APP="build/$NAME.app"
rm -rf "$APP"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources" "$APP/Contents/Library/LaunchAgents"

cat > "$APP/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleIdentifier</key><string>$ID</string>
    <key>CFBundleName</key><string>$NAME</string>
    <key>CFBundleDisplayName</key><string>$NAME</string>
    <key>CFBundleExecutable</key><string>$EXE</string>
    <key>CFBundleIconFile</key><string>AppIcon</string>
    <key>CFBundlePackageType</key><string>APPL</string>
    <key>CFBundleShortVersionString</key><string>$VERSION</string>
    <key>CFBundleVersion</key><string>1</string>
    <key>LSMinimumSystemVersion</key><string>$MIN_OS</string>
    <key>LSUIElement</key><true/>
    <key>NSHumanReadableCopyright</key><string>Cute Disk: your Telegram channel as an encrypted disk.</string>
</dict>
</plist>
PLIST

if [[ ! -f build/AppIcon.icns || tools/icon.swift -nt build/AppIcon.icns ]]; then
    swiftc -parse-as-library tools/icon.swift -o build/icon
    build/icon build/icon_1024.png
    rm -rf build/AppIcon.iconset && mkdir build/AppIcon.iconset
    for s in 16 32 128 256 512; do
        sips -z $s $s build/icon_1024.png --out build/AppIcon.iconset/icon_${s}x${s}.png >/dev/null
        sips -z $((s*2)) $((s*2)) build/icon_1024.png --out build/AppIcon.iconset/icon_${s}x${s}@2x.png >/dev/null
    done
    iconutil -c icns build/AppIcon.iconset -o build/AppIcon.icns
fi
cp build/AppIcon.icns "$APP/Contents/Resources/AppIcon.icns"

# The daemon's LaunchAgent (SMAppService.agent): runs `cutedisk serve` at login and restarts it
# after a crash, but not after a clean exit (`cutedisk unmount`). launchd doesn't expand ~, so a
# local build writes the log path for this user; a release build leaves logging to the daemon.
LOG_KEYS=""
if [[ "$1" != release ]]; then
    LOG="$HOME/Library/Logs/$NAME.log"
    LOG_KEYS="<key>StandardOutPath</key><string>$LOG</string>
    <key>StandardErrorPath</key><string>$LOG</string>"
fi
# Legacy (1.0) SMAppService agent for the engine. The app no longer registers it (launchd pinned
# it to the engine's code hash, so updates broke it with EX_CONFIG); it stays in the bundle only
# so the app can unregister it once when migrating to the classic LaunchAgent (services.swift).
cat > "$APP/Contents/Library/LaunchAgents/$ID.daemon.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key><string>$ID.daemon</string>
    <key>BundleProgram</key><string>Contents/Resources/cutedisk</string>
    <key>ProgramArguments</key>
    <array>
        <string>Contents/Resources/cutedisk</string>
        <string>serve</string>
    </array>
    <key>RunAtLoad</key><true/>
    <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
    <key>ProcessType</key><string>Interactive</string>
    $LOG_KEYS
</dict>
</plist>
PLIST
plutil -lint -s "$APP/Contents/Library/LaunchAgents/$ID.daemon.plist"

# The daemon. While the Go side is unfinished the build may fail: warn and carry on without it,
# so the Swift app can still be built and tested (it shows "Cute Disk engine missing").
ENGINE="$PWD/$APP/Contents/Resources/cutedisk"
if [[ "$CUTEDISK_SKIP_GO" == 1 ]]; then
    print -P "%F{yellow}warning: CUTEDISK_SKIP_GO=1, building without the cutedisk daemon%f" >&2
elif ! command -v go >/dev/null; then
    print -P "%F{yellow}warning: no Go toolchain; building without the cutedisk daemon%f" >&2
elif ! (cd "$REPO" && go build -trimpath -o "$ENGINE" ./cmd/cutedisk); then
    rm -f "$ENGINE"
    print -P "%F{yellow}warning: go build ./cmd/cutedisk failed; building without the cutedisk daemon%f" >&2
fi

swiftc -O -target "$(uname -m)-apple-macos$MIN_OS" *.swift -o "$APP/Contents/MacOS/$EXE"

sign() {   # nested code first, then the bundle
    [[ -f "$ENGINE" ]] && codesign --force --sign "$1" --identifier "$ID.engine" "$ENGINE"
    codesign --force --sign "$1" "$APP"
}

if [[ "$1" == release ]]; then
    [[ -f "$ENGINE" ]] || print -P "%F{yellow}warning: this release has no daemon%f" >&2
    # Downloads can't use your local identity; ad-hoc it is (users approve it once in
    # System Settings → Privacy & Security → Open Anyway).
    sign -
    STAGE=build/dmg
    rm -rf "$STAGE" && mkdir -p "$STAGE"
    cp -R "$APP" "$STAGE/"
    ln -s /Applications "$STAGE/Applications"
    DMG="build/CuteDisk-$VERSION.dmg"
    rm -f "$DMG"
    hdiutil create -volname "$NAME" -srcfolder "$STAGE" -ov -format UDZO "$DMG" >/dev/null
    rm -rf "$STAGE"
    echo "$DMG"
    exit 0
elif security find-identity -p codesigning | grep -q "\"$SIGN_ID\""; then
    sign "$SIGN_ID"
else
    echo "note: no \"$SIGN_ID\" identity (tools/make-signing-cert.sh makes one); signing ad-hoc." >&2
    sign -
fi
[[ "$1" == app ]] && exit 0

# Swap the new bundle in. Quitting the menu-bar app doesn't touch the daemon, but launchd runs it
# from inside the bundle, so it is restarted below if its agent is loaded.
pkill -x "$EXE" 2>/dev/null || true
if [[ -d "$DEST" ]]; then
    rm -rf "$DEST.old"
    mv "$DEST" "$DEST.old"
fi
mv "$APP" "$DEST"
rm -rf "$DEST.old"
echo "Installed $DEST"
# Reopen the app if the engine is installed: at launch it notices the new build and restarts
# the engine on it (LoginService.refreshAfterUpdate).
if [[ -f "$HOME/Library/LaunchAgents/$ID.engine.plist" || "$1" != install ]]; then
    open -a "$DEST"   # the app restarts the engine when it sees a new build
fi

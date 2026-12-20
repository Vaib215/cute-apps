#!/bin/zsh
# Build the voice engine test harness: voice/build/cute-voice
# An Info.plist with the mic usage string is embedded in the binary so macOS TCC can prompt for it.
set -e
cd "${0:A:h}"
mkdir -p build
cat > build/Info.plist <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleIdentifier</key><string>com.vaib215.cutetouch.voice-cli</string>
    <key>CFBundleName</key><string>cute-voice</string>
    <key>NSMicrophoneUsageDescription</key><string>Cute Voice listens for your voice commands.</string>
    <key>NSSpeechRecognitionUsageDescription</key><string>Cute Voice transcribes your voice commands on device.</string>
</dict>
</plist>
PLIST
swiftc -O -swift-version 5 Voice.swift cli.swift -o build/cute-voice \
    -Xlinker -sectcreate -Xlinker __TEXT -Xlinker __info_plist -Xlinker build/Info.plist
echo "built voice/build/cute-voice"

// cli.swift: test harness for VoiceEngine. Prints one JSON line per VoiceEvent.
//   cute-voice listen [--seconds N] [--locale L]... [--say "text"]
//   cute-voice file <audio-file> [--locale L]... [--fast] [--lead S] [--say "text"]
//   cute-voice say "text"
//   cute-voice voices
// --locale may repeat or be comma-separated (default: the engine default, en-IN + hi-IN).

import Foundation
import AVFoundation

@main
struct CuteVoiceCLI {
    nonisolated(unsafe) static var t0 = DispatchTime.now().uptimeNanoseconds

    static func ms() -> Int { Int((DispatchTime.now().uptimeNanoseconds - t0) / 1_000_000) }

    static func print(event e: VoiceEvent, engine: VoiceEngine, showAudio: Bool) {
        var d: [String: Any] = ["t_ms": ms()]
        if showAudio { d["audio_ms"] = Int(engine.audioClockMs) }
        switch e {
        case .listening: d["event"] = "listening"
        case .speechStarted: d["event"] = "speechStarted"
        case .partial(let s): d["event"] = "partial"; d["text"] = s
        case .final(let s): d["event"] = "final"; d["text"] = s
        case .stopWord(let s): d["event"] = "stopWord"; d["text"] = s
        case .bargeIn: d["event"] = "bargeIn"
        case .speakingStarted: d["event"] = "speakingStarted"
        case .speakingFinished: d["event"] = "speakingFinished"
        case .error(let s): d["event"] = "error"; d["text"] = s
        }
        line(d)
    }

    static func line(_ d: [String: Any]) {
        if let data = try? JSONSerialization.data(withJSONObject: d, options: [.sortedKeys, .withoutEscapingSlashes]),
           let s = String(data: data, encoding: .utf8) {
            Swift.print(s)
            fflush(stdout)
        }
    }

    static func usage() -> Never {
        FileHandle.standardError.write("""
        usage:
          cute-voice listen [--seconds N] [--locale L]... [--say "text"]
          cute-voice file <audio-file> [--locale L]... [--fast] [--lead S] [--say "text"]
          cute-voice say "text"
          cute-voice voices        (installed en/hi voices; env CUTE_VOICE_ID / CUTE_VOICE_SYSTEM=1 override)

        """.data(using: .utf8)!)
        exit(2)
    }

    static func main() async {
        var args = Array(CommandLine.arguments.dropFirst())
        guard !args.isEmpty else { usage() }
        let cmd = args.removeFirst()

        var seconds: Double = 10
        var locales: [String] = []
        var sayText: String?
        var fast = false
        var lead: Double?
        var context: [String]?
        var noFast = false
        var positional: [String] = []
        var i = 0
        while i < args.count {
            let a = args[i]
            func next() -> String { i += 1; guard i < args.count else { usage() }; return args[i] }
            switch a {
            case "--seconds": seconds = Double(next()) ?? seconds
            case "--locale": locales += next().split(separator: ",").map(String.init)
            case "--say": sayText = next()
            case "--fast": fast = true
            case "--lead": lead = Double(next())
            case "--context": context = next().split(separator: ",").map(String.init)
            case "--no-fast": noFast = true
            default: positional.append(a)
            }
            i += 1
        }

        let engine = locales.isEmpty ? VoiceEngine() : VoiceEngine(localeIDs: locales)
        if let c = context { engine.contextualStrings = c }
        if noFast { engine.useFastLane = false }
        let showAudio = cmd == "file"
        var spoke = false, finishedSpeaking = false
        engine.onEvent = { e in
            if case .speakingFinished = e { finishedSpeaking = true }
            print(event: e, engine: engine, showAudio: showAudio)
        }
        t0 = DispatchTime.now().uptimeNanoseconds
        line(["t_ms": 0, "event": "info", "text": "locales=\(engine.localeIDs) primary=\(engine.primaryLocaleID)"])

        switch cmd {
        case "listen":
            do { try await engine.start() } catch {
                line(["t_ms": ms(), "event": "error", "text": "start failed: \(error.localizedDescription)"])
                exit(1)
            }
            if let s = sayText { engine.speak(s) }
            try? await Task.sleep(nanoseconds: UInt64(seconds * 1e9))
            engine.stop()

        case "file":
            guard let path = positional.first else { usage() }
            let url = URL(fileURLWithPath: path)
            if let s = sayText {
                engine.speak(s); spoke = true
            }
            do {
                try await engine.runFile(url, realtime: !fast, leadIn: lead ?? (sayText == nil ? 0.5 : 1.5))
            } catch {
                line(["t_ms": ms(), "event": "error", "text": "file failed: \(error.localizedDescription)"])
                exit(1)
            }
            if spoke { engine.stopSpeaking() }

        case "voices":
            let en = VoiceEngine.voiceChoice(for: "bhai spotify khol de")
            let hi = VoiceEngine.voiceChoice(for: "भाई स्पॉटिफाई खोल दे")
            let voices = AVSpeechSynthesisVoice.speechVoices()
                .filter { $0.language.hasPrefix("en") || $0.language.hasPrefix("hi") }
                .sorted { ($0.language, -$0.quality.rawValue, $0.name) < ($1.language, -$1.quality.rawValue, $1.name) }
            for v in voices {
                var d: [String: Any] = ["id": v.identifier, "name": v.name, "lang": v.language,
                                        "quality": VoiceEngine.qualityName(v.quality)]
                if v.identifier == en.voice?.identifier { d["chosen_for"] = "romanized" }
                if v.identifier == hi.voice?.identifier { d["chosen_for"] = (d["chosen_for"] as? String).map { $0 + "+devanagari" } ?? "devanagari" }
                line(d)
            }
            _ = hi
            line(["tts_path": VoiceEngine.useSystemVoice
                    ? "system voice: NSSpeechSynthesizer default = System Settings > Accessibility > Spoken Content voice (e.g. Siri); not listed above"
                    : "AVSpeechSynthesizer \(en.voice?.identifier ?? "default")"])
            line(["fallback_avspeech_voice": en.voice?.identifier ?? "default", "reason": en.reason])
            exit(0)

        case "say":
            let text = positional.joined(separator: " ")
            guard !text.isEmpty else { usage() }
            engine.speak(text)
            let deadline = Date().addingTimeInterval(60)
            while !finishedSpeaking && Date() < deadline {
                try? await Task.sleep(nanoseconds: 50_000_000)
            }

        default:
            usage()
        }
        try? await Task.sleep(nanoseconds: 200_000_000)
        exit(0)
    }
}

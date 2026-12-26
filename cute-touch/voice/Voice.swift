// Voice.swift: Cute Touch voice engine.
//
// Mic (echo-cancelled via AVAudioEngine voice processing) -> energy VAD -> Apple SpeechAnalyzer
// (SpeechTranscriber, live volatile results) -> partial / final / stop-word events.
// TTS (AVSpeechSynthesizer) is rendered to buffers and played through the SAME voice-processing
// engine, so the echo canceller has it as a reference and the engine doesn't hear itself.
// Barge-in: when the VAD hears the user while we speak, TTS is cut at once and .bargeIn is sent.
//
// No top-level code: this file is compiled together with the app's other .swift files.
// Every helper type is nested inside VoiceEngine to keep the app's namespace clean.

import Foundation
import AVFoundation
import Speech
import CoreAudio
import CoreMedia
import AppKit

enum VoiceEvent {
    case listening                 // mic + recognizer running
    case speechStarted             // the user started talking (voice activity detected)
    case partial(String)           // live, volatile transcript of the current utterance
    case final(String)             // finished utterance (after ~0.7 s of silence)
    case stopWord(String)          // a stop word heard (canonical form), fired early from partials
    case bargeIn                   // the user talked while we were speaking; TTS was already cut off
    case speakingStarted, speakingFinished
    case error(String)
}

final class VoiceEngine: @unchecked Sendable {

    // MARK: Public API

    /// Always called on the main queue.
    var onEvent: ((VoiceEvent) -> Void)?

    /// Canonical stop words. Matching is on normalized text (lowercase, punctuation stripped, whole
    /// words). Spelling variants and Devanagari forms are in `stopWordVariants`.
    nonisolated(unsafe) static var stopWords: [String] =
        ["stop", "ruko", "ruk ja", "ruk jao", "bas", "cancel", "chhodo", "rehne do", "band karo", "wait"]

    /// Extra spoken/written forms -> canonical stop word. Covers ASR spellings and Devanagari.
    nonisolated(unsafe) static var stopWordVariants: [String: String] = [
        "ruku": "ruko", "rukho": "ruko", "rukko": "ruko", "रुको": "ruko", "रुकिए": "ruko", "रुकिये": "ruko",
        "ruk jaa": "ruk ja", "रुक जा": "ruk ja",
        "ruk jaao": "ruk jao", "ruk jaaon": "ruk jao", "रुक जाओ": "ruk jao",
        "बस": "bas", "bass": "bas",
        "कैंसल": "cancel", "कैंसिल": "cancel", "cancel it": "cancel",
        "chodo": "chhodo", "chhoddo": "chhodo", "छोड़ो": "chhodo", "छोडो": "chhodo",
        "rehne de": "rehne do", "rahne do": "rehne do", "rahne de": "rehne do", "रहने दो": "rehne do", "रहने दे": "rehne do",
        "bandh karo": "band karo", "बंद करो": "band karo", "बन्द करो": "band karo",
        "स्टॉप": "stop", "स्टोप": "stop", "वेट": "wait",
    ]

    /// Locales requested at init.
    let localeIDs: [String]
    /// The transcriber whose text is used for partial/final. hi-IN when present: on this Mac's tests
    /// it transcribes Hinglish romanized and English as well as en-IN does. Other locales only
    /// contribute stop words (and a fallback transcript if the primary heard nothing).
    var primaryLocaleID: String

    // Tunables (set before start()).
    var finalSilence: Double = 0.7          // s of silence that ends an utterance
    var noiseTimeout: Double = 1.5          // s of silence after VAD onset with no text -> drop as noise
    var vadMarginDB: Float = 12             // threshold above the tracked noise floor
    var vadMinDB: Float = -58               // absolute minimum threshold (dBFS)
    var vadSpeakingExtraDB: Float = 8       // extra margin while TTS plays (residual echo)
    var bargeInSustain: Double = 0.25       // s of voiced audio needed (while speaking) before barge-in
    var prerollSeconds: Double = 0.5        // audio kept before VAD onset and fed to the recognizer
    /// Feed the recognizer only while the VAD says someone is talking (low idle CPU).
    var gateRecognizerOnVAD = true
    /// Run a DictationTranscriber in the first English locale for fast partials and stop words.
    var useFastLane = true
    /// Extra vocabulary hints (app names etc.). Stop words are always added.
    var contextualStrings: [String] = ["WhatsApp", "CRED", "Spotify", "YouTube", "Chrome", "Safari", "Finder"]

    var isSpeaking: Bool { ttsLock.lock(); defer { ttsLock.unlock() }; return ttsSpeaking }

    /// True when the mic runs with voice processing (echo cancellation). If it couldn't be enabled
    /// the engine falls back to the raw mic and raises the barge-in threshold while speaking.
    var echoCancellationActive: Bool { flagLock.lock(); defer { flagLock.unlock() }; return _echoCancelled }

    /// Audio position (ms) of the last processed input sample. For test harnesses.
    var audioClockMs: Double { clockLock.lock(); defer { clockLock.unlock() }; return clockMs }

    init(localeIDs: [String] = ["en-IN", "hi-IN"]) {
        self.localeIDs = localeIDs.isEmpty ? ["hi-IN"] : localeIDs
        self.primaryLocaleID = self.localeIDs.contains("hi-IN") ? "hi-IN" : self.localeIDs[0]
        if Self.useSystemVoice {
            let t = systemTTS
            ttsRenderQ.async {
                let t0 = Date()
                t.warmUp()
                Self.log(String(format: "system voice warmed up in %.2f s", Date().timeIntervalSince(t0)))
            }
        }
    }

    deinit {
        // Minimal, non-blocking teardown (deinit may run on one of our own queues).
        engine?.inputNode.removeTap(onBus: 0)
        engine?.stop()
        outEngine?.stop()
        for l in lanes { l.cont.finish(); l.task?.cancel() }
    }

    /// Open the mic (voice processing on) and start live transcription.
    /// The mic opens first and its audio is held until the recognizer has loaded (0.2-1.2 s), so the
    /// first words aren't lost. A stop() on the way ends this quietly; only real failures throw.
    func start() async throws {
        guard let session = beginSession() else { return }
        do {
            try await Self.requestMicAccess()
            try await onAudioQ {
                // stop() closes the mic on this queue too, so it can't be opened behind its back.
                guard self.isCurrent(session) else { return }
                self.stateQ.sync { self.held = []; self.heldDur = 0 }
                try self.startAudioEngine()
                self.installDeviceListeners()
            }
            guard isCurrent(session) else { return }
            try await loadRecognizer()
            stateQ.sync {
                guard self.isCurrent(session) else { return }
                self.releaseHeld()
                self.emit(.listening)
            }
        } catch {
            // Already stopped (or started again): nobody is waiting for this one's error.
            guard isCurrent(session) else { return }
            stop()
            throw error
        }
    }

    /// Close mic + recognizer. Also cuts any TTS that plays through the mic engine.
    /// Non-blocking: the engine is torn down on a background queue (a later start() waits for it).
    func stop() {
        endSession()
        stateQ.async { self.held = nil }
        stopSpeaking()
        audioQ.async {
            self.removeDeviceListeners()
            self.teardownAudioEngine()
        }
        stopRecognizer()
    }

    /// Speak `text`. Replaces anything currently being spoken. Cut off at once if the user talks.
    func speak(_ text: String) {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return }
        stopSpeaking()
        let useSystem = Self.useSystemVoice
        if Self.debug {   // voiceChoice lists every installed voice (~0.1 s): only look it up when it is logged
            let choice = Self.voiceChoice(for: trimmed)
            Self.log("tts: \(useSystem ? "system voice (NSSpeechSynthesizer)" : "AVSpeech \(choice.voice?.identifier ?? "default") (\(choice.reason))")")
        }

        let words = Self.echoWords(trimmed)
        let stops = Self.stopWordsIn(trimmed)
        ttsLock.lock()
        ttsGen &+= 1
        let gen = ttsGen
        ttsSpeaking = true
        ttsStartedEmitted = false
        ttsText = trimmed
        ttsWords = words
        ttsStopWords = stops
        ttsLock.unlock()

        if useSystem {
            // Render sentence by sentence with the system (Siri) voice while earlier ones play.
            ttsRenderQ.async { self.renderSystemSpeech(Self.speechChunks(trimmed), gen: gen) }
        }
        audioQ.async {
            // Give a freshly started voice-processing engine ~0.6 s to settle before we talk.
            if self.engine != nil {
                let since = Double(DispatchTime.now().uptimeNanoseconds &- self.engineStartedAt) / 1e9
                if since < 0.6 { Thread.sleep(forTimeInterval: 0.6 - since) }
            }
            guard let player = self.playbackPlayer() else {
                self.finishSpeaking(gen: gen)
                self.emit(.error("TTS: no audio output"))
                return
            }
            self.ttsLock.lock()
            let alive = self.ttsGen == gen
            self.ttsPlayer = player
            self.ttsLock.unlock()
            guard alive, !useSystem else { return }
            self.speakWithAVSpeech(trimmed, gen: gen)
        }
    }

    /// audioQ. Fallback TTS: AVSpeechSynthesizer rendered into the same player.
    private func speakWithAVSpeech(_ text: String, gen: Int) {
        let utterance = AVSpeechUtterance(string: text)
        utterance.voice = Self.voice(for: text)
        utterance.prefersAssistiveTechnologySettings = false
        synth.write(utterance) { [weak self] buffer in
            self?.ttsBuffer(buffer, gen: gen)
        }
    }

    /// The system voice path is the default; env CUTE_VOICE_SYSTEM=0 or UserDefaults
    /// UseSystemVoice=false disable it, and a forced VoiceIdentifier/CUTE_VOICE_ID uses AVSpeech.
    static var useSystemVoice: Bool {
        let env = ProcessInfo.processInfo.environment
        if let id = env["CUTE_VOICE_ID"] ?? UserDefaults.standard.string(forKey: "VoiceIdentifier"), !id.isEmpty,
           AVSpeechSynthesisVoice(identifier: id) != nil { return false }
        if let v = env["CUTE_VOICE_SYSTEM"] { return v != "0" }
        if UserDefaults.standard.object(forKey: "UseSystemVoice") != nil { return UserDefaults.standard.bool(forKey: "UseSystemVoice") }
        return true
    }

    /// Split text into speakable chunks: sentences, long ones at commas, and a short first chunk so
    /// the first audio starts quickly (render time grows with length, ~0.2 s per spoken second).
    static func speechChunks(_ text: String) -> [String] {
        var sentences: [String] = []
        var cur = ""
        let chars = Array(text)
        for (i, c) in chars.enumerated() {
            cur.append(c)
            let enders: Set<Character> = [".", "!", "?", ";", "\n", "।"]
            if enders.contains(c) && (i + 1 == chars.count || chars[i + 1].isWhitespace) {
                let t = cur.trimmingCharacters(in: .whitespacesAndNewlines)
                if !t.isEmpty { sentences.append(t) }
                cur = ""
            }
        }
        let tail = cur.trimmingCharacters(in: .whitespacesAndNewlines)
        if !tail.isEmpty { sentences.append(tail) }
        var out: [String] = []
        for (i, sent) in sentences.enumerated() {
            let first = i == 0 && out.isEmpty
            // Chunk sizes grow so each chunk plays longer than the next one takes to render.
            var limit = first ? 40 : (out.count == 1 ? 100 : 160)
            var rest = sent
            while rest.count > limit {
                let head = String(rest.prefix(limit))
                func at(_ minPos: Int, _ f: (String) -> String.Index?) -> String.Index? {
                    guard let i = f(head), head.distance(from: head.startIndex, to: i) >= minPos else { return nil }
                    return i
                }
                let comma: (String) -> String.Index? = { h in h.lastIndex(of: ",").map { h.index(after: $0) } }
                let conj: (String) -> String.Index? = { h in
                    for c in [" and ", " then ", " but ", " so ", " because ", " while "] {
                        if let r = h.range(of: c, options: .backwards) { return r.lowerBound }
                    }
                    return nil
                }
                var cutAt = at(15, comma) ?? at(15, conj)
                if cutAt == nil && out.isEmpty { cutAt = at(3, comma) }
                guard let c = cutAt else { break }
                let off = head.distance(from: head.startIndex, to: c)
                let idx = rest.index(rest.startIndex, offsetBy: off)
                out.append(String(rest[..<idx]).trimmingCharacters(in: .whitespaces))
                rest = String(rest[idx...]).trimmingCharacters(in: .whitespaces)
                limit = out.count == 1 ? 100 : 160
            }
            if !rest.isEmpty { out.append(rest) }
        }
        return out
    }

    /// ttsRenderQ. Renders each chunk with NSSpeechSynthesizer's default voice (the user's system
    /// voice, e.g. Siri; the same voice `say` uses) to a temp AIFF and queues it on the player.
    /// Falls back to AVSpeechSynthesizer for the rest if a chunk fails.
    private func renderSystemSpeech(_ chunks: [String], gen: Int) {
        func alive() -> Bool { ttsLock.lock(); defer { ttsLock.unlock() }; return ttsGen == gen && ttsSpeaking }
        for (i, chunk) in chunks.enumerated() {
            guard alive() else { return }
            let t0 = DispatchTime.now().uptimeNanoseconds
            // Retry with the same (Siri) voice: in-process once more, then via `say -o`. Switching to a
            // different voice mid-reply sounds broken, so AVSpeech is only the very last resort.
            guard let pcm = systemTTS.render(chunk, cancelled: { !alive() })
                    ?? (alive() ? systemTTS.render(chunk, cancelled: { !alive() }) : nil)
                    ?? (alive() ? Self.renderWithSay(chunk) : nil) else {
                guard alive() else { return }
                Self.log("system voice failed on chunk \(i); falling back to AVSpeechSynthesizer")
                let rest = chunks[i...].joined(separator: " ")
                audioQ.async { if alive() { self.speakWithAVSpeech(rest, gen: gen) } }
                return
            }
            Self.log(String(format: "tts chunk %d rendered in %.2f s (%.2f s audio): %@", i,
                            Double(DispatchTime.now().uptimeNanoseconds - t0) / 1e9,
                            Double(pcm.frameLength) / pcm.format.sampleRate, chunk))
            audioQ.async { self.ttsBuffer(pcm, gen: gen) }
        }
        let end = AVAudioPCMBuffer(pcmFormat: Self.ttsFormat, frameCapacity: 1)!
        audioQ.async { self.ttsBuffer(end, gen: gen) }
    }

    /// Same system voice through /usr/bin/say (separate process, so immune to in-process hiccups).
    static func renderWithSay(_ text: String) -> AVAudioPCMBuffer? {
        let url = URL(fileURLWithPath: NSTemporaryDirectory()).appendingPathComponent("cute-voice-say-\(UUID().uuidString).aiff")
        defer { try? FileManager.default.removeItem(at: url) }
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/usr/bin/say")
        p.arguments = ["-o", url.path, text]
        do { try p.run() } catch { return nil }
        p.waitUntilExit()
        guard p.terminationStatus == 0, let file = try? AVAudioFile(forReading: url), file.length > 0,
              let buf = AVAudioPCMBuffer(pcmFormat: file.processingFormat, frameCapacity: AVAudioFrameCount(file.length)),
              (try? file.read(into: buf)) != nil else { return nil }
        log("tts: rendered with say -o")
        return buf
    }

    /// In-process wrapper around NSSpeechSynthesizer(voice: nil). The voice stays loaded between
    /// chunks, which makes it ~2x faster than spawning `say -o` per sentence.
    private final class SystemTTS {
        /// One synthesizer + delegate per request: didFinishSpeaking can arrive late (or, while the
        /// mic engine runs, not at all), and must never be mistaken for a later request's.
        private final class Request: NSObject, NSSpeechSynthesizerDelegate {
            var done = false
            private let doneSignal = DispatchSemaphore(value: 0)
            func speechSynthesizer(_ sender: NSSpeechSynthesizer, didFinishSpeaking finishedSpeaking: Bool) {
                done = true
                doneSignal.signal()
            }

            /// Sleep up to 10 ms, less if the callback arrives. It is always delivered on the main thread, so
            /// only there must the run loop be pumped; on a queue's thread run() returns at once and would spin.
            func waitBriefly() {
                if Thread.isMainThread {
                    RunLoop.current.run(mode: .default, before: Date().addingTimeInterval(0.01))
                } else {
                    _ = doneSignal.wait(timeout: .now() + 0.01)
                }
            }
        }
        private var retired: [(NSSpeechSynthesizer, Request)] = []   // stopped ones, kept until their callback

        /// Load the voice so the first real sentence renders fast.
        func warmUp() { _ = render("Okay.", cancelled: { false }) }

        /// Blocking; call on one serial queue only.
        func render(_ text: String, cancelled: () -> Bool) -> AVAudioPCMBuffer? {
            retired.removeAll { $0.1.done }
            if retired.count > 4 { retired.removeFirst(retired.count - 4) }
            guard let synth = NSSpeechSynthesizer(voice: nil) else { return nil }
            let req = Request()
            synth.delegate = req
            defer { if !req.done { synth.stopSpeaking(); retired.append((synth, req)) } }
            let url = URL(fileURLWithPath: NSTemporaryDirectory())
                .appendingPathComponent("cute-voice-\(UUID().uuidString).aiff")
            defer { try? FileManager.default.removeItem(at: url) }
            guard synth.startSpeaking(text, to: url) else { return nil }
            var finished: Bool { req.done }
            let deadline = Date().addingTimeInterval(15)
            // Completion normally comes via the delegate. While an AVAudioEngine has the mic open,
            // that callback never arrives (file complete, isSpeaking stuck at true), so also treat
            // "file stopped growing for 150 ms after audio data began" as done.
            let start = Date()
            var lastSize = -1, firstSize = -1, stableSince = Date()
            var stable = false
            while !finished && Date() < deadline {
                if cancelled() { return nil }
                req.waitBriefly()
                let size = (try? FileManager.default.attributesOfItem(atPath: url.path)[.size] as? Int) ?? 0
                if size > 0 && firstSize < 0 { firstSize = size }
                if size != lastSize { lastSize = size; stableSince = Date() }
                else if firstSize > 0 && size > firstSize && Date().timeIntervalSince(stableSince) > 0.15 { stable = true; break }
            }
            VoiceEngine.log(String(format: "render done via %@ in %.2f s", finished ? "delegate" : (stable ? "size-stable" : "timeout"),
                                   Date().timeIntervalSince(start)))
            guard finished || stable else { return nil }
            guard let file = try? AVAudioFile(forReading: url), file.length > 0,
                  let buf = AVAudioPCMBuffer(pcmFormat: file.processingFormat, frameCapacity: AVAudioFrameCount(file.length)),
                  (try? file.read(into: buf)) != nil, buf.frameLength > 0 else { return nil }
            return buf
        }
    }

    func stopSpeaking() {
        ttsLock.lock()
        let was = ttsSpeaking
        let audible = was && ttsStartedEmitted
        ttsGen &+= 1
        ttsSpeaking = false
        ttsStartedEmitted = false
        let player = ttsPlayer
        if audible { echoHoldUntil = DispatchTime.now().uptimeNanoseconds + 300_000_000 }
        ttsLock.unlock()
        if was {
            synth.stopSpeaking(at: .immediate)
            player?.stop()
            if audible { emit(.speakingFinished) }
            scheduleOutputEngineIdleStop()
        }
    }

    /// Run the same VAD / transcription / stop-word pipeline on an audio file instead of the mic.
    /// `realtime` paces the input like a live mic. `leadIn` seconds of silence are fed first;
    /// 2 s of silence are appended so the final fires. Returns when the last utterance is final.
    func runFile(_ url: URL, realtime: Bool = true, leadIn: Double = 0.5) async throws {
        if wantListening { throw VoiceError("runFile is not available while the mic is listening") }
        let file = try AVAudioFile(forReading: url)
        try await startRecognizer()
        let sr = file.processingFormat.sampleRate
        let chunk = AVAudioFrameCount(sr * 0.02)
        guard let readBuf = AVAudioPCMBuffer(pcmFormat: file.processingFormat, frameCapacity: chunk),
              let mono = AVAudioFormat(standardFormatWithSampleRate: sr, channels: 1) else {
            throw VoiceError("cannot allocate buffers")
        }
        let t0 = DispatchTime.now().uptimeNanoseconds
        var fed = 0.0
        func pace() async {
            guard realtime else { return }
            let target = t0 + UInt64(fed * 1e9)
            let now = DispatchTime.now().uptimeNanoseconds
            if target > now { try? await Task.sleep(nanoseconds: target - now) }
        }
        func feedSilence(_ seconds: Double) async {
            var left = Int(seconds * sr)
            while left > 0 {
                let n = min(Int(chunk), left)
                guard let b = AVAudioPCMBuffer(pcmFormat: mono, frameCapacity: AVAudioFrameCount(n)) else { return }
                b.frameLength = AVAudioFrameCount(n)
                memset(b.floatChannelData![0], 0, n * 4)
                stateQ.async { self.ingest(b) }
                fed += Double(n) / sr
                left -= n
                await pace()
            }
        }
        await feedSilence(leadIn)
        while file.framePosition < file.length {
            try file.read(into: readBuf, frameCount: chunk)
            guard let b = Self.extractMono(readBuf, format: mono) else { break }
            stateQ.async { self.ingest(b) }
            fed += Double(b.frameLength) / sr
            await pace()
        }
        await feedSilence(2.0)
        // Wait (max 5 s) for the pipeline to drain and the last utterance to be finalized.
        for _ in 0..<100 {
            let idle = stateQ.sync { self.uState == .idle }
            if idle { break }
            if !realtime { await feedSilence(0.1) } else { try? await Task.sleep(nanoseconds: 50_000_000) }
        }
        try? await Task.sleep(nanoseconds: 100_000_000)
        stopRecognizer()
    }

    // MARK: - Internals: types

    struct VoiceError: LocalizedError {
        let message: String
        init(_ m: String) { message = m }
        var errorDescription: String? { message }
    }

    private struct Run { let start: Double; let text: String }

    /// Per-transcriber text state, times are on the analyzer timeline (seconds of audio fed).
    private final class TrState {
        let localeID: String
        let fast: Bool
        var finals: [[Run]] = []
        var volatile: [Run] = []
        var lastVolatile: [Run] = []   // survives finalization; see completeFinalize
        init(_ id: String, fast: Bool) { localeID = id; self.fast = fast }

        func hasVolatile(before t: Double) -> Bool { volatile.contains { $0.start < t } }

        func apply(runs: [Run], isFinal: Bool, rangeEnd: Double) {
            if isFinal {
                finals.append(runs)
                volatile.removeAll { $0.start < rangeEnd }
            } else {
                volatile = runs
                lastVolatile = runs
            }
        }

        func text(from: Double, to: Double = .infinity, lastVolatileOnly: Bool = false) -> String {
            var parts: [String] = []
            for res in lastVolatileOnly ? [lastVolatile] : finals + [volatile] {
                let s = res.filter { $0.start >= from - 0.02 && $0.start < to }.map(\.text).joined()
                let t = s.trimmingCharacters(in: .whitespacesAndNewlines)
                if !t.isEmpty { parts.append(t) }
            }
            let joined = parts.joined(separator: " ")
                .split(whereSeparator: { $0 == " " || $0 == "\n" }).joined(separator: " ")
            // Drop leading punctuation the recognizer sometimes emits at a segment start (". And go").
            return String(joined.drop { !$0.isLetter && !$0.isNumber })
        }

        func prune(before t: Double) {
            finals.removeAll { res in (res.last?.start ?? 0) < t - 10 }
        }
    }

    /// Energy VAD on 10 ms frames of high-passed, echo-cancelled input.
    private struct EnergyVAD {
        var floorDB: Float = -60
        var hpX: Float = 0, hpY: Float = 0
        var hist = [Bool](repeating: false, count: 10)
        var hIdx = 0
        var count = 0
        var inSpeech = false
        var warmup = 40            // frames (~400 ms) of fast floor adaptation, no onsets
        var lastDB: Float = -120

        /// Returns (voiced, onset) for one frame.
        mutating func frame(_ p: UnsafePointer<Float>, _ n: Int, sr: Double,
                            margin: Float, minDB: Float, extra: Float, speaking: Bool) -> (Bool, Bool) {
            let a = Float(1.0 / (1.0 + 2.0 * Double.pi * 100.0 / sr)) // ~100 Hz high-pass
            var sum: Float = 0
            for i in 0..<n {
                let x = p[i]
                let y = a * (hpY + x - hpX)
                hpX = x; hpY = y
                sum += y * y
            }
            let db = 10 * log10f(sum / Float(max(n, 1)) + 1e-12)
            lastDB = db
            if warmup > 0 {
                // Fresh mic (voice processing / AGC settling): learn the floor, report nothing.
                warmup -= 1
                floorDB = min(max(floorDB + (db - floorDB) * 0.3, -90), -40)
                return (false, false)
            }
            let on = max(floorDB + margin, minDB) + extra
            let voiced = db > on || (inSpeech && db > on - 4)
            if !voiced && !speaking {
                // Track the noise floor (frozen while we speak, so echo can't raise it): fall fast, rise slowly (~2 dB/s).
                if db < floorDB { floorDB += (db - floorDB) * 0.2 } else { floorDB += min(db - floorDB, 0.02) }
                floorDB = min(max(floorDB, -90), -40)
            }
            if hist[hIdx] { count -= 1 }
            hist[hIdx] = voiced
            if voiced { count += 1 }
            hIdx = (hIdx + 1) % hist.count
            var onset = false
            let need = speaking ? 7 : 5
            if !inSpeech && count >= need { inSpeech = true; onset = true }
            else if inSpeech && count == 0 { inSpeech = false }
            return (voiced && inSpeech, onset)
        }
    }

    /// idle -> active (user utterance) -> finalizing -> idle. While we speak, VAD onsets go to
    /// .candidate first and only become an utterance once confirmed (see evaluateCandidate).
    private enum UState { case idle, candidate, active, finalizing }

    // MARK: - Internals: state

    private let stateQ = DispatchQueue(label: "cute.voice.state", qos: .userInteractive)
    private let audioQ = DispatchQueue(label: "cute.voice.audio", qos: .userInitiated)

    // Recognizer (stateQ, except setup in startRecognizer)
    private var lanes: [Lane] = []
    private var primaryIdx = 0
    private var fastIdx: Int?
    private var analyzerFormat: AVAudioFormat?
    private var converter: AVAudioConverter?
    private var converterInFormat: AVAudioFormat?
    private var recognizerGen = 0
    private var recognizerRestarts = 0

    // Pipeline state (stateQ)
    private var vad = EnergyVAD()
    private var inputClock: Double = 0           // seconds of input audio processed (survives device changes)
    private var analyzerFed: Double = 0          // seconds fed to the analyzer
    private var preroll: [AVAudioPCMBuffer] = []
    private var prerollDur: Double = 0
    private var held: [AVAudioPCMBuffer]?        // mic audio waiting for the recognizer to load; nil = live
    private var heldDur: Double = 0
    private static let maxHeld: Double = 15      // s; about 3 MB
    private var catchUpUntil: Double = 0         // input-clock seconds; see releaseHeld
    private var uState: UState = .idle
    private var cut: Double = 0                  // analyzer time where the current utterance starts
    private var cutCandidate: Double = 0
    private var lastVoiced: Double = -.infinity           // input-clock seconds
    private var utteranceStart: Double = 0
    private var stopFired = false
    private var lastPartial = ""
    private var finalizeToken = 0
    private var candidateVoiced = 0                // voiced 10 ms frames since candidate start
    private var candidateVoicedUnguarded = 0       // ... counted after our speech + echo tail ended
    private var candidateStart: Double = 0
    private var meterMax: Float = -120             // debug level meter
    private var meterT: Double = 0

    private let clockLock = NSLock()
    private var clockMs: Double = 0

    // Audio engine (audioQ)
    private var engine: AVAudioEngine?
    private var enginePlayer: AVAudioPlayerNode?
    private var engineStartedAt: UInt64 = 0
    private var outEngine: AVAudioEngine?
    private var outPlayer: AVAudioPlayerNode?
    private var configObserver: NSObjectProtocol?
    private var restartToken = 0
    private var restartBackoff = 0.5
    private var listenerBlock: AudioObjectPropertyListenerBlock?
    // Watchdog: a running engine can deliver no audio at all (seen when a screen recording with the
    // mic starts or is running: voice processing comes up deaf). Restart it; if voice processing
    // keeps coming up deaf, use the plain mic for a while.
    private var lastBufferAt: UInt64 = 0          // set from the tap (audio thread), under bufLock
    private let bufLock = NSLock()
    private var watchdog: DispatchSourceTimer?
    private var deafStarts = 0
    private var noVPUntil: UInt64 = 0
    private var wantListening: Bool { flagLock.lock(); defer { flagLock.unlock() }; return _want }
    /// Each start() gets its own number, so one that is still loading can tell it was stopped, even
    /// if another start() came after the stop.
    private func beginSession() -> Int? {
        flagLock.lock(); defer { flagLock.unlock() }
        if _want { return nil }
        _want = true
        _session += 1
        return _session
    }
    private func endSession() { flagLock.lock(); _want = false; flagLock.unlock() }
    private func isCurrent(_ session: Int) -> Bool {
        flagLock.lock(); defer { flagLock.unlock() }
        return _want && _session == session
    }
    private var _want = false
    private var _session = 0
    private var _echoCancelled = false
    private let flagLock = NSLock()

    // TTS (ttsLock)
    private let synth = AVSpeechSynthesizer()
    private let systemTTS = SystemTTS()
    private let ttsRenderQ = DispatchQueue(label: "cute.voice.tts-render", qos: .userInitiated)
    private let ttsLock = NSLock()
    private var ttsGen = 0
    private var ttsSpeaking = false
    private var ttsStartedEmitted = false
    private var ttsPlayer: AVAudioPlayerNode?
    private var ttsConverters: [String: AVAudioConverter] = [:]
    private var echoHoldUntil: UInt64 = 0
    private var ttsText = ""                       // what we're saying (kept for the echo tail)
    private var ttsWords: [String] = []            // normalized words (+ Latin transliteration)
    private var ttsStopWords: Set<String> = []     // stop words contained in our own text
    private static let ttsFormat = AVAudioFormat(standardFormatWithSampleRate: 22050, channels: 1)!

    // MARK: - Events

    /// Set CUTE_VOICE_DEBUG=1 to log raw recognizer results to stderr.
    static let debug = ProcessInfo.processInfo.environment["CUTE_VOICE_DEBUG"] != nil
    /// CUTE_VOICE_DEBUG=2 also logs a 100 ms input level meter.
    static let debugLevel = Int(ProcessInfo.processInfo.environment["CUTE_VOICE_DEBUG"] ?? "0") ?? (debug ? 1 : 0)

    private func emit(_ e: VoiceEvent) {
        DispatchQueue.main.async { [weak self] in self?.onEvent?(e) }
    }

    // MARK: - Permissions

    private static func requestMicAccess() async throws {
        switch AVCaptureDevice.authorizationStatus(for: .audio) {
        case .authorized: return
        case .notDetermined:
            let ok = await AVCaptureDevice.requestAccess(for: .audio)
            if !ok { throw VoiceError("microphone access denied") }
        default:
            throw VoiceError("microphone access denied (System Settings > Privacy & Security > Microphone)")
        }
    }

    // MARK: - Recognizer

    /// One recognizer lane: its own SpeechAnalyzer fed the same audio. Separate analyzers keep the
    /// fast dictation lane from waiting on the slower transcriber.
    private final class Lane {
        let state: TrState
        let analyzer: SpeechAnalyzer
        let cont: AsyncStream<AnalyzerInput>.Continuation
        var task: Task<Void, Never>?
        init(_ s: TrState, _ a: SpeechAnalyzer, _ c: AsyncStream<AnalyzerInput>.Continuation) {
            state = s; analyzer = a; cont = c
        }
    }

    private static func ensureAssets(_ m: any SpeechModule) async throws {
        if await AssetInventory.status(forModules: [m]) < .installed,
           let req = try await AssetInventory.assetInstallationRequest(supporting: [m]) {
            try await req.downloadAndInstall()
        }
    }

    private static func log(_ s: String) {
        if debug { FileHandle.standardError.write((s + "\n").data(using: .utf8)!) }
    }

    /// startRecognizer() for a mic that is already open: gives up after 8 s, because loading can hang
    /// (or be a model download, which carries on) and the mic must not stay open for nothing.
    private func loadRecognizer() async throws {
        let (done, cont) = AsyncThrowingStream.makeStream(of: Void.self)
        Task {
            do { try await self.startRecognizer(); cont.yield() } catch { cont.finish(throwing: error) }
        }
        DispatchQueue.global().asyncAfter(deadline: .now() + 8) {
            cont.finish(throwing: VoiceError("speech recognition is still loading, try again in a moment"))
        }
        for try await _ in done { return }
    }

    /// Throws CancellationError if stopRecognizer() or another start came while it was loading.
    private func startRecognizer() async throws {
        let loadGen = stopRecognizer()
        // Plan: accurate SpeechTranscriber for the primary locale (+ any other non-English locale),
        // plus a DictationTranscriber "fast lane" in the first English locale, which streams
        // partials every ~250 ms (SpeechTranscriber only updates about once per second).
        var plan: [(id: String, fast: Bool)] = [(primaryLocaleID, false)]
        for id in localeIDs where id != primaryLocaleID && !id.hasPrefix("en") { plan.append((id, false)) }
        if useFastLane, let en = localeIDs.first(where: { $0.hasPrefix("en") }) { plan.append((en, true)) }

        var modules: [(any SpeechModule, TrState)] = []
        for (id, fast) in plan {
            let m: any SpeechModule
            if fast {
                guard let loc = await DictationTranscriber.supportedLocale(equivalentTo: Locale(identifier: id)) else {
                    emit(.error("locale \(id) not supported by DictationTranscriber, fast lane skipped")); continue
                }
                m = DictationTranscriber(locale: loc, contentHints: [.shortForm], transcriptionOptions: [],
                                         reportingOptions: [.volatileResults, .frequentFinalization],
                                         attributeOptions: [.audioTimeRange])
            } else {
                guard let loc = await SpeechTranscriber.supportedLocale(equivalentTo: Locale(identifier: id)) else {
                    emit(.error("locale \(id) not supported by SpeechTranscriber, skipped")); continue
                }
                // With a fast lane providing live partials, the accurate lane skips .fastResults:
                // on test audio it noticeably hurts hi-IN accuracy ("bhat ek" vs "WhatsApp").
                let hasFast = plan.contains { $0.fast }
                m = SpeechTranscriber(locale: loc, transcriptionOptions: [],
                                      reportingOptions: hasFast ? [.volatileResults] : [.volatileResults, .fastResults],
                                      attributeOptions: [.audioTimeRange])
            }
            do { try await Self.ensureAssets(m) } catch {
                emit(.error("speech assets for \(id) unavailable: \(error.localizedDescription)")); continue
            }
            modules.append((m, TrState(id, fast: fast)))
        }
        guard !modules.isEmpty else { throw VoiceError("no usable speech locale in \(localeIDs)") }
        guard let fmt = await SpeechAnalyzer.bestAvailableAudioFormat(compatibleWith: modules.map { $0.0 }) else {
            throw VoiceError("no audio format for speech analyzer")
        }
        let ctxStrings = contextualStrings + Self.stopWords
        var lanes: [Lane] = []
        for (m, st) in modules {
            guard stateQ.sync(execute: { self.recognizerGen == loadGen }) else { break }
            let ctx = AnalysisContext()
            ctx.contextualStrings[.general] = ctxStrings
            let an = SpeechAnalyzer(modules: [m], options: .init(priority: .userInitiated, modelRetention: .processLifetime))
            try await an.setContext(ctx)
            try await an.prepareToAnalyze(in: fmt)
            let (stream, cont) = AsyncStream.makeStream(of: AnalyzerInput.self)
            try await an.start(inputSequence: stream)
            lanes.append(Lane(st, an, cont))
        }

        let installed: Int? = stateQ.sync {
            guard self.recognizerGen == loadGen else { return nil }
            self.recognizerGen += 1
            self.lanes = lanes
            self.primaryIdx = 0
            self.fastIdx = lanes.firstIndex { $0.state.fast }
            self.analyzerFormat = fmt
            self.converter = nil
            self.converterInFormat = nil
            self.resetPipeline()
            return self.recognizerGen
        }
        guard let gen = installed else {
            Self.shut(lanes)
            throw CancellationError()
        }
        for (i, (m, st)) in modules.enumerated() {
            let tag = "\(st.localeID)\(st.fast ? "/dict" : "")"
            let deliver: @Sendable ([Run], Bool, Double, Double, String) -> Void = { [weak self] runs, isFinal, start, end, text in
                Self.log("[\(tag)] \(isFinal ? "FINAL" : "vol  ") \(String(format: "%.2f-%.2f", start, end)) \(text)  runs=\(runs.map { String(format: "%.2f", $0.start) + ":" + $0.text })")
                self?.stateQ.async { self?.handleResult(idx: i, gen: gen, runs: runs, isFinal: isFinal, end: end) }
            }
            let fail: @Sendable (Error) -> Void = { [weak self] e in self?.stateQ.async { self?.recognizerFailed(e, gen: gen) } }
            let task: Task<Void, Never>
            if let t = m as? SpeechTranscriber {
                task = Task.detached(priority: .userInitiated) {
                    do { for try await r in t.results {
                        deliver(Self.runs(r.text, r.range.start.seconds), r.isFinal, r.range.start.seconds, r.range.end.seconds, String(r.text.characters))
                    } } catch is CancellationError {} catch { fail(error) }
                }
            } else if let t = m as? DictationTranscriber {
                task = Task.detached(priority: .userInitiated) {
                    do { for try await r in t.results {
                        deliver(Self.runs(r.text, r.range.start.seconds), r.isFinal, r.range.start.seconds, r.range.end.seconds, String(r.text.characters))
                    } } catch is CancellationError {} catch { fail(error) }
                }
            } else { continue }
            stateQ.sync { if i < self.lanes.count { self.lanes[i].task = task } }
        }
    }

    @discardableResult
    private func stopRecognizer() -> Int {
        let (old, gen): ([Lane], Int) = stateQ.sync {
            let r = self.lanes
            self.recognizerGen += 1
            self.lanes = []
            self.fastIdx = nil
            self.uState = .idle
            return (r, self.recognizerGen)
        }
        Self.shut(old)
        return gen
    }

    private static func shut(_ lanes: [Lane]) {
        for l in lanes {
            l.cont.finish()
            l.task?.cancel()
            let a = l.analyzer
            Task.detached { await a.cancelAndFinishNow() }
        }
    }

    /// stateQ
    private func recognizerFailed(_ error: Error, gen: Int) {
        guard gen == recognizerGen else { return }
        emit(.error("recognizer: \(error.localizedDescription)"))
        recognizerRestarts += 1
        let delay = min(Double(recognizerRestarts), 5)
        let g = recognizerGen
        DispatchQueue.global().asyncAfter(deadline: .now() + delay) { [weak self] in
            guard let self, self.wantListening, self.stateQ.sync(execute: { self.recognizerGen == g }) else { return }
            Task {
                do { try await self.startRecognizer() }
                catch is CancellationError {}   // stopped meanwhile
                catch { self.emit(.error("recognizer restart failed: \(error.localizedDescription)")) }
            }
        }
    }

    private static func runs(_ text: AttributedString, _ start: Double) -> [Run] {
        var out: [Run] = []
        var last = start
        for run in text.runs {
            if let tr = run.audioTimeRange { last = tr.start.seconds }
            out.append(Run(start: last, text: String(text[run.range].characters)))
        }
        return out
    }

    // MARK: - Pipeline (stateQ)

    private func resetPipeline() {
        vad = EnergyVAD()
        lastVoiced = -.infinity
        analyzerFed = 0
        cut = 0
        preroll = []
        prerollDur = 0
        uState = .idle
        stopFired = false
        lastPartial = ""
        finalizeToken += 1
    }

    /// The recognizer is ready: run the held audio through the pipeline, then go live. Nothing can slip
    /// in between, since live audio arrives on this queue too.
    private func releaseHeld() {
        guard let early = held else { return }
        held = nil
        // This takes milliseconds, so the recognizer still has to catch up: don't call the user's words
        // noise only because their text isn't there yet.
        catchUpUntil = inputClock + heldDur + noiseTimeout
        for b in early { ingest(b) }
    }

    /// One mono float buffer of input audio (mic or file).
    private func ingest(_ buf: AVAudioPCMBuffer) {
        if held != nil {
            held!.append(buf)
            heldDur += Double(buf.frameLength) / buf.format.sampleRate
            // Full: drop the oldest, so what's left still runs straight into the live audio.
            while heldDur > Self.maxHeld, let f = held!.first {
                heldDur -= Double(f.frameLength) / f.format.sampleRate
                held!.removeFirst()
            }
            return
        }
        let n = Int(buf.frameLength)
        guard n > 0, let p = buf.floatChannelData?[0] else { return }
        let sr = buf.format.sampleRate

        let speaking = isSpeakingOrEchoTail()
        // Without echo cancellation our own TTS reaches the mic at full level: demand much more.
        let extra = speaking ? (echoCancellationActive || !wantListening ? vadSpeakingExtraDB : max(vadSpeakingExtraDB, 20)) : 0
        let fl = max(1, Int(sr / 100))
        var i = 0
        while i < n {
            let len = min(fl, n - i)
            let (voiced, onset) = vad.frame(p + i, len, sr: sr, margin: vadMarginDB, minDB: vadMinDB,
                                            extra: extra, speaking: speaking)
            inputClock += Double(len) / sr
            let now = inputClock
            if voiced {
                lastVoiced = now
                if uState == .candidate {
                    candidateVoiced += 1
                    if !speaking { candidateVoicedUnguarded += 1 }
                }
            }
            if onset { voiceOnset(at: now, guarded: speaking) }
            if Self.debugLevel >= 2 {
                meterMax = max(meterMax, vad.lastDB)
                if now - meterT >= 0.1 {
                    Self.log(String(format: "lvl t=%.1f max=%.0f floor=%.0f thr=%.0f spk=%d st=%@", now, meterMax, vad.floorDB,
                                    max(vad.floorDB + vadMarginDB, vadMinDB) + extra, speaking ? 1 : 0, "\(uState)"))
                    meterMax = -120; meterT = now
                }
            }
            i += len
        }
        let now = inputClock
        clockLock.lock(); clockMs = now * 1000; clockLock.unlock()

        if let conv = convertForAnalyzer(buf) {
            // Keep feeding ~2.5 s past the last voice so quick follow-ups see continuous audio.
            if uState != .idle || !gateRecognizerOnVAD || now - lastVoiced < 2.5 {
                feed(conv)
            } else {
                preroll.append(conv)
                prerollDur += Double(conv.frameLength) / conv.format.sampleRate
                while prerollDur > prerollSeconds, preroll.count > 1 {
                    let f = preroll.removeFirst()
                    prerollDur -= Double(f.frameLength) / f.format.sampleRate
                }
            }
        }

        if uState == .candidate {
            if now - lastVoiced >= 0.8 {
                // Never confirmed (our own echo, or a short noise): drop it silently.
                Self.log("candidate dropped after \(String(format: "%.2f", now - candidateStart)) s")
                uState = .idle
                cut = analyzerFed
            } else {
                evaluateCandidate()
            }
        }

        if uState == .active {
            let silence = now - lastVoiced
            let text = currentText()
            if silence >= finalSilence && !text.isEmpty {
                beginFinalize()
            } else if silence >= noiseTimeout && text.isEmpty && now >= catchUpUntil {
                // VAD fired but nothing was recognized: treat as noise, drop silently.
                uState = .idle
                cut = analyzerFed
            }
        }
    }

    private func feed(_ b: AVAudioPCMBuffer) {
        for l in lanes { l.cont.yield(AnalyzerInput(buffer: b)) }
        analyzerFed += Double(b.frameLength) / b.format.sampleRate
    }

    private func voiceOnset(at now: Double, guarded: Bool) {
        guard uState == .idle else { return }
        if guarded {
            // We are talking: this may be our own echo. Listen, but confirm before acting.
            startCandidate(now)
            return
        }
        // If speech is queued but not audible yet, it is cancelled once this utterance has words
        // (handleResult), so a cough or a door doesn't eat the reply.
        startUtterance(now)
    }

    private func startCandidate(_ now: Double) {
        uState = .candidate
        candidateStart = now
        candidateVoiced = 0
        candidateVoicedUnguarded = 0
        lastVoiced = now
        stopFired = false
        lastPartial = ""
        openWindow()
        Self.log(String(format: "candidate at %.2f", now))
    }

    /// While we speak, a candidate becomes a barge-in when (a) a stop word we did not say is heard,
    /// or (b) speech was sustained for `bargeInSustain` AND the recognizer heard words that are not
    /// our own text. After our speech (+ echo tail) ends, continued voice alone confirms it.
    private func evaluateCandidate() {
        guard uState == .candidate else { return }
        let (spoken, ownStops) = echoSnapshot()
        let texts = lanes.map { $0.state.text(from: cut) }
        for t in texts {
            if let w = Self.matchStopWord(t), !ownStops.contains(w) {
                confirmCandidate(reason: "stop word \(w)")
                stopFired = true
                emit(.stopWord(w))
                emitPartialIfChanged()
                return
            }
        }
        let guarded = isSpeakingOrEchoTail()
        let frames = Int(bargeInSustain * 100)
        if guarded {
            if candidateVoiced >= frames, let t = texts.first(where: { Self.isNovel($0, against: spoken) }) {
                confirmCandidate(reason: "novel speech '\(t)'")
                emitPartialIfChanged()
            }
        } else if candidateVoicedUnguarded >= 15 && texts.contains(where: { !$0.isEmpty }) {
            confirmCandidate(reason: "speech continued after we stopped")
            emitPartialIfChanged()
        }
    }

    private func confirmCandidate(reason: String) {
        Self.log("barge-in confirmed (\(reason)) \(String(format: "%.2f", inputClock - candidateStart)) s after onset")
        uState = .active
        utteranceStart = candidateStart
        let audible = isAudiblySpeaking
        if isSpeaking { stopSpeaking() }      // emits speakingFinished if it was audible
        emit(.speechStarted)
        if audible { emit(.bargeIn) }
    }

    private func emitPartialIfChanged() {
        let t = partialText()
        if !t.isEmpty && t != lastPartial {
            lastPartial = t
            emit(.partial(t))
        }
    }

    private func startUtterance(_ now: Double) {
        guard uState == .idle else { return }
        uState = .active
        utteranceStart = now
        lastVoiced = now
        stopFired = false
        lastPartial = ""
        emit(.speechStarted)
        openWindow()
    }

    /// Start a new transcript window at the current point (feeding the pre-roll if the gate was closed).
    private func openWindow() {
        if gateRecognizerOnVAD && !preroll.isEmpty {
            // Gate was closed: the utterance starts with the pre-roll we are about to feed.
            cut = analyzerFed
            for b in preroll { feed(b) }
            preroll = []
            prerollDur = 0
        } else {
            // Audio was flowing: the onset is ~100 ms back; never reach into the last utterance.
            cut = max(cut, analyzerFed - prerollSeconds)
        }
    }

    /// Best text for [from, to): the accurate lane, else any other lane.
    private func bestText(from: Double, to: Double = .infinity) -> String {
        guard !lanes.isEmpty else { return "" }
        let t = lanes[primaryIdx].state.text(from: from, to: to)
        if !t.isEmpty { return t }
        for l in lanes { let x = l.state.text(from: from, to: to); if !x.isEmpty { return x } }
        return ""
    }

    private func currentText() -> String { bestText(from: cut) }

    /// Live caption: the fast lane while it is ahead, otherwise the accurate lane.
    private func partialText() -> String {
        if let f = fastIdx {
            let ft = lanes[f].state.text(from: cut)
            if !ft.isEmpty { return ft }
        }
        return currentText()
    }

    private func handleResult(idx: Int, gen: Int, runs: [Run], isFinal: Bool, end: Double) {
        guard gen == recognizerGen, idx < lanes.count else { return }
        recognizerRestarts = 0
        let st = lanes[idx].state
        var runs = runs
        if !isFinal {
            // Volatile results carry no per-word times and start where the last final ended. Text
            // before `cut` was force-finalized at the previous utterance's end, so a volatile result
            // belongs to the current utterance unless it ends before the cut (a late straggler).
            if end <= cut + 0.05 { return }
            runs = runs.map { Run(start: max($0.start, cut), text: $0.text) }
        }
        st.apply(runs: runs, isFinal: isFinal, rangeEnd: end)
        if uState == .idle && !gateRecognizerOnVAD {
            // Recognizer heard speech the VAD missed.
            if !st.text(from: cut).isEmpty { startUtterance(inputClock) }
        }
        if uState == .finalizing {
            // Done as soon as the accurate lane has nothing volatile left before the cut.
            let p = lanes[primaryIdx].state
            if idx == primaryIdx && isFinal && !p.hasVolatile(before: cutCandidate) { completeFinalize(finalizeToken) }
            return
        }
        if uState == .candidate { evaluateCandidate(); return }
        guard uState == .active else { return }
        // Stop words: check every lane's live text.
        if !stopFired {
            let ownStops = echoSnapshot().stops
            for l in lanes {
                if let w = Self.matchStopWord(l.state.text(from: cut)) {
                    stopFired = true
                    if isAudiblySpeaking && !ownStops.contains(w) { stopSpeaking() }
                    emit(.stopWord(w))
                    break
                }
            }
        }
        // The user is really talking (we have words): don't talk over them.
        if isSpeaking && !currentText().isEmpty {
            let audible = isAudiblySpeaking
            stopSpeaking()
            if audible { emit(.bargeIn) }
        }
        emitPartialIfChanged()
    }

    private func beginFinalize() {
        uState = .finalizing
        cutCandidate = analyzerFed
        finalizeToken += 1
        let token = finalizeToken
        let p = lanes[primaryIdx].state
        if !p.text(from: cut, to: cutCandidate).isEmpty && !p.hasVolatile(before: cutCandidate) {
            completeFinalize(token)
            return
        }
        // Ask the recognizers to finalize everything up to now. Emit when the accurate lane's final
        // result arrives (handleResult), shortly after finalize returns, or after 500 ms at most.
        let through = CMTime(seconds: cutCandidate, preferredTimescale: 16000)
        let analyzers = lanes.map { $0.analyzer }
        let primary = lanes[primaryIdx].analyzer
        let done: @Sendable () -> Void = { [weak self] in
            self?.stateQ.asyncAfter(deadline: .now() + 0.08) { self?.completeFinalize(token) }
        }
        for a in analyzers where a !== primary { Task.detached { try? await a.finalize(through: through) } }
        Task.detached {
            try? await primary.finalize(through: through)
            done()
        }
        stateQ.asyncAfter(deadline: .now() + 0.5) { [weak self] in self?.completeFinalize(token) }
    }

    private func completeFinalize(_ token: Int) {
        guard token == finalizeToken, uState == .finalizing else { return }
        finalizeToken += 1
        var text = bestText(from: cut, to: cutCandidate)
        // The accurate lane's forced final sometimes drops a leading word its own last volatile
        // result had ("And go to YouTube." -> "go to YouTube."). Prefer the longer of the two.
        if !lanes.isEmpty {
            let v = lanes[primaryIdx].state.text(from: cut, to: cutCandidate, lastVolatileOnly: true)
            let nv = Self.normalize(v), nt = Self.normalize(text)
            if nv.count > nt.count && (nt.isEmpty || nv.hasSuffix(" " + nt)) { text = v }
        }
        if text.isEmpty { text = lastPartial }
        if !stopFired, let w = Self.matchStopWord(text) { stopFired = true; emit(.stopWord(w)) }
        if !text.isEmpty { emit(.final(text)) }
        cut = cutCandidate
        for l in lanes { l.state.prune(before: cut) }
        // Speech that began while finalizing starts a fresh utterance.
        let now = inputClock
        uState = .idle
        if vad.inSpeech && now - lastVoiced < 0.2 { voiceOnset(at: now, guarded: isSpeakingOrEchoTail()) }
    }

    private func convertForAnalyzer(_ buf: AVAudioPCMBuffer) -> AVAudioPCMBuffer? {
        guard let outFmt = analyzerFormat else { return nil }
        if converter == nil || converterInFormat != buf.format {
            converter = AVAudioConverter(from: buf.format, to: outFmt)
            converterInFormat = buf.format
        }
        guard let conv = converter else { return nil }
        let cap = AVAudioFrameCount(Double(buf.frameLength) * outFmt.sampleRate / buf.format.sampleRate + 64)
        guard let out = AVAudioPCMBuffer(pcmFormat: outFmt, frameCapacity: cap) else { return nil }
        var used = false
        var err: NSError?
        let status = conv.convert(to: out, error: &err) { _, st in
            if used { st.pointee = .noDataNow; return nil }
            used = true
            st.pointee = .haveData
            return buf
        }
        if status == .error || out.frameLength == 0 { return nil }
        return out
    }

    // MARK: - Stop words

    static func normalize(_ s: String) -> String {
        let decomposed = s.lowercased().precomposedStringWithCanonicalMapping
        var out = String.UnicodeScalarView()
        for u in decomposed.unicodeScalars {
            if CharacterSet.letters.contains(u) || CharacterSet.nonBaseCharacters.contains(u)
                || CharacterSet.decimalDigits.contains(u) {
                out.append(u)
            } else {
                out.append(" ")
            }
        }
        return String(out).split(separator: " ").joined(separator: " ")
    }

    /// Returns the canonical stop word found in `text` (whole-word match), if any.
    static func matchStopWord(_ text: String) -> String? {
        let hay = " " + normalize(text) + " "
        guard hay.count > 2 else { return nil }
        var best: (pos: String.Index, word: String)?
        func check(_ form: String, _ canonical: String) {
            let f = normalize(form)
            guard !f.isEmpty, let r = hay.range(of: " " + f + " ") else { return }
            if best == nil || r.lowerBound < best!.pos { best = (r.lowerBound, canonical) }
        }
        for w in stopWords { check(w, w) }
        for (form, canonical) in stopWordVariants where stopWords.contains(canonical) { check(form, canonical) }
        return best?.word
    }

    // MARK: - Audio engine (audioQ)

    private func onAudioQ(_ body: @escaping () throws -> Void) async throws {
        try await withCheckedThrowingContinuation { (c: CheckedContinuation<Void, Error>) in
            audioQ.async {
                do { try body(); c.resume() } catch { c.resume(throwing: error) }
            }
        }
    }

    private func startAudioEngine() throws {
        teardownAudioEngine()
        stopOutputEngine()
        // Echo-cancelled first; if voice processing can't start on this device, fall back to the
        // raw mic (barge-in then uses a much higher threshold while we speak, see ingest()).
        var firstError: Error?
        let plainOnly = Self.forceNoVoiceProcessing || DispatchTime.now().uptimeNanoseconds < noVPUntil
        for vp in (plainOnly ? [false] : [true, false]) {
            do {
                try buildAndStartEngine(voiceProcessing: vp)
                setEchoCancelled(vp)
                if !vp, let e = firstError {
                    emit(.error("echo cancellation unavailable (\(e.localizedDescription)); listening without it"))
                }
                return
            } catch {
                if firstError == nil { firstError = error }
                engine?.stop(); engine = nil; enginePlayer = nil
            }
        }
        throw firstError ?? VoiceError("audio engine failed")
    }

    /// Set CUTE_VOICE_MUTE=1 to render TTS at zero output volume (silent tests).
    static let muteOutput = ProcessInfo.processInfo.environment["CUTE_VOICE_MUTE"] == "1"

    /// Set CUTE_VOICE_NO_VP=1 to skip voice processing (debugging only).
    static let forceNoVoiceProcessing = ProcessInfo.processInfo.environment["CUTE_VOICE_NO_VP"] != nil

    private func setEchoCancelled(_ v: Bool) { flagLock.lock(); _echoCancelled = v; flagLock.unlock() }

    private func buildAndStartEngine(voiceProcessing: Bool) throws {
        let engine = AVAudioEngine()
        self.engine = engine
        let input = engine.inputNode
        _ = engine.outputNode
        if voiceProcessing {
            do { try input.setVoiceProcessingEnabled(true) }
            catch { throw VoiceError("enable voice processing: \(error.localizedDescription)") }
            if #available(macOS 14.0, *) {
                input.voiceProcessingOtherAudioDuckingConfiguration =
                    .init(enableAdvancedDucking: false, duckingLevel: .min)
            }
        }
        // With voice processing on, the engine fails to start (-10875) if the speech player is already
        // connected; start with the mic only, then attach the player to the running engine.
        let player = AVAudioPlayerNode()
        let inFmt = input.outputFormat(forBus: 0)
        guard inFmt.sampleRate > 0, inFmt.channelCount > 0 else { throw VoiceError("no microphone input") }
        let mono = AVAudioFormat(standardFormatWithSampleRate: inFmt.sampleRate, channels: 1)!
        Self.log("mic format: \(inFmt) vp=\(voiceProcessing)")
        // format nil = the bus's own format (with voice processing it can differ from the hardware's).
        input.installTap(onBus: 0, bufferSize: AVAudioFrameCount(inFmt.sampleRate / 50), format: nil) { [weak self] buf, _ in
            guard let self else { return }
            self.bufLock.lock(); self.lastBufferAt = DispatchTime.now().uptimeNanoseconds; self.bufLock.unlock()
            if buf.format.sampleRate != mono.sampleRate {
                guard let f = AVAudioFormat(standardFormatWithSampleRate: buf.format.sampleRate, channels: 1),
                      let m = Self.extractMono(buf, format: f) else { return }
                self.stateQ.async { self.ingest(m) }
                return
            }
            guard let m = Self.extractMono(buf, format: mono) else { return }
            self.stateQ.async { self.ingest(m) }
        }
        engine.prepare()
        do { try engine.start() }
        catch { throw VoiceError("start audio engine (voice processing \(voiceProcessing ? "on" : "off")): \(error.localizedDescription)") }
        engine.attach(player)
        engine.connect(player, to: engine.mainMixerNode, format: Self.ttsFormat)
        if Self.muteOutput { engine.mainMixerNode.outputVolume = 0 }
        if !engine.isRunning { try engine.start() }
        self.enginePlayer = player
        engineStartedAt = DispatchTime.now().uptimeNanoseconds
        configObserver = NotificationCenter.default.addObserver(
            forName: .AVAudioEngineConfigurationChange, object: engine, queue: nil) { [weak self] _ in
            guard let self else { return }
            // VP setup itself can post a change right after start; ignore those.
            self.audioQ.async {
                if DispatchTime.now().uptimeNanoseconds - self.engineStartedAt < 1_500_000_000 { return }
                self.scheduleAudioRestart("audio configuration changed")
            }
        }
        restartBackoff = 0.5
        startWatchdog(voiceProcessing: voiceProcessing)
    }

    private func startWatchdog(voiceProcessing: Bool) {
        watchdog?.cancel()
        let t = DispatchSource.makeTimerSource(queue: audioQ)
        t.schedule(deadline: .now() + 0.5, repeating: 0.5)
        t.setEventHandler { [weak self] in
            guard let self, self.engine != nil, self.wantListening else { return }
            self.bufLock.lock(); let last = self.lastBufferAt; self.bufLock.unlock()
            let now = DispatchTime.now().uptimeNanoseconds
            let quietFor = Double(now - max(last, self.engineStartedAt)) / 1e9
            if last > self.engineStartedAt && quietFor < 1.2 { self.deafStarts = 0; return }
            guard quietFor >= 1.2 else { return }
            self.deafStarts += 1
            if voiceProcessing && self.deafStarts >= 2 {
                self.noVPUntil = now + 600 * 1_000_000_000   // 10 min on the plain mic
                Self.log("mic: voice processing delivers no audio; using the plain mic for 10 min")
            }
            Self.log("mic: no audio for \(String(format: "%.1f", quietFor)) s (vp=\(voiceProcessing)); restarting")
            self.watchdog?.cancel(); self.watchdog = nil
            self.scheduleAudioRestart("no audio from the microphone")
        }
        watchdog = t
        t.resume()
    }

    private func teardownAudioEngine() {
        watchdog?.cancel(); watchdog = nil
        if let o = configObserver { NotificationCenter.default.removeObserver(o); configObserver = nil }
        guard let e = engine else { return }
        ttsLock.lock()
        let usingIt = ttsPlayer === enginePlayer && ttsSpeaking
        ttsLock.unlock()
        if usingIt { stopSpeaking() }
        e.inputNode.removeTap(onBus: 0)
        e.stop()
        engine = nil
        enginePlayer = nil
    }

    private func scheduleAudioRestart(_ reason: String) {
        restartToken += 1
        let token = restartToken
        audioQ.asyncAfter(deadline: .now() + 0.4) { [weak self] in
            guard let self, token == self.restartToken, self.wantListening else { return }
            do {
                try self.startAudioEngine()
            } catch {
                self.emit(.error("audio restart (\(reason)) failed: \(error.localizedDescription)"))
                let delay = self.restartBackoff
                self.restartBackoff = min(self.restartBackoff * 2, 10)
                self.audioQ.asyncAfter(deadline: .now() + delay) { self.scheduleAudioRestart(reason) }
            }
        }
    }

    private func installDeviceListeners() {
        guard listenerBlock == nil else { return }
        let block: AudioObjectPropertyListenerBlock = { [weak self] _, _ in
            self?.audioQ.async { self?.scheduleAudioRestart("default device changed") }
        }
        listenerBlock = block
        for sel in [kAudioHardwarePropertyDefaultInputDevice, kAudioHardwarePropertyDefaultOutputDevice] {
            var addr = AudioObjectPropertyAddress(mSelector: sel, mScope: kAudioObjectPropertyScopeGlobal,
                                                  mElement: kAudioObjectPropertyElementMain)
            AudioObjectAddPropertyListenerBlock(AudioObjectID(kAudioObjectSystemObject), &addr, audioQ, block)
        }
    }

    private func removeDeviceListeners() {
        guard let block = listenerBlock else { return }
        for sel in [kAudioHardwarePropertyDefaultInputDevice, kAudioHardwarePropertyDefaultOutputDevice] {
            var addr = AudioObjectPropertyAddress(mSelector: sel, mScope: kAudioObjectPropertyScopeGlobal,
                                                  mElement: kAudioObjectPropertyElementMain)
            AudioObjectRemovePropertyListenerBlock(AudioObjectID(kAudioObjectSystemObject), &addr, audioQ, block)
        }
        listenerBlock = nil
    }

    /// Channel 0 of any PCM buffer as a new mono float buffer.
    private static func extractMono(_ buf: AVAudioPCMBuffer, format mono: AVAudioFormat) -> AVAudioPCMBuffer? {
        let n = Int(buf.frameLength)
        guard n > 0, let out = AVAudioPCMBuffer(pcmFormat: mono, frameCapacity: AVAudioFrameCount(n)) else { return nil }
        out.frameLength = AVAudioFrameCount(n)
        let dst = out.floatChannelData![0]
        let stride = buf.format.isInterleaved ? Int(buf.format.channelCount) : 1
        if let f = buf.floatChannelData {
            let src = f[0]
            if stride == 1 { dst.update(from: src, count: n) } else { for i in 0..<n { dst[i] = src[i * stride] } }
        } else if let s = buf.int16ChannelData {
            let src = s[0]
            for i in 0..<n { dst[i] = Float(src[i * stride]) / 32768 }
        } else if let s = buf.int32ChannelData {
            let src = s[0]
            for i in 0..<n { dst[i] = Float(src[i * stride]) / 2147483648 }
        } else {
            return nil
        }
        return out
    }

    // MARK: - TTS

    /// True while our TTS is audible, and for 300 ms after (echo tail).
    private func isSpeakingOrEchoTail() -> Bool {
        ttsLock.lock(); defer { ttsLock.unlock() }
        return (ttsSpeaking && ttsStartedEmitted) || DispatchTime.now().uptimeNanoseconds < echoHoldUntil
    }

    private var isAudiblySpeaking: Bool {
        ttsLock.lock(); defer { ttsLock.unlock() }
        return ttsSpeaking && ttsStartedEmitted
    }

    private func echoSnapshot() -> (words: [String], stops: Set<String>) {
        ttsLock.lock(); defer { ttsLock.unlock() }
        return (ttsWords, ttsStopWords)
    }

    /// Normalized words of `text`, plus a Latin transliteration if it has Devanagari, so echo of
    /// Hindi TTS that the recognizer writes in Latin script still matches.
    static func echoWords(_ text: String) -> [String] {
        var w = normalize(text).split(separator: " ").map(String.init)
        if text.unicodeScalars.contains(where: { (0x0900...0x097F).contains($0.value) }),
           let latin = text.applyingTransform(.toLatin, reverse: false)?
               .applyingTransform(.stripDiacritics, reverse: false) {
            w += normalize(latin).split(separator: " ").map(String.init)
        }
        return w
    }

    /// Every canonical stop word contained in `text`.
    static func stopWordsIn(_ text: String) -> Set<String> {
        let hay = " " + normalize(text) + " "
        var out = Set<String>()
        for w in stopWords where hay.contains(" " + normalize(w) + " ") { out.insert(w) }
        for (form, c) in stopWordVariants where stopWords.contains(c) && hay.contains(" " + normalize(form) + " ") { out.insert(c) }
        return out
    }

    private static func editDistance(_ a: [Character], _ b: [Character]) -> Int {
        if a.isEmpty { return b.count }
        if b.isEmpty { return a.count }
        var prev = Array(0...b.count), cur = [Int](repeating: 0, count: b.count + 1)
        for i in 1...a.count {
            cur[0] = i
            for j in 1...b.count {
                cur[j] = min(prev[j] + 1, cur[j - 1] + 1, prev[j - 1] + (a[i - 1] == b[j - 1] ? 0 : 1))
            }
            swap(&prev, &cur)
        }
        return prev[b.count]
    }

    /// Does a heard word plausibly come from one of our own spoken words?
    private static func echoMatch(_ w: String, _ spoken: [String], last: Bool) -> Bool {
        let a = Array(w)
        for s in spoken {
            if s == w { return true }
            if last && a.count >= 2 && s.hasPrefix(w) { return true }  // word still being recognized
            let b = Array(s)
            if a.count >= 3 && b.count >= 3 && editDistance(a, b) <= max(1, max(a.count, b.count) / 3) { return true }
        }
        return false
    }

    /// True if `text` contains enough words we did NOT say to be the user rather than our echo.
    static func isNovel(_ text: String, against spoken: [String]) -> Bool {
        let words = normalize(text).split(separator: " ").map(String.init)
        guard !words.isEmpty else { return false }
        if spoken.isEmpty { return true }
        var novel = 0, chars = 0
        for (i, w) in words.enumerated() where !echoMatch(w, spoken, last: i == words.count - 1) {
            novel += 1; chars += w.count
        }
        return novel >= 1 && chars >= 3 && Double(novel) >= 0.5 * Double(words.count)
    }

    /// Voice for `text` (nil = AVSpeechSynthesizer's default/system voice). Order:
    /// 1. forced identifier: env CUTE_VOICE_ID or UserDefaults "VoiceIdentifier" (if installed and the
    ///    script fits: an English voice is not used for Devanagari text);
    /// 2. system voice if env CUTE_VOICE_SYSTEM=1 or UserDefaults "UseSystemVoice" is true;
    /// 3. best installed voice: highest quality (premium > enhanced > default), ties broken by
    ///    en-IN, then other en-* for romanized text; hi-IN for Devanagari.
    static func voice(for text: String) -> AVSpeechSynthesisVoice? { voiceChoice(for: text).voice }

    static func voiceChoice(for text: String) -> (voice: AVSpeechSynthesisVoice?, reason: String) {
        // Replies are always English (user rule): no Hindi voice even for Devanagari text.
        let devanagari = false
        let env = ProcessInfo.processInfo.environment
        let defaults = UserDefaults.standard
        if let id = env["CUTE_VOICE_ID"] ?? defaults.string(forKey: "VoiceIdentifier"), !id.isEmpty {
            if let v = AVSpeechSynthesisVoice(identifier: id) {
                if !devanagari || v.language.hasPrefix("hi") { return (v, "forced by VoiceIdentifier/CUTE_VOICE_ID") }
            } else {
                log("voice \(id) is not installed; using automatic choice")
            }
        }
        let all = AVSpeechSynthesisVoice.speechVoices().filter { !$0.voiceTraits.contains(.isNoveltyVoice) }
        func rank(_ v: AVSpeechSynthesisVoice) -> (Int, Int, Int) {
            // Quality first, then the Indian locale, then real (non-novelty, non-legacy) voices.
            let modern = v.identifier.hasPrefix("com.apple.voice.") || v.identifier.hasPrefix("com.apple.ttsbundle.") ? 1 : 0
            return (v.quality.rawValue, v.language == (devanagari ? "hi-IN" : "en-IN") ? 1 : 0, modern)
        }
        let pool = all.filter { devanagari ? $0.language.hasPrefix("hi") : $0.language.hasPrefix("en") }
        if let best = pool.max(by: { rank($0) < rank($1) }) {
            return (best, "best installed \(devanagari ? "Hindi" : "English") voice")
        }
        return (AVSpeechSynthesisVoice(language: devanagari ? "hi-IN" : "en-IN"), "language default")
    }

    static func qualityName(_ q: AVSpeechSynthesisVoiceQuality) -> String {
        switch q { case .premium: return "premium"; case .enhanced: return "enhanced"; default: return "default" }
    }

    /// audioQ. The player TTS should use: the mic engine's (echo-cancelled) or an output-only one.
    private func playbackPlayer() -> AVAudioPlayerNode? {
        if let e = engine, e.isRunning, let p = enginePlayer { return p }
        if let e = outEngine, let p = outPlayer {
            if !e.isRunning { try? e.start() }
            if e.isRunning { return p }
        }
        let e = AVAudioEngine()
        let p = AVAudioPlayerNode()
        e.attach(p)
        e.connect(p, to: e.mainMixerNode, format: Self.ttsFormat)
        if Self.muteOutput { e.mainMixerNode.outputVolume = 0 }
        e.prepare()
        do { try e.start() } catch { return nil }
        outEngine = e
        outPlayer = p
        return p
    }

    private func stopOutputEngine() {
        outEngine?.stop()
        outEngine = nil
        outPlayer = nil
    }

    private func scheduleOutputEngineIdleStop() {
        audioQ.asyncAfter(deadline: .now() + 3) { [weak self] in
            guard let self, !self.isSpeaking, let e = self.outEngine, e.isRunning else { return }
            e.pause()
        }
    }

    /// Called by AVSpeechSynthesizer.write on its own queue.
    private func ttsBuffer(_ buffer: AVAudioBuffer, gen: Int) {
        ttsLock.lock()
        defer { ttsLock.unlock() }
        guard gen == ttsGen, ttsSpeaking, let player = ttsPlayer else { return }
        guard let pcm = buffer as? AVAudioPCMBuffer, pcm.frameLength > 0 else {
            // End of utterance: schedule a tiny marker; its playback completion ends speaking.
            let marker = AVAudioPCMBuffer(pcmFormat: Self.ttsFormat, frameCapacity: 256)!
            marker.frameLength = 256
            memset(marker.floatChannelData![0], 0, 256 * 4)
            player.scheduleBuffer(marker, completionCallbackType: .dataPlayedBack) { [weak self] _ in
                self?.finishSpeaking(gen: gen)
            }
            if !ttsStartedEmitted { ttsStartedEmitted = true; player.play(); emit(.speakingStarted) }
            return
        }
        guard let out = convertTTS(pcm) else { return }
        player.scheduleBuffer(out, completionHandler: nil)
        if !ttsStartedEmitted {
            Self.log("tts first buffer: \(pcm.format)")
            ttsStartedEmitted = true
            player.play()
            emit(.speakingStarted)
        }
    }

    private func convertTTS(_ pcm: AVAudioPCMBuffer) -> AVAudioPCMBuffer? {
        let dst = Self.ttsFormat
        if pcm.format == dst { return pcm }
        let key = pcm.format.description
        let conv: AVAudioConverter
        if let c = ttsConverters[key] { conv = c } else {
            guard let c = AVAudioConverter(from: pcm.format, to: dst) else { return nil }
            ttsConverters[key] = c
            conv = c
        }
        let cap = AVAudioFrameCount(Double(pcm.frameLength) * dst.sampleRate / pcm.format.sampleRate + 64)
        guard let out = AVAudioPCMBuffer(pcmFormat: dst, frameCapacity: cap) else { return nil }
        var used = false
        var err: NSError?
        let st = conv.convert(to: out, error: &err) { _, s in
            if used { s.pointee = .noDataNow; return nil }
            used = true; s.pointee = .haveData; return pcm
        }
        return (st == .error || out.frameLength == 0) ? nil : out
    }

    private func finishSpeaking(gen: Int) {
        ttsLock.lock()
        guard gen == ttsGen, ttsSpeaking else { ttsLock.unlock(); return }
        ttsSpeaking = false
        echoHoldUntil = DispatchTime.now().uptimeNanoseconds + 300_000_000
        ttsLock.unlock()
        emit(.speakingFinished)
        scheduleOutputEngineIdleStop()
    }
}

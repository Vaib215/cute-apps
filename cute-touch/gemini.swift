// Voice commands through the Gemini Live API: the mic streams to Gemini in realtime (echo-cancelled),
// Gemini operates the Mac through cute-desktop tools, and talks back in its own voice only when it
// needs to (questions, warnings). Answers go to the panel through the `show` tool; anything Gemini
// says after a `show` in the same exchange is not played, so it never reads out what's on screen.
import AVFoundation
import Foundation

final class GeminiLive {
    // Callbacks, always on the main queue.
    var onReady: (() -> Void)?
    var onUserStart: (() -> Void)?               // the user started a new utterance
    var onUserText: ((String) -> Void)?          // what the user is saying (grows as they talk)
    var onToolStart: ((String) -> Void)?         // a cute-desktop command is starting
    var onToolEnd: (() -> Void)?
    var onStep: ((String) -> Void)?              // a finished step, in plain words
    var onShow: ((String) -> Void)?              // an answer for the panel
    var onSpeech: ((String) -> Void)?            // what Gemini is saying out loud (so far)
    var onSpeaking: ((Bool) -> Void)?
    var onTurnComplete: (() -> Void)?
    var onError: ((String) -> Void)?

    static var keyURL: URL { FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent(".config/cute-touch/gemini.key") }
    static var hasKey: Bool { ((try? String(contentsOf: keyURL, encoding: .utf8)) ?? "").trimmingCharacters(in: .whitespacesAndNewlines).count > 10 }
    private static let endpoint = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
    // Same conversation across voice sessions for a while (Live API session resumption).
    private static var resumeHandle: String?
    private static var resumeAt = Date.distantPast

    private var ws: URLSessionWebSocketTask?
    private let urlSession = URLSession(configuration: .default)
    private let sendQ = DispatchQueue(label: "cutetouch.gemini.send")
    private let toolQ = DispatchQueue(label: "cutetouch.gemini.tools")
    private let lock = NSLock()
    private var ready = false
    private var stopped = false

    // audio
    private var engine: AVAudioEngine?
    private var player: AVAudioPlayerNode?
    private var converter: AVAudioConverter?
    private var converterRate: Double = 0
    private let micFormat = AVAudioFormat(commonFormat: .pcmFormatInt16, sampleRate: 16000, channels: 1, interleaved: true)!
    private let outFormat = AVAudioFormat(commonFormat: .pcmFormatFloat32, sampleRate: 24000, channels: 1, interleaved: false)!
    private var queued = 0                       // audio buffers scheduled but not yet played

    // the current exchange (from when the user speaks until they speak again)
    private var userText = ""
    private var userTalking = false
    private var shown = false                    // an answer went to the panel: stay quiet
    private var spoken = ""
    private var running: Process?
    // what actually happened this exchange, so "done" can be checked against the screen
    private var acted = false                    // something was clicked/typed/opened
    private var evidence = ""                    // screen lines seen since the last action
    private var lastError: String?               // the last command failed
    private var rejected = 0                     // unproven "done"s sent back this exchange
    private var sawImage = false                 // looked at a screenshot since the last action

    // MARK: lifecycle

    func start() throws {
        let key = ((try? String(contentsOf: Self.keyURL, encoding: .utf8)) ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        guard !key.isEmpty else { throw VoiceEngine.VoiceError("Add a Gemini API key to ~/.config/cute-touch/gemini.key") }
        var req = URLRequest(url: URL(string: Self.endpoint)!)
        req.setValue(key, forHTTPHeaderField: "x-goog-api-key")
        let task = urlSession.webSocketTask(with: req)
        task.maximumMessageSize = 32 << 20
        ws = task
        task.resume()
        receive()
        send(setupMessage())
        if !textOnly { try startAudio() }
    }

    /// No mic or speaker: requests come in with sendText (tests, typed requests).
    var textOnly = false

    /// A typed request, handled like a spoken one.
    func sendText(_ text: String) {
        newExchange()
        userText = text
        send(["realtimeInput": ["text": text]])
    }

    private func newExchange() {
        userText = ""
        shown = false
        spoken = ""
        toolQ.async { self.acted = false; self.evidence = ""; self.lastError = nil; self.rejected = 0; self.sawImage = false }
    }

    func stop() {
        lock.lock(); stopped = true; ready = false; lock.unlock()
        ws?.cancel(with: .goingAway, reason: nil)
        ws = nil
        if let p = running, p.isRunning { p.terminate() }
        player?.stop()
        engine?.inputNode.removeTap(onBus: 0)
        engine?.stop()
        engine = nil
        player = nil
    }

    /// Stop talking and stop the current step (the user said stop, or pressed Esc twice).
    func interrupt() {
        if let p = running, p.isRunning { p.terminate() }
        flushSpeech()
    }

    // MARK: setup

    private var model: String { UserDefaults.standard.string(forKey: "GeminiModel") ?? "gemini-4-live" }

    private func setupMessage() -> [String: Any] {
        var setup: [String: Any] = [
            "model": "models/\(model)",
            "generationConfig": ["responseModalities": ["AUDIO"]],
            "systemInstruction": ["parts": [["text": Self.instructions]]],
            "tools": [["functionDeclarations": Self.tools]],
            "inputAudioTranscription": [String: Any](),
            "outputAudioTranscription": [String: Any](),
        ]
        var resumption: [String: Any] = [:]
        if let h = Self.resumeHandle, Date().timeIntervalSince(Self.resumeAt) < 600 { resumption["handle"] = h }
        setup["sessionResumption"] = resumption
        return ["setup": setup]
    }

    static let instructions = """
    You are Cute Touch, a voice assistant living on the user's Mac. You hear the user live. You operate the Mac \
    with the cute_desktop tool while they watch; it prints the screen as numbered lines and you act on those numbers.

    How you answer:
    - Results and information go on screen with the show tool (a few words, or up to 5 short lines), and then you \
    say nothing. The user reads it.
    - Speak out loud only when you need the user: to ask one short question when something is missing, to get a \
    yes before sending, deleting or paying, or to warn them something went wrong. Also speak if they ask you to \
    read or say something. Keep spoken words short, in English.
    - Never mention tools, commands, numbers of elements or how you did it.

    How you work:
    - For a task, keep calling cute_desktop until it is completely done; don't stop after just opening an app.
    - Never claim something worked because you tried it. Each action prints the screen after it: check that \
    screen shows the result (the message in the chat, the switch = on, the typed text, the number in the display). \
    If it doesn't, or it says "nothing on screen changed" or "error", it did not work: look again, retry another \
    way, or tell the user it didn't work. When you show a finished task, set status "done" and put the screen \
    line that proves it in proof.
    - Steps you can already see can go in one command joined with "then", e.g. "click 5 then type 7 \\"hi\\" press return".
    - Use the see tool when you need to look at the screen as a picture (images, colours, layout, apps whose look is nearly empty).
    - "Here", "this app", "where my cursor is": the app the user has in front; run look (it follows the front app).
    - Speech may mishear app names ("D3 code" is "T3 Code"). If a named app isn't found, run apps and use the \
    closest running app's name.
    - Battery, volume, Wi-Fi and the time: "look menubar".
    - Writing something new (a note, a document): make a new one first (key cmd+n) and type there; never type over \
    existing content unless asked.
    - Send messages or email, pay or delete only when the user clearly asked for exactly that.
    - Don't quit apps or close windows unless asked. If the user says stop or changes the plan, follow the new plan.
    - Understand Hindi and Hinglish; reply in English.

    cute_desktop commands:
      open <app|url|file>        open or switch to an app, then look
      look [n]                   the current window; with n, expand element n
      click <n>                  press a button/link/row/checkbox, then look
      type [n] "text" [press <keys>…]   replace field n's text (or type at the cursor), then press keys
      key <combo>… [xN]          e.g. key return, key cmd+w, key backspace x4
      scroll <n> up|down [k]     set <n> <value|50%|on|off>     menu [name…]     look menubar
      read <n>                   full text of element n          ocr   text of a window that shows little in look
      point <n> "text"           draw an arrow at n to show the user where something is (don't click it for them)
      highlight <n>              guide <n> "text"  (point and wait for the user to do it)
      quit <app>                 apps
    """

    static let tools: [[String: Any]] = [
        ["name": "cute_desktop",
         "description": "Run one cute-desktop command on the user's Mac and get the screen back as numbered lines.",
         "parameters": ["type": "OBJECT", "properties": ["command": ["type": "STRING", "description": "e.g. open Notes, look menubar, click 5 then type 7 \"hi\""]],
                        "required": ["command"]]],
        ["name": "see",
         "description": "Look at the screen as a picture: a screenshot with element numbers drawn on it, plus the numbered lines.",
         "parameters": ["type": "OBJECT", "properties": ["screen": ["type": "BOOLEAN", "description": "the whole screen instead of the current app's window"]]]],
        ["name": "show",
         "description": "Show your answer or result as text on the user's screen. It is not spoken. Use it for every answer, then stay quiet. A task's result is only accepted with proof from the screen.",
         "parameters": ["type": "OBJECT", "properties": [
            "text": ["type": "STRING"],
            "status": ["type": "STRING", "enum": ["done", "failed", "answer", "question"],
                       "description": "done = a task you did is finished; failed = it didn't work; answer = information; question = you need the user"],
            "proof": ["type": "STRING", "description": "For done (and answers read from the screen): the line from the latest screen that shows it, copied exactly"]],
                        "required": ["text", "status"]]],
    ]

    // MARK: websocket

    private func send(_ obj: [String: Any]) {
        guard let data = try? JSONSerialization.data(withJSONObject: obj), let s = String(data: data, encoding: .utf8) else { return }
        sendQ.async { [weak self] in self?.ws?.send(.string(s)) { _ in } }
    }

    private func receive() {
        ws?.receive { [weak self] result in
            guard let self else { return }
            switch result {
            case .success(let m):
                var data: Data?
                switch m {
                case .data(let d): data = d
                case .string(let s): data = s.data(using: .utf8)
                @unknown default: break
                }
                if let data, let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any] { self.handle(obj) }
                self.receive()
            case .failure(let e):
                self.lock.lock(); let wasStopped = self.stopped; self.lock.unlock()
                if !wasStopped {
                    let reason = self.ws?.closeReason.flatMap { String(data: $0, encoding: .utf8) } ?? e.localizedDescription
                    self.main { self.onError?("Gemini: \(reason)") }
                }
            }
        }
    }

    private func main(_ f: @escaping () -> Void) { DispatchQueue.main.async(execute: f) }

    private func handle(_ m: [String: Any]) {
        if m["setupComplete"] != nil {
            lock.lock(); ready = true; lock.unlock()
            main { self.onReady?() }
        }
        if let u = m["sessionResumptionUpdate"] as? [String: Any], let h = u["newHandle"] as? String, !h.isEmpty {
            Self.resumeHandle = h; Self.resumeAt = Date()
        }
        if let sc = m["serverContent"] as? [String: Any] {
            if let t = (sc["inputTranscription"] as? [String: Any])?["text"] as? String, !t.isEmpty {
                if !userTalking {   // a new exchange starts when the user talks again
                    userTalking = true
                    newExchange()
                    main { self.onUserStart?() }
                }
                userText += t
                let text = userText.trimmingCharacters(in: .whitespaces)
                main { self.onUserText?(text) }
            }
            if (sc["interrupted"] as? Bool) == true { flushSpeech() }
            if let parts = (sc["modelTurn"] as? [String: Any])?["parts"] as? [[String: Any]] {
                userTalking = false
                for p in parts {
                    if let d = p["inlineData"] as? [String: Any], (d["mimeType"] as? String ?? "").hasPrefix("audio/pcm"),
                       let b64 = d["data"] as? String, let audio = Data(base64Encoded: b64), !shown {
                        play(audio)
                    }
                }
            }
            if let t = (sc["outputTranscription"] as? [String: Any])?["text"] as? String, !t.isEmpty, !shown {
                spoken += t
                let s = spoken.trimmingCharacters(in: .whitespaces)
                main { self.onSpeech?(s) }
            }
            if (sc["turnComplete"] as? Bool) == true { main { self.onTurnComplete?() } }
        }
        if (sc_turnDone(m)) { Self.trace("user: \(userText)  | said: \(spoken)") }
        if let calls = (m["toolCall"] as? [String: Any])?["functionCalls"] as? [[String: Any]] {
            userTalking = false
            for c in calls { runTool(c) }
        }
        if m["toolCallCancellation"] != nil, let p = running, p.isRunning { p.terminate() }
        if let g = m["goAway"] as? [String: Any] { NSLog("gemini goAway \(g)") }
        if let e = m["error"] { main { self.onError?("Gemini: \(e)") } }
    }

    // MARK: tools

    private func sc_turnDone(_ m: [String: Any]) -> Bool {
        ((m["serverContent"] as? [String: Any])?["turnComplete"] as? Bool) == true
    }

    private func runTool(_ call: [String: Any]) {
        let name = call["name"] as? String ?? ""
        let id = call["id"] as? String
        let args = call["args"] as? [String: Any] ?? [:]
        func respond(_ output: String) {
            var r: [String: Any] = ["name": name, "response": ["output": output]]
            if let id { r["id"] = id }
            send(["toolResponse": ["functionResponses": [r]]])
        }
        switch name {
        case "show":
            var text = (args["text"] as? String ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            let status = args["status"] as? String ?? "answer"
            let proof = args["proof"] as? String ?? ""
            // Check a claimed result against what the tools actually saw (on toolQ, after any running command).
            var verdict: String?
            toolQ.sync {
                verdict = self.check(status: status, proof: proof)
                if verdict != nil { self.rejected += 1 }
                if verdict != nil, self.rejected > 2 {   // still unproven: show it, but honestly
                    text = "Not sure this worked, please check: " + text
                    verdict = nil
                }
            }
            Self.trace("show [\(status)] \(text) | proof: \(proof)" + (verdict.map { " | REJECTED: \($0)" } ?? ""))
            if let v = verdict { respond(v); return }
            shown = true
            flushSpeech()   // it's on screen now: don't also read it out
            main { self.onShow?(text) }
            respond("shown")
        case "see":
            let whole = (args["screen"] as? Bool) == true
            main { self.onToolStart?("see") }
            toolQ.async {
                let (out, ok) = self.cuteRun(whole ? ["see", "screen"] : ["see"])
                self.record(["see"], out, ok)
                if ok, self.acted { self.sawImage = true }
                let lines = out.split(separator: "\n", maxSplits: 1).map(String.init)
                if let first = lines.first, first.hasPrefix("screenshot "),
                   let path = first.split(separator: " ").dropFirst().first.map(String.init),
                   let jpeg = try? Data(contentsOf: URL(fileURLWithPath: path)) {
                    self.send(["realtimeInput": ["video": ["data": jpeg.base64EncodedString(), "mimeType": "image/jpeg"]]])
                    respond("The screenshot was sent to you as an image (pink tags are element numbers).\n" + (lines.count > 1 ? lines[1] : ""))
                } else {
                    respond(out)
                }
                self.main { self.onToolEnd?() }
            }
        case "cute_desktop":
            var command = (args["command"] as? String ?? "").trimmingCharacters(in: .whitespaces)
            if command.hasPrefix("cute-desktop ") { command = String(command.dropFirst(13)) }
            let words = Self.splitArgs(command)
            main { self.onToolStart?(command) }
            toolQ.async {
                let (out, ok) = self.cuteRun(words)
                self.record(words, out, ok)
                Self.trace("run: \(command)\n    " + out.split(separator: "\n").prefix(3).joined(separator: "\n    ") + (ok ? "" : "  [FAILED]"))
                let first = out.split(separator: "\n").first.map(String.init) ?? ""
                let quiet = ["look", "apps", "read", "menubar"].contains(words.first ?? "")
                if !quiet { self.main { self.onStep?(humanStep(first, cmd: "cute-desktop " + command)) } }
                respond(String(out.prefix(8000)))
                self.main { self.onToolEnd?() }
            }
        default:
            respond("unknown tool")
        }
    }

    /// The cute-desktop next to us in the app bundle, else an installed one.
    static var cutePath: String {
        let bundled = Bundle.main.bundleURL.appendingPathComponent("Contents/Helpers/cute-desktop").path
        if FileManager.default.isExecutableFile(atPath: bundled) { return bundled }
        return FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent(".local/bin/cute-desktop").path
    }

    private func cute(_ args: [String]) -> String { cuteRun(args).0 }

    private func cuteRun(_ args: [String]) -> (String, Bool) {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: Self.cutePath)
        p.arguments = args
        var env = ProcessInfo.processInfo.environment
        env["CUTE_DESKTOP_WORKER"] = "voice"
        p.environment = env
        let pipe = Pipe()
        p.standardOutput = pipe
        p.standardError = pipe
        do { try p.run() } catch { return ("error: \(error.localizedDescription)", false) }
        running = p
        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        running = nil
        return (String(data: data, encoding: .utf8) ?? "", p.terminationStatus == 0)
    }

    /// ~/Library/Logs/Cute Touch/gemini.log: what the agent heard, ran and got back.
    static func trace(_ line: String) {
        let dir = FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent("Library/Logs/Cute Touch")
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        let url = dir.appendingPathComponent("gemini.log")
        let f = DateFormatter(); f.dateFormat = "HH:mm:ss.SSS"
        let data = Data((f.string(from: Date()) + " " + line + "\n").utf8)
        if let h = try? FileHandle(forWritingTo: url) { h.seekToEndOfFile(); h.write(data); try? h.close() }
        else { try? data.write(to: url) }
    }

    // MARK: checking results

    static let readOnly: Set<String> = ["look", "read", "apps", "ocr", "point", "highlight", "spotlight", "note", "guide", "clear", "see", "tell"]

    /// Remember what a command did and what the screen looked like after it (on toolQ).
    private func record(_ words: [String], _ out: String, _ ok: Bool) {
        // Steps of a chain start the command and follow each "then".
        var heads = [words.first ?? ""]
        for (i, w) in words.enumerated() where w == "then" && i + 1 < words.count { heads.append(words[i + 1]) }
        let didAct = heads.contains { !Self.readOnly.contains($0) }
        if didAct { acted = true; evidence = ""; sawImage = false }
        lastError = ok ? nil : (out.split(separator: "\n").first.map(String.init) ?? "failed")
        // Only screen lines count as proof ("3 switch "Dark" = on"), not the command's own "clicked …".
        // The screen printout starts at its `app "…"` line; anything before is the command's own report.
        let lines = out.split(separator: "\n")
        let screen = lines.firstIndex(where: { $0.hasPrefix("app ") }).map { Array(lines[$0...]) }
            ?? lines.filter { !$0.hasPrefix("error") && !$0.hasPrefix("note:") }
        evidence += screen.joined(separator: "\n") + "\n"
        if out.contains("nothing on screen changed") { lastError = "nothing on screen changed after the last action" }
    }

    private static func tokens(_ s: String) -> [String] {
        s.lowercased().split(whereSeparator: { !$0.isLetter && !$0.isNumber }).map(String.init)
    }

    /// nil = fine to show; otherwise what to tell Gemini instead.
    private func check(status: String, proof: String) -> String? {
        if status == "question" || status == "failed" { return nil }
        if status == "done" && !acted {
            return "Not shown: nothing has been done on the Mac yet in this request. Do the task with cute_desktop first."
        }
        guard acted else { return nil }   // a plain answer with no actions
        if let e = lastError {
            return "Not shown: the last step didn't work (\(e)). Look at the screen, fix it or try another way, or show status failed."
        }
        // The proof's words should all be on the screen seen since the last action.
        let p = Self.tokens(proof).filter { $0.count > 1 || $0.first!.isNumber }
        if p.isEmpty {
            return "Not shown: add proof, the line from the current screen that shows it worked. If you can't see it, run look (or see) first."
        }
        if sawImage { return nil }   // checked by eye on a screenshot: can't verify the words
        let seen = Set(Self.tokens(evidence))
        let found = p.filter(seen.contains).count
        if Double(found) / Double(p.count) < 0.8 {
            return "Not shown: that proof isn't on the screen after your last action. Run look (or see), and if the result isn't there, it didn't work: retry or show status failed."
        }
        return nil
    }

    /// Shell-like words: spaces split, quotes group, backslash escapes.
    static func splitArgs(_ s: String) -> [String] {
        var out: [String] = [], cur = "", quote: Character? = nil, escaped = false, has = false
        for ch in s {
            if escaped { cur.append(ch); escaped = false; continue }
            if ch == "\\" { escaped = true; continue }
            if let q = quote {
                if ch == q { quote = nil } else { cur.append(ch) }
                continue
            }
            if ch == "\"" || ch == "'" { quote = ch; has = true; continue }
            if ch == " " { if has || !cur.isEmpty { out.append(cur); cur = ""; has = false }; continue }
            cur.append(ch)
        }
        if has || !cur.isEmpty { out.append(cur) }
        return out
    }

    // MARK: audio

    private func startAudio() throws {
        var lastError: Error?
        for vp in [true, false] {
            do { try buildEngine(voiceProcessing: vp); return } catch {
                lastError = error
                engine?.stop(); engine = nil; player = nil
            }
        }
        throw lastError ?? VoiceEngine.VoiceError("audio engine failed")
    }

    private func buildEngine(voiceProcessing: Bool) throws {
        let e = AVAudioEngine()
        engine = e
        let input = e.inputNode
        _ = e.outputNode
        if voiceProcessing {
            // Echo cancellation: Gemini hears the user, not itself.
            try input.setVoiceProcessingEnabled(true)
            if #available(macOS 14.0, *) {
                input.voiceProcessingOtherAudioDuckingConfiguration = .init(enableAdvancedDucking: false, duckingLevel: .min)
            }
        }
        let inFmt = input.outputFormat(forBus: 0)
        guard inFmt.sampleRate > 0, inFmt.channelCount > 0 else { throw VoiceEngine.VoiceError("no microphone input") }
        input.installTap(onBus: 0, bufferSize: AVAudioFrameCount(inFmt.sampleRate / 25), format: nil) { [weak self] buf, _ in
            self?.mic(buf)
        }
        e.prepare()
        try e.start()
        // With voice processing on, the engine won't start with a player already connected: attach it after.
        let p = AVAudioPlayerNode()
        e.attach(p)
        e.connect(p, to: e.mainMixerNode, format: outFormat)
        if !e.isRunning { try e.start() }
        p.play()
        player = p
    }

    /// Mic audio -> 16 kHz 16-bit mono -> Gemini.
    private func mic(_ buf: AVAudioPCMBuffer) {
        lock.lock(); let ok = ready && !stopped; lock.unlock()
        guard ok, let src = buf.floatChannelData?[0], buf.frameLength > 0 else { return }
        let rate = buf.format.sampleRate
        guard let mono = AVAudioFormat(standardFormatWithSampleRate: rate, channels: 1),
              let m = AVAudioPCMBuffer(pcmFormat: mono, frameCapacity: buf.frameLength) else { return }
        m.frameLength = buf.frameLength
        m.floatChannelData![0].update(from: src, count: Int(buf.frameLength))
        if converter == nil || converterRate != rate {
            converter = AVAudioConverter(from: mono, to: micFormat)
            converterRate = rate
        }
        guard let conv = converter,
              let out = AVAudioPCMBuffer(pcmFormat: micFormat, frameCapacity: AVAudioFrameCount(Double(m.frameLength) * 16000 / rate) + 32) else { return }
        var fed = false
        var err: NSError?
        conv.convert(to: out, error: &err) { _, status in
            if fed { status.pointee = .noDataNow; return nil }
            fed = true
            status.pointee = .haveData
            return m
        }
        guard out.frameLength > 0, let samples = out.int16ChannelData?[0] else { return }
        let data = Data(bytes: samples, count: Int(out.frameLength) * 2)
        send(["realtimeInput": ["audio": ["data": data.base64EncodedString(), "mimeType": "audio/pcm;rate=16000"]]])
    }

    /// Gemini's voice: 24 kHz 16-bit mono PCM.
    private func play(_ pcm: Data) {
        guard let player, pcm.count >= 2 else { return }
        let n = pcm.count / 2
        guard let b = AVAudioPCMBuffer(pcmFormat: outFormat, frameCapacity: AVAudioFrameCount(n)) else { return }
        b.frameLength = AVAudioFrameCount(n)
        let dst = b.floatChannelData![0]
        pcm.withUnsafeBytes { raw in
            let s = raw.bindMemory(to: Int16.self)
            for i in 0..<n { dst[i] = Float(Int16(littleEndian: s[i])) / 32768 }
        }
        lock.lock(); queued += 1; let first = queued == 1; lock.unlock()
        if first { main { self.onSpeaking?(true) } }
        player.scheduleBuffer(b, completionCallbackType: .dataPlayedBack) { [weak self] _ in
            guard let self else { return }
            self.lock.lock(); self.queued = max(0, self.queued - 1); let done = self.queued == 0; self.lock.unlock()
            if done { self.main { self.onSpeaking?(false) } }
        }
        if !player.isPlaying { player.play() }
    }

    private func flushSpeech() {
        guard let player else { return }
        player.stop()
        lock.lock(); queued = 0; lock.unlock()
        player.play()
        main { self.onSpeaking?(false) }
    }
}

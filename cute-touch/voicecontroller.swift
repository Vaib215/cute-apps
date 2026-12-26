// Voice commands: listen (echo-cancelled), send what the user says to the local agent runner
// (cute-agent), let them steer or stop it mid-task, and speak its short replies.
import AppKit
import SwiftUI

/// What the caption bubble under the pet shows.
struct VoiceStep: Equatable { var text: String; var worker: String }

final class VoiceCaption: ObservableObject {
    enum Mode { case hidden, listening, working, speaking, stopped }
    @Published var mode: Mode = .hidden
    @Published var heard = ""      // live transcript of the user
    @Published var status = ""     // one-line status under the title
    @Published var steps: [VoiceStep] = []   // what the agent did, in plain words
    @Published var reply = ""      // the agent's answer (fades) or question (stays)
    @Published var replyWorker = "voice"
    @Published var busyWorkers: Set<String> = []   // parallel tasks running (voice, voice2…)
    @Published var multi = false   // more than one worker this session: tag lines with their colour
    @Published var isQuestion = false
    @Published var slow = false    // a step is taking a while
}

final class VoiceController {
    let caption = VoiceCaption()
    private var engine: VoiceEngine?
    // Gemini Live backend (VoiceBackend = gemini, the default once ~/.config/cute-touch/gemini.key exists).
    private var gemini: GeminiLive?
    private let illustrator = Illustrator()
    private var geminiSpeaking = false
    private var toolsRunning = 0
    private var useGemini: Bool {
        let b = UserDefaults.standard.string(forKey: "VoiceBackend")
        return b == "gemini" || (b == nil && GeminiLive.hasKey)
    }
    private var events: URLSessionDataTask?
    private var eventsBuffer = Data()
    private var taskRunning = false
    /// Follow-ups continue the same agent conversation until it's been quiet this long.
    private var lastTurn: Date = .distantPast
    private let conversationGap: TimeInterval = 300
    // Speaking up while working: short progress lines so a long task isn't silent.
    private var taskStarted: Date = .distantPast
    private var lastSpoken: Date = .distantPast
    private var heartbeats = 0
    private var heartbeat: Timer?
    private var awaitingAnswer = false

    /// What gets spoken: "questions" (default), "replies" (questions + final answers) or "all".
    private var speakPolicy: String { UserDefaults.standard.string(forKey: "VoiceSpeak") ?? "questions" }

    private func say(_ text: String, kind: String = "progress") {
        let p = speakPolicy
        let allowed = kind == "question" || (kind == "reply" && p != "questions") || p == "all"
        guard allowed else { return }
        lastSpoken = Date()
        engine?.speak(text)
    }

    private var replyFade: DispatchWorkItem?
    /// Show the answer on screen; questions stay until answered, answers fade.
    /// Write an answer on the screen in an empty spot (cute-desktop tell); "" removes it.
    private var lastTold = ""
    private var spokeQuestion = false   // Gemini asked something out loud this turn
    func tellOnScreen(_ raw: String, worker: String = "voice") {
        let text = Self.clean(raw)
        guard text != lastTold else { return }
        lastTold = text
        let p = Process()
        p.executableURL = URL(fileURLWithPath: GeminiLive.cutePath)
        p.arguments = ["tell", text]
        var env = ProcessInfo.processInfo.environment
        env["CUTE_DESKTOP_WORKER"] = worker
        p.environment = env
        p.standardOutput = FileHandle.nullDevice
        p.standardError = FileHandle.nullDevice
        try? p.run()
    }

    /// Drop model junk: long hex/id runs ("D137603E13600EBAB…"), stuck to words or not.
    static func clean(_ s: String) -> String {
        var t = s.replacingOccurrences(of: #"[0-9A-Fa-f]{16,}"#, with: " ", options: .regularExpression)
        t = t.replacingOccurrences(of: #"\s{2,}"#, with: " ", options: .regularExpression)
        return t.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    private func showReply(_ raw: String, worker: String = "voice") {
        let text = Self.clean(raw)
        replyFade?.cancel()
        tellOnScreen(text, worker: worker)
        caption.reply = text
        caption.replyWorker = worker
        caption.isQuestion = text.hasSuffix("?")
        guard !caption.isQuestion else { return }
        let w = DispatchWorkItem { [weak self] in
            guard let self, !self.taskRunning else { return }
            withAnimation { self.caption.reply = "" }
            if !self.active { withAnimation { self.caption.mode = .hidden } }
        }
        replyFade = w
        DispatchQueue.main.asyncAfter(deadline: .now() + min(20, 5 + Double(text.count) / 18), execute: w)
    }

    /// "cute-desktop open WhatsApp" → "Opening WhatsApp."; nil for steps not worth saying.
    private func narration(_ cmd: String) -> String? {
        var words = cmd.split(separator: " ").map(String.init)
        if words.first == "cute-desktop" { words.removeFirst() }
        guard let verb = words.first else { return nil }
        let rest = words.dropFirst().filter { !$0.hasPrefix("--") }.joined(separator: " ")
            .trimmingCharacters(in: CharacterSet(charactersIn: "\"' "))
        switch verb {
        case "open":
            if rest.hasPrefix("/") || rest.hasPrefix("~") { return "Opening the file." }
            if rest.contains(":") { return "Opening it." }
            return rest.isEmpty ? nil : "Opening \(rest)."
        case "type": return "Typing it."
        default: return nil
        }
    }

    private func startHeartbeat() {
        heartbeat?.invalidate()
        heartbeats = 0
        heartbeat = Timer.scheduledTimer(withTimeInterval: 1, repeats: true) { [weak self] _ in
            guard let self, self.active, self.taskRunning else { return }
            if self.engine?.isSpeaking == true { return }
            let quiet = Date().timeIntervalSince(max(self.lastSpoken, self.taskStarted))
            self.caption.slow = quiet > 8
            if quiet > 8, self.heartbeats < 2 {
                self.heartbeats += 1
                self.say(self.heartbeats == 1 ? "Still on it." : "Almost there.")   // spoken only with VoiceSpeak=all
            }
        }
    }
    private var active = false
    private var idleTimer: Timer?
    private var escMonitor: Any?
    private var lastEsc: TimeInterval = 0
    private let base = URL(string: "http://127.0.0.1:8790")!
    var isActive: Bool { active }
    /// The pet reacts (bounce) to things happening.
    var onBounce: (() -> Void)?

    // MARK: session

    /// Load the voice engine (and the Siri voice, ~2–3 s) ahead of the first command.
    func prewarm() {
        guard engine == nil, !useGemini else { return }
        engine = VoiceEngine(localeIDs: UserDefaults.standard.stringArray(forKey: "VoiceLocales") ?? ["en-IN", "hi-IN"])
        ensureAgent()
    }

    /// Gesture entry point: start a voice session, or stop everything if one is running.
    func toggle() {
        if active { stopAll(reason: "Stopped") } else { start() }
    }

    /// Voice commands drive other apps through cute-desktop, which runs as Cute Touch's child, so
    /// Cute Touch itself needs Accessibility. Ask for it (and open the right Settings page) if missing.
    @discardableResult
    static func ensureAccessibility(prompt: Bool = true) -> Bool {
        if AXIsProcessTrusted() { return true }
        guard prompt else { return false }
        _ = AXIsProcessTrustedWithOptions(["AXTrustedCheckOptionPrompt": true] as CFDictionary)
        if let url = URL(string: "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility") {
            NSWorkspace.shared.open(url)
        }
        return false
    }

    /// A typed request: the same agent, without opening the mic.
    func ask(_ text: String) {
        if active, let g = gemini { g.sendText(text); caption.heard = text; caption.mode = .working; armIdle(); return }
        if active { handle(.final(text)); return }
        typed = text
        start()
        typed = nil
    }
    private var typed: String?

    func start() {
        guard Self.ensureAccessibility() else {
            caption.heard = ""
            caption.mode = .stopped
            caption.status = "Turn on Cute Touch in Settings → Privacy & Security → Accessibility, then try again."
            DispatchQueue.main.asyncAfter(deadline: .now() + 8) { [weak self] in
                guard let self, !self.active else { return }
                withAnimation { self.caption.mode = .hidden }
            }
            return
        }
        if useGemini { startGemini(); return }
        active = true
        caption.heard = ""
        caption.status = ""
        caption.mode = .listening
        ensureAgent()
        connectEvents()
        watchEsc()
        if let typed { handle(.final(typed)); return }
        let e = engine ?? VoiceEngine(localeIDs: UserDefaults.standard.stringArray(forKey: "VoiceLocales") ?? ["en-IN", "hi-IN"])
        engine = e
        e.onEvent = { [weak self] ev in self?.handle(ev) }
        Task { @MainActor in
            do { try await e.start() } catch {
                self.caption.status = "Mic/speech unavailable: \(error.localizedDescription)"
                self.finishSoon(after: 4)
            }
        }
        armIdle()
    }

    /// Hard stop: agent, speech, drawings, mic.
    func stopAll(reason: String) {
        GeminiLive.trace("stopped: \(reason)")
        illustrator.clear()
        if let g = gemini {
            g.interrupt(); g.stop(); gemini = nil
            toolsRunning = 0; geminiSpeaking = false
            _ = try? Process.run(URL(fileURLWithPath: GeminiLive.cutePath), arguments: ["clear"])
        } else {
            post("/stop", nil)
        }
        engine?.stopSpeaking()
        engine?.stop()
        taskRunning = false
        caption.busyWorkers = []
        caption.mode = .stopped
        caption.status = reason
        endSession(after: 1.2)
    }

    private func endSession(after: TimeInterval) {
        active = false
        gemini?.stop(); gemini = nil
        toolsRunning = 0; geminiSpeaking = false
        heartbeat?.invalidate()
        idleTimer?.invalidate()
        if let m = escMonitor { NSEvent.removeMonitor(m); escMonitor = nil }
        events?.cancel(); events = nil
        DispatchQueue.main.asyncAfter(deadline: .now() + after) { [weak self] in
            guard let self, !self.active, self.caption.reply.isEmpty || self.caption.mode == .stopped else { return }
            withAnimation { self.caption.mode = .hidden }
        }
    }

    private func finishSoon(after: TimeInterval) {
        engine?.stop()
        endSession(after: after)
    }

    /// Close the mic after a quiet spell with nothing running.
    private func armIdle() {
        idleTimer?.invalidate()
        // Gemini keeps listening longer: with no panel, the panda's glow is the only sign the mic is on.
        let quiet: TimeInterval = useGemini ? (awaitingAnswer ? 60 : 30) : (awaitingAnswer ? 30 : 10)
        idleTimer = Timer.scheduledTimer(withTimeInterval: quiet, repeats: false) { [weak self] _ in
            guard let self, self.active, !self.taskRunning, !self.geminiSpeaking, !self.illustrator.active, !(self.engine?.isSpeaking ?? false) else { self?.armIdle(); return }
            GeminiLive.trace("mic off: \(Int(quiet)) s quiet")
            NSSound(named: "Pop")?.play()   // heard, so a closed mic isn't a surprise
            self.finishSoon(after: 0.5)
        }
    }

    // MARK: Gemini Live

    private func startGemini() {
        active = true
        caption.heard = ""
        caption.status = "Connecting…"
        caption.steps = []
        caption.reply = ""
        caption.isQuestion = false
        caption.multi = false
        caption.busyWorkers = []
        caption.mode = .listening
        awaitingAnswer = false
        watchEsc()
        let g = GeminiLive()
        gemini = g
        let first = typed
        g.textOnly = first != nil
        var sentFirst = false
        g.onReady = { [weak self, weak g] in
            self?.caption.status = ""
            if let first, !sentFirst { sentFirst = true; self?.caption.heard = first; self?.caption.mode = .working; g?.sendText(first) }
        }
        g.onUserStart = { [weak self] in
            guard let self, self.active else { return }
            self.onBounce?()
            self.illustrator.hush()
            self.replyFade?.cancel()
            if self.caption.isQuestion { self.tellOnScreen("") }   // they're answering it
            self.lastTold = ""
            if self.toolsRunning == 0 { self.caption.steps = [] }
            self.caption.reply = ""
            self.caption.isQuestion = false
            self.awaitingAnswer = false
            self.armIdle()
        }
        g.onUserText = { [weak self] t in
            guard let self, self.active else { return }
            let norm = t.lowercased().trimmingCharacters(in: CharacterSet.punctuationCharacters.union(.whitespaces))
            if ["stop", "stop it", "stop stop", "ruko", "cancel"].contains(norm) { self.stopAll(reason: "Stopped"); return }
            self.caption.heard = t
            self.armIdle()
        }
        g.onToolStart = { [weak self] _ in
            guard let self, self.active else { return }
            self.toolsRunning += 1
            self.taskRunning = true
            self.caption.busyWorkers = ["voice"]
            self.caption.slow = false
            self.caption.mode = .working
            self.armIdle()
        }
        g.onToolEnd = { [weak self] in
            guard let self else { return }
            self.toolsRunning = max(0, self.toolsRunning - 1)
            self.taskRunning = self.toolsRunning > 0
            if !self.taskRunning { self.caption.busyWorkers = [] }
            self.armIdle()
        }
        g.onStep = { [weak self] s in self?.caption.steps.append(VoiceStep(text: s, worker: "voice")) }
        g.onShow = { [weak self] text in
            guard let self, self.active else { return }
            self.showReply(text)
            self.awaitingAnswer = text.hasSuffix("?")
            self.armIdle()
        }
        g.onDraw = { [weak self, weak g] what, picture in
            guard let self, self.active else { return }
            if what.isEmpty { self.illustrator.clear(); return }
            self.illustrator.say = g?.textOnly == false ? { [weak g] in g?.narrate($0) } : nil
            self.illustrator.onEnd = { [weak self] problem in
                guard let self, self.active else { return }
                if let problem { self.showReply(problem) }
                self.armIdle()
            }
            self.illustrator.draw(what, screen: picture)
            self.armIdle()
        }
        // What Gemini says is heard, not written: only show() answers go on screen (its live
        // transcript also carries junk like ids).
        g.onSpeech = { [weak self] s in self?.spokeQuestion = s.hasSuffix("?") }
        g.onSpeaking = { [weak self] on in
            guard let self, self.active else { return }
            self.geminiSpeaking = on
            self.illustrator.speaking(on)
            self.caption.mode = on ? .speaking : (self.taskRunning ? .working : .listening)
            self.armIdle()
        }
        g.onTurnComplete = { [weak self] in
            guard let self, self.active else { return }
            self.illustrator.turnComplete()
            if self.toolsRunning == 0 {
                self.taskRunning = false
                self.caption.busyWorkers = []
                if !self.geminiSpeaking { self.caption.mode = .listening }
            }
            if !self.caption.reply.isEmpty { self.showReply(self.caption.reply) }   // fades unless it's a question
            self.awaitingAnswer = self.caption.isQuestion || self.spokeQuestion
            self.spokeQuestion = false
            self.lastTurn = Date()
            self.armIdle()
        }
        g.onError = { [weak self] msg in
            GeminiLive.trace("error shown: \(msg)")
            guard let self, self.active else { return }
            self.showReply(msg)
            self.finishSoon(after: 6)
        }
        do { try g.start() } catch {
            showReply(error.localizedDescription)
            finishSoon(after: 6)
        }
        armIdle()
    }

    // MARK: voice events

    private func handle(_ ev: VoiceEvent) {
        guard active else { return }
        switch ev {
        case .listening:
            if caption.mode != .working { caption.mode = .listening }
        case .speechStarted, .bargeIn:
            armIdle()
        case .partial(let t):
            caption.heard = t
            armIdle()
        case .stopWord:
            stopAll(reason: "Stopped")
        case .final(let t):
            let text = t.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !text.isEmpty else { return }
            caption.heard = text
            onBounce?()
            if taskRunning {
                caption.status = isParallel(text) ? "Starting that alongside…" : "Changing plan…"
                post("/steer", ["text": text])
            } else if Date().timeIntervalSince(lastTurn) < conversationGap {
                // A follow-up ("yes, send it"): same conversation, so the agent keeps the context.
                caption.status = "On it…"
                taskRunning = true
                post("/steer", ["text": text])
            } else {
                caption.status = "On it…"
                taskRunning = true
                post("/task", ["text": text])
            }
            lastTurn = Date()
            taskStarted = Date()
            awaitingAnswer = false
            replyFade?.cancel()
            if caption.busyWorkers.isEmpty { caption.steps = []; caption.multi = false }
            caption.reply = ""
            caption.isQuestion = false
            caption.slow = false
            startHeartbeat()
            caption.mode = .working
            armIdle()
        case .speakingStarted:
            caption.mode = .speaking
        case .speakingFinished:
            caption.mode = taskRunning ? .working : .listening
            armIdle()
        case .error(let m):
            caption.status = m
        }
    }

    // MARK: agent runner (cute-agent on 127.0.0.1:8790)

    /// The runner ships inside the app (Contents/Resources/agent); `AgentScript` points at another copy.
    private var agentScript: String {
        UserDefaults.standard.string(forKey: "AgentScript")
            ?? Bundle.main.resourceURL!.appendingPathComponent("agent/cute-agent.py").path
    }

    private var runner: Process?
    private var runnerStarted = Date.distantPast

    /// Start the runner if it isn't answering. It quits by itself after a long unused spell, and when we're gone.
    private func ensureAgent() {
        var req = URLRequest(url: base.appendingPathComponent("health"))
        req.timeoutInterval = 0.5
        URLSession.shared.dataTask(with: req) { [weak self] _, resp, _ in
            guard (resp as? HTTPURLResponse)?.statusCode != 200 else { return }
            DispatchQueue.main.async { self?.startAgent() }
        }.resume()
    }

    private func startAgent() {
        // Every failed request asks for a runner: don't start another while one is starting or can't start.
        guard runner?.isRunning != true, Date().timeIntervalSince(runnerStarted) > 1 else { return }
        runnerStarted = Date()
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/usr/bin/python3")
        p.arguments = ["-I", agentScript]
        var env = ProcessInfo.processInfo.environment
        env["PATH"] = (env["PATH"] ?? "") + ":/opt/homebrew/bin:\(NSHomeDirectory())/.local/bin"
        env["CUTE_AGENT_APP_PID"] = String(ProcessInfo.processInfo.processIdentifier)
        p.environment = env
        p.standardOutput = FileHandle.nullDevice
        p.standardError = FileHandle.nullDevice
        try? p.run()
        runner = p
    }

    private func post(_ path: String, _ body: [String: String]?) {
        var req = URLRequest(url: base.appendingPathComponent(path))
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try? JSONSerialization.data(withJSONObject: body ?? [:])
        req.timeoutInterval = 5
        // A new task or a stop replaces what's still waiting for the runner, so a stopped command can't arrive late.
        if path != "/steer" { postRound += 1 }
        let round = postRound
        // The runner may still be starting (over 2 s on a slow Mac), or be gone: retry for a while.
        let deadline = Date() + 10
        func send() {
            URLSession.shared.dataTask(with: req) { [weak self] _, resp, err in
                if err != nil || resp == nil, Date() < deadline {
                    self?.ensureAgent()
                    DispatchQueue.main.asyncAfter(deadline: .now() + 0.4) { if self?.postRound == round { send() } }
                }
            }.resume()
        }
        send()
    }

    private var postRound = 0

    private lazy var sseSession: URLSession = {
        let cfg = URLSessionConfiguration.default
        cfg.timeoutIntervalForRequest = 3600
        cfg.timeoutIntervalForResource = 3600
        return URLSession(configuration: cfg, delegate: SSEDelegate(self), delegateQueue: .main)
    }()

    private func connectEvents(retries: Int = 20) {
        events?.cancel()
        eventsBuffer = Data()
        var req = URLRequest(url: base.appendingPathComponent("events"))
        req.setValue("text/event-stream", forHTTPHeaderField: "Accept")
        let t = sseSession.dataTask(with: req)
        events = t
        t.resume()
        sseRetries = retries
    }
    fileprivate var sseRetries = 0

    fileprivate func sseFailed() {
        guard active, sseRetries > 0 else { return }
        ensureAgent()
        let left = sseRetries - 1
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.5) { [weak self] in self?.connectEvents(retries: left) }
    }

    fileprivate func sseData(_ d: Data) {
        eventsBuffer.append(d)
        while let r = eventsBuffer.range(of: Data("\n\n".utf8)) {
            let chunk = String(decoding: eventsBuffer[..<r.lowerBound], as: UTF8.self)
            eventsBuffer.removeSubrange(..<r.upperBound)
            for line in chunk.split(separator: "\n") where line.hasPrefix("data:") {
                let json = line.dropFirst(5).trimmingCharacters(in: .whitespaces)
                if let obj = try? JSONSerialization.jsonObject(with: Data(json.utf8)) as? [String: Any] { agentEvent(obj) }
            }
        }
    }

    /// Same words the runner treats as "start this alongside" (cute-agent.py PARALLEL_RE).
    private func isParallel(_ t: String) -> Bool {
        let l = t.lowercased()
        return ["also ", "meanwhile", "at the same time", "in parallel", "simultaneously", "in the background",
                "side by side", "separately", "while you"].contains { l.hasPrefix($0) || l.hasPrefix("and " + $0) }
            || ["at the same time", "in parallel", "simultaneously", "in the background", "meanwhile"].contains { l.contains($0) }
    }

    private func agentEvent(_ e: [String: Any]) {
        guard active else { return }
        let type = e["type"] as? String ?? ""
        let worker = e["worker"] as? String ?? "voice"
        if worker != "voice" { caption.multi = true }
        switch type {
        case "step":
            let cmd = e["cmd"] as? String ?? ""
            if let s = e["summary"] as? String, !cmd.contains(" look"), !cmd.hasSuffix(" apps") {
                caption.steps.append(VoiceStep(text: humanStep(s, cmd: cmd), worker: worker))
            }
            caption.slow = false
            lastSpoken = Date()
            armIdle()
        case "status":
            let state = e["state"] as? String ?? ""
            if state == "thinking" || state == "acting" { caption.busyWorkers.insert(worker) }
            else if state == "idle" || state == "stopped" { caption.busyWorkers.remove(worker) }
            // Speak before an action starts: "show me how" instructions, and short progress lines.
            guard state == "acting", let cmd = e["cmd"] as? String else { break }
            if cmd.contains(" guide ") {
                let parts = cmd.components(separatedBy: "\"")
                if parts.count >= 2, !parts[1].isEmpty { showReply(parts[1], worker: worker); say(parts[1], kind: "question") }
            } else if Date().timeIntervalSince(taskStarted) > 2, Date().timeIntervalSince(lastSpoken) > 3,
                      engine?.isSpeaking != true, let line = narration(cmd) {
                say(line)
            }
        case "say":
            // Shown, not spoken: the final reply ("done") is what gets read aloud, once.
            if let t = e["text"] as? String, !t.isEmpty { caption.status = String(t.prefix(120)) }
        case "done":
            caption.busyWorkers.remove(worker)
            let others = !caption.busyWorkers.isEmpty   // another parallel task is still going
            taskRunning = others
            var t = (e["text"] as? String) ?? ""
            for p in ["DONE:", "FAILED:"] where t.hasPrefix(p) { t = String(t.dropFirst(p.count)).trimmingCharacters(in: .whitespaces) }
            caption.status = t
            if !others { heartbeat?.invalidate() }
            caption.slow = false
            if !t.isEmpty {
                showReply(t, worker: worker)
                say(t, kind: t.hasSuffix("?") ? "question" : "reply")
            }
            awaitingAnswer = t.hasSuffix("?")
            if !others { caption.heard = "" }
            caption.mode = others ? .working : .listening
            lastTurn = Date()
            armIdle()
        case "stopped":
            caption.busyWorkers.remove(worker)
            taskRunning = !caption.busyWorkers.isEmpty
            if !taskRunning { heartbeat?.invalidate() }
        case "error":
            caption.busyWorkers.remove(worker)
            taskRunning = !caption.busyWorkers.isEmpty
            let msg = (e["message"] as? String) ?? (e["text"] as? String) ?? "Something went wrong"
            caption.status = ""
            showReply(msg, worker: worker)
            if !taskRunning { heartbeat?.invalidate(); caption.mode = .listening }
        default: break
        }
    }

    // MARK: Esc Esc = stop

    private func watchEsc() {
        guard escMonitor == nil else { return }
        escMonitor = NSEvent.addGlobalMonitorForEvents(matching: .keyDown) { [weak self] e in
            guard let self, e.keyCode == 53 else { return }
            let now = ProcessInfo.processInfo.systemUptime
            if now - self.lastEsc < 1.0 { self.stopAll(reason: "Stopped (Esc Esc)") }
            self.lastEsc = now
        }
    }
}

private final class SSEDelegate: NSObject, URLSessionDataDelegate {
    weak var owner: VoiceController?
    init(_ o: VoiceController) { owner = o }
    func urlSession(_ s: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) { owner?.sseData(data) }
    func urlSession(_ s: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        if let e = error as? URLError, e.code == .cancelled { return }
        owner?.sseFailed()
    }
}

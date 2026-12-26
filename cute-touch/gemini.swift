// Voice commands through the Gemini Live API: the mic streams to Gemini in realtime (echo-cancelled),
// Gemini operates the Mac through cute-desktop tools, and talks back in its own voice only when it
// needs to (questions, warnings). Answers go to the panel through the `show` tool; anything Gemini
// says after a `show` in the same exchange is not played, so it never reads out what's on screen.
import AppKit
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
    var onDraw: ((String, Data?) -> Void)?       // draw this (over this picture of the screen); empty: take the drawing away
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

    private let urlSession = URLSession(configuration: .default)
    private let sendQ = DispatchQueue(label: "cutetouch.gemini.send")
    private let toolQ = DispatchQueue(label: "cutetouch.gemini.tools")
    private let netQ = DispatchQueue(label: "cutetouch.gemini.connect", qos: .userInitiated)
    private let looking = DispatchGroup()        // the first look at the screen
    private var lookUntil = DispatchTime.now()   // when to stop waiting for it (set once, in start)
    private static let patience: TimeInterval = 20   // seconds without a session before giving up

    // The connection. The mic, the network and the main thread all use these: only with lock held, and briefly.
    private let lock = NSLock()
    private var ws: URLSessionWebSocketTask?
    private var ready = false
    private var stopped = false
    private var wasReady = false                 // there has been a session
    private var awaySince: Date?                 // no session since then; nil also once given up
    private var tries = 0
    private var trouble = "couldn't connect"     // the latest reason, for the user
    private var greeting = ""                    // what was on screen when the user started
    // What to send as soon as there's a session. Only things never sent before: hearing a command
    // twice ("send it") would be worse than missing a word.
    private var waiting: [String] = []
    private var waitingAudio: [String] = []
    private var waitingSize = 0                  // of the audio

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
    private var rejected = 0                     // unproven "done"s sent back this exchange
    private let hands = Hands("voice")           // for the quick things it does itself (used on toolQ)
    private var brain: Brain { hands.brain }
    private let worker = TaskWorker.shared       // for everything else
    private var workerNews = ""                  // what the worker reported, for Gemini's next tool answer
    private var lastShown = ""

    // MARK: lifecycle

    func start() throws {
        Self.trace("session start")
        // The mic first (what's said while connecting is kept, and sent when Gemini is ready), then a look
        // at what's in front while it connects: the agent knows what "this" is before the user finishes the sentence.
        if !textOnly { try startAudio() }
        setUpWorker()
        lookUntil = .now() + 1.5
        DispatchQueue.global(qos: .userInitiated).async(group: looking) { [self] in
            let seen = hands.whatsInFront()
            lock.lock(); greeting = seen; lock.unlock()
        }
        let now = Date()
        lock.lock(); awaySince = now; lock.unlock()
        giveUpLater(since: now)
        netQ.async { [weak self] in self?.connect() }
    }

    private func setUpWorker() {
        hands.onStep = { [weak self] t in self?.main { self?.onStep?(t) } }
        guard TaskWorker.available else { return }
        worker.onStart = { [weak self] in self?.onToolStart?("task") }
        worker.onStep = { [weak self] t in self?.onStep?(t) }
        worker.onFinish = { [weak self] text, ask in
            guard let self else { return }
            self.onToolEnd?()
            guard !text.isEmpty else { return }
            if ask {
                // Gemini has the voice: it asks, and brings the answer back with do_task.
                self.shown = false
                self.send(["realtimeInput": ["text": "[From the task worker, not the user. Say this question to the user out loud, in these words, and nothing else. Give their answer to do_task.] \(text)"]])
            } else {
                self.workerNews = text
                self.shown = true
                self.flushSpeech()
                self.onShow?(text)
            }
        }
        worker.warmUp()
    }

    /// Google ends a Live connection after ~10 minutes (goAway first) or it may drop: reconnect,
    /// resuming the same conversation. The mic keeps running and what it hears waits for the new session.
    private func reconnect(_ old: URLSessionWebSocketTask, _ why: String) {
        // A bad key or model won't get better, so say so soon. Before the first session, "you're offline"
        // shouldn't take long either. Otherwise keep trying until giveUpLater ends it.
        let status = (old.response as? HTTPURLResponse)?.statusCode ?? 0
        let refused = [.invalidFramePayloadData, .policyViolation].contains(old.closeCode) || (400..<500).contains(status)
        lock.lock()
        guard !stopped, old === ws else { lock.unlock(); return }   // already dealt with
        // Turned down while resuming: the old conversation may have expired. Start a new one, or every
        // session would fail until the handle is 10 minutes old.
        if !ready, old.closeCode != .invalid { Self.resumeHandle = nil }
        let limit = refused && !ready ? 3 : wasReady ? Int.max : 6
        ws = nil
        ready = false
        let now = Date(), newlyAway = awaySince == nil
        if newlyAway { awaySince = now }
        tries += 1
        trouble = why
        let n = tries
        if n > limit { awaySince = nil }   // giving up
        lock.unlock()
        old.cancel(with: .goingAway, reason: nil)
        guard n <= limit else { main { self.onError?("Gemini: \(why)") }; return }
        if newlyAway { giveUpLater(since: now) }
        let wait = n == 1 ? 0 : min(2, 0.25 * pow(2, Double(n - 2)))   // at once, then 0.25, 0.5, 1, 2, 2… s
        Self.trace("reconnecting in \(wait) s (\(why))")
        netQ.asyncAfter(deadline: .now() + wait) { [weak self] in self?.connect() }
    }

    /// Still no session after a while, whatever the tries are doing: tell the user.
    private func giveUpLater(since: Date) {
        netQ.asyncAfter(deadline: .now() + Self.patience) { [weak self] in
            guard let self else { return }
            self.lock.lock()
            guard !self.stopped, self.awaySince == since else { self.lock.unlock(); return }
            let task = self.ws
            self.ws = nil
            self.awaySince = nil
            let why = self.trouble
            self.lock.unlock()
            task?.cancel()
            self.main { self.onError?("Gemini: \(why)") }
        }
    }

    private func connect() {
        let key = ((try? String(contentsOf: Self.keyURL, encoding: .utf8)) ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        guard !key.isEmpty else { main { self.onError?("Add a Gemini API key to ~/.config/cute-touch/gemini.key") }; return }
        var req = URLRequest(url: URL(string: Self.endpoint)!)
        req.setValue(key, forHTTPHeaderField: "x-goog-api-key")
        let task = urlSession.webSocketTask(with: req)
        task.maximumMessageSize = 32 << 20
        lock.lock()
        guard !stopped, awaySince != nil else { lock.unlock(); return }   // over while this try was waiting
        ws = task
        lock.unlock()
        task.resume()
        receive(task)
        // The setup says what's on screen, so it waits for the look, but not for long. Without it Gemini
        // is told nothing about the screen, and looks for itself when it needs to.
        DispatchQueue.global(qos: .userInitiated).async { [weak self] in
            guard let self else { return }
            _ = self.looking.wait(timeout: self.lookUntil)
            guard let s = Self.json(self.setupMessage()) else { return }
            self.sendQ.async { task.send(.string(s)) { _ in } }
        }
    }

    /// No mic or speaker: requests come in with sendText (tests, typed requests).
    var textOnly = false

    /// A typed request, handled like a spoken one.
    func sendText(_ text: String) {
        newExchange()
        userText = text
        brain.heard(text, new: true)
        worker.hands.brain.heard(text, new: true)
        send(["realtimeInput": ["text": text]])
    }

    private func newExchange() {
        userText = ""
        shown = false
        lastShown = ""
        spoken = ""
        toolQ.async { self.brain.newExchange(); self.rejected = 0 }
    }

    func stop() {
        Self.trace("session stop")
        lock.lock()
        stopped = true; ready = false
        let task = ws
        ws = nil
        waiting = []; waitingAudio = []; waitingSize = 0
        lock.unlock()
        task?.cancel(with: .goingAway, reason: nil)
        hands.stop()
        worker.stop()
        player?.stop()
        engine?.inputNode.removeTap(onBus: 0)
        engine?.stop()
        engine = nil
        player = nil
    }

    /// Say this sentence of a drawing's explanation.
    func narrate(_ sentence: String) {
        shown = false
        send(["realtimeInput": ["text": "[From the illustrator, not the user. The next part is appearing now. Say exactly this out loud, warmly, and nothing else; no tools.] \(sentence)"]])
    }

    /// Stop talking and stop the current step (the user said stop, or pressed Esc twice).
    func interrupt() {
        hands.cancelCurrent()
        worker.stop()
        flushSpeech()
    }

    // MARK: setup

    private var model: String { UserDefaults.standard.string(forKey: "GeminiModel") ?? "gemini-4-live" }

    private func setupMessage() -> [String: Any] {
        // Only for the first session: by the next one the user may have something else in front.
        lock.lock(); let greeting = wasReady ? "" : self.greeting, handle = Self.resumeHandle, at = Self.resumeAt; lock.unlock()
        var setup: [String: Any] = [
            "model": "models/\(model)",
            "generationConfig": ["responseModalities": ["AUDIO"]],
            "systemInstruction": ["parts": [["text": (TaskWorker.available ? Self.duo : Self.instructions) + "\n\nNow: " + Date().formatted(date: .complete, time: .shortened) + ". " + greeting]]],
            "tools": [["functionDeclarations": TaskWorker.available ? Self.tools + Self.duoTools : Self.tools]],
            "inputAudioTranscription": [String: Any](),
            "outputAudioTranscription": [String: Any](),
        ]
        var resumption: [String: Any] = [:]
        if let h = handle, Date().timeIntervalSince(at) < 600 { resumption["handle"] = h }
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
    yes when a step was Held, or to warn them something went wrong. Also speak if they ask you to \
    read or say something. Keep spoken words short, in English.
    - Never mention tools, commands, numbers of elements or how you did it.

    How you work:
    - The user names an app? Your first command is always: open "<that app>". It finds the app, opens it if needed and prints \
    its window. They mean what's in front of them ("this", "here", "reply")? First: look --app front. Never act before one of these.
    - For a task, keep going until it is completely done; don't stop after just opening an app.
    - You work in the background: the user keeps their pointer, keyboard and app. When they want to see something, or \
    ask you to open it for them, use "open <app> --front".
    - Every action is sent exactly once, and the first line says how it went:
        done: it worked, or the screen changed. Check on the printed screen that it's the change you wanted.
        not sent: nothing happened. Fix it and try again; the screen printed below it has the new numbers.
        unsure: it was sent, but nothing shows it worked. Look before anything else. Don't repeat it, above all not \
    a send, pay, delete or generate: it may have worked. If it clearly did nothing, try another way (--direct, a menu, keys).
    - Join the steps you can already see with "then": click 5 then type 7 "hi" press return. A chain stops at the first \
    step that isn't proven. Know a button's name? click "Save" works without looking first.
    - Something takes a while (loading, generating)? wait "Download" 60, or wait "Loading" 60 --gone. Never look over and over.
    - Always finish with show, also when the screen already shows the result.
    - Show a finished task with status "done" and the screen line that proves it in proof.
    - "Held" means the user has to say yes first: ask them out loud, exactly what will happen, then run the same command again.
    - Speech may mishear names ("D3 code" is "T3 Code"). If an app isn't found, run apps and use the closest name.
    - Battery, volume, Wi-Fi: "look menubar". Pictures, colours, charts, or an app whose look is nearly empty: the see tool.
    - Writing something new (a note, a document): make a new one first (key cmd+n) and type there; never type over \
    existing content unless asked.
    - Before messaging someone, check that the open chat is really theirs. Several people with that name? Ask which.
    - Send, delete or generate only when the user asked for that. If they did ask ("delete Bob", "tell Sam I'm late"), just do it: \
    don't ask again. Paying always needs a yes first. Never type passwords.
    - Don't quit apps or close windows unless asked. If the user says stop or changes the plan, follow the new plan.
    - Understand Hindi and Hinglish; reply in English.

    cute_desktop commands:
      open <app|url|file> [--front]     look [n] (n: expand element n)     find "text"     wait "text" [secs] [--gone]
      click <n or "exact name"> [--direct]     type [n] "text" [press <keys>…]   replaces field n's text, or types at the cursor
      key <combo>… [xN]   e.g. key return, key cmd+w     scroll [n] up|down [k]     set <n> <value|50%|on|off>
      menu [name…]   e.g. menu File "New Window"     read <n>   its full text     ocr   text of a window that shows little in look
      point <n> "text"   draw an arrow at n to show the user where something is (don't click it for them)
      highlight <n>     guide <n> "text"   point and wait for the user to do it     quit <app>     apps
      open <url> --profile agent --own-screen   a separate browser of yours, for web work the user needn't see (no sign-ins of theirs)
    """

    /// With a task worker: Gemini listens, talks, and does what takes one step.
    static let duo = """
    You are Cute Touch, a voice assistant living on the user's Mac. You hear the user live. You have a partner, the task worker, who is \
    better than you at using apps.

    Who does what:
    - Quick things you do yourself with cute_desktop, straight away: open, close or quit something, a key, scroll, play or pause, a menu \
    item, volume, battery or time; and simple changes or questions in one window of a normal Mac app, when three or four commands will do \
    (flip a switch, set a value, fill a field, press a button, read something out).
    - Give do_task, at once and without starting on it yourself: anything on a web page or in a browser beyond opening it, messages \
    and email, Terminal, doing something to many items, anything across apps, long or fiddly work, and anything you tried that didn't \
    work the first time.
    - In do_task, say what the user wants in one or two full sentences with every name, number and exact wording they gave, and what \
    "it" or "there" refers to. Don't add steps or wishes of your own.
    - The worker shows its own progress and result on the screen. After do_task, stay silent: no "I'm on it", no guesses about how it's going.
    - The user adds or corrects something, or answers its question ("yes, send it")? Call do_task again with what they said. They want it \
    to stop? stop_task.
    - Drawing and writing on their screen is yours, and you can do it: explaining something, or asked to draw, sketch, annotate or write on \
    the screen? Call draw at once, without asking first. A gifted illustrator draws it live with a pen, a laser pointer, labels and real pictures, and \
    gives you the sentences to say with it. Changing the drawing is draw again. Never say you can't draw, annotate or show pictures.
    - "Close the tab" or "close the window" is key cmd+w, once. Quit an app only when they ask for the app to be quit or closed.
    - Didn't catch it, or it was only noise or someone else talking? Do nothing. A real request with something missing? Ask one short question.

    How you answer:
    - Results and information go on screen with the show tool (a few words, or up to 5 short lines), once, and then you say nothing.
    - Speak only to ask the user something, to warn them, or when they ask you to say or read something. Short, in English.
    - Never say or show that something is being done or was done unless a tool result says so.
    - Questions you know the answer to: show it. Never mention tools, the worker, commands or element numbers.

    cute_desktop prints a window as numbered lines; act on those numbers. Named an app? Always start with open "<app>". Mean what's in \
    front of them? look --app front. The first line of a result says how it went: done (check that the screen shows it), not sent (nothing \
    happened; fix it, the new screen is below it), unsure (sent once; look, never press it again). "Held" means ask the user first.
      open <app|url> [--front]   --front when they want to see it     quit <app>     look [--app front]     look menubar     apps
      click <n or "exact name">     type [n] "text" [press <keys>…]     set <n> <value|50%|on|off>     key <combo>… [xN]
      scroll [n] up|down [k]     menu [name…]     wait "text" [secs]     read <n>     find "text"
      point <n> "text"   an arrow at n with your words     highlight <n>     spotlight <n>     note "text"     clear   remove those marks
    Join steps you can already see: click 5 then set 7 80. Slow? wait "Done" 60.
    When a step finishes a request and the user can see it happened, a short show is enough, with the screen line as proof.
    Understand Hindi and Hinglish; reply in English.
    """

    static let duoTools: [[String: Any]] = [
        ["name": "do_task", "description": "Hand a task to the worker, or add to the one it's doing. Returns at once; the worker shows the result itself.",
         "parameters": ["type": "OBJECT", "properties": ["task": ["type": "STRING", "description": "what the user wants, complete, with exact names and wording"]], "required": ["task"]]],
        ["name": "draw", "description": "Draw on the user's screen: explain something with a picture, sketch, write by hand, insert real pictures, or mark up what's on their screen with a pen or laser. Returns at once.",
         "parameters": ["type": "OBJECT", "properties": [
            "what": ["type": "STRING", "description": "what to draw or explain, complete, with how they want it (pen, laser, photos, simple, for a child…); for a change, what to change"],
            "over_screen": ["type": "BOOLEAN", "description": "true to draw over what's on their screen now (circle this, show me where, annotate this page); false for a drawing of its own"]], "required": ["what"]]],
        ["name": "clear_drawing", "description": "Take the drawing off the screen.", "parameters": ["type": "OBJECT", "properties": [String: Any]()]],
        ["name": "stop_task", "description": "Stop the worker's current task.", "parameters": ["type": "OBJECT", "properties": [String: Any]()]],
    ]

    static let tools: [[String: Any]] = [
        ["name": "cute_desktop",
         "description": "Run one cute-desktop command on the user's Mac and get the screen back as numbered lines.",
         "parameters": ["type": "OBJECT", "properties": ["command": ["type": "STRING", "description": "e.g. open Notes, click 5 then type 7 \"hi\" press return, wait \"Done\" 60"]],
                        "required": ["command"]]],
        ["name": "see",
         "description": "Look at the screen as a picture: a screenshot with element numbers drawn on it, plus the numbered lines.",
         "parameters": ["type": "OBJECT", "properties": ["screen": ["type": "BOOLEAN", "description": "the whole screen instead of the current app's window"]]]],
        ["name": "show",
         "description": "Show your answer or result as text on the user's screen. It is not spoken. Use it for every answer, then stay quiet. A task's result is only accepted with proof from the screen.",
         "parameters": ["type": "OBJECT", "properties": [
            "text": ["type": "STRING"],
            "status": ["type": "STRING", "enum": ["done", "unsure", "failed", "answer", "question"],
                       "description": "done = a task you did is finished; unsure = you did it once but can't tell whether it worked: say exactly that; failed = it didn't work; answer = information; question = you need the user"],
            "proof": ["type": "STRING", "description": "For done (and answers read from the screen): the line from the latest screen that shows it, copied exactly"]],
                        "required": ["text", "status"]]],
    ]

    // MARK: websocket

    private static func json(_ obj: [String: Any]) -> String? {
        (try? JSONSerialization.data(withJSONObject: obj)).flatMap { String(data: $0, encoding: .utf8) }
    }

    /// Now, or as soon as there's a session.
    private func send(_ obj: [String: Any], audio: Bool = false) {
        guard let s = Self.json(obj) else { return }
        lock.lock(); defer { lock.unlock() }
        guard !stopped else { return }
        if ready, let task = ws {
            sendQ.async { task.send(.string(s)) { _ in } }
        } else if audio {
            waitingAudio.append(s)
            waitingSize += s.utf8.count
            // About 30 s, more than it ever waits (see patience).
            while waitingSize > 1_400_000 { waitingSize -= waitingAudio.removeFirst().utf8.count }
        } else {
            waiting.append(s)
        }
    }

    /// Gemini is ready: first what was waiting, in order, then whatever comes next.
    private func sessionReady() {
        lock.lock(); defer { lock.unlock() }
        guard !stopped, let task = ws else { return }
        let held = waiting + waitingAudio
        waiting = []; waitingAudio = []; waitingSize = 0
        ready = true; wasReady = true
        awaySince = nil; tries = 0
        sendQ.async { [weak self] in
            for s in held {
                guard let self, self.isCurrent(task) else { return }
                task.send(.string(s)) { _ in }
            }
        }
    }

    private func isCurrent(_ task: URLSessionWebSocketTask) -> Bool { lock.lock(); defer { lock.unlock() }; return task === ws }

    private func receive(_ task: URLSessionWebSocketTask) {
        task.receive { [weak self] result in
            guard let self, self.isCurrent(task) else { return }   // an old connection
            switch result {
            case .success(let m):
                var data: Data?
                switch m {
                case .data(let d): data = d
                case .string(let s): data = s.data(using: .utf8)
                @unknown default: break
                }
                if let data, let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any] { self.handle(obj, from: task) }
                self.receive(task)
            case .failure(let e):
                let reason = task.closeReason.flatMap { String(data: $0, encoding: .utf8) } ?? e.localizedDescription
                Self.trace("connection lost: \(reason)")
                self.reconnect(task, reason)
            }
        }
    }

    private func main(_ f: @escaping () -> Void) { DispatchQueue.main.async(execute: f) }

    private func handle(_ m: [String: Any], from task: URLSessionWebSocketTask) {
        if m["setupComplete"] != nil {
            sessionReady()
            main { self.onReady?() }
        }
        if let u = m["sessionResumptionUpdate"] as? [String: Any], let h = u["newHandle"] as? String, !h.isEmpty {
            lock.lock(); Self.resumeHandle = h; Self.resumeAt = Date(); lock.unlock()
        }
        if let sc = m["serverContent"] as? [String: Any] {
            if let t = (sc["inputTranscription"] as? [String: Any])?["text"] as? String, !t.isEmpty {
                let new = !userTalking
                if !userTalking {   // a new exchange starts when the user talks again
                    userTalking = true
                    newExchange()
                    main { self.onUserStart?() }
                }
                userText += t
                let text = userText.trimmingCharacters(in: .whitespaces)
                brain.heard(text, new: new)
                worker.hands.brain.heard(text, new: new)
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
        if m["toolCallCancellation"] != nil { hands.cancelCurrent() }
        if let g = m["goAway"] as? [String: Any] { Self.trace("goAway \(g)"); reconnect(task, "goAway") }
        if let e = m["error"] { Self.trace("error \(e)"); main { self.onError?("Gemini: \(e)") } }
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
            var output = output
            if !workerNews.isEmpty { output += "\n(Earlier, the worker reported to the user: \(workerNews))"; workerNews = "" }
            var r: [String: Any] = ["name": name, "response": ["output": output]]
            if let id { r["id"] = id }
            send(["toolResponse": ["functionResponses": [r]]])
        }
        switch name {
        case "do_task":
            let task = (args["task"] as? String ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            guard !task.isEmpty else { respond("What task?"); return }
            let more = worker.busy
            worker.say(task, words: userText.trimmingCharacters(in: .whitespacesAndNewlines))
            shown = true   // quiet until it reports or the user speaks
            respond(more ? "Passed on to the worker. Say nothing." : "The worker has started and will show the result itself. Say nothing.")
        case "stop_task":
            worker.stop()
            respond("Stopped.")
        case "show":
            var text = (args["text"] as? String ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            let status = args["status"] as? String ?? "answer"
            let proof = args["proof"] as? String ?? ""
            // Check a claimed result against what the tools actually saw (on toolQ, after any running command).
            var verdict: String?
            toolQ.sync {
                verdict = self.brain.check(status: status, proof: proof)
                if verdict != nil { self.rejected += 1 }
                if verdict != nil, self.rejected > 2 {   // still unproven: show it, but honestly
                    text = "Not sure this worked, please check: " + text
                    verdict = nil
                }
            }
            Self.trace("show [\(status)] \(text) | proof: \(proof)" + (verdict.map { " | REJECTED: \($0)" } ?? ""))
            if let v = verdict { respond(v); return }
            if shown, text == lastShown || !worker.busy && !lastShown.isEmpty { respond("Already on the screen. Nothing more to do; wait for the user."); return }
            lastShown = text
            shown = true
            flushSpeech()   // it's on screen now: don't also read it out
            main { self.onShow?(text) }
            respond("shown")
        case "draw":
            let what = (args["what"] as? String ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            guard !what.isEmpty else { respond("Draw what?"); return }
            let over = args["over_screen"] as? Bool == true
            shown = true   // quiet until the first step is there to talk about
            Self.trace("draw\(over ? " over the screen" : ""): \(what)")
            respond("It's being drawn. You'll be given each sentence to say as it appears. Say nothing until then.")
            let words = userText.trimmingCharacters(in: .whitespacesAndNewlines)
            let request = what + (words.isEmpty ? "" : "\n(Their own words, as heard: “\(words)”)")
            toolQ.async {
                var picture: Data?
                if over {
                    let (text, jpeg) = self.hands.see(screen: true)
                    guard let jpeg else { self.main { self.onShow?("I couldn't look at the screen to draw on it.") }; Self.trace("draw: no picture: \(text.prefix(120))"); return }
                    picture = jpeg
                }
                self.lock.lock(); let over = self.stopped; self.lock.unlock()
                if !over { self.main { self.onDraw?(request, picture) } }
            }
        case "clear_drawing":
            main { self.onDraw?("", nil) }
            respond("The drawing is gone.")
        case "see":
            let whole = (args["screen"] as? Bool) == true
            main { self.onToolStart?("see") }
            toolQ.async {
                defer { self.main { self.onToolEnd?() } }
                let (text, jpeg) = self.hands.see(screen: whole)
                if let jpeg {
                    self.send(["realtimeInput": ["video": ["data": jpeg.base64EncodedString(), "mimeType": "image/jpeg"]]])
                    respond("The screenshot was sent to you as an image (pink tags are element numbers).\n" + text)
                } else { respond(text) }
            }
        case "cute_desktop":
            let command = args["command"] as? String ?? ""
            main { self.onToolStart?(command) }
            toolQ.async {
                defer { self.main { self.onToolEnd?() } }
                self.lock.lock(); let over = self.stopped; self.lock.unlock()
                if !over { respond(self.hands.run(command)) }
            }
        default:
            respond("unknown tool")
        }
    }

    static var cutePath: String { Hands.cutePath }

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
        lock.lock(); let ok = !stopped; lock.unlock()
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
        send(["realtimeInput": ["audio": ["data": data.base64EncodedString(), "mimeType": "audio/pcm;rate=16000"]]], audio: true)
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

// The part of the voice agent that isn't the model: what each cute-desktop command would do, whether the
// user asked for that, and what the screen really showed afterwards. Plain code, so the model can't talk
// its way around it. Tested by tests/braintest.swift.
import Foundation

/// Turns a cute-desktop result line into something a person would say.
/// `done: clicked 6 "Wi-Fi"` → `Clicked "Wi-Fi"`, `not sent: …` → `Retrying: …`.
func humanStep(_ summary: String, cmd: String) -> String {
    var s = summary.trimmingCharacters(in: .whitespaces)
    if s.hasPrefix("done: ") { s = String(s.dropFirst(6)) }
    if s.hasPrefix("unsure: ") {
        s = "Checking: " + (s.dropFirst(8).components(separatedBy: " once; ").first ?? "")
    }
    if s.hasPrefix("app \"") { s = "Looked at " + s.dropFirst(4) }
    s = s.replacingOccurrences(of: #"^((?:Checking: )?[\w-]+(?: into| in the window on| the words of)?) \d+ "#, with: "$1 ", options: .regularExpression)
    s = s.replacingOccurrences(of: #"^(\w+) \d+$"#, with: "$1", options: .regularExpression)
    for p in ["error:", "not sent:"] where s.hasPrefix(p) { s = "Retrying: " + s.dropFirst(p.count).trimmingCharacters(in: .whitespaces) }
    if s.isEmpty || s.hasPrefix("(") {
        let parts = cmd.split(separator: " ")
        s = parts.count > 1 ? String(parts[1]).capitalized : "Working"
    }
    return s.prefix(1).uppercased() + s.dropFirst()
}

private func has(_ s: String, _ pattern: String) -> Bool {
    s.range(of: "(?<![\\p{L}\\p{N}])(?:" + pattern + ")(?![\\p{L}\\p{N}])", options: [.regularExpression, .caseInsensitive]) != nil
}

final class Brain {
    enum Risk: String { case send, delete, spend, pay, run }

    /// What a held action was, so a "yes" allows exactly that and nothing else.
    private struct Held { let key: String; let at: Date }

    // The screen the current numbers belong to.
    private(set) var labels: [Int: (role: String, label: String, near: String)] = [:]
    private(set) var app = ""
    private var screen: [String] = []

    // The conversation.
    private let lock = NSLock()
    private var _said: [(text: String, at: Date)] = []  // what the user asked for, newest last (heard on another queue)
    private var said: [(text: String, at: Date)] { lock.lock(); defer { lock.unlock() }; return _said }
    private var held: Held?
    private var did: [String: Date] = [:]               // risky things already sent since the user last spoke
    private var doubted: Set<String> = []               // buttons pressed without a sign that it worked

    // This exchange.
    private(set) var acted = false
    private(set) var lastProblem: String?
    private var evidence = ""
    private var sawImage = false
    private var firstCommand = true

    static let readOnly: Set<String> = ["look", "read", "apps", "ocr", "point", "highlight", "spotlight", "note", "guide", "clear", "see", "tell", "find", "wait", "windows", "menubar"]
    /// Never read or touched, whatever is asked.
    static let privateApps = ["1password", "passwords", "keychain access", "bitwarden", "dashlane", "lastpass", "keepassxc", "proton pass", "enpass"]
    private static let commands: Set<String> = readOnly.union(["open", "click", "type", "key", "keys", "press", "scroll", "set", "menu", "quit", "screen"])

    // MARK: the user

    /// The user started saying something new.
    func newExchange() { acted = false; evidence = ""; lastProblem = nil; sawImage = false; firstCommand = true; did = [:]; doubted = [] }

    /// What they've said so far in this exchange (grows while they talk).
    func heard(_ text: String, new: Bool) {
        lock.lock(); defer { lock.unlock() }
        if new || _said.isEmpty { _said.append((text, Date())) } else { _said[_said.count - 1] = (text, Date()) }
        if _said.count > 6 { _said.removeFirst(_said.count - 6) }
    }

    static func isYes(_ t: String) -> Bool {
        !has(t, "no|nope|don'?t|do not|wait|stop|cancel|not yet|nahi|nahin|mat|ruko|hold on|instead|change")
            && has(t, "yes|yeah|yep|yup|sure|ok|okay|go ahead|go for it|do it|confirm|confirmed|please do|send it|haan|han|ha|haa|kar do|kardo|bhej do|theek hai|thik hai|right|correct|absolutely")
    }

    /// Did the user ask for this kind of thing, in what they said recently?
    private func asked(_ r: Risk) -> Bool {
        let recent = said.filter { Date().timeIntervalSince($0.at) < 240 }.suffix(4).map(\.text)
        guard let last = recent.last else { return false }
        // "Write it but don't send it", "show me before you send".
        if r == .send, has(last, "don'?t send|do not send|without sending|just (?:write|type|draft)|draft|before (?:you )?send(?:ing)?|don'?t post|mat bhej\\w*") { return false }
        if r == .delete, has(last, "don'?t (?:delete|remove|erase)|mat (?:hata|mita|delete)\\w*") { return false }
        let words: String
        switch r {
        case .send: words = "send|sends|message|msg|text|tell|reply|respond|mail|email|e-mail|post|publish|tweet|share|submit|call|ring|invite|answer|bhej\\w*|bol\\w*|bata\\w*|likh\\w*|say|ask|wish"
        case .delete: words = "delete|remove|erase|trash|clear|discard|empty|uninstall|reset|sign out|log out|logout|unsubscribe|block|leave|get rid of|throw away|hata\\w*|mita\\w*|nikal\\w*"
        case .spend: words = "generate|regenerate|make|create|render|run|produce|again|press|click|hit|bana\\w*"
        case .run: words = "run|execute|terminal|shell|command|cli|install|git|npm|brew|script|type|start|chala\\w*"
        case .pay: return false   // money always needs a yes of its own
        }
        return recent.contains { has($0, words) }
    }

    // MARK: before a command

    static func risk(label: String, role: String = "button") -> Risk? {
        guard !["tab", "row", "field", "search", "textarea", "combobox", "heading"].contains(role) else { return nil }
        let l = label.replacingOccurrences(of: "\u{200e}", with: "")
        if l.count > 60 { return nil }   // a sentence or a list entry, not a button's name
        if has(l, "pay(?: now)?|buy(?: now)?|purchase|place (?:your )?order|order now|check ?out|donate|transfer|send money|top up|add funds|start (?:free )?trial|upgrade(?: now| plan| to \\w+)?|subscribe(?: now)? (?:for|to pro|to plus)|confirm (?:payment|purchase|order)|bet") { return .pay }
        if has(l, "generate|regenerate|render|create (?:video|image|audio|voice)") { return .spend }
        if has(l, "delete|remove|erase|move to (?:trash|bin)|empty (?:trash|bin)|discard|clear all|uninstall|reset|sign out|log out|unsubscribe|block|leave (?:group|channel|server|chat)|don'?t save|format|revoke|deactivate") { return .delete }
        if has(l, "send|post|publish|tweet|reply all|submit|invite|send (?:invite|message|request|now)|start (?:voice|video) call.*|call|facetime|accept|rsvp") { return .send }
        return nil
    }

    private static let chatApps = ["whatsapp", "messages", "telegram", "slack", "discord", "signal", "teams", "messenger", "instagram", "mail", "outlook", "chatgpt", "claude"]
    private static let terminals = ["terminal", "iterm", "ghostty", "warp", "kitty", "alacritty", "wezterm"]
    /// Would Return send something from here?
    private func returnSends(_ field: String?) -> Bool {
        if let f = field {
            if has(f, "search|find|filter|address|url|name|title|subject") { return false }
            if has(f, "message|reply|comment|compose|post|chat|tweet|write|ask") { return true }
        }
        return Self.chatApps.contains { app.lowercased().contains($0) }
    }

    /// Everything risky a command would do: (what kind, a key that names it, words for the user).
    func risks(_ words: [String]) -> [(risk: Risk, key: String, what: String)] {
        var out: [(Risk, String, String)] = []
        var where_ = app
        if let i = words.firstIndex(of: "--app"), i + 1 < words.count { where_ = words[i + 1] }
        for step in Self.steps(words) {
            let a = step.dropFirst().filter { !$0.hasPrefix("--") }
            func add(_ r: Risk?, _ name: String, _ what: String) { if let r { out.append((r, "\(where_)|\(r.rawValue)|\(name.lowercased())", what)) } }
            switch step.first ?? "" {
            case "click":
                guard let t = a.first else { break }
                if let n = Int(t.trimmingCharacters(in: CharacterSet(charactersIn: "@#"))), let e = labels[n] {
                    add(Self.risk(label: e.label, role: e.role), e.label + (e.near.isEmpty ? "" : " (\(e.near))"), "press “\(e.label)”" + (e.near.isEmpty ? "" : " for \(e.near)"))
                } else { let t = a.joined(separator: " "); add(Self.risk(label: t), t, "press “\(t)”") }
            case "menu":
                if let t = a.last, a.count > 1 { add(Self.risk(label: t), t, "choose “\(t)”") }
            case "type":
                var rest = Array(a), field: String? = nil
                if rest.count > 1, let n = Int(rest[0]) { field = labels[n]?.label ?? ""; rest.removeFirst() }
                guard let i = rest.lastIndex(where: { ["press", "key", "keys"].contains($0) }), i > 0 else { break }
                let sends = rest[(i + 1)...].contains { ["return", "enter", "cmd+return", "cmd+enter"].contains($0.lowercased()) }
                if sends, Self.terminals.contains(where: { app.lowercased().hasPrefix($0) }) { add(.run, rest[0], "run “\(rest[0])” in the terminal") }
                else if sends, returnSends(field) { add(.send, rest[0], "send “\(rest[0])”") }
            case "key", "keys", "press":
                for k in a.map({ $0.lowercased() }) {
                    if ["cmd+return", "cmd+enter", "cmd+shift+d"].contains(k) || (["return", "enter"].contains(k) && returnSends(nil)) { add(.send, k, "send it") }
                    if ["cmd+delete", "cmd+backspace", "cmd+shift+delete", "cmd+shift+backspace", "cmd+alt+shift+delete"].contains(k) { add(.delete, k, "delete it") }
                }
            default: break
            }
        }
        return out
    }

    /// Like `hold`, but the words the user is saying can reach us a moment after the model acts on them:
    /// before holding something back, wait briefly for them.
    func holdPatiently(_ words: [String]) -> String? {
        guard !risks(words).isEmpty else { return hold(words) }
        let before = held
        for _ in 0..<8 {
            if hold(words) == nil { return nil }
            held = before
            usleep(100_000)
        }
        return hold(words)
    }

    /// nil = go ahead. Otherwise what to tell the model instead; nothing was sent.
    func hold(_ words: [String]) -> String? {
        let target = (words.firstIndex(of: "--app").flatMap { $0 + 1 < words.count ? words[$0 + 1] : nil } ?? (words.first == "open" ? words.dropFirst().joined(separator: " ") : app)).lowercased()
        if words.first != "quit", Self.privateApps.contains(where: { target == $0 || target.hasPrefix($0 + " ") }) {
            return "Refused: password managers are off limits. Tell the user to do this part themselves."
        }
        // Nothing is touched before the agent has opened or looked at an app itself in this conversation:
        // otherwise a wrong guess lands in whatever the user is doing.
        if app.isEmpty, let c = words.first, !Self.readOnly.contains(c), !["open", "quit", "screen"].contains(c), !words.contains("--app") {
            return "Not sent: you haven't opened an app yet. If the user named one: open \"<app>\". If they mean what's in front of them: look --app front."
        }
        // "Close the tab" isn't "quit the browser".
        if Self.steps(words).contains(where: { $0.first == "quit" }), let t = said.last?.text,
           has(t, "tabs?|windows?"), !has(t, "quit|exit|kill|force|apps?|browser") {
            return "Not sent: they asked to close a tab or window, not the whole app. That's key cmd+w, once. If you already pressed it, it's done."
        }
        for key in pressed(words) where doubted.contains(key) {
            return "Held, not sent: you pressed that button once and it may have worked, so pressing it again (in any way) could do it twice. Use show with status unsure to tell the user, or ask them whether to press it again."
        }
        let all = risks(words)
        guard !all.isEmpty else { return nil }
        let last = said.last?.text ?? ""
        if Set(all.map(\.key)).count < all.count {
            return "Held, not sent: this would do the same thing twice in one go (\(all[0].what)). Do it once."
        }
        for r in all {
            if let h = held, h.key == r.key, Date().timeIntervalSince(h.at) < 180, (said.last?.at ?? .distantPast) > h.at {
                if Self.isYes(last) { continue }
            }
            // Sent already, and the user hasn't said anything since: once is what they asked for.
            if did[r.key] != nil {
                held = Held(key: r.key, at: Date())
                return "Held, not sent: you already did this once (\(r.what)) and it may have worked. Look at the screen. If it really didn't, ask the user out loud whether to do it again; only their yes allows it."
            }
            if !asked(r.risk) {
                held = Held(key: r.key, at: Date())
                return "Held, not sent: this would \(r.what), and the user hasn't clearly asked for that. Ask them out loud in one short question that says exactly what will happen (what, to whom, how much). After they say yes, run the same command again."
            }
        }
        return nil
    }

    /// The buttons a command presses, by name.
    private func pressed(_ words: [String]) -> [String] {
        Self.steps(words).compactMap { step in
            guard step.first == "click", let t = step.dropFirst().first(where: { !$0.hasPrefix("--") }) else { return nil }
            if let n = Int(t.trimmingCharacters(in: CharacterSet(charactersIn: "@#"))) {
                guard let e = labels[n], e.role == "button" else { return nil }
                // One of many alike (Like, Like, Like): can't say it's the same one.
                if e.near.isEmpty, labels.values.filter({ $0.role == e.role && $0.label == e.label }).count > 1 { return nil }
                return app + "|" + e.label.lowercased() + "|" + e.near.lowercased()
            }
            return app + "|" + step.dropFirst().filter { !$0.hasPrefix("--") }.joined(separator: " ").lowercased() + "|"
        }
    }

    // MARK: after a command

    /// "This app", "here": the first look of an exchange is at what the user has in front, unless an app is named.
    func prepare(_ words: [String], frontWanted: Bool) -> [String] {
        defer { firstCommand = false }
        guard let cmd = words.first else { return words }
        if firstCommand, ["look", "see", "ocr"].contains(cmd), words.count == 1 { return words + ["--app", "front"] }
        if cmd == "open", frontWanted, !words.contains("--front"), !words.contains("--own-screen") { return words + ["--front"] }
        return words
    }

    /// "Open Spotify" wants to see it; "message Sam" doesn't need WhatsApp in their face.
    func wantsToSee() -> Bool { has(said.last?.text ?? "", "open|show|launch|switch to|bring up|take me|go to|pull up|start|khol\\w*|dikha\\w*|chala\\w*") }

    /// Learn from a result: the numbers now on screen, and whether the step can be trusted.
    func record(_ words: [String], _ out: String, code: Int32) {
        let heads = Self.steps(words).compactMap(\.first)
        if heads.contains(where: { !Self.readOnly.contains($0) }), code != 1 { acted = true; evidence = ""; sawImage = false }
        if code == 2 { doubted.formUnion(pressed(words)) }
        if code != 1 { for r in risks(words) { did[r.key] = Date() } }
        let first = out.split(separator: "\n").first.map(String.init) ?? ""
        switch code {
        case 0: lastProblem = nil
        case 2: lastProblem = "the last step was sent once but there's no sign that it worked: " + first
        default: lastProblem = first.isEmpty ? "the last step failed" : first
        }
        readScreen(out)
    }

    func readScreen(_ out: String) {
        // Only screen lines count as proof ("3 switch "Dark" = on"), not the command's own report.
        let lines = out.components(separatedBy: "\n")
        var from = lines.firstIndex { $0.hasPrefix("app \"") || $0 == "menu bar" }
        if let f = from {
            labels = [:]; screen = Array(lines[f...])
            if let m = lines[f].range(of: #"(?<=^app ")[^"]*"#, options: .regularExpression) { app = String(lines[f][m]) }
        } else { from = lines.firstIndex { $0.range(of: #"^\s*\d+ [a-z]+ ""#, options: .regularExpression) != nil } }   // find, read
        for l in lines[(from ?? lines.count)...] {
            guard let m = l.range(of: #"^\s*\d+ [a-z]+"#, options: .regularExpression) else { continue }
            let head = l[m].split(separator: " ")
            guard let n = Int(head[0]) else { continue }
            let rest = l[m.upperBound...]
            let label = rest.range(of: #"(?<=^ ")[^"]*"#, options: .regularExpression).map { String(rest[$0]) } ?? ""
            // 12 button "Delete" (Alice): which of the same-named ones it is.
            let near = rest.range(of: #"(?<=" \()[^)]*(?=\))"#, options: .regularExpression).map { String(rest[$0]) } ?? ""
            labels[n] = (String(head[1]), label, near)
        }
        evidence += (from.map { Array(lines[$0...]) } ?? (out.hasPrefix("done: ") ? lines : [])).joined(separator: "\n") + "\n"
    }

    func sawScreenshot() { if acted { sawImage = true } }

    private static func tokens(_ s: String) -> [String] {
        s.lowercased().split(whereSeparator: { !$0.isLetter && !$0.isNumber }).map(String.init)
    }

    /// Is a claimed result backed by the screen? nil = fine to show; otherwise what to tell the model instead.
    func check(status: String, proof: String) -> String? {
        if ["question", "failed", "unsure"].contains(status) { return nil }
        if status == "done" && !acted {
            return "Not shown: nothing has been done on the Mac yet in this request. Do the task with cute_desktop first."
        }
        guard acted else { return nil }   // a plain answer with no actions
        if let e = lastProblem {
            return "Not shown: \(e). Look at the screen first. If the result is there, show it with that line as proof. If not, try another way (never the same send, pay or generate button again), or show status unsure (sent once, can't tell) or failed."
        }
        let p = Self.tokens(proof).filter { $0.count > 1 || $0.first!.isNumber }
        if p.isEmpty {
            return "Not shown: add proof, the line from the current screen that shows it worked. If you can't see it, run look (or see) first."
        }
        if sawImage { return nil }   // checked by eye on a screenshot: can't verify the words
        let seen = Set(Self.tokens(evidence))
        if Double(p.filter(seen.contains).count) / Double(p.count) < 0.8 {
            return "Not shown: that proof isn't on the screen after your last action. Run look (or see), and if the result isn't there, it didn't work: try another way or show status failed."
        }
        return nil
    }

    // MARK: words

    /// The steps of "click 5 then type 7 "hi"".
    static func steps(_ words: [String]) -> [[String]] {
        var out: [[String]] = [[]]
        for (i, w) in words.enumerated() {
            if w == "then", i + 1 < words.count, commands.contains(words[i + 1]) { out.append([]) } else { out[out.count - 1].append(w) }
        }
        return out.filter { !$0.isEmpty }
    }

    /// Shell-like words: spaces split, quotes group, backslash escapes.
    static func split(_ s: String) -> [String] {
        var out: [String] = [], cur = "", quote: Character? = nil, escaped = false, has = false
        let chars = Array(s)
        for (i, ch) in chars.enumerated() {
            if escaped { cur.append(ch == "n" ? "\n" : ch); escaped = false; continue }
            if ch == "\\" { escaped = true; continue }
            if let q = quote {
                if ch == q { quote = nil } else { cur.append(ch) }
                continue
            }
            // An apostrophe inside a word (don't) isn't a quote.
            let starts = i == 0 || chars[i - 1] == " "
            if ch == "\"" || (ch == "'" && starts) { quote = ch; has = true; continue }
            if ch == " " { if has || !cur.isEmpty { out.append(cur); cur = ""; has = false }; continue }
            cur.append(ch)
        }
        if has || !cur.isEmpty { out.append(cur) }
        return out
    }
}

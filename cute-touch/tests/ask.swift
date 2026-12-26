// Talk to the voice agent by text, without the app, mic or speaker: ask "request" ["next thing the user says"…]
// Prints what it did with timings. Later arguments are said one by one when it asks something or finishes.
import AppKit

@main struct Ask {
    static func main() {
        var lines = Array(CommandLine.arguments.dropFirst())
        guard !lines.isEmpty else { print("usage: ask \"request\" [\"follow-up\"…]"); exit(2) }
        let g = GeminiLive(), t0 = Date()
        var asked = Date(), tools = 0, busy = 0, first: Double?
        g.textOnly = true
        func say(_ s: String) { print(String(format: "%6.1f  ", Date().timeIntervalSince(asked)) + s); fflush(stdout) }
        func next() {
            guard !lines.isEmpty else {
                say("END tools=\(tools) first=\(String(format: "%.1f", first ?? -1)) total=\(String(format: "%.1f", Date().timeIntervalSince(asked)))")
                g.stop(); exit(0)
            }
            let l = lines.removeFirst()
            if tools == 0, first == nil { asked = Date() }
            print("USER: \(l)"); g.sendText(l)
        }
        var ending: DispatchWorkItem?, shown = false
        func soon(_ s: Double) {   // nothing more is coming: say the next line, or leave
            ending?.cancel()
            let w = DispatchWorkItem { if busy == 0 { next() } }
            ending = w
            DispatchQueue.main.asyncAfter(deadline: .now() + s, execute: w)
        }
        // give the worker its head start, as it has while someone is talking
        g.onReady = { DispatchQueue.main.asyncAfter(deadline: .now() + 2) { next() } }
        g.onToolStart = { c in ending?.cancel(); tools += 1; busy += 1; if first == nil { first = Date().timeIntervalSince(asked) }; say("→ \(c)") }
        g.onToolEnd = { busy = max(0, busy - 1); if busy == 0 { soon(6) } }
        g.onStep = { say("  \($0)") }
        g.onShow = { shown = true; say("SHOW \($0)"); soon(lines.isEmpty ? 0.3 : 1) }
        g.onDraw = { d in shown = true; say("DRAW \(d.title): " + d.items.map { "\($0.kind.rawValue) \($0.text)" }.joined(separator: ", ")); soon(6) }
        g.onSpeech = { s in if s.hasSuffix("?") || s.hasSuffix(".") { say("SAID \(s)") }; ending?.cancel() }
        g.onTurnComplete = { if busy == 0, shown { soon(1.5) } else { soon(6) } }
        g.onError = { say("ERROR \($0)"); exit(1) }
        do { try g.start() } catch { print(error.localizedDescription); exit(1) }
        // ASK_STOP=8: the user says stop 8 s in
        if let t = ProcessInfo.processInfo.environment["ASK_STOP"].flatMap(Double.init) {
            DispatchQueue.main.asyncAfter(deadline: .now() + t) { say("STOP"); g.interrupt(); DispatchQueue.main.asyncAfter(deadline: .now() + 5) { say("END after stop"); g.stop(); exit(0) } }
        }
        DispatchQueue.main.asyncAfter(deadline: .now() + 50) { say("TIMEOUT tools=\(tools)"); g.stop(); exit(3) }
        _ = t0
        RunLoop.main.run()
    }
}

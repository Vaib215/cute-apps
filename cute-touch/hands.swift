// One pair of hands on the Mac: runs cute-desktop commands, each checked by a Brain first. Gemini and
// the task worker (worker.swift) each have their own, so neither can get around the rules.
import AppKit
import Foundation

final class Hands {
    let brain = Brain()
    let name: String                       // cute-desktop worker: own element numbers, own cursor colour
    var onStep: ((String) -> Void)?        // a finished step, in plain words (any thread)
    private let lock = NSLock()
    private var running: Process?
    private var peeking: Process?          // whatsInFront, which can run next to a command
    private var blocked = false            // the user said stop: nothing more until the next request
    private var _stops = 0
    /// How many times the user has said stop: what was asked before the last one is off.
    var stops: Int { lock.lock(); defer { lock.unlock() }; return _stops }

    init(_ name: String) { self.name = name }

    /// The cute-desktop next to us in the app bundle, else an installed one.
    static var cutePath: String {
        let bundled = Bundle.main.bundleURL.appendingPathComponent("Contents/Helpers/cute-desktop").path
        if FileManager.default.isExecutableFile(atPath: bundled) { return bundled }
        return FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent(".local/bin/cute-desktop").path
    }

    func stop() {
        lock.lock(); blocked = true; _stops += 1; let now = [running, peeking]; lock.unlock()
        for case let p? in now where p.isRunning { p.terminate() }
    }
    /// End the command that's running now, but allow later ones.
    func cancelCurrent() { lock.lock(); let p = running; lock.unlock(); if let p, p.isRunning { p.terminate() } }
    /// Allow commands again, for something asked when `stops` was this. False: the user has said stop since.
    func resume(_ asked: Int) -> Bool {
        lock.lock(); defer { lock.unlock() }
        if asked == _stops { blocked = false }
        return asked == _stops
    }

    /// Run one command line from a model; what comes back is for the model.
    func run(_ line: String) -> String {
        var command = line.trimmingCharacters(in: .whitespaces)
        if command.hasPrefix("cute-desktop ") { command = String(command.dropFirst(13)) }
        lock.lock(); let off = blocked, asked = _stops; lock.unlock()
        if off { return Self.notSent }
        let words = brain.prepare(Brain.split(command), frontWanted: brain.wantsToSee())
        if let held = brain.holdPatiently(words) {
            GeminiLive.trace("[\(name)] held: \(command)\n    \(held)")
            return held
        }
        guard let (out, code) = exec(words, asked: asked) else { return Self.notSent }
        brain.record(words, out, code: code)
        GeminiLive.trace("[\(name)] run: \(words.joined(separator: " "))\n    " + out.split(separator: "\n").prefix(3).joined(separator: "\n    ") + (code == 0 ? "" : "  [exit \(code)]"))
        if !["look", "apps", "read", "menubar", "find", "windows", "ocr"].contains(words.first ?? "") {
            onStep?(humanStep(out.split(separator: "\n").first.map(String.init) ?? "", cmd: "cute-desktop " + command))
        }
        return out.count > 9000 ? String(out.prefix(9000)) + "\n(cut here; use find \"text\" or look <n>)" : out
    }

    private static let notSent = "Not sent: the user said stop. Finish now."

    /// A screenshot with the element numbers on it, and the lines that go with it.
    func see(screen: Bool) -> (text: String, jpeg: Data?) {
        let words = screen ? ["see", "screen"] : brain.prepare(["see"], frontWanted: false)
        if let held = brain.hold(words) { return (held, nil) }
        guard let (out, code) = exec(words) else { return (Self.notSent, nil) }
        brain.record(["see"], out, code: code)
        let lines = out.split(separator: "\n", maxSplits: 1).map(String.init)
        guard code == 0, let first = lines.first, first.hasPrefix("screenshot "),
              let path = first.range(of: #"(?<=^screenshot ).*(?= \(\d+x\d+)"#, options: .regularExpression).map({ String(first[$0]) }),
              let jpeg = try? Data(contentsOf: URL(fileURLWithPath: path)) else { return (out, nil) }
        brain.sawScreenshot()
        return (lines.count > 1 ? lines[1] : "", jpeg)
    }

    /// What the user has in front, to understand "this": read as another worker and without numbers, so
    /// it can't be acted on by mistake.
    func whatsInFront() -> String {
        let front = NSWorkspace.shared.frontmostApplication?.localizedName ?? ""
        if Brain.privateApps.contains(where: { front.lowercased().hasPrefix($0) }) { return "The user has a password manager in front. Don't look at it." }
        guard let (out, code) = exec(["look", "--app", "front"], peek: true), code == 0 else { return "In front: \(front)." }
        let text = out.replacingOccurrences(of: #"(?m)^(\s*)\d+ "#, with: "$1", options: .regularExpression)
        return "For reference only, what the user has in front. It's often unrelated to what they ask:\n" + String(text.prefix(2500))
    }

    /// nil: not started, because the user said stop (or has since `stops` was `asked`).
    private func exec(_ args: [String], asked: Int? = nil, peek: Bool = false) -> (String, Int32)? {
        let worker = peek ? name + "-peek" : name
        let p = Process()
        p.executableURL = URL(fileURLWithPath: Self.cutePath)
        p.arguments = args
        var env = ProcessInfo.processInfo.environment
        env["CUTE_DESKTOP_WORKER"] = worker
        if let own = env["CUTE_DESKTOP_STATE"] { env["CUTE_DESKTOP_STATE"] = own + "-" + worker }
        if env["CUTE_DESKTOP_SHOW_MS"] == nil { env["CUTE_DESKTOP_SHOW_MS"] = "160" }   // a quicker cursor: the user is waiting
        p.environment = env
        let pipe = Pipe()
        p.standardOutput = pipe
        p.standardError = pipe
        lock.lock(); let before = _stops, off = blocked || before != asked ?? before; lock.unlock()
        if off { return nil }
        do { try p.run() } catch { return ("error: \(error.localizedDescription)", 1) }
        lock.lock()
        if peek { peeking = p } else { running = p }
        let late = _stops != before   // stop came while it was starting, and couldn't see it yet
        lock.unlock()
        if late, p.isRunning { p.terminate() }
        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        lock.lock(); if peek { peeking = nil } else { running = nil }; lock.unlock()
        return (String(decoding: data, as: UTF8.self), p.terminationReason == .exit ? p.terminationStatus : 2)
    }
}

import AppKit
import Combine

/// What the app knows about the daemon, refreshed by polling `POST /status`.
final class AppModel: ObservableObject {
    enum Setup: Equatable { case unknown, notSetUp, ready, engineMissing }

    @Published private(set) var status: DiskStatus?
    @Published private(set) var reachable = false
    @Published private(set) var setup: Setup = .unknown
    @Published private(set) var syncing = false
    @Published var actionError: String?
    /// Bumped when a login service changes so views re-read SMAppService state.
    @Published var servicesTick = 0

    private let notifier = Notifier()
    private var polling = false
    private let queue = DispatchQueue(label: "cutedisk.control")

    var state: String? { reachable ? status?.state : nil }
    var mountpoint: String { status?.mountpoint ?? Paths.defaultMountpoint }

    func refresh(_ done: (() -> Void)? = nil) {
        guard !polling else { done?(); return }
        polling = true
        queue.async {
            let result = Result { try ControlClient.call("status", timeout: 3) }
            DispatchQueue.main.async {
                self.polling = false
                self.apply(result)
                done?()
            }
        }
    }

    private func apply(_ result: Result<DiskStatus, Error>) {
        let previous = reachable ? status : nil
        switch result {
        case .success(let s):
            if !reachable { reachable = true }
            if status != s { status = s }
            if setup != .ready { setup = .ready }   // a running daemon is a set-up daemon
            notifier.observe(previous: previous, current: s)
        case .failure:
            if reachable { reachable = false }
            notifier.observe(previous: previous, current: nil)
        }
    }

    func checkSetup(_ done: (() -> Void)? = nil) {
        DispatchQueue.global().async {
            let r = CLIRun.run(["is-setup"])
            DispatchQueue.main.async {
                switch r?.code {
                case nil: self.setup = .engineMissing
                case 0: self.setup = .ready
                case 1: self.setup = .notSetUp
                default:
                    NSLog("Cute Disk: is-setup exited \(r!.code): \(r!.errorLine)")
                    self.setup = .notSetUp
                }
                done?()
            }
        }
    }

    func markSetUp() { setup = .ready }

    // MARK: actions

    func sync() {
        guard !syncing else { return }
        syncing = true
        actionError = nil
        DispatchQueue.global().async {
            let result = Result { try ControlClient.call("sync", timeout: nil) }
            DispatchQueue.main.async {
                self.syncing = false
                if case .failure(let e) = result { self.actionError = "Sync failed: \(e.localizedDescription)" }
                self.apply(result)
            }
        }
    }

    func setPaused(_ paused: Bool) {
        actionError = nil
        queue.async {
            let result = Result { try ControlClient.call(paused ? "pause" : "resume", timeout: 5) }
            DispatchQueue.main.async {
                if case .failure(let e) = result { self.actionError = e.localizedDescription }
                self.apply(result)
            }
        }
    }

    /// Starts the daemon through its login agent (or kicks the agent if it's already registered).
    func startDisk() {
        actionError = nil
        DispatchQueue.global().async {
            var failure: String?
            do {
                // Re-registering also repairs an agent launchd won't spawn after an update.
                if LoginService.daemon.state == .enabled { try LoginService.daemon.reregister() } else { try LoginService.daemon.register() }
            } catch { failure = "Couldn't start Cute Disk: \(error.localizedDescription)" }
            DispatchQueue.main.async {
                self.actionError = failure
                self.servicesTick += 1
                DispatchQueue.main.asyncAfter(deadline: .now() + 1.5) { self.refresh() }
            }
        }
    }

    /// Unmounts cleanly, then unloads the daemon's agent so launchd doesn't start it again.
    func stopDisk(_ done: (() -> Void)? = nil) {
        actionError = nil
        DispatchQueue.global().async {
            if self.reachable, let r = CLIRun.run(["unmount"]), r.code != 0 {
                NSLog("Cute Disk: unmount failed: \(r.errorLine)")
            }
            DispatchQueue.main.async {
                if LoginService.daemon.state != .off && LoginService.daemon.state != .notFound {
                    do { try LoginService.daemon.unregister() } catch { self.actionError = "Couldn't stop Cute Disk: \(error.localizedDescription)" }
                }
                self.servicesTick += 1
                self.refresh()
                done?()
            }
        }
    }

    /// After a successful `cutedisk setup` / `restore`: run the daemon now and at login, and the
    /// menu-bar icon at login.
    func didFinishSetup() {
        setup = .ready
        do { try LoginService.daemon.register() } catch { actionError = "Couldn't start Cute Disk: \(error.localizedDescription)" }
        try? LoginService.menuApp.register()
        servicesTick += 1
        DispatchQueue.main.asyncAfter(deadline: .now() + 1.5) { self.refresh() }
    }
}

enum Fmt {
    static func bytes(_ n: Int64) -> String {
        let f = ByteCountFormatter()
        f.countStyle = .binary   // the daemon's GB are GiB (CACHE_MAX_GB=20 → 21474836480)
        return f.string(fromByteCount: n)
    }

    static func rate(_ bps: Double) -> String { bytes(Int64(bps)) + "/s" }

    static func date(_ s: String?) -> Date? {
        guard let s, !s.isEmpty else { return nil }
        let f = ISO8601DateFormatter()
        if let d = f.date(from: s) { return d }
        f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return f.date(from: s)
    }

    /// "about 3 min left", "under a minute left", "about 1 h 20 min left".
    static func timeLeft(_ seconds: Int64) -> String {
        if seconds < 60 { return "under a minute left" }
        let mins = (seconds + 59) / 60
        if mins < 60 { return "about \(mins) min left" }
        let h = mins / 60, m = mins % 60
        return m == 0 ? "about \(h) h left" : "about \(h) h \(m) min left"
    }

    static func ago(_ d: Date) -> String {
        if Date().timeIntervalSince(d) < 60 { return "just now" }
        let f = RelativeDateTimeFormatter()
        f.unitsStyle = .full
        return f.localizedString(for: d, relativeTo: Date())
    }
}

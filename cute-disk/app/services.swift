import AppKit
import ServiceManagement

/// Login services:
/// - `menuApp`: the menu-bar app itself, through SMAppService.mainApp.
/// - `daemon`: the engine (`cutedisk serve`) as a **classic per-user LaunchAgent**
///   (~/Library/LaunchAgents/com.vaib215.cutedisk.engine.plist pointing at the bundled engine).
///
/// Why not SMAppService for the engine: for an app without a paid Apple Team ID, launchd pins
/// an SMAppService agent to the engine's exact code hash (an LWCR launch constraint). Every
/// update re-signs the engine with a new hash and launchd then refuses to spawn it (exit 78,
/// EX_CONFIG) until a re-registration happens to stick, which it often didn't. A classic
/// agent just runs whatever is at the path, so updates work.
///
/// In test mode the status is simulated and nothing reaches launchd.
final class LoginService {
    enum State: Equatable { case enabled, off, needsApproval, notFound }

    static let daemonLabel = "com.vaib215.cutedisk.engine"
    /// The SMAppService agent used by 1.0 builds; removed once by `refreshAfterUpdate`.
    static let legacyDaemonPlist = "com.vaib215.cutedisk.daemon.plist"

    static let daemon = LoginService(name: "engine agent", service: nil)
    static let menuApp = LoginService(name: "menu-bar app", service: .mainApp)

    private let name: String
    private let service: SMAppService?   // nil → the classic engine agent
    private var simulated: State

    private init(name: String, service: SMAppService?) {
        self.name = name
        self.service = service
        simulated = switch Paths.fakeAgentStatus {
        case "enabled": .enabled
        case "requiresApproval": .needsApproval
        default: .off
        }
    }

    // MARK: state

    var state: State {
        if Paths.testMode { return simulated }
        guard let service else {
            return FileManager.default.fileExists(atPath: Self.agentPlistPath) ? .enabled : .off
        }
        switch service.status {
        case .enabled: return .enabled
        case .requiresApproval: return .needsApproval
        case .notFound: return .notFound
        default: return .off
        }
    }

    /// On, or waiting for the user to allow it in System Settings (which is still "on" for a switch).
    var wantsOn: Bool { state == .enabled || state == .needsApproval }

    // MARK: register / unregister

    func register() throws {
        if Paths.testMode {
            NSLog("Cute Disk [test]: would register the \(name)")
            if simulated != .needsApproval { simulated = .enabled }
            return
        }
        guard service == nil else { try service!.register(); return }
        try Self.writeAgentPlist()
        if Self.jobLoaded(Self.daemonLabel) {
            Self.launchctl(["kickstart", "gui/\(getuid())/\(Self.daemonLabel)"])
        } else if Self.launchctl(["bootstrap", "gui/\(getuid())", Self.agentPlistPath]) != 0 {
            throw NSError(domain: "CuteDisk", code: 1, userInfo: [NSLocalizedDescriptionKey:
                "launchd wouldn't load the engine. Check System Settings → General → Login Items that Cute Disk is allowed in the background."])
        }
        UserDefaults.standard.set(Self.engineFingerprint, forKey: "registeredEngine")
    }

    /// Start (or restart) the engine. Blocking for a moment: call off the main thread.
    func reregister() throws {
        if Paths.testMode || service != nil { try register(); return }
        if Self.jobLoaded(Self.daemonLabel) {
            try Self.writeAgentPlist()
            Self.launchctl(["kickstart", "-k", "gui/\(getuid())/\(Self.daemonLabel)"])
            UserDefaults.standard.set(Self.engineFingerprint, forKey: "registeredEngine")
        } else {
            try register()
        }
    }

    func unregister() throws {
        if Paths.testMode {
            NSLog("Cute Disk [test]: would unregister the \(name)")
            simulated = .off
            return
        }
        guard service == nil else { try service!.unregister(); return }
        // bootout sends SIGTERM: the engine unmounts and exits cleanly first.
        Self.launchctl(["bootout", "gui/\(getuid())/\(Self.daemonLabel)"])
        try? FileManager.default.removeItem(atPath: Self.agentPlistPath)
    }

    // MARK: the engine's LaunchAgent

    static var agentPlistPath: String {
        FileManager.default.homeDirectoryForCurrentUser.path + "/Library/LaunchAgents/\(daemonLabel).plist"
    }

    /// Writes the agent plist for the engine inside *this* bundle (so moving the app works).
    private static func writeAgentPlist() throws {
        let plist: [String: Any] = [
            "Label": daemonLabel,
            "ProgramArguments": [Paths.cutedisk, "serve"],
            "RunAtLoad": true,
            "KeepAlive": ["SuccessfulExit": false],   // restart after a crash, not after a clean stop
            "ProcessType": "Interactive",
            "LimitLoadToSessionType": "Aqua",
            "StandardOutPath": Paths.log,
            "StandardErrorPath": Paths.log,
        ]
        let data = try PropertyListSerialization.data(fromPropertyList: plist, format: .xml, options: 0)
        let url = URL(fileURLWithPath: agentPlistPath)
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        if (try? Data(contentsOf: url)) != data { try data.write(to: url, options: .atomic) }
    }

    /// launchd job state, from `launchctl print` (no API exposes it).
    private static func jobPrint(_ label: String) -> String? {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/bin/launchctl")
        p.arguments = ["print", "gui/\(getuid())/\(label)"]
        let out = Pipe()
        p.standardOutput = out
        p.standardError = Pipe()
        guard (try? p.run()) != nil else { return nil }
        let data = out.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        return p.terminationStatus == 0 ? String(decoding: data, as: UTF8.self) : nil
    }
    static func jobLoaded(_ label: String) -> Bool { jobPrint(label) != nil }

    /// Identifies this build of the app + engine (size + modification time of both binaries).
    static var engineFingerprint: String {
        func stamp(_ path: String?) -> String {
            guard let path, let a = try? FileManager.default.attributesOfItem(atPath: path) else { return "0" }
            let size = (a[.size] as? NSNumber)?.int64Value ?? 0
            let mtime = (a[.modificationDate] as? Date)?.timeIntervalSince1970 ?? 0
            return "\(size)-\(Int64(mtime))"
        }
        return stamp(Paths.cutedisk) + "/" + stamp(Bundle.main.executableURL?.path)
    }

    /// Call at launch (off the main thread):
    /// 1. migrate a 1.0 install from the SMAppService engine agent to the classic one;
    /// 2. after an update, restart the engine so the new version runs.
    static func refreshAfterUpdate() {
        guard !Paths.testMode else { return }
        DispatchQueue.global().async {
            let legacy = SMAppService.agent(plistName: legacyDaemonPlist)
            if legacy.status == .enabled || legacy.status == .requiresApproval {
                NSLog("Cute Disk: moving the engine from SMAppService to a LaunchAgent")
                try? legacy.unregister()
                try? daemon.register()
                return
            }
            guard daemon.state == .enabled else { return }
            if UserDefaults.standard.string(forKey: "registeredEngine") != engineFingerprint {
                NSLog("Cute Disk: app updated; restarting the engine")
                try? daemon.reregister()
            }
        }
    }

    static func openLoginItemsSettings() { SMAppService.openSystemSettingsLoginItems() }

    /// Restarts the daemon so it picks up config changes.
    static func restartDaemon() {
        if Paths.testMode {
            NSLog("Cute Disk [test]: would restart the daemon (launchctl kickstart -k)")
            return
        }
        launchctl(["kickstart", "-k", "gui/\(getuid())/\(daemonLabel)"])
    }

    @discardableResult
    private static func launchctl(_ args: [String]) -> Int32 {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/bin/launchctl")
        p.arguments = args
        p.standardOutput = FileHandle.nullDevice
        p.standardError = FileHandle.nullDevice
        guard (try? p.run()) != nil else { return -1 }
        p.waitUntilExit()
        return p.terminationStatus
    }
}

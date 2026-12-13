import AppKit
import ServiceManagement

/// A login service registered through SMAppService: the daemon's LaunchAgent (embedded in
/// Contents/Library/LaunchAgents) or the menu-bar app itself. In test mode the status is
/// simulated and nothing reaches launchd.
final class LoginService {
    enum State: Equatable { case enabled, off, needsApproval, notFound }

    static let daemonLabel = "com.vaib215.cutedisk.daemon"
    static let daemon = LoginService(name: "daemon agent", service: .agent(plistName: daemonLabel + ".plist"))
    static let menuApp = LoginService(name: "menu-bar app", service: .mainApp)

    private let name: String
    private let service: SMAppService
    private var simulated: State

    private init(name: String, service: SMAppService) {
        self.name = name
        self.service = service
        simulated = switch Paths.fakeAgentStatus {
        case "enabled": .enabled
        case "requiresApproval": .needsApproval
        default: .off
        }
    }

    var state: State {
        if Paths.testMode { return simulated }
        switch service.status {
        case .enabled: return .enabled
        case .requiresApproval: return .needsApproval
        case .notFound: return .notFound
        default: return .off
        }
    }

    /// On, or waiting for the user to allow it in System Settings (which is still "on" for a switch).
    var wantsOn: Bool { state == .enabled || state == .needsApproval }

    func register() throws {
        if Paths.testMode {
            NSLog("Cute Disk [test]: would register the \(name)")
            if simulated != .needsApproval { simulated = .enabled }
            return
        }
        try service.register()
        if self === LoginService.daemon {
            UserDefaults.standard.set(LoginService.engineFingerprint, forKey: "registeredEngine")
        }
    }

    /// Unregister + register. launchd keeps the code signature of the bundle the agent was
    /// registered from; after the app is updated or rebuilt it refuses to spawn the engine
    /// (exit 78, EX_CONFIG) until the agent is registered again.
    func reregister() throws {
        if Paths.testMode { try register(); return }
        try? service.unregister()
        try service.register()
        UserDefaults.standard.set(LoginService.engineFingerprint, forKey: "registeredEngine")
    }

    /// Identifies this build of the app + engine (size + modification time of both binaries).
    /// Any rebuild or update re-signs the bundle, which launchd notices even when the engine
    /// itself is byte-identical, so the app's own executable is part of the fingerprint.
    static var engineFingerprint: String {
        func stamp(_ path: String?) -> String {
            guard let path, let a = try? FileManager.default.attributesOfItem(atPath: path) else { return "0" }
            let size = (a[.size] as? NSNumber)?.int64Value ?? 0
            let mtime = (a[.modificationDate] as? Date)?.timeIntervalSince1970 ?? 0
            return "\(size)-\(Int64(mtime))"
        }
        return stamp(Paths.cutedisk) + "/" + stamp(Bundle.main.executableURL?.path)
    }

    /// Call at launch: if the engine changed since it was registered, register it again.
    static func refreshAfterUpdate() {
        guard !Paths.testMode, daemon.state == .enabled else { return }
        if UserDefaults.standard.string(forKey: "registeredEngine") != engineFingerprint {
            NSLog("Cute Disk: engine changed since registration; re-registering the daemon")
            try? daemon.reregister()
        }
    }

    func unregister() throws {
        if Paths.testMode {
            NSLog("Cute Disk [test]: would unregister the \(name)")
            simulated = .off
            return
        }
        try service.unregister()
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
